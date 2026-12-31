package binding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"envkernel.io/examples/env-kernel-service-binding/internal/model"
)

var (
	ServiceExportGVR = schema.GroupVersionResource{
		Group:    model.Group,
		Version:  model.Version,
		Resource: "serviceexports",
	}
	ServiceBindingGVR = schema.GroupVersionResource{
		Group:    model.Group,
		Version:  model.Version,
		Resource: "servicebindings",
	}
	ServiceBindingApprovalGVR = schema.GroupVersionResource{
		Group:    model.Group,
		Version:  model.Version,
		Resource: "servicebindingapprovals",
	}
	// Core ResourceBinding GVR accessed via dynamic client so this extension
	// never imports envkernel.io/kernel/api/v1alpha1.
	KernelResourceBindingGVR = schema.GroupVersionResource{
		Group:    "envkernel.io",
		Version:  "v1alpha1",
		Resource: "resourcebindings",
	}
	NamespaceGVR = schema.GroupVersionResource{
		Group:    "",
		Version:  "v1",
		Resource: "namespaces",
	}
)

// ErrSyncTokenNotConfigured indicates that SYNC_TOKEN is empty on binding-controller.
var ErrSyncTokenNotConfigured = errors.New("SYNC_TOKEN is not configured on binding-controller; refusing unauthenticated pushSync")

// SyncPayload is pushed from the extension controller to the Provider Gate.
type SyncPayload struct {
	SyncedAt string                  `json:"syncedAt"`
	Sequence int64                   `json:"sequence"`
	Exports  []model.ServiceExport   `json:"exports"`
	Bindings []model.BindingSnapshot `json:"bindings"`
}

// K8sReconciler watches collab.envkernel.io CRDs via dynamic.Interface,
// projects status onto core envkernel.io ResourceBinding(form: SharedProvider),
// pushes live snapshots to the Provider Gate, and serves read-only binding
// lookups to Consumer OBO Brokers.
type K8sReconciler struct {
	Client      dynamic.Interface
	RiskSyncURL string
	SyncToken   string
	HTTPClient  *http.Client
	Now         func() time.Time

	syncSeq   atomic.Int64
	mu        sync.RWMutex
	snapshots map[string]model.BindingSnapshot
}

func (r *K8sReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *K8sReconciler) httpClient() *http.Client {
	if r.HTTPClient != nil {
		return r.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Second}
}

