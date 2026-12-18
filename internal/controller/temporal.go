package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/workflow"
)

const approvalSignalAnnotation = "envkernel.io/approval-signal-sent"

// reconcileTemporal is the M2+ path: the controller ensures a durable
// Temporal workflow exists for the PathRun, forwards Approval CRD decisions
// as signals, and projects workflow state back into PathRun status. Temporal
// owns execution-process truth; status is a projection.
func (r *PathRunReconciler) reconcileTemporal(ctx context.Context, run *v1alpha1.PathRun, path *v1alpha1.GoldenPath) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	workflowID := fmt.Sprintf("pathrun-%s", run.UID)
	run.Status.WorkflowID = workflowID

	environment := "prod"
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: run.Namespace}, &ns); err == nil {
		if v := ns.Labels["envkernel.io/environment"]; v != "" {
			environment = v
		}
	}

	// Agent body selection: AgentDefinition defaults, PathRun inputs override.
	provider, endpoint, model := "mock", "", ""
	var agent v1alpha1.AgentDefinition
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AgentRef.Name}, &agent); err == nil {
		if agent.Spec.Provider != "" {
			provider = agent.Spec.Provider
		}
		endpoint = agent.Spec.ModelEndpoint
		model = agent.Spec.Model
	}
	if v := run.Spec.Inputs["agentProvider"]; v != "" {
		provider = v
	}
	if v := run.Spec.Inputs["modelEndpoint"]; v != "" {
		endpoint = v
	}
	if v := run.Spec.Inputs["model"]; v != "" {
		model = v
	}
	scenario := run.Spec.Inputs["scenario"]
	if scenario == "" {
		scenario = "normal"
	}
	repo := run.Spec.Inputs["repoPath"]
	if repo == "" {
		repo = r.RepoPath
	}
	evidenceDir := run.Spec.Inputs["evidenceDir"]
	if evidenceDir == "" {
		evidenceDir = r.EvidenceDir
	}

	in := workflow.Input{
		PathRunID:     string(run.UID),
		Scenario:      scenario,
		RepoPath:      repo,
		EvidenceDir:   evidenceDir,
		Environment:   environment,
		Risk:          string(path.Spec.Risk),
		AgentProvider: provider,
		ModelEndpoint: endpoint,
		Model:         model,
	}
	_, err := r.Temporal.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        workflowID,
		TaskQueue: workflow.TaskQueue,
		// Reconcile is level-triggered: never start a second execution for
		// the same PathRun, even after the first completes.
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, workflow.PathRunWorkflow, in)
	if err != nil {
		var already *serviceerror.WorkflowExecutionAlreadyStarted
		if !errors.As(err, &already) {
			return ctrl.Result{}, fmt.Errorf("start workflow: %w", err)
		}
	}

	// Forward Approval decision as a signal, once per decision value.
	if run.Status.ApprovalRef != nil {
		var approval v1alpha1.Approval
		if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.ApprovalRef.Name}, &approval); err == nil {
			decision := string(approval.Spec.Decision)
			if (approval.Spec.Decision == v1alpha1.ApprovalApproved ||
				approval.Spec.Decision == v1alpha1.ApprovalRejected) &&
				approval.Annotations[approvalSignalAnnotation] != decision {
				sig := workflow.Approval{
					Approved: approval.Spec.Decision == v1alpha1.ApprovalApproved,
					By:       approval.Spec.DecidedBy,
					Reason:   approval.Spec.Reason,
				}
				if err := r.Temporal.SignalWorkflow(ctx, workflowID, "", workflow.ApprovalSignal, sig); err != nil {
					return ctrl.Result{}, fmt.Errorf("signal approval: %w", err)
				}
				if approval.Annotations == nil {
					approval.Annotations = map[string]string{}
				}
				approval.Annotations[approvalSignalAnnotation] = decision
				if err := r.Update(ctx, &approval); err != nil && !kerrors.IsConflict(err) {
					return ctrl.Result{}, err
				}
				logger.Info("approval signal forwarded", "workflowID", workflowID, "decision", decision)
			}
		}
	}

	// Completed? Project terminal output + evidence.
	desc, err := r.Temporal.DescribeWorkflowExecution(ctx, workflowID, "")
	if err != nil {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	status := desc.GetWorkflowExecutionInfo().GetStatus()
	if status != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
		var out workflow.Output
		if err := r.Temporal.GetWorkflow(ctx, workflowID, "").Get(ctx, &out); err != nil {
			run.Status.Phase = v1alpha1.PathRunFailed
			run.Status.CurrentStep = "WorkflowFailed"
			run.Status.Conditions = []v1alpha1.Condition{{Type: "Ready", Status: "False", Reason: "WorkflowError", Message: err.Error()}}
			if uerr := r.Status().Update(ctx, run); uerr != nil && kerrors.IsConflict(uerr) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			} else if uerr != nil {
				return ctrl.Result{}, uerr
			}
			return ctrl.Result{}, nil
		}
		switch out.Phase {
		case "Succeeded":
			run.Status.Phase = v1alpha1.PathRunSucceeded
			run.Status.CurrentStep = "EvidenceSealed"
		case "Denied":
			run.Status.Phase = v1alpha1.PathRunFailed
			run.Status.CurrentStep = "GateDenied"
		default:
			run.Status.Phase = v1alpha1.PathRunFailed
			run.Status.CurrentStep = "Failed"
		}
		if err := r.ensureEvidence(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.sealEvidence(ctx, run, out.Evidence, out.Digest); err != nil {
			return ctrl.Result{}, err
		}
		run.Status.ObservedGeneration = run.Generation
		if err := r.Status().Update(ctx, run); err != nil {
			if kerrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Running: project queryable state.
	resp, err := r.Temporal.QueryWorkflow(ctx, workflowID, "", workflow.StatusQuery)
	if err == nil {
		var st workflow.State
		if err := resp.Get(&st); err == nil && st.Phase != "" {
			switch st.Phase {
			case "WaitingApproval":
				approval, err := r.ensureApproval(ctx, run)
				if err != nil {
					return ctrl.Result{}, err
				}
				run.Status.Phase = v1alpha1.PathRunWaitingApproval
				run.Status.CurrentStep = "Approval"
				run.Status.ApprovalRef = &v1alpha1.ResourceRef{Kind: "Approval", Name: approval.Name, Namespace: approval.Namespace, UID: string(approval.UID)}
			default:
				run.Status.Phase = v1alpha1.PathRunRunning
				run.Status.CurrentStep = st.Step
			}
		}
	}
	if run.Status.Phase == "" || run.Status.Phase == v1alpha1.PathRunPending {
		run.Status.Phase = v1alpha1.PathRunRunning
		run.Status.CurrentStep = "AgentProposal"
	}
	run.Status.ObservedGeneration = run.Generation
	if err := r.Status().Update(ctx, run); err != nil {
		if kerrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
}

func (r *PathRunReconciler) sealEvidence(ctx context.Context, run *v1alpha1.PathRun, uri, digest string) error {
	if run.Status.EvidenceRef == nil {
		return nil
	}
	var ev v1alpha1.EvidenceBundle
	for i := 0; i < 10; i++ {
		err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.EvidenceRef.Name}, &ev)
		if err == nil {
			break
		}
		if !kerrors.IsNotFound(err) {
			return err
		}
		if i == 9 {
			return err // requeue via error; bundle was just created
		}
		time.Sleep(300 * time.Millisecond)
	}
	ev.Status.Sealed = true
	ev.Status.URI = uri
	ev.Status.Digest = digest
	ev.Status.Conditions = []v1alpha1.Condition{{Type: "Sealed", Status: "True", Reason: "WorkflowCompleted"}}
	return r.Status().Update(ctx, &ev)
}
