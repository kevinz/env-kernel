package workflow

import (
	"fmt"
	"strings"

	"go.temporal.io/sdk/workflow"

	"envkernel.io/kernel/pkg/contract"
)

// stopController manages domain-separated HMAC-authenticated emergency stop
// signals ("emergency_stop", payload "stop-v1") across workflow steps.
//
// Invariants:
//   - Never cancels an in-flight activity context BEFORE HMAC verification
//     succeeds (prevents 1-signal unauthenticated DoS against LLM/Read calls).
//   - Never abandons an in-flight ActivityApply future; once Apply succeeds,
//     records applyDispatched=true, applied=true honestly and invokes
//     ActivityCompensate when both steps and ToolAdapter declare it.
type stopController struct {
	ch            workflow.ReceiveChannel
	act           *Activities
	workflowID    string
	pathRunID     string
	record        func(string)
	postApply     bool
	invalidCount  int
	stopped       *contract.EmergencyStop
	deniedStep    string
	deniedMessage string
}

func newStopController(ctx workflow.Context, act *Activities, pathRunID string, record func(string)) *stopController {
	return &stopController{
		ch:         workflow.GetSignalChannel(ctx, contract.EmergencyStopSignal),
		act:        act,
		workflowID: workflow.GetInfo(ctx).WorkflowExecution.ID,
		pathRunID:  pathRunID,
		record:     record,
	}
}

func (s *stopController) isTriggered() bool {
	return s.stopped != nil || s.deniedStep != ""
}

func (s *stopController) markApplied() {
	s.postApply = true
}

func (s *stopController) verifyCandidate(ctx workflow.Context, sig contract.EmergencyStop) bool {
	if s.isTriggered() {
		return true
	}
	req := contract.VerifyStopSignatureRequest{
		WorkflowID:  s.workflowID,
		PathRunID:   s.pathRunID,
		RequestedBy: sig.RequestedBy,
		Reason:      sig.Reason,
		Signature:   sig.Signature,
	}
	var sigRes contract.VerifySignatureResult
	if err := workflow.ExecuteActivity(ctx, s.act.VerifyEmergencyStopSignature, req).Get(ctx, &sigRes); err != nil {
		return false
	}
	if !sigRes.Valid {
		s.invalidCount++
		reason := fixedInvalidSignalReason(sigRes.Reason)
		if s.invalidCount <= contract.MaxInvalidSignals+1 {
			// Never echo attacker-controlled RequestedBy or Reason on invalid MACs.
			s.record(fmt.Sprintf("ignored invalid emergency stop signal count=%d reason=%s", s.invalidCount, reason))
		}
		if !s.postApply && s.invalidCount > contract.MaxInvalidSignals {
			s.deniedStep = "EmergencyStopSignalFlood"
			s.deniedMessage = fmt.Sprintf("emergency stop signal flood rejected count=%d", s.invalidCount)
			return true
		}
		return false
	}

	normBy := contract.NormalizeActor(sig.RequestedBy)
	if normBy == "" {
		if s.postApply {
			s.record("ignored post-apply emergency stop signal with empty actor")
			return false
		}
		s.deniedStep = "EmergencyStopIdentityInvalid"
		s.deniedMessage = "emergency stop signal actor is empty"
		return true
	}
	if contract.IsControllerActor(sig.RequestedBy) {
		if s.postApply {
			s.record("ignored post-apply controller emergency stop impersonation")
			return false
		}
		s.deniedStep = "EmergencyStopControllerImpersonation"
		s.deniedMessage = "controller identity is forbidden from requesting emergency stop"
		return true
	}
	cleanReason, ok := contract.SanitizeStopReason(sig.Reason)
	if !ok {
		if s.postApply {
			s.record("ignored post-apply emergency stop signal with empty reason")
			return false
		}
		s.deniedStep = "EmergencyStopReasonInvalid"
		s.deniedMessage = "emergency stop signal reason is empty"
		return true
	}

	cp := contract.EmergencyStop{
		RequestedBy: strings.TrimSpace(sig.RequestedBy),
		Reason:      cleanReason,
		Signature:   sig.Signature,
	}
	s.stopped = &cp
	return true
}

func (s *stopController) checkPending(ctx workflow.Context) bool {
	if s.isTriggered() {
		return true
	}
	for {
		var candidate contract.EmergencyStop
		if !s.ch.ReceiveAsync(&candidate) {
			return s.isTriggered()
		}
		if s.verifyCandidate(ctx, candidate) {
			return true
		}
	}
}

// runActivity races an activity future against EmergencyStopSignal. On an
// incoming stop signal, HMAC verification runs BEFORE cancelling childCtx so
// forged signals cannot interrupt legitimate long-running activities.
func (s *stopController) runActivity(
	ctx workflow.Context,
	actCtx workflow.Context,
	activityFn any,
	resultPtr any,
	args ...any,
) (bool, error) {
	if s.checkPending(ctx) {
		return true, nil
	}
	childCtx, cancelChild := workflow.WithCancel(actCtx)
	defer cancelChild()
	fut := workflow.ExecuteActivity(childCtx, activityFn, args...)

	for {
		var (
			futReady  bool
			gotStop   bool
			ctxDone   bool
			candidate contract.EmergencyStop
		)
		sel := workflow.NewSelector(ctx)
		sel.AddFuture(fut, func(workflow.Future) {
			futReady = true
		})
		sel.AddReceive(s.ch, func(c workflow.ReceiveChannel, _ bool) {
			c.Receive(ctx, &candidate)
			gotStop = true
		})
		sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {
			ctxDone = true
		})
		sel.Select(ctx)

		if ctxDone {
			cancelChild()
			return false, ctx.Err()
		}
		if gotStop {
			if s.verifyCandidate(ctx, candidate) {
				cancelChild()
				return true, nil
			}
			if futReady {
				if s.checkPending(ctx) {
					cancelChild()
					return true, nil
				}
				if err := fut.Get(ctx, resultPtr); err != nil {
					return false, err
				}
				return false, nil
			}
			continue
		}
		if futReady {
			if s.checkPending(ctx) {
				return true, nil
			}
			if err := fut.Get(ctx, resultPtr); err != nil {
				return false, err
			}
			return false, nil
		}
	}
}

