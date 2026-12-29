package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/pkg/contract"
)

func deleteFromMemClient(m *memClient, kind, ns, name string) {
	delete(m.objects, memKey(kind, ns, name))
}

// Bypass 3: Unbound ResourceBinding rejected fail-closed before workflow start
// across Bound, SharedProvider, and ExternalUnowned; NativeOwned is exempt.
func TestResourceBindingPreStartBoundAndFreshnessEnforcement(t *testing.T) {
	t.Run("Bound, SharedProvider, ExternalUnowned fail closed when status.bound is false", func(t *testing.T) {
		forms := []struct {
			form        v1alpha1.OwnershipForm
			providerRef *v1alpha1.ResourceRef
			externalID  string
		}{
			{form: v1alpha1.OwnershipBound},
			{form: v1alpha1.OwnershipSharedProvider, providerRef: &v1alpha1.ResourceRef{Kind: "ServiceExport", Name: "risk-check"}},
			{form: v1alpha1.OwnershipExternalUnowned, externalID: "ext:legacy-db"},
		}
		for _, tc := range forms {
			t.Run(string(tc.form), func(t *testing.T) {
				scheme := newTestScheme(t)
				objs := baseToolGrantTestObjects()
				rb := objs[2].(*v1alpha1.ResourceBinding)
				rb.Spec.Form = tc.form
				rb.Spec.ProviderRef = tc.providerRef
				rb.Spec.ExternalID = tc.externalID
				rb.Status.Bound = false

				grant := validTestToolGrant()
				grant.Spec.MaxRisk = v1alpha1.RiskCritical
				run := &v1alpha1.PathRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "run-unbound-" + strings.ToLower(string(tc.form)),
						Namespace:   "payment-prod",
						UID:         "uid-unbound",
						Annotations: map[string]string{submittedByAnnotation: "alice"},
					},
					Spec: validSpec(),
				}
				fakeTC := &fakeWorkflowTemporalClient{}
				c := newMemClient(scheme, append(objs, grant, run)...)
				r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}

				assertReconcileFailsWithReason(t, r, c, run, "ResourceBindingCheck", "ResourceBindingNotBound")
				if len(fakeTC.starts) != 0 {
					t.Fatalf("must not start Temporal workflow when unbound, got starts=%v", fakeTC.starts)
				}
				var got v1alpha1.PathRun
				if err := c.Get(context.Background(), types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &got); err != nil {
					t.Fatal(err)
				}
				if got.Status.WorkflowID != "" {
					t.Fatalf("expected empty workflowID, got %q", got.Status.WorkflowID)
				}
			})
		}
	})

	t.Run("NativeOwned exempt from status.bound=false", func(t *testing.T) {
		scheme := newTestScheme(t)
		objs := baseToolGrantTestObjects()
		rb := objs[2].(*v1alpha1.ResourceBinding)
		rb.Spec.Form = v1alpha1.OwnershipNativeOwned
		rb.Status.Bound = false

		grant := validTestToolGrant()
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "run-native",
				Namespace:   "payment-prod",
				UID:         "uid-native",
				Annotations: map[string]string{submittedByAnnotation: "alice"},
			},
			Spec: validSpec(),
		}
		fakeTC := &fakeWorkflowTemporalClient{
			status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
			state:  contract.State{Phase: "Running", Step: "AgentProposal"},
		}
		c := newMemClient(scheme, append(objs, grant, run)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-native"}}

		// First reconcile locks digests; second starts workflow.
		for i := 0; i < 2; i++ {
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("reconcile %d failed: %v", i, err)
			}
		}
		if len(fakeTC.starts) != 1 {
			t.Fatalf("expected NativeOwned PathRun to start workflow, got starts=%v", fakeTC.starts)
		}
	})

	t.Run("invalid or empty spec.form still fails closed", func(t *testing.T) {
		for _, badForm := range []v1alpha1.OwnershipForm{"", "BogusForm"} {
			scheme := newTestScheme(t)
			objs := baseToolGrantTestObjects()
			rb := objs[2].(*v1alpha1.ResourceBinding)
			rb.Spec.Form = badForm
			rb.Status.Bound = true
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-badform", Namespace: "payment-prod", UID: "uid-bf", Annotations: map[string]string{submittedByAnnotation: "alice"}},
				Spec:       validSpec(),
			}
			c := newMemClient(scheme, append(objs, validTestToolGrant(), run)...)
			r := &PathRunReconciler{Client: c, Scheme: scheme}
			assertReconcileFailsWithReason(t, r, c, run, "PolicyCompile", "PolicyCompileFailed")
		}
	})

	t.Run("conditional observedGeneration freshness: >0 mismatch fails closed; ==0 compatible", func(t *testing.T) {
		// Stale: generation=2, observedGeneration=1 -> ResourceBindingStale.
		scheme := newTestScheme(t)
		objs := baseToolGrantTestObjects()
		rb := objs[2].(*v1alpha1.ResourceBinding)
		rb.Generation = 2
		rb.Status.Bound = true
		rb.Status.ObservedGeneration = 1
		runStale := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{Name: "run-stale", Namespace: "payment-prod", UID: "uid-stale", Annotations: map[string]string{submittedByAnnotation: "alice"}},
			Spec:       validSpec(),
		}
		cStale := newMemClient(scheme, append(objs, validTestToolGrant(), runStale)...)
		rStale := &PathRunReconciler{Client: cStale, Scheme: scheme}
		assertReconcileFailsWithReason(t, rStale, cStale, runStale, "ResourceBindingCheck", "ResourceBindingStale")

		// Compatible with frozen service-binding: generation=1, observedGeneration=0, bound=true -> passes resolveRefs.
		objsCompat := baseToolGrantTestObjects()
		rbCompat := objsCompat[2].(*v1alpha1.ResourceBinding)
		rbCompat.Spec.Form = v1alpha1.OwnershipSharedProvider
		rbCompat.Spec.ProviderRef = &v1alpha1.ResourceRef{Kind: "ServiceExport", Name: "risk-check"}
		rbCompat.Generation = 1
		rbCompat.Status.Bound = true
		rbCompat.Status.ObservedGeneration = 0
		grantCompat := validTestToolGrant()
		grantCompat.Spec.MaxRisk = v1alpha1.RiskHigh
		runCompat := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{Name: "run-compat", Namespace: "payment-prod", UID: "uid-compat", Annotations: map[string]string{submittedByAnnotation: "alice"}},
			Spec:       validSpec(),
		}
		cCompat := newMemClient(scheme, append(objsCompat, grantCompat, runCompat)...)
		rCompat := &PathRunReconciler{Client: cCompat, Scheme: scheme}
		if _, err := rCompat.resolveRefs(context.Background(), runCompat); err != nil {
			t.Fatalf("expected observedGeneration=0 SharedProvider to pass resolveRefs, got %v", err)
		}
	})
}

