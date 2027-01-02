package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/workflow"
	"envkernel.io/kernel/pkg/contract"
)

const approvalSignalAnnotation = "envkernel.io/approval-signal-sent"

const evidenceRequeueDelay = 300 * time.Millisecond

type refLookupError struct {
	step   string
	reason string
	err    error
}

func (e *refLookupError) Error() string { return e.err.Error() }
func (e *refLookupError) Unwrap() error { return e.err }

type approvalBlockedError struct {
	step   string
	reason string
	err    error
}

func (e *approvalBlockedError) Error() string { return e.err.Error() }
func (e *approvalBlockedError) Unwrap() error { return e.err }

type temporalDriver struct {
	r *PathRunReconciler
}

// ReconcileRun ensures a durable Temporal workflow exists for the PathRun,
// forwards Approval CRD decisions as signals, and projects workflow state
// back into PathRun status. Temporal owns execution-process truth; status is
// a projection.
func (d *temporalDriver) ReconcileRun(ctx context.Context, run *v1alpha1.PathRun, resolved *resolvedRefs, environment string) (ctrl.Result, error) {
	r := d.r
	workflowID := run.Status.WorkflowID
	if run.Spec.Suspended {
		if workflowID == "" {
			workflowID = fmt.Sprintf("pathrun-%s", run.UID)
			run.Status.WorkflowID = workflowID
		}
		// Never forward Approved when spec.suspended is set; emergency stop wins.
		if err := r.syncEmergencyStopSignal(ctx, run, workflowID); err != nil {
			var blockedErr *approvalBlockedError
			if errors.As(err, &blockedErr) {
				return r.failPathRun(ctx, run, blockedErr.step, blockedErr.reason, blockedErr.Error())
			}
			return ctrl.Result{}, err
		}
		return r.projectWorkflowState(ctx, run, workflowID)
	}
	if workflowID == "" {
		workflowID = fmt.Sprintf("pathrun-%s", run.UID)
		in, err := r.buildWorkflowInput(run, resolved, environment)
		if err != nil {
			var lookupErr *refLookupError
			if errors.As(err, &lookupErr) {
				return r.failPathRun(ctx, run, lookupErr.step, lookupErr.reason, lookupErr.Error())
			}
			return ctrl.Result{}, err
		}
		if err := r.ensureWorkflowStarted(ctx, workflowID, in); err != nil {
			return ctrl.Result{}, err
		}
		run.Status.WorkflowID = workflowID
	}
	if err := r.syncApprovalSignal(ctx, run, workflowID); err != nil {
		var unboundErr *bindingUnboundError
		if errors.As(err, &unboundErr) {
			return r.failPathRun(ctx, run, "ResourceBindingCheck", unboundErr.reason, unboundErr.Error())
		}
		var revokedErr *grantRevokedError
		if errors.As(err, &revokedErr) {
			return r.failPathRun(ctx, run, "ApprovalGrantCheck", "ToolGrantRevoked", revokedErr.Error())
		}
		var blockedErr *approvalBlockedError
		if errors.As(err, &blockedErr) {
			return r.failPathRun(ctx, run, blockedErr.step, blockedErr.reason, blockedErr.Error())
		}
		return ctrl.Result{}, err
	}
	return r.projectWorkflowState(ctx, run, workflowID)
}

