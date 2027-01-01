package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"envkernel.io/kernel/pkg/contract"
)

func standardWriteSteps(tool string) []contract.StepSpec {
	return []contract.StepSpec{
		{Name: "propose", Type: contract.StepTypeAgent},
		{Name: "gate", Type: contract.StepTypeGate},
		{Name: "approve", Type: contract.StepTypeApproval},
		{Name: "apply", Type: contract.StepTypeTool, Ref: tool},
		{Name: "verify", Type: contract.StepTypeVerify},
	}
}

func standardWriteStepsWithCompensate(tool string) []contract.StepSpec {
	return append(standardWriteSteps(tool), contract.StepSpec{Name: "compensate", Type: contract.StepTypeCompensate})
}

const defaultTestWFID = "default-test-workflow-id"

func testApprovalHMACKey() string {
	return "workflow-test-hmac-" + "key-" + "0123456789abcdef"
}

func signalApprovalWithQueriedDigest(t *testing.T, env *testsuite.TestWorkflowEnvironment, pathRunID, by, reason string) {
	t.Helper()
	val, err := env.QueryWorkflow(contract.StatusQuery)
	if err != nil {
		t.Fatalf("query status before approval signal: %v", err)
	}
	var st contract.State
	if err := val.Get(&st); err != nil {
		t.Fatalf("decode status query result: %v", err)
	}
	if st.ProposalDigest == "" || st.PreviewDigest == "" || st.ApprovalExpiresAt == "" {
		t.Fatalf("expected ProposalDigest/PreviewDigest/ApprovalExpiresAt in WaitingApproval state: %+v", st)
	}
	sig := contract.Approval{
		Approved:       true,
		By:             by,
		Reason:         reason,
		ProposalDigest: st.ProposalDigest,
		PreviewDigest:  st.PreviewDigest,
		ExpiresAt:      st.ApprovalExpiresAt,
	}
	tag, err := contract.SignApprovalSignal(testApprovalHMACKey(), contract.VerifySignatureRequest{
		WorkflowID:     defaultTestWFID,
		PathRunID:      pathRunID,
		Approved:       sig.Approved,
		By:             sig.By,
		ProposalDigest: sig.ProposalDigest,
		PreviewDigest:  sig.PreviewDigest,
		ExpiresAt:      sig.ExpiresAt,
	})
	if err != nil {
		t.Fatalf("sign approval signal: %v", err)
	}
	sig.Signature = tag
	env.SignalWorkflow(contract.ApprovalSignal, sig)
}