// Bypass 4: Mid-flight ResourceBinding unbinding or generation staleness during
// WaitingApproval (both while Pending and synchronously before forwarding Approved).
func TestResourceBindingMidFlightUnbindAndStaleInWaitingApproval(t *testing.T) {
	fixedNow := time.Date(2026, 12, 29, 2, 0, 0, 0, time.UTC)

	newWaitingTemporalFixture := func(t *testing.T, decision v1alpha1.ApprovalDecision) (*memClient, *fakeWorkflowTemporalClient, *PathRunReconciler, *v1alpha1.PathRun) {
		t.Helper()
		key := testApprovalHMACKey()
		t.Setenv(contract.ApprovalHMACKeyEnv, key)
		prev := contract.BuildProposalPreview(contract.Input{Tool: "git-config-rollback"}, contract.Proposal{
			Target: "config/app.yaml", Files: []string{"config/app.yaml"}, Content: "timeout_ms: 3000\n",
		})
		prevDigest := contract.PreviewDigest(prev)
		expAt := fixedNow.Add(time.Hour).Format(time.RFC3339)

		scheme := newTestScheme(t)
		objs := baseToolGrantTestObjects()
		grant := validTestToolGrant()
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "run-mid",
				Namespace:   "payment-prod",
				UID:         "uid-mid",
				Annotations: map[string]string{submittedByAnnotation: "alice"},
			},
			Spec: validSpec(),
			Status: v1alpha1.PathRunStatus{
				Phase:       v1alpha1.PathRunWaitingApproval,
				CurrentStep: "Approval",
				WorkflowID:  "pathrun-uid-mid",
				ApprovalRef: &v1alpha1.ResourceRef{Kind: "Approval", Name: "run-mid-approval", Namespace: "payment-prod"},
				Pinned: &v1alpha1.PinnedDefinitions{
					GoldenPathDigest: "sha256:gp",
					PolicyDigest:     "sha256:pol",
					ToolGrantName:    grant.Name,
				},
			},
		}
		decidedBy := ""
		if decision == v1alpha1.ApprovalApproved {
			decidedBy = "demo-human"
		}
		app := &v1alpha1.Approval{
			ObjectMeta: metav1.ObjectMeta{Name: "run-mid-approval", Namespace: "payment-prod"},
			Spec: v1alpha1.ApprovalSpec{
				PathRunRef:      v1alpha1.ResourceRef{Kind: "PathRun", Name: "run-mid", Namespace: "payment-prod"},
				Decision:        decision,
				DecidedBy:       decidedBy,
				RequestedBy:     "alice",
				ProposalDigest:  "sha256:prop-mid",
				ProposalPreview: toAPIProposalPreview(&prev),
				PreviewDigest:   prevDigest,
				ExpiresAt:       expAt,
			},
		}
		fakeTC := &fakeWorkflowTemporalClient{
			status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
			state:  contract.State{Phase: "WaitingApproval", Step: "Approval"},
		}
		c := newMemClient(scheme, append(objs, grant, run, app)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC, Now: func() time.Time { return fixedNow }}
		return c, fakeTC, r, run
	}

	t.Run("Pending approval proactively aborted when status.bound flips to false", func(t *testing.T) {
		c, fakeTC, r, run := newWaitingTemporalFixture(t, v1alpha1.ApprovalPending)
		var rb v1alpha1.ResourceBinding
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "payment-config"}, &rb); err != nil {
			t.Fatal(err)
		}
		rb.Status.Bound = false
		if err := c.Update(context.Background(), &rb); err != nil {
			t.Fatal(err)
		}

		assertReconcileFailsWithReason(t, r, c, run, "ResourceBindingCheck", "ResourceBindingUnbound")
		if len(fakeTC.signals) != 1 || fakeTC.signals[0].signalName != contract.ApprovalSignal {
			t.Fatalf("expected 1 abort ApprovalSignal, got %+v", fakeTC.signals)
		}
		sig := fakeTC.signals[0].arg.(contract.Approval)
		if sig.Approved || sig.By != contract.ControllerActor || !strings.Contains(sig.Reason, "ResourceBindingUnbound") {
			t.Fatalf("unexpected abort signal: %+v", sig)
		}
		var gotApp v1alpha1.Approval
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-mid-approval"}, &gotApp); err != nil {
			t.Fatal(err)
		}
		if gotApp.Annotations[approvalSignalAnnotation] != "Unbound" {
			t.Fatalf("expected Approval annotation Unbound, got %q", gotApp.Annotations[approvalSignalAnnotation])
		}
	})

	t.Run("Approved blocked synchronously when ResourceBinding deleted or stale", func(t *testing.T) {
		// Deleted ResourceBinding -> ResourceBindingUnbound.
		c, fakeTC, r, run := newWaitingTemporalFixture(t, v1alpha1.ApprovalApproved)
		deleteFromMemClient(c, "ResourceBinding", "payment-prod", "payment-config")

		assertReconcileFailsWithReason(t, r, c, run, "ResourceBindingCheck", "ResourceBindingUnbound")
		if len(fakeTC.signals) != 1 || fakeTC.signals[0].arg.(contract.Approval).Approved {
			t.Fatalf("must never forward Approved=true when ResourceBinding deleted, got %+v", fakeTC.signals)
		}

		// Stale generation -> ResourceBindingStale.
		c2, fakeTC2, r2, run2 := newWaitingTemporalFixture(t, v1alpha1.ApprovalApproved)
		var rb v1alpha1.ResourceBinding
		if err := c2.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "payment-config"}, &rb); err != nil {
			t.Fatal(err)
		}
		rb.Generation = 3
		rb.Status.ObservedGeneration = 2
		if err := c2.Update(context.Background(), &rb); err != nil {
			t.Fatal(err)
		}
		assertReconcileFailsWithReason(t, r2, c2, run2, "ResourceBindingCheck", "ResourceBindingStale")
		if len(fakeTC2.signals) != 1 || fakeTC2.signals[0].arg.(contract.Approval).Approved {
			t.Fatalf("must never forward Approved=true when ResourceBinding stale, got %+v", fakeTC2.signals)
		}
	})

	t.Run("mockDriver aborts WaitingApproval on Pending and Approved when unbound", func(t *testing.T) {
		for _, approveFirst := range []bool{false, true} {
			scheme := newTestScheme(t)
			objs := baseToolGrantTestObjects()
			grant := validTestToolGrant()
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "run-mock-ub",
					Namespace:   "payment-prod",
					UID:         "uid-mock-ub",
					Annotations: map[string]string{submittedByAnnotation: "alice"},
				},
				Spec: validSpec(),
			}
			c := newMemClient(scheme, append(objs, grant, run)...)
			r := &PathRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return fixedNow }}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-mock-ub"}}

			for i := 0; i < 3; i++ {
				if _, err := r.Reconcile(context.Background(), req); err != nil {
					t.Fatalf("reconcile %d: %v", i, err)
				}
			}
			var rb v1alpha1.ResourceBinding
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "payment-config"}, &rb); err != nil {
				t.Fatal(err)
			}
			rb.Status.Bound = false
			if err := c.Update(context.Background(), &rb); err != nil {
				t.Fatal(err)
			}
			if approveFirst {
				var app v1alpha1.Approval
				if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-mock-ub-approval"}, &app); err != nil {
					t.Fatal(err)
				}
				app.Spec.Decision = v1alpha1.ApprovalApproved
				app.Spec.DecidedBy = "demo-human"
				if err := c.Update(context.Background(), &app); err != nil {
					t.Fatal(err)
				}
			}
			assertReconcileFailsWithReason(t, r, c, run, "ResourceBindingCheck", "ResourceBindingUnbound")
		}
	})
}

