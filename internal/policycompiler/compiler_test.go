package policycompiler

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/cedarpolicy"
)

func boolPtr(v bool) *bool    { return &v }
func int64Ptr(v int64) *int64 { return &v }

func sampleCompileInput() CompileInput {
	return CompileInput{
		Namespace:     "payment-prod",
		ProjectLabel:  "payment",
		Environment:   "prod",
		NamespaceRisk: "high",
		GoldenPath: &v1alpha1.GoldenPath{
			ObjectMeta: metav1.ObjectMeta{Name: "config-rollback", Namespace: "payment-prod", Generation: 2, UID: "gp-uid"},
			Spec:       v1alpha1.GoldenPathSpec{Risk: v1alpha1.RiskHigh},
		},
		Agent: &v1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "payment-prod", Generation: 3, UID: "ag-uid"},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent", MaxRisk: v1alpha1.RiskHigh},
		},
		ResourceBinding: &v1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: "payment-prod", Generation: 1, UID: "rb-uid"},
			Spec: v1alpha1.ResourceBindingSpec{
				Form:      v1alpha1.OwnershipBound,
				TargetRef: v1alpha1.ResourceRef{Kind: "GitRepository", Name: "payment-api-config"},
				Risk:      v1alpha1.RiskHigh,
			},
		},
		ToolAdapter: &v1alpha1.ToolAdapter{
			ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback", Namespace: "payment-prod", Generation: 1, UID: "ta-uid"},
			Spec:       v1alpha1.ToolAdapterSpec{Tool: "git-config-rollback", TaskQueue: "env-kernel-tools-sre", Risk: v1alpha1.RiskHigh},
		},
		ToolGrant: &v1alpha1.ToolGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback-payment-config", Namespace: "payment-prod", Generation: 4, UID: "tg-uid", ResourceVersion: "99"},
			Spec: v1alpha1.ToolGrantSpec{
				SubjectRef: v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
				Tool:       "git-config-rollback",
				TargetRef:  v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
				Actions:    []string{"apply", "verify"},
				MaxRisk:    v1alpha1.RiskHigh,
			},
		},
	}
}

func cedarInputFor(in CompileInput) cedarpolicy.Input {
	return cedarpolicy.Input{
		Principal:        in.Namespace + "/" + in.Agent.Spec.ServiceAccount,
		Resource:         in.ResourceBinding.Spec.TargetRef.Name,
		ResourceKind:     in.ResourceBinding.Spec.TargetRef.Kind,
		Environment:      in.Environment,
		Risk:             string(in.GoldenPath.Spec.Risk),
		ProposalComplete: true,
		FilesChanged:     1,
		ChangedPaths:     []string{"config/payment.yaml"},
	}
}

func TestBaselineEquivalenceWithoutConditions(t *testing.T) {
	in := sampleCompileInput()
	compiled, err := Compile(in)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	if compiled.BaselineDigest != cedarpolicy.PolicyDigest() {
		t.Fatalf("baseline digest mismatch: got %s want %s", compiled.BaselineDigest, cedarpolicy.PolicyDigest())
	}
	ev, err := cedarpolicy.NewEvaluator("compiled-equiv", compiled.CedarText)
	if err != nil {
		t.Fatalf("NewEvaluator failed: %v", err)
	}

	envs := []string{"prod"}
	risks := []string{"High"}
	for _, env := range envs {
		for _, risk := range risks {
			for _, approved := range []bool{false, true} {
				for _, complete := range []bool{false, true} {
					for _, files := range []int{1, 5, 10, 12} {
						for _, paths := range [][]string{
							{"config/payment.yaml"},
							{"secrets/key.yaml"},
							{"app/secrets/tok.yaml"},
						} {
							ci := cedarpolicy.Input{
								Principal:        "payment-prod/sre-agent",
								Resource:         "payment-api-config",
								ResourceKind:     "GitRepository",
								Environment:      env,
								Risk:             risk,
								Approved:         approved,
								ProposalComplete: complete,
								FilesChanged:     files,
								ChangedPaths:     paths,
							}
							gotBase, err := cedarpolicy.Evaluate(ci)
							if err != nil {
								t.Fatalf("baseline eval: %v", err)
							}
							gotComp, err := ev.Evaluate(ci)
							if err != nil {
								t.Fatalf("compiled eval: %v", err)
							}
							if gotBase.Decision != gotComp.Decision {
								t.Fatalf("equivalence mismatch for %+v: baseline=%s compiled=%s (%v)",
									ci, gotBase.Decision, gotComp.Decision, gotComp.Reasons)
							}
						}
					}
				}
			}
		}
	}
}