// ReconcileOnce performs a single full reconciliation pass across all
// ServiceExports, ServiceBindings, and ServiceBindingApprovals.
func (r *K8sReconciler) ReconcileOnce(ctx context.Context) error {
	expList, err := r.Client.Resource(ServiceExportGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list serviceexports: %w", err)
	}
	exports := make(map[string]*model.ServiceExport, len(expList.Items))
	exportSlice := make([]model.ServiceExport, 0, len(expList.Items))
	for i := range expList.Items {
		exp, err := decodeServiceExport(&expList.Items[i])
		if err != nil {
			return fmt.Errorf("decode serviceexport %s/%s: %w", expList.Items[i].GetNamespace(), expList.Items[i].GetName(), err)
		}
		key := exp.Namespace + "/" + exp.Name
		cp := exp
		exports[key] = &cp
	}

	appList, err := r.Client.Resource(ServiceBindingApprovalGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list servicebindingapprovals: %w", err)
	}
	approvals := make(map[string]*model.ServiceBindingApproval, len(appList.Items))
	for i := range appList.Items {
		app, err := decodeApproval(&appList.Items[i])
		if err != nil {
			return fmt.Errorf("decode servicebindingapproval %s/%s: %w", appList.Items[i].GetNamespace(), appList.Items[i].GetName(), err)
		}
		key := app.Namespace + "/" + app.Spec.BindingRef.Namespace + "/" + app.Spec.BindingRef.Name
		cp := app
		approvals[key] = &cp
	}

	bindList, err := r.Client.Resource(ServiceBindingGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list servicebindings: %w", err)
	}

	activeCounts := make(map[string]int64, len(exports))
	nextSnapshots := make(map[string]model.BindingSnapshot, len(bindList.Items))
	snapSlice := make([]model.BindingSnapshot, 0, len(bindList.Items))
	now := r.now()

	for i := range bindList.Items {
		u := bindList.Items[i]
		b, err := decodeBinding(&u)
		if err != nil {
			return fmt.Errorf("decode servicebinding %s/%s: %w", u.GetNamespace(), u.GetName(), err)
		}
		expKey := b.Spec.ProviderRef.Namespace + "/" + b.Spec.ProviderRef.ExportName
		exp := exports[expKey]
		appKey := b.Spec.ProviderRef.Namespace + "/" + b.Namespace + "/" + b.Name
		app := approvals[appKey]

		consumerEnv := r.readNamespaceEnv(ctx, b.Namespace)
		localRisk := r.readResourceBindingRisk(ctx, b.Namespace, b.Spec.LocalResourceBindingName)
		st, proj, snap := Reconcile(now, exp, b, app, consumerEnv, localRisk)

		if st.Phase == model.BindingActive && st.Bound {
			activeCounts[expKey]++
		}
		nextSnapshots[snap.Ref()] = snap
		snapSlice = append(snapSlice, snap)

		if err := r.updateBindingStatus(ctx, &u, st); err != nil {
			return fmt.Errorf("update servicebinding %s/%s status: %w", b.Namespace, b.Name, err)
		}
		if err := r.projectResourceBindingStatus(ctx, proj); err != nil {
			return fmt.Errorf("project resourcebinding %s/%s status: %w", proj.Namespace, proj.Name, err)
		}
	}

	for i := range expList.Items {
		u := expList.Items[i]
		key := u.GetNamespace() + "/" + u.GetName()
		exp := exports[key]
		policyDigest := ComputeProviderPolicyDigest(*exp)
		exp.Status.ObservedGeneration = exp.Generation
		exp.Status.Ready = true
		exp.Status.ServedVersion = exp.Spec.API.Version
		if exp.Status.Health == "" {
			exp.Status.Health = "Healthy"
		}
		exp.Status.ActiveBindings = activeCounts[key]
		exp.Status.ProviderPolicyDigest = policyDigest
		exp.Status.Conditions = []model.Condition{{
			Type:               "Ready",
			Status:             "True",
			Reason:             "ExportServing",
			Message:            fmt.Sprintf("serving %s with %d active binding(s)", exp.Spec.API.Version, exp.Status.ActiveBindings),
			LastTransitionTime: now.UTC().Format(time.RFC3339),
		}}
		exportSlice = append(exportSlice, *exp)
		if err := r.updateExportStatus(ctx, &u, exp.Status); err != nil {
			return fmt.Errorf("update serviceexport %s status: %w", key, err)
		}
	}

	r.mu.Lock()
	r.snapshots = nextSnapshots
	r.mu.Unlock()

	if strings.TrimSpace(r.RiskSyncURL) != "" {
		if err := r.pushSync(ctx, SyncPayload{Exports: exportSlice, Bindings: snapSlice}); err != nil {
			return fmt.Errorf("sync provider gate: %w", err)
		}
	}
	return nil
}

// ServeHTTP exposes read-only binding snapshots for Consumer OBO Brokers.
func (r *K8sReconciler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return
	}
	if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v1/bindings/") {
		key := strings.TrimPrefix(req.URL.Path, "/v1/bindings/")
		r.mu.RLock()
		snap, ok := r.snapshots[key]
		r.mu.RUnlock()
		if !ok {
			http.Error(w, "binding not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
		return
	}
	http.NotFound(w, req)
}

func (r *K8sReconciler) readNamespaceEnv(ctx context.Context, ns string) string {
	obj, err := r.Client.Resource(NamespaceGVR).Get(ctx, ns, metav1.GetOptions{})
	if err != nil {
		return "prod"
	}
	if v := obj.GetLabels()["envkernel.io/environment"]; v != "" {
		return v
	}
	return "prod"
}

func (r *K8sReconciler) readResourceBindingRisk(ctx context.Context, ns, name string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	obj, err := r.Client.Resource(KernelResourceBindingGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	risk, _, _ := unstructured.NestedString(obj.Object, "spec", "risk")
	return risk
}

func (r *K8sReconciler) updateBindingStatus(ctx context.Context, obj *unstructured.Unstructured, st model.ServiceBindingStatus) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var statusMap map[string]any
	if err := json.Unmarshal(raw, &statusMap); err != nil {
		return err
	}
	cp := obj.DeepCopy()
	cp.Object["status"] = statusMap
	_, err = r.Client.Resource(ServiceBindingGVR).Namespace(cp.GetNamespace()).UpdateStatus(ctx, cp, metav1.UpdateOptions{})
	return err
}

