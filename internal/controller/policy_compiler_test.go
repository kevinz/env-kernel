package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	temporalclient "go.temporal.io/sdk/client"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/policycompiler"
	"envkernel.io/kernel/pkg/contract"
)

type recordedSignal struct {
	workflowID string
	signalName string
	arg        any
}

type fakeSignalTemporalClient struct {
	temporalclient.Client
	signals []recordedSignal
}

func (f *fakeSignalTemporalClient) SignalWorkflow(_ context.Context, workflowID, _ string, signalName string, arg any) error {
	f.signals = append(f.signals, recordedSignal{workflowID: workflowID, signalName: signalName, arg: arg})
	return nil
}

func TestToolGrantAmbiguousFailsClosed(t *testing.T) {
	scheme := newTestScheme(t)
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-amb", Namespace: "payment-prod", UID: "uid-amb"},
		Spec:       validSpec(),
	}
	g1 := validTestToolGrant()
	g1.Name = "grant-a"
	g2 := validTestToolGrant()
	g2.Name = "grant-b"

	c := newMemClient(scheme, append(baseToolGrantTestObjects(), g1, g2, run)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	assertReconcileFailsWithReason(t, r, c, run, "ToolGrantCheck", "ToolGrantAmbiguous")
}

func TestEffectiveRiskBlocksLowMaxRiskToolGrant(t *testing.T) {
	scheme := newTestScheme(t)
	_ = corev1.AddToScheme(scheme)

	objs := baseToolGrantTestObjects()
	// GoldenPath is Low, but ResourceBinding is High.
	objs[0].(*v1alpha1.GoldenPath).Spec.Risk = v1alpha1.RiskLow
	objs[2].(*v1alpha1.ResourceBinding).Spec.Risk = v1alpha1.RiskHigh
	objs[3].(*v1alpha1.ToolAdapter).Spec.Risk = v1alpha1.RiskLow

	grant := validTestToolGrant()
	grant.Spec.MaxRisk = v1alpha1.RiskLow

	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-risk", Namespace: "payment-prod", UID: "uid-risk"},
		Spec:       validSpec(),
	}
	c := newMemClient(scheme, append(objs, grant, run)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	assertReconcileFailsWithReason(t, r, c, run, "ToolGrantCheck", "ToolGrantScopeMismatch")
}

func TestPolicyRelaxationRejectedWithEvidence(t *testing.T) {
	max50 := int64(50)
	falseVal := false
	cases := []struct {
		name string
		cond *v1alpha1.ToolGrantConditions
	}{
		{name: "maxFilesChanged 50", cond: &v1alpha1.ToolGrantConditions{MaxFilesChanged: &max50}},
		{name: "requireApproval false", cond: &v1alpha1.ToolGrantConditions{RequireApproval: &falseVal}},
		{name: "allowedPaths secrets", cond: &v1alpha1.ToolGrantConditions{AllowedPaths: []string{"secrets/"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-relax", Namespace: "payment-prod", UID: "uid-relax"},
				Spec:       validSpec(),
			}
			grant := validTestToolGrant()
			grant.Spec.Conditions = tc.cond
			c := newMemClient(scheme, append(baseToolGrantTestObjects(), grant, run)...)
			r := &PathRunReconciler{Client: c, Scheme: scheme}
			assertReconcileFailsWithReason(t, r, c, run, "PolicyCompile", "PolicyRelaxationRejected")

			var got v1alpha1.PathRun
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-relax"}, &got); err != nil {
				t.Fatal(err)
			}
			if got.Status.WorkflowID != "" {
				t.Fatalf("expected no workflow started on compile rejection, got %q", got.Status.WorkflowID)
			}
		})
	}
}

