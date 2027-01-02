package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"envkernel.io/kernel/api/v1alpha1"
)

func resolvedFixture() (*v1alpha1.PathRun, *resolvedRefs) {
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-1",
			Namespace:   "payment-prod",
			UID:         "uid-1",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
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
				Steps: []v1alpha1.GoldenPathStep{
					{Name: "propose", Type: v1alpha1.StepAgent},
					{Name: "gate", Type: v1alpha1.StepGate},
					{Name: "approve", Type: v1alpha1.StepApproval},
					{Name: "apply", Type: v1alpha1.StepTool, Ref: "git-config-rollback"},
				},
			},
		},
		Agent: &v1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "payment-prod", Generation: 3},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent"},
		},
		Binding: &v1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: "payment-prod"},
			Spec: v1alpha1.ResourceBindingSpec{
				Form:      v1alpha1.OwnershipBound,
				TargetRef: v1alpha1.ResourceRef{Kind: "GitRepository", Name: "payment-api-config"},
			},
			Status: v1alpha1.ResourceBindingStatus{Bound: true},
		},
		Adapter: &v1alpha1.ToolAdapter{
			ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback", Namespace: "payment-prod"},
			Spec: v1alpha1.ToolAdapterSpec{Tool: "git-config-rollback", TaskQueue: "env-kernel-tools-sre",
				Verify: v1alpha1.CapabilityDeclaration{Supported: true, Activity: "Verify"}},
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
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-1",
			Namespace:   "payment-prod",
			UID:         "uid-1",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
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

func baseToolGrantTestObjects() []client.Object {
	return []client.Object{
		&v1alpha1.GoldenPath{
			ObjectMeta: metav1.ObjectMeta{Name: "config-rollback", Namespace: "payment-prod"},
			Spec: v1alpha1.GoldenPathSpec{
				Owner: "payment-sre",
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
			ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "payment-prod"},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent", Provider: "mock"},
		},
		&v1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: "payment-prod"},
			Spec: v1alpha1.ResourceBindingSpec{
				Form:      v1alpha1.OwnershipBound,
				TargetRef: v1alpha1.ResourceRef{Kind: "GitRepository", Name: "payment-api-config"},
			},
			Status: v1alpha1.ResourceBindingStatus{Bound: true},
		},
		&v1alpha1.ToolAdapter{
			ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback", Namespace: "payment-prod"},
			Spec: v1alpha1.ToolAdapterSpec{Tool: "git-config-rollback", TaskQueue: "env-kernel-tools-sre",
				Verify: v1alpha1.CapabilityDeclaration{Supported: true, Activity: "Verify"}},
		},
	}
}

func validTestToolGrant() *v1alpha1.ToolGrant {
	return &v1alpha1.ToolGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "grant-payment-config", Namespace: "payment-prod"},
		Spec: v1alpha1.ToolGrantSpec{
			SubjectRef:     v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
			Tool:           "git-config-rollback",
			ToolAdapterRef: &v1alpha1.ResourceRef{Kind: "ToolAdapter", Name: "git-config-rollback"},
			TargetRef:      v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
			Actions:        []string{"apply", "verify"},
			MaxRisk:        v1alpha1.RiskHigh,
		},
	}
}

func assertReconcileFailsWithReason(t *testing.T, r *PathRunReconciler, c *memClient, run *v1alpha1.PathRun, wantStep, wantReason string) {
	t.Helper()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	var got v1alpha1.PathRun
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PathRunFailed || got.Status.CurrentStep != wantStep {
		t.Fatalf("expected Failed/%s, got %s/%s (%+v)", wantStep, got.Status.Phase, got.Status.CurrentStep, got.Status)
	}
	condMatched := false
	for _, cond := range got.Status.Conditions {
		if cond.Type == "Ready" && cond.Status == "False" && cond.Reason == wantReason {
			condMatched = true
		}
	}
	if !condMatched {
		t.Fatalf("expected Ready=False condition with reason %q, got %+v", wantReason, got.Status.Conditions)
	}
	if got.Status.EvidenceRef == nil {
		t.Fatal("denied PathRun must record an EvidenceBundle")
	}
	var ev v1alpha1.EvidenceBundle
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: run.Namespace, Name: got.Status.EvidenceRef.Name}, &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev.Status.Conditions) != 1 || ev.Status.Conditions[0].Reason != wantReason {
		t.Fatalf("expected EvidenceBundle reason %q, got %+v", wantReason, ev.Status.Conditions)
	}
}

