package controller

import (
	"context"
	"strings"
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/pkg/contract"
)

// S-07: a Compensate step bound to an adapter that does not support
// compensation must fail closed before workflow start.
func TestCompensateStepRequiresAdapterCapability(t *testing.T) {
	scheme := newTestScheme(t)
	objs := baseToolGrantTestObjects()
	gp := objs[0].(*v1alpha1.GoldenPath)
	gp.Spec.Steps = append(gp.Spec.Steps, v1alpha1.GoldenPathStep{Name: "compensate", Type: v1alpha1.StepCompensate})
	grant := validTestToolGrant()
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-comp", Namespace: "payment-prod", UID: "uid-comp"},
		Spec:       validSpec(),
	}
	c := newMemClient(scheme, append(objs, grant, run)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	assertReconcileFailsWithReason(t, r, c, run, "ToolAdapterLookup", "CompensateCapabilityUnsupported")
}

// S-04: terminal projection keeps the real terminal step/reason; only a
// Gate-step denial keeps the historical GateDenied label.
func TestProjectTerminalStateKeepsTerminalStep(t *testing.T) {
	cases := []struct {
		name       string
		out        contract.Output
		wantStep   string
		wantReason string
	}{
		{"approval missing", contract.Output{Phase: "Denied", TerminalStep: "ApprovalRequiredButMissing", TerminalReason: "approval required by gate but Approval step is missing", Evidence: "/data/evidence/x.json", Digest: "sha256:x"}, "ApprovalRequiredButMissing", "ApprovalRequiredButMissing"},
		{"gate denied compat", contract.Output{Phase: "Denied", TerminalStep: "Gate", TerminalReason: "cedar forbid: secrets", Evidence: "/data/evidence/x.json", Digest: "sha256:x"}, "GateDenied", "GateDenied"},
		{"verify failed", contract.Output{Phase: "Failed", TerminalStep: "Verify", TerminalReason: "compensate step omitted", Evidence: "/data/evidence/x.json", Digest: "sha256:x"}, "Verify", "Verify"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-term", Namespace: "payment-prod", UID: "uid-term"},
				Spec:       validSpec(),
				Status:     v1alpha1.PathRunStatus{Phase: v1alpha1.PathRunRunning, WorkflowID: "pathrun-uid-term"},
			}
			fakeTC := &fakeWorkflowTemporalClient{
				status:         enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED,
				workflowOutput: tc.out,
			}
			c := newMemClient(scheme, run)
			r := &PathRunReconciler{Client: c, Scheme: scheme, Temporal: fakeTC}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-term"}}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			var got v1alpha1.PathRun
			if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
				t.Fatal(err)
			}
			if got.Status.CurrentStep != tc.wantStep {
				t.Fatalf("CurrentStep=%q want %q (status %+v)", got.Status.CurrentStep, tc.wantStep, got.Status)
			}
			found := false
			for _, cond := range got.Status.Conditions {
				if cond.Type == "Ready" && cond.Status == "False" && cond.Reason == tc.wantReason && strings.Contains(cond.Message, tc.out.TerminalReason[:12]) {
					found = true
				}
			}
			if !found {
				t.Fatalf("Ready=False condition with reason %q missing: %+v", tc.wantReason, got.Status.Conditions)
			}
		})
	}
}