// Bypass 2 & Dark Pits ⑤⑥⑩: Controller 409 zombie workflow probe, Cancelled
// EvidenceBundle sealing projection, EmergencyStopLate honest projection,
// NotFound fallback, and invalid stop metadata defense.
func TestControllerEmergencyStopRacesAndProjections(t *testing.T) {
	t.Run("409 conflict zombie workflow (Pinned!=nil, WorkflowID empty) probed and stopped", func(t *testing.T) {
		key := testApprovalHMACKey()
		t.Setenv(contract.ApprovalHMACKeyEnv, key)
		scheme := newTestScheme(t)
		spec := validSpec()
		spec.Suspended = true
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "run-zombie",
				Namespace: "payment-prod",
				UID:       "uid-zombie",
				Annotations: map[string]string{
					submittedByAnnotation:        "alice",
					suspendRequestedByAnnotation: "demo-human",
					suspendReasonAnnotation:      "stop zombie after 409",
				},
			},
			Spec: spec,
			Status: v1alpha1.PathRunStatus{
				// Simulates lockDigests persisted, ExecuteWorkflow succeeded, but
				// Status().Update lost a 409 race so WorkflowID remained empty.
				Pinned: &v1alpha1.PinnedDefinitions{
					GoldenPathDigest: "sha256:gp",
					PolicyDigest:     "sha256:pol",
				},
			},
		}
		fakeTC := &fakeWorkflowTemporalClient{
			status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
			state:  contract.State{Phase: "Running", Step: "AgentProposal"},
		}
		c := newMemClient(scheme, run)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-zombie"}}

		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile failed: %v", err)
		}
		if len(fakeTC.described) == 0 || fakeTC.described[0] != "pathrun-uid-zombie" {
			t.Fatalf("expected DescribeWorkflowExecution probe on pathrun-uid-zombie, got %v", fakeTC.described)
		}
		if len(fakeTC.signals) != 1 || fakeTC.signals[0].signalName != contract.EmergencyStopSignal || fakeTC.signals[0].workflowID != "pathrun-uid-zombie" {
			t.Fatalf("expected emergency_stop signal sent to zombie workflow, got %+v", fakeTC.signals)
		}
		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.WorkflowID != "pathrun-uid-zombie" || got.Status.CurrentStep == "Suspended" {
			t.Fatalf("zombie workflow must not be classified as Pending/Suspended, got %+v", got.Status)
		}
	})

	t.Run("projectTerminalState projects Cancelled and seals EvidenceBundle", func(t *testing.T) {
		key := testApprovalHMACKey()
		t.Setenv(contract.ApprovalHMACKeyEnv, key)
		scheme := newTestScheme(t)
		spec := validSpec()
		spec.Suspended = true
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "run-term-cancel",
				Namespace: "payment-prod",
				UID:       "uid-term-cancel",
				Annotations: map[string]string{
					submittedByAnnotation:        "alice",
					suspendRequestedByAnnotation: "demo-human",
					suspendReasonAnnotation:      "emergency stop",
				},
			},
			Spec: spec,
			Status: v1alpha1.PathRunStatus{
				Phase:      v1alpha1.PathRunRunning,
				WorkflowID: "pathrun-uid-term-cancel",
				Conditions: []v1alpha1.Condition{{Type: emergencyStopSentCondition, Status: "True", Reason: "SignalForwarded"}},
			},
		}
		fakeTC := &fakeWorkflowTemporalClient{
			status: enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED,
			workflowOutput: contract.Output{
				PathRunID:  "uid-term-cancel",
				Phase:      "Cancelled",
				CancelStep: "EmergencyStoppedCompensated",
				Evidence:   "/data/evidence/uid-term-cancel.json",
				Digest:     "sha256:sealed-cancel-digest",
				EmergencyStop: &contract.EmergencyStopRecord{
					RequestedBy:        "demo-human",
					Reason:             "emergency stop",
					StoppedAtStep:      "Verify",
					ApplyDispatched:    true,
					Applied:            true,
					CompensationStatus: contract.CompensationSucceeded,
				},
			},
		}
		c := newMemClient(scheme, run)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-term-cancel"}}

		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile failed: %v", err)
		}
		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != v1alpha1.PathRunCancelled || got.Status.CurrentStep != "EmergencyStoppedCompensated" {
			t.Fatalf("expected Cancelled/EmergencyStoppedCompensated, got %+v", got.Status)
		}
		var ev v1alpha1.EvidenceBundle
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-term-cancel-evidence"}, &ev); err != nil {
			t.Fatal(err)
		}
		if !ev.Status.Sealed || ev.Status.URI != "/data/evidence/uid-term-cancel.json" || ev.Status.Digest != "sha256:sealed-cancel-digest" {
			t.Fatalf("expected sealed EvidenceBundle on Cancelled output, got %+v", ev.Status)
		}
	})

	t.Run("late emergency stop preserves Succeeded truth and records EmergencyStopLate", func(t *testing.T) {
		t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
		scheme := newTestScheme(t)
		spec := validSpec()
		spec.Suspended = true
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "run-late-stop",
				Namespace: "payment-prod",
				UID:       "uid-late-stop",
				Annotations: map[string]string{
					submittedByAnnotation:        "alice",
					suspendRequestedByAnnotation: "demo-human",
					suspendReasonAnnotation:      "too late stop",
				},
			},
			Spec: spec,
			Status: v1alpha1.PathRunStatus{
				Phase:      v1alpha1.PathRunRunning,
				WorkflowID: "pathrun-uid-late-stop",
			},
		}
		fakeTC := &fakeWorkflowTemporalClient{
			signalErr: serviceerror.NewNotFound("workflow execution already completed"),
			status:    enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED,
			workflowOutput: contract.Output{
				PathRunID: "uid-late-stop",
				Phase:     "Succeeded",
				Revision:  "rev-already-applied",
				Evidence:  "/data/evidence/uid-late-stop.json",
				Digest:    "sha256:succeeded-digest",
			},
		}
		c := newMemClient(scheme, run)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-late-stop"}}

		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile failed: %v", err)
		}
		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != v1alpha1.PathRunSucceeded || got.Status.CurrentStep != "EvidenceSealed" {
			t.Fatalf("must preserve Succeeded truth instead of lying Cancelled, got %+v", got.Status)
		}
		if !hasConditionTrue(&got, "EmergencyStopLate") {
			t.Fatalf("expected EmergencyStopLate=True condition, got %+v", got.Status.Conditions)
		}
	})

	t.Run("missing workflow (NotFound) on emergency stop falls back to unsealed Cancelled evidence", func(t *testing.T) {
		t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
		scheme := newTestScheme(t)
		spec := validSpec()
		spec.Suspended = true
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "run-nf-stop",
				Namespace: "payment-prod",
				UID:       "uid-nf-stop",
				Annotations: map[string]string{
					submittedByAnnotation:        "alice",
					suspendRequestedByAnnotation: "demo-human",
					suspendReasonAnnotation:      "temporal lost state",
				},
			},
			Spec:   spec,
			Status: v1alpha1.PathRunStatus{Phase: v1alpha1.PathRunRunning, WorkflowID: "pathrun-uid-nf-stop"},
		}
		fakeTC := &fakeWorkflowTemporalClient{
			signalErr:   serviceerror.NewNotFound("not found"),
			describeErr: serviceerror.NewNotFound("not found"),
		}
		c := newMemClient(scheme, run)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}
		req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-nf-stop"}}

		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("Reconcile failed: %v", err)
		}
		var got v1alpha1.PathRun
		if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != v1alpha1.PathRunCancelled || got.Status.CurrentStep != "EmergencyStopped" || got.Status.EvidenceRef == nil {
			t.Fatalf("expected Cancelled/EmergencyStopped fallback, got %+v", got.Status)
		}
		var ev v1alpha1.EvidenceBundle
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "payment-prod", Name: "run-nf-stop-evidence"}, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Status.Sealed {
			t.Fatal("fallback controller EvidenceBundle must honestly keep Sealed=false")
		}
	})

	t.Run("bypassed CEL with missing/controller stop annotations fails closed without forging signal", func(t *testing.T) {
		t.Setenv(contract.ApprovalHMACKeyEnv, testApprovalHMACKey())
		prev, prevDigest, expAt := testApprovalPreviewFixture()
		scheme := newTestScheme(t)
		spec := validSpec()
		spec.Suspended = true
		run := &v1alpha1.PathRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "run-bad-meta",
				Namespace: "payment-prod",
				UID:       "uid-bad-meta",
				Annotations: map[string]string{
					submittedByAnnotation:        "alice",
					suspendRequestedByAnnotation: contract.ControllerActor,
					suspendReasonAnnotation:      "impersonated",
				},
			},
			Spec: spec,
			Status: v1alpha1.PathRunStatus{
				Phase:       v1alpha1.PathRunWaitingApproval,
				WorkflowID:  "pathrun-uid-bad-meta",
				ApprovalRef: &v1alpha1.ResourceRef{Kind: "Approval", Name: "run-bad-meta-approval", Namespace: "payment-prod"},
			},
		}
		app := &v1alpha1.Approval{
			ObjectMeta: metav1.ObjectMeta{Name: "run-bad-meta-approval", Namespace: "payment-prod"},
			Spec: v1alpha1.ApprovalSpec{
				Decision:        v1alpha1.ApprovalApproved,
				DecidedBy:       "demo-human",
				RequestedBy:     "alice",
				ProposalDigest:  "sha256:prop-bm",
				ProposalPreview: toAPIProposalPreview(&prev),
				PreviewDigest:   prevDigest,
				ExpiresAt:       expAt,
			},
		}
		fakeTC := &fakeWorkflowTemporalClient{status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING}
		c := newMemClient(scheme, run, app)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}
		assertReconcileFailsWithReason(t, r, c, run, "EmergencyStopCheck", "InvalidEmergencyStopMetadata")
		for _, s := range fakeTC.signals {
			if s.signalName == contract.EmergencyStopSignal {
				t.Fatalf("must never forge EmergencyStopSignal on invalid metadata: %+v", s)
			}
			if a, ok := s.arg.(contract.Approval); ok && a.Approved {
				t.Fatalf("must never forward Approved=true on invalid stop metadata: %+v", a)
			}
		}
	})
}
