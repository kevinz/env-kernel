package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/cedarpolicy"
)

// memClient is a minimal in-memory controller-runtime client used in unit
// tests to avoid the structured-merge-diff v6/v7 mismatch in client/fake.
type memClient struct {
	client.Client
	scheme  *runtime.Scheme
	objects map[string]client.Object
}

func newMemClient(scheme *runtime.Scheme, objs ...client.Object) *memClient {
	m := &memClient{scheme: scheme, objects: map[string]client.Object{}}
	for _, o := range objs {
		m.put(o)
	}
	return m
}

func memKey(kind, ns, name string) string { return kind + "/" + ns + "/" + name }

func (m *memClient) put(obj client.Object) {
	t := reflect.TypeOf(obj).Elem().Name()
	m.objects[memKey(t, obj.GetNamespace(), obj.GetName())] = obj.DeepCopyObject().(client.Object)
}

func (m *memClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	t := reflect.TypeOf(obj).Elem().Name()
	stored, ok := m.objects[memKey(t, key.Namespace, key.Name)]
	if !ok {
		return kerrors.NewNotFound(schema.GroupResource{Group: v1alpha1.Group, Resource: t}, key.Name)
	}
	reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(stored.DeepCopyObject()).Elem())
	return nil
}

func (m *memClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	t := reflect.TypeOf(obj).Elem().Name()
	k := memKey(t, obj.GetNamespace(), obj.GetName())
	if _, exists := m.objects[k]; exists {
		return kerrors.NewAlreadyExists(schema.GroupResource{Group: v1alpha1.Group, Resource: t}, obj.GetName())
	}
	m.objects[k] = obj.DeepCopyObject().(client.Object)
	return nil
}

func (m *memClient) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	t := reflect.TypeOf(obj).Elem().Name()
	k := memKey(t, obj.GetNamespace(), obj.GetName())
	if _, exists := m.objects[k]; !exists {
		return fmt.Errorf("object %s not found for update", k)
	}
	m.objects[k] = obj.DeepCopyObject().(client.Object)
	return nil
}

func (m *memClient) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	lo := &client.ListOptions{}
	for _, o := range opts {
		o.ApplyToList(lo)
	}
	listType := reflect.TypeOf(list).Elem()
	itemKind := listType.Name()[:len(listType.Name())-len("List")]
	items := reflect.ValueOf(list).Elem().FieldByName("Items")
	for _, stored := range m.objects {
		if reflect.TypeOf(stored).Elem().Name() != itemKind {
			continue
		}
		if lo.Namespace != "" && stored.GetNamespace() != lo.Namespace {
			continue
		}
		items.Set(reflect.Append(items, reflect.ValueOf(stored.DeepCopyObject()).Elem()))
	}
	return nil
}

func (m *memClient) Status() client.SubResourceWriter { return &memStatusWriter{m: m} }

type memStatusWriter struct {
	client.SubResourceWriter
	m *memClient
}

func (w *memStatusWriter) Update(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
	return w.m.Update(context.Background(), obj)
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1alpha1 scheme: %v", err)
	}
	return scheme
}

func validSpec() v1alpha1.PathRunSpec {
	return v1alpha1.PathRunSpec{
		GoldenPathRef: v1alpha1.ResourceRef{Kind: "GoldenPath", Name: "config-rollback"},
		AgentRef:      v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
		TargetRef:     v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
		DedupeKey:     "alert-123:payment-prod:config-rollback",
	}
}

func TestPathRunSpecImmutableExceptSuspend(t *testing.T) {
	old := validSpec()
	changed := old
	changed.Inputs = map[string]string{"revision": "other"}
	if err := ValidatePathRunUpdate(old, changed); err == nil {
		t.Fatal("expected immutable spec error")
	}
	suspended := old
	suspended.Suspended = true
	if err := ValidatePathRunUpdate(old, suspended); err != nil {
		t.Fatalf("suspend should be allowed: %v", err)
	}
}

func TestMockHighRiskProdWaitsApproval(t *testing.T) {
	spec := validSpec()
	status, _, err := ReconcileMock(spec, v1alpha1.PathRunStatus{}, v1alpha1.RiskHigh, "prod")
	if err != nil {
		t.Fatal(err)
	}
	status, result, err := ReconcileMock(spec, status, v1alpha1.RiskHigh, "prod")
	if err != nil {
		t.Fatal(err)
	}
	if status.Phase != v1alpha1.PathRunWaitingApproval || result.Decision != cedarpolicy.RequireApproval {
		t.Fatalf("got phase=%s decision=%s", status.Phase, result.Decision)
	}
}

