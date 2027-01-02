package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/cedarpolicy"
	"envkernel.io/kernel/internal/policycompiler"
	"envkernel.io/kernel/pkg/contract"
)

// namespaceMeta captures Project (Namespace) labels used by policy compilation.
type namespaceMeta struct {
	Environment  string
	RiskLabel    string
	ProjectLabel string
}

// resolvedRefs is the set of same-Project resources a PathRun depends on,
// resolved and checked by the controller before digest locking and workflow
// start (ADR-0005 C1/C3, ADR-0007). Admission CEL cannot look up other objects,
// so reference existence/kind/Project checks and policy compilation live here.
type resolvedRefs struct {
	Path          *v1alpha1.GoldenPath
	Agent         *v1alpha1.AgentDefinition
	Binding       *v1alpha1.ResourceBinding
	NamespaceMeta namespaceMeta
	EffectiveRisk v1alpha1.RiskLevel
	// Adapter and Grant are nil when the GoldenPath declares no Tool step.
	Adapter *v1alpha1.ToolAdapter
	Grant   *v1alpha1.ToolGrant
	// ReadSteps holds resolved ReadTool adapters and read-scoped grants in
	// exact GoldenPath step order.
	ReadSteps []resolvedReadStep
	// Credential is non-nil when the resolved ToolAdapter declares
	// spec.credential.required=true (ADR-0006).
	Credential *contract.CredentialSpec
	// Compiled holds the flattened Cedar policy output and provenance (ADR-0007).
	Compiled *policycompiler.CompiledPolicy
	// Tool is the tool name resolved from Adapter.Spec.Tool (or Tool step ref).
	Tool string
	// ApprovalTTL is resolved from platform GoldenPath annotation (default 24h).
	ApprovalTTL time.Duration
}

// grantRevokedError signals that a pinned ToolGrant disappeared, drifted out
// of scope, or expired before an Approved signal was forwarded.
type grantRevokedError struct {
	err error
}

func (e *grantRevokedError) Error() string { return e.err.Error() }
func (e *grantRevokedError) Unwrap() error { return e.err }

// bindingUnboundError signals that the target ResourceBinding disappeared,
// became unbound, or drifted to a stale observedGeneration while a PathRun is
// waiting for approval.
type bindingUnboundError struct {
	reason string
	err    error
}

func (e *bindingUnboundError) Error() string { return e.err.Error() }
func (e *bindingUnboundError) Unwrap() error { return e.err }

// validateResourceBindingStatus enforces ResourceBinding.status.bound for
// Bound, SharedProvider, and ExternalUnowned forms (NativeOwned is exempt) and
// enforces status.observedGeneration == metadata.generation whenever
// status.observedGeneration > 0 (preserving 0-valued compatibility with frozen
// extensions that do not project observedGeneration).
func validateResourceBindingStatus(binding *v1alpha1.ResourceBinding) error {
	switch binding.Spec.Form {
	case v1alpha1.OwnershipNativeOwned:
		if binding.Status.ObservedGeneration > 0 && binding.Generation > 0 &&
			binding.Status.ObservedGeneration != binding.Generation {
			return &refLookupError{
				step:   "ResourceBindingCheck",
				reason: "ResourceBindingStale",
				err: fmt.Errorf("resourceBinding %q status.observedGeneration %d != metadata.generation %d",
					binding.Name, binding.Status.ObservedGeneration, binding.Generation),
			}
		}
		return nil
	case v1alpha1.OwnershipBound, v1alpha1.OwnershipSharedProvider, v1alpha1.OwnershipExternalUnowned:
		if !binding.Status.Bound {
			return &refLookupError{
				step:   "ResourceBindingCheck",
				reason: "ResourceBindingNotBound",
				err:    fmt.Errorf("resourceBinding %q (form=%s) status.bound is false", binding.Name, binding.Spec.Form),
			}
		}
		if binding.Status.ObservedGeneration > 0 && binding.Generation > 0 &&
			binding.Status.ObservedGeneration != binding.Generation {
			return &refLookupError{
				step:   "ResourceBindingCheck",
				reason: "ResourceBindingStale",
				err: fmt.Errorf("resourceBinding %q status.observedGeneration %d != metadata.generation %d",
					binding.Name, binding.Status.ObservedGeneration, binding.Generation),
			}
		}
		return nil
	default:
		return &refLookupError{
			step:   "PolicyCompile",
			reason: policycompiler.ReasonCompileFailed,
			err:    fmt.Errorf("invalid or missing ResourceBinding.spec.form %q", binding.Spec.Form),
		}
	}
}