func TestTighteningConditionsBehavior(t *testing.T) {
	t.Run("maxFilesChanged 10 -> 3 yields RejectWithFeedback", func(t *testing.T) {
		in := sampleCompileInput()
		in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{MaxFilesChanged: int64Ptr(3)}
		compiled, err := Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := cedarpolicy.NewEvaluator("max-files", compiled.CedarText)
		if err != nil {
			t.Fatal(err)
		}
		ci := cedarInputFor(in)
		ci.Approved = true
		ci.FilesChanged = 5
		ci.ChangedPaths = []string{"config/a.yaml", "config/b.yaml", "config/c.yaml", "config/d.yaml", "config/e.yaml"}

		res, err := ev.Evaluate(ci)
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision != cedarpolicy.RejectWithFeedback {
			t.Fatalf("expected RejectWithFeedback, got %s (%v)", res.Decision, res.Reasons)
		}
		if !strings.Contains(strings.Join(res.Reasons, "; "), "max-files") {
			t.Fatalf("expected max-files diagnostic, got %v", res.Reasons)
		}

		// 3 files still passes.
		ci.FilesChanged = 3
		ci.ChangedPaths = ci.ChangedPaths[:3]
		resOK, err := ev.Evaluate(ci)
		if err != nil {
			t.Fatal(err)
		}
		if resOK.Decision != cedarpolicy.Allow {
			t.Fatalf("expected Allow for 3 files, got %s (%v)", resOK.Decision, resOK.Reasons)
		}
	})

	t.Run("forbidPaths yields hard Deny", func(t *testing.T) {
		in := sampleCompileInput()
		in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{ForbidPaths: []string{"config/critical/"}}
		compiled, err := Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := cedarpolicy.NewEvaluator("forbid-paths", compiled.CedarText)
		if err != nil {
			t.Fatal(err)
		}
		ci := cedarInputFor(in)
		ci.Approved = true
		ci.ChangedPaths = []string{"config/critical/db.yaml"}
		res, err := ev.Evaluate(ci)
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision != cedarpolicy.Deny {
			t.Fatalf("expected Deny, got %s (%v)", res.Decision, res.Reasons)
		}
		if !strings.Contains(strings.Join(res.Reasons, "; "), "forbid-path-0") {
			t.Fatalf("expected forbid-path-0 reason, got %v", res.Reasons)
		}
	})

	t.Run("allowedPaths rejects out-of-list and empty paths", func(t *testing.T) {
		in := sampleCompileInput()
		in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{AllowedPaths: []string{"config/"}}
		compiled, err := Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := cedarpolicy.NewEvaluator("allowed-paths", compiled.CedarText)
		if err != nil {
			t.Fatal(err)
		}
		ci := cedarInputFor(in)
		ci.Approved = true
		ci.ChangedPaths = []string{"config/ok.yaml"}
		if res, err := ev.Evaluate(ci); err != nil || res.Decision != cedarpolicy.Allow {
			t.Fatalf("expected Allow for config/ok.yaml, got %+v err=%v", res, err)
		}
		ci.ChangedPaths = []string{"infra/other.yaml"}
		if res, err := ev.Evaluate(ci); err != nil || res.Decision != cedarpolicy.Deny {
			t.Fatalf("expected Deny for infra/other.yaml, got %+v err=%v", res, err)
		}
		ci.ChangedPaths = nil
		if res, err := ev.Evaluate(ci); err != nil || res.Decision != cedarpolicy.Deny {
			t.Fatalf("expected Deny for empty ChangedPaths, got %+v err=%v", res, err)
		}
	})

	t.Run("requireApproval flips Allow -> RequireApproval in staging", func(t *testing.T) {
		in := sampleCompileInput()
		in.Environment = "staging"
		in.NamespaceRisk = "medium"
		in.GoldenPath.Spec.Risk = v1alpha1.RiskMedium
		in.ResourceBinding.Spec.Risk = v1alpha1.RiskMedium
		in.ToolAdapter.Spec.Risk = v1alpha1.RiskMedium

		baseComp, err := Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		baseEv, _ := cedarpolicy.NewEvaluator("base", baseComp.CedarText)
		ci := cedarInputFor(in)
		ci.Risk = "Medium"
		ci.Approved = false
		if r, err := baseEv.Evaluate(ci); err != nil || r.Decision != cedarpolicy.Allow {
			t.Fatalf("expected Allow before requireApproval, got %+v err=%v", r, err)
		}

		in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{RequireApproval: boolPtr(true)}
		tightComp, err := Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		if tightComp.Digest == baseComp.Digest {
			t.Fatal("expected policy digest to change when requireApproval=true is added")
		}
		tightEv, _ := cedarpolicy.NewEvaluator("tight", tightComp.CedarText)
		r, err := tightEv.Evaluate(ci)
		if err != nil {
			t.Fatal(err)
		}
		if r.Decision != cedarpolicy.RequireApproval {
			t.Fatalf("expected RequireApproval, got %s (%v)", r.Decision, r.Reasons)
		}
	})

	t.Run("environments whitelist denies non-matching env", func(t *testing.T) {
		in := sampleCompileInput()
		in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{Environments: []string{"staging"}}
		compiled, err := Compile(in)
		if err != nil {
			t.Fatal(err)
		}
		ev, _ := cedarpolicy.NewEvaluator("envs", compiled.CedarText)
		ci := cedarInputFor(in)
		ci.Approved = true
		if r, err := ev.Evaluate(ci); err != nil || r.Decision != cedarpolicy.Deny {
			t.Fatalf("expected Deny in prod when environments=[staging], got %+v err=%v", r, err)
		}
	})
}

func TestEffectiveRiskMaxAcrossFourSourcesAndAgentCap(t *testing.T) {
	in := sampleCompileInput()
	in.NamespaceRisk = "low"
	in.ResourceBinding.Spec.Form = v1alpha1.OwnershipNativeOwned
	in.ResourceBinding.Spec.Risk = v1alpha1.RiskLow
	in.GoldenPath.Spec.Risk = v1alpha1.RiskLow
	in.ToolAdapter.Spec.Risk = v1alpha1.RiskLow
	in.Agent.Spec.MaxRisk = v1alpha1.RiskCritical
	in.ToolGrant.Spec.MaxRisk = v1alpha1.RiskCritical

	cases := []struct {
		name   string
		mutate func(*CompileInput)
		want   v1alpha1.RiskLevel
	}{
		{name: "namespace raises risk", mutate: func(c *CompileInput) { c.NamespaceRisk = "high" }, want: v1alpha1.RiskHigh},
		{name: "binding raises risk", mutate: func(c *CompileInput) { c.ResourceBinding.Spec.Risk = v1alpha1.RiskHigh }, want: v1alpha1.RiskHigh},
		{name: "goldenPath raises risk", mutate: func(c *CompileInput) { c.GoldenPath.Spec.Risk = v1alpha1.RiskMedium }, want: v1alpha1.RiskMedium},
		{name: "toolAdapter raises risk", mutate: func(c *CompileInput) { c.ToolAdapter.Spec.Risk = v1alpha1.RiskCritical }, want: v1alpha1.RiskCritical},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci := in
			gp := *in.GoldenPath
			rb := *in.ResourceBinding
			ta := *in.ToolAdapter
			ci.GoldenPath, ci.ResourceBinding, ci.ToolAdapter = &gp, &rb, &ta
			tc.mutate(&ci)
			compiled, err := Compile(ci)
			if err != nil {
				t.Fatalf("Compile failed: %v", err)
			}
			if compiled.EffectiveRisk != tc.want {
				t.Fatalf("got effectiveRisk=%s want %s", compiled.EffectiveRisk, tc.want)
			}
		})
	}

	// Agent maxRisk below effectiveRisk must fail closed.
	lowAgent := sampleCompileInput()
	lowAgent.GoldenPath.Spec.Risk = v1alpha1.RiskLow
	lowAgent.NamespaceRisk = "high"
	lowAgent.Agent.Spec.MaxRisk = v1alpha1.RiskLow
	if _, err := Compile(lowAgent); err == nil {
		t.Fatal("expected error when Agent.spec.maxRisk < effectiveRisk")
	}
}

