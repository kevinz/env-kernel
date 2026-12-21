package workflow

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"

	"envkernel.io/kernel/pkg/contract"
)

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

	act := &Activities{}
	env.RegisterActivity(act.AgentProposal)
	env.RegisterActivity(act.CedarEvaluate)
	env.RegisterActivity(act.WriteEvidence)

	applyCalled := false
	verifyCalled := false
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
		applyCalled = true
		return contract.ApplyResult{Revision: "rev-42", Operation: in.PathRunID + ":" + p.Digest, Duplicate: false}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (bool, error) {
		verifyCalled = true
		return apply.Revision == "rev-42", nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(contract.ApprovalSignal, contract.Approval{Approved: true, By: "approver", Reason: "ok"})
	}, 0)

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