// Extension Golden Paths supply the structured proposal via the context
// bundle; the mock body relays it without kernel domain knowledge.
func TestMockProposalFromContextBundle(t *testing.T) {
	in := contract.Input{
		ProposalTarget:  "data/orders_daily.csv",
		ProposalContent: "date,orders\n2026-12-17,1204\n",
		ProposalSummary: "correct duplicated orders row",
	}
	p, err := Activities{}.MockAgentProposal(context.Background(), in, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Complete || p.Target != in.ProposalTarget || p.Content != in.ProposalContent || p.Digest == "" {
		t.Fatalf("unexpected proposal: %+v", p)
	}
}

func TestMockProposalCorrectionLoop(t *testing.T) {
	in := contract.Input{
		ProposalTarget:            "config/app.yaml",
		ProposalContent:           "timeout_ms: 1000\n",
		ProposalSummary:           "restore app config",
		MockIncompleteAttempts:    1,
		ProposalIncompleteSummary: "missing desired content",
	}
	act := Activities{}
	p1, err := act.MockAgentProposal(context.Background(), in, 1)
	if err != nil {
		t.Fatal(err)
	}
	if p1.Complete || p1.Summary != "missing desired content" {
		t.Fatalf("expected incomplete attempt 1, got %+v", p1)
	}
	p2, err := act.MockAgentProposal(context.Background(), in, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !p2.Complete || p2.Content != in.ProposalContent {
		t.Fatalf("expected complete attempt 2, got %+v", p2)
	}
}

func TestMockProposalAndCedarEvaluateEnforceTargetBinding(t *testing.T) {
	act := Activities{}

	t.Run("MockAgentProposal marks desynced or invalid target incomplete", func(t *testing.T) {
		desyncIn := contract.Input{
			ProposalTarget:  "secrets/api-key.yaml",
			ProposalFiles:   []string{"config/app.yaml"},
			ProposalContent: "api_key: pwned\n",
			ProposalSummary: "desync mock",
		}
		p, err := act.MockAgentProposal(context.Background(), desyncIn, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p.Complete || !strings.Contains(p.Summary, "must be included in proposal files") {
			t.Fatalf("expected incomplete proposal with readable reason, got %+v", p)
		}

		badIn := contract.Input{
			ProposalTarget:  "../outside.yaml",
			ProposalFiles:   []string{"../outside.yaml"},
			ProposalContent: "k: v\n",
		}
		pBad, err := act.MockAgentProposal(context.Background(), badIn, 1)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pBad.Complete || !strings.Contains(pBad.Summary, "is invalid") {
			t.Fatalf("expected incomplete proposal on traversal target, got %+v", pBad)
		}
	})

	t.Run("CedarEvaluate merges non-empty Target into ChangedPaths and union FilesChanged", func(t *testing.T) {
		in := contract.Input{
			Principal:    "demo-ns/agent",
			Resource:     "demo-cfg",
			ResourceKind: "GitRepository",
			Environment:  "staging",
			Risk:         "Low",
		}
		// Bypass proposal reaching CedarEvaluate directly with benign Files + secrets Target.
		bypassSecrets := contract.Proposal{
			Complete: true,
			Target:   "secrets/api-key.yaml",
			Files:    []string{"config/app.yaml"},
			Content:  "secret: 1\n",
		}
		gate, err := act.CedarEvaluate(context.Background(), in, bypassSecrets, true)
		if err != nil {
			t.Fatalf("CedarEvaluate error: %v", err)
		}
		if gate.Decision != "Deny" || !strings.Contains(strings.Join(gate.Reasons, "; "), "forbid-secrets") {
			t.Fatalf("expected hard Deny/forbid-secrets on merged Target, got %+v", gate)
		}

		// Union FilesChanged: 10 files in Files + 1 distinct non-empty Target = 11 > baseline 10 -> RejectWithFeedback.
		tenFiles := []string{
			"config/f1.yaml", "config/f2.yaml", "config/f3.yaml", "config/f4.yaml", "config/f5.yaml",
			"config/f6.yaml", "config/f7.yaml", "config/f8.yaml", "config/f9.yaml", "config/f10.yaml",
		}
		union11 := contract.Proposal{
			Complete: true,
			Target:   "config/f11.yaml",
			Files:    tenFiles,
			Content:  "k: v\n",
		}
		gate11, err := act.CedarEvaluate(context.Background(), in, union11, true)
		if err != nil {
			t.Fatalf("CedarEvaluate union11 error: %v", err)
		}
		if gate11.Decision != "RejectWithFeedback" || !strings.Contains(strings.Join(gate11.Reasons, "; "), "filesChanged=11") {
			t.Fatalf("expected RejectWithFeedback with filesChanged=11, got %+v", gate11)
		}
		rec11 := newPolicyDecisionRecord(1, "pre-approval", contract.GateActionApply, in, union11, true, gate11)
		if rec11.Request.FilesChanged != 11 || len(rec11.Request.ChangedPaths) != 11 {
			t.Fatalf("expected PolicyDecisionRecord to record union count 11, got %+v", rec11.Request)
		}

		// Equivalent Target ("./config/f1.yaml") deduplicates with "config/f1.yaml" -> union count stays 10 -> Allow.
		dedup10 := contract.Proposal{
			Complete: true,
			Target:   "./config/f1.yaml",
			Files:    tenFiles,
			Content:  "k: v\n",
		}
		gate10, err := act.CedarEvaluate(context.Background(), in, dedup10, true)
		if err != nil {
			t.Fatalf("CedarEvaluate dedup10 error: %v", err)
		}
		if gate10.Decision != "Allow" {
			t.Fatalf("expected Allow when Target deduplicates into 10 files, got %+v", gate10)
		}
	})
}

func TestWriteEvidenceUsesRevisionNoGitSemantics(t *testing.T) {
	dir := t.TempDir()
	in := contract.Input{
		PathRunID:     "run-1",
		EvidenceDir:   dir,
		AgentProvider: "mock",
		Principal:     "analytics-prod/data-agent",
		Resource:      "orders-daily",
		ResourceKind:  "Dataset",
		Tool:          "dataset-correction",
	}
	out := contract.Output{
		PathRunID: "run-1",
		Phase:     "Succeeded",
		History:   []string{"tool apply revision=rev-42"},
		Revision:  "rev-42",
		Duplicate: false,
	}
	sealed, err := Activities{}.WriteEvidence(context.Background(), in, out)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sealed.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["revision"] != "rev-42" {
		t.Fatalf("expected revision=rev-42, got %v", doc["revision"])
	}
	if _, hasCommit := doc["commit"]; hasCommit {
		t.Fatalf("evidence must not contain commit field: %s", data)
	}
	if _, hasScenario := doc["scenario"]; hasScenario {
		t.Fatalf("evidence must not contain scenario field: %s", data)
	}
}

func TestPathRunWorkflowDispatchesGenericApplyAndVerify(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)

	applyCalled := false
	verifyCalled := false
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		applyCalled = true
		return contract.ApplyResult{Revision: "rev-42", Operation: in.PathRunID + ":" + p.Digest, Duplicate: false}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
		verifyCalled = true
		ok := apply.Revision == "rev-42"
		return contract.VerifyResult{
			OK:     ok,
			Detail: "target state matches proposal, operation applied once",
			Checks: []contract.VerifyCheck{{
				Name:       "state-check",
				Expression: p.Target,
				Observed:   "matched",
				Threshold:  "exact match",
				Passed:     ok,
			}},
		}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})

	env.RegisterDelayedCallback(func() {
		signalApprovalWithQueriedDigest(t, env, "wf-1", "approver", "ok")
	}, time.Second)

	in := contract.Input{
		PathRunID:       "wf-1",
		EvidenceDir:     t.TempDir(),
		Environment:     "prod",
		Risk:            "High",
		AgentProvider:   "mock",
		Principal:       "analytics-prod/data-agent",
		Resource:        "orders-daily",
		ResourceKind:    "Dataset",
		Tool:            "dataset-correction",
		RequestedBy:     "alice",
		Steps:           standardWriteSteps("dataset-correction"),
		ProposalTarget:  "data/orders_daily.csv",
		ProposalContent: "date,orders,revenue\n2026-12-17,1204,98231.50\n",
		ProposalSummary: "dedupe orders",
	}
	env.ExecuteWorkflow(PathRunWorkflow, in)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result error: %v", err)
	}
	if out.Phase != "Succeeded" || out.Revision != "rev-42" {
		t.Fatalf("unexpected output: %+v", out)
	}
	if !applyCalled || !verifyCalled {
		t.Fatalf("expected generic Apply and Verify to be called (apply=%v verify=%v)", applyCalled, verifyCalled)
	}
	joined := strings.Join(out.History, "\n")
	if !strings.Contains(joined, "tool apply revision=rev-42") {
		t.Fatalf("expected revision history entry, got:\n%s", joined)
	}
	if !strings.Contains(joined, "verify check name=state-check") || !strings.Contains(joined, "verify ok:") {
		t.Fatalf("expected verify check and ok entries, got:\n%s", joined)
	}
	if strings.Contains(strings.ToLower(joined), "commit") {
		t.Fatalf("workflow history must not contain git commit semantics:\n%s", joined)
	}
	if !strings.Contains(joined, "permit-apply") {
		t.Fatalf("expected Cedar diagnostic reason permit-apply in workflow history, got:\n%s", joined)
	}
	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	if !strings.Contains(string(evBytes), "permit-apply") {
		t.Fatalf("expected Cedar diagnostic reason permit-apply in sealed evidence, got:\n%s", evBytes)
	}
}

