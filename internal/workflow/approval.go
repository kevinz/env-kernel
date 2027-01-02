package workflow

import (
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"envkernel.io/kernel/pkg/contract"
)

type approvalOutcome struct {
	Approved bool
	Stopped  bool
	Phase    string
	Step     string
	Message  string
}

func fixedInvalidSignalReason(raw string) string {
	switch raw {
	case "hmac_key_missing", "signature_malformed", "payload_invalid", "signature_mismatch":
		return raw
	default:
		return "invalid_signature"
	}
}

func waitForVerifiedApproval(
	ctx workflow.Context,
	act *Activities,
	stopCtrl *stopController,
	in contract.Input,
	proposal contract.Proposal,
	state *contract.State,
	record func(string),
) (approvalOutcome, error) {
	if expected := contract.ProposalDigest(in, proposal); proposal.Digest == "" || proposal.Digest != expected {
		return approvalOutcome{
			Phase:   "Denied",
			Step:    "ProposalDigestCheck",
			Message: fmt.Sprintf("proposal digest mismatch before approval: got %q want %q", proposal.Digest, expected),
		}, nil
	}

	preview := contract.BuildProposalPreview(in, proposal)
	previewDigest := contract.PreviewDigest(preview)

	ttl := in.ApprovalTTL
	if ttl == 0 {
		ttl = contract.DefaultApprovalTTL
	}
	if ttl < contract.MinApprovalTTL || ttl > contract.MaxApprovalTTL {
		return approvalOutcome{
			Phase:   "Failed",
			Step:    "ApprovalConfigCheck",
			Message: fmt.Sprintf("approval TTL %s out of allowed range [%s, %s]", ttl, contract.MinApprovalTTL, contract.MaxApprovalTTL),
		}, nil
	}

	deadline := workflow.Now(ctx).Add(ttl)
	deadlineStr := deadline.UTC().Format(time.RFC3339)

	// Atomically expose waiting state, bounded preview, preview digest, and
	// authoritative workflow deadline within a single workflow task.
	state.Phase = "WaitingApproval"
	state.Step = "Approval"
	state.ProposalDigest = proposal.Digest
	state.ProposalPreview = &preview
	state.PreviewDigest = previewDigest
	state.ApprovalExpiresAt = deadlineStr
	defer func() {
		state.ProposalPreview = nil
		state.PreviewDigest = ""
		state.ApprovalExpiresAt = ""
	}()

	record(fmt.Sprintf("waiting approval signal previewDigest=%s expiresAt=%s", previewDigest, deadlineStr))

	timerCtx, cancelTimer := workflow.WithCancel(ctx)
	defer cancelTimer()
	timerFuture := workflow.NewTimer(timerCtx, ttl)
	sigCh := workflow.GetSignalChannel(ctx, contract.ApprovalSignal)
	workflowID := workflow.GetInfo(ctx).WorkflowExecution.ID
	invalidCount := 0

	for {
		if stopCtrl != nil && stopCtrl.checkPending(ctx) {
			cancelTimer()
			return approvalOutcome{Stopped: true}, nil
		}

		var approval contract.Approval
		var stopCandidate contract.EmergencyStop
		gotSig := false
		gotStop := false
		timerFired := false
		cancelled := false

		sel := workflow.NewSelector(ctx)
		if stopCtrl != nil {
			sel.AddReceive(stopCtrl.ch, func(c workflow.ReceiveChannel, _ bool) {
				c.Receive(ctx, &stopCandidate)
				gotStop = true
			})
		}
		sel.AddReceive(sigCh, func(c workflow.ReceiveChannel, _ bool) {
			c.Receive(ctx, &approval)
			gotSig = true
		})
		sel.AddFuture(timerFuture, func(workflow.Future) {
			timerFired = true
		})
		sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {
			cancelled = true
		})
		sel.Select(ctx)

		if cancelled {
			state.Phase, state.Step = "Cancelled", "Cancelled"
			record("workflow cancelled while waiting approval")
			return approvalOutcome{}, ctx.Err()
		}
		if gotStop {
			if stopCtrl.verifyCandidate(ctx, stopCandidate) {
				cancelTimer()
				return approvalOutcome{Stopped: true}, nil
			}
			continue
		}
		if stopCtrl != nil && stopCtrl.checkPending(ctx) {
			cancelTimer()
			return approvalOutcome{Stopped: true}, nil
		}
		if timerFired && !gotSig {
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "ApprovalExpired",
				Message: fmt.Sprintf("approval TTL expired at %s", deadlineStr),
			}, nil
		}

		req := contract.VerifySignatureRequest{
			WorkflowID:     workflowID,
			PathRunID:      in.PathRunID,
			Approved:       approval.Approved,
			By:             approval.By,
			ProposalDigest: approval.ProposalDigest,
			PreviewDigest:  approval.PreviewDigest,
			ExpiresAt:      approval.ExpiresAt,
			Signature:      approval.Signature,
		}
		var sigRes contract.VerifySignatureResult
		if err := workflow.ExecuteActivity(ctx, act.VerifyApprovalSignature, req).Get(ctx, &sigRes); err != nil {
			return approvalOutcome{}, err
		}
		if stopCtrl != nil && stopCtrl.checkPending(ctx) {
			cancelTimer()
			return approvalOutcome{Stopped: true}, nil
		}
		if !sigRes.Valid {
			invalidCount++
			reason := fixedInvalidSignalReason(sigRes.Reason)
			// Never log attacker-controlled By/Reason values on invalid signals.
			record(fmt.Sprintf("ignored invalid approval signal count=%d reason=%s", invalidCount, reason))
			if invalidCount > contract.MaxInvalidSignals {
				return approvalOutcome{
					Phase:   "Denied",
					Step:    "ApprovalSignalFlood",
					Message: fmt.Sprintf("approval signal flood rejected count=%d", invalidCount),
				}, nil
			}
			continue
		}

		// Post-MAC checks in strict order (§3.4).
		if !workflow.Now(ctx).Before(deadline) || approval.ExpiresAt != deadlineStr {
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "ApprovalExpired",
				Message: fmt.Sprintf("approval expired at %s", deadlineStr),
			}, nil
		}
		if !approval.Approved {
			msg := "approval rejected by " + approval.By
			if r := strings.TrimSpace(approval.Reason); r != "" {
				msg += ": " + r
			}
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "Approval",
				Message: msg,
			}, nil
		}
		normBy := contract.NormalizeActor(approval.By)
		if normBy == "" {
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "ApprovalIdentityInvalid",
				Message: "approval signal actor is empty",
			}, nil
		}
		if contract.IsControllerActor(approval.By) {
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "ApprovalControllerImpersonation",
				Message: "controller identity is forbidden from approving",
			}, nil
		}
		normReq := contract.NormalizeActor(in.RequestedBy)
		if normReq == "" {
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "ApprovalIdentityInvalid",
				Message: "input.requestedBy is empty",
			}, nil
		}
		if normBy == normReq {
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "ApprovalSelfApproval",
				Message: fmt.Sprintf("self-approval forbidden: actor=%s", approval.By),
			}, nil
		}
		if approval.ProposalDigest == "" || approval.ProposalDigest != proposal.Digest {
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "Approval",
				Message: fmt.Sprintf("approval digest mismatch: got %q want %q", approval.ProposalDigest, proposal.Digest),
			}, nil
		}
		if approval.PreviewDigest == "" || approval.PreviewDigest != previewDigest {
			return approvalOutcome{
				Phase:   "Denied",
				Step:    "ApprovalPreviewMismatch",
				Message: fmt.Sprintf("preview digest mismatch: got %q want %q", approval.PreviewDigest, previewDigest),
			}, nil
		}

		cancelTimer()
		record(fmt.Sprintf("approved by %s previewDigest=%s expiresAt=%s", approval.By, previewDigest, deadlineStr))
		return approvalOutcome{Approved: true}, nil
	}
}

func seal(ctx workflow.Context, act *Activities, in contract.Input, out contract.Output) (contract.Output, error) {
	var sealed contract.Output
	if err := workflow.ExecuteActivity(ctx, act.WriteEvidence, in, out).Get(ctx, &sealed); err != nil {
		return out, err
	}
	return sealed, nil
}

// toolActivityCtx builds bounded-retry activity options for tool queues.
func toolActivityCtx(ctx workflow.Context, queue string) workflow.Context {
	opts := workflow.ActivityOptions{
		StartToCloseTimeout: 120 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumAttempts: 3},
	}
	if queue != "" {
		opts.TaskQueue = queue
	}
	return workflow.WithActivityOptions(ctx, opts)
}
