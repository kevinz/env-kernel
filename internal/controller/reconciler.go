package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	temporalclient "go.temporal.io/sdk/client"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/cedarpolicy"
	"envkernel.io/kernel/pkg/contract"
)

const (
	submittedByAnnotation                    = "envkernel.io/submitted-by"
	suspendRequestedByAnnotation             = "envkernel.io/suspend-requested-by"
	suspendReasonAnnotation                  = "envkernel.io/suspend-reason"
	emergencyStopSentCondition               = "EmergencyStopSignalSent"
	approvalTTLAnnotation                    = "envkernel.io/approval-ttl"
	mockProposalTargetAnnotation             = "envkernel.io/mock-proposal-target"
	mockProposalFilesAnnotation              = "envkernel.io/mock-proposal-files"
	mockProposalContentAnnotation            = "envkernel.io/mock-proposal-content"
	mockProposalSummaryAnnotation            = "envkernel.io/mock-proposal-summary"
	mockProposalIncompleteAttemptsAnnotation = "envkernel.io/mock-proposal-incomplete-attempts"
	mockProposalIncompleteSummaryAnnotation  = "envkernel.io/mock-proposal-incomplete-summary"

	approvalExpiresAtSkewAllowance = 5 * time.Minute
)

// ExecutionDriver advances a validated PathRun once its GoldenPath and
// Project environment have been resolved.
type ExecutionDriver interface {
	ReconcileRun(ctx context.Context, run *v1alpha1.PathRun, resolved *resolvedRefs, environment string) (ctrl.Result, error)
}

type PathRunReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Driver, when set, overrides the default Temporal/mock driver selection.
	Driver ExecutionDriver
	// Temporal, when non-nil, makes reconcile drive durable workflow
	// execution. Nil keeps the in-controller semantic skeleton.
	Temporal    temporalclient.Client
	EvidenceDir string
	// Now, when non-nil, overrides time.Now for deterministic grant-expiry checks.
	Now func() time.Time
	// AllowMissingSubmittedByForTests allows requestedBy to fall back to the
	// AgentDefinition ServiceAccount username when envkernel.io/submitted-by
	// is missing. For unit tests only — NEVER enable in production.
	AllowMissingSubmittedByForTests bool
}

func (r *PathRunReconciler) executionDriver() ExecutionDriver {
	if r.Driver != nil {
		return r.Driver
	}
	if r.Temporal != nil {
		return &temporalDriver{r: r}
	}
	return &mockDriver{r: r}
}