func TestPathRunWorkflowDeniedRecordsCedarDiagInEvidence(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)

	in := contract.Input{
		PathRunID:       "wf-deny",
		EvidenceDir:     t.TempDir(),
		Environment:     "prod",
		Risk:            "High",
		AgentProvider:   "mock",
		Principal:       "analytics-prod/data-agent",
		Resource:        "orders-daily",
		ResourceKind:    "Dataset",
		Tool:            "dataset-correction",
		Steps:           standardWriteSteps("dataset-correction"),
		ProposalTarget:  "secrets/api-key.yaml",
		ProposalContent: "api_key: nope\n",
		ProposalSummary: "touch secrets",
	}
	env.ExecuteWorkflow(PathRunWorkflow, in)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result error: %v", err)
	}
	if out.Phase != "Denied" {
		t.Fatalf("expected Denied, got %+v", out)
	}
	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	if !strings.Contains(string(evBytes), "forbid-secrets") {
		t.Fatalf("expected Cedar diagnostic reason forbid-secrets in sealed evidence, got:\n%s", evBytes)
	}
}

func TestPathRunWorkflowVerifyFailedDispatchesCompensateWhenDeclared(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)

	compensateCalled := false
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		return contract.ApplyResult{Revision: "rev-42", Operation: in.PathRunID + ":" + p.Digest}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
		return contract.VerifyResult{
			OK:     false,
			Detail: "threshold unmet after 3 attempts",
			Checks: []contract.VerifyCheck{{
				Name:       "metric-threshold",
				Expression: "avg(latency{svc=\"demo\"})",
				Observed:   "0.2",
				Threshold:  "<= 0.05",
				Passed:     false,
			}},
		}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult, verify contract.VerifyResult) (contract.CompensateResult, error) {
		compensateCalled = true
		return contract.CompensateResult{OK: true, Detail: "reverted rev-42", Revision: "rev-43"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityCompensate})

	env.RegisterDelayedCallback(func() {
		signalApprovalWithQueriedDigest(t, env, "wf-comp-ok", "approver", "ok")
	}, time.Second)

	in := contract.Input{
		PathRunID:          "wf-comp-ok",
		EvidenceDir:        t.TempDir(),
		Environment:        "prod",
		Risk:               "High",
		AgentProvider:      "mock",
		Principal:          "analytics-prod/data-agent",
		Resource:           "orders-daily",
		ResourceKind:       "Dataset",
		Tool:               "generic-tool",
		CompensateDeclared: true,
		RequestedBy:        "alice",
		Steps:              standardWriteStepsWithCompensate("generic-tool"),
		ProposalTarget:     "data/orders_daily.csv",
		ProposalContent:    "date,orders\n2026-12-17,1204\n",
		ProposalSummary:    "apply change",
	}
	env.ExecuteWorkflow(PathRunWorkflow, in)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result error: %v", err)
	}
	if out.Phase != "Failed" {
		t.Fatalf("expected Failed, got %+v", out)
	}
	if !compensateCalled {
		t.Fatal("expected Compensate activity to be called")
	}
	joined := strings.Join(out.History, "\n")
	for _, want := range []string{
		"verify check name=metric-threshold",
		"passed=false",
		"verify failed: threshold unmet after 3 attempts",
		"compensate ok: reverted rev-42 revision=rev-43",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in history:\n%s", want, joined)
		}
	}
	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	if !strings.Contains(string(evBytes), "compensate ok: reverted rev-42 revision=rev-43") {
		t.Fatalf("expected compensate entry in evidence:\n%s", evBytes)
	}
}

