package cedarpolicy

import (
	"fmt"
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

func TestBaselineMaxFilesChangedConstantMatchesCedar(t *testing.T) {
	want := "context.filesChanged <= 10"
	if !strings.Contains(policyText, want) {
		t.Fatalf("embedded policy.cedar missing %q (must match BaselineMaxFilesChanged=%d)", want, BaselineMaxFilesChanged)
	}
	if BaselineMaxFilesChanged != 10 {
		t.Fatalf("unexpected BaselineMaxFilesChanged=%d", BaselineMaxFilesChanged)
	}
}

func TestPathTraversalRejectedFailClosed(t *testing.T) {
	cases := []string{
		"config/../secrets/api-key.yaml",
		"../secrets/api-key.yaml",
		"/etc/passwd",
		`secrets\api-key.yaml`,
		"config/a\x00b.yaml",
		"",
		".",
		"./",
	}
	for _, bad := range cases {
		in := baseInput()
		in.Approved = true
		in.ChangedPaths = []string{bad}
		r, err := Evaluate(in)
		if err != nil {
			t.Fatalf("path %q returned error instead of fail-closed Deny: %v", bad, err)
		}
		if r.Decision != Deny {
			t.Fatalf("path %q expected Deny, got %s (%v)", bad, r.Decision, r.Reasons)
		}
		if !strings.Contains(strings.Join(r.Reasons, "; "), "invalid path") {
			t.Fatalf("path %q expected invalid path reason, got %v", bad, r.Reasons)
		}
	}
}

func TestPerPathForbidSecrets(t *testing.T) {
	in := baseInput()
	in.Approved = true
	in.FilesChanged = 2
	in.ChangedPaths = []string{"config/payment.yaml", "./app/secrets/token.yaml"}
	r, err := Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != Deny {
		t.Fatalf("expected Deny for nested secrets path, got %s (%v)", r.Decision, r.Reasons)
	}
	if !strings.Contains(strings.Join(r.Reasons, "; "), "forbid-secrets") {
		t.Fatalf("expected forbid-secrets reason, got %v", r.Reasons)
	}
}

func TestNonShortCircuitForbidCounterfactualProbes(t *testing.T) {
	src := policyText + `
@id("grant:test:require-approval")
@reason("test grant requires human approval")
forbid (principal, action == Action::"apply", resource)
when { context.approved == false };

@id("grant:test:max-files")
@reason("test grant caps filesChanged at 3")
forbid (principal, action == Action::"apply", resource)
when { context.filesChanged > 3 };

@id("grant:test:forbid-path-0")
@reason("test grant forbids config/critical/")
forbid (principal, action == Action::"apply", resource)
when { context.path == "config/critical" || context.path like "config/critical/*" };
`
	ev, err := NewEvaluator("test:non-short-circuit", src)
	if err != nil {
		t.Fatal(err)
	}

	// 1. require-approval forbid must yield RequireApproval, not hard Deny.
	in := baseInput()
	in.Environment = "staging"
	in.Risk = "Medium"
	in.Approved = false
	r, err := ev.Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if r.Decision != RequireApproval {
		t.Fatalf("expected RequireApproval, got %s (%v)", r.Decision, r.Reasons)
	}
	if !strings.Contains(strings.Join(r.Reasons, "; "), "grant:test:require-approval") {
		t.Fatalf("expected grant:test:require-approval in reasons, got %v", r.Reasons)
	}

	// 2. max-files forbid must yield RejectWithFeedback, not hard Deny.
	in2 := baseInput()
	in2.Approved = true
	in2.FilesChanged = 5
	r2, err := ev.Evaluate(in2)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Decision != RejectWithFeedback {
		t.Fatalf("expected RejectWithFeedback, got %s (%v)", r2.Decision, r2.Reasons)
	}
	if !strings.Contains(strings.Join(r2.Reasons, "; "), "grant:test:max-files") {
		t.Fatalf("expected grant:test:max-files in reasons, got %v", r2.Reasons)
	}

	// 3. Hard forbid-path must still Deny even when approved=true and filesChanged=1.
	in3 := baseInput()
	in3.Approved = true
	in3.FilesChanged = 1
	in3.ChangedPaths = []string{"config/critical/db.yaml"}
	r3, err := ev.Evaluate(in3)
	if err != nil {
		t.Fatal(err)
	}
	if r3.Decision != Deny {
		t.Fatalf("expected Deny for forbidden path, got %s (%v)", r3.Decision, r3.Reasons)
	}
	if !strings.Contains(strings.Join(r3.Reasons, "; "), "grant:test:forbid-path-0") {
		t.Fatalf("expected grant:test:forbid-path-0 in reasons, got %v", r3.Reasons)
	}

	// 4. Combined hard forbid + max-files must remain hard Deny (not RejectWithFeedback).
	in4 := baseInput()
	in4.Approved = true
	in4.FilesChanged = 5
	in4.ChangedPaths = []string{"config/critical/db.yaml"}
	r4, err := ev.Evaluate(in4)
	if err != nil {
		t.Fatal(err)
	}
	if r4.Decision != Deny {
		t.Fatalf("expected Deny when hard forbid and max-files both hit, got %s (%v)", r4.Decision, r4.Reasons)
	}
}

func TestEvaluatorCacheHitEvictionAndTamperFailClosed(t *testing.T) {
	cache := NewEvaluatorCache(2)
	d1 := Digest(policyText)

	ev1, err := cache.GetOrCompile(d1, policyText)
	if err != nil {
		t.Fatal(err)
	}
	ev1Again, err := cache.GetOrCompile(d1, policyText)
	if err != nil {
		t.Fatal(err)
	}
	if ev1 != ev1Again {
		t.Fatal("expected cache hit returning same Evaluator pointer")
	}

	// Tampered digest or tampered source must fail closed.
	if _, err := cache.GetOrCompile("sha256:0000", policyText); err == nil {
		t.Fatal("expected error on digest mismatch")
	}
	if _, err := cache.GetOrCompile("", policyText); err == nil {
		t.Fatal("expected error on empty expectedDigest")
	}
	if _, err := cache.GetOrCompile(d1, policyText+"\n// tampered\n"); err == nil {
		t.Fatal("expected error on tampered policy source")
	}

	// Bounded eviction at capacity=2.
	p2 := policyText + "\n// v2\n"
	p3 := policyText + "\n// v3\n"
	if _, err := cache.GetOrCompile(Digest(p2), p2); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.GetOrCompile(Digest(p3), p3); err != nil {
		t.Fatal(err)
	}
	if cache.Len() != 2 {
		t.Fatalf("expected bounded cache size 2, got %d", cache.Len())
	}
}

func TestProposeActionSemanticsAndIsolation(t *testing.T) {
	// 1. Read-only propose on prod+High is Allowed without human approval.
	propIn := baseInput()
	propIn.Action = ActionPropose
	propIn.Approved = false
	r, err := Evaluate(propIn)
	if err != nil {
		t.Fatalf("propose eval failed: %v", err)
	}
	if r.Decision != Allow {
		t.Fatalf("expected Allow for prod+High propose, got %s (%v)", r.Decision, r.Reasons)
	}
	if !strings.Contains(strings.Join(r.Reasons, "; "), "permit-propose") {
		t.Fatalf("expected permit-propose diagnostic reason, got %v", r.Reasons)
	}

	// 2. Write apply on prod+High still requires approval.
	applyIn := baseInput()
	applyIn.Action = ActionApply
	applyIn.Approved = false
	rApply, err := Evaluate(applyIn)
	if err != nil {
		t.Fatalf("apply eval failed: %v", err)
	}
	if rApply.Decision != RequireApproval {
		t.Fatalf("expected RequireApproval for prod+High apply, got %s (%v)", rApply.Decision, rApply.Reasons)
	}

	// 3. secrets/** stays hard Deny for propose.
	secIn := baseInput()
	secIn.Action = ActionPropose
	secIn.ChangedPaths = []string{"secrets/api-key.yaml"}
	rSec, err := Evaluate(secIn)
	if err != nil {
		t.Fatalf("propose secrets eval failed: %v", err)
	}
	if rSec.Decision != Deny || !strings.Contains(strings.Join(rSec.Reasons, "; "), "forbid-secrets") {
		t.Fatalf("expected Deny/forbid-secrets for propose on secrets, got %s (%v)", rSec.Decision, rSec.Reasons)
	}

	// 4. Incomplete or oversized proposal still yields RejectWithFeedback for propose.
	incIn := baseInput()
	incIn.Action = ActionPropose
	incIn.ProposalComplete = false
	if rInc, err := Evaluate(incIn); err != nil || rInc.Decision != RejectWithFeedback {
		t.Fatalf("expected RejectWithFeedback for incomplete propose, got %+v err=%v", rInc, err)
	}
	bigIn := baseInput()
	bigIn.Action = ActionPropose
	bigIn.FilesChanged = 11
	if rBig, err := Evaluate(bigIn); err != nil || rBig.Decision != RejectWithFeedback {
		t.Fatalf("expected RejectWithFeedback for >10 files propose, got %+v err=%v", rBig, err)
	}

	// 5. Unsupported action fails closed with error.
	badIn := baseInput()
	badIn.Action = "delete"
	if _, err := Evaluate(badIn); err == nil {
		t.Fatal("expected error for unsupported Cedar action")
	}
}

func TestTouchesSecretsCaseInsensitiveAndBaselineDigestImmutable(t *testing.T) {
	// Baseline policy.cedar must remain byte-for-byte unchanged.
	const wantBaselineDigest = "sha256:ff92c583232b9186a36d73f9fdc6cba6ff469ed7917e02c211fa8e1ad93c53e0"
	if got := PolicyDigest(); got != wantBaselineDigest {
		t.Fatalf("BaselinePolicyDigest changed: got %q want %q", got, wantBaselineDigest)
	}

	for _, secretPath := range []string{
		"Secrets/api-key.yaml",
		"SECRETS/api-key.yaml",
		"app/Secrets/token.yaml",
		"app/SECRETS",
		"Secrets",
		"./Secrets/db.yaml",
	} {
		for _, act := range []string{ActionApply, ActionPropose} {
			in := baseInput()
			in.Action = act
			in.Environment = "staging"
			in.Risk = "Low"
			in.Approved = true
			in.ChangedPaths = []string{secretPath}
			r, err := Evaluate(in)
			if err != nil {
				t.Fatalf("Evaluate(%s, %q) failed: %v", act, secretPath, err)
			}
			if r.Decision != Deny || !strings.Contains(strings.Join(r.Reasons, "; "), "forbid-secrets") {
				t.Fatalf("path %q (%s) expected Deny with forbid-secrets, got %s (%v)",
					secretPath, act, r.Decision, r.Reasons)
			}
		}
	}
}

func TestEvaluateFilesChangedFloorAndMaxEvaluatedPathsCap(t *testing.T) {
	t.Run("FilesChanged lifted to deduplicated ChangedPaths count without inflating duplicates", func(t *testing.T) {
		// Under-reported FilesChanged=1 with 11 distinct paths must hit baseline >10 RejectWithFeedback.
		distinct11 := make([]string, 11)
		for i := range distinct11 {
			distinct11[i] = fmt.Sprintf("config/svc-%d.yaml", i)
		}
		in := baseInput()
		in.Approved = true
		in.FilesChanged = 1
		in.ChangedPaths = distinct11
		res, err := Evaluate(in)
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision != RejectWithFeedback || !strings.Contains(strings.Join(res.Reasons, "; "), "filesChanged=11") {
			t.Fatalf("expected RejectWithFeedback with filesChanged=11, got %s (%v)", res.Decision, res.Reasons)
		}

		// Equivalent spellings of 1 file with FilesChanged=1 stay 1 file (Allow).
		inDup := baseInput()
		inDup.Approved = true
		inDup.FilesChanged = 1
		inDup.ChangedPaths = []string{"config/payment.yaml", "./config/./payment.yaml"}
		resDup, err := Evaluate(inDup)
		if err != nil {
			t.Fatal(err)
		}
		if resDup.Decision != Allow {
			t.Fatalf("expected Allow for deduplicated single path, got %s (%v)", resDup.Decision, resDup.Reasons)
		}
	})

	t.Run("paths beyond MaxEvaluatedPaths still scanned for traversal and secrets before capping", func(t *testing.T) {
		makeMany := func(n int) []string {
			out := make([]string, n)
			for i := 0; i < n; i++ {
				out[i] = fmt.Sprintf("config/item-%d.yaml", i)
			}
			return out
		}

		// 1. 5,000 benign paths capped cleanly -> RejectWithFeedback (not Allow, fast).
		benign := makeMany(5000)
		inBenign := baseInput()
		inBenign.Approved = false
		inBenign.ProposalComplete = false
		inBenign.FilesChanged = 1 // under-reported; must lift to 5000
		inBenign.ChangedPaths = benign
		resBenign, err := Evaluate(inBenign)
		if err != nil {
			t.Fatal(err)
		}
		if resBenign.Decision != RejectWithFeedback {
			t.Fatalf("expected RejectWithFeedback for 5000 benign paths, got %s (%v)", resBenign.Decision, resBenign.Reasons)
		}

		// 2. Trailing secrets path at index 200 (> MaxEvaluatedPaths=64) MUST remain hard Deny!
		withTrailingSecret := makeMany(201)
		withTrailingSecret[200] = "Secrets/api-key.yaml"
		inSec := baseInput()
		inSec.Approved = false
		inSec.ProposalComplete = false
		inSec.FilesChanged = len(withTrailingSecret)
		inSec.ChangedPaths = withTrailingSecret
		resSec, err := Evaluate(inSec)
		if err != nil {
			t.Fatal(err)
		}
		if resSec.Decision != Deny || !strings.Contains(strings.Join(resSec.Reasons, "; "), "forbid-secrets") {
			t.Fatalf("trailing secret beyond cap must still hard Deny, got %s (%v)", resSec.Decision, resSec.Reasons)
		}

		// 3. Trailing traversal path at index 200 (> MaxEvaluatedPaths=64) MUST remain hard Deny!
		withTrailingTraversal := makeMany(201)
		withTrailingTraversal[200] = "config/../../etc/passwd"
		inTrav := baseInput()
		inTrav.Approved = true
		inTrav.ChangedPaths = withTrailingTraversal
		resTrav, err := Evaluate(inTrav)
		if err != nil {
			t.Fatal(err)
		}
		if resTrav.Decision != Deny || !strings.Contains(strings.Join(resTrav.Reasons, "; "), "invalid path") {
			t.Fatalf("trailing traversal beyond cap must still hard Deny, got %s (%v)", resTrav.Decision, resTrav.Reasons)
		}
	})
}