func (r *PathRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var run v1alpha1.PathRun
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if run.Status.Phase.Terminal() {
		return ctrl.Result{}, nil
	}
	if err := ValidatePathRunSpec(run.Spec); err != nil {
		return r.failPathRun(ctx, &run, "Validation", "InvalidSpec", err.Error())
	}
	if run.Spec.Suspended && run.Status.WorkflowID == "" && run.Status.Pinned != nil && r.Temporal != nil && r.Driver == nil {
		// Guard against a prior ExecuteWorkflow whose Status().Update lost a 409
		// Conflict race against the user's spec.suspended=true patch.
		candidateID := fmt.Sprintf("pathrun-%s", run.UID)
		if _, err := r.Temporal.DescribeWorkflowExecution(ctx, candidateID, ""); err == nil {
			run.Status.WorkflowID = candidateID
		} else if !isTemporalNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("probe workflow %s on suspended PathRun: %w", candidateID, err)
		}
	}
	if !isPathRunStarted(&run) {
		conflict, err := r.findActiveDedupeConflict(ctx, &run)
		if err != nil {
			return ctrl.Result{}, err
		}
		if conflict != nil {
			phaseLabel := string(conflict.Status.Phase)
			if phaseLabel == "" {
				phaseLabel = string(v1alpha1.PathRunPending)
			}
			msg := fmt.Sprintf("active PathRun %q in namespace %q already holds dedupeKey %q (phase=%s)",
				conflict.Name, run.Namespace, run.Spec.DedupeKey, phaseLabel)
			return r.failPathRun(ctx, &run, dedupeCheckStep, duplicateDedupeKeyReason, msg)
		}
	}
	if run.Spec.Suspended {
		if run.Status.WorkflowID == "" &&
			run.Status.Phase != v1alpha1.PathRunRunning &&
			run.Status.Phase != v1alpha1.PathRunWaitingApproval {
			run.Status.Phase = v1alpha1.PathRunPending
			run.Status.CurrentStep = "Suspended"
			return r.updatePathRunStatus(ctx, &run, 0)
		}
		return r.executionDriver().ReconcileRun(ctx, &run, nil, "")
	}

	// Preserve strict pinning for already-started Temporal workflows and
	// runs waiting for approval: declaration edits after workflow start do
	// not recompile or crash in-flight runs; approval forwarding performs a
	// dedicated ToolGrant liveness check before signaling Approved (ADR-0007).
	if (r.Temporal != nil && r.Driver == nil && run.Status.WorkflowID != "") ||
		run.Status.Phase == v1alpha1.PathRunWaitingApproval {
		return r.executionDriver().ReconcileRun(ctx, &run, nil, "")
	}

	// Reference existence/kind/same-Project checks, ToolAdapter resolution,
	// ToolGrant enforcement, and policy compilation belong to the controller
	// (ADR-0005 C1/C3, ADR-0007): Admission CEL only validates field shape.
	// Failures abort the PathRun before any workflow starts.
	resolved, err := r.resolveRefs(ctx, &run)
	if err != nil {
		var lookupErr *refLookupError
		if errors.As(err, &lookupErr) {
			return r.failPathRun(ctx, &run, lookupErr.step, lookupErr.reason, lookupErr.Error())
		}
		return ctrl.Result{}, err
	}

	// Lock control-plane digests + resolved routing into status exactly
	// once, persisted before the driver starts any workflow (ADR-0005 C2).
	if lockDigests(&run, resolved) {
		if _, err := r.updatePathRunStatus(ctx, &run, 0); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	return r.executionDriver().ReconcileRun(ctx, &run, resolved, resolved.NamespaceMeta.Environment)
}

func (r *PathRunReconciler) failPathRun(ctx context.Context, run *v1alpha1.PathRun, step, reason, message string) (ctrl.Result, error) {
	run.Status.Phase = v1alpha1.PathRunFailed
	run.Status.CurrentStep = step
	setCondition(run, v1alpha1.Condition{Type: "Ready", Status: "False", Reason: reason, Message: message})
	// Record the failure in an EvidenceBundle so reference/validation
	// rejections are auditable even though no workflow ran (ADR-0005 C3).
	if err := r.ensureEvidence(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.recordEvidenceCondition(ctx, run, reason, message); err != nil {
		return ctrl.Result{}, err
	}
	return r.updatePathRunStatus(ctx, run, 0)
}

// recordEvidenceCondition stamps the failure reason onto the PathRun's
// EvidenceBundle status. Best-effort on cache lag/conflict: the PathRun
// condition already carries the reason.
func (r *PathRunReconciler) recordEvidenceCondition(ctx context.Context, run *v1alpha1.PathRun, reason, message string) error {
	if run.Status.EvidenceRef == nil {
		return nil
	}
	var ev v1alpha1.EvidenceBundle
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.EvidenceRef.Name}, &ev); err != nil {
		if kerrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if ev.Status.Sealed {
		return nil
	}
	ev.Status.Conditions = []v1alpha1.Condition{{Type: "Recorded", Status: "True", Reason: reason, Message: message}}
	if err := r.Status().Update(ctx, &ev); err != nil && !kerrors.IsConflict(err) {
		return err
	}
	return nil
}