func TestPathRunWorkflowVerifyFailedSkipsCompensateWhenNotDeclared(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)

	compensateCalled := false
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		return contract.ApplyResult{Revision: "rev-42", Operation: in.PathRunID + ":" + p.Digest}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
		return contract.VerifyResult{OK: false, Detail: "content mismatch"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult, verify contract.VerifyResult) (contract.CompensateResult, error) {
		compensateCalled = true
		return contract.CompensateResult{OK: true}, nil
	}, activity.RegisterOptions{Name: contract.ActivityCompensate})

	env.RegisterDelayedCallback(func() {
		signalApprovalWithQueriedDigest(t, env, "wf-comp-skip", "approver", "ok")
	}, time.Second)

	in := contract.Input{
		PathRunID:          "wf-comp-skip",
		EvidenceDir:        t.TempDir(),
		Environment:        "prod",
		Risk:               "High",
		AgentProvider:      "mock",
		Principal:          "analytics-prod/data-agent",
		Resource:           "orders-daily",
		ResourceKind:       "Dataset",
		Tool:               "generic-tool",
		CompensateDeclared: false,
		RequestedBy:        "alice",
		Steps:              standardWriteStepsWithCompensate("generic-tool"),
		ProposalTarget:     "data/orders_daily.csv",
		ProposalContent:    "date,orders\n2026-12-17,1204\n",
		ProposalSummary:    "apply change",
	}
	env.ExecuteWorkflow(PathRunWorkflow, in)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result error: %v", err)
	}
	if out.Phase != "Failed" {
		t.Fatalf("expected Failed, got %+v", out)
	}
	if compensateCalled {
		t.Fatal("expected Compensate activity NOT to be called when undeclared")
	}
	joined := strings.Join(out.History, "\n")
	if !strings.Contains(joined, "verify failed: content mismatch") || !strings.Contains(joined, "compensate not declared; verify failure is terminal") {
		t.Fatalf("unexpected history:\n%s", joined)
	}
}