func TestCedarGateDeniesSecrets(t *testing.T) {
	result, err := cedarpolicy.Evaluate(cedarpolicy.Input{
		Principal:        "payment-prod/sre-agent",
		Resource:         "payment-config",
		ResourceKind:     "ResourceBinding",
		Risk:             string(v1alpha1.RiskLow),
		Environment:      "test",
		ChangedPaths:     []string{"secrets/token.yaml"},
		ProposalComplete: true,
		FilesChanged:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Decision != cedarpolicy.Deny {
		t.Fatalf("got %s", result.Decision)
	}
}

func TestSealEvidenceRequeuesWithoutSleepAndSealsWhenPresent(t *testing.T) {
	scheme := newTestScheme(t)
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: "analytics-prod"},
		Status: v1alpha1.PathRunStatus{
			EvidenceRef: &v1alpha1.ResourceRef{Kind: "EvidenceBundle", Name: "run-1-evidence", Namespace: "analytics-prod"},
		},
	}

	c := newMemClient(scheme)
	r := &PathRunReconciler{Client: c, Scheme: scheme}

	// Missing EvidenceBundle must return (false, nil) immediately so caller uses RequeueAfter.
	sealed, err := r.sealEvidence(context.Background(), run, "/data/ev.json", "sha256:ev")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sealed {
		t.Fatal("expected sealed=false when EvidenceBundle is missing")
	}

	// Once created, sealEvidence marks it sealed with URI and Digest.
	ev := &v1alpha1.EvidenceBundle{
		ObjectMeta: metav1.ObjectMeta{Name: "run-1-evidence", Namespace: "analytics-prod"},
	}
	if err := c.Create(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	sealed, err = r.sealEvidence(context.Background(), run, "/data/ev.json", "sha256:ev")
	if err != nil {
		t.Fatalf("unexpected error sealing evidence: %v", err)
	}
	if !sealed {
		t.Fatal("expected sealed=true once EvidenceBundle exists")
	}
	var got v1alpha1.EvidenceBundle
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "analytics-prod", Name: "run-1-evidence"}, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Status.Sealed || got.Status.URI != "/data/ev.json" || got.Status.Digest != "sha256:ev" {
		t.Fatalf("unexpected sealed evidence status: %+v", got.Status)
	}
}

