package workflow

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"

	"envkernel.io/kernel/pkg/contract"
)

func signTestStopSignal(t *testing.T, key, wfID, pathRunID, by, reason string) contract.EmergencyStop {
	t.Helper()
	tag, err := contract.SignEmergencyStopSignal(key, contract.VerifyStopSignatureRequest{
		WorkflowID:  wfID,
		PathRunID:   pathRunID,
		RequestedBy: by,
		Reason:      reason,
	})
	if err != nil {
		t.Fatalf("sign test emergency stop signal: %v", err)
	}
	return contract.EmergencyStop{
		RequestedBy: by,
		Reason:      reason,
		Signature:   tag,
	}
}

func newStopTestEnv(t *testing.T) (*testsuite.TestWorkflowEnvironment, *Activities) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)
	t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())

	act := &Activities{}
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)
	env.RegisterActivity(act.VerifyEmergencyStopSignature)
	return env, act
}

func readSealedEvidenceJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read sealed evidence %s: %v", path, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal sealed evidence: %v", err)
	}
	return doc
}

// Bypass 1: Emergency stop guarantees Apply=0 across WaitingApproval,
// in-flight long ReadTool/AgentProposal activities, and non-approval pre-Apply.
func TestEmergencyStopPreApplyGuaranteesZeroApply(t *testing.T) {
	t.Run("WaitingApproval emergency stop (including human submitter self-stop) cancels timer and seals Cancelled with Apply=0", func(t *testing.T) {
		for _, actor := range []string{"demo-human", "alice"} {
			t.Run("actor="+actor, func(t *testing.T) {
				env, act := newStopTestEnv(t)
				env.RegisterActivity(act.AgentProposal)
				applyCalls := 0
				env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
					applyCalls++
					return contract.ApplyResult{Revision: "must-not-run"}, nil
				}, activity.RegisterOptions{Name: contract.ActivityApply})

				in := baseApprovalTestInput(t, "wf-stop-waiting-"+actor)
				env.RegisterDelayedCallback(func() {
					_ = queryWaitingState(t, env)
					sig := signTestStopSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, actor, "abort risky rollout")
					env.SignalWorkflow(contract.EmergencyStopSignal, sig)
				}, time.Second)

				env.ExecuteWorkflow(PathRunWorkflow, in)
				if err := env.GetWorkflowError(); err != nil {
					t.Fatalf("workflow error: %v", err)
				}
				var out contract.Output
				if err := env.GetWorkflowResult(&out); err != nil {
					t.Fatal(err)
				}
				if out.Phase != "Cancelled" || out.CancelStep != "EmergencyStopped" || applyCalls != 0 {
					t.Fatalf("expected Cancelled/EmergencyStopped and apply=0, got phase=%s step=%s apply=%d", out.Phase, out.CancelStep, applyCalls)
				}
				if out.EmergencyStop == nil || out.EmergencyStop.RequestedBy != actor || out.EmergencyStop.ApplyDispatched || out.EmergencyStop.Applied || out.EmergencyStop.CompensationStatus != contract.CompensationNotNeeded {
					t.Fatalf("unexpected EmergencyStop record: %+v", out.EmergencyStop)
				}
				doc := readSealedEvidenceJSON(t, out.Evidence)
				if doc["phase"] != "Cancelled" || doc["emergencyStop"] == nil {
					t.Fatalf("sealed evidence missing Cancelled/emergencyStop: %+v", doc)
				}
			})
		}
	})

	t.Run("in-flight slow ReadTool and AgentProposal abandoned immediately after MAC verification with Apply=0", func(t *testing.T) {
		for _, targetStep := range []string{"read-cfg", "AgentProposal"} {
			t.Run(targetStep, func(t *testing.T) {
				env, act := newStopTestEnv(t)
				applyCalls := 0
				env.RegisterActivityWithOptions(func(ctx context.Context, _ contract.Input, _ contract.StepSpec) (contract.ReadResult, error) {
					if targetStep == "read-cfg" {
						select {
						case <-ctx.Done():
							return contract.ReadResult{}, ctx.Err()
						case <-time.After(10 * time.Second):
						}
					}
					data := "timeout_ms: 30000\n"
					return contract.ReadResult{Summary: "cfg", Data: data, Digest: contract.BytesDigest([]byte(data))}, nil
				}, activity.RegisterOptions{Name: contract.ActivityRead})

				env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, attempt int, _ string) (contract.Proposal, error) {
					if targetStep == "AgentProposal" {
						select {
						case <-ctx.Done():
							return contract.Proposal{}, ctx.Err()
						case <-time.After(10 * time.Second):
						}
					}
					return act.MockAgentProposal(ctx, in, attempt)
				}, activity.RegisterOptions{Name: "AgentProposal"})

				env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
					applyCalls++
					return contract.ApplyResult{Revision: "must-not-run"}, nil
				}, activity.RegisterOptions{Name: contract.ActivityApply})

				in := baseApprovalTestInput(t, "wf-stop-inflight-"+targetStep)
				in.Steps = append([]contract.StepSpec{{Name: "read-cfg", Type: contract.StepTypeReadTool, Ref: "rd"}}, in.Steps...)

				env.RegisterDelayedCallback(func() {
					sig := signTestStopSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, "demo-human", "model hung")
					env.SignalWorkflow(contract.EmergencyStopSignal, sig)
				}, 50*time.Millisecond)

				env.ExecuteWorkflow(PathRunWorkflow, in)
				if err := env.GetWorkflowError(); err != nil {
					t.Fatalf("workflow error: %v", err)
				}
				var out contract.Output
				if err := env.GetWorkflowResult(&out); err != nil {
					t.Fatal(err)
				}
				if out.Phase != "Cancelled" || applyCalls != 0 || out.EmergencyStop == nil || out.EmergencyStop.StoppedAtStep != targetStep {
					t.Fatalf("expected Cancelled at %s with apply=0, got phase=%s apply=%d stop=%+v", targetStep, out.Phase, applyCalls, out.EmergencyStop)
				}
			})
		}
	})

	t.Run("non-approval path stopped right before StepTypeTool guarantees Apply=0", func(t *testing.T) {
		env, act := newStopTestEnv(t)
		env.RegisterActivity(act.AgentProposal)
		applyCalls := 0
		env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
			applyCalls++
			return contract.ApplyResult{Revision: "must-not-run"}, nil
		}, activity.RegisterOptions{Name: contract.ActivityApply})

		in := baseApprovalTestInput(t, "wf-stop-noapproval")
		in.Environment = "staging"
		in.Risk = "Medium"
		in.Steps = []contract.StepSpec{
			{Name: "propose", Type: contract.StepTypeAgent},
			{Name: "gate", Type: contract.StepTypeGate},
			{Name: "apply", Type: contract.StepTypeTool, Ref: "git-config-rollback"},
		}
		// Queue valid stop signal at t=0 so it races right ahead of progression.
		env.RegisterDelayedCallback(func() {
			sig := signTestStopSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, "demo-human", "abort staging")
			env.SignalWorkflow(contract.EmergencyStopSignal, sig)
		}, 0)

		env.ExecuteWorkflow(PathRunWorkflow, in)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatal(err)
		}
		if out.Phase != "Cancelled" || applyCalls != 0 {
			t.Fatalf("expected Cancelled and apply=0, got phase=%s apply=%d", out.Phase, applyCalls)
		}
	})
}