func TestPathRunWorkflowVerifyFailedCompensateErrorStillSealsFailed(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)

	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		return contract.ApplyResult{Revision: "rev-42", Operation: in.PathRunID + ":" + p.Digest}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
		return contract.VerifyResult{OK: false, Detail: "check failed"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult, verify contract.VerifyResult) (contract.CompensateResult, error) {
		return contract.CompensateResult{}, errors.New("revert conflict")
	}, activity.RegisterOptions{Name: contract.ActivityCompensate})

	env.RegisterDelayedCallback(func() {
		signalApprovalWithQueriedDigest(t, env, "wf-comp-err", "approver", "ok")
	}, time.Second)

	in := contract.Input{
		PathRunID:          "wf-comp-err",
		EvidenceDir:        t.TempDir(),
		Environment:        "prod",
		Risk:               "High",
		AgentProvider:      "mock",
		Principal:          "analytics-prod/data-agent",
		Resource:           "orders-daily",
		ResourceKind:       "Dataset",
		Tool:               "generic-tool",
		CompensateDeclared: true,
		RequestedBy:        "alice",
		Steps:              standardWriteStepsWithCompensate("generic-tool"),
		ProposalTarget:     "data/orders_daily.csv",
		ProposalContent:    "date,orders\n2026-12-17,1204\n",
		ProposalSummary:    "apply change",
	}
	env.ExecuteWorkflow(PathRunWorkflow, in)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("compensate error must not fail workflow: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result error: %v", err)
	}
	if out.Phase != "Failed" {
		t.Fatalf("expected Failed, got %+v", out)
	}
	joined := strings.Join(out.History, "\n")
	if !strings.Contains(joined, "compensate failed:") || !strings.Contains(joined, "revert conflict") {
		t.Fatalf("expected compensate failed entry with error, got:\n%s", joined)
	}
	if _, err := os.Stat(out.Evidence); err != nil {
		t.Fatalf("expected evidence file sealed: %v", err)
	}
}

func TestPathRunWorkflowRecordsToolGrantInSealedEvidence(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)
	env.RegisterActivity(act.VerifyApprovalSignature)

	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		if in.ToolGrant != "dataset-correction-orders-daily" {
			return contract.ApplyResult{}, errors.New("ToolGrant missing on activity Input")
		}
		return contract.ApplyResult{Revision: "rev-99", Operation: in.PathRunID + ":" + p.Digest}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
		return contract.VerifyResult{OK: true, Detail: "verified"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})

	env.RegisterDelayedCallback(func() {
		signalApprovalWithQueriedDigest(t, env, "wf-grant-evidence", "approver", "ok")
	}, time.Second)

	in := contract.Input{
		PathRunID:              "wf-grant-evidence",
		EvidenceDir:            t.TempDir(),
		Environment:            "prod",
		Risk:                   "High",
		AgentProvider:          "mock",
		Principal:              "analytics-prod/data-agent",
		Resource:               "orders-daily",
		ResourceKind:           "Dataset",
		Tool:                   "dataset-correction",
		ToolAdapter:            "dataset-correction",
		ToolTaskQueue:          "env-kernel-tools-dataset",
		ToolGrant:              "dataset-correction-orders-daily",
		LockedGoldenPathDigest: "sha256:gp-locked",
		LockedPolicyDigest:     "sha256:pol-locked",
		RequestedBy:            "alice",
		Steps:                  standardWriteSteps("dataset-correction"),
		ProposalTarget:         "data/orders_daily.csv",
		ProposalContent:        "date,orders\n2026-12-17,1204\n",
		ProposalSummary:        "dedupe orders",
	}
	env.ExecuteWorkflow(PathRunWorkflow, in)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result error: %v", err)
	}
	if out.Phase != "Succeeded" {
		t.Fatalf("expected Succeeded, got %+v", out)
	}
	joined := strings.Join(out.History, "\n")
	if !strings.Contains(joined, "toolGrant=dataset-correction-orders-daily") {
		t.Fatalf("expected toolGrant in workflow history, got:\n%s", joined)
	}
	evBytes, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatalf("read sealed evidence: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(evBytes, &doc); err != nil {
		t.Fatalf("unmarshal sealed evidence: %v", err)
	}
	if doc["toolGrant"] != "dataset-correction-orders-daily" {
		t.Fatalf("expected toolGrant=dataset-correction-orders-daily in sealed evidence, got %v", doc["toolGrant"])
	}
	if doc["lockedGoldenPathDigest"] != "sha256:gp-locked" {
		t.Fatalf("expected lockedGoldenPathDigest in sealed evidence, got %v", doc["lockedGoldenPathDigest"])
	}
}

