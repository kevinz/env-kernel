package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/pkg/contract"
)

func TestResolveRefsApprovalTTLValidation(t *testing.T) {
	cases := []struct {
		name       string
		rawTTL     string
		wantTTL    time.Duration
		wantErr    bool
		wantReason string
	}{
		{name: "default when unset", rawTTL: "", wantTTL: contract.DefaultApprovalTTL},
		{name: "valid custom 1h", rawTTL: "1h", wantTTL: time.Hour},
		{name: "valid min 10s", rawTTL: "10s", wantTTL: contract.MinApprovalTTL},
		{name: "valid max 72h", rawTTL: "72h", wantTTL: contract.MaxApprovalTTL},
		{name: "below min 9s", rawTTL: "9s", wantErr: true, wantReason: "ApprovalTTLInvalid"},
		{name: "above max 73h", rawTTL: "73h", wantErr: true, wantReason: "ApprovalTTLInvalid"},
		{name: "invalid syntax", rawTTL: "tomorrow", wantErr: true, wantReason: "ApprovalTTLInvalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			objs := baseToolGrantTestObjects()
			if tc.rawTTL != "" {
				objs[0].(*v1alpha1.GoldenPath).Annotations = map[string]string{approvalTTLAnnotation: tc.rawTTL}
			}
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "run-ttl",
					Namespace:   "payment-prod",
					UID:         "uid-ttl",
					Annotations: map[string]string{submittedByAnnotation: "alice"},
				},
				Spec: validSpec(),
			}
			c := newMemClient(scheme, append(objs, validTestToolGrant(), run)...)
			r := &PathRunReconciler{Client: c, Scheme: scheme}
			resolved, err := r.resolveRefs(context.Background(), run)
			if tc.wantErr {
				var lookupErr *refLookupError
				if !errors.As(err, &lookupErr) || lookupErr.step != "ApprovalConfigCheck" || lookupErr.reason != tc.wantReason {
					t.Fatalf("got err=%v want ApprovalConfigCheck/%s", err, tc.wantReason)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resolved.ApprovalTTL != tc.wantTTL {
				t.Fatalf("got ApprovalTTL=%s want %s", resolved.ApprovalTTL, tc.wantTTL)
			}
		})
	}
}

func TestBuildWorkflowInputMissingSubmittedByFailClosed(t *testing.T) {
	run, resolved := resolvedFixture()
	run.Annotations = nil
	r := &PathRunReconciler{}
	_, err := r.buildWorkflowInput(run, resolved, "prod")
	var lookupErr *refLookupError
	if !errors.As(err, &lookupErr) || lookupErr.step != "IdentityCheck" || lookupErr.reason != "SubmittedByMissing" {
		t.Fatalf("got err=%v want IdentityCheck/SubmittedByMissing", err)
	}
}

func TestProjectRunningStateInvalidPreviewOrExpiryFailClosed(t *testing.T) {
	fixedNow := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	prev := contract.BuildProposalPreview(contract.Input{}, contract.Proposal{Target: "config/app.yaml", Files: []string{"config/app.yaml"}, Content: "a: 1\n"})
	prevDigest := contract.PreviewDigest(prev)
	expAt := fixedNow.Add(time.Hour).Format(time.RFC3339)

	cases := []struct {
		name  string
		state contract.State
	}{
		{name: "missing preview", state: contract.State{Phase: "WaitingApproval", ProposalDigest: "sha256:p", PreviewDigest: prevDigest, ApprovalExpiresAt: expAt}},
		{name: "mismatched previewDigest", state: contract.State{Phase: "WaitingApproval", ProposalDigest: "sha256:p", ProposalPreview: &prev, PreviewDigest: "sha256:bad", ApprovalExpiresAt: expAt}},
		{name: "missing expiresAt", state: contract.State{Phase: "WaitingApproval", ProposalDigest: "sha256:p", ProposalPreview: &prev, PreviewDigest: prevDigest}},
		{name: "invalid expiresAt", state: contract.State{Phase: "WaitingApproval", ProposalDigest: "sha256:p", ProposalPreview: &prev, PreviewDigest: prevDigest, ApprovalExpiresAt: "not-rfc3339"}},
		{name: "excessive expiresAt", state: contract.State{Phase: "WaitingApproval", ProposalDigest: "sha256:p", ProposalPreview: &prev, PreviewDigest: prevDigest, ApprovalExpiresAt: "2099-01-01T00:00:00Z"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-bad-state", Namespace: "payment-prod", UID: "uid-bs", Annotations: map[string]string{submittedByAnnotation: "alice"}},
				Spec:       validSpec(),
				Status:     v1alpha1.PathRunStatus{WorkflowID: "pathrun-uid-bs"},
			}
			fakeTC := &fakeWorkflowTemporalClient{status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, state: tc.state}
			c := newMemClient(scheme, run)
			r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC, Now: func() time.Time { return fixedNow }}

			if _, err := r.projectRunningState(context.Background(), run, run.Status.WorkflowID); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var approvals v1alpha1.ApprovalList
			if err := c.List(context.Background(), &approvals); err != nil {
				t.Fatal(err)
			}
			if len(approvals.Items) != 0 {
				t.Fatalf("must not create Approval for %s, got %+v", tc.name, approvals.Items)
			}
		})
	}
}

