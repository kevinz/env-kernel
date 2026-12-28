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

// PathRunWorkflow is the durable Golden Path execution:
// agent proposal -> Cedar/Gate -> (correction loop | approval signal) ->
// idempotent tool apply activity -> verify -> evidence.
// Temporal owns waiting/retry/recovery; the workflow code stays deterministic
// and all side effects live in activities.
func PathRunWorkflow(ctx workflow.Context, in contract.Input) (contract.Output, error) {
	state := contract.State{Phase: "Running", Step: "AgentProposal"}
	if err := workflow.SetQueryHandler(ctx, contract.StatusQuery, func() (contract.State, error) {
		return state, nil
	}); err != nil {
		return contract.Output{PathRunID: in.PathRunID}, err
	}

	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)
	act := Activities{}

	out := contract.Output{PathRunID: in.PathRunID}
	record := func(s string) {
		out.History = append(out.History, s)
		state.History = out.History
	}

	if in.LockedGoldenPathDigest != "" {
		msg := "digest locked goldenPath=" + in.LockedGoldenPathDigest +
			" policy=" + in.LockedPolicyDigest +
			" toolAdapter=" + in.ToolAdapter + " toolTaskQueue=" + in.ToolTaskQueue
		if in.ToolGrant != "" {
			msg += " toolGrant=" + in.ToolGrant
		}
		record(msg)
	} else if in.ToolGrant != "" {
		record("toolGrant=" + in.ToolGrant)
	}

	recordDecision := func(rec contract.PolicyDecisionRecord) {
		out.PolicyDecisions = append(out.PolicyDecisions, rec)
	}

	proposal, proceed, err := resolveApprovedProposal(ctx, &act, in, &state, record, recordDecision)
	if err != nil {
		return out, err
	}
	if !proceed {
		out.Phase = state.Phase
		return seal(ctx, &act, in, out)
	}

	// Recompute canonical ProposalDigest immediately before Apply as defense
	// in depth across activity/signal boundaries.
	expectedDigest := contract.ProposalDigest(in, proposal)
	if proposal.Digest == "" || proposal.Digest != expectedDigest {
		record(fmt.Sprintf("proposal digest mismatch before apply: got %q want %q", proposal.Digest, expectedDigest))
		out.Phase = "Denied"
		state.Phase = "Denied"
		state.Step = "ProposalDigestCheck"
		return seal(ctx, &act, in, out)
	}

	state.Step = "ToolApply"
	// Enforce CredentialBroker preconditions before dispatching Apply (ADR-0006):
	// ToolGrant must precede any brokered credential request, and the spec must
	// satisfy platform baseline constraints (non-wildcard scopes, TTL ceiling).
	if in.Credential != nil && in.Credential.Required {
		if strings.TrimSpace(in.ToolGrant) == "" {
			record("credential broker denied: toolGrant missing")
			out.Phase = "Denied"
			state.Phase = "Denied"
			state.Step = "CredentialBroker"
			return seal(ctx, &act, in, out)
		}
		if err := in.Credential.Validate(); err != nil {
			record("credential broker denied: " + err.Error())
			out.Phase = "Denied"
			state.Phase = "Denied"
			state.Step = "CredentialBroker"
			return seal(ctx, &act, in, out)
		}
	}
	// Tool adapter extension point: apply/verify/compensate activities may
	// live on an extension worker's own task queue (same activity contract:
	// generic Apply/Verify/Compensate names, idempotent by operation ID).
	// Proposal, gate, approval and evidence stay on the kernel queue.
	toolOpts := workflow.ActivityOptions{
		StartToCloseTimeout: 120 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    3,
		},
	}
	if in.ToolTaskQueue != "" {
		toolOpts.TaskQueue = in.ToolTaskQueue
	}
	toolCtx := workflow.WithActivityOptions(ctx, toolOpts)
	var apply contract.ApplyResult
	if err := workflow.ExecuteActivity(toolCtx, contract.ActivityApply, in, proposal).Get(ctx, &apply); err != nil {
		if in.Credential != nil && in.Credential.Required {
			record("credential broker failed: " + err.Error())
			out.Phase = "Failed"
			state.Phase = "Failed"
			state.Step = "CredentialBroker"
			return seal(ctx, &act, in, out)
		}
		return out, err
	}
	if apply.CredentialDenied != "" {
		record("credential broker denied: " + apply.CredentialDenied)
		out.Phase = "Denied"
		state.Phase = "Denied"
		state.Step = "CredentialBroker"
		return seal(ctx, &act, in, out)
	}
	if in.Credential != nil && in.Credential.Required {
		if apply.CredentialRef == nil || apply.CredentialRef.Ref == "" || apply.CredentialRef.Broker == "" || apply.CredentialRef.ExpiresAt.IsZero() {
			record("credential broker denied: executor returned no credential reference")
			out.Phase = "Denied"
			state.Phase = "Denied"
			state.Step = "CredentialBroker"
			return seal(ctx, &act, in, out)
		}
	}
	if apply.CredentialRef != nil {
		out.CredentialRef = apply.CredentialRef
		record(fmt.Sprintf("credential issued ref=%s broker=%s purpose=%s expiresAt=%s",
			apply.CredentialRef.Ref,
			apply.CredentialRef.Broker,
			apply.CredentialRef.Purpose,
			apply.CredentialRef.ExpiresAt.UTC().Format(time.RFC3339)))
	}
	out.Revision = apply.Revision
	out.Duplicate = apply.Duplicate
	record("tool apply revision=" + apply.Revision)

	state.Step = "Verify"
	var verify contract.VerifyResult
	verifyErr := workflow.ExecuteActivity(toolCtx, contract.ActivityVerify, in, proposal, apply).Get(ctx, &verify)
	for _, c := range verify.Checks {
		record(fmt.Sprintf("verify check name=%s expression=\"%s\" observed=%s threshold=\"%s\" passed=%t",
			c.Name, c.Expression, c.Observed, c.Threshold, c.Passed))
	}
	if verifyErr != nil || !verify.OK {
		detail := verify.Detail
		if verifyErr != nil {
			if detail != "" {
				detail += ": " + verifyErr.Error()
			} else {
				detail = verifyErr.Error()
			}
		}
		if detail == "" {
			detail = "verification returned not ok"
		}
		record("verify failed: " + detail)
		if in.CompensateDeclared {
			state.Step = "Compensate"
			var comp contract.CompensateResult
			compErr := workflow.ExecuteActivity(toolCtx, contract.ActivityCompensate, in, proposal, apply, verify).Get(ctx, &comp)
			if compErr != nil {
				compDetail := comp.Detail
				if compDetail != "" {
					compDetail += ": " + compErr.Error()
				} else {
					compDetail = compErr.Error()
				}
				record(fmt.Sprintf("compensate failed: %s revision=%s", compDetail, comp.Revision))
			} else if !comp.OK {
				compDetail := comp.Detail
				if compDetail == "" {
					compDetail = "compensation returned not ok"
				}
				record(fmt.Sprintf("compensate failed: %s revision=%s", compDetail, comp.Revision))
			} else {
				record(fmt.Sprintf("compensate ok: %s revision=%s", comp.Detail, comp.Revision))
			}
		} else {
			record("compensate not declared; verify failure is terminal")
		}
		out.Phase = "Failed"
		state.Phase = "Failed"
		return seal(ctx, &act, in, out)
	}
	okDetail := verify.Detail
	if okDetail == "" {
		okDetail = "target state matches proposal, operation applied once"
	}
	record("verify ok: " + okDetail)
	out.Phase = "Succeeded"
	state.Phase = "Succeeded"
	state.Step = "EvidenceSealed"
	return seal(ctx, &act, in, out)
}