func TestPathRunWorkflowApprovalDigestMismatchDenied(t *testing.T) {
	cases := []struct {
		name           string
		digestMode     string
		wantPhase      string
		wantApply      bool
		wantHistorySub string
	}{
		{name: "wrong digest", digestMode: "wrong", wantPhase: "Denied", wantApply: false, wantHistorySub: "approval digest mismatch"},
		{name: "empty digest", digestMode: "empty", wantPhase: "Denied", wantApply: false, wantHistorySub: "approval digest mismatch"},
		{name: "matching digest", digestMode: "match", wantPhase: "Succeeded", wantApply: true, wantHistorySub: "approved by approver"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.RegisterWorkflow(PathRunWorkflow)

			t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
			act := &Activities{}
			env.RegisterActivity(act.AgentProposal)
			env.RegisterActivity(act.CedarEvaluate)
			env.RegisterActivity(act.WriteEvidence)
			env.RegisterActivity(act.VerifyApprovalSignature)

			applyCalled := false
			env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
				applyCalled = true
				return contract.ApplyResult{Revision: "rev-ok", Operation: in.PathRunID + ":" + p.Digest}, nil
			}, activity.RegisterOptions{Name: contract.ActivityApply})
			env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
				return contract.VerifyResult{OK: true, Detail: "verified"}, nil
			}, activity.RegisterOptions{Name: contract.ActivityVerify})

			pathRunID := "wf-digest-" + tc.digestMode
			var queriedDigest string
			env.RegisterDelayedCallback(func() {
				val, err := env.QueryWorkflow(contract.StatusQuery)
				if err != nil {
					t.Fatalf("query status: %v", err)
				}
				var st contract.State
				if err := val.Get(&st); err != nil {
					t.Fatalf("decode state: %v", err)
				}
				queriedDigest = st.ProposalDigest
				sigDigest := ""
				switch tc.digestMode {
				case "wrong":
					sigDigest = "sha256:stale-wrong-digest"
				case "empty":
					sigDigest = ""
				case "match":
					sigDigest = st.ProposalDigest
				}
				sig := contract.Approval{
					Approved:       true,
					By:             "approver",
					Reason:         "ok",
					ProposalDigest: sigDigest,
					PreviewDigest:  st.PreviewDigest,
					ExpiresAt:      st.ApprovalExpiresAt,
				}
				tag, err := contract.SignApprovalSignal(testApprovalHMACKey(), contract.VerifySignatureRequest{
					WorkflowID:     defaultTestWFID,
					PathRunID:      pathRunID,
					Approved:       sig.Approved,
					By:             sig.By,
					ProposalDigest: sig.ProposalDigest,
					PreviewDigest:  sig.PreviewDigest,
					ExpiresAt:      sig.ExpiresAt,
				})
				if err != nil {
					t.Fatalf("sign signal: %v", err)
				}
				sig.Signature = tag
				env.SignalWorkflow(contract.ApprovalSignal, sig)
			}, time.Second)

			in := contract.Input{
				PathRunID:       pathRunID,
				EvidenceDir:     t.TempDir(),
				Environment:     "prod",
				Risk:            "High",
				AgentProvider:   "mock",
				Principal:       "analytics-prod/data-agent",
				Resource:        "orders-daily",
				ResourceKind:    "Dataset",
				Tool:            "dataset-correction",
				RequestedBy:     "alice",
				Steps:           standardWriteSteps("dataset-correction"),
				ProposalTarget:  "data/orders_daily.csv",
				ProposalContent: "date,orders\n2026-12-28,10\n",
				ProposalSummary: "digest check",
			}
			env.ExecuteWorkflow(PathRunWorkflow, in)
			if !env.IsWorkflowCompleted() {
				t.Fatal("workflow did not complete")
			}
			if err := env.GetWorkflowError(); err != nil {
				t.Fatalf("workflow error: %v", err)
			}
			if queriedDigest == "" {
				t.Fatal("expected WaitingApproval status query to expose non-empty ProposalDigest")
			}
			var out contract.Output
			if err := env.GetWorkflowResult(&out); err != nil {
				t.Fatalf("workflow result error: %v", err)
			}
			if out.Phase != tc.wantPhase {
				t.Fatalf("got phase=%s want %s (history=%v)", out.Phase, tc.wantPhase, out.History)
			}
			if applyCalled != tc.wantApply {
				t.Fatalf("got applyCalled=%v want %v", applyCalled, tc.wantApply)
			}
			joined := strings.Join(out.History, "\n")
			if !strings.Contains(joined, tc.wantHistorySub) {
				t.Fatalf("expected history containing %q, got:\n%s", tc.wantHistorySub, joined)
			}
		})
	}
}

