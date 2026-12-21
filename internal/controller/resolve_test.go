package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"envkernel.io/kernel/api/v1alpha1"
)

func resolvedFixture() (*v1alpha1.PathRun, *resolvedRefs) {
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "payment-prod", UID: "uid-1"},
		Spec:       validSpec(),
	}
	resolved := &resolvedRefs{
		Path: &v1alpha1.GoldenPath{
			ObjectMeta: metav1.ObjectMeta{Name: "config-rollback", Namespace: "payment-prod"},
			Spec: v1alpha1.GoldenPathSpec{
				Owner: "payment-sre",
				Risk:  v1alpha1.RiskHigh,
				Definition: v1alpha1.GitRef{
					Repository: "git:envkernel-paths", Revision: "main",
					Path: "paths/config-rollback.yaml", Digest: "sha256:placeholder",
				},
				PolicyRef: v1alpha1.GitRef{
					Repository: "git:envkernel-policies", Revision: "main",
					Path: "policies/payment-prod.yaml", Digest: "sha256:placeholder",
				},
				Steps: []v1alpha1.GoldenPathStep{{Name: "apply", Type: v1alpha1.StepTool, Ref: "git-config-rollback"}},
			},
		},
		Agent: &v1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "payment-prod", Generation: 3},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent"},
		},
		Binding: &v1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: "payment-prod"},
			Spec:       v1alpha1.ResourceBindingSpec{TargetRef: v1alpha1.ResourceRef{Kind: "GitRepository", Name: "payment-api-config"}},
		},
		Adapter: &v1alpha1.ToolAdapter{
			ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback", Namespace: "payment-prod"},
			Spec:       v1alpha1.ToolAdapterSpec{Tool: "git-config-rollback", TaskQueue: "env-kernel-tools-sre"},
		},
		Tool: "git-config-rollback",
	}
	return run, resolved
}

func TestLockDigestsIgnoresSubmitterPinned(t *testing.T) {
	run, resolved := resolvedFixture()
	run.Spec.Pinned = &v1alpha1.PinnedDefinitions{
		GoldenPathDigest: "sha256:submitter-chosen",
		PolicyDigest:     "sha256:submitter-chosen",
	}
	if !lockDigests(run, resolved) {
		t.Fatal("expected lockDigests to lock on first call")
	}
	if run.Status.Pinned == nil {
		t.Fatal("status.pinned not set")
	}
	for _, d := range []string{run.Status.Pinned.GoldenPathDigest, run.Status.Pinned.PolicyDigest} {
		if !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+64 {
			t.Fatalf("locked digest is not a sha256 hex digest: %q", d)
		}
		if d == "sha256:submitter-chosen" || d == "sha256:placeholder" {
			t.Fatalf("submitter/placeholder digest was trusted: %q", d)
		}
	}
	if run.Status.Pinned.AgentGeneration != 3 {
		t.Fatalf("agent generation not locked: %+v", run.Status.Pinned)
	}
	if run.Status.ToolTaskQueue != "env-kernel-tools-sre" || run.Status.ToolAdapterRef == nil {
		t.Fatalf("routing not locked: %+v", run.Status)
	}
	found := false
	for _, c := range run.Status.Conditions {
		if c.Type == "DigestLocked" && strings.Contains(c.Message, "ignored, not trusted") {
			found = true
		}
	}
	if !found {
		t.Fatalf("DigestLocked condition must record ignored submitter pinned: %+v", run.Status.Conditions)
	}
}

func TestLockDigestsIsWriteOnce(t *testing.T) {
	run, resolved := resolvedFixture()
	if !lockDigests(run, resolved) {
		t.Fatal("first lock failed")
	}
	locked := *run.Status.Pinned
	// Definition changes after locking must not move a running PathRun.
	resolved.Path.Spec.Risk = v1alpha1.RiskLow
	resolved.Adapter.Spec.TaskQueue = "some-other-queue"
	if lockDigests(run, resolved) {
		t.Fatal("second lockDigests must be a no-op")
	}
	if run.Status.Pinned.GoldenPathDigest != locked.GoldenPathDigest ||
		run.Status.Pinned.PolicyDigest != locked.PolicyDigest {
		t.Fatalf("locked digests moved: %+v -> %+v", locked, *run.Status.Pinned)
	}
	if run.Status.ToolTaskQueue != "env-kernel-tools-sre" {
		t.Fatalf("locked queue moved: %q", run.Status.ToolTaskQueue)
	}
}

func TestDigestChangesWithDefinition(t *testing.T) {
	_, resolved := resolvedFixture()
	before := computeLockedDigests(resolved)
	resolved.Path.Spec.Steps = append(resolved.Path.Spec.Steps,
		v1alpha1.GoldenPathStep{Name: "verify", Type: v1alpha1.StepVerify})
	after := computeLockedDigests(resolved)
	if before.GoldenPathDigest == after.GoldenPathDigest {
		t.Fatal("goldenPathDigest must change when the definition changes")
	}
	if before.PolicyDigest != after.PolicyDigest {
		t.Fatal("policyDigest must not change when only steps change")
	}
}

func TestMissingReferenceFailsPathRunWithEvidence(t *testing.T) {
	scheme := newTestScheme(t)
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "payment-prod", UID: "uid-1"},
		Spec:       validSpec(),
	}
	c := newMemClient(scheme, run)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "run-1"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	var got v1alpha1.PathRun
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PathRunFailed || got.Status.CurrentStep != "GoldenPathLookup" {
		t.Fatalf("expected Failed/GoldenPathLookup, got %+v", got.Status)
	}
	if got.Status.EvidenceRef == nil {
		t.Fatal("failed PathRun must carry an EvidenceBundle reference")
	}
	var ev v1alpha1.EvidenceBundle
	if err := c.Get(context.Background(),
		types.NamespacedName{Namespace: "payment-prod", Name: got.Status.EvidenceRef.Name}, &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev.Status.Conditions) != 1 || ev.Status.Conditions[0].Reason != "GoldenPathNotFound" {
		t.Fatalf("evidence must record the failure reason: %+v", ev.Status)
	}
}