func TestNegativeRelaxationAndInjectionCases(t *testing.T) {
	// 1. maxFilesChanged > 10 rejected at compile time.
	in1 := sampleCompileInput()
	in1.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{MaxFilesChanged: int64Ptr(50)}
	if _, err := Compile(in1); err == nil {
		t.Fatal("expected relaxation error for maxFilesChanged=50")
	} else {
		var ce *CompileError
		if !errors.As(err, &ce) || ce.Reason != ReasonRelaxationRejected {
			t.Fatalf("expected PolicyRelaxationRejected, got %v", err)
		}
	}

	// 2. requireApproval: false rejected at compile time.
	in2 := sampleCompileInput()
	in2.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{RequireApproval: boolPtr(false)}
	if _, err := Compile(in2); err == nil {
		t.Fatal("expected relaxation error for requireApproval=false")
	} else {
		var ce *CompileError
		if !errors.As(err, &ce) || ce.Reason != ReasonRelaxationRejected {
			t.Fatalf("expected PolicyRelaxationRejected, got %v", err)
		}
	}

	// 3. allowedPaths targeting secrets rejected at compile time.
	for _, pat := range []string{"secrets/", "secrets/*", "app/secrets/", "secrets"} {
		in3 := sampleCompileInput()
		in3.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{AllowedPaths: []string{pat}}
		if _, err := Compile(in3); err == nil {
			t.Fatalf("expected relaxation error for allowedPaths=%q", pat)
		} else {
			var ce *CompileError
			if !errors.As(err, &ce) || ce.Reason != ReasonRelaxationRejected {
				t.Fatalf("expected PolicyRelaxationRejected for %q, got %v", pat, err)
			}
		}
	}

	// 4. Risk downgrade attempt (low GoldenPath under high Namespace) still enforces RequireApproval.
	in4 := sampleCompileInput()
	in4.NamespaceRisk = "high"
	in4.GoldenPath.Spec.Risk = v1alpha1.RiskLow
	in4.ResourceBinding.Spec.Risk = v1alpha1.RiskLow
	in4.ToolAdapter.Spec.Risk = v1alpha1.RiskLow
	comp4, err := Compile(in4)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if comp4.EffectiveRisk != v1alpha1.RiskHigh {
		t.Fatalf("expected effectiveRisk=High, got %s", comp4.EffectiveRisk)
	}
	ev4, _ := cedarpolicy.NewEvaluator("risk-downgrade", comp4.CedarText)
	req4 := cedarInputFor(in4)
	req4.Risk = "Low" // attempted runtime downgrade must be blocked by compiled:effective-risk
	req4.Approved = true
	if r, err := ev4.Evaluate(req4); err != nil || r.Decision != cedarpolicy.Deny {
		t.Fatalf("expected Deny on runtime risk downgrade, got %+v err=%v", r, err)
	}
	req4.Risk = "High"
	req4.Approved = false
	if r, err := ev4.Evaluate(req4); err != nil || r.Decision != cedarpolicy.RequireApproval {
		t.Fatalf("expected RequireApproval for effectiveRisk=High, got %+v err=%v", r, err)
	}

	// 5. Cedar injection attempts in forbidPaths / environment / grant name rejected.
	badPats := []string{
		`config/"); permit(principal, action, resource); //`,
		"config/../secrets/",
		"/abs/path",
		`config\win`,
		"config/\npermit",
	}
	for _, bad := range badPats {
		in5 := sampleCompileInput()
		in5.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{ForbidPaths: []string{bad}}
		if _, err := Compile(in5); err == nil {
			t.Fatalf("expected injection/invalid path error for %q", bad)
		}
	}
}

func decisionRank(d cedarpolicy.Decision) int {
	switch d {
	case cedarpolicy.Allow:
		return 3
	case cedarpolicy.RequireApproval:
		return 2
	case cedarpolicy.RejectWithFeedback:
		return 1
	default:
		return 0
	}
}