func TestToolGrantMissingDenied(t *testing.T) {
	scheme := newTestScheme(t)
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-no-grant", Namespace: "payment-prod", UID: "uid-no-grant"},
		Spec:       validSpec(),
	}
	// Unrelated grants (different agent, non-AgentDefinition subject kind, or different tool)
	// must still result in ToolGrantMissing for (sre-agent, git-config-rollback).
	otherAgent := validTestToolGrant()
	otherAgent.Name = "grant-other-agent"
	otherAgent.Spec.SubjectRef.Name = "other-agent"

	wrongSubjectKind := validTestToolGrant()
	wrongSubjectKind.Name = "grant-wrong-subject-kind"
	wrongSubjectKind.Spec.SubjectRef.Kind = "ServiceAccount"

	otherTool := validTestToolGrant()
	otherTool.Name = "grant-other-tool"
	otherTool.Spec.Tool = "other-tool"

	objs := append(baseToolGrantTestObjects(), otherAgent, wrongSubjectKind, otherTool, run)
	c := newMemClient(scheme, objs...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}

	_, err := r.resolveRefs(context.Background(), run)
	var lookupErr *refLookupError
	if !errors.As(err, &lookupErr) || lookupErr.step != "ToolGrantCheck" || lookupErr.reason != "ToolGrantMissing" {
		t.Fatalf("expected ToolGrantCheck/ToolGrantMissing, got %v", err)
	}
	assertReconcileFailsWithReason(t, r, c, run, "ToolGrantCheck", "ToolGrantMissing")
}

func TestToolGrantExpiredDenied(t *testing.T) {
	fixedNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		expiresAt string
	}{
		{name: "past RFC3339", expiresAt: "2026-12-24T11:59:59Z"},
		{name: "equal to now (not in future)", expiresAt: "2026-12-24T12:00:00Z"},
		{name: "unparseable RFC3339 fails closed", expiresAt: "not-a-timestamp"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-exp", Namespace: "payment-prod", UID: "uid-exp"},
				Spec:       validSpec(),
			}
			grant := validTestToolGrant()
			grant.Spec.ExpiresAt = tc.expiresAt

			objs := append(baseToolGrantTestObjects(), grant, run)
			c := newMemClient(scheme, objs...)
			r := &PathRunReconciler{
				Client: c,
				Scheme: scheme,
				Now:    func() time.Time { return fixedNow },
			}

			_, err := r.resolveRefs(context.Background(), run)
			var lookupErr *refLookupError
			if !errors.As(err, &lookupErr) || lookupErr.step != "ToolGrantCheck" || lookupErr.reason != "ToolGrantExpired" {
				t.Fatalf("expected ToolGrantCheck/ToolGrantExpired, got %v", err)
			}
			assertReconcileFailsWithReason(t, r, c, run, "ToolGrantCheck", "ToolGrantExpired")
		})
	}
}

