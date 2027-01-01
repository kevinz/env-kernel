package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/pkg/contract"
)

func seedDedupeProjectObjects(ns string) []client.Object {
	return []client.Object{
		&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: ns,
				Labels: map[string]string{
					"envkernel.io/project":     ns,
					"envkernel.io/environment": "prod",
					"envkernel.io/risk":        "high",
				},
			},
		},
		&v1alpha1.GoldenPath{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "config-rollback",
				Namespace: ns,
				Annotations: map[string]string{
					mockProposalTargetAnnotation:  "config/app.yaml",
					mockProposalFilesAnnotation:   "config/app.yaml",
					mockProposalContentAnnotation: "timeout_ms: 3000\n",
					mockProposalSummaryAnnotation: "rollback config",
				},
			},
			Spec: v1alpha1.GoldenPathSpec{
				Owner: "sre",
				Risk:  v1alpha1.RiskHigh,
				Steps: []v1alpha1.GoldenPathStep{
					{Name: "propose", Type: v1alpha1.StepAgent},
					{Name: "gate", Type: v1alpha1.StepGate},
					{Name: "approve", Type: v1alpha1.StepApproval},
					{Name: "apply", Type: v1alpha1.StepTool, Ref: "git-config-rollback"},
					{Name: "verify", Type: v1alpha1.StepVerify},
				},
			},
		},
		&v1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: ns, Generation: 1},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent", Provider: "mock", MaxRisk: v1alpha1.RiskHigh},
		},
		&v1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: ns, Generation: 1},
			Spec: v1alpha1.ResourceBindingSpec{
				Form:       v1alpha1.OwnershipBound,
				TargetRef:  v1alpha1.ResourceRef{Kind: "GitRepository", Name: "app-config"},
				ExternalID: "git:app-config",
				Risk:       v1alpha1.RiskHigh,
			},
			Status: v1alpha1.ResourceBindingStatus{Bound: true, ObservedGeneration: 1},
		},
		&v1alpha1.ToolAdapter{
			ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback", Namespace: ns},
			Spec: v1alpha1.ToolAdapterSpec{
				Tool:        "git-config-rollback",
				TaskQueue:   "env-kernel-tools-sre",
				Risk:        v1alpha1.RiskHigh,
				Idempotency: "op-id",
				DryRun:      v1alpha1.CapabilityDeclaration{Supported: false},
				Verify:      v1alpha1.CapabilityDeclaration{Supported: true, Activity: "Verify"},
				Compensate:  v1alpha1.CapabilityDeclaration{Supported: false},
			},
		},
		&v1alpha1.ToolGrant{
			ObjectMeta: metav1.ObjectMeta{Name: "sre-grant", Namespace: ns, Generation: 1},
			Spec: v1alpha1.ToolGrantSpec{
				SubjectRef:     v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
				Tool:           "git-config-rollback",
				ToolAdapterRef: &v1alpha1.ResourceRef{Kind: "ToolAdapter", Name: "git-config-rollback"},
				TargetRef:      v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
				Actions:        []string{"apply"},
				MaxRisk:        v1alpha1.RiskHigh,
			},
		},
	}
}

func makeDedupePathRun(ns, name string, uid types.UID, createdAt time.Time, dedupeKey string, suspended bool) *v1alpha1.PathRun {
	spec := validSpec()
	spec.DedupeKey = dedupeKey
	spec.Suspended = suspended
	return &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ns,
			UID:               uid,
			Generation:        1,
			CreationTimestamp: metav1.NewTime(createdAt),
			Annotations:       map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: spec,
	}
}

