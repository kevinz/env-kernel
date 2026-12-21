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
		record("digest locked goldenPath=" + in.LockedGoldenPathDigest +
			" policy=" + in.LockedPolicyDigest +
			" toolAdapter=" + in.ToolAdapter + " toolTaskQueue=" + in.ToolTaskQueue)
	}

	proposal, proceed, err := resolveApprovedProposal(ctx, &act, in, &state, record)
	if err != nil {
		return out, err
	}
	if !proceed {
		out.Phase = state.Phase
		return seal(ctx, &act, in, out)
	}

	state.Step = "ToolApply"
	// Tool adapter extension point: apply/verify activities may live on
	// an extension worker's own task queue (same activity contract:
	// generic Apply/Verify names, idempotent by operation ID). Proposal,
	// gate, approval and evidence stay on the kernel queue.
	toolCtx := ctx
	if in.ToolTaskQueue != "" {
		toolCtx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			TaskQueue:           in.ToolTaskQueue,
			StartToCloseTimeout: 60 * time.Second,
			RetryPolicy: &temporal.RetryPolicy{
				InitialInterval:    time.Second,
				BackoffCoefficient: 2,
				MaximumAttempts:    3,
			},
		})
	}
	var apply contract.ApplyResult
	if err := workflow.ExecuteActivity(toolCtx, contract.ActivityApply, in, proposal).Get(ctx, &apply); err != nil {
		return out, err
	}
	out.Revision = apply.Revision
	out.Duplicate = apply.Duplicate
	record("tool apply revision=" + apply.Revision)

	state.Step = "Verify"
	var ok bool
	if err := workflow.ExecuteActivity(toolCtx, contract.ActivityVerify, in, proposal, apply).Get(ctx, &ok); err != nil || !ok {
		out.Phase = "Failed"
		state.Phase = "Failed"
		record("verify failed")
		return seal(ctx, &act, in, out)
	}
	record("verify ok: target state matches proposal, operation applied once")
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
		record("proposal attempt=" + strconv.Itoa(attempt) + " source=" + proposal.Source + " digest=" + proposal.Digest)

		state.Step = "Gate"
		var gate contract.GateResult
		if err := workflow.ExecuteActivity(ctx, act.CedarEvaluate, in, proposal, approved).Get(ctx, &gate); err != nil {
			return contract.Proposal{}, false, err
		}
		record(formatGateRecord("gate", gate))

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
			record("waiting approval signal")
			var approval contract.Approval
			workflow.GetSignalChannel(ctx, contract.ApprovalSignal).Receive(ctx, &approval)
			if !approval.Approved {
				state.Phase = "Denied"
				record("approval rejected by " + approval.By)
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