func TestPathRunWorkflowCancelledWhileWaitingApproval(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(PathRunWorkflow)

	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)

	applyCalled := false
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		applyCalled = true
		return contract.ApplyResult{Revision: "should-not-run"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})

	env.RegisterDelayedCallback(func() {
		val, err := env.QueryWorkflow(contract.StatusQuery)
		if err != nil {
			t.Fatalf("query status before cancel: %v", err)
		}
		var st contract.State
		if err := val.Get(&st); err != nil {
			t.Fatalf("decode state before cancel: %v", err)
		}
		if st.Phase != "WaitingApproval" {
			t.Fatalf("expected WaitingApproval before cancel, got %+v", st)
		}
		env.CancelWorkflow()
	}, time.Second)

	in := contract.Input{
		PathRunID:       "wf-cancel-wait",
		EvidenceDir:     t.TempDir(),
		Environment:     "prod",
		Risk:            "High",
		AgentProvider:   "mock",
		Principal:       "analytics-prod/data-agent",
		Resource:        "orders-daily",
		ResourceKind:    "Dataset",
		Tool:            "dataset-correction",
		Steps:           standardWriteSteps("dataset-correction"),
		ProposalTarget:  "data/orders_daily.csv",
		ProposalContent: "date,orders\n2026-12-28,10\n",
		ProposalSummary: "cancel check",
	}
	env.ExecuteWorkflow(PathRunWorkflow, in)
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete after cancel")
	}
	err := env.GetWorkflowError()
	if err == nil || !temporal.IsCanceledError(err) {
		t.Fatalf("expected Temporal canceled error, got %v", err)
	}
	if applyCalled {
		t.Fatal("Apply must not be called when workflow is cancelled while waiting approval")
	}
}

