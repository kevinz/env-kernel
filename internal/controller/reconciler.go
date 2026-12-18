package controller

import (
	"context"
	"fmt"

	temporalclient "go.temporal.io/sdk/client"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/gate"
)

type PathRunReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Temporal, when non-nil, makes reconcile drive durable workflow
	// execution. Nil keeps the M1 in-controller semantic skeleton.
	Temporal    temporalclient.Client
	RepoPath    string
	EvidenceDir string
}

func (r *PathRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var run v1alpha1.PathRun
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if run.Status.Phase.Terminal() {
		return ctrl.Result{}, nil
	}
	if err := ValidatePathRunSpec(run.Spec); err != nil {
		run.Status.Phase = v1alpha1.PathRunFailed
		run.Status.CurrentStep = "Validation"
		run.Status.Conditions = []v1alpha1.Condition{{Type: "Ready", Status: "False", Reason: "InvalidSpec", Message: err.Error()}}
		return ctrl.Result{}, r.Status().Update(ctx, &run)
	}
	if run.Spec.Suspended {
		run.Status.Phase = v1alpha1.PathRunPending
		run.Status.CurrentStep = "Suspended"
		return ctrl.Result{}, r.Status().Update(ctx, &run)
	}

	var path v1alpha1.GoldenPath
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.GoldenPathRef.Name}, &path); err != nil {
		if errors.IsNotFound(err) {
			run.Status.Phase = v1alpha1.PathRunFailed
			run.Status.CurrentStep = "GoldenPathLookup"
			run.Status.Conditions = []v1alpha1.Condition{{Type: "Ready", Status: "False", Reason: "GoldenPathNotFound", Message: err.Error()}}
			return ctrl.Result{}, r.Status().Update(ctx, &run)
		}
		return ctrl.Result{}, err
	}

	environment := "prod"
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: run.Namespace}, &ns); err == nil {
		if v := ns.Labels["envkernel.io/environment"]; v != "" {
			environment = v
		}
	}

	if r.Temporal != nil {
		return r.reconcileTemporal(ctx, &run, &path)
	}

	// WaitingApproval is a stable state until the Approval decision changes.
	if run.Status.Phase == v1alpha1.PathRunWaitingApproval && run.Status.ApprovalRef != nil {
		var approval v1alpha1.Approval
		if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.ApprovalRef.Name}, &approval); err == nil {
			switch approval.Spec.Decision {
			case v1alpha1.ApprovalApproved:
				run.Status.Phase = v1alpha1.PathRunSucceeded
				run.Status.CurrentStep = "EvidenceSealed"
				if err := r.ensureEvidence(ctx, &run); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{}, r.Status().Update(ctx, &run)
			case v1alpha1.ApprovalRejected:
				run.Status.Phase = v1alpha1.PathRunFailed
				run.Status.CurrentStep = "ApprovalRejected"
				if err := r.ensureEvidence(ctx, &run); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{}, r.Status().Update(ctx, &run)
			default:
				return ctrl.Result{}, nil
			}
		}
	}

	if run.Status.Phase == "" || run.Status.Phase == v1alpha1.PathRunPending {
		run.Status.Phase = v1alpha1.PathRunRunning
		run.Status.CurrentStep = "AgentProposal"
		run.Status.WorkflowID = fmt.Sprintf("pathrun-%s", run.UID)
		if err := r.Status().Update(ctx, &run); err != nil {
			return ctrl.Result{}, err
		}
		// Requeue so the next reconcile evaluates the deterministic gate.
		return ctrl.Result{Requeue: true}, nil
	}

	result := gate.Evaluate(gate.Input{
		Risk:             path.Spec.Risk,
		Environment:      environment,
		ProposalComplete: true,
		FilesChanged:     1,
	})
	logger.Info("gate evaluated", "pathrun", run.Name, "decision", result.Decision, "reasons", result.Reasons)

	switch result.Decision {
	case gate.Allow:
		run.Status.Phase = v1alpha1.PathRunSucceeded
		run.Status.CurrentStep = "EvidenceSealed"
		if err := r.ensureEvidence(ctx, &run); err != nil {
			return ctrl.Result{}, err
		}
	case gate.RequireApproval:
		approval, err := r.ensureApproval(ctx, &run)
		if err != nil {
			return ctrl.Result{}, err
		}
		run.Status.Phase = v1alpha1.PathRunWaitingApproval
		run.Status.CurrentStep = "Approval"
		run.Status.ApprovalRef = &v1alpha1.ResourceRef{Kind: "Approval", Name: approval.Name, Namespace: approval.Namespace, UID: string(approval.UID)}
	case gate.Deny, gate.RejectWithFeedback:
		run.Status.Phase = v1alpha1.PathRunFailed
		run.Status.CurrentStep = "Gate"
		if err := r.ensureEvidence(ctx, &run); err != nil {
			return ctrl.Result{}, err
		}
	}
	run.Status.ObservedGeneration = run.Generation
	return ctrl.Result{}, r.Status().Update(ctx, &run)
}

func (r *PathRunReconciler) ensureApproval(ctx context.Context, run *v1alpha1.PathRun) (*v1alpha1.Approval, error) {
	approval := &v1alpha1.Approval{
		ObjectMeta: metav1.ObjectMeta{
			Name:      run.Name + "-approval",
			Namespace: run.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         v1alpha1.GroupVersion.String(),
				Kind:               "PathRun",
				Name:               run.Name,
				UID:                run.UID,
				Controller:         boolPtr(true),
				BlockOwnerDeletion: boolPtr(true),
			}},
		},
		Spec: v1alpha1.ApprovalSpec{
			PathRunRef:     v1alpha1.ResourceRef{Kind: "PathRun", Name: run.Name, Namespace: run.Namespace, UID: string(run.UID)},
			Step:           "Approval",
			ProposalDigest: run.Spec.Pinned.GoldenPathDigest,
			RequestedBy:    run.Spec.AgentRef.Name,
			Decision:       v1alpha1.ApprovalPending,
		},
	}
	if err := r.Create(ctx, approval); err != nil && !errors.IsAlreadyExists(err) {
		return nil, err
	}
	// Cache may lag right after Create; the constructed object is enough.
	_ = r.Get(ctx, types.NamespacedName{Namespace: approval.Namespace, Name: approval.Name}, approval)
	return approval, nil
}

func (r *PathRunReconciler) ensureEvidence(ctx context.Context, run *v1alpha1.PathRun) error {
	evidence := &v1alpha1.EvidenceBundle{
		ObjectMeta: metav1.ObjectMeta{
			Name:      run.Name + "-evidence",
			Namespace: run.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         v1alpha1.GroupVersion.String(),
				Kind:               "PathRun",
				Name:               run.Name,
				UID:                run.UID,
				Controller:         boolPtr(true),
				BlockOwnerDeletion: boolPtr(true),
			}},
		},
		Spec: v1alpha1.EvidenceBundleSpec{
			PathRunRef: v1alpha1.ResourceRef{Kind: "PathRun", Name: run.Name, Namespace: run.Namespace, UID: string(run.UID)},
		},
	}
	if err := r.Create(ctx, evidence); err != nil && !errors.IsAlreadyExists(err) {
		return err
	}
	run.Status.EvidenceRef = &v1alpha1.ResourceRef{Kind: "EvidenceBundle", Name: evidence.Name, Namespace: evidence.Namespace}
	return nil
}

func (r *PathRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.PathRun{}).
		Owns(&v1alpha1.Approval{}).
		Owns(&v1alpha1.EvidenceBundle{}).
		Complete(r)
}

func boolPtr(v bool) *bool { return &v }