// buildWorkflowInput assembles the workflow input from resolved same-Project
// references. Routing (tool + task queue) comes from the GoldenPath Tool
// step and its ToolAdapter registration, locked into status at first
// reconcile; submitter inputs can never choose it (ADR-0005 C1).
func (r *PathRunReconciler) buildWorkflowInput(run *v1alpha1.PathRun, resolved *resolvedRefs, environment string) (contract.Input, error) {
	path, agent, binding := resolved.Path, resolved.Agent, resolved.Binding

	// Agent body selection comes exclusively from platform-managed AgentDefinition.
	provider := "mock"
	if agent.Spec.Provider != "" {
		provider = agent.Spec.Provider
	}
	endpoint := agent.Spec.ModelEndpoint
	model := agent.Spec.Model

	// Extension-point identity: principal from AgentDefinition, resource from
	// ResourceBinding target. Domain-free by design.
	principal := run.Namespace + "/" + run.Spec.AgentRef.Name
	if agent.Spec.ServiceAccount != "" {
		principal = run.Namespace + "/" + agent.Spec.ServiceAccount
	}
	resource := run.Spec.TargetRef.Name
	if binding.Spec.TargetRef.Name != "" {
		resource = binding.Spec.TargetRef.Name
	}
	resourceKind := binding.Spec.TargetRef.Kind
	if resourceKind == "" {
		resourceKind = run.Spec.TargetRef.Kind
	}
	if resourceKind == "" {
		return contract.Input{}, &refLookupError{
			step:   "TargetLookup",
			reason: "ResourceKindMissing",
			err:    fmt.Errorf("resourceBinding %q targetRef.kind is required", binding.Name),
		}
	}

	evidenceDir := r.EvidenceDir

	reqBy, err := r.requestedBy(run, agent.Spec.ServiceAccount)
	if err != nil {
		return contract.Input{}, &refLookupError{
			step:   "IdentityCheck",
			reason: "SubmittedByMissing",
			err:    err,
		}
	}
	approvalTTL := resolved.ApprovalTTL
	if approvalTTL == 0 {
		approvalTTL = contract.DefaultApprovalTTL
	}

	// Defense in depth: only copy keys declared in GoldenPath.spec.allowedInputs
	// that are not platform-managed/adapter-config keys (case-insensitive).
	allowedSet := make(map[string]struct{}, len(path.Spec.AllowedInputs))
	for _, k := range path.Spec.AllowedInputs {
		allowedSet[k] = struct{}{}
	}
	params := make(map[string]string, len(allowedSet))
	for k, v := range run.Spec.Inputs {
		if _, allowed := allowedSet[k]; !allowed {
			continue
		}
		if isScrubbedParamKey(k) {
			continue
		}
		params[k] = v
	}

	// Locked routing wins so a later ToolAdapter edit cannot reroute a
	// running PathRun; fall back to the freshly resolved registration.
	toolTaskQueue := run.Status.ToolTaskQueue
	toolAdapterName := ""
	if run.Status.ToolAdapterRef != nil {
		toolAdapterName = run.Status.ToolAdapterRef.Name
	}
	var toolConfig map[string]string
	compensateDeclared := false
	if resolved.Adapter != nil {
		if toolTaskQueue == "" {
			toolTaskQueue = resolved.Adapter.Spec.TaskQueue
		}
		if toolAdapterName == "" {
			toolAdapterName = resolved.Adapter.Name
		}
		if len(resolved.Adapter.Spec.Config) > 0 {
			toolConfig = make(map[string]string, len(resolved.Adapter.Spec.Config))
			for k, v := range resolved.Adapter.Spec.Config {
				toolConfig[k] = v
			}
		}
		compensateDeclared = resolved.Adapter.Spec.Compensate.Supported
	}
	toolGrantName := ""
	if resolved.Grant != nil {
		toolGrantName = resolved.Grant.Name
	}
	prompt := contract.PromptBundle{
		SystemPrompt: path.Annotations["envkernel.io/prompt-system"],
		UserPrompt:   path.Annotations["envkernel.io/prompt-user"],
		ContextFile:  path.Annotations["envkernel.io/prompt-context-file"],
	}

	validation := contract.ValidationSpec{
		RequiredTarget:     path.Annotations["envkernel.io/validator-target"],
		RequiredSubstrings: splitNonEmptyLines(path.Annotations["envkernel.io/validator-contains"]),
	}

	mockIncompleteAttempts := 0
	if raw := strings.TrimSpace(path.Annotations[mockProposalIncompleteAttemptsAnnotation]); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return contract.Input{}, fmt.Errorf("invalid goldenPath annotation %s %q: %w", mockProposalIncompleteAttemptsAnnotation, raw, err)
		}
		mockIncompleteAttempts = n
	}

	effectiveEnv := environment
	effectiveRisk := string(resolved.EffectiveRisk)
	if effectiveRisk == "" {
		effectiveRisk = string(path.Spec.Risk)
	}
	var compiledPolicy, baselineDigest string
	var policySources *contract.PolicySources
	if resolved.Compiled != nil {
		compiledPolicy = resolved.Compiled.CedarText
		baselineDigest = resolved.Compiled.BaselineDigest
		policySources = resolved.Compiled.Sources
		if resolved.Compiled.EffectiveEnvironment != "" {
			effectiveEnv = resolved.Compiled.EffectiveEnvironment
		}
		if resolved.Compiled.EffectiveRisk != "" {
			effectiveRisk = string(resolved.Compiled.EffectiveRisk)
		}
	}

	var credSpec *contract.CredentialSpec
	if resolved.Credential != nil && resolved.Credential.Required {
		c := *resolved.Credential
		c.Scopes = slices.Clone(resolved.Credential.Scopes)
		credSpec = &c
	}

	readByStep := make(map[string]resolvedReadStep, len(resolved.ReadSteps))
	for _, rs := range resolved.ReadSteps {
		readByStep[rs.StepName] = rs
	}
	steps := make([]contract.StepSpec, 0, len(path.Spec.Steps))
	for _, s := range path.Spec.Steps {
		spec := contract.StepSpec{Name: s.Name, Type: string(s.Type)}
		switch s.Type {
		case v1alpha1.StepReadTool:
			if rs, ok := readByStep[s.Name]; ok && rs.Adapter != nil {
				spec.Ref = rs.Tool
				spec.ToolAdapter = rs.Adapter.Name
				spec.ToolTaskQueue = rs.Adapter.Spec.TaskQueue
				if rs.Grant != nil {
					spec.ToolGrant = rs.Grant.Name
				}
				spec.ToolConfig = cloneStringMap(rs.Adapter.Spec.Config)
			} else {
				spec.Ref = s.Ref
			}
			spec.AllowedInputs = slices.Clone(path.Spec.AllowedInputs)
		case v1alpha1.StepTool:
			spec.Ref = resolved.Tool
			if spec.Ref == "" {
				spec.Ref = s.Ref
			}
			spec.ToolAdapter = toolAdapterName
			spec.ToolTaskQueue = toolTaskQueue
			spec.ToolGrant = toolGrantName
			spec.ToolConfig = cloneStringMap(toolConfig)
		}
		steps = append(steps, spec)
	}

	in := contract.Input{
		PathRunID:                 string(run.UID),
		EvidenceDir:               evidenceDir,
		Environment:               effectiveEnv,
		Risk:                      effectiveRisk,
		AgentProvider:             provider,
		ModelEndpoint:             endpoint,
		Model:                     model,
		Principal:                 principal,
		Resource:                  resource,
		ResourceKind:              resourceKind,
		Tool:                      resolved.Tool,
		ToolAdapter:               toolAdapterName,
		ToolTaskQueue:             toolTaskQueue,
		ToolGrant:                 toolGrantName,
		ToolConfig:                toolConfig,
		CompensateDeclared:        compensateDeclared,
		Credential:                credSpec,
		CompiledPolicy:            compiledPolicy,
		BaselinePolicyDigest:      baselineDigest,
		PolicySources:             policySources,
		Steps:                     steps,
		RequestedBy:               reqBy,
		ApprovalTTL:               approvalTTL,
		Params:                    params,
		Prompt:                    prompt,
		Validation:                validation,
		ProposalTarget:            path.Annotations[mockProposalTargetAnnotation],
		ProposalFiles:             splitProposalFiles(path.Annotations[mockProposalFilesAnnotation]),
		ProposalContent:           path.Annotations[mockProposalContentAnnotation],
		ProposalSummary:           path.Annotations[mockProposalSummaryAnnotation],
		MockIncompleteAttempts:    mockIncompleteAttempts,
		ProposalIncompleteSummary: path.Annotations[mockProposalIncompleteSummaryAnnotation],
	}
	if run.Status.Pinned != nil {
		in.LockedGoldenPathDigest = run.Status.Pinned.GoldenPathDigest
		in.LockedPolicyDigest = run.Status.Pinned.PolicyDigest
		if in.BaselinePolicyDigest == "" {
			in.BaselinePolicyDigest = run.Status.Pinned.BaselinePolicyDigest
		}
	} else if resolved.Compiled != nil {
		in.LockedPolicyDigest = resolved.Compiled.Digest
	}
	return in, nil
}

