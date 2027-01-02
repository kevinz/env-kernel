package workflow

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"envkernel.io/kernel/pkg/contract"
)

const maxProposalAttempts = 3

// PathRunWorkflow is a deterministic, single-track interpreter for
// GoldenPath.spec.steps (ReadTool{0,4} Agent Gate [Approval] Tool [Verify [Compensate]]
// or ReadTool{0,4} Agent Gate). Empty Steps fail closed with no fallback.
func PathRunWorkflow(ctx workflow.Context, in contract.Input) (contract.Output, error) {
	state := contract.State{Phase: "Running", Step: "StepValidation"}
	if err := workflow.SetQueryHandler(ctx, contract.StatusQuery, func() (contract.State, error) { return state, nil }); err != nil {
		return contract.Output{PathRunID: in.PathRunID}, err
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumAttempts: 3},
	})
	act := Activities{}
	out := contract.Output{PathRunID: in.PathRunID}
	record := func(s string) {
		out.History = append(out.History, s)
		state.History = out.History
	}
	fail := func(phase, step, msg string) (contract.Output, error) {
		if msg != "" {
			record(msg)
		}
		out.Phase, state.Phase, state.Step = phase, phase, step
		out.TerminalStep, out.TerminalReason = step, msg
		return seal(ctx, &act, in, out)
	}
	// activityFail seals Evidence on activity error (retries exhausted);
	// external cancellation returns the raw error (sealing cannot complete).
	activityFail := func(step string, err error) (contract.Output, error) {
		if ctx.Err() != nil {
			return out, err
		}
		return fail("Failed", step, "activity failed at "+step+": "+err.Error())
	}
	stop := newStopController(ctx, &act, in.PathRunID, record)
	if in.LockedGoldenPathDigest != "" {
		msg := fmt.Sprintf("digest locked goldenPath=%s policy=%s toolAdapter=%s toolTaskQueue=%s",
			in.LockedGoldenPathDigest, in.LockedPolicyDigest, in.ToolAdapter, in.ToolTaskQueue)
		if in.ToolGrant != "" {
			msg += " toolGrant=" + in.ToolGrant
		}
		record(msg)
	} else if in.ToolGrant != "" {
		record("toolGrant=" + in.ToolGrant)
	} // digest provenance record
	if err := contract.ValidateSteps(in.Steps); err != nil {
		return fail("Failed", "StepValidation", err.Error())
	}

	proposalCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 180 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumAttempts: 2},
	})
	toolOpts := func(q string) workflow.Context { return toolActivityCtx(ctx, q) }

	var (
		readContexts                                []contract.ReadContext
		totalReadBytes, attempt                     int
		agentIdx                                    = -1
		proposal                                    contract.Proposal
		applyRes                                    contract.ApplyResult
		verifyRes                                   contract.VerifyResult
		toolCtx                                     workflow.Context
		feedback, gateAllowedAction                 string
		gateAction                                  = gateActionForSteps(in.Steps)
		approved, needsApproval, applied, verFailed bool
	)

	for idx := 0; idx < len(in.Steps); idx++ {
		step := in.Steps[idx]
		switch step.Type {
		case contract.StepTypeReadTool:
			if len(out.ReadResults) >= contract.MaxReadToolSteps {
				return fail("Failed", "StepValidation", "read tool step count exceeds max")
			}
			state.Step = step.Name
			// ReadTool receives only allowlisted, scrubbed Params + platform ToolConfig.
			readIn := in
			readIn.Params = filterReadParams(in.Params, step.AllowedInputs)
			readIn.Tool, readIn.ToolAdapter, readIn.ToolTaskQueue = step.Ref, step.ToolAdapter, step.ToolTaskQueue
			readIn.ToolGrant, readIn.ToolConfig = step.ToolGrant, step.ToolConfig
			var res contract.ReadResult
			if stopped, err := stop.runActivity(ctx, toolOpts(step.ToolTaskQueue), contract.ActivityRead, &res, readIn, step); err != nil {
				return activityFail(step.Name, err)
			} else if stopped {
				return stop.finishPreApply(ctx, in, out, &state, step.Name)
			}
			rc, ev, err := processReadResult(step, res, contract.MaxReadToolTotalBytes-totalReadBytes)
			if err != nil {
				return fail("Failed", "ReadToolDigestCheck", err.Error())
			}
			readContexts = append(readContexts, rc)
			out.ReadResults = append(out.ReadResults, ev)
			totalReadBytes += len(rc.Data)
			record(fmt.Sprintf("read tool step=%s tool=%s bytes=%d truncated=%t digest=%s", ev.Step, ev.Tool, ev.Bytes, ev.Truncated, ev.Digest))

		case contract.StepTypeAgent:
			gateAllowedAction, approved = "", false
			agentIdx, attempt, state.Step = idx, attempt+1, "AgentProposal"
			agentIn := in
			agentIn.Prompt.ReadContexts = readContexts
			if stopped, err := stop.runActivity(ctx, proposalCtx, act.AgentProposal, &proposal, agentIn, attempt, feedback); err != nil {
				return activityFail("AgentProposal", err)
			} else if stopped {
				return stop.finishPreApply(ctx, in, out, &state, "AgentProposal")
			}
			out.SystemPromptDigest, out.UserPromptDigest = proposal.SystemPromptDigest, proposal.UserPromptDigest
			record("proposal attempt=" + strconv.Itoa(attempt) + " source=" + proposal.Source + " digest=" + proposal.Digest)

		case contract.StepTypeGate:
			state.Step = "Gate"
			var gate contract.GateResult
			if stopped, err := stop.runActivity(ctx, ctx, act.CedarEvaluate, &gate, in, proposal, approved); err != nil {
				return activityFail("Gate", err)
			} else if stopped {
				return stop.finishPreApply(ctx, in, out, &state, "Gate")
			}
			record(formatGateRecord("gate", gate))
			out.PolicyDecisions = append(out.PolicyDecisions, newPolicyDecisionRecord(attempt, "pre-approval", gateAction, in, proposal, approved, gate))
			switch gate.Decision {
			case "Allow":
				gateAllowedAction = gateAction
			case "Deny":
				return fail("Denied", "Gate", strings.Join(gate.Reasons, "; "))
			case "RejectWithFeedback":
				feedback = strings.Join(gate.Reasons, "; ")
				record("gate feedback: " + feedback)
				if agentIdx < 0 || attempt >= maxProposalAttempts {
					return fail("Failed", "Gate", "correction attempts exhausted")
				}
				idx = agentIdx - 1
			case "RequireApproval":
				if idx+1 >= len(in.Steps) || in.Steps[idx+1].Type != contract.StepTypeApproval {
					return fail("Denied", "ApprovalRequiredButMissing", "approval required by gate but Approval step is missing")
				}
				needsApproval = true
			default:
				return fail("Denied", "Gate", "gate unknown decision (fail-closed): "+gate.Decision)
			}

		case contract.StepTypeApproval:
			if !needsApproval {
				record("approval skipped step=" + step.Name + " (not required by gate)")
				continue
			}
			res, err := waitForVerifiedApproval(ctx, &act, stop, in, proposal, &state, record)
			if err != nil {
				return activityFail("Approval", err)
			}
			if res.Stopped {
				return stop.finishPreApply(ctx, in, out, &state, "Approval")
			}
			if !res.Approved {
				return fail(res.Phase, res.Step, res.Message)
			}
			approved, needsApproval, state.Phase = true, false, "Running"
			var gate2 contract.GateResult
			if stopped, err := stop.runActivity(ctx, ctx, act.CedarEvaluate, &gate2, in, proposal, approved); err != nil {
				return activityFail("Gate", err)
			} else if stopped {
				return stop.finishPreApply(ctx, in, out, &state, "Gate")
			}
			record(formatGateRecord("gate after approval", gate2))
			out.PolicyDecisions = append(out.PolicyDecisions, newPolicyDecisionRecord(attempt, "post-approval", gateAction, in, proposal, approved, gate2))
			if gate2.Decision != "Allow" {
				return fail("Denied", "Gate", strings.Join(gate2.Reasons, "; "))
			}
			gateAllowedAction = gateAction

		case contract.StepTypeTool:
			if applied {
				return fail("Failed", "StepValidation", "duplicate tool apply blocked")
			}
			if gateAllowedAction != contract.GateActionApply {
				return fail("Denied", "Gate", "tool step reached without apply gate Allow")
			}
			gateAllowedAction = ""
			if expected := contract.ProposalDigest(in, proposal); proposal.Digest == "" || proposal.Digest != expected {
				return fail("Denied", "ProposalDigestCheck", fmt.Sprintf("proposal digest mismatch before apply: got %q want %q", proposal.Digest, expected))
			}
			state.Step = "ToolApply"
			if in.Credential != nil && in.Credential.Required {
				if strings.TrimSpace(in.ToolGrant) == "" {
					return fail("Denied", "CredentialBroker", "credential broker denied: toolGrant missing")
				}
				if err := in.Credential.Validate(); err != nil {
					return fail("Denied", "CredentialBroker", "credential broker denied: "+err.Error())
				}
			}
			if stop.checkPending(ctx) {
				return stop.finishPreApply(ctx, in, out, &state, "ToolApply")
			}
			q := step.ToolTaskQueue
			if q == "" {
				q = in.ToolTaskQueue
			}
			toolCtx = toolOpts(q)
			var apply contract.ApplyResult
			if err := workflow.ExecuteActivity(toolCtx, contract.ActivityApply, in, proposal).Get(ctx, &apply); err != nil {
				if stop.checkPending(ctx) {
					return stop.finishPostApply(ctx, toolCtx, in, proposal, apply, false, out, &state, "ToolApply")
				}
				// Broker refusals arrive as CredentialDenied (err == nil); a
				// non-nil err is the tool's own failure, not the broker's.
				return activityFail("ToolApply", err)
			}
			if apply.CredentialDenied != "" {
				if stop.checkPending(ctx) {
					return stop.finishPostApply(ctx, toolCtx, in, proposal, apply, false, out, &state, "ToolApply")
				}
				return fail("Denied", "CredentialBroker", "credential broker denied: "+apply.CredentialDenied)
			}
			if in.Credential != nil && in.Credential.Required &&
				(apply.CredentialRef == nil || apply.CredentialRef.Ref == "" || apply.CredentialRef.Broker == "" || apply.CredentialRef.ExpiresAt.IsZero()) {
				return fail("Denied", "CredentialBroker", "credential broker denied: executor returned no credential reference")
			}
			if apply.CredentialRef != nil {
				out.CredentialRef = apply.CredentialRef
				record(fmt.Sprintf("credential issued ref=%s broker=%s purpose=%s expiresAt=%s",
					apply.CredentialRef.Ref, apply.CredentialRef.Broker, apply.CredentialRef.Purpose, apply.CredentialRef.ExpiresAt.UTC().Format(time.RFC3339)))
			}
			out.Revision, out.Duplicate, applyRes, applied = apply.Revision, apply.Duplicate, apply, true
			record("tool apply revision=" + apply.Revision)
			stop.markApplied()
			if stop.checkPending(ctx) {
				return stop.finishPostApply(ctx, toolCtx, in, proposal, applyRes, true, out, &state, "ToolApply")
			}

		case contract.StepTypeVerify:
			if !applied {
				return fail("Failed", "StepValidation", "verify step reached without prior tool apply")
			}
			state.Step = "Verify"
			var verify contract.VerifyResult
			verStopped, verErr := stop.runActivity(ctx, toolCtx, contract.ActivityVerify, &verify, in, proposal, applyRes)
			if verStopped {
				return stop.finishPostApply(ctx, toolCtx, in, proposal, applyRes, true, out, &state, "Verify")
			}
			for _, c := range verify.Checks {
				record(fmt.Sprintf("verify check name=%s expression=\"%s\" observed=%s threshold=\"%s\" passed=%t", c.Name, c.Expression, c.Observed, c.Threshold, c.Passed))
			}
			if verErr != nil || !verify.OK {
				record("verify failed: " + joinDetail(verify.Detail, verErr, "verification returned not ok"))
				verFailed, verifyRes = true, verify
				if idx+1 >= len(in.Steps) || in.Steps[idx+1].Type != contract.StepTypeCompensate {
					return fail("Failed", "Verify", "compensate step omitted; verify failure is terminal")
				}
				continue
			}
			record("verify ok: " + joinDetail(verify.Detail, nil, "target state matches proposal, operation applied once"))

		case contract.StepTypeCompensate:
			if !verFailed {
				record("compensate skipped step=" + step.Name + " (verify passed)")
				continue
			}
			state.Step = "Compensate"
			if in.CompensateDeclared {
				var comp contract.CompensateResult
				compErr := workflow.ExecuteActivity(toolCtx, contract.ActivityCompensate, in, proposal, applyRes, verifyRes).Get(ctx, &comp)
				if compErr != nil || !comp.OK {
					record(fmt.Sprintf("compensate failed: %s revision=%s", joinDetail(comp.Detail, compErr, "compensation returned not ok"), comp.Revision))
				} else {
					record(fmt.Sprintf("compensate ok: %s revision=%s", comp.Detail, comp.Revision))
				}
			} else {
				record("compensate not declared; verify failure is terminal")
			}
			return fail("Failed", state.Step, "")

		default:
			return fail("Failed", "StepValidation", "unknown step type (fail-closed): "+step.Type)
		}
	}
	if (gateAction == contract.GateActionApply && !applied) || (gateAction != contract.GateActionApply && gateAllowedAction != gateAction) {
		return fail("Failed", "StepValidation", "workflow finished without gate Allow")
	}
	return fail("Succeeded", "EvidenceSealed", "")
}