func reconcileUntilSettled(t *testing.T, r *PathRunReconciler, ns, name string, maxPasses int) v1alpha1.PathRun {
	t.Helper()
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
	for i := 0; i < maxPasses; i++ {
		res, err := r.Reconcile(ctx, req)
		if err != nil {
			t.Fatalf("Reconcile(%s/%s) pass %d failed: %v", ns, name, i+1, err)
		}
		if !res.Requeue && res.RequeueAfter == 0 {
			break
		}
	}
	var got v1alpha1.PathRun
	if err := r.Get(ctx, req.NamespacedName, &got); err != nil {
		t.Fatalf("Get(%s/%s): %v", ns, name, err)
	}
	return got
}

func assertDuplicateDedupeRejected(t *testing.T, c client.Client, got v1alpha1.PathRun, wantConflictName string) {
	t.Helper()
	if got.Status.Phase != v1alpha1.PathRunFailed {
		t.Fatalf("PathRun %s phase=%q, want %q", got.Name, got.Status.Phase, v1alpha1.PathRunFailed)
	}
	if got.Status.CurrentStep != dedupeCheckStep {
		t.Fatalf("PathRun %s currentStep=%q, want %q", got.Name, got.Status.CurrentStep, dedupeCheckStep)
	}
	if got.Status.WorkflowID != "" {
		t.Fatalf("rejected duplicate PathRun %s must not start workflow, got workflowID=%q", got.Name, got.Status.WorkflowID)
	}
	if got.Status.ApprovalRef != nil {
		t.Fatalf("rejected duplicate PathRun %s must not set approvalRef, got %+v", got.Name, got.Status.ApprovalRef)
	}
	var approval v1alpha1.Approval
	err := c.Get(context.Background(), types.NamespacedName{Namespace: got.Namespace, Name: got.Name + "-approval"}, &approval)
	if !kerrors.IsNotFound(err) {
		t.Fatalf("rejected duplicate PathRun %s must not create Approval, got err=%v approval=%+v", got.Name, err, approval)
	}
	foundCond := false
	for _, cond := range got.Status.Conditions {
		if cond.Type == "Ready" && cond.Status == "False" {
			foundCond = true
			if !strings.Contains(cond.Reason, duplicateDedupeKeyReason) {
				t.Fatalf("PathRun %s Ready.Reason=%q, must contain %q", got.Name, cond.Reason, duplicateDedupeKeyReason)
			}
			if !strings.Contains(cond.Message, wantConflictName) {
				t.Fatalf("PathRun %s Ready.Message=%q, must name conflicting PathRun %q", got.Name, cond.Message, wantConflictName)
			}
		}
	}
	if !foundCond {
		t.Fatalf("PathRun %s missing Ready=False condition: %+v", got.Name, got.Status.Conditions)
	}
	if got.Status.EvidenceRef == nil {
		t.Fatalf("rejected duplicate PathRun %s expected auditable EvidenceRef", got.Name)
	}
}