// Bypass 2: Race closure — Approved vs EmergencyStop same-tick race, Apply
// already in-flight, and Verify in-flight with Compensate declared/undeclared/failed.
func TestEmergencyStopRacesAndPostApplyCompensation(t *testing.T) {
	t.Run("same-tick Approved=true vs EmergencyStop race: EmergencyStop always wins with Apply=0", func(t *testing.T) {
		for _, approvalFirst := range []bool{true, false} {
			name := "stop-then-approve"
			if approvalFirst {
				name = "approve-then-stop"
			}
			t.Run(name, func(t *testing.T) {
				env, act := newStopTestEnv(t)
				env.RegisterActivity(act.AgentProposal)
				applyCalls := 0
				env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
					applyCalls++
					return contract.ApplyResult{Revision: "must-not-run"}, nil
				}, activity.RegisterOptions{Name: contract.ActivityApply})

				in := baseApprovalTestInput(t, "wf-race-"+name)
				env.RegisterDelayedCallback(func() {
					st := queryWaitingState(t, env)
					appSig := signTestSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, contract.Approval{
						Approved:       true,
						By:             "bob",
						Reason:         "looks good",
						ProposalDigest: st.ProposalDigest,
						PreviewDigest:  st.PreviewDigest,
						ExpiresAt:      st.ApprovalExpiresAt,
					})
					stopSig := signTestStopSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, "demo-human", "emergency stop wins")
					if approvalFirst {
						env.SignalWorkflow(contract.ApprovalSignal, appSig)
						env.SignalWorkflow(contract.EmergencyStopSignal, stopSig)
					} else {
						env.SignalWorkflow(contract.EmergencyStopSignal, stopSig)
						env.SignalWorkflow(contract.ApprovalSignal, appSig)
					}
				}, time.Second)

				env.ExecuteWorkflow(PathRunWorkflow, in)
				if err := env.GetWorkflowError(); err != nil {
					t.Fatal(err)
				}
				var out contract.Output
				if err := env.GetWorkflowResult(&out); err != nil {
					t.Fatal(err)
				}
				if out.Phase != "Cancelled" || applyCalls != 0 {
					t.Fatalf("emergency stop must win same-tick race (%s): got phase=%s apply=%d history=%v", name, out.Phase, applyCalls, out.History)
				}
			})
		}
	})

	t.Run("Apply already in flight awaits Apply and runs Compensate according to declaration", func(t *testing.T) {
		cases := []struct {
			name           string
			compensateDecl bool
			compensateOK   bool
			wantCancelStep string
			wantCompStatus string
			wantCompCalls  int
			wantCompRev    string
		}{
			{"declared and succeeds", true, true, "EmergencyStoppedCompensated", contract.CompensationSucceeded, 1, "rev-revert-1"},
			{"declared and fails", true, false, "EmergencyStopCompensateFailed", contract.CompensationFailed, 1, ""},
			{"not declared", false, false, "EmergencyStoppedAfterApply", contract.CompensationNotDeclared, 0, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				env, act := newStopTestEnv(t)
				env.RegisterActivity(act.AgentProposal)
				applyCalls, compCalls := 0, 0

				env.RegisterActivityWithOptions(func(_ context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
					applyCalls++
					time.Sleep(80 * time.Millisecond)
					return contract.ApplyResult{Revision: "rev-applied-1", Operation: in.PathRunID + ":" + p.Digest}, nil
				}, activity.RegisterOptions{Name: contract.ActivityApply})

				env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
					t.Fatal("Verify must not be scheduled when stop arrived during Apply")
					return contract.VerifyResult{}, nil
				}, activity.RegisterOptions{Name: contract.ActivityVerify})

				env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult, contract.VerifyResult) (contract.CompensateResult, error) {
					compCalls++
					if tc.compensateOK {
						return contract.CompensateResult{OK: true, Detail: "reverted", Revision: tc.wantCompRev}, nil
					}
					return contract.CompensateResult{OK: false, Detail: "revert conflict"}, nil
				}, activity.RegisterOptions{Name: contract.ActivityCompensate})

				in := baseApprovalTestInput(t, "wf-apply-inflight-"+strings.ReplaceAll(tc.name, " ", "-"))
				in.Environment = "staging"
				in.Risk = "Medium"
				in.CompensateDeclared = tc.compensateDecl
				in.Steps = []contract.StepSpec{
					{Name: "propose", Type: contract.StepTypeAgent},
					{Name: "gate", Type: contract.StepTypeGate},
					{Name: "apply", Type: contract.StepTypeTool, Ref: "git-config-rollback"},
					{Name: "verify", Type: contract.StepTypeVerify},
					{Name: "compensate", Type: contract.StepTypeCompensate},
				}

				// Inject stop signal while Apply is sleeping in flight.
				env.RegisterDelayedCallback(func() {
					sig := signTestStopSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, "demo-human", "stop during apply")
					env.SignalWorkflow(contract.EmergencyStopSignal, sig)
				}, 20*time.Millisecond)

				env.ExecuteWorkflow(PathRunWorkflow, in)
				if err := env.GetWorkflowError(); err != nil {
					t.Fatal(err)
				}
				var out contract.Output
				if err := env.GetWorkflowResult(&out); err != nil {
					t.Fatal(err)
				}
				if out.Phase != "Cancelled" || out.CancelStep != tc.wantCancelStep || applyCalls != 1 || compCalls != tc.wantCompCalls {
					t.Fatalf("got phase=%s step=%s apply=%d comp=%d; want Cancelled/%s apply=1 comp=%d",
						out.Phase, out.CancelStep, applyCalls, compCalls, tc.wantCancelStep, tc.wantCompCalls)
				}
				if out.EmergencyStop == nil || !out.EmergencyStop.ApplyDispatched || !out.EmergencyStop.Applied ||
					out.EmergencyStop.AppliedRevision != "rev-applied-1" ||
					out.EmergencyStop.CompensationStatus != tc.wantCompStatus ||
					out.EmergencyStop.CompensateRevision != tc.wantCompRev {
					t.Fatalf("unexpected EmergencyStop record: %+v", out.EmergencyStop)
				}
			})
		}
	})

	t.Run("Verify in-flight cancelled immediately and triggers Compensate; post-Apply forged flood ignored", func(t *testing.T) {
		// 1. Valid stop during Verify cancels Verify and compensates.
		env, act := newStopTestEnv(t)
		env.RegisterActivity(act.AgentProposal)
		compCalls := 0
		env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
			return contract.ApplyResult{Revision: "rev-v1"}, nil
		}, activity.RegisterOptions{Name: contract.ActivityApply})
		env.RegisterActivityWithOptions(func(ctx context.Context, _ contract.Input, _ contract.Proposal, _ contract.ApplyResult) (contract.VerifyResult, error) {
			select {
			case <-ctx.Done():
				return contract.VerifyResult{}, ctx.Err()
			case <-time.After(10 * time.Second):
				return contract.VerifyResult{OK: true}, nil
			}
		}, activity.RegisterOptions{Name: contract.ActivityVerify})
		env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult, contract.VerifyResult) (contract.CompensateResult, error) {
			compCalls++
			return contract.CompensateResult{OK: true, Detail: "reverted during verify", Revision: "rev-revert-v1"}, nil
		}, activity.RegisterOptions{Name: contract.ActivityCompensate})

		in := baseApprovalTestInput(t, "wf-verify-stop")
		in.Environment = "staging"
		in.Risk = "Medium"
		in.CompensateDeclared = true
		in.Steps = []contract.StepSpec{
			{Name: "propose", Type: contract.StepTypeAgent},
			{Name: "gate", Type: contract.StepTypeGate},
			{Name: "apply", Type: contract.StepTypeTool, Ref: "git-config-rollback"},
			{Name: "verify", Type: contract.StepTypeVerify},
			{Name: "compensate", Type: contract.StepTypeCompensate},
		}
		env.RegisterDelayedCallback(func() {
			sig := signTestStopSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, "demo-human", "abort verify")
			env.SignalWorkflow(contract.EmergencyStopSignal, sig)
		}, 40*time.Millisecond)

		env.ExecuteWorkflow(PathRunWorkflow, in)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatal(err)
		}
		if out.Phase != "Cancelled" || out.CancelStep != "EmergencyStoppedCompensated" || compCalls != 1 || out.EmergencyStop.StoppedAtStep != "Verify" {
			t.Fatalf("unexpected Verify stop result: phase=%s step=%s comp=%d stop=%+v", out.Phase, out.CancelStep, compCalls, out.EmergencyStop)
		}

		// 2. 10 forged stop signals during Verify must NOT cancel Verify or trigger Compensate.
		env2, act2 := newStopTestEnv(t)
		env2.RegisterActivity(act2.AgentProposal)
		compCalls2 := 0
		env2.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
			return contract.ApplyResult{Revision: "rev-v2"}, nil
		}, activity.RegisterOptions{Name: contract.ActivityApply})
		env2.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
			time.Sleep(80 * time.Millisecond)
			return contract.VerifyResult{OK: true, Detail: "metrics healthy"}, nil
		}, activity.RegisterOptions{Name: contract.ActivityVerify})
		env2.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult, contract.VerifyResult) (contract.CompensateResult, error) {
			compCalls2++
			return contract.CompensateResult{OK: true}, nil
		}, activity.RegisterOptions{Name: contract.ActivityCompensate})

		in2 := in
		in2.PathRunID = "wf-verify-forged-flood"
		in2.EvidenceDir = t.TempDir()
		env2.RegisterDelayedCallback(func() {
			for i := 0; i < 10; i++ {
				env2.SignalWorkflow(contract.EmergencyStopSignal, contract.EmergencyStop{
					RequestedBy: "attacker",
					Reason:      "force git revert via forged flood",
					Signature:   "hmac-sha256:" + strings.Repeat("0", 64),
				})
			}
		}, 20*time.Millisecond)

		env2.ExecuteWorkflow(PathRunWorkflow, in2)
		if err := env2.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		var out2 contract.Output
		if err := env2.GetWorkflowResult(&out2); err != nil {
			t.Fatal(err)
		}
		if out2.Phase != "Succeeded" || compCalls2 != 0 {
			t.Fatalf("forged post-Apply stop flood must never abort Verify or trigger Compensate: phase=%s comp=%d", out2.Phase, compCalls2)
		}
	})
}