func TestToolGrantConditionsChangeLockedPolicyDigest(t *testing.T) {
	scheme := newTestScheme(t)
	grant := validTestToolGrant()
	run1 := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "payment-prod", UID: "uid-1"},
		Spec:       validSpec(),
	}
	c := newMemClient(scheme, append(baseToolGrantTestObjects(), grant, run1)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-1"}}); err != nil {
		t.Fatal(err)
	}
	var got1 v1alpha1.PathRun
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-1"}, &got1); err != nil {
		t.Fatal(err)
	}
	d1 := got1.Status.Pinned.PolicyDigest
	b1 := got1.Status.Pinned.BaselinePolicyDigest

	// Patch maxFilesChanged=3 on ToolGrant; new PathRun gets a new PolicyDigest,
	// same BaselinePolicyDigest, while run-1 keeps d1 pinned.
	max3 := int64(3)
	var g v1alpha1.ToolGrant
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: grant.Name}, &g); err != nil {
		t.Fatal(err)
	}
	g.Spec.Conditions = &v1alpha1.ToolGrantConditions{MaxFilesChanged: &max3}
	if err := c.Update(context.Background(), &g); err != nil {
		t.Fatal(err)
	}

	spec2 := validSpec()
	spec2.DedupeKey = "alert-124:payment-prod:config-rollback"
	run2 := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-2", Namespace: "payment-prod", UID: "uid-2"},
		Spec:       spec2,
	}
	if err := c.Create(context.Background(), run2); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-2"}}); err != nil {
		t.Fatal(err)
	}
	var got2 v1alpha1.PathRun
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-2"}, &got2); err != nil {
		t.Fatal(err)
	}
	if got2.Status.Pinned.PolicyDigest == d1 {
		t.Fatalf("expected PolicyDigest to change when ToolGrant conditions changed (both %s)", d1)
	}
	if got2.Status.Pinned.BaselinePolicyDigest != b1 {
		t.Fatalf("expected BaselinePolicyDigest unchanged: %s vs %s", got2.Status.Pinned.BaselinePolicyDigest, b1)
	}
	if got2.Status.Pinned.ToolGrantName != grant.Name {
		t.Fatalf("expected ToolGrantName=%s, got %q", grant.Name, got2.Status.Pinned.ToolGrantName)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-1"}, &got1); err != nil {
		t.Fatal(err)
	}
	if got1.Status.Pinned.PolicyDigest != d1 {
		t.Fatalf("run-1 pinned PolicyDigest drifted: %s -> %s", d1, got1.Status.Pinned.PolicyDigest)
	}
}