func TestDedupeRejectsDuplicateNonTerminalAndProtectsEarlierRun(t *testing.T) {
	scheme := newTestScheme(t)
	baseTime := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("temporalDriver: newcomer rejected while earlier run is active; earlier run unaffected on re-reconcile", func(t *testing.T) {
		const ns = "proj-a"
		objs := seedDedupeProjectObjects(ns)
		first := makeDedupePathRun(ns, "run-first", "uid-first", baseTime, "alert:db-latency", false)
		second := makeDedupePathRun(ns, "run-second", "uid-second", baseTime.Add(5*time.Second), "alert:db-latency", false)
		c := newMemClient(scheme, append(objs, first, second)...)

		prev, prevDigest, expAt := testApprovalPreviewFixture()
		fakeTemporal := &fakeWorkflowTemporalClient{
			status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
			state: contract.State{
				Phase:             "WaitingApproval",
				Step:              "Approval",
				ProposalDigest:    "sha256:prop-1",
				ProposalPreview:   &prev,
				PreviewDigest:     prevDigest,
				ApprovalExpiresAt: expAt,
			},
		}
		r := &PathRunReconciler{
			Client:   c,
			Scheme:   scheme,
			Temporal: fakeTemporal,
			Now:      func() time.Time { return baseTime },
		}

		gotFirst := reconcileUntilSettled(t, r, ns, "run-first", 4)
		if gotFirst.Status.Phase != v1alpha1.PathRunWaitingApproval || gotFirst.Status.WorkflowID != "pathrun-uid-first" {
			t.Fatalf("first PathRun expected WaitingApproval with workflow started, got phase=%s wf=%s",
				gotFirst.Status.Phase, gotFirst.Status.WorkflowID)
		}
		if len(fakeTemporal.starts) != 1 || fakeTemporal.starts[0] != "pathrun-uid-first" {
			t.Fatalf("expected exactly 1 workflow start for run-first, got %v", fakeTemporal.starts)
		}

		gotSecond := reconcileUntilSettled(t, r, ns, "run-second", 4)
		assertDuplicateDedupeRejected(t, c, gotSecond, "run-first")
		if len(fakeTemporal.starts) != 1 {
			t.Fatalf("duplicate PathRun must not start a Temporal workflow, starts=%v", fakeTemporal.starts)
		}

		// Re-reconciling the already-started run-first must never kill itself or be affected by run-second.
		gotFirstAgain := reconcileUntilSettled(t, r, ns, "run-first", 2)
		if gotFirstAgain.Status.Phase != v1alpha1.PathRunWaitingApproval || gotFirstAgain.Status.WorkflowID != "pathrun-uid-first" {
			t.Fatalf("earlier active PathRun was unexpectedly disturbed: %+v", gotFirstAgain.Status)
		}
	})

	t.Run("mockDriver: suspended Pending PathRun counts as active and blocks newcomer fail-closed", func(t *testing.T) {
		const ns = "proj-susp"
		objs := seedDedupeProjectObjects(ns)
		suspendedFirst := makeDedupePathRun(ns, "run-suspended", "uid-susp", baseTime, "alert:queue-lag", true)
		newcomer := makeDedupePathRun(ns, "run-newcomer", "uid-new", baseTime.Add(2*time.Second), "alert:queue-lag", false)
		c := newMemClient(scheme, append(objs, suspendedFirst, newcomer)...)
		r := &PathRunReconciler{
			Client: c,
			Scheme: scheme,
			Now:    func() time.Time { return baseTime },
		}

		gotSusp := reconcileUntilSettled(t, r, ns, "run-suspended", 3)
		if gotSusp.Status.Phase != v1alpha1.PathRunPending || gotSusp.Status.CurrentStep != "Suspended" {
			t.Fatalf("expected Pending/Suspended, got %s/%s", gotSusp.Status.Phase, gotSusp.Status.CurrentStep)
		}

		gotNew := reconcileUntilSettled(t, r, ns, "run-newcomer", 3)
		assertDuplicateDedupeRejected(t, c, gotNew, "run-suspended")

		// Unsuspending the original Pending PathRun still succeeds cleanly afterwards.
		gotSusp.Spec.Suspended = false
		if err := c.Update(context.Background(), &gotSusp); err != nil {
			t.Fatal(err)
		}
		gotResumed := reconcileUntilSettled(t, r, ns, "run-suspended", 5)
		if gotResumed.Status.Phase != v1alpha1.PathRunWaitingApproval || gotResumed.Status.WorkflowID == "" {
			t.Fatalf("expected unsuspended earlier PathRun to reach WaitingApproval, got phase=%s wf=%q",
				gotResumed.Status.Phase, gotResumed.Status.WorkflowID)
		}
	})
}

