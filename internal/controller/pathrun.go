package controller

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/cedarpolicy"
)

const (
	maxPathRunInputKeys        = 16
	minPathRunInputValueBytes  = 1
	maxPathRunInputValueBytes  = 1024
	maxPathRunInputsTotalBytes = 8192
)

var inputKeyPattern = regexp.MustCompile(`^[a-z][a-zA-Z0-9_-]{0,63}$`)

var ErrImmutableSpec = errors.New("PathRun spec is immutable after creation")

// platformReservedInputKeys is the single source of truth for keys managed by
// the control plane (AgentDefinition, GoldenPath annotations, ToolAdapter,
// ToolGrant, CredentialBroker, compiled policy, and controller config).
// config/admission/pathrun-policy.yaml must mirror this list (lowercased).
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
	"approvalTTL",
	"approvalExpiresAt",
	"requestedBy",
	"previewDigest",
}

var platformReservedInputKeySet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(platformReservedInputKeys))
	for _, k := range platformReservedInputKeys {
		m[strings.ToLower(k)] = struct{}{}
	}
	return m
}()

func isPlatformReservedInputKey(k string) bool {
	_, ok := platformReservedInputKeySet[strings.ToLower(k)]
	return ok
}

// isScrubbedParamKey covers both hard-rejected platform keys and adapter
// configuration keys (verifyThreshold, verify.*, metrics.*) stripped from
// contract.Input.Params as defense in depth, compared case-insensitively.
func isScrubbedParamKey(k string) bool {
	lk := strings.ToLower(k)
	if _, ok := platformReservedInputKeySet[lk]; ok {
		return true
	}
	return lk == "verifythreshold" ||
		strings.HasPrefix(lk, "verify.") ||
		strings.HasPrefix(lk, "metrics.")
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// ValidateGoldenPathAllowedInputs verifies that a GoldenPath's declared
// allowedInputs list contains only valid, unique (case-insensitive),
// non-reserved input keys.
func ValidateGoldenPathAllowedInputs(allowedInputs []string) error {
	if len(allowedInputs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(allowedInputs))
	for _, k := range allowedInputs {
		if isScrubbedParamKey(k) {
			return &refLookupError{
				step:   "InputValidation",
				reason: "AllowedInputsInvalid",
				err:    fmt.Errorf("goldenPath allowedInputs entry %q is platform-reserved", k),
			}
		}
		if !inputKeyPattern.MatchString(k) {
			return &refLookupError{
				step:   "InputValidation",
				reason: "AllowedInputsInvalid",
				err:    fmt.Errorf("goldenPath allowedInputs entry %q has invalid key format (must match %s)", k, inputKeyPattern.String()),
			}
		}
		lk := strings.ToLower(k)
		if _, dup := seen[lk]; dup {
			return &refLookupError{
				step:   "InputValidation",
				reason: "AllowedInputsInvalid",
				err:    fmt.Errorf("goldenPath allowedInputs contains duplicate key %q", k),
			}
		}
		seen[lk] = struct{}{}
	}
	return nil
}

func validateInputMapShape(inputs map[string]string) error {
	if len(inputs) == 0 {
		return nil
	}
	if len(inputs) > maxPathRunInputKeys {
		return fmt.Errorf("spec.inputs has %d keys (max %d)", len(inputs), maxPathRunInputKeys)
	}
	keys := make([]string, 0, len(inputs))
	for k := range inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	totalValueBytes := 0
	for _, k := range keys {
		if isScrubbedParamKey(k) {
			return fmt.Errorf("inputs.%s is platform-managed and cannot be set in PathRun.spec.inputs", k)
		}
		if !inputKeyPattern.MatchString(k) {
			return fmt.Errorf("inputs.%s has invalid key format (must match %s)", k, inputKeyPattern.String())
		}
		v := inputs[k]
		if len(v) < minPathRunInputValueBytes || len(v) > maxPathRunInputValueBytes {
			return fmt.Errorf("inputs.%s value length %d out of range [%d,%d]", k, len(v), minPathRunInputValueBytes, maxPathRunInputValueBytes)
		}
		if hasControlChar(v) {
			return fmt.Errorf("inputs.%s value must not contain control characters", k)
		}
		totalValueBytes += len(v)
		if totalValueBytes > maxPathRunInputsTotalBytes {
			return fmt.Errorf("spec.inputs total value length %d exceeds max %d bytes", totalValueBytes, maxPathRunInputsTotalBytes)
		}
	}
	return nil
}

// ValidatePathRunInputs enforces shape, reserved-key rejection, and default-deny
// GoldenPath.spec.allowedInputs membership. An empty allowedInputs list rejects
// every non-empty inputs map.
func ValidatePathRunInputs(inputs map[string]string, allowedInputs []string) error {
	if len(inputs) == 0 {
		return nil
	}
	if err := validateInputMapShape(inputs); err != nil {
		reason := "InputInvalid"
		if strings.Contains(err.Error(), "platform-managed") {
			reason = "InputKeyReserved"
		}
		return &refLookupError{
			step:   "InputValidation",
			reason: reason,
			err:    err,
		}
	}
	allowedSet := make(map[string]struct{}, len(allowedInputs))
	for _, k := range allowedInputs {
		allowedSet[k] = struct{}{}
	}
	keys := make([]string, 0, len(inputs))
	for k := range inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := allowedSet[k]; !ok {
			return &refLookupError{
				step:   "InputValidation",
				reason: "InputKeyNotAllowed",
				err:    fmt.Errorf("inputs.%s is not declared in GoldenPath.spec.allowedInputs", k),
			}
		}
	}
	return nil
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
	// Reject platform-managed keys (case-insensitive) and malformed input
	// keys/values before any reference lookup.
	if err := validateInputMapShape(spec.Inputs); err != nil {
		return err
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