func TestApprovalBlocksRevokedToolGrantInTemporalSignalAndMockDriver(t *testing.T) {
	t.Run("syncApprovalSignal blocks Approved and sends abort signal", func(t *testing.T) {
		key := testApprovalHMACKey()
		t.Setenv(contract.ApprovalHMACKeyEnv, key)
		fixedNow := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
		prev := contract.BuildProposalPreview(contract.Input{Tool: "git-config-rollback"}, contract.Proposal{
			Target:  "config/app.yaml",
			Files:   []string{"config/app.yaml"},
			Content: "timeout_ms: 3000\n",
			Summary: "revoked grant test",
		})
		prevDigest := contract.PreviewDigest(prev)
		expAt := fixedNow.Add(time.Hour).Format(time.RFC3339)

		scheme := newTestScheme(t)
		_ = corev1.AddToScheme(scheme)
		fakeTC := &fakeSignalTemporalClient{}

		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{Name: "run-rev", Namespace: "payment-prod", UID: "uid-rev"},
			Spec:       validSpec(),
			Status: v1alpha1.PathRunStatus{
				Phase:       v1alpha1.PathRunWaitingApproval,
				WorkflowID:  "pathrun-uid-rev",
				ApprovalRef: &v1alpha1.ResourceRef{Kind: "Approval", Name: "run-rev-approval", Namespace: "payment-prod"},
				Pinned: &v1alpha1.PinnedDefinitions{
					GoldenPathDigest: "sha256:gp",
					PolicyDigest:     "sha256:pol",
					ToolGrantName:    "grant-payment-config",
				},
			},
		}
		approval := &v1alpha1.Approval{
			ObjectMeta: metav1.ObjectMeta{Name: "run-rev-approval", Namespace: "payment-prod"},
			Spec: v1alpha1.ApprovalSpec{
				PathRunRef:      v1alpha1.ResourceRef{Kind: "PathRun", Name: "run-rev", Namespace: "payment-prod"},
				Decision:        v1alpha1.ApprovalApproved,
				DecidedBy:       "demo-human",
				RequestedBy:     "system:serviceaccount:payment-prod:sre-agent",
				ProposalDigest:  "sha256:prop-rev",
				ProposalPreview: toAPIProposalPreview(&prev),
				PreviewDigest:   prevDigest,
				ExpiresAt:       expAt,
			},
		}
		// ToolGrant intentionally absent (revoked while waiting approval).
		c := newMemClient(scheme, append(baseToolGrantTestObjects(), run, approval)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC, Now: func() time.Time { return fixedNow }}

		err := r.syncApprovalSignal(context.Background(), run, run.Status.WorkflowID)
		var revokedErr *grantRevokedError
		if !errors.As(err, &revokedErr) {
			t.Fatalf("expected grantRevokedError, got %v", err)
		}
		if len(fakeTC.signals) != 1 {
			t.Fatalf("expected exactly 1 abort signal, got %+v", fakeTC.signals)
		}
		sig, ok := fakeTC.signals[0].arg.(contract.Approval)
		if !ok || sig.Approved {
			t.Fatalf("expected Approved=false abort signal, got %+v", fakeTC.signals[0].arg)
		}
		if sig.By != contract.ControllerActor {
			t.Fatalf("expected By=%s on abort signal, got %q", contract.ControllerActor, sig.By)
		}
		if sig.ProposalDigest != "sha256:prop-rev" || sig.PreviewDigest != prevDigest || sig.ExpiresAt != expAt {
			t.Fatalf("expected digest/preview/expiresAt propagated on abort signal, got %+v", sig)
		}
		if !strings.Contains(sig.Reason, "ToolGrantRevoked") {
			t.Fatalf("expected ToolGrantRevoked in abort signal reason, got %q", sig.Reason)
		}
		vr := contract.VerifyApprovalSignal(key, "", contract.VerifySignatureRequest{
			WorkflowID:     run.Status.WorkflowID,
			PathRunID:      string(run.UID),
			Approved:       sig.Approved,
			By:             sig.By,
			ProposalDigest: sig.ProposalDigest,
			PreviewDigest:  sig.PreviewDigest,
			ExpiresAt:      sig.ExpiresAt,
			Signature:      sig.Signature,
		})
		if !vr.Valid {
			t.Fatalf("abort signal failed HMAC verification: %+v", vr)
		}
	})

	t.Run("mockDriver fails closed on expired ToolGrant before Succeeded", func(t *testing.T) {
		scheme := newTestScheme(t)
		_ = corev1.AddToScheme(scheme)
		fixedNow := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

		grant := validTestToolGrant()
		grant.Spec.ExpiresAt = "2026-12-25T13:00:00Z"
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "run-exp-app",
				Namespace:   "payment-prod",
				UID:         "uid-exp-app",
				Annotations: map[string]string{submittedByAnnotation: "alice"},
			},
			Spec: validSpec(),
		}
		c := newMemClient(scheme, append(baseToolGrantTestObjects(), grant, run)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return fixedNow }}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-exp-app"}}

		// Lock -> Running -> WaitingApproval
		for i := 0; i < 3; i++ {
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("reconcile %d: %v", i, err)
			}
		}
		// Advance clock past expiry and approve.
		fixedNow = time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
		var app v1alpha1.Approval
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-exp-app-approval"}, &app); err != nil {
			t.Fatal(err)
		}
		app.Spec.Decision = v1alpha1.ApprovalApproved
		app.Spec.DecidedBy = "demo-human"
		if err := c.Update(context.Background(), &app); err != nil {
			t.Fatal(err)
		}
		assertReconcileFailsWithReason(t, r, c, run, "ApprovalGrantCheck", "ToolGrantRevoked")
	})
}

func TestBuildWorkflowInputParsesProposalFilesAndScrubsPolicyKeys(t *testing.T) {
	run, resolved := resolvedFixture()
	resolved.Path.Annotations = map[string]string{
		mockProposalFilesAnnotation: "config/a.yaml, config/b.yaml\nconfig/c.yaml",
	}
	run.Spec.Inputs = map[string]string{
		"proposalFiles":        "attacker/a.yaml",
		"compiledPolicy":       "permit(principal, action, resource);",
		"lockedPolicyDigest":   "sha256:spoofed",
		"baselinePolicyDigest": "sha256:spoofed-base",
		"policySources":        "{}",
	}
	r := &PathRunReconciler{}
	in, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatal(err)
	}
	if len(in.ProposalFiles) != 3 || in.ProposalFiles[2] != "config/c.yaml" {
		t.Fatalf("unexpected ProposalFiles: %+v", in.ProposalFiles)
	}
	for _, k := range []string{"proposalFiles", "compiledPolicy", "lockedPolicyDigest", "baselinePolicyDigest", "policySources"} {
		if _, exists := in.Params[k]; exists {
			t.Fatalf("reserved/policy key %q was not scrubbed from Params", k)
		}
	}
	_ = enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING
}

