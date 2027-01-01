package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"envkernel.io/kernel/api/v1alpha1"
)

const (
	dedupeCheckStep          = "DedupeCheck"
	duplicateDedupeKeyReason = "DuplicateDedupeKey"
)

// isPathRunStarted reports whether a PathRun has already started execution
// (workflow launched or phase entered Running/WaitingApproval). Once started,
// re-entrant reconciles must not re-run pre-start deduplication against self
// or newcomers.
func isPathRunStarted(run *v1alpha1.PathRun) bool {
	return run.Status.WorkflowID != "" ||
		run.Status.Phase == v1alpha1.PathRunRunning ||
		run.Status.Phase == v1alpha1.PathRunWaitingApproval
}

// isSamePathRun excludes the PathRun being reconciled from its own namespace
// list view. UID is authoritative when present on both objects; Namespace/Name
// handles synthetic in-memory unit-test fixtures that omit UID.
func isSamePathRun(a, b *v1alpha1.PathRun) bool {
	if a.UID != "" && b.UID != "" {
		return a.UID == b.UID
	}
	return a.Namespace == b.Namespace && a.Name == b.Name
}

// pathRunPrecedes defines a strict total order over distinct active PathRuns
// competing for the same dedupeKey in one namespace:
//  1. An already-started execution always precedes an unstarted newcomer so
//     informer cache lag cannot cause an older unstarted object to launch a
//     second concurrent workflow alongside an already-running one.
//  2. Earlier CreationTimestamp precedes later CreationTimestamp.
//  3. Equal CreationTimestamp breaks ties deterministically by UID and then Name,
//     preventing both double-kill and double-pass under a consistent list view.
func pathRunPrecedes(a, b *v1alpha1.PathRun) bool {
	aStarted := isPathRunStarted(a)
	bStarted := isPathRunStarted(b)
	if aStarted != bStarted {
		return aStarted
	}
	if !a.CreationTimestamp.Time.Equal(b.CreationTimestamp.Time) {
		return a.CreationTimestamp.Time.Before(b.CreationTimestamp.Time)
	}
	if a.UID != b.UID {
		return string(a.UID) < string(b.UID)
	}
	return a.Name < b.Name
}

// findActiveDedupeConflict lists same-namespace PathRuns and returns the
// highest-precedence non-terminal sibling with the same spec.dedupeKey that
// precedes run, or nil if run wins. Terminal predecessors (Succeeded, Failed,
// Cancelled, Superseded) never block reruns, while unstarted Pending (including
// spec.suspended=true) counts as active and blocks newcomers fail-closed.
func (r *PathRunReconciler) findActiveDedupeConflict(ctx context.Context, run *v1alpha1.PathRun) (*v1alpha1.PathRun, error) {
	var list v1alpha1.PathRunList
	if err := r.List(ctx, &list, client.InNamespace(run.Namespace)); err != nil {
		return nil, err
	}
	var winner *v1alpha1.PathRun
	for i := range list.Items {
		other := &list.Items[i]
		if isSamePathRun(other, run) {
			continue
		}
		if other.Spec.DedupeKey != run.Spec.DedupeKey {
			continue
		}
		if other.Status.Phase.Terminal() {
			continue
		}
		if !pathRunPrecedes(other, run) {
			continue
		}
		if winner == nil || pathRunPrecedes(other, winner) {
			winner = other.DeepCopy()
		}
	}
	return winner, nil
}