// Bypass 5: Forged emergency_stop signals do not cancel in-flight LLM/Read
// activities (verify-before-cancel DoS defense), >8 triggers flood denial,
// and controller identity is rejected even with a valid HMAC signature.
func TestEmergencyStopForgedDoSDefenseAndControllerImpersonation(t *testing.T) {
	t.Run("3 forged stop signals during in-flight AgentProposal do NOT cancel activity and leak zero attacker text", func(t *testing.T) {
		env, act := newStopTestEnv(t)
		const attackerBy = "attacker-stop-actor-payload"
		const attackerReason = "attacker-stop-reason-injection"

		agentCalls := 0
		agentWasCancelled := false
		env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, attempt int, _ string) (contract.Proposal, error) {
			agentCalls++
			select {
			case <-ctx.Done():
				agentWasCancelled = true
				return contract.Proposal{}, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
			return act.MockAgentProposal(ctx, in, attempt)
		}, activity.RegisterOptions{Name: "AgentProposal"})

		applyCalls := 0
		env.RegisterActivityWithOptions(func(_ context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
			applyCalls++
			return contract.ApplyResult{Revision: "rev-ok", Operation: in.PathRunID + ":" + p.Digest}, nil
		}, activity.RegisterOptions{Name: contract.ActivityApply})
		env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
			return contract.VerifyResult{OK: true}, nil
		}, activity.RegisterOptions{Name: contract.ActivityVerify})

		in := baseApprovalTestInput(t, "wf-forged-inflight-3")
		env.RegisterDelayedCallback(func() {
			for i := 0; i < 3; i++ {
				env.SignalWorkflow(contract.EmergencyStopSignal, contract.EmergencyStop{
					RequestedBy: attackerBy,
					Reason:      attackerReason,
					Signature:   "hmac-sha256:" + strings.Repeat("a", 64),
				})
			}
		}, 20*time.Millisecond)
		env.RegisterDelayedCallback(func() {
			signalApprovalWithQueriedDigest(t, env, in.PathRunID, "bob", "approved after forged stop attempts")
		}, 2*time.Second)

		env.ExecuteWorkflow(PathRunWorkflow, in)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatal(err)
		}
		if agentWasCancelled || agentCalls != 1 || out.Phase != "Succeeded" || applyCalls != 1 {
			t.Fatalf("forged stop signals interrupted AgentProposal: cancelled=%v agentCalls=%d phase=%s apply=%d",
				agentWasCancelled, agentCalls, out.Phase, applyCalls)
		}
		rawEv, err := os.ReadFile(out.Evidence)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawEv), attackerBy) || strings.Contains(string(rawEv), attackerReason) {
			t.Fatalf("evidence leaked attacker-controlled invalid signal fields:\n%s", string(rawEv))
		}
		if !strings.Contains(strings.Join(out.History, "\n"), "ignored invalid emergency stop signal count=3 reason=signature_mismatch") {
			t.Fatalf("missing bounded invalid emergency stop audit entry: %v", out.History)
		}
	})

	t.Run("9 forged pre-Apply stop signals fail closed with EmergencyStopSignalFlood and Apply=0", func(t *testing.T) {
		env, act := newStopTestEnv(t)
		env.RegisterActivity(act.AgentProposal)
		applyCalls := 0
		env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
			applyCalls++
			return contract.ApplyResult{Revision: "must-not-run"}, nil
		}, activity.RegisterOptions{Name: contract.ActivityApply})

		in := baseApprovalTestInput(t, "wf-stop-flood-9")
		env.RegisterDelayedCallback(func() {
			_ = queryWaitingState(t, env)
			for i := 0; i < contract.MaxInvalidSignals+1; i++ {
				env.SignalWorkflow(contract.EmergencyStopSignal, contract.EmergencyStop{
					RequestedBy: "spammer",
					Reason:      "flood",
					Signature:   "hmac-sha256:" + strings.Repeat("b", 64),
				})
			}
		}, time.Second)

		env.ExecuteWorkflow(PathRunWorkflow, in)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatal(err)
		}
		if out.Phase != "Denied" || out.CancelStep != "EmergencyStopSignalFlood" || applyCalls != 0 {
			t.Fatalf("expected Denied/EmergencyStopSignalFlood and apply=0, got phase=%s step=%s apply=%d", out.Phase, out.CancelStep, applyCalls)
		}
	})

	t.Run("controller identity with valid HMAC signature on emergency_stop is rejected", func(t *testing.T) {
		for _, actor := range []string{
			contract.ControllerActor,
			" ENVKernel-Controller ",
			"system:serviceaccount:envkernel-system:envkernel-controller",
		} {
			t.Run(strings.TrimSpace(actor), func(t *testing.T) {
				env, act := newStopTestEnv(t)
				env.RegisterActivity(act.AgentProposal)
				applyCalls := 0
				env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
					applyCalls++
					return contract.ApplyResult{Revision: "must-not-run"}, nil
				}, activity.RegisterOptions{Name: contract.ActivityApply})

				in := baseApprovalTestInput(t, "wf-stop-ctrl-imp")
				env.RegisterDelayedCallback(func() {
					_ = queryWaitingState(t, env)
					sig := signTestStopSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, actor, "controller impersonation")
					env.SignalWorkflow(contract.EmergencyStopSignal, sig)
				}, time.Second)

				env.ExecuteWorkflow(PathRunWorkflow, in)
				if err := env.GetWorkflowError(); err != nil {
					t.Fatal(err)
				}
				var out contract.Output
				if err := env.GetWorkflowResult(&out); err != nil {
					t.Fatal(err)
				}
				if out.Phase != "Denied" || out.CancelStep != "EmergencyStopControllerImpersonation" || applyCalls != 0 {
					t.Fatalf("expected Denied/EmergencyStopControllerImpersonation and apply=0, got phase=%s step=%s apply=%d", out.Phase, out.CancelStep, applyCalls)
				}
			})
		}
	})
}