// verifyResourceBindingAlive re-checks that the target ResourceBinding still
// exists, remains bound (for non-NativeOwned forms), and is not generation-stale
// while a PathRun is in WaitingApproval or before forwarding Approved.
func (r *PathRunReconciler) verifyResourceBindingAlive(ctx context.Context, run *v1alpha1.PathRun) error {
	var binding v1alpha1.ResourceBinding
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.TargetRef.Name}, &binding); err != nil {
		if kerrors.IsNotFound(err) {
			return &bindingUnboundError{
				reason: "ResourceBindingUnbound",
				err:    fmt.Errorf("target ResourceBinding %q no longer exists", run.Spec.TargetRef.Name),
			}
		}
		return err
	}
	if err := validateResourceBindingStatus(&binding); err != nil {
		var lookupErr *refLookupError
		if errors.As(err, &lookupErr) {
			reason := lookupErr.reason
			if reason == "ResourceBindingNotBound" || reason == policycompiler.ReasonCompileFailed {
				reason = "ResourceBindingUnbound"
			}
			return &bindingUnboundError{reason: reason, err: lookupErr.err}
		}
		return err
	}
	return nil
}

func (r *PathRunReconciler) readNamespaceMeta(ctx context.Context, namespace string) (namespaceMeta, error) {
	meta := namespaceMeta{Environment: "prod"}
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: namespace}, &ns); err != nil {
		if kerrors.IsNotFound(err) {
			return meta, nil
		}
		return meta, err
	}
	if v := ns.Labels["envkernel.io/environment"]; v != "" {
		meta.Environment = v
	}
	meta.RiskLabel = ns.Labels["envkernel.io/risk"]
	meta.ProjectLabel = ns.Labels["envkernel.io/project"]
	return meta, nil
}

func checkRef(run *v1alpha1.PathRun, field string, ref v1alpha1.ResourceRef, wantKind string) error {
	if ref.Kind != "" && ref.Kind != wantKind {
		return &refLookupError{
			step:   "ReferenceCheck",
			reason: "InvalidReferenceKind",
			err:    fmt.Errorf("%s.kind is %q, want %q", field, ref.Kind, wantKind),
		}
	}
	if ref.Namespace != "" && ref.Namespace != run.Namespace {
		return &refLookupError{
			step:   "ReferenceCheck",
			reason: "CrossProjectReference",
			err: fmt.Errorf("%s %s/%s is outside Project namespace %q; references must be same-Project",
				field, ref.Namespace, ref.Name, run.Namespace),
		}
	}
	return nil
}