func (r *PathRunReconciler) ensureWorkflowStarted(ctx context.Context, workflowID string, in contract.Input) error {
	_, err := r.Temporal.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        workflowID,
		TaskQueue: contract.TaskQueue,
		// Reconcile is level-triggered: never start a second execution for
		// the same PathRun, even after the first completes.
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, workflow.PathRunWorkflow, in)
	if err != nil {
		var already *serviceerror.WorkflowExecutionAlreadyStarted
		if !errors.As(err, &already) {
			return fmt.Errorf("start workflow %s: %w", workflowID, err)
		}
	}
	return nil
}

func isTemporalNotFound(err error) bool {
	if err == nil {
		return false
	}
	var notFound *serviceerror.NotFound
	return errors.As(err, &notFound)
}

func signEmergencyStop(workflowID, pathRunID string, sig *contract.EmergencyStop) error {
	key := os.Getenv(contract.ApprovalHMACKeyEnv)
	tag, err := contract.SignEmergencyStopSignal(key, contract.VerifyStopSignatureRequest{
		WorkflowID:  workflowID,
		PathRunID:   pathRunID,
		RequestedBy: sig.RequestedBy,
		Reason:      sig.Reason,
	})
	if err != nil {
		return fmt.Errorf("sign emergency stop signal (fail-closed): %w", err)
	}
	sig.Signature = tag
	return nil
}