func resolveApprovedProposal(
	ctx workflow.Context,
	act *Activities,
	in contract.Input,
	state *contract.State,
	record func(string),
	recordDecision func(contract.PolicyDecisionRecord),
) (contract.Proposal, bool, error) {
	proposalCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 180 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    2,
		},
	})

	var proposal contract.Proposal
	approved := false
	feedback := ""
	for attempt := 1; attempt <= maxProposalAttempts; attempt++ {
		state.Step = "AgentProposal"
		if err := workflow.ExecuteActivity(proposalCtx, act.AgentProposal, in, attempt, feedback).Get(ctx, &proposal); err != nil {
			return contract.Proposal{}, false, err
		}
		state.ProposalDigest = proposal.Digest
		record("proposal attempt=" + strconv.Itoa(attempt) + " source=" + proposal.Source + " digest=" + proposal.Digest)

		state.Step = "Gate"
		var gate contract.GateResult
		if err := workflow.ExecuteActivity(ctx, act.CedarEvaluate, in, proposal, approved).Get(ctx, &gate); err != nil {
			return contract.Proposal{}, false, err
		}
		record(formatGateRecord("gate", gate))
		recordDecision(newPolicyDecisionRecord(attempt, "pre-approval", in, proposal, approved, gate))

		switch gate.Decision {
		case "Allow":
			return proposal, true, nil
		case "Deny":
			state.Phase = "Denied"
			state.Step = "Gate"
			return contract.Proposal{}, false, nil
		case "RejectWithFeedback":
			feedback = strings.Join(gate.Reasons, "; ")
			record("gate feedback: " + feedback)
			continue
		case "RequireApproval":
			state.Phase = "WaitingApproval"
			state.Step = "Approval"
			state.ProposalDigest = proposal.Digest
			record("waiting approval signal")
			var approval contract.Approval
			cancelled := false
			sel := workflow.NewSelector(ctx)
			sel.AddReceive(workflow.GetSignalChannel(ctx, contract.ApprovalSignal), func(c workflow.ReceiveChannel, _ bool) {
				c.Receive(ctx, &approval)
			})
			sel.AddReceive(ctx.Done(), func(workflow.ReceiveChannel, bool) {
				cancelled = true
			})
			sel.Select(ctx)
			if cancelled {
				state.Phase = "Cancelled"
				state.Step = "Cancelled"
				record("workflow cancelled while waiting approval")
				return contract.Proposal{}, false, ctx.Err()
			}
			if !approval.Approved {
				state.Phase = "Denied"
				record("approval rejected by " + approval.By)
				return contract.Proposal{}, false, nil
			}
			if proposal.Digest == "" || approval.ProposalDigest == "" || approval.ProposalDigest != proposal.Digest {
				state.Phase = "Denied"
				record(fmt.Sprintf("approval digest mismatch: got %q want %q", approval.ProposalDigest, proposal.Digest))
				return contract.Proposal{}, false, nil
			}
			approved = true
			state.Phase = "Running"
			record("approved by " + approval.By)
			// Re-evaluate Cedar with approved=true before executing.
			var gate2 contract.GateResult
			if err := workflow.ExecuteActivity(ctx, act.CedarEvaluate, in, proposal, approved).Get(ctx, &gate2); err != nil {
				return contract.Proposal{}, false, err
			}
			record(formatGateRecord("gate after approval", gate2))
			recordDecision(newPolicyDecisionRecord(attempt, "post-approval", in, proposal, approved, gate2))
			if gate2.Decision != "Allow" {
				state.Phase = "Denied"
				return contract.Proposal{}, false, nil
			}
			return proposal, true, nil
		default:
			state.Phase = "Denied"
			state.Step = "Gate"
			record("gate unknown decision (fail-closed): " + gate.Decision)
			return contract.Proposal{}, false, nil
		}
	}
	state.Phase = "Failed"
	record("correction attempts exhausted")
	return contract.Proposal{}, false, nil
}