// resolveRefs checks that goldenPathRef/agentRef/targetRef and the
// ToolAdapter named by the GoldenPath Tool step exist in the PathRun's own
// Project namespace, enforces ToolGrant uniqueness and scope, validates
// CredentialRequirement, and compiles the flattened Cedar policy (ADR-0005,
// ADR-0006, ADR-0007).
func (r *PathRunReconciler) resolveRefs(ctx context.Context, run *v1alpha1.PathRun) (*resolvedRefs, error) {
	for _, c := range []struct {
		field string
		ref   v1alpha1.ResourceRef
		kind  string
	}{
		{"goldenPathRef", run.Spec.GoldenPathRef, "GoldenPath"},
		{"agentRef", run.Spec.AgentRef, "AgentDefinition"},
		{"targetRef", run.Spec.TargetRef, "ResourceBinding"},
	} {
		if err := checkRef(run, c.field, c.ref, c.kind); err != nil {
			return nil, err
		}
	}

	var path v1alpha1.GoldenPath
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.GoldenPathRef.Name}, &path); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, &refLookupError{step: "GoldenPathLookup", reason: "GoldenPathNotFound",
				err: fmt.Errorf("goldenPathRef %q not found in Project namespace %q", run.Spec.GoldenPathRef.Name, run.Namespace)}
		}
		return nil, err
	}
	var agent v1alpha1.AgentDefinition
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AgentRef.Name}, &agent); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, &refLookupError{step: "AgentLookup", reason: "AgentDefinitionNotFound",
				err: fmt.Errorf("agentRef %q not found in Project namespace %q", run.Spec.AgentRef.Name, run.Namespace)}
		}
		return nil, err
	}
	var binding v1alpha1.ResourceBinding
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.TargetRef.Name}, &binding); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, &refLookupError{step: "TargetLookup", reason: "ResourceBindingNotFound",
				err: fmt.Errorf("targetRef %q not found in Project namespace %q", run.Spec.TargetRef.Name, run.Namespace)}
		}
		return nil, err
	}
	if binding.Spec.TargetRef.Kind == "" && run.Spec.TargetRef.Kind == "" {
		return nil, &refLookupError{step: "TargetLookup", reason: "ResourceKindMissing",
			err: fmt.Errorf("resourceBinding %q targetRef.kind is required", binding.Name)}
	}
	if err := validateResourceBindingStatus(&binding); err != nil {
		return nil, err
	}
	nsMeta, err := r.readNamespaceMeta(ctx, run.Namespace)
	if err != nil {
		return nil, err
	}

	parsed, err := validateGoldenPathSteps(path.Name, path.Spec.Steps)
	if err != nil {
		return nil, err
	}
	if err := ValidateGoldenPathAllowedInputs(path.Spec.AllowedInputs); err != nil {
		return nil, err
	}
	if err := ValidatePathRunInputs(run.Spec.Inputs, path.Spec.AllowedInputs); err != nil {
		return nil, err
	}
	approvalTTL, err := parseApprovalTTLAnnotation(path.Annotations)
	if err != nil {
		return nil, err
	}

	resolved := &resolvedRefs{
		Path:          &path,
		Agent:         &agent,
		Binding:       &binding,
		NamespaceMeta: nsMeta,
		ApprovalTTL:   approvalTTL,
	}

	hasToolStep := parsed.ToolStep != nil
	if len(parsed.ReadSteps) > 0 || hasToolStep {
		var adapters v1alpha1.ToolAdapterList
		if err := r.List(ctx, &adapters, client.InNamespace(run.Namespace)); err != nil {
			return nil, err
		}
		for _, rs := range parsed.ReadSteps {
			adapter, err := lookupToolAdapter(adapters.Items, run.Namespace, rs.Ref)
			if err != nil {
				return nil, err
			}
			if err := validateReadToolAdapter(adapter); err != nil {
				return nil, err
			}
			resolved.ReadSteps = append(resolved.ReadSteps, resolvedReadStep{
				StepName: rs.Name,
				Tool:     adapter.Spec.Tool,
				Adapter:  adapter,
			})
		}
		if hasToolStep {
			adapter, err := lookupToolAdapter(adapters.Items, run.Namespace, parsed.ToolStep.Ref)
			if err != nil {
				return nil, err
			}
			if err := validateToolAdapterCapabilities(adapter, parsed); err != nil {
				return nil, err
			}
			resolved.Adapter = adapter
			resolved.Tool = adapter.Spec.Tool
		}
	}

	effectiveRisk, err := policycompiler.EffectiveRisk(nsMeta.RiskLabel, resolved.Binding, resolved.Path, resolved.Adapter)
	if err != nil {
		var ce *policycompiler.CompileError
		if errors.As(err, &ce) {
			return nil, &refLookupError{step: "PolicyCompile", reason: ce.Reason, err: ce}
		}
		return nil, &refLookupError{step: "PolicyCompile", reason: policycompiler.ReasonCompileFailed, err: err}
	}
	resolved.EffectiveRisk = effectiveRisk

	for i := range resolved.ReadSteps {
		rs := &resolved.ReadSteps[i]
		readRisk := resolved.EffectiveRisk
		if rs.Adapter.Spec.Risk != "" {
			if ar, ok := riskRank(rs.Adapter.Spec.Risk); ok {
				if rr, rok := riskRank(readRisk); !rok || ar > rr {
					readRisk = rs.Adapter.Spec.Risk
				}
			}
		}
		grant, err := r.resolveToolGrantForAction(ctx, run, readRisk, rs.Adapter, "read")
		if err != nil {
			return nil, err
		}
		rs.Grant = grant
	}

	if hasToolStep {
		grant, err := r.resolveToolGrantForAction(ctx, run, resolved.EffectiveRisk, resolved.Adapter, "apply")
		if err != nil {
			return nil, err
		}
		resolved.Grant = grant

		cred, err := resolveCredentialRequirement(resolved.Adapter)
		if err != nil {
			return nil, err
		}
		resolved.Credential = cred
	}

	readGrants := make([]*v1alpha1.ToolGrant, 0, len(resolved.ReadSteps))
	for _, rs := range resolved.ReadSteps {
		if rs.Grant != nil {
			readGrants = append(readGrants, rs.Grant)
		}
	}

	compiled, err := policycompiler.Compile(policycompiler.CompileInput{
		Namespace:       run.Namespace,
		ProjectLabel:    nsMeta.ProjectLabel,
		Environment:     nsMeta.Environment,
		NamespaceRisk:   nsMeta.RiskLabel,
		GoldenPath:      resolved.Path,
		Agent:           resolved.Agent,
		ResourceBinding: resolved.Binding,
		ResourceKind:    run.Spec.TargetRef.Kind,
		ReadOnly:        !hasToolStep,
		ToolAdapter:     resolved.Adapter,
		ToolGrant:       resolved.Grant,
		ReadToolGrants:  readGrants,
	})
	if err != nil {
		var ce *policycompiler.CompileError
		if errors.As(err, &ce) {
			return nil, &refLookupError{step: "PolicyCompile", reason: ce.Reason, err: ce}
		}
		return nil, &refLookupError{step: "PolicyCompile", reason: policycompiler.ReasonCompileFailed, err: err}
	}
	if resolved.Grant != nil && compiled.Sources != nil && compiled.Sources.ToolGrant != nil &&
		compiled.Sources.ToolGrant.Conditions != nil && len(compiled.Sources.ToolGrant.Conditions.Environments) > 0 {
		envs := compiled.Sources.ToolGrant.Conditions.Environments
		if !slices.Contains(envs, compiled.EffectiveEnvironment) {
			return nil, &refLookupError{
				step:   "PolicyCompile",
				reason: policycompiler.ReasonGrantEnvironmentDenied,
				err: fmt.Errorf("toolGrant %q conditions.environments %v do not permit effective environment %q",
					resolved.Grant.Name, envs, compiled.EffectiveEnvironment),
			}
		}
	}
	resolved.Compiled = &compiled
	return resolved, nil
}