func TestDedupeAllowsRerunAfterEveryTerminalPhase(t *testing.T) {
	scheme := newTestScheme(t)
	baseTime := time.Date(2027, 1, 1, 13, 0, 0, 0, time.UTC)
	terminalPhases := []v1alpha1.PathRunPhase{
		v1alpha1.PathRunSucceeded,
		v1alpha1.PathRunFailed,
		v1alpha1.PathRunCancelled,
		v1alpha1.PathRunSuperseded,
	}

	for _, termPhase := range terminalPhases {
		t.Run(string(termPhase), func(t *testing.T) {
			const ns = "proj-rerun"
			objs := seedDedupeProjectObjects(ns)
			oldRun := makeDedupePathRun(ns, "run-old", "uid-old", baseTime, "fixed-demo-key", false)
			oldRun.Status.Phase = termPhase
			oldRun.Status.WorkflowID = "pathrun-uid-old"

			rerun := makeDedupePathRun(ns, "run-next", "uid-next", baseTime.Add(time.Minute), "fixed-demo-key", false)
			c := newMemClient(scheme, append(objs, oldRun, rerun)...)
			r := &PathRunReconciler{
				Client: c,
				Scheme: scheme,
				Now:    func() time.Time { return baseTime.Add(time.Minute) },
			}

			got := reconcileUntilSettled(t, r, ns, "run-next", 5)
			if got.Status.Phase != v1alpha1.PathRunWaitingApproval || got.Status.WorkflowID != "pathrun-uid-next" {
				t.Fatalf("after terminal %s, same dedupeKey rerun must advance to WaitingApproval, got phase=%s step=%s wf=%q conds=%+v",
					termPhase, got.Status.Phase, got.Status.CurrentStep, got.Status.WorkflowID, got.Status.Conditions)
			}
		})
	}
}

func TestDedupeIsolationAcrossKeysNamespacesAndEmptyKey(t *testing.T) {
	scheme := newTestScheme(t)
	baseTime := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)

	t.Run("different dedupeKeys in same namespace both advance", func(t *testing.T) {
		const ns = "proj-keys"
		objs := seedDedupeProjectObjects(ns)
		runA := makeDedupePathRun(ns, "run-key-a", "uid-key-a", baseTime, "incident:101", false)
		runB := makeDedupePathRun(ns, "run-key-b", "uid-key-b", baseTime.Add(time.Second), "incident:102", false)
		c := newMemClient(scheme, append(objs, runA, runB)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return baseTime }}

		gotA := reconcileUntilSettled(t, r, ns, "run-key-a", 5)
		gotB := reconcileUntilSettled(t, r, ns, "run-key-b", 5)
		if gotA.Status.Phase != v1alpha1.PathRunWaitingApproval || gotB.Status.Phase != v1alpha1.PathRunWaitingApproval {
			t.Fatalf("distinct dedupeKeys must not block each other: A=%s B=%s", gotA.Status.Phase, gotB.Status.Phase)
		}
	})

	t.Run("same dedupeKey in different namespaces do not block each other", func(t *testing.T) {
		objs := append(seedDedupeProjectObjects("proj-1"), seedDedupeProjectObjects("proj-2")...)
		run1 := makeDedupePathRun("proj-1", "run-1", "uid-ns1", baseTime, "shared-key", false)
		run2 := makeDedupePathRun("proj-2", "run-1", "uid-ns2", baseTime.Add(time.Second), "shared-key", false)
		c := newMemClient(scheme, append(objs, run1, run2)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return baseTime }}

		got1 := reconcileUntilSettled(t, r, "proj-1", "run-1", 5)
		got2 := reconcileUntilSettled(t, r, "proj-2", "run-1", 5)
		if got1.Status.Phase != v1alpha1.PathRunWaitingApproval || got2.Status.Phase != v1alpha1.PathRunWaitingApproval {
			t.Fatalf("same dedupeKey across namespaces must both advance: ns1=%s ns2=%s", got1.Status.Phase, got2.Status.Phase)
		}
	})

	t.Run("empty dedupeKey preserves existing InvalidSpec validation path", func(t *testing.T) {
		const ns = "proj-empty"
		objs := seedDedupeProjectObjects(ns)
		empty := makeDedupePathRun(ns, "run-empty", "uid-empty", baseTime, "", false)
		c := newMemClient(scheme, append(objs, empty)...)
		r := &PathRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return baseTime }}

		got := reconcileUntilSettled(t, r, ns, "run-empty", 3)
		if got.Status.Phase != v1alpha1.PathRunFailed || got.Status.CurrentStep != "Validation" {
			t.Fatalf("expected Failed/Validation for empty dedupeKey, got %s/%s", got.Status.Phase, got.Status.CurrentStep)
		}
		if len(got.Status.Conditions) == 0 || got.Status.Conditions[0].Reason != "InvalidSpec" {
			t.Fatalf("expected InvalidSpec condition, got %+v", got.Status.Conditions)
		}
	})
}