func (r *PathRunReconciler) updatePathRunStatus(ctx context.Context, run *v1alpha1.PathRun, requeueAfter time.Duration) (ctrl.Result, error) {
	run.Status.ObservedGeneration = run.Generation
	if err := r.Status().Update(ctx, run); err != nil {
		if kerrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	if requeueAfter > 0 {
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	return ctrl.Result{}, nil
}

func parseEmergencyStopAnnotations(run *v1alpha1.PathRun) (string, string, error) {
	by := strings.TrimSpace(run.Annotations[suspendRequestedByAnnotation])
	if by == "" {
		return "", "", fmt.Errorf("missing or empty annotation %q on emergency-stopped PathRun", suspendRequestedByAnnotation)
	}
	if contract.IsControllerActor(by) {
		return "", "", fmt.Errorf("controller identity %q is forbidden in %q", by, suspendRequestedByAnnotation)
	}
	rawReason, ok := run.Annotations[suspendReasonAnnotation]
	if !ok || strings.TrimSpace(rawReason) == "" {
		return "", "", fmt.Errorf("missing or empty annotation %q on emergency-stopped PathRun", suspendReasonAnnotation)
	}
	if len(rawReason) > contract.MaxStopReasonBytes {
		return "", "", fmt.Errorf("annotation %q length %d exceeds max %d bytes", suspendReasonAnnotation, len(rawReason), contract.MaxStopReasonBytes)
	}
	if hasControlChar(rawReason) {
		return "", "", fmt.Errorf("annotation %q must not contain control characters", suspendReasonAnnotation)
	}
	return by, rawReason, nil
}

type mockDriver struct {
	r *PathRunReconciler
}

func (d *mockDriver) ReconcileRun(ctx context.Context, run *v1alpha1.PathRun, resolved *resolvedRefs, environment string) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	r := d.r

	// In-flight emergency stop takes precedence over WaitingApproval (even if Approved).
	if run.Spec.Suspended && (run.Status.WorkflowID != "" ||
		run.Status.Phase == v1alpha1.PathRunRunning ||
		run.Status.Phase == v1alpha1.PathRunWaitingApproval) {
		by, reason, err := parseEmergencyStopAnnotations(run)
		if err != nil {
			return r.failPathRun(ctx, run, "EmergencyStopCheck", "InvalidEmergencyStopMetadata", err.Error())
		}
		msg := fmt.Sprintf("emergency stop requested by %s: %s", by, reason)
		run.Status.Phase = v1alpha1.PathRunCancelled
		run.Status.CurrentStep = "EmergencyStopped"
		setCondition(run, v1alpha1.Condition{
			Type:    "Ready",
			Status:  "False",
			Reason:  "EmergencyStopped",
			Message: msg,
		})
		if err := r.ensureEvidence(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.recordEvidenceCondition(ctx, run, "EmergencyStopped", msg); err != nil {
			return ctrl.Result{}, err
		}
		return r.updatePathRunStatus(ctx, run, 0)
	}

	// WaitingApproval is a stable state until the Approval decision changes.
	if run.Status.Phase == v1alpha1.PathRunWaitingApproval && run.Status.ApprovalRef != nil {
		var approval v1alpha1.Approval
		if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.ApprovalRef.Name}, &approval); err != nil {
			if kerrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
		switch approval.Spec.Decision {
		case v1alpha1.ApprovalApproved:
			now := r.now()
			exp, err := validateApprovalExpiresAt(approval.Spec.ExpiresAt, now)
			if err != nil {
				return r.failPathRun(ctx, run, "ApprovalTTLCheck", "ApprovalExpiresAtInvalid", err.Error())
			}
			if !exp.After(now) {
				return r.failPathRun(ctx, run, "ApprovalTTLCheck", "ApprovalExpired",
					fmt.Sprintf("approval expired at %s", approval.Spec.ExpiresAt))
			}
			in, prop, err := r.mockProposalForRun(ctx, run, resolved)
			if err != nil {
				return ctrl.Result{}, err
			}
			wantDigest := contract.ProposalDigest(in, prop)
			if approval.Spec.ProposalDigest == "" || approval.Spec.ProposalDigest != wantDigest {
				return r.failPathRun(ctx, run, "ApprovalDigestCheck", "ApprovalDigestMismatch",
					fmt.Sprintf("approval digest mismatch: got %q want %q", approval.Spec.ProposalDigest, wantDigest))
			}
			wantPreview := contract.BuildProposalPreview(in, prop)
			wantPreviewDigest := contract.PreviewDigest(wantPreview)
			if approval.Spec.ProposalPreview == nil || approval.Spec.PreviewDigest == "" {
				return r.failPathRun(ctx, run, "ApprovalPreviewCheck", "ApprovalPreviewMismatch",
					"approval missing proposalPreview or previewDigest")
			}
			gotPreviewDigest := contract.PreviewDigest(toContractProposalPreview(approval.Spec.ProposalPreview))
			if gotPreviewDigest != approval.Spec.PreviewDigest || approval.Spec.PreviewDigest != wantPreviewDigest {
				return r.failPathRun(ctx, run, "ApprovalPreviewCheck", "ApprovalPreviewMismatch",
					fmt.Sprintf("approval previewDigest mismatch: got %q computed %q want %q", approval.Spec.PreviewDigest, gotPreviewDigest, wantPreviewDigest))
			}
			if err := validateApprovalDecisionIdentity(approval.Spec.RequestedBy, approval.Spec.DecidedBy); err != nil {
				var blockedErr *approvalBlockedError
				if errors.As(err, &blockedErr) {
					return r.failPathRun(ctx, run, blockedErr.step, blockedErr.reason, blockedErr.Error())
				}
				return r.failPathRun(ctx, run, "ApprovalIdentityCheck", "ApprovalIdentityInvalid", err.Error())
			}
			if err := r.verifyResourceBindingAlive(ctx, run); err != nil {
				var unboundErr *bindingUnboundError
				if errors.As(err, &unboundErr) {
					return r.failPathRun(ctx, run, "ResourceBindingCheck", unboundErr.reason, unboundErr.Error())
				}
				return ctrl.Result{}, err
			}
			if err := r.verifyToolGrantAlive(ctx, run); err != nil {
				var revokedErr *grantRevokedError
				if errors.As(err, &revokedErr) {
					return r.failPathRun(ctx, run, "ApprovalGrantCheck", "ToolGrantRevoked", revokedErr.Error())
				}
				return ctrl.Result{}, err
			}
			run.Status.Phase = v1alpha1.PathRunSucceeded
			run.Status.CurrentStep = "EvidenceSealed"
			if err := r.ensureEvidence(ctx, run); err != nil {
				return ctrl.Result{}, err
			}
			return r.updatePathRunStatus(ctx, run, 0)
		case v1alpha1.ApprovalRejected:
			run.Status.Phase = v1alpha1.PathRunFailed
			run.Status.CurrentStep = "ApprovalRejected"
			if err := r.ensureEvidence(ctx, run); err != nil {
				return ctrl.Result{}, err
			}
			return r.updatePathRunStatus(ctx, run, 0)
		default:
			if err := r.verifyResourceBindingAlive(ctx, run); err != nil {
				var unboundErr *bindingUnboundError
				if errors.As(err, &unboundErr) {
					return r.failPathRun(ctx, run, "ResourceBindingCheck", unboundErr.reason, unboundErr.Error())
				}
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
	}

	if run.Status.Phase == "" || run.Status.Phase == v1alpha1.PathRunPending {
		run.Status.Phase = v1alpha1.PathRunRunning
		run.Status.CurrentStep = "AgentProposal"
		run.Status.WorkflowID = "pathrun-" + string(run.UID)
		if _, err := r.updatePathRunStatus(ctx, run, 0); err != nil {
			return ctrl.Result{}, err
		}
		// Requeue so the next reconcile evaluates the deterministic gate.
		return ctrl.Result{Requeue: true}, nil
	}

	path := resolved.Path
	principal := run.Namespace + "/" + run.Spec.AgentRef.Name
	if resolved.Agent.Spec.ServiceAccount != "" {
		principal = run.Namespace + "/" + resolved.Agent.Spec.ServiceAccount
	}
	resource := run.Spec.TargetRef.Name
	if resolved.Binding.Spec.TargetRef.Name != "" {
		resource = resolved.Binding.Spec.TargetRef.Name
	}
	resourceKind := resolved.Binding.Spec.TargetRef.Kind
	if resourceKind == "" {
		resourceKind = run.Spec.TargetRef.Kind
	}

	risk := string(resolved.EffectiveRisk)
	if risk == "" {
		risk = string(path.Spec.Risk)
	}
	evalAction := cedarpolicy.ActionPropose
	for _, s := range path.Spec.Steps {
		if s.Type == v1alpha1.StepTool {
			evalAction = cedarpolicy.ActionApply
			break
		}
	}
	_, prop, err := r.mockProposalForRun(ctx, run, resolved)
	if err != nil {
		return ctrl.Result{}, err
	}
	propComplete, filesChanged, changedPaths := mockEvalFields(path, prop)
	evalIn := cedarpolicy.Input{
		Principal:        principal,
		Action:           evalAction,
		Resource:         resource,
		ResourceKind:     resourceKind,
		Risk:             risk,
		Environment:      environment,
		ProposalComplete: propComplete,
		FilesChanged:     filesChanged,
		ChangedPaths:     changedPaths,
	}
	var result cedarpolicy.Result
	if resolved.Compiled != nil {
		result, err = cedarpolicy.EvaluateCompiled(resolved.Compiled.Digest, resolved.Compiled.CedarText, evalIn)
	} else {
		result, err = cedarpolicy.Evaluate(evalIn)
	}
	if err != nil {
		return r.failPathRun(ctx, run, "Gate", "GateEvaluationError", err.Error())
	}
	logger.Info("gate evaluated", "pathrun", run.Name, "decision", result.Decision, "reasons", result.Reasons)

	switch result.Decision {
	case cedarpolicy.Allow:
		run.Status.Phase = v1alpha1.PathRunSucceeded
		run.Status.CurrentStep = "EvidenceSealed"
		if err := r.ensureEvidence(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	case cedarpolicy.RequireApproval:
		hasApprovalStep := false
		for _, s := range path.Spec.Steps {
			if s.Type == v1alpha1.StepApproval {
				hasApprovalStep = true
				break
			}
		}
		if !hasApprovalStep {
			return r.failPathRun(ctx, run, "ApprovalRequiredButMissing", "ApprovalStepMissing",
				fmt.Sprintf("goldenPath %q requires approval but declares no Approval step", path.Name))
		}
		in, prop, err := r.mockProposalForRun(ctx, run, resolved)
		if err != nil {
			return ctrl.Result{}, err
		}
		digest := contract.ProposalDigest(in, prop)
		preview := contract.BuildProposalPreview(in, prop)
		previewDigest := contract.PreviewDigest(preview)
		ttl := resolved.ApprovalTTL
		if ttl == 0 {
			ttl = contract.DefaultApprovalTTL
		}
		expiresAt := r.now().Add(ttl).UTC().Format(time.RFC3339)
		approval, err := r.ensureApproval(ctx, run, approvalSpecInput{
			ProposalDigest:  digest,
			ProposalPreview: &preview,
			PreviewDigest:   previewDigest,
			ExpiresAt:       expiresAt,
			AgentSA:         resolved.Agent.Spec.ServiceAccount,
		})
		if err != nil {
			return ctrl.Result{}, err
		}
		run.Status.Phase = v1alpha1.PathRunWaitingApproval
		run.Status.CurrentStep = "Approval"
		run.Status.ApprovalRef = &v1alpha1.ResourceRef{Kind: "Approval", Name: approval.Name, Namespace: approval.Namespace, UID: string(approval.UID)}
	case cedarpolicy.Deny, cedarpolicy.RejectWithFeedback:
		run.Status.Phase = v1alpha1.PathRunFailed
		run.Status.CurrentStep = "Gate"
		if err := r.ensureEvidence(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	}
	return r.updatePathRunStatus(ctx, run, 0)
}

func (r *PathRunReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// mockEvalFields derives Cedar ProposalComplete, FilesChanged, and ChangedPaths
// from GoldenPath mock-proposal annotations while preserving fallback defaults
// (ProposalComplete=true, FilesChanged=1, ChangedPaths=nil) for minimal unit
// test fixtures that declare no mock-proposal-* annotations.
func mockEvalFields(path *v1alpha1.GoldenPath, prop contract.Proposal) (bool, int, []string) {
	var ann map[string]string
	if path != nil {
		ann = path.Annotations
	}
	_, hasTarget := ann[mockProposalTargetAnnotation]
	_, hasFiles := ann[mockProposalFilesAnnotation]
	_, hasContent := ann[mockProposalContentAnnotation]
	_, hasInc := ann[mockProposalIncompleteAttemptsAnnotation]
	if !hasTarget && !hasFiles && !hasContent && !hasInc {
		return true, 1, nil
	}

	complete := true
	if rawInc := strings.TrimSpace(ann[mockProposalIncompleteAttemptsAnnotation]); rawInc != "" {
		if n, err := strconv.Atoi(rawInc); err != nil || n > 0 {
			complete = false
		}
	}
	if hasContent && prop.Content == "" {
		complete = false
	}
	if complete {
		if strings.TrimSpace(prop.Target) == "" || len(prop.Files) == 0 {
			complete = false
		} else if normTarget, err := cedarpolicy.NormalizePath(prop.Target); err != nil {
			complete = false
		} else {
			targetInFiles := false
			for _, f := range prop.Files {
				if nf, nerr := cedarpolicy.NormalizePath(f); nerr == nil && nf == normTarget {
					targetInFiles = true
					break
				}
			}
			if !targetInFiles {
				complete = false
			}
		}
	}

	seenNorm := make(map[string]struct{}, len(prop.Files)+1)
	changedPaths := make([]string, 0, len(prop.Files)+1)
	addPath := func(raw string) {
		if norm, err := cedarpolicy.NormalizePath(raw); err == nil {
			if _, dup := seenNorm[norm]; dup {
				return
			}
			seenNorm[norm] = struct{}{}
			changedPaths = append(changedPaths, norm)
			return
		}
		changedPaths = append(changedPaths, raw)
	}
	for _, f := range prop.Files {
		addPath(f)
	}
	if strings.TrimSpace(prop.Target) != "" {
		addPath(prop.Target)
	}
	return complete, len(changedPaths), changedPaths
}

// mockProposalForPath builds the canonical Input and Proposal for the mock body
// using the exact same GoldenPath annotation defaults as the mock workflow
// activity (Files defaults to [target] when omitted).
func mockProposalForPath(path *v1alpha1.GoldenPath, tool, toolAdapter string) (contract.Input, contract.Proposal) {
	var ann map[string]string
	if path != nil {
		ann = path.Annotations
	}
	target := ann[mockProposalTargetAnnotation]
	files := splitProposalFiles(ann[mockProposalFilesAnnotation])
	if len(files) == 0 && target != "" {
		files = []string{target}
	}
	in := contract.Input{
		Tool:        tool,
		ToolAdapter: toolAdapter,
	}
	p := contract.Proposal{
		Target:  target,
		Files:   files,
		Content: ann[mockProposalContentAnnotation],
		Summary: ann[mockProposalSummaryAnnotation],
	}
	return in, p
}

func (r *PathRunReconciler) mockProposalForRun(ctx context.Context, run *v1alpha1.PathRun, resolved *resolvedRefs) (contract.Input, contract.Proposal, error) {
	adapterName := ""
	if run.Status.ToolAdapterRef != nil {
		adapterName = run.Status.ToolAdapterRef.Name
	}
	if resolved != nil {
		if resolved.Adapter != nil {
			adapterName = resolved.Adapter.Name
		}
		in, p := mockProposalForPath(resolved.Path, resolved.Tool, adapterName)
		return in, p, nil
	}
	var path v1alpha1.GoldenPath
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.GoldenPathRef.Name}, &path); err != nil {
		return contract.Input{}, contract.Proposal{}, err
	}
	tool := ""
	for _, step := range path.Spec.Steps {
		if step.Type == v1alpha1.StepTool {
			tool = step.Ref
			break
		}
	}
	in, p := mockProposalForPath(&path, tool, adapterName)
	return in, p, nil
}

// requestedBy returns the authenticated submitter identity recorded in
// envkernel.io/submitted-by. Missing/empty annotations fail closed unless
// AllowMissingSubmittedByForTests is explicitly enabled for unit tests.
func (r *PathRunReconciler) requestedBy(run *v1alpha1.PathRun, agentSA string) (string, error) {
	if v := strings.TrimSpace(run.Annotations[submittedByAnnotation]); v != "" {
		return v, nil
	}
	if !r.AllowMissingSubmittedByForTests {
		return "", fmt.Errorf("cannot create approval for PathRun %s/%s: required annotation %q is missing or empty",
			run.Namespace, run.Name, submittedByAnnotation)
	}
	sa := strings.TrimSpace(agentSA)
	if sa == "" {
		sa = run.Spec.AgentRef.Name
	}
	return fmt.Sprintf("system:serviceaccount:%s:%s", run.Namespace, sa), nil
}

func (r *PathRunReconciler) lookupAgentServiceAccount(ctx context.Context, run *v1alpha1.PathRun) string {
	var agent v1alpha1.AgentDefinition
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AgentRef.Name}, &agent); err == nil {
		if sa := strings.TrimSpace(agent.Spec.ServiceAccount); sa != "" {
			return sa
		}
	}
	return run.Spec.AgentRef.Name
}

type approvalSpecInput struct {
	ProposalDigest  string
	ProposalPreview *contract.ProposalPreview
	PreviewDigest   string
	ExpiresAt       string
	AgentSA         string
}

func toAPIProposalPreview(p *contract.ProposalPreview) *v1alpha1.ProposalPreview {
	if p == nil {
		return nil
	}
	files := make([]string, len(p.Files))
	copy(files, p.Files)
	return &v1alpha1.ProposalPreview{
		Target:         p.Target,
		Files:          files,
		FilesTotal:     p.FilesTotal,
		Summary:        p.Summary,
		ContentPreview: p.ContentPreview,
		ContentBytes:   p.ContentBytes,
		Truncated:      p.Truncated,
		Redacted:       p.Redacted,
	}
}

func toContractProposalPreview(p *v1alpha1.ProposalPreview) contract.ProposalPreview {
	if p == nil {
		return contract.ProposalPreview{Files: []string{}}
	}
	files := make([]string, len(p.Files))
	copy(files, p.Files)
	return contract.ProposalPreview{
		Target:         p.Target,
		Files:          files,
		FilesTotal:     p.FilesTotal,
		Summary:        p.Summary,
		ContentPreview: p.ContentPreview,
		ContentBytes:   p.ContentBytes,
		Truncated:      p.Truncated,
		Redacted:       p.Redacted,
	}
}

func validateApprovalExpiresAt(raw string, now time.Time) (time.Time, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return time.Time{}, fmt.Errorf("approval expiresAt is missing or contains surrounding whitespace")
	}
	exp, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("approval expiresAt %q is not valid RFC3339: %w", raw, err)
	}
	if exp.After(now.Add(contract.MaxApprovalTTL + approvalExpiresAtSkewAllowance)) {
		return time.Time{}, fmt.Errorf("approval expiresAt %q exceeds max allowed TTL %s", raw, contract.MaxApprovalTTL)
	}
	return exp, nil
}