func TestSyncApprovalSignalHardeningChecks(t *testing.T) {
	fixedNow := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	prev := contract.BuildProposalPreview(contract.Input{Tool: "git-config-rollback"}, contract.Proposal{
		Target: "config/app.yaml", Files: []string{"config/app.yaml"}, Content: "timeout_ms: 3000\n",
	})
	prevDigest := contract.PreviewDigest(prev)

	newFixture := func(t *testing.T, decidedBy, expAt, modPreviewDigest string) (*memClient, *fakeSignalTemporalClient, *PathRunReconciler, *v1alpha1.PathRun, *v1alpha1.Approval) {
		t.Helper()
		scheme := newTestScheme(t)
		fakeTC := &fakeSignalTemporalClient{}
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{Name: "run-h", Namespace: "payment-prod", UID: "uid-h"},
			Spec:       validSpec(),
			Status: v1alpha1.PathRunStatus{
				Phase:       v1alpha1.PathRunWaitingApproval,
				WorkflowID:  "pathrun-uid-h",
				ApprovalRef: &v1alpha1.ResourceRef{Kind: "Approval", Name: "run-h-approval", Namespace: "payment-prod"},
			},
		}
		pd := prevDigest
		if modPreviewDigest != "" {
			pd = modPreviewDigest
		}
		approval := &v1alpha1.Approval{
			ObjectMeta: metav1.ObjectMeta{Name: "run-h-approval", Namespace: "payment-prod"},
			Spec: v1alpha1.ApprovalSpec{
				PathRunRef:      v1alpha1.ResourceRef{Kind: "PathRun", Name: "run-h", Namespace: "payment-prod"},
				Decision:        v1alpha1.ApprovalApproved,
				DecidedBy:       decidedBy,
				RequestedBy:     "alice",
				ProposalDigest:  "sha256:prop-h",
				ProposalPreview: toAPIProposalPreview(&prev),
				PreviewDigest:   pd,
				ExpiresAt:       expAt,
			},
		}
		c := newMemClient(scheme, append(baseToolGrantTestObjects(), run, approval)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC, Now: func() time.Time { return fixedNow }}
		return c, fakeTC, r, run, approval
	}

	t.Run("expired blocks Approved, sends signed abort, marks Expired", func(t *testing.T) {
		key := testApprovalHMACKey()
		t.Setenv(contract.ApprovalHMACKeyEnv, key)
		c, fakeTC, r, run, _ := newFixture(t, "bob", fixedNow.Add(-time.Second).Format(time.RFC3339), "")
		err := r.syncApprovalSignal(context.Background(), run, run.Status.WorkflowID)
		var blockedErr *approvalBlockedError
		if !errors.As(err, &blockedErr) || blockedErr.reason != "ApprovalExpired" {
			t.Fatalf("got err=%v want ApprovalExpired", err)
		}
		if len(fakeTC.signals) != 1 {
			t.Fatalf("expected 1 abort signal, got %+v", fakeTC.signals)
		}
		sig := fakeTC.signals[0].arg.(contract.Approval)
		if sig.Approved || sig.By != contract.ControllerActor || !strings.Contains(sig.Reason, "ApprovalExpired") {
			t.Fatalf("unexpected expiry abort signal: %+v", sig)
		}
		vr := contract.VerifyApprovalSignal(key, "", contract.VerifySignatureRequest{
			WorkflowID: run.Status.WorkflowID, PathRunID: string(run.UID),
			Approved: sig.Approved, By: sig.By, ProposalDigest: sig.ProposalDigest,
			PreviewDigest: sig.PreviewDigest, ExpiresAt: sig.ExpiresAt, Signature: sig.Signature,
		})
		if !vr.Valid {
			t.Fatalf("expiry abort signal invalid HMAC: %+v", vr)
		}
		var gotApp v1alpha1.Approval
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-h-approval"}, &gotApp); err != nil {
			t.Fatal(err)
		}
		if gotApp.Annotations[approvalSignalAnnotation] != "Expired" {
			t.Fatalf("expected annotation Expired, got %q", gotApp.Annotations[approvalSignalAnnotation])
		}
	})

	t.Run("missing HMAC key fails closed without sending signal", func(t *testing.T) {
		t.Setenv(contract.ApprovalHMACKeyEnv, "")
		_, fakeTC, r, run, _ := newFixture(t, "bob", fixedNow.Add(time.Hour).Format(time.RFC3339), "")
		err := r.syncApprovalSignal(context.Background(), run, run.Status.WorkflowID)
		if err == nil || !strings.Contains(err.Error(), "HMAC") {
			t.Fatalf("expected missing HMAC key error, got %v", err)
		}
		if len(fakeTC.signals) != 0 {
			t.Fatalf("must not send unsigned signal when HMAC key missing, got %+v", fakeTC.signals)
		}
	})

	t.Run("previewDigest mismatch blocked", func(t *testing.T) {
		t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
		_, fakeTC, r, run, _ := newFixture(t, "bob", fixedNow.Add(time.Hour).Format(time.RFC3339), "sha256:tampered")
		err := r.syncApprovalSignal(context.Background(), run, run.Status.WorkflowID)
		var blockedErr *approvalBlockedError
		if !errors.As(err, &blockedErr) || blockedErr.reason != "ApprovalPreviewMismatch" {
			t.Fatalf("got err=%v want ApprovalPreviewMismatch", err)
		}
		if len(fakeTC.signals) != 0 {
			t.Fatalf("must not forward signal on preview mismatch, got %+v", fakeTC.signals)
		}
	})

	t.Run("controller Approved blocked", func(t *testing.T) {
		t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
		_, fakeTC, r, run, _ := newFixture(t, contract.ControllerActor, fixedNow.Add(time.Hour).Format(time.RFC3339), "")
		err := r.syncApprovalSignal(context.Background(), run, run.Status.WorkflowID)
		var blockedErr *approvalBlockedError
		if !errors.As(err, &blockedErr) || blockedErr.reason != "ApprovalControllerImpersonation" {
			t.Fatalf("got err=%v want ApprovalControllerImpersonation", err)
		}
		if len(fakeTC.signals) != 0 {
			t.Fatalf("must not forward controller Approved signal, got %+v", fakeTC.signals)
		}
	})

	t.Run("case-insensitive self-approval blocked", func(t *testing.T) {
		t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
		_, fakeTC, r, run, _ := newFixture(t, " Alice ", fixedNow.Add(time.Hour).Format(time.RFC3339), "")
		err := r.syncApprovalSignal(context.Background(), run, run.Status.WorkflowID)
		var blockedErr *approvalBlockedError
		if !errors.As(err, &blockedErr) || blockedErr.reason != "ApprovalSelfApproval" {
			t.Fatalf("got err=%v want ApprovalSelfApproval", err)
		}
		if len(fakeTC.signals) != 0 {
			t.Fatalf("must not forward self-approval signal, got %+v", fakeTC.signals)
		}
	})
}

