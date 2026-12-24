package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/cedarpolicy"
	"envkernel.io/kernel/pkg/contract"
)

// resolvedRefs is the set of same-Project resources a PathRun depends on,
// resolved and checked by the controller before digest locking and workflow
// start (ADR-0005 C1/C3). Admission CEL cannot look up other objects, so
// reference existence/kind/Project checks live here, not in admission.
type resolvedRefs struct {
	Path    *v1alpha1.GoldenPath
	Agent   *v1alpha1.AgentDefinition
	Binding *v1alpha1.ResourceBinding
	// Adapter and Grant are nil when the GoldenPath declares no Tool step.
	Adapter *v1alpha1.ToolAdapter
	Grant   *v1alpha1.ToolGrant
	// Credential is non-nil when the resolved ToolAdapter declares
	// spec.credential.required=true (ADR-0006).
	Credential *contract.CredentialSpec
	// Tool is the tool name declared by the GoldenPath Tool step.
	Tool string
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
// Project namespace. A missing or cross-Project reference is a
// refLookupError; the caller fails the PathRun with that reason and no
// workflow is started.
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

	resolved := &resolvedRefs{Path: &path, Agent: &agent, Binding: &binding}

	tool, hasToolStep := "", false
	for _, step := range path.Spec.Steps {
		if step.Type == v1alpha1.StepTool {
			hasToolStep = true
			tool = step.Ref
			break
		}
	}
	if !hasToolStep {
		return resolved, nil
	}
	if tool == "" {
		return nil, &refLookupError{step: "ToolAdapterLookup", reason: "ToolStepRefMissing",
			err: fmt.Errorf("goldenPath %q Tool step has no ref naming a registered tool", path.Name)}
	}
	resolved.Tool = tool

	var adapters v1alpha1.ToolAdapterList
	if err := r.List(ctx, &adapters, client.InNamespace(run.Namespace)); err != nil {
		return nil, err
	}
	var matches []*v1alpha1.ToolAdapter
	for i := range adapters.Items {
		a := &adapters.Items[i]
		if a.Name == tool || a.Spec.Tool == tool {
			matches = append(matches, a)
		}
	}
	switch len(matches) {
	case 0:
		return nil, &refLookupError{step: "ToolAdapterLookup", reason: "ToolAdapterNotFound",
			err: fmt.Errorf("no ToolAdapter registered for tool %q in Project namespace %q", tool, run.Namespace)}
	case 1:
		adapter := matches[0]
		if adapter.Spec.Tool == "" || adapter.Spec.TaskQueue == "" {
			return nil, &refLookupError{step: "ToolAdapterLookup", reason: "ToolAdapterInvalid",
				err: fmt.Errorf("toolAdapter %q must declare spec.tool and spec.taskQueue", adapter.Name)}
		}
		resolved.Adapter = adapter
	default:
		return nil, &refLookupError{step: "ToolAdapterLookup", reason: "ToolAdapterAmbiguous",
			err: fmt.Errorf("%d ToolAdapters match tool %q in Project namespace %q", len(matches), tool, run.Namespace)}
	}

	grant, err := r.resolveToolGrant(ctx, run, resolved)
	if err != nil {
		return nil, err
	}
	resolved.Grant = grant

	cred, err := resolveCredentialRequirement(resolved.Adapter)
	if err != nil {
		return nil, err
	}
	resolved.Credential = cred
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
	switch r {
	case v1alpha1.RiskLow:
		return 1, true
	case v1alpha1.RiskMedium:
		return 2, true
	case v1alpha1.RiskHigh:
		return 3, true
	case v1alpha1.RiskCritical:
		return 4, true
	default:
		return 0, false
	}
}