// resolveCredentialRequirement validates the optional CredentialBroker
// requirement declared on a platform-managed ToolAdapter (ADR-0006).
// Runs after ToolGrant enforcement so unauthorized requests fail at
// ToolGrantCheck first.
func resolveCredentialRequirement(adapter *v1alpha1.ToolAdapter) (*contract.CredentialSpec, error) {
	if adapter == nil || adapter.Spec.Credential == nil || !adapter.Spec.Credential.Required {
		return nil, nil
	}
	req := adapter.Spec.Credential
	if strings.TrimSpace(req.BrokerRef) == "" {
		return nil, &refLookupError{
			step:   "CredentialConfigCheck",
			reason: "CredentialBrokerNotConfigured",
			err:    fmt.Errorf("toolAdapter %q requires credentials but spec.credential.brokerRef is empty", adapter.Name),
		}
	}
	if strings.TrimSpace(req.MaxTTL) == "" {
		return nil, &refLookupError{
			step:   "CredentialConfigCheck",
			reason: "CredentialSpecInvalid",
			err:    fmt.Errorf("toolAdapter %q requires credentials but spec.credential.maxTTL is empty", adapter.Name),
		}
	}
	maxTTL, err := time.ParseDuration(strings.TrimSpace(req.MaxTTL))
	if err != nil {
		return nil, &refLookupError{
			step:   "CredentialConfigCheck",
			reason: "CredentialSpecInvalid",
			err:    fmt.Errorf("toolAdapter %q spec.credential.maxTTL %q is invalid: %w", adapter.Name, req.MaxTTL, err),
		}
	}
	spec := &contract.CredentialSpec{
		Required:  true,
		BrokerRef: strings.TrimSpace(req.BrokerRef),
		Scopes:    slices.Clone(req.Scopes),
		MaxTTL:    maxTTL,
		Purpose:   strings.TrimSpace(req.Purpose),
	}
	if err := spec.Validate(); err != nil {
		return nil, &refLookupError{
			step:   "CredentialConfigCheck",
			reason: "CredentialSpecInvalid",
			err:    fmt.Errorf("toolAdapter %q credential requirement invalid: %w", adapter.Name, err),
		}
	}
	return spec, nil
}

func riskRank(r v1alpha1.RiskLevel) (int, bool) {
	return policycompiler.RiskRank(r)
}