func newPolicyDecisionRecord(attempt int, stage string, in contract.Input, p contract.Proposal, approved bool, gate contract.GateResult) contract.PolicyDecisionRecord {
	paths := make([]string, len(p.Files))
	copy(paths, p.Files)
	return contract.PolicyDecisionRecord{
		Attempt:      attempt,
		Stage:        stage,
		PolicyDigest: gate.PolicyDigest,
		Request: contract.PolicyEvalRequest{
			Principal:        in.Principal,
			Action:           "apply",
			ResourceKind:     in.ResourceKind,
			Resource:         in.Resource,
			Environment:      in.Environment,
			Risk:             in.Risk,
			Approved:         approved,
			ProposalComplete: p.Complete,
			FilesChanged:     len(p.Files),
			ChangedPaths:     paths,
		},
		Decision:           gate.Decision,
		Reasons:            gate.Reasons,
		MatchedPolicies:    gate.MatchedPolicies,
		EvalDurationMicros: gate.EvalDurationMicros,
	}
}

func formatGateRecord(label string, gate contract.GateResult) string {
	if len(gate.Reasons) == 0 {
		return fmt.Sprintf("%s=%s", label, gate.Decision)
	}
	return fmt.Sprintf("%s=%s reasons=[%s]", label, gate.Decision, strings.Join(gate.Reasons, "; "))
}

func seal(ctx workflow.Context, act *Activities, in contract.Input, out contract.Output) (contract.Output, error) {
	var sealed contract.Output
	if err := workflow.ExecuteActivity(ctx, act.WriteEvidence, in, out).Get(ctx, &sealed); err != nil {
		return out, err
	}
	return sealed, nil
}