func TestMonotonicityProperty1000(t *testing.T) {
	const seed int64 = 20261225
	const trials = 1000
	rng := rand.New(rand.NewSource(seed))

	envs := []string{"prod", "staging", "dev"}
	risks := []v1alpha1.RiskLevel{v1alpha1.RiskLow, v1alpha1.RiskMedium, v1alpha1.RiskHigh, v1alpha1.RiskCritical}
	forms := []v1alpha1.OwnershipForm{
		v1alpha1.OwnershipNativeOwned,
		v1alpha1.OwnershipBound,
		v1alpha1.OwnershipSharedProvider,
		v1alpha1.OwnershipExternalUnowned,
	}
	safePaths := []string{
		"config/app.yaml",
		"config/critical/db.yaml",
		"app/service.yaml",
		"infra/net.yaml",
		"secrets/key.yaml",
		"app/secrets/tok.yaml",
		"docs/readme.md",
		"Secrets/api-key.yaml",
		"app/Secrets/tok.yaml",
		"config/./app.yaml",
		"config/prod/deep/nested.yaml",
	}
	forbidPool := []string{"config/critical/", "infra/", "docs/", "app/service.yaml", "config/*.tmp",
		"config/./critical/", "./infra/", "config//critical/", "CONFIG/"}
	allowPool := []string{"config/", "app/", "infra/", "docs/", "config/*.yaml", "./config/", "config/./", "app/*.yaml"}

	for i := 0; i < trials; i++ {
		env := envs[rng.Intn(len(envs))]
		gpRisk := risks[rng.Intn(len(risks))]
		rbRisk := risks[rng.Intn(len(risks))]
		taRisk := risks[rng.Intn(len(risks))]

		in := sampleCompileInput()
		in.Environment = env
		in.NamespaceRisk = ""
		in.GoldenPath.Spec.Risk = gpRisk
		in.ResourceBinding.Spec.Form = forms[rng.Intn(len(forms))]
		in.ResourceBinding.Spec.ProviderRef = nil
		in.ResourceBinding.Spec.ExternalID = ""
		switch in.ResourceBinding.Spec.Form {
		case v1alpha1.OwnershipSharedProvider:
			in.ResourceBinding.Spec.ProviderRef = &v1alpha1.ResourceRef{Kind: "ServiceBinding", Name: "provider-ref"}
		case v1alpha1.OwnershipExternalUnowned:
			in.ResourceBinding.Spec.ExternalID = "ext:resource-1"
		}
		in.ResourceBinding.Spec.Risk = rbRisk
		in.ToolAdapter.Spec.Risk = taRisk
		in.Agent.Spec.MaxRisk = v1alpha1.RiskCritical
		in.ToolGrant.Spec.MaxRisk = v1alpha1.RiskCritical

		cond := &v1alpha1.ToolGrantConditions{}
		if rng.Intn(2) == 0 {
			maxF := int64(1 + rng.Intn(int(BaselineMaxFilesChanged)))
			cond.MaxFilesChanged = &maxF
		}
		if rng.Intn(2) == 0 {
			cond.RequireApproval = boolPtr(true)
		}
		if rng.Intn(2) == 0 {
			cond.Environments = []string{envs[rng.Intn(len(envs))]}
		}
		nf := rng.Intn(3)
		for j := 0; j < nf; j++ {
			cond.ForbidPaths = append(cond.ForbidPaths, forbidPool[rng.Intn(len(forbidPool))])
		}
		if rng.Intn(3) == 0 {
			na := 1 + rng.Intn(2)
			for j := 0; j < na; j++ {
				cond.AllowedPaths = append(cond.AllowedPaths, allowPool[rng.Intn(len(allowPool))])
			}
		}
		in.ToolGrant.Spec.Conditions = cond

		compiled, err := Compile(in)
		if err != nil {
			t.Fatalf("trial %d compile failed unexpectedly: %v (cond=%+v)", i, err, cond)
		}
		// AST check: exact 2 baseline permits (permit-apply, permit-propose).
		ps, err := cedar.NewPolicySetFromBytes("prop", []byte(compiled.CedarText))
		if err != nil {
			t.Fatalf("trial %d parse failed: %v", i, err)
		}
		idKey, err := cedar.NewAnnotationKey("id")
		if err != nil {
			t.Fatalf("trial %d annotation key failed: %v", i, err)
		}
		permitIDs := map[string]struct{}{}
		permits := 0
		for _, p := range ps.All() {
			if p.Effect() == cedar.Permit {
				permits++
				permitIDs[string(p.Annotations()[idKey])] = struct{}{}
			}
		}
		_, hasApply := permitIDs["permit-apply"]
		_, hasPropose := permitIDs["permit-propose"]
		if permits != cedarpolicy.BaselinePermitCount || len(permitIDs) != cedarpolicy.BaselinePermitCount || !hasApply || !hasPropose {
			t.Fatalf("trial %d violated baseline permit invariant: got %d (%v)", i, permits, permitIDs)
		}

		ev, err := cedarpolicy.NewEvaluator(fmt.Sprintf("prop-%d", i), compiled.CedarText)
		if err != nil {
			t.Fatalf("trial %d evaluator failed: %v", i, err)
		}

		// Evaluate against identical effective environment & risk on both baseline and compiled
		// for both apply (write) and propose (read-only) actions.
		numPaths := 1 + rng.Intn(4)
		paths := make([]string, numPaths)
		for j := 0; j < numPaths; j++ {
			paths[j] = safePaths[rng.Intn(len(safePaths))]
		}
		for _, act := range []string{cedarpolicy.ActionApply, cedarpolicy.ActionPropose} {
			req := cedarpolicy.Input{
				Principal:        compiled.Principal,
				Action:           act,
				Resource:         compiled.Resource,
				ResourceKind:     compiled.ResourceKind,
				Environment:      compiled.EffectiveEnvironment,
				Risk:             string(compiled.EffectiveRisk),
				Approved:         rng.Intn(2) == 0,
				ProposalComplete: rng.Intn(2) == 0,
				FilesChanged:     1 + rng.Intn(15),
				ChangedPaths:     paths,
			}
			baseRes, err := cedarpolicy.Evaluate(req)
			if err != nil {
				t.Fatalf("trial %d (%s) baseline eval error: %v", i, act, err)
			}
			compRes, err := ev.Evaluate(req)
			if err != nil {
				t.Fatalf("trial %d (%s) compiled eval error: %v", i, act, err)
			}
			// Monotonicity invariant (four-state total order): pure-forbid
			// compilation can only move Allow > RequireApproval >
			// RejectWithFeedback > Deny downward, never upward. This subsumes
			// "baseline != Allow => compiled != Allow" and "Deny stays Deny",
			// and also forbids RejectWithFeedback -> RequireApproval.
			if decisionRank(compRes.Decision) > decisionRank(baseRes.Decision) {
				t.Fatalf("trial %d (%s) RELAXATION: baseline=%s compiled=%s req=%+v cond=%+v", i, act, baseRes.Decision, compRes.Decision, req, cond)
			}
			// Progressive tightening (every 10th trial): adding conditions
			// must never raise the decision rank either.
			if i%10 == 0 {
				tighter := *cond
				tighter.RequireApproval = boolPtr(true)
				tighter.ForbidPaths = append(append([]string{}, cond.ForbidPaths...), "docs/")
				inT := in
				grantT := *in.ToolGrant
				grantT.Spec.Conditions = &tighter
				inT.ToolGrant = &grantT
				compiledT, err := Compile(inT)
				if err != nil {
					t.Fatalf("trial %d tighter compile failed: %v", i, err)
				}
				evT, err := cedarpolicy.NewEvaluator(fmt.Sprintf("prop-tight-%d", i), compiledT.CedarText)
				if err != nil {
					t.Fatal(err)
				}
				tightRes, err := evT.Evaluate(req)
				if err != nil {
					t.Fatal(err)
				}
				if decisionRank(tightRes.Decision) > decisionRank(compRes.Decision) {
					t.Fatalf("trial %d (%s) PROGRESSIVE RELAXATION: compiled=%s tighter=%s req=%+v", i, act, compRes.Decision, tightRes.Decision, req)
				}
			}
		}
	}
	t.Logf("TestMonotonicityProperty1000 PASS (seed=%d, trials=%d, 0 relaxations)", seed, trials)
}