func (s *stopController) finishPreApply(
	ctx workflow.Context,
	in contract.Input,
	out contract.Output,
	state *contract.State,
	stoppedAtStep string,
) (contract.Output, error) {
	if s.deniedStep != "" {
		if s.deniedMessage != "" {
			s.record(s.deniedMessage)
		}
		out.Phase, out.CancelStep = "Denied", s.deniedStep
		state.Phase, state.Step = "Denied", s.deniedStep
		return seal(ctx, s.act, in, out)
	}
	s.record(fmt.Sprintf("emergency stop before apply at step=%s by=%s reason=%s",
		stoppedAtStep, s.stopped.RequestedBy, s.stopped.Reason))
	out.Phase = "Cancelled"
	out.CancelStep = "EmergencyStopped"
	out.EmergencyStop = &contract.EmergencyStopRecord{
		RequestedBy:        s.stopped.RequestedBy,
		Reason:             s.stopped.Reason,
		StoppedAtStep:      stoppedAtStep,
		ApplyDispatched:    false,
		Applied:            false,
		CompensationStatus: contract.CompensationNotNeeded,
	}
	state.Phase, state.Step = "Cancelled", "EmergencyStopped"
	return seal(ctx, s.act, in, out)
}

func (s *stopController) finishPostApply(
	ctx workflow.Context,
	toolCtx workflow.Context,
	in contract.Input,
	proposal contract.Proposal,
	applyRes contract.ApplyResult,
	applied bool,
	out contract.Output,
	state *contract.State,
	stoppedAtStep string,
) (contract.Output, error) {
	if !applied {
		if s.deniedStep != "" {
			if s.deniedMessage != "" {
				s.record(s.deniedMessage)
			}
			out.Phase, out.CancelStep = "Denied", s.deniedStep
			state.Phase, state.Step = "Denied", s.deniedStep
			return seal(ctx, s.act, in, out)
		}
		s.record(fmt.Sprintf("emergency stop after failed/denied apply dispatch at step=%s by=%s reason=%s",
			stoppedAtStep, s.stopped.RequestedBy, s.stopped.Reason))
		out.Phase = "Cancelled"
		out.CancelStep = "EmergencyStopped"
		out.EmergencyStop = &contract.EmergencyStopRecord{
			RequestedBy:        s.stopped.RequestedBy,
			Reason:             s.stopped.Reason,
			StoppedAtStep:      stoppedAtStep,
			ApplyDispatched:    true,
			Applied:            false,
			CompensationStatus: contract.CompensationNotNeeded,
		}
		state.Phase, state.Step = "Cancelled", "EmergencyStopped"
		return seal(ctx, s.act, in, out)
	}

	rec := &contract.EmergencyStopRecord{
		RequestedBy:     s.stopped.RequestedBy,
		Reason:          s.stopped.Reason,
		StoppedAtStep:   stoppedAtStep,
		ApplyDispatched: true,
		Applied:         true,
		AppliedRevision: applyRes.Revision,
	}
	if hasCompensateStep(in.Steps) && in.CompensateDeclared {
		state.Step = "Compensate"
		var comp contract.CompensateResult
		compErr := workflow.ExecuteActivity(
			toolCtx,
			contract.ActivityCompensate,
			in,
			proposal,
			applyRes,
			contract.VerifyResult{OK: false, Detail: "aborted by emergency stop"},
		).Get(ctx, &comp)
		rec.CompensateRevision = comp.Revision
		if compErr != nil || !comp.OK {
			rec.CompensationStatus = contract.CompensationFailed
			out.CancelStep = "EmergencyStopCompensateFailed"
			s.record(fmt.Sprintf("emergency stop after apply by=%s at=%s compensate failed: %s revision=%s",
				s.stopped.RequestedBy, stoppedAtStep, joinDetail(comp.Detail, compErr, "compensation returned not ok"), comp.Revision))
		} else {
			rec.CompensationStatus = contract.CompensationSucceeded
			out.CancelStep = "EmergencyStoppedCompensated"
			s.record(fmt.Sprintf("emergency stop after apply by=%s at=%s compensate ok: %s revision=%s",
				s.stopped.RequestedBy, stoppedAtStep, comp.Detail, comp.Revision))
		}
	} else {
		rec.CompensationStatus = contract.CompensationNotDeclared
		out.CancelStep = "EmergencyStoppedAfterApply"
		s.record(fmt.Sprintf("emergency stop after apply by=%s at=%s (compensate not declared; applied revision=%s)",
			s.stopped.RequestedBy, stoppedAtStep, applyRes.Revision))
	}
	out.Phase = "Cancelled"
	out.EmergencyStop = rec
	state.Phase, state.Step = "Cancelled", out.CancelStep
	return seal(ctx, s.act, in, out)
}

func hasCompensateStep(steps []contract.StepSpec) bool {
	for i := range steps {
		if steps[i].Type == contract.StepTypeCompensate {
			return true
		}
	}
	return false
}

func joinDetail(detail string, err error, fallback string) string {
	if err != nil {
		if detail != "" {
			return detail + ": " + err.Error()
		}
		return err.Error()
	}
	if detail == "" {
		return fallback
	}
	return detail
}
