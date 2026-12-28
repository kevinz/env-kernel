package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"

	"envkernel.io/kernel/pkg/contract"
)

func baseApprovalTestInput(t *testing.T, id string) contract.Input {
	t.Helper()
	return contract.Input{
		PathRunID:       id,
		EvidenceDir:     t.TempDir(),
		Environment:     "prod",
		Risk:            "High",
		AgentProvider:   "mock",
		Principal:       "payment-prod/sre-agent",
		Resource:        "payment-config",
		ResourceKind:    "GitRepository",
		Tool:            "git-config-rollback",
		ToolAdapter:     "git-config-rollback",
		RequestedBy:     "alice",
		Steps:           standardWriteSteps("git-config-rollback"),
		ProposalTarget:  "config/payment.yaml",
		ProposalContent: "timeout_ms: 3000\nretries: 2\n",
		ProposalSummary: "rollback config",
	}
}

func newApprovalTestEnv(t *testing.T) (*testsuite.TestWorkflowEnvironment, *Activities, *int) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)
	t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())

	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)

	applyCalls := 0
	env.RegisterActivityWithOptions(func(_ context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		applyCalls++
		return contract.ApplyResult{Revision: "rev-ok", Operation: in.PathRunID + ":" + p.Digest}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
		return contract.VerifyResult{OK: true, Detail: "verified"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})
	return env, act, &applyCalls
}

