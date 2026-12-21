package cedarpolicy

import (
	"strings"
	"testing"
)

func baseInput() Input {
	return Input{
		Principal:        "payment-prod/sre-agent",
		Resource:         "payment-api-config",
		ResourceKind:     "GitRepository",
		Environment:      "prod",
		Risk:             "High",
		ProposalComplete: true,
		FilesChanged:     1,
		ChangedPaths:     []string{"config/payment.yaml"},
	}
}

func TestMissingRequiredIdentityFailsClosed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Input)
	}{
		{name: "missing principal", mutate: func(in *Input) { in.Principal = "" }},
		{name: "whitespace principal", mutate: func(in *Input) { in.Principal = "   " }},
		{name: "missing resource", mutate: func(in *Input) { in.Resource = "" }},
		{name: "missing resourceKind", mutate: func(in *Input) { in.ResourceKind = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput()
			tc.mutate(&in)
			if _, err := Evaluate(in); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestSecretsDeniedEvenWhenApproved(t *testing.T) {
	in := baseInput()
	in.Approved = true
	in.ChangedPaths = []string{"secrets/api-key.yaml"}
	r, err := Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != Deny {
		t.Fatalf("got %s", r.Decision)
	}
	joined := strings.Join(r.Reasons, "; ")
	if !strings.Contains(joined, "forbid-secrets") {
		t.Fatalf("expected forbid-secrets diagnostic reason, got %v", r.Reasons)
	}
}

func TestProdHighRiskRequiresApprovalThenAllows(t *testing.T) {
	base := baseInput()
	r, err := Evaluate(base)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != RequireApproval {
		t.Fatalf("pre-approval got %s (%v)", r.Decision, r.Reasons)
	}
	if !strings.Contains(strings.Join(r.Reasons, "; "), "permit-apply") {
		t.Fatalf("expected permit-apply diagnostic reason, got %v", r.Reasons)
	}

	base.Approved = true
	r, err = Evaluate(base)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != Allow {
		t.Fatalf("post-approval got %s (%v)", r.Decision, r.Reasons)
	}
	if !strings.Contains(strings.Join(r.Reasons, "; "), "permit-apply") {
		t.Fatalf("expected permit-apply diagnostic reason, got %v", r.Reasons)
	}
}

func TestIncompleteRejectedWithFeedback(t *testing.T) {
	in := baseInput()
	in.ProposalComplete = false
	r, err := Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != RejectWithFeedback {
		t.Fatalf("got %s (%v)", r.Decision, r.Reasons)
	}
	if !strings.Contains(strings.Join(r.Reasons, "; "), "permit-apply") {
		t.Fatalf("expected permit-apply diagnostic reason, got %v", r.Reasons)
	}
}

func TestIncompleteAndOversizedRejectedWithFeedback(t *testing.T) {
	in := baseInput()
	in.ProposalComplete = false
	in.FilesChanged = 25
	r, err := Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != RejectWithFeedback {
		t.Fatalf("got %s (%v)", r.Decision, r.Reasons)
	}
	joined := strings.Join(r.Reasons, "; ")
	if !strings.Contains(joined, "proposalComplete=false") || !strings.Contains(joined, "filesChanged=25") {
		t.Fatalf("expected combined feedback reason, got %v", r.Reasons)
	}
}

func TestChangingCedarThresholdChangesBehavior(t *testing.T) {
	in := baseInput()
	in.Approved = true
	in.FilesChanged = 5

	// Default embedded policy allows filesChanged <= 10.
	rDefault, err := Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if rDefault.Decision != Allow {
		t.Fatalf("default policy (<=10) should allow 5 files, got %s (%v)", rDefault.Decision, rDefault.Reasons)
	}

	// Tightening the .cedar threshold alone (<= 2) flips the decision with zero Go changes.
	tightPolicy := strings.Replace(policyText, "context.filesChanged <= 10", "context.filesChanged <= 2", 1)
	if tightPolicy == policyText {
		t.Fatal("failed to patch filesChanged threshold in test policy")
	}
	tightEval, err := NewEvaluator("test:tight-files.cedar", tightPolicy)
	if err != nil {
		t.Fatal(err)
	}
	rTight, err := tightEval.Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if rTight.Decision != RejectWithFeedback {
		t.Fatalf("tightened policy (<=2) should reject 5 files with feedback, got %s (%v)", rTight.Decision, rTight.Reasons)
	}
	if !strings.Contains(strings.Join(rTight.Reasons, "; "), "permit-apply") {
		t.Fatalf("expected permit-apply diagnostic reason, got %v", rTight.Reasons)
	}

	// Removing Medium from auto-allow in .cedar alone flips Medium prod risk to RequireApproval.
	strictRiskPolicy := strings.Replace(policyText, "context.risk == \"Medium\" ||\n", "", 1)
	if strictRiskPolicy == policyText {
		t.Fatal("failed to patch risk clause in test policy")
	}
	strictEval, err := NewEvaluator("test:strict-risk.cedar", strictRiskPolicy)
	if err != nil {
		t.Fatal(err)
	}
	medIn := baseInput()
	medIn.Risk = "Medium"
	medIn.Approved = false
	rDefaultMed, err := Evaluate(medIn)
	if err != nil {
		t.Fatal(err)
	}
	if rDefaultMed.Decision != Allow {
		t.Fatalf("default policy should allow Medium prod risk, got %s", rDefaultMed.Decision)
	}
	rStrictMed, err := strictEval.Evaluate(medIn)
	if err != nil {
		t.Fatal(err)
	}
	if rStrictMed.Decision != RequireApproval {
		t.Fatalf("strict risk policy should require approval for Medium prod risk, got %s (%v)", rStrictMed.Decision, rStrictMed.Reasons)
	}
}

func TestNoMatchingPermitDenies(t *testing.T) {
	onlyOther := `
@id("permit-other")
permit (
    principal == Agent::"other-prod/other-agent",
    action == Action::"apply",
    resource
);
`
	eval, err := NewEvaluator("test:other.cedar", onlyOther)
	if err != nil {
		t.Fatal(err)
	}
	r, err := eval.Evaluate(baseInput())
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != Deny {
		t.Fatalf("expected Deny when no permit matches, got %s (%v)", r.Decision, r.Reasons)
	}
}

// The baseline policy must stay domain-free: a business-layer principal
// applying to a Dataset gets the same gate semantics as the SRE slice,
// with no per-project permit added to the kernel.
func TestBusinessDatasetPrincipalSameGateSemantics(t *testing.T) {
	base := Input{
		Principal: "analytics-prod/data-agent", Resource: "orders-daily", ResourceKind: "Dataset",
		Environment: "prod", Risk: "High", ProposalComplete: true, FilesChanged: 1,
		ChangedPaths: []string{"data/orders_daily.csv"},
	}
	r, err := Evaluate(base)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != RequireApproval {
		t.Fatalf("pre-approval got %s", r.Decision)
	}
	base.Approved = true
	r, err = Evaluate(base)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != Allow {
		t.Fatalf("post-approval got %s", r.Decision)
	}
	base.ChangedPaths = []string{"secrets/warehouse-key.yaml"}
	r, err = Evaluate(base)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != Deny {
		t.Fatalf("secrets must still deny, got %s", r.Decision)
	}
}