func TestDedupeSameTimestampTieBreakAdmitsExactlyOne(t *testing.T) {
	scheme := newTestScheme(t)
	sameInstant := time.Date(2027, 1, 1, 15, 0, 0, 0, time.UTC)

	// Reconcile both orders (loser-first and winner-first) under a consistent
	// list view to prove neither double-kill nor double-pass can occur.
	for _, tc := range []struct {
		name           string
		uidA, nameA    string
		uidB, nameB    string
		reconcileOrder []string
		wantWinner     string
		wantLoser      string
	}{
		{
			name:           "UID tie-break when loser reconciles first",
			uidA:           "uid-02",
			nameA:          "run-alpha",
			uidB:           "uid-01",
			nameB:          "run-zeta",
			reconcileOrder: []string{"run-alpha", "run-zeta"},
			wantWinner:     "run-zeta",
			wantLoser:      "run-alpha",
		},
		{
			name:           "UID tie-break when winner reconciles first",
			uidA:           "uid-02",
			nameA:          "run-alpha",
			uidB:           "uid-01",
			nameB:          "run-zeta",
			reconcileOrder: []string{"run-zeta", "run-alpha"},
			wantWinner:     "run-zeta",
			wantLoser:      "run-alpha",
		},
		{
			name:           "Name fallback tie-break when UIDs omitted and loser reconciles first",
			uidA:           "",
			nameA:          "run-b",
			uidB:           "",
			nameB:          "run-a",
			reconcileOrder: []string{"run-b", "run-a"},
			wantWinner:     "run-a",
			wantLoser:      "run-b",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const ns = "proj-tie"
			objs := seedDedupeProjectObjects(ns)
			runA := makeDedupePathRun(ns, tc.nameA, types.UID(tc.uidA), sameInstant, "same-second-key", false)
			runB := makeDedupePathRun(ns, tc.nameB, types.UID(tc.uidB), sameInstant, "same-second-key", false)
			c := newMemClient(scheme, append(objs, runA, runB)...)

			fakeTemporal := &fakeWorkflowTemporalClient{
				status: enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING,
				state:  contract.State{Phase: "Running", Step: "AgentProposal"},
			}
			r := &PathRunReconciler{
				Client:   c,
				Scheme:   scheme,
				Temporal: fakeTemporal,
				Now:      func() time.Time { return sameInstant },
			}

			results := map[string]v1alpha1.PathRun{}
			for _, target := range tc.reconcileOrder {
				results[target] = reconcileUntilSettled(t, r, ns, target, 4)
			}

			winner := results[tc.wantWinner]
			loser := results[tc.wantLoser]
			if winner.Status.Phase != v1alpha1.PathRunRunning || winner.Status.WorkflowID == "" {
				t.Fatalf("expected winner %s to start workflow and enter Running, got phase=%s wf=%q conds=%+v",
					tc.wantWinner, winner.Status.Phase, winner.Status.WorkflowID, winner.Status.Conditions)
			}
			assertDuplicateDedupeRejected(t, c, loser, tc.wantWinner)
			if len(fakeTemporal.starts) != 1 {
				t.Fatalf("expected exactly 1 workflow start across tie-broken pair, got %v", fakeTemporal.starts)
			}
		})
	}
}