func TestToolGrantScopeMismatchDenied(t *testing.T) {
	cases := []struct {
		name       string
		pathRisk   v1alpha1.RiskLevel
		mutate     func(g *v1alpha1.ToolGrant)
		wantSubstr string
	}{
		{
			name:     "wrong targetRef name",
			pathRisk: v1alpha1.RiskHigh,
			mutate: func(g *v1alpha1.ToolGrant) {
				g.Spec.TargetRef.Name = "other-binding"
			},
			wantSubstr: "targetRef",
		},
		{
			name:     "wrong targetRef kind",
			pathRisk: v1alpha1.RiskHigh,
			mutate: func(g *v1alpha1.ToolGrant) {
				g.Spec.TargetRef.Kind = "GitRepository"
			},
			wantSubstr: "targetRef",
		},
		{
			name:     "wrong toolAdapterRef",
			pathRisk: v1alpha1.RiskHigh,
			mutate: func(g *v1alpha1.ToolGrant) {
				g.Spec.ToolAdapterRef = &v1alpha1.ResourceRef{Kind: "ToolAdapter", Name: "other-adapter"}
			},
			wantSubstr: "toolAdapterRef",
		},
		{
			name:     "missing apply action",
			pathRisk: v1alpha1.RiskHigh,
			mutate: func(g *v1alpha1.ToolGrant) {
				g.Spec.Actions = []string{"verify", "compensate"}
			},
			wantSubstr: "apply",
		},
		{
			name:     "maxRisk Low below Medium",
			pathRisk: v1alpha1.RiskMedium,
			mutate: func(g *v1alpha1.ToolGrant) {
				g.Spec.MaxRisk = v1alpha1.RiskLow
			},
			wantSubstr: "maxRisk",
		},
		{
			name:     "maxRisk Medium below High",
			pathRisk: v1alpha1.RiskHigh,
			mutate: func(g *v1alpha1.ToolGrant) {
				g.Spec.MaxRisk = v1alpha1.RiskMedium
			},
			wantSubstr: "maxRisk",
		},
		{
			name:     "maxRisk High below Critical",
			pathRisk: v1alpha1.RiskCritical,
			mutate: func(g *v1alpha1.ToolGrant) {
				g.Spec.MaxRisk = v1alpha1.RiskHigh
			},
			wantSubstr: "maxRisk",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			base := baseToolGrantTestObjects()
			base[0].(*v1alpha1.GoldenPath).Spec.Risk = tc.pathRisk
			grant := validTestToolGrant()
			tc.mutate(grant)
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-mismatch", Namespace: "payment-prod", UID: "uid-mismatch"},
				Spec:       validSpec(),
			}

			objs := append(base, grant, run)
			c := newMemClient(scheme, objs...)
			r := &PathRunReconciler{Client: c, Scheme: scheme}

			_, err := r.resolveRefs(context.Background(), run)
			var lookupErr *refLookupError
			if !errors.As(err, &lookupErr) || lookupErr.step != "ToolGrantCheck" || lookupErr.reason != "ToolGrantScopeMismatch" {
				t.Fatalf("expected ToolGrantCheck/ToolGrantScopeMismatch, got %v", err)
			}
			if !strings.Contains(lookupErr.Error(), tc.wantSubstr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantSubstr, lookupErr.Error())
			}
			assertReconcileFailsWithReason(t, r, c, run, "ToolGrantCheck", "ToolGrantScopeMismatch")
		})
	}
}

func TestToolGrantValidResolvesAndRecordsName(t *testing.T) {
	fixedNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	scheme := newTestScheme(t)

	// Include an expired grant and a mismatched-target grant alongside a valid
	// Critical-risk grant with future RFC3339 expiry to verify rule composition.
	expired := validTestToolGrant()
	expired.Name = "a-expired-grant"
	expired.Spec.ExpiresAt = "2026-12-24T11:00:00Z"

	wrongTarget := validTestToolGrant()
	wrongTarget.Name = "b-wrong-target"
	wrongTarget.Spec.TargetRef.Name = "other-config"

	valid := validTestToolGrant()
	valid.Name = "git-config-rollback-payment-config"
	valid.Spec.SubjectRef.Kind = "" // optional kind omitted allowed by rule 1
	valid.Spec.ToolAdapterRef = nil // optional toolAdapterRef omitted allowed by rule 3
	valid.Spec.MaxRisk = v1alpha1.RiskCritical
	valid.Spec.ExpiresAt = "2026-12-25T00:00:00Z"

	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-ok",
			Namespace:   "payment-prod",
			UID:         "uid-ok",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
	}

	objs := append(baseToolGrantTestObjects(), expired, wrongTarget, valid, run)
	c := newMemClient(scheme, objs...)
	r := &PathRunReconciler{
		Client: c,
		Scheme: scheme,
		Now:    func() time.Time { return fixedNow },
	}

	resolved, err := r.resolveRefs(context.Background(), run)
	if err != nil {
		t.Fatalf("unexpected resolveRefs error: %v", err)
	}
	if resolved.Grant == nil || resolved.Grant.Name != "git-config-rollback-payment-config" {
		t.Fatalf("expected resolved grant git-config-rollback-payment-config, got %+v", resolved.Grant)
	}

	if !lockDigests(run, resolved) {
		t.Fatal("expected lockDigests to lock on first call")
	}
	in, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatalf("buildWorkflowInput error: %v", err)
	}
	if in.ToolGrant != "git-config-rollback-payment-config" {
		t.Fatalf("expected Input.ToolGrant=git-config-rollback-payment-config, got %q", in.ToolGrant)
	}
}