func TestWriteToolGrantEnvironmentMismatchFailsPreStartWithEvidence(t *testing.T) {
	t.Run("mismatch fails closed before digest lock or workflow start", func(t *testing.T) {
		scheme := newTestScheme(t)
		_ = corev1.AddToScheme(scheme)

		grant := validTestToolGrant()
		grant.Spec.Conditions = &v1alpha1.ToolGrantConditions{
			Environments: []string{"staging", "dev"},
		}
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "run-env-mismatch",
				Namespace:   "payment-prod",
				UID:         "uid-env-mismatch",
				Annotations: map[string]string{submittedByAnnotation: "alice"},
			},
			Spec: validSpec(),
		}
		c := newMemClient(scheme, append(baseToolGrantTestObjects(), grant, run)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme}
		assertReconcileFailsWithReason(t, r, c, run, "PolicyCompile", policycompiler.ReasonGrantEnvironmentDenied)

		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-env-mismatch"}, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.WorkflowID != "" || got.Status.Pinned != nil {
			t.Fatalf("expected zero workflow and unlocked digests on GrantEnvironmentDenied, got wf=%q pinned=%+v",
				got.Status.WorkflowID, got.Status.Pinned)
		}
		var msg string
		for _, cond := range got.Status.Conditions {
			if cond.Type == "Ready" {
				msg = cond.Message
			}
		}
		for _, want := range []string{grant.Name, "dev", "staging", "prod"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("expected %q in Ready condition message %q", want, msg)
			}
		}
	})

	t.Run("matching environment resolves and locks policy digest", func(t *testing.T) {
		scheme := newTestScheme(t)
		_ = corev1.AddToScheme(scheme)

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "payment-prod",
				Labels: map[string]string{"envkernel.io/environment": "staging"},
			},
		}
		grant := validTestToolGrant()
		grant.Spec.Conditions = &v1alpha1.ToolGrantConditions{
			Environments: []string{"staging"},
		}
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "run-env-match",
				Namespace:   "payment-prod",
				UID:         "uid-env-match",
				Annotations: map[string]string{submittedByAnnotation: "alice"},
			},
			Spec: validSpec(),
		}
		c := newMemClient(scheme, append(baseToolGrantTestObjects(), ns, grant, run)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-env-match"}}); err != nil {
			t.Fatal(err)
		}
		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-env-match"}, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Pinned == nil {
			t.Fatalf("expected digests locked when environments match, got %+v", got.Status)
		}
	})
}