func (r *PathRunReconciler) syncEmergencyStopSignal(ctx context.Context, run *v1alpha1.PathRun, workflowID string) error {
	logger := log.FromContext(ctx)
	by, reason, metaErr := parseEmergencyStopAnnotations(run)
	if metaErr != nil {
		setCondition(run, v1alpha1.Condition{
			Type:    "EmergencyStopRejected",
			Status:  "True",
			Reason:  "InvalidEmergencyStopMetadata",
			Message: metaErr.Error(),
		})
		// Never forge a human emergency-stop actor. When waiting on Approval,
		// abort deterministically via controller Approval=false if key is available.
		if run.Status.ApprovalRef != nil {
			var approval v1alpha1.Approval
			if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.ApprovalRef.Name}, &approval); err == nil {
				abortSig := contract.Approval{
					Approved:       false,
					By:             contract.ControllerActor,
					Reason:         "InvalidEmergencyStopMetadata: " + metaErr.Error(),
					ProposalDigest: approval.Spec.ProposalDigest,
					PreviewDigest:  approval.Spec.PreviewDigest,
					ExpiresAt:      approval.Spec.ExpiresAt,
				}
				if err := signApproval(workflowID, string(run.UID), &abortSig); err == nil {
					_ = r.Temporal.SignalWorkflow(ctx, workflowID, "", contract.ApprovalSignal, abortSig)
				}
			}
			return &approvalBlockedError{
				step:   "EmergencyStopCheck",
				reason: "InvalidEmergencyStopMetadata",
				err:    metaErr,
			}
		}
		return nil
	}
	if hasConditionTrue(run, emergencyStopSentCondition) {
		return nil
	}
	stopSig := contract.EmergencyStop{
		RequestedBy: by,
		Reason:      reason,
	}
	if err := signEmergencyStop(workflowID, string(run.UID), &stopSig); err != nil {
		return err
	}
	if err := r.Temporal.SignalWorkflow(ctx, workflowID, "", contract.EmergencyStopSignal, stopSig); err != nil {
		if isTemporalNotFound(err) {
			logger.Info("emergency stop target workflow already closed or not found; projecting state", "workflowID", workflowID)
			return nil
		}
		return fmt.Errorf("signal emergency stop for %s: %w", workflowID, err)
	}
	setCondition(run, v1alpha1.Condition{
		Type:    emergencyStopSentCondition,
		Status:  "True",
		Reason:  "SignalForwarded",
		Message: "by=" + by,
	})
	logger.Info("emergency stop signal forwarded", "workflowID", workflowID, "requestedBy", by)
	return nil
}

func (r *PathRunReconciler) abortApprovalForUnboundBinding(
	ctx context.Context,
	workflowID string,
	run *v1alpha1.PathRun,
	approval *v1alpha1.Approval,
	unboundErr *bindingUnboundError,
) error {
	logger := log.FromContext(ctx)
	abortSig := contract.Approval{
		Approved:       false,
		By:             contract.ControllerActor,
		Reason:         unboundErr.reason + ": " + unboundErr.Error(),
		ProposalDigest: approval.Spec.ProposalDigest,
		PreviewDigest:  approval.Spec.PreviewDigest,
		ExpiresAt:      approval.Spec.ExpiresAt,
	}
	if err := signApproval(workflowID, string(run.UID), &abortSig); err != nil {
		return err
	}
	if sigErr := r.Temporal.SignalWorkflow(ctx, workflowID, "", contract.ApprovalSignal, abortSig); sigErr != nil && !isTemporalNotFound(sigErr) {
		logger.Error(sigErr, "best-effort abort signal failed after ResourceBinding unbind/stale", "workflowID", workflowID)
	}
	if approval.Annotations == nil {
		approval.Annotations = map[string]string{}
	}
	approval.Annotations[approvalSignalAnnotation] = "Unbound"
	if updErr := r.Update(ctx, approval); updErr != nil && !kerrors.IsConflict(updErr) {
		logger.Error(updErr, "best-effort approval annotation update failed after ResourceBinding unbind/stale", "workflowID", workflowID)
	}
	logger.Info("approval blocked: target ResourceBinding unbound or stale", "workflowID", workflowID, "reason", unboundErr.Error())
	return unboundErr
}

