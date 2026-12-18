package workflow

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// PathRunWorkflow is the durable Golden Path execution:
// agent proposal -> Cedar/Gate -> (correction loop | approval signal) ->
// idempotent git rollback activity -> verify -> evidence.
// Temporal owns waiting/retry/recovery; the workflow code stays deterministic
// and all side effects live in activities.
func PathRunWorkflow(ctx workflow.Context, in Input) (Output, error) {
	state := State{Phase: "Running", Step: "AgentProposal"}
	_ = workflow.SetQueryHandler(ctx, StatusQuery, func() (State, error) { return state, nil })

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

	out := Output{PathRunID: in.PathRunID}
	record := func(s string) {
		out.History = append(out.History, s)
		state.History = out.History
	}

	proposalCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 180 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2,
			MaximumAttempts:    2,
		},
	})

	var proposal Proposal
	approved := false
	feedback := ""
	for attempt := 1; attempt <= 3; attempt++ {
		state.Step = "AgentProposal"
		if err := workflow.ExecuteActivity(proposalCtx, act.AgentProposal, in, attempt, feedback).Get(ctx, &proposal); err != nil {
			return out, err
		}
		record("proposal attempt=" + itoa(attempt) + " source=" + proposal.Source + " digest=" + proposal.Digest)

		state.Step = "Gate"
		var gate GateResult
		if err := workflow.ExecuteActivity(ctx, act.CedarEvaluate, in, proposal, approved).Get(ctx, &gate); err != nil {
			return out, err
		}
		record("gate=" + gate.Decision)

		switch gate.Decision {
		case "Allow":
			goto execute
		case "Deny":
			out.Phase = "Denied"
			state.Phase = "Denied"
			state.Step = "Gate"
			return seal(ctx, &act, in, out)
		case "RejectWithFeedback":
			feedback = ""
			for _, r := range gate.Reasons {
				feedback += r + "; "
			}
			if proposal.Summary != "" {
				feedback += proposal.Summary
			}
			record("gate feedback: " + feedback)
			continue
		case "RequireApproval":
			state.Phase = "WaitingApproval"
			state.Step = "Approval"
			record("waiting approval signal")
			var approval Approval
			workflow.GetSignalChannel(ctx, ApprovalSignal).Receive(ctx, &approval)
			if !approval.Approved {
				out.Phase = "Denied"
				state.Phase = "Denied"
				record("approval rejected by " + approval.By)
				return seal(ctx, &act, in, out)
			}
			approved = true
			state.Phase = "Running"
			record("approved by " + approval.By)
			// Re-evaluate Cedar with approved=true before executing.
			var gate2 GateResult
			if err := workflow.ExecuteActivity(ctx, act.CedarEvaluate, in, proposal, approved).Get(ctx, &gate2); err != nil {
				return out, err
			}
			record("gate after approval=" + gate2.Decision)
			if gate2.Decision != "Allow" {
				out.Phase = "Denied"
				state.Phase = "Denied"
				return seal(ctx, &act, in, out)
			}
			goto execute
		}
	}
	out.Phase = "Failed"
	state.Phase = "Failed"
	record("correction attempts exhausted")
	return seal(ctx, &act, in, out)

execute:
	state.Step = "GitRollback"
	var apply ApplyResult
	if err := workflow.ExecuteActivity(ctx, act.GitRollback, in, proposal).Get(ctx, &apply); err != nil {
		return out, err
	}
	out.Commit = apply.Commit
	out.Duplicate = apply.Duplicate
	record("git rollback commit=" + apply.Commit)

	state.Step = "Verify"
	var ok bool
	if err := workflow.ExecuteActivity(ctx, act.Verify, in, proposal, apply).Get(ctx, &ok); err != nil || !ok {
		out.Phase = "Failed"
		state.Phase = "Failed"
		record("verify failed")
		return seal(ctx, &act, in, out)
	}
	record("verify ok: content matches, operation commit count=1")
	out.Phase = "Succeeded"
	state.Phase = "Succeeded"
	state.Step = "EvidenceSealed"
	return seal(ctx, &act, in, out)
}

func seal(ctx workflow.Context, act *Activities, in Input, out Output) (Output, error) {
	var sealed Output
	if err := workflow.ExecuteActivity(ctx, act.WriteEvidence, in, out).Get(ctx, &sealed); err != nil {
		return out, err
	}
	return sealed, nil
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := ""
	for i > 0 {
		digits = string(rune('0'+i%10)) + digits
		i /= 10
	}
	return digits
}