func TestToolGrantNotRequiredWhenGoldenPathHasNoToolStep(t *testing.T) {
	scheme := newTestScheme(t)
	objs := baseToolGrantTestObjects()
	objs[0].(*v1alpha1.GoldenPath).Spec.Steps = []v1alpha1.GoldenPathStep{
		{Name: "propose", Type: v1alpha1.StepAgent},
		{Name: "gate", Type: v1alpha1.StepGate},
	}
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-readonly",
			Namespace:   "payment-prod",
			UID:         "uid-readonly",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
	}
	c := newMemClient(scheme, append(objs, run)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}

	resolved, err := r.resolveRefs(context.Background(), run)
	if err != nil {
		t.Fatalf("agent-only GoldenPath without Tool step must not require ToolGrant: %v", err)
	}
	if resolved.Grant != nil || resolved.Adapter != nil {
		t.Fatalf("expected nil Adapter and Grant when no Tool step exists, got adapter=%v grant=%v", resolved.Adapter, resolved.Grant)
	}
	in, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatalf("buildWorkflowInput: %v", err)
	}
	if in.ToolGrant != "" {
		t.Fatalf("expected empty ToolGrant for no-Tool path, got %q", in.ToolGrant)
	}
}

func TestShippedProjectManifestsPassToolGrantResolution(t *testing.T) {
	cases := []struct {
		manifest  string
		namespace string
		path      string
		agent     string
		target    string
		wantGrant string
	}{
		{
			manifest:  filepath.Join("..", "..", "config", "samples", "payment-prod.yaml"),
			namespace: "payment-prod",
			path:      "config-rollback",
			agent:     "sre-agent",
			target:    "payment-config",
			wantGrant: "git-config-rollback-payment-config",
		},
		{
			manifest:  filepath.Join("..", "..", "examples", "env-kernel-dataset", "manifests", "project.yaml"),
			namespace: "analytics-prod",
			path:      "dataset-correction",
			agent:     "data-agent",
			target:    "orders-daily",
			wantGrant: "dataset-correction-orders-daily",
		},
		{
			manifest:  filepath.Join("..", "..", "examples", "env-kernel-gate-prometheus", "manifests", "project.yaml"),
			namespace: "payment-metrics-prod",
			path:      "config-rollback-metrics",
			agent:     "sre-agent",
			target:    "payment-config",
			wantGrant: "git-config-rollback-metrics-payment-config",
		},
	}

	for _, tc := range cases {
		t.Run(tc.namespace, func(t *testing.T) {
			raw, err := os.ReadFile(tc.manifest)
			if err != nil {
				t.Fatalf("read %s: %v", tc.manifest, err)
			}
			scheme := newTestScheme(t)
			c := newMemClient(scheme)
			dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
			for {
				var meta metav1.TypeMeta
				var rawDoc bytes.Buffer
				var obj map[string]any
				if err := dec.Decode(&obj); err != nil {
					if errors.Is(err, io.EOF) {
						break
					}
					t.Fatalf("decode %s: %v", tc.manifest, err)
				}
				if len(obj) == 0 {
					continue
				}
				docBytes, err := json.Marshal(obj)
				if err != nil {
					t.Fatalf("marshal doc: %v", err)
				}
				_ = rawDoc
				if err := yaml.Unmarshal(docBytes, &meta); err != nil {
					t.Fatalf("unmarshal TypeMeta: %v", err)
				}
				if meta.APIVersion != v1alpha1.GroupVersion.String() {
					continue
				}
				var kobj client.Object
				switch meta.Kind {
				case "GoldenPath":
					kobj = &v1alpha1.GoldenPath{}
				case "AgentDefinition":
					kobj = &v1alpha1.AgentDefinition{}
				case "ResourceBinding":
					kobj = &v1alpha1.ResourceBinding{}
				case "ToolAdapter":
					kobj = &v1alpha1.ToolAdapter{}
				case "ToolGrant":
					kobj = &v1alpha1.ToolGrant{}
				default:
					continue
				}
				if err := yaml.Unmarshal(docBytes, kobj); err != nil {
					t.Fatalf("unmarshal %s: %v", meta.Kind, err)
				}
				if rb, ok := kobj.(*v1alpha1.ResourceBinding); ok && rb.Spec.Form != v1alpha1.OwnershipNativeOwned {
					// Simulate the platform binder /status patch performed by up.sh and extension run.sh.
					rb.Status.Bound = true
				}
				if err := c.Create(context.Background(), kobj); err != nil {
					t.Fatalf("store %s/%s: %v", meta.Kind, kobj.GetName(), err)
				}
			}

			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "verify-grant", Namespace: tc.namespace, UID: "uid-verify"},
				Spec: v1alpha1.PathRunSpec{
					GoldenPathRef: v1alpha1.ResourceRef{Kind: "GoldenPath", Name: tc.path},
					AgentRef:      v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: tc.agent},
					TargetRef:     v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: tc.target},
					DedupeKey:     "verify:" + tc.namespace,
				},
			}
			r := &PathRunReconciler{Client: c, Scheme: scheme, AllowMissingSubmittedByForTests: true}
			resolved, err := r.resolveRefs(context.Background(), run)
			if err != nil {
				t.Fatalf("shipped manifest %s failed resolveRefs: %v", tc.manifest, err)
			}
			if resolved.Grant == nil || resolved.Grant.Name != tc.wantGrant {
				t.Fatalf("expected grant %q, got %+v", tc.wantGrant, resolved.Grant)
			}
			in, err := r.buildWorkflowInput(run, resolved, "prod")
			if err != nil {
				t.Fatalf("buildWorkflowInput: %v", err)
			}
			if in.ToolGrant != tc.wantGrant {
				t.Fatalf("expected Input.ToolGrant=%q, got %q", tc.wantGrant, in.ToolGrant)
			}
		})
	}
}