func signApproval(workflowID, pathRunID string, sig *contract.Approval) error {
	key := os.Getenv(contract.ApprovalHMACKeyEnv)
	tag, err := contract.SignApprovalSignal(key, contract.VerifySignatureRequest{
		WorkflowID:     workflowID,
		PathRunID:      pathRunID,
		Approved:       sig.Approved,
		By:             sig.By,
		ProposalDigest: sig.ProposalDigest,
		PreviewDigest:  sig.PreviewDigest,
		ExpiresAt:      sig.ExpiresAt,
	})
	if err != nil {
		return fmt.Errorf("sign approval signal (fail-closed): %w", err)
	}
	sig.Signature = tag
	return nil
}

func (r *PathRunReconciler) syncApprovalSignal(ctx context.Context, run *v1alpha1.PathRun, workflowID string) error {
	if run.Status.ApprovalRef == nil {
		return nil
	}
	logger := log.FromContext(ctx)
	var approval v1alpha1.Approval
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.ApprovalRef.Name}, &approval); err != nil {
		if kerrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	decision := string(approval.Spec.Decision)
	sent := approval.Annotations[approvalSignalAnnotation]
	if sent == "Approved" || sent == "Rejected" || sent == "Revoked" || sent == "Expired" || sent == "Unbound" ||
		(decision != "" && decision != string(v1alpha1.ApprovalPending) && sent == decision) {
		return nil
	}
	if approval.Spec.Decision == v1alpha1.ApprovalPending {
		if err := r.verifyResourceBindingAlive(ctx, run); err != nil {
			var unboundErr *bindingUnboundError
			if errors.As(err, &unboundErr) {
				return r.abortApprovalForUnboundBinding(ctx, workflowID, run, &approval, unboundErr)
			}
			return err
		}
		return nil
	}
	if approval.Spec.Decision != v1alpha1.ApprovalApproved && approval.Spec.Decision != v1alpha1.ApprovalRejected {
		return nil
	}

	now := r.now()
	exp, err := validateApprovalExpiresAt(approval.Spec.ExpiresAt, now)
	if err != nil {
		return &approvalBlockedError{step: "ApprovalTTLCheck", reason: "ApprovalExpiresAtInvalid", err: err}
	}
	if !exp.After(now) {
		abortSig := contract.Approval{
			Approved:       false,
			By:             contract.ControllerActor,
			Reason:         fmt.Sprintf("ApprovalExpired: expired at %s", approval.Spec.ExpiresAt),
			ProposalDigest: approval.Spec.ProposalDigest,
			PreviewDigest:  approval.Spec.PreviewDigest,
			ExpiresAt:      approval.Spec.ExpiresAt,
		}
		if err := signApproval(workflowID, string(run.UID), &abortSig); err != nil {
			return err
		}
		if sigErr := r.Temporal.SignalWorkflow(ctx, workflowID, "", contract.ApprovalSignal, abortSig); sigErr != nil {
			logger.Error(sigErr, "best-effort abort signal failed after approval expiry", "workflowID", workflowID)
		}
		if approval.Annotations == nil {
			approval.Annotations = map[string]string{}
		}
		approval.Annotations[approvalSignalAnnotation] = "Expired"
		if updErr := r.Update(ctx, &approval); updErr != nil && !kerrors.IsConflict(updErr) {
			logger.Error(updErr, "best-effort approval annotation update failed after expiry", "workflowID", workflowID)
		}
		logger.Info("approval blocked: expired", "workflowID", workflowID, "expiresAt", approval.Spec.ExpiresAt)
		return &approvalBlockedError{
			step:   "ApprovalTTLCheck",
			reason: "ApprovalExpired",
			err:    fmt.Errorf("approval expired at %s", approval.Spec.ExpiresAt),
		}
	}

	if approval.Spec.ProposalPreview == nil || strings.TrimSpace(approval.Spec.PreviewDigest) == "" {
		return &approvalBlockedError{
			step:   "ApprovalPreviewCheck",
			reason: "ApprovalPreviewMismatch",
			err:    errors.New("approval missing proposalPreview or previewDigest"),
		}
	}
	if computed := contract.PreviewDigest(toContractProposalPreview(approval.Spec.ProposalPreview)); computed != approval.Spec.PreviewDigest {
		return &approvalBlockedError{
			step:   "ApprovalPreviewCheck",
			reason: "ApprovalPreviewMismatch",
			err:    fmt.Errorf("approval previewDigest %q does not match preview %q", approval.Spec.PreviewDigest, computed),
		}
	}

	if approval.Spec.Decision == v1alpha1.ApprovalApproved {
		if err := validateApprovalDecisionIdentity(approval.Spec.RequestedBy, approval.Spec.DecidedBy); err != nil {
			return err
		}
		if err := r.verifyResourceBindingAlive(ctx, run); err != nil {
			var unboundErr *bindingUnboundError
			if errors.As(err, &unboundErr) {
				return r.abortApprovalForUnboundBinding(ctx, workflowID, run, &approval, unboundErr)
			}
			return err
		}
		if err := r.verifyToolGrantAlive(ctx, run); err != nil {
			var revokedErr *grantRevokedError
			if errors.As(err, &revokedErr) {
				abortSig := contract.Approval{
					Approved:       false,
					By:             contract.ControllerActor,
					Reason:         "ToolGrantRevoked: " + revokedErr.Error(),
					ProposalDigest: approval.Spec.ProposalDigest,
					PreviewDigest:  approval.Spec.PreviewDigest,
					ExpiresAt:      approval.Spec.ExpiresAt,
				}
				if err := signApproval(workflowID, string(run.UID), &abortSig); err != nil {
					return err
				}
				if sigErr := r.Temporal.SignalWorkflow(ctx, workflowID, "", contract.ApprovalSignal, abortSig); sigErr != nil {
					logger.Error(sigErr, "best-effort abort signal failed after ToolGrant revocation", "workflowID", workflowID)
				}
				if approval.Annotations == nil {
					approval.Annotations = map[string]string{}
				}
				approval.Annotations[approvalSignalAnnotation] = "Revoked"
				if updErr := r.Update(ctx, &approval); updErr != nil && !kerrors.IsConflict(updErr) {
					logger.Error(updErr, "best-effort approval annotation update failed after ToolGrant revocation", "workflowID", workflowID)
				}
				logger.Info("approval blocked: pinned ToolGrant revoked or expired", "workflowID", workflowID, "reason", revokedErr.Error())
				return revokedErr
			}
			return err
		}
	}
	sig := contract.Approval{
		Approved:       approval.Spec.Decision == v1alpha1.ApprovalApproved,
		By:             approval.Spec.DecidedBy,
		Reason:         approval.Spec.Reason,
		ProposalDigest: approval.Spec.ProposalDigest,
		PreviewDigest:  approval.Spec.PreviewDigest,
		ExpiresAt:      approval.Spec.ExpiresAt,
	}
	if err := signApproval(workflowID, string(run.UID), &sig); err != nil {
		return err
	}
	if err := r.Temporal.SignalWorkflow(ctx, workflowID, "", contract.ApprovalSignal, sig); err != nil {
		return fmt.Errorf("signal approval for %s: %w", workflowID, err)
	}
	if approval.Annotations == nil {
		approval.Annotations = map[string]string{}
	}
	approval.Annotations[approvalSignalAnnotation] = decision
	if err := r.Update(ctx, &approval); err != nil && !kerrors.IsConflict(err) {
		return err
	}
	logger.Info("approval signal forwarded", "workflowID", workflowID, "decision", decision)
	return nil
}