func TestEffectiveRiskResourceBindingFormFloors(t *testing.T) {
	cases := []struct {
		form v1alpha1.OwnershipForm
		want v1alpha1.RiskLevel
	}{
		{form: v1alpha1.OwnershipNativeOwned, want: v1alpha1.RiskLow},
		{form: v1alpha1.OwnershipBound, want: v1alpha1.RiskMedium},
		{form: v1alpha1.OwnershipSharedProvider, want: v1alpha1.RiskHigh},
		{form: v1alpha1.OwnershipExternalUnowned, want: v1alpha1.RiskHigh},
	}
	for _, tc := range cases {
		t.Run(string(tc.form), func(t *testing.T) {
			binding := &v1alpha1.ResourceBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "rb"},
				Spec:       v1alpha1.ResourceBindingSpec{Form: tc.form, Risk: v1alpha1.RiskLow},
			}
			path := &v1alpha1.GoldenPath{Spec: v1alpha1.GoldenPathSpec{Risk: v1alpha1.RiskLow}}
			adapter := &v1alpha1.ToolAdapter{Spec: v1alpha1.ToolAdapterSpec{Risk: v1alpha1.RiskLow}}
			got, err := EffectiveRisk("low", binding, path, adapter)
			if err != nil {
				t.Fatalf("EffectiveRisk(%s) error: %v", tc.form, err)
			}
			if got != tc.want {
				t.Fatalf("EffectiveRisk(%s) = %s, want %s", tc.form, got, tc.want)
			}
		})
	}
}

func TestResourceBindingFormApprovalPolicies(t *testing.T) {
	lowInput := func(env string, form v1alpha1.OwnershipForm) CompileInput {
		in := sampleCompileInput()
		in.Environment = env
		in.NamespaceRisk = "low"
		in.GoldenPath.Spec.Risk = v1alpha1.RiskLow
		in.ResourceBinding.Spec.Form = form
		in.ResourceBinding.Spec.Risk = v1alpha1.RiskLow
		in.ResourceBinding.Spec.ProviderRef = nil
		in.ResourceBinding.Spec.ExternalID = ""
		switch form {
		case v1alpha1.OwnershipSharedProvider:
			in.ResourceBinding.Spec.ProviderRef = &v1alpha1.ResourceRef{Kind: "ServiceBinding", Name: "shared-provider-1"}
		case v1alpha1.OwnershipExternalUnowned:
			in.ResourceBinding.Spec.ExternalID = "ext:payment-gateway-1"
		}
		in.ToolAdapter.Spec.Risk = v1alpha1.RiskLow
		in.Agent.Spec.MaxRisk = v1alpha1.RiskHigh
		in.ToolGrant.Spec.MaxRisk = v1alpha1.RiskHigh
		return in
	}

	for _, env := range []string{"test", "dev"} {
		t.Run("ExternalUnowned low "+env+" requires approval", func(t *testing.T) {
			in := lowInput(env, v1alpha1.OwnershipExternalUnowned)
			compiled, err := Compile(in)
			if err != nil {
				t.Fatalf("Compile error: %v", err)
			}
			if compiled.EffectiveRisk != v1alpha1.RiskHigh {
				t.Fatalf("got EffectiveRisk=%s want High", compiled.EffectiveRisk)
			}
			ci := cedarInputFor(in)
			ci.Risk = string(compiled.EffectiveRisk)
			ci.Approved = false
			res, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, ci)
			if err != nil {
				t.Fatalf("EvaluateCompiled(approved=false): %v", err)
			}
			if res.Decision == cedarpolicy.Allow || res.Decision != cedarpolicy.RequireApproval {
				t.Fatalf("expected RequireApproval for ExternalUnowned (%s) approved=false, got %s (%v)", env, res.Decision, res.Reasons)
			}
			if !strings.Contains(strings.Join(res.Reasons, "; "), "compiled:form-external-unowned-require-approval") {
				t.Fatalf("expected form-external-unowned forbid reason, got %v", res.Reasons)
			}
			ci.Approved = true
			resOK, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, ci)
			if err != nil {
				t.Fatalf("EvaluateCompiled(approved=true): %v", err)
			}
			if resOK.Decision != cedarpolicy.Allow {
				t.Fatalf("expected Allow for ExternalUnowned (%s) approved=true, got %s (%v)", env, resOK.Decision, resOK.Reasons)
			}
		})

		t.Run("SharedProvider low "+env+" requires approval", func(t *testing.T) {
			in := lowInput(env, v1alpha1.OwnershipSharedProvider)
			compiled, err := Compile(in)
			if err != nil {
				t.Fatalf("Compile error: %v", err)
			}
			if compiled.EffectiveRisk != v1alpha1.RiskHigh {
				t.Fatalf("got EffectiveRisk=%s want High", compiled.EffectiveRisk)
			}
			ci := cedarInputFor(in)
			ci.Risk = string(compiled.EffectiveRisk)
			ci.Approved = false
			res, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, ci)
			if err != nil {
				t.Fatalf("EvaluateCompiled(approved=false): %v", err)
			}
			if res.Decision != cedarpolicy.RequireApproval {
				t.Fatalf("expected RequireApproval for SharedProvider (%s) approved=false, got %s (%v)", env, res.Decision, res.Reasons)
			}
			if !strings.Contains(strings.Join(res.Reasons, "; "), "compiled:form-shared-provider-require-approval") {
				t.Fatalf("expected form-shared-provider forbid reason, got %v", res.Reasons)
			}
			ci.Approved = true
			resOK, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, ci)
			if err != nil {
				t.Fatalf("EvaluateCompiled(approved=true): %v", err)
			}
			if resOK.Decision != cedarpolicy.Allow {
				t.Fatalf("expected Allow for SharedProvider (%s) approved=true, got %s (%v)", env, resOK.Decision, resOK.Reasons)
			}
		})
	}

	t.Run("NativeOwned low test allows without approval", func(t *testing.T) {
		in := lowInput("test", v1alpha1.OwnershipNativeOwned)
		compiled, err := Compile(in)
		if err != nil {
			t.Fatalf("Compile error: %v", err)
		}
		if compiled.EffectiveRisk != v1alpha1.RiskLow {
			t.Fatalf("got EffectiveRisk=%s want Low", compiled.EffectiveRisk)
		}
		ci := cedarInputFor(in)
		ci.Risk = string(compiled.EffectiveRisk)
		ci.Approved = false
		res, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, ci)
		if err != nil {
			t.Fatalf("EvaluateCompiled: %v", err)
		}
		if res.Decision != cedarpolicy.Allow {
			t.Fatalf("expected Allow for NativeOwned low test approved=false, got %s (%v)", res.Decision, res.Reasons)
		}
	})
}