func TestCredentialRequirementValidation(t *testing.T) {
	cases := []struct {
		name       string
		cred       *v1alpha1.CredentialRequirement
		wantReason string
	}{
		{
			name:       "missing brokerRef",
			cred:       &v1alpha1.CredentialRequirement{Required: true, Scopes: []string{"repo:write"}, MaxTTL: "5m"},
			wantReason: "CredentialBrokerNotConfigured",
		},
		{
			name:       "missing maxTTL",
			cred:       &v1alpha1.CredentialRequirement{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}},
			wantReason: "CredentialSpecInvalid",
		},
		{
			name:       "unparseable maxTTL",
			cred:       &v1alpha1.CredentialRequirement{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}, MaxTTL: "not-a-duration"},
			wantReason: "CredentialSpecInvalid",
		},
		{
			name:       "non-positive maxTTL",
			cred:       &v1alpha1.CredentialRequirement{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}, MaxTTL: "0s"},
			wantReason: "CredentialSpecInvalid",
		},
		{
			name:       "maxTTL exceeds 15m platform ceiling",
			cred:       &v1alpha1.CredentialRequirement{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}, MaxTTL: "16m"},
			wantReason: "CredentialSpecInvalid",
		},
		{
			name:       "empty scopes",
			cred:       &v1alpha1.CredentialRequirement{Required: true, BrokerRef: "vault", MaxTTL: "5m"},
			wantReason: "CredentialSpecInvalid",
		},
		{
			name:       "wildcard scope rejected",
			cred:       &v1alpha1.CredentialRequirement{Required: true, BrokerRef: "vault", Scopes: []string{"*"}, MaxTTL: "5m"},
			wantReason: "CredentialSpecInvalid",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			objs := baseToolGrantTestObjects()
			objs[3].(*v1alpha1.ToolAdapter).Spec.Credential = tc.cred
			grant := validTestToolGrant()
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-cred-bad", Namespace: "payment-prod", UID: "uid-cred-bad"},
				Spec:       validSpec(),
			}
			c := newMemClient(scheme, append(objs, grant, run)...)
			r := &PathRunReconciler{Client: c, Scheme: scheme}
			assertReconcileFailsWithReason(t, r, c, run, "CredentialConfigCheck", tc.wantReason)
		})
	}
}