func TestResolveRefsFailsExplicitlyOnMissingRefs(t *testing.T) {
	scheme := newTestScheme(t)
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-1",
			Namespace:   "analytics-prod",
			UID:         "uid-1",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
	}
	path := &v1alpha1.GoldenPath{
		ObjectMeta: metav1.ObjectMeta{Name: "config-rollback", Namespace: "analytics-prod"},
		Spec: v1alpha1.GoldenPathSpec{
			Risk: v1alpha1.RiskHigh,
			Steps: []v1alpha1.GoldenPathStep{
				{Name: "propose", Type: v1alpha1.StepAgent},
				{Name: "gate", Type: v1alpha1.StepGate},
				{Name: "approve", Type: v1alpha1.StepApproval},
				{Name: "apply", Type: v1alpha1.StepTool, Ref: "dataset-correction"},
				{Name: "verify", Type: v1alpha1.StepVerify},
			},
		},
	}

	// Missing GoldenPath must return refLookupError (ADR-0005 C3).
	c := newMemClient(scheme)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	_, err := r.resolveRefs(context.Background(), run)
	var lookupErr *refLookupError
	if !errors.As(err, &lookupErr) || lookupErr.reason != "GoldenPathNotFound" {
		t.Fatalf("expected GoldenPathNotFound refLookupError, got %v", err)
	}
	if err := c.Create(context.Background(), path); err != nil {
		t.Fatal(err)
	}

	// Missing AgentDefinition.
	_, err = r.resolveRefs(context.Background(), run)
	if !errors.As(err, &lookupErr) || lookupErr.reason != "AgentDefinitionNotFound" {
		t.Fatalf("expected AgentDefinitionNotFound refLookupError, got %v", err)
	}
	agent := &v1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "analytics-prod"},
		Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent", Provider: "mock"},
	}
	if err := c.Create(context.Background(), agent); err != nil {
		t.Fatal(err)
	}

	// Missing ResourceBinding.
	_, err = r.resolveRefs(context.Background(), run)
	if !errors.As(err, &lookupErr) || lookupErr.reason != "ResourceBindingNotFound" {
		t.Fatalf("expected ResourceBindingNotFound refLookupError, got %v", err)
	}
	binding := &v1alpha1.ResourceBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: "analytics-prod"},
		Spec: v1alpha1.ResourceBindingSpec{
			Form:      v1alpha1.OwnershipBound,
			TargetRef: v1alpha1.ResourceRef{Kind: "Dataset", Name: "orders-daily"},
		},
		Status: v1alpha1.ResourceBindingStatus{Bound: true},
	}
	if err := c.Create(context.Background(), binding); err != nil {
		t.Fatal(err)
	}

	// Missing ToolAdapter registration for the GoldenPath Tool step.
	_, err = r.resolveRefs(context.Background(), run)
	if !errors.As(err, &lookupErr) || lookupErr.reason != "ToolAdapterNotFound" {
		t.Fatalf("expected ToolAdapterNotFound refLookupError, got %v", err)
	}
	adapter := &v1alpha1.ToolAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "dataset-correction", Namespace: "analytics-prod"},
		Spec:       v1alpha1.ToolAdapterSpec{Tool: "dataset-correction", TaskQueue: "env-kernel-tools-dataset"},
	}
	if err := c.Create(context.Background(), adapter); err != nil {
		t.Fatal(err)
	}

	// Missing ToolGrant for agent + tool must fail closed at ToolGrantCheck.
	_, err = r.resolveRefs(context.Background(), run)
	if !errors.As(err, &lookupErr) || lookupErr.step != "ToolGrantCheck" || lookupErr.reason != "ToolGrantMissing" {
		t.Fatalf("expected ToolGrantMissing refLookupError, got %v", err)
	}
	grant := &v1alpha1.ToolGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "dataset-correction-orders-daily", Namespace: "analytics-prod"},
		Spec: v1alpha1.ToolGrantSpec{
			SubjectRef:     v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
			Tool:           "dataset-correction",
			ToolAdapterRef: &v1alpha1.ResourceRef{Kind: "ToolAdapter", Name: "dataset-correction"},
			TargetRef:      v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
			Actions:        []string{"apply", "verify"},
			MaxRisk:        v1alpha1.RiskHigh,
		},
	}
	if err := c.Create(context.Background(), grant); err != nil {
		t.Fatal(err)
	}

	resolved, err := r.resolveRefs(context.Background(), run)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Submitter routing/grant inputs are ignored/scrubbed; queue comes from the
	// ToolAdapter registration and grant comes from the resolved ToolGrant.
	run.Spec.Inputs = map[string]string{
		"toolTaskQueue": "attacker-queue",
		"tool":          "evil",
		"toolGrant":     "spoofed-grant",
		"targetDir":     "/data/x",
	}
	in, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if in.Principal != "analytics-prod/sre-agent" || in.Resource != "orders-daily" || in.ResourceKind != "Dataset" {
		t.Fatalf("unexpected identity in workflow input: %+v", in)
	}
	if in.Tool != "dataset-correction" || in.ToolAdapter != "dataset-correction" ||
		in.ToolTaskQueue != "env-kernel-tools-dataset" || in.ToolGrant != "dataset-correction-orders-daily" {
		t.Fatalf("routing/grant not resolved from ToolAdapter/ToolGrant: %+v", in)
	}
	if _, ok := in.Params["toolTaskQueue"]; ok {
		t.Fatalf("toolTaskQueue must be scrubbed from params: %+v", in.Params)
	}
	if _, ok := in.Params["tool"]; ok {
		t.Fatalf("tool must be scrubbed from params: %+v", in.Params)
	}
	if _, ok := in.Params["toolGrant"]; ok {
		t.Fatalf("toolGrant must be scrubbed from params: %+v", in.Params)
	}
}