func TestResourceBindingFormStructuralInvariants(t *testing.T) {
	cases := []struct {
		name      string
		form      v1alpha1.OwnershipForm
		provRef   *v1alpha1.ResourceRef
		extID     string
		wantErr   bool
		wantParts []string
	}{
		{
			name:      "SharedProvider missing providerRef",
			form:      v1alpha1.OwnershipSharedProvider,
			provRef:   nil,
			wantErr:   true,
			wantParts: []string{"SharedProvider", "providerRef"},
		},
		{
			name:      "SharedProvider empty providerRef name",
			form:      v1alpha1.OwnershipSharedProvider,
			provRef:   &v1alpha1.ResourceRef{Kind: "ServiceBinding", Name: "   "},
			wantErr:   true,
			wantParts: []string{"SharedProvider", "providerRef"},
		},
		{
			name:    "SharedProvider valid providerRef",
			form:    v1alpha1.OwnershipSharedProvider,
			provRef: &v1alpha1.ResourceRef{Kind: "ServiceBinding", Name: "risk-binding"},
			wantErr: false,
		},
		{
			name:      "ExternalUnowned missing externalID",
			form:      v1alpha1.OwnershipExternalUnowned,
			extID:     "",
			wantErr:   true,
			wantParts: []string{"ExternalUnowned", "externalID"},
		},
		{
			name:      "ExternalUnowned whitespace externalID",
			form:      v1alpha1.OwnershipExternalUnowned,
			extID:     "   ",
			wantErr:   true,
			wantParts: []string{"ExternalUnowned", "externalID"},
		},
		{
			name:    "ExternalUnowned valid externalID",
			form:    v1alpha1.OwnershipExternalUnowned,
			extID:   "ext:legacy-db-1",
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := sampleCompileInput()
			in.ResourceBinding.Spec.Form = tc.form
			in.ResourceBinding.Spec.ProviderRef = tc.provRef
			in.ResourceBinding.Spec.ExternalID = tc.extID
			_, err := Compile(in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected Compile error for %s", tc.name)
				}
				var ce *CompileError
				if !errors.As(err, &ce) || ce.Reason != ReasonCompileFailed {
					t.Fatalf("expected PolicyCompileFailed, got %v", err)
				}
				for _, part := range tc.wantParts {
					if !strings.Contains(err.Error(), part) {
						t.Fatalf("error %q missing expected substring %q", err.Error(), part)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("expected Compile success for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestResourceBindingFormInvalidOrMissingFailsClosed(t *testing.T) {
	for _, form := range []v1alpha1.OwnershipForm{"", "InvalidForm"} {
		t.Run("form="+string(form), func(t *testing.T) {
			in := sampleCompileInput()
			in.ResourceBinding.Spec.Form = form
			if _, err := EffectiveRisk("low", in.ResourceBinding, in.GoldenPath, in.ToolAdapter); err == nil {
				t.Fatalf("expected EffectiveRisk error for form=%q", form)
			} else {
				var ce *CompileError
				if !errors.As(err, &ce) || ce.Reason != ReasonCompileFailed {
					t.Fatalf("expected PolicyCompileFailed, got %v", err)
				}
			}
			if _, err := Compile(in); err == nil {
				t.Fatalf("expected Compile error for form=%q", form)
			} else {
				var ce *CompileError
				if !errors.As(err, &ce) || ce.Reason != ReasonCompileFailed {
					t.Fatalf("expected PolicyCompileFailed, got %v", err)
				}
			}
		})
	}
}

func TestReadOnlyPathMutualExclusionAndOwnershipForms(t *testing.T) {
	forms := []struct {
		name string
		form v1alpha1.OwnershipForm
		prov *v1alpha1.ResourceRef
		ext  string
	}{
		{"prod+High Bound", v1alpha1.OwnershipBound, nil, ""},
		{"prod+High SharedProvider", v1alpha1.OwnershipSharedProvider, &v1alpha1.ResourceRef{Kind: "ServiceBinding", Name: "risk-svc"}, ""},
		{"prod+High ExternalUnowned", v1alpha1.OwnershipExternalUnowned, nil, "ext:gw-1"},
	}
	for _, tc := range forms {
		t.Run(tc.name, func(t *testing.T) {
			in := sampleCompileInput()
			in.ReadOnly = true
			in.ToolAdapter = nil
			in.ToolGrant = nil
			in.ResourceBinding.Spec.Form = tc.form
			in.ResourceBinding.Spec.ProviderRef = tc.prov
			in.ResourceBinding.Spec.ExternalID = tc.ext
			in.ReadToolGrants = []*v1alpha1.ToolGrant{{
				ObjectMeta: metav1.ObjectMeta{Name: "read-grant", Namespace: in.Namespace, Generation: 2},
				Spec: v1alpha1.ToolGrantSpec{
					SubjectRef: v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
					Tool:       "read-tool",
					TargetRef:  v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
					Actions:    []string{"read"},
					MaxRisk:    v1alpha1.RiskHigh,
				},
			}}

			compiled, err := Compile(in)
			if err != nil {
				t.Fatalf("Compile(ReadOnly) failed: %v", err)
			}
			// propose -> Allow without approval.
			propReq := cedarInputFor(in)
			propReq.Action = cedarpolicy.ActionPropose
			propReq.Approved = false
			propRes, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, propReq)
			if err != nil || propRes.Decision != cedarpolicy.Allow {
				t.Fatalf("expected Allow for ReadOnly propose, got %+v err=%v", propRes, err)
			}
			// apply -> hard Deny even when approved=true.
			applyReq := propReq
			applyReq.Action = cedarpolicy.ActionApply
			applyReq.Approved = true
			applyRes, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, applyReq)
			if err != nil || applyRes.Decision != cedarpolicy.Deny {
				t.Fatalf("expected Deny for apply on ReadOnly policy, got %+v err=%v", applyRes, err)
			}
			if !strings.Contains(strings.Join(applyRes.Reasons, "; "), "compiled:forbid-apply-on-readonly-path") {
				t.Fatalf("expected mutual exclusion forbid reason, got %v", applyRes.Reasons)
			}
		})
	}

	t.Run("WritePath forbids propose and keeps apply RequireApproval", func(t *testing.T) {
		in := sampleCompileInput()
		compiled, err := Compile(in)
		if err != nil {
			t.Fatalf("Compile(WritePath) failed: %v", err)
		}
		propReq := cedarInputFor(in)
		propReq.Action = cedarpolicy.ActionPropose
		propReq.Approved = false
		propRes, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, propReq)
		if err != nil || propRes.Decision != cedarpolicy.Deny {
			t.Fatalf("expected Deny for propose on WritePath, got %+v err=%v", propRes, err)
		}
		if !strings.Contains(strings.Join(propRes.Reasons, "; "), "compiled:forbid-propose-on-write-path") {
			t.Fatalf("expected write-path mutual exclusion reason, got %v", propRes.Reasons)
		}
		applyReq := propReq
		applyReq.Action = cedarpolicy.ActionApply
		applyRes, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, applyReq)
		if err != nil || applyRes.Decision != cedarpolicy.RequireApproval {
			t.Fatalf("expected RequireApproval for WritePath apply, got %+v err=%v", applyRes, err)
		}
	})
}

func TestReadToolGrantConditionsFieldByField(t *testing.T) {
	makeReadGrant := func(actions []string, cond *v1alpha1.ToolGrantConditions) *v1alpha1.ToolGrant {
		return &v1alpha1.ToolGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "rg-cond", Namespace: "payment-prod", Generation: 1},
			Spec: v1alpha1.ToolGrantSpec{
				SubjectRef: v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
				Tool:       "git-config-rollback",
				TargetRef:  v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
				Actions:    actions,
				MaxRisk:    v1alpha1.RiskHigh,
				Conditions: cond,
			},
		}
	}
	baseRead := func(g *v1alpha1.ToolGrant) CompileInput {
		in := sampleCompileInput()
		in.ReadOnly = true
		in.ToolAdapter = nil
		in.ToolGrant = nil
		in.ReadToolGrants = []*v1alpha1.ToolGrant{g}
		return in
	}

	t.Run("environments match compiles rule and records provenance", func(t *testing.T) {
		in := baseRead(makeReadGrant([]string{"read"}, &v1alpha1.ToolGrantConditions{Environments: []string{"prod"}}))
		compiled, err := Compile(in)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(compiled.CedarText, "read-grant:rg-cond:environments") {
			t.Fatalf("expected compiled read-grant environments forbid, got:\n%s", compiled.CedarText)
		}
		if len(compiled.Sources.ReadToolGrants) != 1 ||
			compiled.Sources.ReadToolGrants[0].Conditions == nil ||
			len(compiled.Sources.ReadToolGrants[0].Conditions.Environments) != 1 ||
			compiled.Sources.ReadToolGrants[0].Conditions.Environments[0] != "prod" {
			t.Fatalf("unexpected ReadToolGrants provenance: %+v", compiled.Sources.ReadToolGrants)
		}
	})

	errCases := []struct {
		name       string
		actions    []string
		cond       *v1alpha1.ToolGrantConditions
		wantReason string
	}{
		{"environments mismatch", []string{"read"}, &v1alpha1.ToolGrantConditions{Environments: []string{"staging"}}, ReasonReadGrantEnvironmentDenied},
		{"requireApproval true", []string{"read"}, &v1alpha1.ToolGrantConditions{RequireApproval: boolPtr(true)}, ReasonReadGrantConditionUnsupported},
		{"requireApproval false", []string{"read"}, &v1alpha1.ToolGrantConditions{RequireApproval: boolPtr(false)}, ReasonRelaxationRejected},
		{"maxFilesChanged 3", []string{"read"}, &v1alpha1.ToolGrantConditions{MaxFilesChanged: int64Ptr(3)}, ReasonReadGrantConditionUnsupported},
		{"maxFilesChanged 50", []string{"read"}, &v1alpha1.ToolGrantConditions{MaxFilesChanged: int64Ptr(50)}, ReasonRelaxationRejected},
		{"forbidPaths", []string{"read"}, &v1alpha1.ToolGrantConditions{ForbidPaths: []string{"config/critical/"}}, ReasonReadGrantConditionUnsupported},
		{"allowedPaths safe", []string{"read"}, &v1alpha1.ToolGrantConditions{AllowedPaths: []string{"config/"}}, ReasonReadGrantConditionUnsupported},
		{"allowedPaths secrets", []string{"read"}, &v1alpha1.ToolGrantConditions{AllowedPaths: []string{"secrets/"}}, ReasonRelaxationRejected},
		{"shared read+apply with maxFilesChanged", []string{"read", "apply"}, &v1alpha1.ToolGrantConditions{MaxFilesChanged: int64Ptr(3)}, ReasonReadGrantConditionUnsupported},
		{"shared read+apply with forbidPaths", []string{"read", "apply"}, &v1alpha1.ToolGrantConditions{ForbidPaths: []string{"config/critical/"}}, ReasonReadGrantConditionUnsupported},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile(baseRead(makeReadGrant(tc.actions, tc.cond)))
			var ce *CompileError
			if !errors.As(err, &ce) || ce.Reason != tc.wantReason {
				t.Fatalf("got err=%v, want %s", err, tc.wantReason)
			}
		})
	}

	t.Run("shared read+apply grant with nil or matching environments succeeds", func(t *testing.T) {
		for _, cond := range []*v1alpha1.ToolGrantConditions{nil, {Environments: []string{"prod"}}} {
			shared := makeReadGrant([]string{"read", "apply"}, cond)
			in := sampleCompileInput()
			in.ToolGrant = shared
			in.ReadToolGrants = []*v1alpha1.ToolGrant{shared}
			if _, err := Compile(in); err != nil {
				t.Fatalf("shared grant cond=%+v failed: %v", cond, err)
			}
		}
	})
}