func TestToolGrantCheckedBeforeCredentialConfig(t *testing.T) {
	scheme := newTestScheme(t)
	objs := baseToolGrantTestObjects()
	// Both ToolGrant missing AND ToolAdapter credential config invalid:
	// ToolGrant enforcement must run first.
	objs[3].(*v1alpha1.ToolAdapter).Spec.Credential = &v1alpha1.CredentialRequirement{Required: true}
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-order", Namespace: "payment-prod", UID: "uid-order"},
		Spec:       validSpec(),
	}
	c := newMemClient(scheme, append(objs, run)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	assertReconcileFailsWithReason(t, r, c, run, "ToolGrantCheck", "ToolGrantMissing")
}

func TestCredentialSpecPropagatedAndSubmitterOverridesScrubbed(t *testing.T) {
	scheme := newTestScheme(t)
	objs := baseToolGrantTestObjects()
	objs[3].(*v1alpha1.ToolAdapter).Spec.Credential = &v1alpha1.CredentialRequirement{
		Required:  true,
		BrokerRef: "fake-demo",
		Scopes:    []string{"repo:write"},
		MaxTTL:    "5m",
		Purpose:   "tool-apply:git-config-rollback",
	}
	grant := validTestToolGrant()
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-cred-ok", Namespace: "payment-prod", UID: "uid-cred-ok"},
		Spec:       validSpec(),
	}
	attackInputs := map[string]string{
		"credentialBroker": "attacker-broker",
		"credentialRef":    "attacker-ref",
		"credentialScopes": "*",
		"credentialMaxTTL": "24h",
		"credentialSecret": "injected-secret",
		"brokerRef":        "attacker-broker",
		"targetDir":        "/data/repo",
	}
	c := newMemClient(scheme, append(objs, grant, run)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}

	// Control plane rejects platform-managed override keys in resolveRefs.
	run.Spec.Inputs = attackInputs
	if _, err := r.resolveRefs(context.Background(), run); err == nil {
		t.Fatal("expected resolveRefs to reject credential/routing override inputs")
	}
	run.Spec.Inputs = nil

	resolved, err := r.resolveRefs(context.Background(), run)
	if err != nil {
		t.Fatalf("resolveRefs error: %v", err)
	}
	if !lockDigests(run, resolved) {
		t.Fatal("expected lockDigests to succeed")
	}
	condMsg := ""
	for _, cond := range run.Status.Conditions {
		if cond.Type == "DigestLocked" {
			condMsg = cond.Message
		}
	}
	if !strings.Contains(condMsg, "credentialBroker=fake-demo") {
		t.Fatalf("expected credentialBroker in DigestLocked condition, got %q", condMsg)
	}

	// Defense in depth: even if attack inputs reach buildWorkflowInput directly,
	// they are scrubbed from Params.
	run.Spec.Inputs = attackInputs
	r.AllowMissingSubmittedByForTests = true
	in, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatalf("buildWorkflowInput error: %v", err)
	}
	if in.Credential == nil || !in.Credential.Required || in.Credential.BrokerRef != "fake-demo" || in.Credential.MaxTTL != 5*time.Minute {
		t.Fatalf("unexpected CredentialSpec on workflow Input: %+v", in.Credential)
	}
	for _, forbidden := range []string{"credentialBroker", "credentialRef", "credentialScopes", "credentialMaxTTL", "credentialSecret", "brokerRef"} {
		if _, present := in.Params[forbidden]; present {
			t.Fatalf("submitter override key %q was not scrubbed from Params", forbidden)
		}
	}
}