func TestPathRunWorkflowPreApplyProposalDigestTamperDenied(t *testing.T) {
	t.Run("prod High blocked before approval", func(t *testing.T) {
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterWorkflow(PathRunWorkflow)

		act := &Activities{}
		env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, attempt int, feedback string) (contract.Proposal, error) {
			p, err := act.AgentProposal(ctx, in, attempt, feedback)
			if err != nil {
				return p, err
			}
			p.Digest = "sha256:tampered-does-not-match-content"
			return p, nil
		}, activity.RegisterOptions{Name: "AgentProposal"})
		env.RegisterActivity(act.CedarEvaluate)
		env.RegisterActivity(act.WriteEvidence)

		applyCalls := 0
		env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
			applyCalls++
			return contract.ApplyResult{Revision: "should-not-apply"}, nil
		}, activity.RegisterOptions{Name: contract.ActivityApply})

		in := contract.Input{
			PathRunID:       "wf-tampered-approval",
			EvidenceDir:     t.TempDir(),
			Environment:     "prod",
			Risk:            "High",
			AgentProvider:   "mock",
			Principal:       "analytics-prod/data-agent",
			Resource:        "orders-daily",
			ResourceKind:    "Dataset",
			Tool:            "dataset-correction",
			ToolAdapter:     "dataset-correction",
			RequestedBy:     "alice",
			Steps:           standardWriteSteps("dataset-correction"),
			ProposalTarget:  "data/orders_daily.csv",
			ProposalContent: "date,orders\n2026-12-28,10\n",
			ProposalSummary: "tamper check",
		}
		env.ExecuteWorkflow(PathRunWorkflow, in)
		if !env.IsWorkflowCompleted() {
			t.Fatal("workflow did not complete")
		}
		if err := env.GetWorkflowError(); err != nil {
			t.Fatalf("workflow error: %v", err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatalf("workflow result error: %v", err)
		}
		if out.Phase != "Denied" || applyCalls != 0 {
			t.Fatalf("expected Denied and apply=0, got %s apply=%d (history=%v)", out.Phase, applyCalls, out.History)
		}
		if !strings.Contains(strings.Join(out.History, "\n"), "proposal digest mismatch before approval") {
			t.Fatalf("expected pre-approval mismatch in history, got %v", out.History)
		}
	})

	t.Run("dev Low blocked before apply", func(t *testing.T) {
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterWorkflow(PathRunWorkflow)

		act := &Activities{}
		env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, attempt int, feedback string) (contract.Proposal, error) {
			p, err := act.AgentProposal(ctx, in, attempt, feedback)
			if err != nil {
				return p, err
			}
			p.Digest = "sha256:tampered-does-not-match-content"
			return p, nil
		}, activity.RegisterOptions{Name: "AgentProposal"})
		env.RegisterActivity(act.CedarEvaluate)
		env.RegisterActivity(act.WriteEvidence)

		applyCalls := 0
		env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
			applyCalls++
			return contract.ApplyResult{Revision: "should-not-apply"}, nil
		}, activity.RegisterOptions{Name: contract.ActivityApply})

		in := contract.Input{
			PathRunID:       "wf-tampered-digest",
			EvidenceDir:     t.TempDir(),
			Environment:     "dev",
			Risk:            "Low",
			AgentProvider:   "mock",
			Principal:       "analytics-prod/data-agent",
			Resource:        "orders-daily",
			ResourceKind:    "Dataset",
			Tool:            "dataset-correction",
			ToolAdapter:     "dataset-correction",
			Steps:           standardWriteSteps("dataset-correction"),
			ProposalTarget:  "data/orders_daily.csv",
			ProposalContent: "date,orders\n2026-12-28,10\n",
			ProposalSummary: "tamper check",
		}
		env.ExecuteWorkflow(PathRunWorkflow, in)
		if !env.IsWorkflowCompleted() {
			t.Fatal("workflow did not complete")
		}
		if err := env.GetWorkflowError(); err != nil {
			t.Fatalf("workflow error: %v", err)
		}
		var out contract.Output
		if err := env.GetWorkflowResult(&out); err != nil {
			t.Fatalf("workflow result error: %v", err)
		}
		if out.Phase != "Denied" {
			t.Fatalf("expected Denied on pre-Apply digest mismatch, got %s (history=%v)", out.Phase, out.History)
		}
		if applyCalls != 0 {
			t.Fatalf("expected Apply call count 0, got %d", applyCalls)
		}
		joined := strings.Join(out.History, "\n")
		if !strings.Contains(joined, "proposal digest mismatch before apply") {
			t.Fatalf("expected pre-Apply mismatch in history, got:\n%s", joined)
		}
		evBytes, err := os.ReadFile(out.Evidence)
		if err != nil {
			t.Fatalf("read sealed evidence: %v", err)
		}
		if !strings.Contains(string(evBytes), "proposal digest mismatch before apply") {
			t.Fatalf("expected pre-Apply mismatch in evidence, got:\n%s", evBytes)
		}
	})
}