func TestMockDriverApprovalTTLExpiryAndPreviewRedaction(t *testing.T) {
	secretVal := "s3cr3t-" + "tok-" + "998877665544"
	scheme := newTestScheme(t)
	fixedNow := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)

	objs := baseToolGrantTestObjects()
	gp := objs[0].(*v1alpha1.GoldenPath)
	gp.Annotations = map[string]string{
		approvalTTLAnnotation:         "10m",
		mockProposalTargetAnnotation:  "config/app.yaml",
		mockProposalContentAnnotation: "password: " + secretVal + "\nreplicas: 3\n",
		mockProposalSummaryAnnotation: "scale replicas",
	}
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-mock-ttl",
			Namespace:   "payment-prod",
			UID:         "uid-mock-ttl",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
	}
	c := newMemClient(scheme, append(objs, validTestToolGrant(), run)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return fixedNow }}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-mock-ttl"}}

	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	var app v1alpha1.Approval
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-mock-ttl-approval"}, &app); err != nil {
		t.Fatal(err)
	}
	if app.Spec.ProposalPreview == nil || !app.Spec.ProposalPreview.Redacted {
		t.Fatalf("expected redacted ProposalPreview on mock Approval, got %+v", app.Spec.ProposalPreview)
	}
	if strings.Contains(app.Spec.ProposalPreview.ContentPreview, secretVal) {
		t.Fatalf("mock Approval preview leaked secret value: %q", app.Spec.ProposalPreview.ContentPreview)
	}
	// Verify mock and temporal previewDigest operators match byte-for-byte.
	wantPreview := contract.BuildProposalPreview(
		contract.Input{Tool: "git-config-rollback", ToolAdapter: "git-config-rollback"},
		contract.Proposal{Target: "config/app.yaml", Files: []string{"config/app.yaml"}, Content: "password: " + secretVal + "\nreplicas: 3\n", Summary: "scale replicas"},
	)
	if app.Spec.PreviewDigest != contract.PreviewDigest(wantPreview) {
		t.Fatalf("mock previewDigest=%q != contract PreviewDigest=%q", app.Spec.PreviewDigest, contract.PreviewDigest(wantPreview))
	}

	// Advance clock past TTL and approve -> must fail closed with ApprovalExpired.
	fixedNow = fixedNow.Add(11 * time.Minute)
	app.Spec.Decision = v1alpha1.ApprovalApproved
	app.Spec.DecidedBy = "bob"
	if err := c.Update(context.Background(), &app); err != nil {
		t.Fatal(err)
	}
	assertReconcileFailsWithReason(t, r, c, run, "ApprovalTTLCheck", "ApprovalExpired")
}