func validateApprovalDecisionIdentity(requestedBy, decidedBy string) error {
	normBy := contract.NormalizeActor(decidedBy)
	if normBy == "" {
		return &approvalBlockedError{
			step:   "ApprovalIdentityCheck",
			reason: "ApprovalIdentityInvalid",
			err:    errors.New("approval decidedBy is empty"),
		}
	}
	if contract.IsControllerActor(decidedBy) {
		return &approvalBlockedError{
			step:   "ApprovalIdentityCheck",
			reason: "ApprovalControllerImpersonation",
			err:    fmt.Errorf("controller identity %q is forbidden from approving", decidedBy),
		}
	}
	normReq := contract.NormalizeActor(requestedBy)
	if normReq == "" {
		return &approvalBlockedError{
			step:   "ApprovalIdentityCheck",
			reason: "ApprovalIdentityInvalid",
			err:    errors.New("approval requestedBy is empty"),
		}
	}
	if normBy == normReq {
		return &approvalBlockedError{
			step:   "ApprovalIdentityCheck",
			reason: "ApprovalSelfApproval",
			err:    fmt.Errorf("self-approval forbidden: decidedBy=%q requestedBy=%q", decidedBy, requestedBy),
		}
	}
	return nil
}

func (r *PathRunReconciler) ensureApproval(ctx context.Context, run *v1alpha1.PathRun, spec approvalSpecInput) (*v1alpha1.Approval, error) {
	if strings.TrimSpace(spec.ProposalDigest) == "" {
		return nil, fmt.Errorf("cannot create approval for PathRun %s/%s: proposalDigest is empty", run.Namespace, run.Name)
	}
	if spec.ProposalPreview == nil || strings.TrimSpace(spec.PreviewDigest) == "" {
		return nil, fmt.Errorf("cannot create approval for PathRun %s/%s: proposalPreview or previewDigest is empty", run.Namespace, run.Name)
	}
	if got := contract.PreviewDigest(*spec.ProposalPreview); got != spec.PreviewDigest {
		return nil, fmt.Errorf("cannot create approval for PathRun %s/%s: previewDigest %q does not match preview %q",
			run.Namespace, run.Name, spec.PreviewDigest, got)
	}
	if _, err := validateApprovalExpiresAt(spec.ExpiresAt, r.now()); err != nil {
		return nil, fmt.Errorf("cannot create approval for PathRun %s/%s: %w", run.Namespace, run.Name, err)
	}
	reqBy, err := r.requestedBy(run, spec.AgentSA)
	if err != nil {
		return nil, err
	}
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
			PathRunRef:      v1alpha1.ResourceRef{Kind: "PathRun", Name: run.Name, Namespace: run.Namespace, UID: string(run.UID)},
			Step:            "Approval",
			ProposalDigest:  spec.ProposalDigest,
			RequestedBy:     reqBy,
			Decision:        v1alpha1.ApprovalPending,
			ProposalPreview: toAPIProposalPreview(spec.ProposalPreview),
			PreviewDigest:   spec.PreviewDigest,
			ExpiresAt:       spec.ExpiresAt,
		},
	}
	created := true
	if err := r.Create(ctx, approval); err != nil {
		if !kerrors.IsAlreadyExists(err) {
			return nil, err
		}
		created = false
	}
	// Cache may lag right after Create; ignore NotFound only when we just created it.
	if err := r.Get(ctx, types.NamespacedName{Namespace: approval.Namespace, Name: approval.Name}, approval); err != nil {
		if created && kerrors.IsNotFound(err) {
			return approval, nil
		}
		return nil, err
	}
	if approval.Spec.ProposalDigest != spec.ProposalDigest {
		return nil, fmt.Errorf("existing approval %s/%s proposalDigest %q does not match expected %q",
			approval.Namespace, approval.Name, approval.Spec.ProposalDigest, spec.ProposalDigest)
	}
	if approval.Spec.PreviewDigest != spec.PreviewDigest {
		return nil, fmt.Errorf("existing approval %s/%s previewDigest %q does not match expected %q",
			approval.Namespace, approval.Name, approval.Spec.PreviewDigest, spec.PreviewDigest)
	}
	if approval.Spec.ExpiresAt != spec.ExpiresAt {
		return nil, fmt.Errorf("existing approval %s/%s expiresAt %q does not match expected %q",
			approval.Namespace, approval.Name, approval.Spec.ExpiresAt, spec.ExpiresAt)
	}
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
	if err := r.Create(ctx, evidence); err != nil && !kerrors.IsAlreadyExists(err) {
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