func TestMockDriverEvaluatesRealProposalPathsAndCount(t *testing.T) {
	runMockToTerminal := func(t *testing.T, ann map[string]string, cond *v1alpha1.ToolGrantConditions) v1alpha1.PathRun {
		t.Helper()
		scheme := newTestScheme(t)
		_ = corev1.AddToScheme(scheme)
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: "payment-staging",
				Labels: map[string]string{
					"envkernel.io/environment": "staging",
					"envkernel.io/risk":        "low",
				},
			},
		}
		gp := &v1alpha1.GoldenPath{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "gp-mock",
				Namespace:   "payment-staging",
				Annotations: ann,
			},
			Spec: v1alpha1.GoldenPathSpec{
				Owner: "team",
				Risk:  v1alpha1.RiskLow,
				Steps: []v1alpha1.GoldenPathStep{
					{Name: "propose", Type: v1alpha1.StepAgent},
					{Name: "gate", Type: v1alpha1.StepGate},
					{Name: "apply", Type: v1alpha1.StepTool, Ref: "git-config-rollback"},
				},
			},
		}
		ag := &v1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "payment-staging"},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent", MaxRisk: v1alpha1.RiskLow},
		}
		rb := &v1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: "payment-staging"},
			Spec: v1alpha1.ResourceBindingSpec{
				Form:      v1alpha1.OwnershipNativeOwned,
				TargetRef: v1alpha1.ResourceRef{Kind: "GitRepository", Name: "payment-api-config"},
				Risk:      v1alpha1.RiskLow,
			},
		}
		ta := &v1alpha1.ToolAdapter{
			ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback", Namespace: "payment-staging"},
			Spec:       v1alpha1.ToolAdapterSpec{Tool: "git-config-rollback", TaskQueue: "q-sre", Risk: v1alpha1.RiskLow},
		}
		tg := &v1alpha1.ToolGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "grant-apply", Namespace: "payment-staging"},
			Spec: v1alpha1.ToolGrantSpec{
				SubjectRef: v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
				Tool:       "git-config-rollback",
				TargetRef:  v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
				Actions:    []string{"apply"},
				MaxRisk:    v1alpha1.RiskLow,
				Conditions: cond,
			},
		}
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "run-mock",
				Namespace:   "payment-staging",
				UID:         "uid-mock",
				Annotations: map[string]string{submittedByAnnotation: "alice"},
			},
			Spec: v1alpha1.PathRunSpec{
				GoldenPathRef: v1alpha1.ResourceRef{Kind: "GoldenPath", Name: "gp-mock"},
				AgentRef:      v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
				TargetRef:     v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
				DedupeKey:     "dk-mock",
			},
		}
		c := newMemClient(scheme, ns, gp, ag, rb, ta, tg, run)
		r := &PathRunReconciler{Client: c, Scheme: scheme}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-staging", Name: "run-mock"}}
		for i := 0; i < 3; i++ {
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("reconcile %d: %v", i, err)
			}
		}
		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	t.Run("secrets target with forbidPaths must never Succeeded", func(t *testing.T) {
		got := runMockToTerminal(t, map[string]string{
			mockProposalTargetAnnotation:  "secrets/api-key.yaml",
			mockProposalFilesAnnotation:   "secrets/api-key.yaml",
			mockProposalContentAnnotation: "secret: leaked\n",
		}, &v1alpha1.ToolGrantConditions{
			ForbidPaths: []string{"secrets/"},
		})
		if got.Status.Phase == v1alpha1.PathRunSucceeded || got.Status.Phase != v1alpha1.PathRunFailed || got.Status.CurrentStep != "Gate" {
			t.Fatalf("expected Failed/Gate on secrets mock proposal, got %s/%s", got.Status.Phase, got.Status.CurrentStep)
		}
	})

	t.Run("forbidPaths blocks matching non-secrets mock target", func(t *testing.T) {
		got := runMockToTerminal(t, map[string]string{
			mockProposalTargetAnnotation:  "config/critical/db.yaml",
			mockProposalFilesAnnotation:   "config/critical/db.yaml",
			mockProposalContentAnnotation: "host: bad\n",
		}, &v1alpha1.ToolGrantConditions{
			ForbidPaths: []string{"config/./critical/"},
		})
		if got.Status.Phase != v1alpha1.PathRunFailed || got.Status.CurrentStep != "Gate" {
			t.Fatalf("expected Failed/Gate on forbidPaths hit, got %s/%s", got.Status.Phase, got.Status.CurrentStep)
		}
	})

	t.Run("allowedPaths permits matching mock target and blocks maxFilesChanged overflow", func(t *testing.T) {
		okRun := runMockToTerminal(t, map[string]string{
			mockProposalTargetAnnotation:  "config/payment.yaml",
			mockProposalFilesAnnotation:   "config/payment.yaml",
			mockProposalContentAnnotation: "timeout_ms: 3000\n",
		}, &v1alpha1.ToolGrantConditions{
			AllowedPaths: []string{"config/"},
		})
		if okRun.Status.Phase != v1alpha1.PathRunSucceeded {
			t.Fatalf("expected Succeeded for allowed config/payment.yaml, got %s/%s", okRun.Status.Phase, okRun.Status.CurrentStep)
		}

		max1 := int64(1)
		overRun := runMockToTerminal(t, map[string]string{
			mockProposalTargetAnnotation:  "config/a.yaml",
			mockProposalFilesAnnotation:   "config/a.yaml,config/b.yaml",
			mockProposalContentAnnotation: "timeout_ms: 3000\n",
		}, &v1alpha1.ToolGrantConditions{
			MaxFilesChanged: &max1,
		})
		if overRun.Status.Phase != v1alpha1.PathRunFailed || overRun.Status.CurrentStep != "Gate" {
			t.Fatalf("expected Failed/Gate when mock files exceed maxFilesChanged=1, got %s/%s", overRun.Status.Phase, overRun.Status.CurrentStep)
		}
	})
}