// resolveToolGrantForAction enforces that EXACTLY ONE active ToolGrant in the
// PathRun's Project namespace authorizes the agent to invoke requiredAction
// ("read" for ReadTool, "apply" for Tool) on adapter.Spec.Tool against the
// target ResourceBinding within targetRisk.
// Multiple matching active grants fail closed with ToolGrantAmbiguous (ADR-0007).
func (r *PathRunReconciler) resolveToolGrantForAction(ctx context.Context, run *v1alpha1.PathRun, targetRisk v1alpha1.RiskLevel, adapter *v1alpha1.ToolAdapter, requiredAction string) (*v1alpha1.ToolGrant, error) {
	var grants v1alpha1.ToolGrantList
	if err := r.List(ctx, &grants, client.InNamespace(run.Namespace)); err != nil {
		return nil, err
	}
	sort.Slice(grants.Items, func(i, j int) bool {
		return grants.Items[i].Name < grants.Items[j].Name
	})

	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}

	toolName := adapter.Spec.Tool
	targetRank, targetRiskOK := riskRank(targetRisk)
	subjectToolCount := 0
	var expiredReasons []string
	var scopeReasons []string
	var matches []*v1alpha1.ToolGrant

	for i := range grants.Items {
		g := &grants.Items[i]

		// 1. spec.subjectRef.name == run.spec.agentRef.name (kind, if set, AgentDefinition)
		if g.Spec.SubjectRef.Name != run.Spec.AgentRef.Name {
			continue
		}
		if g.Spec.SubjectRef.Kind != "" && g.Spec.SubjectRef.Kind != "AgentDefinition" {
			continue
		}
		if g.Spec.SubjectRef.Namespace != "" && g.Spec.SubjectRef.Namespace != run.Namespace {
			continue
		}

		// 2. spec.tool == resolved adapter.Spec.Tool (never adapter.Name)
		if g.Spec.Tool != toolName {
			continue
		}

		subjectToolCount++

		// 3. spec.toolAdapterRef, if set, names the resolved ToolAdapter
		if ref := g.Spec.ToolAdapterRef; ref != nil {
			if (ref.Kind != "" && ref.Kind != "ToolAdapter") ||
				(ref.Namespace != "" && ref.Namespace != run.Namespace) ||
				ref.Name != adapter.Name {
				scopeReasons = append(scopeReasons,
					fmt.Sprintf("grant %q toolAdapterRef does not match %q", g.Name, adapter.Name))
				continue
			}
		}

		// 4. spec.targetRef.name == run.spec.targetRef.name (the ResourceBinding)
		if (g.Spec.TargetRef.Kind != "" && g.Spec.TargetRef.Kind != "ResourceBinding") ||
			(g.Spec.TargetRef.Namespace != "" && g.Spec.TargetRef.Namespace != run.Namespace) ||
			g.Spec.TargetRef.Name != run.Spec.TargetRef.Name {
			scopeReasons = append(scopeReasons,
				fmt.Sprintf("grant %q targetRef %q does not match ResourceBinding %q", g.Name, g.Spec.TargetRef.Name, run.Spec.TargetRef.Name))
			continue
		}

		// 5. spec.actions contains requiredAction
		if !slices.Contains(g.Spec.Actions, requiredAction) {
			scopeReasons = append(scopeReasons,
				fmt.Sprintf("grant %q actions %v do not include %q", g.Name, g.Spec.Actions, requiredAction))
			continue
		}

		// 6. spec.maxRisk >= targetRisk (Low<Medium<High<Critical)
		grantRank, grantRiskOK := riskRank(g.Spec.MaxRisk)
		if !targetRiskOK || !grantRiskOK || grantRank < targetRank {
			scopeReasons = append(scopeReasons,
				fmt.Sprintf("grant %q maxRisk %q is below effective risk %q", g.Name, g.Spec.MaxRisk, targetRisk))
			continue
		}

		// 7. spec.expiresAt, if set, parses RFC3339 and is in the future;
		// unparseable = invalid grant (fail closed, never silently ignore).
		if g.Spec.ExpiresAt != "" {
			exp, err := time.Parse(time.RFC3339, g.Spec.ExpiresAt)
			if err != nil {
				expiredReasons = append(expiredReasons,
					fmt.Sprintf("grant %q has invalid RFC3339 expiresAt %q: %v", g.Name, g.Spec.ExpiresAt, err))
				continue
			}
			if !exp.After(now) {
				expiredReasons = append(expiredReasons,
					fmt.Sprintf("grant %q expired at %s", g.Name, g.Spec.ExpiresAt))
				continue
			}
		}

		matches = append(matches, g)
	}

	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		names := make([]string, 0, len(matches))
		for _, m := range matches {
			names = append(names, m.Name)
		}
		return nil, &refLookupError{
			step:   "ToolGrantCheck",
			reason: "ToolGrantAmbiguous",
			err: fmt.Errorf("%d active ToolGrants match agent %q and tool %q for target %q: %s",
				len(matches), run.Spec.AgentRef.Name, toolName, run.Spec.TargetRef.Name, strings.Join(names, ", ")),
		}
	}

	if subjectToolCount == 0 {
		return nil, &refLookupError{
			step:   "ToolGrantCheck",
			reason: "ToolGrantMissing",
			err: fmt.Errorf("no ToolGrant for agent %q and tool %q in Project namespace %q",
				run.Spec.AgentRef.Name, toolName, run.Namespace),
		}
	}
	if len(expiredReasons) > 0 {
		return nil, &refLookupError{
			step:   "ToolGrantCheck",
			reason: "ToolGrantExpired",
			err: fmt.Errorf("no active ToolGrant for agent %q and tool %q: %s",
				run.Spec.AgentRef.Name, toolName, strings.Join(expiredReasons, "; ")),
		}
	}
	return nil, &refLookupError{
		step:   "ToolGrantCheck",
		reason: "ToolGrantScopeMismatch",
		err: fmt.Errorf("no ToolGrant matching scope for agent %q and tool %q: %s",
			run.Spec.AgentRef.Name, toolName, strings.Join(scopeReasons, "; ")),
	}
}