func TestResolveRefsRejectsCrossProjectReference(t *testing.T) {
	scheme := newTestScheme(t)
	spec := validSpec()
	spec.GoldenPathRef.Namespace = "other-prod"
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-1",
			Namespace:   "analytics-prod",
			UID:         "uid-1",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: spec,
	}
	r := &PathRunReconciler{Client: newMemClient(scheme), Scheme: scheme}
	_, err := r.resolveRefs(context.Background(), run)
	var lookupErr *refLookupError
	if !errors.As(err, &lookupErr) || lookupErr.reason != "CrossProjectReference" {
		t.Fatalf("expected CrossProjectReference, got %v", err)
	}
}

func TestMockDriverReconcilesApprovalFlowViaCedar(t *testing.T) {
	scheme := newTestScheme(t)
	path := &v1alpha1.GoldenPath{
		ObjectMeta: metav1.ObjectMeta{Name: "config-rollback", Namespace: "analytics-prod"},
		Spec: v1alpha1.GoldenPathSpec{
			Risk: v1alpha1.RiskHigh,
			Steps: []v1alpha1.GoldenPathStep{
				{Name: "propose", Type: v1alpha1.StepAgent},
				{Name: "gate", Type: v1alpha1.StepGate},
				{Name: "approve", Type: v1alpha1.StepApproval},
				{Name: "apply", Type: v1alpha1.StepTool, Ref: "git-config-rollback"},
				{Name: "verify", Type: v1alpha1.StepVerify},
			},
		},
	}
	agent := &v1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "analytics-prod"},
		Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent", Provider: "mock"},
	}
	binding := &v1alpha1.ResourceBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: "analytics-prod"},
		Spec: v1alpha1.ResourceBindingSpec{
			Form:      v1alpha1.OwnershipBound,
			TargetRef: v1alpha1.ResourceRef{Kind: "GitRepository", Name: "payment-api-config"},
		},
		Status: v1alpha1.ResourceBindingStatus{Bound: true},
	}
	adapter := &v1alpha1.ToolAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback", Namespace: "analytics-prod"},
		Spec:       v1alpha1.ToolAdapterSpec{Tool: "git-config-rollback", TaskQueue: "env-kernel-tools-sre"},
	}
	grant := &v1alpha1.ToolGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "git-config-rollback-payment-config", Namespace: "analytics-prod"},
		Spec: v1alpha1.ToolGrantSpec{
			SubjectRef:     v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
			Tool:           "git-config-rollback",
			ToolAdapterRef: &v1alpha1.ResourceRef{Kind: "ToolAdapter", Name: "git-config-rollback"},
			TargetRef:      v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
			Actions:        []string{"apply", "verify"},
			MaxRisk:        v1alpha1.RiskHigh,
		},
	}
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-1",
			Namespace:   "analytics-prod",
			UID:         "uid-1",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
	}
	c := newMemClient(scheme, path, agent, binding, adapter, grant, run)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "analytics-prod", Name: "run-1"}}

	// First reconcile locks digests/routing into status and requeues.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	var locked v1alpha1.PathRun
	if err := c.Get(context.Background(), req.NamespacedName, &locked); err != nil {
		t.Fatal(err)
	}
	if locked.Status.Pinned == nil || locked.Status.Pinned.GoldenPathDigest == "" ||
		locked.Status.ToolTaskQueue != "env-kernel-tools-sre" ||
		locked.Status.ToolAdapterRef == nil || locked.Status.ToolAdapterRef.Name != "git-config-rollback" {
		t.Fatalf("expected controller-locked digests/routing, got %+v", locked.Status)
	}
	// Pending -> Running.
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	// Running -> WaitingApproval (Cedar RequireApproval).
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	var got v1alpha1.PathRun
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PathRunWaitingApproval || got.Status.ApprovalRef == nil {
		t.Fatalf("expected WaitingApproval with ApprovalRef, got %+v", got.Status)
	}

	// Approve -> Succeeded.
	var approval v1alpha1.Approval
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "analytics-prod", Name: got.Status.ApprovalRef.Name}, &approval); err != nil {
		t.Fatal(err)
	}
	approval.Spec.Decision = v1alpha1.ApprovalApproved
	approval.Spec.DecidedBy = "demo-human"
	if err := c.Update(context.Background(), &approval); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PathRunSucceeded || got.Status.EvidenceRef == nil {
		t.Fatalf("expected Succeeded with EvidenceRef, got %+v", got.Status)
	}
}