func (r *PathRunReconciler) projectWorkflowState(ctx context.Context, run *v1alpha1.PathRun, workflowID string) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	desc, err := r.Temporal.DescribeWorkflowExecution(ctx, workflowID, "")
	if err != nil {
		if run.Spec.Suspended && isTemporalNotFound(err) {
			by, reason, metaErr := parseEmergencyStopAnnotations(run)
			if metaErr != nil {
				return r.failPathRun(ctx, run, "EmergencyStopCheck", "InvalidEmergencyStopMetadata", metaErr.Error())
			}
			msg := fmt.Sprintf("emergency stop requested by %s (workflow %s not found): %s", by, workflowID, reason)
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
		logger.Error(err, "describe workflow failed", "workflowID", workflowID)
		return ctrl.Result{}, fmt.Errorf("describe workflow %s: %w", workflowID, err)
	}
	status := desc.GetWorkflowExecutionInfo().GetStatus()
	switch status {
	case enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING:
		return r.projectRunningState(ctx, run, workflowID)
	case enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED, enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED:
		return r.projectCancelledState(ctx, run, status)
	default:
		return r.projectTerminalState(ctx, run, workflowID)
	}
}

func (r *PathRunReconciler) projectCancelledState(ctx context.Context, run *v1alpha1.PathRun, status enumspb.WorkflowExecutionStatus) (ctrl.Result, error) {
	reason := "WorkflowCancelled"
	message := fmt.Sprintf("workflow reached %s", status.String())
	run.Status.Phase = v1alpha1.PathRunCancelled
	run.Status.CurrentStep = "Cancelled"
	setCondition(run, v1alpha1.Condition{
		Type:    "Ready",
		Status:  "False",
		Reason:  reason,
		Message: message,
	})
	if err := r.ensureEvidence(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.recordEvidenceCondition(ctx, run, reason, message); err != nil {
		return ctrl.Result{}, err
	}
	return r.updatePathRunStatus(ctx, run, 0)
}

func (r *PathRunReconciler) projectTerminalState(ctx context.Context, run *v1alpha1.PathRun, workflowID string) (ctrl.Result, error) {
	var out contract.Output
	if err := r.Temporal.GetWorkflow(ctx, workflowID, "").Get(ctx, &out); err != nil {
		return r.failPathRun(ctx, run, "WorkflowFailed", "WorkflowError", err.Error())
	}
	switch out.Phase {
	case "Succeeded":
		run.Status.Phase = v1alpha1.PathRunSucceeded
		run.Status.CurrentStep = "EvidenceSealed"
		if run.Spec.Suspended {
			setCondition(run, v1alpha1.Condition{
				Type:    "EmergencyStopLate",
				Status:  "True",
				Reason:  "WorkflowAlreadyCompleted",
				Message: "workflow completed with Succeeded before emergency stop took effect",
			})
		}
	case "Cancelled":
		step := out.CancelStep
		if step == "" {
			step = "EmergencyStopped"
		}
		run.Status.Phase = v1alpha1.PathRunCancelled
		run.Status.CurrentStep = step
		msg := "workflow cancelled by emergency stop"
		if out.EmergencyStop != nil {
			msg = fmt.Sprintf("emergency stop by %s at %s (compensation=%s): %s",
				out.EmergencyStop.RequestedBy, out.EmergencyStop.StoppedAtStep,
				out.EmergencyStop.CompensationStatus, out.EmergencyStop.Reason)
		}
		setCondition(run, v1alpha1.Condition{
			Type:    "Ready",
			Status:  "False",
			Reason:  step,
			Message: msg,
		})
	case "Denied", "Failed":
		// Project the workflow's real terminal step/reason; only a Gate-step
		// denial keeps the historical GateDenied label demo scripts assert.
		run.Status.Phase = v1alpha1.PathRunFailed
		step := out.TerminalStep
		if step == "" {
			step = out.CancelStep
		}
		if step == "" || (out.Phase == "Denied" && step == "Gate") {
			if out.Phase == "Denied" {
				step = "GateDenied"
			} else if step == "" {
				step = "Failed"
			}
		}
		run.Status.CurrentStep = step
		msg := out.TerminalReason
		if msg == "" {
			msg = fmt.Sprintf("workflow completed with %s at %s", out.Phase, step)
		}
		if len(msg) > 512 {
			msg = msg[:512]
		}
		setCondition(run, v1alpha1.Condition{
			Type:    "Ready",
			Status:  "False",
			Reason:  step,
			Message: msg,
		})
		if run.Spec.Suspended {
			setCondition(run, v1alpha1.Condition{
				Type:    "EmergencyStopLate",
				Status:  "True",
				Reason:  "WorkflowAlreadyCompleted",
				Message: fmt.Sprintf("workflow completed with %s before emergency stop took effect", out.Phase),
			})
		}
	default:
		run.Status.Phase = v1alpha1.PathRunFailed
		run.Status.CurrentStep = "Failed"
		if run.Spec.Suspended {
			setCondition(run, v1alpha1.Condition{
				Type:    "EmergencyStopLate",
				Status:  "True",
				Reason:  "WorkflowAlreadyCompleted",
				Message: fmt.Sprintf("workflow completed with %s before emergency stop took effect", out.Phase),
			})
		}
	}
	if err := r.ensureEvidence(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	sealed, err := r.sealEvidence(ctx, run, out.Evidence, out.Digest)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !sealed {
		// EvidenceBundle creation has not yet appeared in cache; requeue
		// without sleeping and finalize PathRun status on the next reconcile.
		return ctrl.Result{RequeueAfter: evidenceRequeueDelay}, nil
	}
	return r.updatePathRunStatus(ctx, run, 0)
}

func (r *PathRunReconciler) projectRunningState(ctx context.Context, run *v1alpha1.PathRun, workflowID string) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	resp, err := r.Temporal.QueryWorkflow(ctx, workflowID, "", contract.StatusQuery)
	if err != nil {
		// Log explicitly and preserve existing status (e.g. WaitingApproval
		// while the worker is temporarily unavailable).
		logger.Error(err, "query workflow failed; preserving current status", "workflowID", workflowID)
	} else {
		var st contract.State
		if err := resp.Get(&st); err != nil {
			logger.Error(err, "decode workflow state failed; preserving current status", "workflowID", workflowID)
		} else if st.Phase != "" {
			switch st.Phase {
			case "WaitingApproval":
				if run.Spec.Suspended {
					run.Status.Phase = v1alpha1.PathRunWaitingApproval
					run.Status.CurrentStep = "Approval"
					break
				}
				if strings.TrimSpace(st.ProposalDigest) == "" {
					logger.Info("workflow waiting approval with empty proposalDigest; refusing to create Approval (fail-closed)", "workflowID", workflowID, "pathrun", run.Name)
					run.Status.Phase = v1alpha1.PathRunWaitingApproval
					run.Status.CurrentStep = "Approval"
					break
				}
				if st.ProposalPreview == nil || strings.TrimSpace(st.PreviewDigest) == "" ||
					contract.PreviewDigest(*st.ProposalPreview) != st.PreviewDigest {
					logger.Info("workflow waiting approval with missing or mismatched proposalPreview/previewDigest; refusing to create Approval (fail-closed)", "workflowID", workflowID, "pathrun", run.Name)
					run.Status.Phase = v1alpha1.PathRunWaitingApproval
					run.Status.CurrentStep = "Approval"
					break
				}
				if _, err := validateApprovalExpiresAt(st.ApprovalExpiresAt, r.now()); err != nil {
					logger.Info("workflow waiting approval with invalid approvalExpiresAt; refusing to create Approval (fail-closed)", "workflowID", workflowID, "pathrun", run.Name, "error", err)
					run.Status.Phase = v1alpha1.PathRunWaitingApproval
					run.Status.CurrentStep = "Approval"
					break
				}
				agentSA := ""
				if strings.TrimSpace(run.Annotations[submittedByAnnotation]) == "" && r.AllowMissingSubmittedByForTests {
					agentSA = r.lookupAgentServiceAccount(ctx, run)
				}
				approval, err := r.ensureApproval(ctx, run, approvalSpecInput{
					ProposalDigest:  st.ProposalDigest,
					ProposalPreview: st.ProposalPreview,
					PreviewDigest:   st.PreviewDigest,
					ExpiresAt:       st.ApprovalExpiresAt,
					AgentSA:         agentSA,
				})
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
	return r.updatePathRunStatus(ctx, run, 2*time.Second)
}

// sealEvidence attempts to seal the EvidenceBundle without blocking the
// reconcile goroutine. It returns (false, nil) when the bundle is not yet
// visible in the cache or hits a conflict so the caller requeues via
// RequeueAfter instead of sleeping.
func (r *PathRunReconciler) sealEvidence(ctx context.Context, run *v1alpha1.PathRun, uri, digest string) (bool, error) {
	if run.Status.EvidenceRef == nil {
		return true, nil
	}
	var ev v1alpha1.EvidenceBundle
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.EvidenceRef.Name}, &ev); err != nil {
		if kerrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	ev.Status.Sealed = true
	ev.Status.URI = uri
	ev.Status.Digest = digest
	ev.Status.Conditions = []v1alpha1.Condition{{Type: "Sealed", Status: "True", Reason: "WorkflowCompleted"}}
	if err := r.Status().Update(ctx, &ev); err != nil {
		if kerrors.IsConflict(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func splitNonEmptyLines(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func splitProposalFiles(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == ',' }) {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
