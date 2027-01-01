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

	"envkernel.io/kernel/internal/cedarpolicy"
	"envkernel.io/kernel/pkg/contract"
)

func TestCedarEvaluateTamperedDigestFailsClosed(t *testing.T) {
	in := contract.Input{
		Principal:          "analytics-prod/data-agent",
		Resource:           "orders-daily",
		ResourceKind:       "Dataset",
		Environment:        "prod",
		Risk:               "High",
		CompiledPolicy:     cedarpolicy.BaselinePolicy(),
		LockedPolicyDigest: "sha256:deadbeef",
	}
	p := contract.Proposal{Complete: true, Files: []string{"data/orders.csv"}}
	if _, err := (Activities{}).CedarEvaluate(context.Background(), in, p, true); err == nil {
		t.Fatal("expected error on tampered lockedPolicyDigest")
	}

	in.LockedPolicyDigest = ""
	if _, err := (Activities{}).CedarEvaluate(context.Background(), in, p, true); err == nil {
		t.Fatal("expected error when lockedPolicyDigest is empty with compiledPolicy set")
	}
}

func TestEvidenceOfflineReplay(t *testing.T) {
	compiledSrc := cedarpolicy.BaselinePolicy() + `
@id("grant:orders-grant:max-files")
@reason("orders-grant caps filesChanged at 3")
forbid (principal, action == Action::"apply", resource)
when { context.filesChanged > 3 };
`
	compiledDigest := cedarpolicy.Digest(compiledSrc)
	baseDigest := cedarpolicy.PolicyDigest()
	max3 := int64(3)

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
		return contract.ApplyResult{Revision: "rev-99", Operation: in.PathRunID + ":" + p.Digest}, nil
	}, activity.RegisterOptions{Name: contract.ActivityApply})
	env.RegisterActivityWithOptions(func(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
		return contract.VerifyResult{OK: true, Detail: "verified"}, nil
	}, activity.RegisterOptions{Name: contract.ActivityVerify})

	env.RegisterDelayedCallback(func() {
		signalApprovalWithQueriedDigest(t, env, "wf-replay", "demo-human", "ok")
	}, time.Second)

	in := contract.Input{
		PathRunID:              "wf-replay",
		EvidenceDir:            t.TempDir(),
		Environment:            "prod",
		Risk:                   "High",
		AgentProvider:          "mock",
		Principal:              "analytics-prod/data-agent",
		Resource:               "orders-daily",
		ResourceKind:           "Dataset",
		Tool:                   "dataset-correction",
		ToolGrant:              "orders-grant",
		RequestedBy:            "alice",
		Steps:                  standardWriteSteps("dataset-correction"),
		LockedGoldenPathDigest: "sha256:gp-1",
		LockedPolicyDigest:     compiledDigest,
		BaselinePolicyDigest:   baseDigest,
		CompiledPolicy:         compiledSrc,
		PolicySources: &contract.PolicySources{
			CompilerVersion:      "v1",
			EffectiveEnvironment: "prod",
			EffectiveRisk:        "High",
			Project:              contract.PolicyProjectSource{Namespace: "analytics-prod", Environment: "prod", RiskLabel: "high"},
			ToolGrant: &contract.PolicyGrantSource{
				Name:       "orders-grant",
				UID:        "tg-1",
				Generation: 2,
				MaxRisk:    "High",
				Conditions: &contract.PolicyConditionsSnapshot{MaxFilesChanged: &max3},
			},
		},
		ProposalTarget:  "data/orders_daily.csv",
		ProposalFiles:   []string{"data/orders_daily.csv"},
		ProposalContent: "date,orders\n2026-12-25,1\n",
		ProposalSummary: "replay check",
	}

	env.ExecuteWorkflow(PathRunWorkflow, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out contract.Output
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatalf("workflow result: %v", err)
	}
	if out.Phase != "Succeeded" {
		t.Fatalf("expected Succeeded, got %+v", out)
	}

	raw, err := os.ReadFile(out.Evidence)
	if err != nil {
		t.Fatal(err)
	}
	var ev struct {
		CompiledPolicy       string                          `json:"compiledPolicy"`
		LockedPolicyDigest   string                          `json:"lockedPolicyDigest"`
		BaselinePolicyDigest string                          `json:"baselinePolicyDigest"`
		PolicySources        *contract.PolicySources         `json:"policySources"`
		PolicyDecisions      []contract.PolicyDecisionRecord `json:"policyDecisions"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.CompiledPolicy == "" || ev.PolicySources == nil {
		t.Fatalf("missing compiledPolicy or policySources in Evidence: %s", raw)
	}
	if cedarpolicy.Digest(ev.CompiledPolicy) != ev.LockedPolicyDigest {
		t.Fatalf("offline digest mismatch: computed=%s recorded=%s", cedarpolicy.Digest(ev.CompiledPolicy), ev.LockedPolicyDigest)
	}
	if ev.BaselinePolicyDigest != baseDigest {
		t.Fatalf("baselinePolicyDigest mismatch: got %s want %s", ev.BaselinePolicyDigest, baseDigest)
	}
	if len(ev.PolicyDecisions) != 2 {
		t.Fatalf("expected 2 policyDecisions (pre-approval + post-approval), got %d", len(ev.PolicyDecisions))
	}

	replayEval, err := cedarpolicy.NewEvaluator("offline-replay", ev.CompiledPolicy)
	if err != nil {
		t.Fatal(err)
	}
	for i, rec := range ev.PolicyDecisions {
		if rec.PolicyDigest != ev.LockedPolicyDigest {
			t.Fatalf("decision[%d] digest mismatch: %s vs %s", i, rec.PolicyDigest, ev.LockedPolicyDigest)
		}
		if rec.EvalDurationMicros < 0 {
			t.Fatalf("decision[%d] negative evalDurationMicros: %d", i, rec.EvalDurationMicros)
		}
		got, err := replayEval.Evaluate(cedarpolicy.Input{
			Principal:        rec.Request.Principal,
			Action:           rec.Request.Action,
			Resource:         rec.Request.Resource,
			ResourceKind:     rec.Request.ResourceKind,
			Environment:      rec.Request.Environment,
			Risk:             rec.Request.Risk,
			Approved:         rec.Request.Approved,
			ProposalComplete: rec.Request.ProposalComplete,
			FilesChanged:     rec.Request.FilesChanged,
			ChangedPaths:     rec.Request.ChangedPaths,
		})
		if err != nil {
			t.Fatalf("replay[%d] error: %v", i, err)
		}
		if string(got.Decision) != rec.Decision {
			t.Fatalf("replay[%d] decision mismatch: got %s want %s", i, got.Decision, rec.Decision)
		}
		if len(got.MatchedPolicies) != len(rec.MatchedPolicies) {
			t.Fatalf("replay[%d] matchedPolicies len mismatch: got %+v want %+v", i, got.MatchedPolicies, rec.MatchedPolicies)
		}
		for j := range got.MatchedPolicies {
			if got.MatchedPolicies[j].PolicyID != rec.MatchedPolicies[j].PolicyID ||
				got.MatchedPolicies[j].AnnotationID != rec.MatchedPolicies[j].AnnotationID {
				t.Fatalf("replay[%d][%d] matched policy mismatch: got %+v want %+v", i, j, got.MatchedPolicies[j], rec.MatchedPolicies[j])
			}
		}
		if !strings.Contains(strings.Join(got.Reasons, "; "), "permit-apply") {
			t.Fatalf("replay[%d] expected permit-apply in reasons: %v", i, got.Reasons)
		}
	}
}