func (r *K8sReconciler) updateExportStatus(ctx context.Context, obj *unstructured.Unstructured, st model.ServiceExportStatus) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var statusMap map[string]any
	if err := json.Unmarshal(raw, &statusMap); err != nil {
		return err
	}
	cp := obj.DeepCopy()
	cp.Object["status"] = statusMap
	_, err = r.Client.Resource(ServiceExportGVR).Namespace(cp.GetNamespace()).UpdateStatus(ctx, cp, metav1.UpdateOptions{})
	return err
}

func (r *K8sReconciler) projectResourceBindingStatus(ctx context.Context, proj model.ResourceBindingProjection) error {
	obj, err := r.Client.Resource(KernelResourceBindingGVR).Namespace(proj.Namespace).Get(ctx, proj.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	condsRaw, err := json.Marshal(proj.Conditions)
	if err != nil {
		return err
	}
	var conds []any
	if err := json.Unmarshal(condsRaw, &conds); err != nil {
		return err
	}
	cp := obj.DeepCopy()
	if err := unstructured.SetNestedField(cp.Object, proj.Bound, "status", "bound"); err != nil {
		return err
	}
	if err := unstructured.SetNestedSlice(cp.Object, conds, "status", "conditions"); err != nil {
		return err
	}
	_, err = r.Client.Resource(KernelResourceBindingGVR).Namespace(proj.Namespace).UpdateStatus(ctx, cp, metav1.UpdateOptions{})
	return err
}

func scrubSyncSecret(msg, secret string) string {
	if secret == "" || msg == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[REDACTED]")
}

func (r *K8sReconciler) pushSync(ctx context.Context, payload SyncPayload) error {
	tok := strings.TrimSpace(r.SyncToken)
	if tok == "" {
		return ErrSyncTokenNotConfigured
	}
	if payload.Sequence <= 0 {
		payload.Sequence = r.syncSeq.Add(1)
	}
	if strings.TrimSpace(payload.SyncedAt) == "" {
		payload.SyncedAt = r.now().UTC().Format(time.RFC3339Nano)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := strings.TrimRight(r.RiskSyncURL, "/") + "/internal/sync"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return errors.New(scrubSyncSecret(err.Error(), tok))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := r.httpClient().Do(req)
	if err != nil {
		return errors.New(scrubSyncSecret(err.Error(), tok))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		cleanMsg := scrubSyncSecret(strings.TrimSpace(string(msg)), tok)
		return fmt.Errorf("risk sync HTTP %d: %s", resp.StatusCode, cleanMsg)
	}
	return nil
}

func decodeServiceExport(u *unstructured.Unstructured) (model.ServiceExport, error) {
	var out model.ServiceExport
	out.Name = u.GetName()
	out.Namespace = u.GetNamespace()
	out.Generation = u.GetGeneration()
	if err := remarshalSection(u.Object["spec"], &out.Spec); err != nil {
		return out, err
	}
	if err := remarshalSection(u.Object["status"], &out.Status); err != nil {
		return out, err
	}
	return out, nil
}

func decodeBinding(u *unstructured.Unstructured) (model.ServiceBinding, error) {
	var out model.ServiceBinding
	out.Name = u.GetName()
	out.Namespace = u.GetNamespace()
	out.Generation = u.GetGeneration()
	if err := remarshalSection(u.Object["spec"], &out.Spec); err != nil {
		return out, err
	}
	if err := remarshalSection(u.Object["status"], &out.Status); err != nil {
		return out, err
	}
	return out, nil
}

func decodeApproval(u *unstructured.Unstructured) (model.ServiceBindingApproval, error) {
	var out model.ServiceBindingApproval
	out.Name = u.GetName()
	out.Namespace = u.GetNamespace()
	out.Generation = u.GetGeneration()
	if err := remarshalSection(u.Object["spec"], &out.Spec); err != nil {
		return out, err
	}
	if err := remarshalSection(u.Object["status"], &out.Status); err != nil {
		return out, err
	}
	return out, nil
}

func remarshalSection(src any, dst any) error {
	if src == nil {
		return nil
	}
	raw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