func TestBuildWorkflowInputCopiesToolConfigAndCompensate(t *testing.T) {
	adapter := &v1alpha1.ToolAdapter{
		ObjectMeta: metav1.ObjectMeta{Name: "metric-tool", Namespace: "analytics-prod"},
		Spec: v1alpha1.ToolAdapterSpec{
			Tool:      "metric-tool",
			TaskQueue: "env-kernel-tools-metric",
			Config: map[string]string{
				"verify.endpoint":   "http://metrics.local:9090",
				"verify.threshold":  "0.05",
				"verify.comparator": "<=",
			},
			Compensate: v1alpha1.CapabilityDeclaration{Supported: true, Activity: "Compensate"},
		},
	}

	// Verify DeepCopyObject copies Spec.Config without aliasing.
	copied := adapter.DeepCopyObject().(*v1alpha1.ToolAdapter)
	copied.Spec.Config["verify.threshold"] = "mutated"
	if adapter.Spec.Config["verify.threshold"] != "0.05" {
		t.Fatalf("DeepCopyObject aliased Spec.Config: %+v", adapter.Spec.Config)
	}

	resolved := &resolvedRefs{
		Path: &v1alpha1.GoldenPath{
			ObjectMeta: metav1.ObjectMeta{Name: "config-rollback", Namespace: "analytics-prod"},
			Spec: v1alpha1.GoldenPathSpec{
				Risk: v1alpha1.RiskHigh,
				Steps: []v1alpha1.GoldenPathStep{
					{Name: "propose", Type: v1alpha1.StepAgent},
					{Name: "gate", Type: v1alpha1.StepGate},
					{Name: "approve", Type: v1alpha1.StepApproval},
					{Name: "apply", Type: v1alpha1.StepTool, Ref: "metric-tool"},
					{Name: "verify", Type: v1alpha1.StepVerify},
				},
			},
		},
		Agent: &v1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "sre-agent", Namespace: "analytics-prod"},
			Spec:       v1alpha1.AgentDefinitionSpec{ServiceAccount: "sre-agent", Provider: "mock"},
		},
		Binding: &v1alpha1.ResourceBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "payment-config", Namespace: "analytics-prod"},
			Spec: v1alpha1.ResourceBindingSpec{
				Form:      v1alpha1.OwnershipBound,
				TargetRef: v1alpha1.ResourceRef{Kind: "GitRepository", Name: "payment-api-config"},
			},
			Status: v1alpha1.ResourceBindingStatus{Bound: true},
		},
		Adapter: adapter,
		Tool:    "metric-tool",
	}
	run := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-cfg",
			Namespace:   "analytics-prod",
			UID:         "uid-cfg",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: validSpec(),
	}
	run.Spec.Inputs = map[string]string{
		"verify.threshold":   "999",
		"verifyThreshold":    "999",
		"verify.endpoint":    "http://attacker",
		"compensateDeclared": "false",
		"targetDir":          "/data/repo",
	}
	r := &PathRunReconciler{}
	in, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !in.CompensateDeclared {
		t.Fatal("expected CompensateDeclared=true from ToolAdapter")
	}
	wantCfg := map[string]string{
		"verify.endpoint":   "http://metrics.local:9090",
		"verify.threshold":  "0.05",
		"verify.comparator": "<=",
	}
	if !reflect.DeepEqual(in.ToolConfig, wantCfg) {
		t.Fatalf("ToolConfig polluted or mismatched: got %+v, want %+v", in.ToolConfig, wantCfg)
	}
	// Mutating ToolAdapter.Spec.Config after build must not affect Input.ToolConfig.
	adapter.Spec.Config["verify.threshold"] = "123"
	if in.ToolConfig["verify.threshold"] != "0.05" {
		t.Fatalf("Input.ToolConfig aliased adapter.Spec.Config: %+v", in.ToolConfig)
	}

	// Undeclared compensate and empty config propagate as false/empty.
	adapter.Spec.Config = nil
	adapter.Spec.Compensate.Supported = false
	in2, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if in2.CompensateDeclared {
		t.Fatal("expected CompensateDeclared=false when not supported")
	}
	if len(in2.ToolConfig) != 0 {
		t.Fatalf("expected empty ToolConfig, got %+v", in2.ToolConfig)
	}
}