func queryWaitingState(t *testing.T, env *testsuite.TestWorkflowEnvironment) contract.State {
	t.Helper()
	val, err := env.QueryWorkflow(contract.StatusQuery)
	if err != nil {
		t.Fatalf("query status: %v", err)
	}
	var st contract.State
	if err := val.Get(&st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if st.Phase != "WaitingApproval" || st.ProposalDigest == "" || st.PreviewDigest == "" || st.ApprovalExpiresAt == "" || st.ProposalPreview == nil {
		t.Fatalf("incomplete WaitingApproval state: %+v", st)
	}
	return st
}

func signTestSignal(t *testing.T, key, wfID, pathRunID string, sig contract.Approval) contract.Approval {
	t.Helper()
	tag, err := contract.SignApprovalSignal(key, contract.VerifySignatureRequest{
		WorkflowID:     wfID,
		PathRunID:      pathRunID,
		Approved:       sig.Approved,
		By:             sig.By,
		ProposalDigest: sig.ProposalDigest,
		PreviewDigest:  sig.PreviewDigest,
		ExpiresAt:      sig.ExpiresAt,
	})
	if err != nil {
		t.Fatalf("sign test signal: %v", err)
	}
	sig.Signature = tag
	return sig
}

func TestApprovalTTLExpiryDeniedWithZeroApply(t *testing.T) {
	t.Run("24h default expires via timer auto-skip with Apply=0", func(t *testing.T) {
		env, _, applyCalls := newApprovalTestEnv(t)
		in := baseApprovalTestInput(t, "wf-ttl-expire")
		env.ExecuteWorkflow(PathRunWorkflow, in)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatalf("workflow error: %v", err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatal(err)
		}
		if out.Phase != "Denied" || *applyCalls != 0 {
			t.Fatalf("expected Denied and apply=0, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
		}
		if !strings.Contains(strings.Join(out.History, "\n"), "approval TTL expired") {
			t.Fatalf("expected expiry history entry, got %v", out.History)
		}
	})

	t.Run("valid approval at ttl-1s succeeds", func(t *testing.T) {
		env, _, applyCalls := newApprovalTestEnv(t)
		in := baseApprovalTestInput(t, "wf-ttl-before")
		in.ApprovalTTL = 10 * time.Minute
		env.RegisterDelayedCallback(func() {
			signalApprovalWithQueriedDigest(t, env, in.PathRunID, "bob", "in time")
		}, 9*time.Minute+59*time.Second)
		env.ExecuteWorkflow(PathRunWorkflow, in)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatalf("workflow error: %v", err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatal(err)
		}
		if out.Phase != "Succeeded" || *applyCalls != 1 {
			t.Fatalf("expected Succeeded and apply=1, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
		}
	})

	t.Run("signal arriving at exact deadline rejected", func(t *testing.T) {
		env, _, applyCalls := newApprovalTestEnv(t)
		in := baseApprovalTestInput(t, "wf-ttl-exact")
		in.ApprovalTTL = 5 * time.Minute
		env.RegisterDelayedCallback(func() {
			st := queryWaitingState(t, env)
			sig := signTestSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, contract.Approval{
				Approved:       true,
				By:             "bob",
				Reason:         "too late",
				ProposalDigest: st.ProposalDigest,
				PreviewDigest:  st.PreviewDigest,
				ExpiresAt:      st.ApprovalExpiresAt,
			})
			env.SignalWorkflow(contract.ApprovalSignal, sig)
		}, 5*time.Minute)
		env.ExecuteWorkflow(PathRunWorkflow, in)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatalf("workflow error: %v", err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatal(err)
		}
		if out.Phase != "Denied" || *applyCalls != 0 {
			t.Fatalf("expected Denied and apply=0 at exact deadline, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
		}
	})
}

func TestApprovalExpiredSignalReplayDenied(t *testing.T) {
	env, _, applyCalls := newApprovalTestEnv(t)
	in := baseApprovalTestInput(t, "wf-expired-replay")
	in.ApprovalTTL = 5 * time.Minute

	env.RegisterDelayedCallback(func() {
		st := queryWaitingState(t, env)
		// Valid HMAC signature, but bound to an expired/mismatched ExpiresAt.
		staleExp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
		sig := signTestSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, contract.Approval{
			Approved:       true,
			By:             "bob",
			Reason:         "replayed",
			ProposalDigest: st.ProposalDigest,
			PreviewDigest:  st.PreviewDigest,
			ExpiresAt:      staleExp,
		})
		env.SignalWorkflow(contract.ApprovalSignal, sig)
	}, time.Second)

	env.ExecuteWorkflow(PathRunWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatal(err)
	}
	if out.Phase != "Denied" || *applyCalls != 0 {
		t.Fatalf("expected Denied and apply=0 on expired replay, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
	}
}

func TestApprovalForgedSignalsIgnoredThenValidSucceeds(t *testing.T) {
	env, _, applyCalls := newApprovalTestEnv(t)
	in := baseApprovalTestInput(t, "wf-forged-3")
	const attackerBy = "attacker-injected-actor-name"
	const attackerReason = "attacker-injected-reason-payload"

	env.RegisterDelayedCallback(func() {
		st := queryWaitingState(t, env)
		for i := 0; i < 3; i++ {
			env.SignalWorkflow(contract.ApprovalSignal, contract.Approval{
				Approved:       true,
				By:             attackerBy,
				Reason:         attackerReason,
				ProposalDigest: st.ProposalDigest,
				PreviewDigest:  st.PreviewDigest,
				ExpiresAt:      st.ApprovalExpiresAt,
				Signature:      "hmac-sha256:" + strings.Repeat("0", 64),
			})
		}
		signalApprovalWithQueriedDigest(t, env, in.PathRunID, "bob", "legitimate approval")
	}, time.Second)

	env.ExecuteWorkflow(PathRunWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatal(err)
	}
	if out.Phase != "Succeeded" || *applyCalls != 1 {
		t.Fatalf("expected Succeeded after 3 forged signals, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
	}
	joined := strings.Join(out.History, "\n")
	if strings.Contains(joined, attackerBy) || strings.Contains(joined, attackerReason) {
		t.Fatalf("invalid signal audit leaked attacker-controlled input:\n%s", joined)
	}
	if !strings.Contains(joined, "ignored invalid approval signal count=3 reason=signature_mismatch") {
		t.Fatalf("missing bounded invalid signal audit count:\n%s", joined)
	}
}

func TestApprovalSignalFloodDenied(t *testing.T) {
	env, _, applyCalls := newApprovalTestEnv(t)
	in := baseApprovalTestInput(t, "wf-flood-9")

	env.RegisterDelayedCallback(func() {
		st := queryWaitingState(t, env)
		for i := 0; i < contract.MaxInvalidSignals+1; i++ {
			env.SignalWorkflow(contract.ApprovalSignal, contract.Approval{
				Approved:       true,
				By:             "spammer",
				ProposalDigest: st.ProposalDigest,
				PreviewDigest:  st.PreviewDigest,
				ExpiresAt:      st.ApprovalExpiresAt,
				Signature:      "hmac-sha256:" + strings.Repeat("f", 64),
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
	if out.Phase != "Denied" || *applyCalls != 0 {
		t.Fatalf("expected Denied on flood, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
	}
	if !strings.Contains(strings.Join(out.History, "\n"), "approval signal flood rejected") {
		t.Fatalf("expected flood rejection entry, got %v", out.History)
	}
}

func TestApprovalControllerIdentityWithValidSignatureDenied(t *testing.T) {
	cases := []struct {
		name     string
		actor    string
		approved bool
		wantSub  string
	}{
		{"controller Approved=true denied", contract.ControllerActor, true, "controller identity is forbidden"},
		{"envkernel-system SA Approved=true denied", "system:serviceaccount:envkernel-system:envkernel-controller", true, "controller identity is forbidden"},
		{"controller Approved=false abort allowed", contract.ControllerActor, false, "approval rejected by envkernel-controller"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, _, applyCalls := newApprovalTestEnv(t)
			in := baseApprovalTestInput(t, "wf-ctrl-"+strings.ReplaceAll(tc.name, " ", "-"))
			env.RegisterDelayedCallback(func() {
				st := queryWaitingState(t, env)
				sig := signTestSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, contract.Approval{
					Approved:       tc.approved,
					By:             tc.actor,
					Reason:         "system action",
					ProposalDigest: st.ProposalDigest,
					PreviewDigest:  st.PreviewDigest,
					ExpiresAt:      st.ApprovalExpiresAt,
				})
				env.SignalWorkflow(contract.ApprovalSignal, sig)
			}, time.Second)

			env.ExecuteWorkflow(PathRunWorkflow, in)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			var out contract.Output
			if err := env.GetWorkflowResult(&out); err != nil {
				t.Fatal(err)
			}
			if out.Phase != "Denied" || *applyCalls != 0 {
				t.Fatalf("expected Denied and apply=0, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
			}
			if !strings.Contains(strings.Join(out.History, "\n"), tc.wantSub) {
				t.Fatalf("expected history containing %q, got %v", tc.wantSub, out.History)
			}
		})
	}
}

func TestApprovalSelfApprovalCaseAndWhitespaceDenied(t *testing.T) {
	cases := []struct {
		name        string
		requestedBy string
		decidedBy   string
		wantSub     string
	}{
		{"case Alice vs alice", "alice", "Alice", "self-approval forbidden"},
		{"whitespace around actor", "alice", " alice ", "self-approval forbidden"},
		{"empty requestedBy fail-closed", "", "bob", "input.requestedBy is empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, _, applyCalls := newApprovalTestEnv(t)
			in := baseApprovalTestInput(t, "wf-self-"+strings.ReplaceAll(tc.name, " ", "-"))
			in.RequestedBy = tc.requestedBy
			env.RegisterDelayedCallback(func() {
				signalApprovalWithQueriedDigest(t, env, in.PathRunID, tc.decidedBy, "ok")
			}, time.Second)

			env.ExecuteWorkflow(PathRunWorkflow, in)
			if err := env.GetWorkflowError(); err != nil {
				t.Fatal(err)
			}
			var out contract.Output
			if err := env.GetWorkflowResult(&out); err != nil {
				t.Fatal(err)
			}
			if out.Phase != "Denied" || *applyCalls != 0 {
				t.Fatalf("expected Denied and apply=0, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
			}
			if !strings.Contains(strings.Join(out.History, "\n"), tc.wantSub) {
				t.Fatalf("expected history containing %q, got %v", tc.wantSub, out.History)
			}
		})
	}
}

func TestApprovalPreviewDigestMismatchDenied(t *testing.T) {
	env, _, applyCalls := newApprovalTestEnv(t)
	in := baseApprovalTestInput(t, "wf-prev-mismatch")
	env.RegisterDelayedCallback(func() {
		st := queryWaitingState(t, env)
		sig := signTestSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, contract.Approval{
			Approved:       true,
			By:             "bob",
			Reason:         "tampered preview",
			ProposalDigest: st.ProposalDigest,
			PreviewDigest:  "sha256:" + strings.Repeat("e", 64),
			ExpiresAt:      st.ApprovalExpiresAt,
		})
		env.SignalWorkflow(contract.ApprovalSignal, sig)
	}, time.Second)

	env.ExecuteWorkflow(PathRunWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatal(err)
	}
	if out.Phase != "Denied" || *applyCalls != 0 {
		t.Fatalf("expected Denied and apply=0 on preview mismatch, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
	}
	if !strings.Contains(strings.Join(out.History, "\n"), "preview digest mismatch") {
		t.Fatalf("expected preview digest mismatch in history, got %v", out.History)
	}
}

func TestApprovalCrossRunSignatureReplayDenied(t *testing.T) {
	env, _, applyCalls := newApprovalTestEnv(t)
	in := baseApprovalTestInput(t, "wf-run-b")
	in.ApprovalTTL = 2 * time.Minute

	env.RegisterDelayedCallback(func() {
		st := queryWaitingState(t, env)
		// Signed for another PathRunID ("wf-run-a") with the same key and digests.
		sig := signTestSignal(t, testApprovalHMACKey(), defaultTestWFID, "wf-run-a", contract.Approval{
			Approved:       true,
			By:             "bob",
			Reason:         "cross-run replay",
			ProposalDigest: st.ProposalDigest,
			PreviewDigest:  st.PreviewDigest,
			ExpiresAt:      st.ApprovalExpiresAt,
		})
		env.SignalWorkflow(contract.ApprovalSignal, sig)
	}, time.Second)

	env.ExecuteWorkflow(PathRunWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatal(err)
	}
	if out.Phase != "Denied" || *applyCalls != 0 {
		t.Fatalf("expected Denied and apply=0 on cross-run replay, got phase=%s apply=%d history=%v", out.Phase, *applyCalls, out.History)
	}
	if !strings.Contains(strings.Join(out.History, "\n"), "ignored invalid approval signal count=1 reason=signature_mismatch") {
		t.Fatalf("expected invalid signal audit for cross-run replay, got %v", out.History)
	}
}

func TestApprovalMissingHMACKeyFailClosedNoRetry(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)
	t.Setenv(contract.ApprovalHMACKeyEnv, "")

	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)

	verifyCalls := 0
	env.RegisterActivityWithOptions(func(ctx context.Context, req contract.VerifySignatureRequest) (contract.VerifySignatureResult, error) {
		verifyCalls++
		return act.VerifyApprovalSignature(ctx, req)
	}, activity.RegisterOptions{Name: "VerifyApprovalSignature"})

	applyCalls := 0
	env.RegisterActivityWithOptions(func(context.Context, contract.Input, contract.Proposal) (contract.ApplyResult, error) {
		applyCalls++
		return contract.ApplyResult{Revision: "should-not-run"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})

	in := baseApprovalTestInput(t, "wf-missing-key")
	in.ApprovalTTL = 2 * time.Minute
	env.RegisterDelayedCallback(func() {
		st := queryWaitingState(t, env)
		sig := signTestSignal(t, testApprovalHMACKey(), defaultTestWFID, in.PathRunID, contract.Approval{
			Approved:       true,
			By:             "bob",
			Reason:         "ok",
			ProposalDigest: st.ProposalDigest,
			PreviewDigest:  st.PreviewDigest,
			ExpiresAt:      st.ApprovalExpiresAt,
		})
		env.SignalWorkflow(contract.ApprovalSignal, sig)
	}, time.Second)

	env.ExecuteWorkflow(PathRunWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatal(err)
	}
	if out.Phase != "Denied" || applyCalls != 0 {
		t.Fatalf("expected Denied and apply=0 with missing key, got phase=%s apply=%d history=%v", out.Phase, applyCalls, out.History)
	}
	if verifyCalls != 1 {
		t.Fatalf("expected VerifyApprovalSignature called exactly once (no retry amplification), got %d", verifyCalls)
	}
	if !strings.Contains(strings.Join(out.History, "\n"), "reason=hmac_key_missing") {
		t.Fatalf("expected hmac_key_missing audit entry, got %v", out.History)
	}
}