func TestShippedDemoManifestsUseReadToolAndSyncAdapter(t *testing.T) {
	loadObjs := func(path string) []client.Object {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var out []client.Object
		dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
		for {
			var obj map[string]any
			if err := dec.Decode(&obj); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				t.Fatalf("decode %s: %v", path, err)
			}
			if len(obj) == 0 {
				continue
			}
			docBytes, err := json.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}
			var meta metav1.TypeMeta
			if err := yaml.Unmarshal(docBytes, &meta); err != nil {
				t.Fatal(err)
			}
			if meta.APIVersion != v1alpha1.GroupVersion.String() {
				continue
			}
			var kobj client.Object
			switch meta.Kind {
			case "GoldenPath":
				kobj = &v1alpha1.GoldenPath{}
			case "AgentDefinition":
				kobj = &v1alpha1.AgentDefinition{}
			case "ResourceBinding":
				kobj = &v1alpha1.ResourceBinding{}
			case "ToolAdapter":
				kobj = &v1alpha1.ToolAdapter{}
			case "ToolGrant":
				kobj = &v1alpha1.ToolGrant{}
			default:
				continue
			}
			if err := yaml.Unmarshal(docBytes, kobj); err != nil {
				t.Fatalf("unmarshal %s: %v", meta.Kind, err)
			}
			out = append(out, kobj)
		}
		return out
	}

	samplePath := filepath.Join("..", "..", "config", "samples", "payment-prod.yaml")
	adapterPath := filepath.Join("..", "..", "examples", "env-kernel-sre", "manifests", "tooladapter.yaml")
	sampleObjs := loadObjs(samplePath)
	sreAdapterObjs := loadObjs(adapterPath)
	if len(sreAdapterObjs) != 1 {
		t.Fatalf("expected 1 ToolAdapter in %s, got %d", adapterPath, len(sreAdapterObjs))
	}
	sreAdapter := sreAdapterObjs[0].(*v1alpha1.ToolAdapter)

	scheme := newTestScheme(t)
	c := newMemClient(scheme)
	var sampleAdapter *v1alpha1.ToolAdapter
	var rollbackGP, diagGP *v1alpha1.GoldenPath
	for _, obj := range sampleObjs {
		if rb, ok := obj.(*v1alpha1.ResourceBinding); ok {
			rb.Status.Bound = true
		}
		switch v := obj.(type) {
		case *v1alpha1.ToolAdapter:
			sampleAdapter = v
		case *v1alpha1.GoldenPath:
			if v.Name == "config-rollback" {
				rollbackGP = v
			} else if v.Name == "config-diagnose" {
				diagGP = v
			}
		}
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatalf("create %s: %v", obj.GetName(), err)
		}
	}
	if sampleAdapter == nil || rollbackGP == nil || diagGP == nil {
		t.Fatalf("missing expected sample objects: adapter=%v rollback=%v diagnose=%v", sampleAdapter != nil, rollbackGP != nil, diagGP != nil)
	}
	for _, a := range []*v1alpha1.ToolAdapter{sampleAdapter, sreAdapter} {
		if a.Spec.Read == nil || !a.Spec.Read.Supported || a.Spec.Read.Activity != "Read" {
			t.Fatalf("ToolAdapter %s missing spec.read.supported=true: %+v", a.Name, a.Spec.Read)
		}
		if a.Spec.Config["readRoot"] != "/data/payment-config" || a.Spec.Config["readGroup"] != "config" {
			t.Fatalf("ToolAdapter %s readRoot/readGroup mismatch: %+v", a.Name, a.Spec.Config)
		}
	}
	for _, gp := range []*v1alpha1.GoldenPath{rollbackGP, diagGP} {
		if len(gp.Spec.Steps) == 0 || gp.Spec.Steps[0].Type != v1alpha1.StepReadTool {
			t.Fatalf("GoldenPath %s must start with ReadTool step: %+v", gp.Name, gp.Spec.Steps)
		}
		if len(gp.Spec.AllowedInputs) != 1 || gp.Spec.AllowedInputs[0] != "incidentID" {
			t.Fatalf("GoldenPath %s must declare allowedInputs=[incidentID]: %+v", gp.Name, gp.Spec.AllowedInputs)
		}
	}

	// Reconcile config-diagnose (prod+High ReadOnlyPath) to Succeeded via mockDriver.
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name: "diag-demo", Namespace: "payment-prod", UID: "uid-diag-demo",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: v1alpha1.PathRunSpec{
			GoldenPathRef: v1alpha1.ResourceRef{Kind: "GoldenPath", Name: "config-diagnose"},
			AgentRef:      v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
			TargetRef:     v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
			DedupeKey:     "demo:diagnose",
			Inputs:        map[string]string{"incidentID": "INC-2027-0001"},
		},
	}
	if err := c.Create(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "payment-prod", Name: "diag-demo"}}
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	var got v1alpha1.PathRun
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PathRunSucceeded || got.Status.ApprovalRef != nil {
		t.Fatalf("expected config-diagnose Succeeded without Approval, got %+v", got.Status)
	}
	if len(got.Status.Pinned.ReadToolGrants) != 1 || !strings.Contains(got.Status.Pinned.ReadToolGrants[0], "git-config-rollback-payment-config-read") {
		t.Fatalf("expected read grant pinned, got %+v", got.Status.Pinned.ReadToolGrants)
	}
}