func TestPathPatternNormalizationTargetsSecretsAndCanonicalSortDedup(t *testing.T) {
	t.Run("forbidPaths with embedded dot/slash normalizes and blocks runtime path", func(t *testing.T) {
		cases := []struct {
			forbidPat   string
			runtimePath string
		}{
			{"config/./critical/", "config/critical/db.yaml"},
			{"config/./payment.yaml", "config/payment.yaml"},
			{"config/.", "config/payment.yaml"},
			{"././config/critical/", "config/critical/db.yaml"},
			{".//config/critical/", "config/critical/db.yaml"},
			{"config//critical//", "config/critical/db.yaml"},
		}
		for _, tc := range cases {
			in := sampleCompileInput()
			in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{ForbidPaths: []string{tc.forbidPat}}
			compiled, err := Compile(in)
			if err != nil {
				t.Fatalf("Compile(%q) failed: %v", tc.forbidPat, err)
			}
			ci := cedarInputFor(in)
			ci.Approved = true
			ci.ChangedPaths = []string{tc.runtimePath}
			res, err := cedarpolicy.EvaluateCompiled(compiled.Digest, compiled.CedarText, ci)
			if err != nil {
				t.Fatalf("EvaluateCompiled(%q vs %q): %v", tc.forbidPat, tc.runtimePath, err)
			}
			if res.Decision != cedarpolicy.Deny || !strings.Contains(strings.Join(res.Reasons, "; "), "forbid-path-0") {
				t.Fatalf("forbidPaths=[%q] vs %q must Deny with forbid-path-0, got %s (%v)",
					tc.forbidPat, tc.runtimePath, res.Decision, res.Reasons)
			}
		}

		// Degenerate dot/slash patterns must fail compile.
		for _, bad := range []string{"", " ", ".", "./", "./.", ".//", "/", "//", "../x", "config/../x"} {
			in := sampleCompileInput()
			in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{ForbidPaths: []string{bad}}
			if _, err := Compile(in); err == nil {
				t.Fatalf("expected degenerate/traversal pattern %q to fail Compile", bad)
			}
		}
	})

	t.Run("targetsSecrets rejects wildcard/dot secret patterns without false positives", func(t *testing.T) {
		mustReject := []string{
			"*",
			"sec*",
			"s*",
			"*secrets*",
			"*/x",
			"*/api-key.yaml",
			"app/sec*",
			"app/secrets*",
			"././secrets*",
			"Secrets/",
			"SECRETS/*",
			"app/Secrets/",
		}
		for _, pat := range mustReject {
			in := sampleCompileInput()
			in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{AllowedPaths: []string{pat}}
			_, err := Compile(in)
			var ce *CompileError
			if !errors.As(err, &ce) || ce.Reason != ReasonRelaxationRejected {
				t.Fatalf("allowedPaths=[%q] must fail with PolicyRelaxationRejected, got %v", pat, err)
			}
		}

		mustAllowCompile := []string{
			"config/*",
			"config/*.yaml",
			"app/config/",
			"config/service-*.yaml",
		}
		for _, pat := range mustAllowCompile {
			in := sampleCompileInput()
			in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{AllowedPaths: []string{pat}}
			if _, err := Compile(in); err != nil {
				t.Fatalf("benign allowedPaths=[%q] must compile cleanly, got %v", pat, err)
			}
		}
	})

	t.Run("canonical sort and dedup stabilize digest and condSnap across equivalent inputs", func(t *testing.T) {
		makeComp := func(forbids, allows []string) CompiledPolicy {
			in := sampleCompileInput()
			in.ToolGrant.Spec.Conditions = &v1alpha1.ToolGrantConditions{
				ForbidPaths:  forbids,
				AllowedPaths: allows,
			}
			cp, err := Compile(in)
			if err != nil {
				t.Fatalf("Compile(%v, %v) failed: %v", forbids, allows, err)
			}
			return cp
		}

		c1 := makeComp([]string{"a/", "b/"}, []string{"config/", "app/"})
		c2 := makeComp([]string{"b", "a"}, []string{"app", "config"})
		c3 := makeComp([]string{"./a/.", "a/", "b//"}, []string{"./config/", "config", "app/."})

		if c1.Digest != c2.Digest || c1.Digest != c3.Digest {
			t.Fatalf("expected identical digests for equivalent path sets, got c1=%s c2=%s c3=%s",
				c1.Digest, c2.Digest, c3.Digest)
		}
		snap := c3.Sources.ToolGrant.Conditions
		if snap == nil || strings.Join(snap.ForbidPaths, ",") != "a,b" || strings.Join(snap.AllowedPaths, ",") != "app,config" {
			t.Fatalf("expected normalized sorted deduplicated condSnap, got %+v", snap)
		}

		// Single-element forbidPaths keeps forbid-path-0 index unchanged.
		single := makeComp([]string{"config/critical/"}, nil)
		if !strings.Contains(single.CedarText, `grant:git-config-rollback-payment-config:forbid-path-0`) {
			t.Fatalf("expected forbid-path-0 in single-element compiled policy:\n%s", single.CedarText)
		}
	})
}
