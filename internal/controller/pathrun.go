package controller

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/cedarpolicy"
)

var ErrImmutableSpec = errors.New("PathRun spec is immutable after creation")

// platformReservedInputKeys is the single source of truth for keys managed by
// the control plane (AgentDefinition, GoldenPath annotations, ToolAdapter,
// ToolGrant, CredentialBroker, compiled policy, and controller config).
// config/admission/pathrun-policy.yaml must mirror this list.
var platformReservedInputKeys = []string{
	"agentProvider",
	"modelEndpoint",
	"model",
	"promptSystem",
	"promptUser",
	"promptContextFile",
	"validatorTarget",
	"validatorContains",
	"evidenceDir",
	"tool",
	"toolTaskQueue",
	"toolGrant",
	"credentialBroker",
	"credentialRef",
	"credentialScopes",
	"credentialMaxTTL",
	"credentialSecret",
	"brokerRef",
	"compiledPolicy",
	"lockedPolicyDigest",
	"baselinePolicyDigest",
	"policySources",
	"contextContent",
	"targetDir",
	"proposalTarget",
	"proposalFiles",
	"proposalContent",
	"proposalSummary",
	"proposalIncompleteSummary",
	"mockIncompleteAttempts",
}

var platformReservedInputKeySet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(platformReservedInputKeys))
	for _, k := range platformReservedInputKeys {
		m[k] = struct{}{}
	}
	return m
}()

func isPlatformReservedInputKey(k string) bool {
	_, ok := platformReservedInputKeySet[k]
	return ok
}

// isScrubbedParamKey covers both hard-rejected platform keys and adapter
// configuration keys (verifyThreshold, verify.*, metrics.*) stripped from
// contract.Input.Params as defense in depth.
func isScrubbedParamKey(k string) bool {
	return isPlatformReservedInputKey(k) ||
		k == "verifyThreshold" ||
		strings.HasPrefix(k, "verify.") ||
		strings.HasPrefix(k, "metrics.")
}

func ValidatePathRunSpec(spec v1alpha1.PathRunSpec) error {
	if spec.GoldenPathRef.Name == "" {
		return errors.New("goldenPathRef.name is required")
	}
	if spec.AgentRef.Name == "" {
		return errors.New("agentRef.name is required")
	}
	if spec.TargetRef.Name == "" {
		return errors.New("targetRef.name is required")
	}
	if spec.DedupeKey == "" {
		return errors.New("dedupeKey is required")
	}
	// Reject platform-managed keys by presence regardless of value so
	// submitters cannot override routing, agent body, prompt, validator,
	// evidence location, credential, or policy settings.
	for _, k := range platformReservedInputKeys {
		if _, exists := spec.Inputs[k]; exists {
			return fmt.Errorf("inputs.%s is platform-managed and cannot be set in PathRun.spec.inputs", k)
		}
	}
	// spec.pinned is deprecated and ignored (ADR-0005 C2): digests are
	// computed and locked by the controller into status.pinned, so a
	// submitter is never required — or trusted — to supply them.
	return nil
}

func ValidatePathRunUpdate(oldSpec, newSpec v1alpha1.PathRunSpec) error {
	// Suspend is the only mutable spec field. Input correction creates a
	// new PathRun that supersedes the old one.
	oldSpec.Suspended = newSpec.Suspended
	if !reflect.DeepEqual(oldSpec, newSpec) {
		return ErrImmutableSpec
	}
	return nil
}

// ReconcileMock advances a PathRun through the in-memory semantic skeleton
// using the unified Cedar gate evaluator. Temporal replaces this progression
// in the cluster runtime; the phase and gate contracts stay identical.
func ReconcileMock(spec v1alpha1.PathRunSpec, status v1alpha1.PathRunStatus, risk v1alpha1.RiskLevel, environment string) (v1alpha1.PathRunStatus, cedarpolicy.Result, error) {
	if err := ValidatePathRunSpec(spec); err != nil {
		return status, cedarpolicy.Result{}, err
	}
	if status.Phase.Terminal() {
		return status, cedarpolicy.Result{}, fmt.Errorf("PathRun is terminal: %s", status.Phase)
	}
	if spec.Suspended {
		if status.WorkflowID == "" {
			status.Phase = v1alpha1.PathRunPending
			status.CurrentStep = "Suspended"
			return status, cedarpolicy.Result{}, nil
		}
		// Option A: spec.suspended only pauses a PathRun before execution starts.
		// Once started, ignore suspended and continue normal progression.
	}
	if status.Phase == "" || status.Phase == v1alpha1.PathRunPending {
		status.Phase = v1alpha1.PathRunRunning
		status.CurrentStep = "AgentProposal"
		status.WorkflowID = "pathrun-mock"
		return status, cedarpolicy.Result{}, nil
	}

	result, err := cedarpolicy.Evaluate(cedarpolicy.Input{
		Principal:        "mock/" + spec.AgentRef.Name,
		Resource:         spec.TargetRef.Name,
		ResourceKind:     spec.TargetRef.Kind,
		Risk:             string(risk),
		Environment:      environment,
		ProposalComplete: true,
		FilesChanged:     1,
	})
	if err != nil {
		return status, cedarpolicy.Result{}, err
	}
	switch result.Decision {
	case cedarpolicy.Allow:
		status.Phase = v1alpha1.PathRunSucceeded
		status.CurrentStep = "EvidenceSealed"
	case cedarpolicy.RequireApproval:
		status.Phase = v1alpha1.PathRunWaitingApproval
		status.CurrentStep = "Approval"
	case cedarpolicy.Deny, cedarpolicy.RejectWithFeedback:
		status.Phase = v1alpha1.PathRunFailed
		status.CurrentStep = "Gate"
	}
	return status, result, nil
}