// resolveToolGrant enforces that at least one active ToolGrant in the
// PathRun's Project namespace authorizes the agent to apply the resolved
// tool against the target ResourceBinding within the GoldenPath risk tier.
func (r *PathRunReconciler) resolveToolGrant(ctx context.Context, run *v1alpha1.PathRun, resolved *resolvedRefs) (*v1alpha1.ToolGrant, error) {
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

	pathRank, pathRiskOK := riskRank(resolved.Path.Spec.Risk)
	subjectToolCount := 0
	var expiredReasons []string
	var scopeReasons []string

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

		// 2. spec.tool == resolved Tool step ref
		if g.Spec.Tool != resolved.Tool {
			continue
		}

		subjectToolCount++

		// 3. spec.toolAdapterRef, if set, names the resolved ToolAdapter
		if ref := g.Spec.ToolAdapterRef; ref != nil {
			if (ref.Kind != "" && ref.Kind != "ToolAdapter") ||
				(ref.Namespace != "" && ref.Namespace != run.Namespace) ||
				ref.Name != resolved.Adapter.Name {
				scopeReasons = append(scopeReasons,
					fmt.Sprintf("grant %q toolAdapterRef does not match %q", g.Name, resolved.Adapter.Name))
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

		// 5. spec.actions contains apply
		if !slices.Contains(g.Spec.Actions, "apply") {
			scopeReasons = append(scopeReasons,
				fmt.Sprintf("grant %q actions %v do not include \"apply\"", g.Name, g.Spec.Actions))
			continue
		}

		// 6. spec.maxRisk >= GoldenPath spec.risk (Low<Medium<High<Critical)
		grantRank, grantRiskOK := riskRank(g.Spec.MaxRisk)
		if !pathRiskOK || !grantRiskOK || grantRank < pathRank {
			scopeReasons = append(scopeReasons,
				fmt.Sprintf("grant %q maxRisk %q is below path risk %q", g.Name, g.Spec.MaxRisk, resolved.Path.Spec.Risk))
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

		return g, nil
	}

	if subjectToolCount == 0 {
		return nil, &refLookupError{
			step:   "ToolGrantCheck",
			reason: "ToolGrantMissing",
			err: fmt.Errorf("no ToolGrant for agent %q and tool %q in Project namespace %q",
				run.Spec.AgentRef.Name, resolved.Tool, run.Namespace),
		}
	}
	if len(expiredReasons) > 0 {
		return nil, &refLookupError{
			step:   "ToolGrantCheck",
			reason: "ToolGrantExpired",
			err: fmt.Errorf("no active ToolGrant for agent %q and tool %q: %s",
				run.Spec.AgentRef.Name, resolved.Tool, strings.Join(expiredReasons, "; ")),
		}
	}
	return nil, &refLookupError{
		step:   "ToolGrantCheck",
		reason: "ToolGrantScopeMismatch",
		err: fmt.Errorf("no ToolGrant matching scope for agent %q and tool %q: %s",
			run.Spec.AgentRef.Name, resolved.Tool, strings.Join(scopeReasons, "; ")),
	}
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
// PathRun (ADR-0005 C2). The GoldenPath digest covers the in-cluster spec
// plus prompt/validator annotations, with the self-declared digest fields
// zeroed so a placeholder cannot pin itself. The policy digest covers the
// path's policyRef plus the embedded Cedar baseline source. External Git
// objects behind the references are not fetched or hashed (no Git fetcher
// in the kernel yet); that boundary is disclosed in ADR-0005 and the README.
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

	policyRef := resolved.Path.Spec.PolicyRef
	policyRef.Digest = ""
	policyDigest := canonicalDigest(struct {
		PolicyRef     v1alpha1.GitRef `json:"policyRef"`
		CedarBaseline string          `json:"cedarBaseline"`
	}{PolicyRef: policyRef, CedarBaseline: cedarpolicy.PolicyDigest()})

	locked := v1alpha1.PinnedDefinitions{
		GoldenPathDigest: goldenPathDigest,
		PolicyDigest:     policyDigest,
		AgentGeneration:  resolved.Agent.Generation,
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
	if resolved.Adapter != nil {
		message += fmt.Sprintf(" toolAdapter=%s toolTaskQueue=%s",
			resolved.Adapter.Name, resolved.Adapter.Spec.TaskQueue)
	}
	if resolved.Grant != nil {
		message += fmt.Sprintf(" toolGrant=%s", resolved.Grant.Name)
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