// verifyToolGrantAlive re-checks that the pinned ToolGrant still exists,
// matches scope/risk, and has not expired before an Approved signal is
// forwarded (ADR-0007). Executor stays tokenless; the controller owns this check.
func (r *PathRunReconciler) verifyToolGrantAlive(ctx context.Context, run *v1alpha1.PathRun) error {
	if run.Status.Pinned == nil || run.Status.Pinned.ToolGrantName == "" {
		return nil
	}
	grantName := run.Status.Pinned.ToolGrantName
	var g v1alpha1.ToolGrant
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: grantName}, &g); err != nil {
		if kerrors.IsNotFound(err) {
			return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q no longer exists", grantName)}
		}
		return err
	}
	if g.Spec.SubjectRef.Name != run.Spec.AgentRef.Name ||
		(g.Spec.SubjectRef.Kind != "" && g.Spec.SubjectRef.Kind != "AgentDefinition") ||
		(g.Spec.SubjectRef.Namespace != "" && g.Spec.SubjectRef.Namespace != run.Namespace) {
		return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q subjectRef no longer matches agent %q", grantName, run.Spec.AgentRef.Name)}
	}
	if g.Spec.TargetRef.Name != run.Spec.TargetRef.Name ||
		(g.Spec.TargetRef.Kind != "" && g.Spec.TargetRef.Kind != "ResourceBinding") ||
		(g.Spec.TargetRef.Namespace != "" && g.Spec.TargetRef.Namespace != run.Namespace) {
		return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q targetRef no longer matches %q", grantName, run.Spec.TargetRef.Name)}
	}
	if run.Status.ToolAdapterRef != nil && g.Spec.ToolAdapterRef != nil {
		if g.Spec.ToolAdapterRef.Name != run.Status.ToolAdapterRef.Name ||
			(g.Spec.ToolAdapterRef.Kind != "" && g.Spec.ToolAdapterRef.Kind != "ToolAdapter") ||
			(g.Spec.ToolAdapterRef.Namespace != "" && g.Spec.ToolAdapterRef.Namespace != run.Namespace) {
			return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q toolAdapterRef no longer matches %q", grantName, run.Status.ToolAdapterRef.Name)}
		}
	}
	if !slices.Contains(g.Spec.Actions, "apply") {
		return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q no longer permits action \"apply\"", grantName)}
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	if g.Spec.ExpiresAt != "" {
		exp, err := time.Parse(time.RFC3339, g.Spec.ExpiresAt)
		if err != nil {
			return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q has invalid expiresAt %q: %v", grantName, g.Spec.ExpiresAt, err)}
		}
		if !exp.After(now) {
			return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q expired at %s", grantName, g.Spec.ExpiresAt)}
		}
	}
	grantRank, grantRiskOK := riskRank(g.Spec.MaxRisk)
	if !grantRiskOK {
		return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q has invalid maxRisk %q", grantName, g.Spec.MaxRisk)}
	}

	// Re-check against current effective environment and risk when referenced objects are present.
	nsMeta, err := r.readNamespaceMeta(ctx, run.Namespace)
	if err != nil {
		return err
	}
	effEnv := strings.TrimSpace(nsMeta.Environment)
	if effEnv == "" {
		effEnv = "prod"
	}
	if g.Spec.Conditions != nil && len(g.Spec.Conditions.Environments) > 0 {
		matchedEnv := false
		for _, rawEnv := range g.Spec.Conditions.Environments {
			if strings.TrimSpace(rawEnv) == effEnv {
				matchedEnv = true
				break
			}
		}
		if !matchedEnv {
			return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q conditions.environments %v no longer permit effective environment %q",
				grantName, g.Spec.Conditions.Environments, effEnv)}
		}
	}
	var path v1alpha1.GoldenPath
	var pathPtr *v1alpha1.GoldenPath
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.GoldenPathRef.Name}, &path); err == nil {
		pathPtr = &path
	} else if !kerrors.IsNotFound(err) {
		return err
	}
	var binding v1alpha1.ResourceBinding
	var bindingPtr *v1alpha1.ResourceBinding
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.TargetRef.Name}, &binding); err == nil {
		bindingPtr = &binding
	} else if !kerrors.IsNotFound(err) {
		return err
	}
	var adapter v1alpha1.ToolAdapter
	var adapterPtr *v1alpha1.ToolAdapter
	if run.Status.ToolAdapterRef != nil {
		if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Status.ToolAdapterRef.Name}, &adapter); err == nil {
			adapterPtr = &adapter
		} else if !kerrors.IsNotFound(err) {
			return err
		}
	}
	if nsMeta.RiskLabel != "" || pathPtr != nil || bindingPtr != nil || adapterPtr != nil {
		effRisk, err := policycompiler.EffectiveRisk(nsMeta.RiskLabel, bindingPtr, pathPtr, adapterPtr)
		if err != nil {
			return &grantRevokedError{err: fmt.Errorf("unable to re-evaluate effective risk for pinned ToolGrant %q: %v", grantName, err)}
		}
		effRank, _ := riskRank(effRisk)
		if grantRank < effRank {
			return &grantRevokedError{err: fmt.Errorf("pinned ToolGrant %q maxRisk %q is below current effectiveRisk %q", grantName, g.Spec.MaxRisk, effRisk)}
		}
	}
	return nil
}

func parseApprovalTTLAnnotation(ann map[string]string) (time.Duration, error) {
	raw := strings.TrimSpace(ann[approvalTTLAnnotation])
	if raw == "" {
		return contract.DefaultApprovalTTL, nil
	}
	ttl, err := time.ParseDuration(raw)
	if err != nil {
		return 0, &refLookupError{
			step:   "ApprovalConfigCheck",
			reason: "ApprovalTTLInvalid",
			err:    fmt.Errorf("goldenPath annotation %s %q is not a valid duration: %w", approvalTTLAnnotation, raw, err),
		}
	}
	if ttl < contract.MinApprovalTTL || ttl > contract.MaxApprovalTTL {
		return 0, &refLookupError{
			step:   "ApprovalConfigCheck",
			reason: "ApprovalTTLInvalid",
			err:    fmt.Errorf("goldenPath annotation %s %s out of allowed range [%s, %s]", approvalTTLAnnotation, ttl, contract.MinApprovalTTL, contract.MaxApprovalTTL),
		}
	}
	return ttl, nil
}

func canonicalDigest(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		// All inputs are plain structs/maps; marshal cannot fail in practice.
		panic(fmt.Sprintf("canonicalDigest marshal: %v", err))
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// computeLockedDigests derives the digests the control plane locks for a
// PathRun (ADR-0005 C2, ADR-0007). When a compiled policy is attached,
// PolicyDigest is the SHA-256 of the flattened Cedar output and
// BaselinePolicyDigest records the embedded baseline SHA-256.
func computeLockedDigests(resolved *resolvedRefs) v1alpha1.PinnedDefinitions {
	spec := resolved.Path.Spec
	spec.Definition.Digest = ""
	spec.PolicyRef.Digest = ""
	annotations := map[string]string{}
	for k, v := range resolved.Path.Annotations {
		annotations[k] = v
	}
	goldenPathDigest := canonicalDigest(struct {
		Spec        v1alpha1.GoldenPathSpec `json:"spec"`
		Annotations map[string]string       `json:"annotations,omitempty"`
	}{Spec: spec, Annotations: annotations})

	var policyDigest, baselineDigest string
	if resolved.Compiled != nil {
		policyDigest = resolved.Compiled.Digest
		baselineDigest = resolved.Compiled.BaselineDigest
	} else {
		policyRef := resolved.Path.Spec.PolicyRef
		policyRef.Digest = ""
		baselineDigest = cedarpolicy.PolicyDigest()
		policyDigest = canonicalDigest(struct {
			PolicyRef     v1alpha1.GitRef `json:"policyRef"`
			CedarBaseline string          `json:"cedarBaseline"`
		}{PolicyRef: policyRef, CedarBaseline: baselineDigest})
	}

	locked := v1alpha1.PinnedDefinitions{
		GoldenPathDigest:     goldenPathDigest,
		PolicyDigest:         policyDigest,
		BaselinePolicyDigest: baselineDigest,
		AgentGeneration:      resolved.Agent.Generation,
	}
	if resolved.Grant != nil {
		locked.ToolGrantName = resolved.Grant.Name
		locked.ToolGrantGeneration = resolved.Grant.Generation
	}
	for _, rs := range resolved.ReadSteps {
		if rs.Grant != nil {
			locked.ReadToolGrants = append(locked.ReadToolGrants,
				fmt.Sprintf("%s:%s@%d", rs.StepName, rs.Grant.Name, rs.Grant.Generation))
		}
	}
	for _, ref := range resolved.Agent.Spec.SkillRefs {
		if ref.Digest != "" {
			locked.SkillDigests = append(locked.SkillDigests, ref.Digest)
		}
	}
	if resolved.Agent.Spec.PromptRef != nil {
		locked.PromptDigest = resolved.Agent.Spec.PromptRef.Digest
	}
	return locked
}

// lockDigests writes status.pinned and the resolved ToolAdapter routing
// exactly once. It reports whether it changed the run (caller persists and
// requeues before starting any workflow). A submitter-supplied spec.pinned
// is never trusted: disagreement is recorded in the DigestLocked condition.
func lockDigests(run *v1alpha1.PathRun, resolved *resolvedRefs) bool {
	if run.Status.Pinned != nil {
		return false
	}
	locked := computeLockedDigests(resolved)
	run.Status.Pinned = &locked
	if resolved.Adapter != nil {
		run.Status.ToolAdapterRef = &v1alpha1.ResourceRef{
			Kind: "ToolAdapter", Name: resolved.Adapter.Name,
			Namespace: resolved.Adapter.Namespace, UID: string(resolved.Adapter.UID),
		}
		run.Status.ToolTaskQueue = resolved.Adapter.Spec.TaskQueue
	}
	message := fmt.Sprintf("control plane locked goldenPathDigest=%s policyDigest=%s",
		locked.GoldenPathDigest, locked.PolicyDigest)
	if locked.BaselinePolicyDigest != "" {
		message += fmt.Sprintf(" baselinePolicyDigest=%s", locked.BaselinePolicyDigest)
	}
	if resolved.Adapter != nil {
		message += fmt.Sprintf(" toolAdapter=%s toolTaskQueue=%s",
			resolved.Adapter.Name, resolved.Adapter.Spec.TaskQueue)
	}
	if resolved.Grant != nil {
		message += fmt.Sprintf(" toolGrant=%s", resolved.Grant.Name)
	}
	if len(locked.ReadToolGrants) > 0 {
		message += fmt.Sprintf(" readToolGrants=%s", strings.Join(locked.ReadToolGrants, ","))
	}
	if resolved.Credential != nil && resolved.Credential.Required {
		message += fmt.Sprintf(" credentialBroker=%s", resolved.Credential.BrokerRef)
	}
	if run.Spec.Pinned != nil &&
		(run.Spec.Pinned.GoldenPathDigest != locked.GoldenPathDigest ||
			run.Spec.Pinned.PolicyDigest != locked.PolicyDigest) {
		message += fmt.Sprintf("; submitter spec.pinned (goldenPathDigest=%q policyDigest=%q) ignored, not trusted",
			run.Spec.Pinned.GoldenPathDigest, run.Spec.Pinned.PolicyDigest)
	}
	setCondition(run, v1alpha1.Condition{
		Type: "DigestLocked", Status: "True",
		Reason: "ControlPlaneLocked", Message: message,
	})
	return true
}

func setCondition(run *v1alpha1.PathRun, cond v1alpha1.Condition) {
	for i := range run.Status.Conditions {
		if run.Status.Conditions[i].Type == cond.Type {
			run.Status.Conditions[i] = cond
			return
		}
	}
	run.Status.Conditions = append(run.Status.Conditions, cond)
}

func hasConditionTrue(run *v1alpha1.PathRun, condType string) bool {
	for i := range run.Status.Conditions {
		if run.Status.Conditions[i].Type == condType && run.Status.Conditions[i].Status == "True" {
			return true
		}
	}
	return false
}
