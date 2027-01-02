package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

const (
	// ActivityRead is the generic read-only activity dispatched by the kernel
	// workflow to a ReadTool adapter's task queue.
	ActivityRead = "Read"

	// Step type names matching api/v1alpha1 StepType constants.
	StepTypeReadTool   = "ReadTool"
	StepTypeAgent      = "Agent"
	StepTypeGate       = "Gate"
	StepTypeApproval   = "Approval"
	StepTypeTool       = "Tool"
	StepTypeVerify     = "Verify"
	StepTypeCompensate = "Compensate"

	// Hard payload and step-count bounds for ReadTool execution.
	MaxReadToolDataBytes    = 16 * 1024 // per-step Data limit: 16 KiB
	MaxReadToolSummaryBytes = 512       // per-step Summary limit: 512 B
	MaxReadToolTotalBytes   = 32 * 1024 // per-PathRun injected Data limit: 32 KiB
	MaxReadToolSteps        = 4

	// StepIdentPattern is the allowed identifier syntax for StepSpec.Name and
	// non-empty StepSpec.Ref (no surrounding whitespace, quotes, angle brackets,
	// colons, commas, or control characters).
	StepIdentPattern = `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`

	// Stable step-validation reason codes shared between controller and workflow.
	ReasonStepsEmpty        = "StepsEmpty"
	ReasonStepNameInvalid   = "StepNameInvalid"
	ReasonStepNameDuplicate = "StepNameDuplicate"
	ReasonStepRefInvalid    = "StepRefInvalid"
	ReasonStepTypeUnknown   = "StepTypeUnknown"
	ReasonStepOrderInvalid  = "StepOrderInvalid"
	ReasonStepRequiresTool  = "StepRequiresTool"
)

var stepIdentRe = regexp.MustCompile(StepIdentPattern)

// StepValidationError reports a deterministic step-plan syntax or topology
// violation with a stable reason code shared between controller and workflow.
type StepValidationError struct {
	Reason  string
	Message string
}

func (e *StepValidationError) Error() string { return e.Message }

// StepSpec carries one resolved GoldenPath step into the workflow interpreter.
// Adapter routing, grant names, and ToolConfig are populated exclusively by the
// controller from platform-managed resources; submitter inputs never set them.
type StepSpec struct {
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	Ref           string            `json:"ref,omitempty"`
	ToolAdapter   string            `json:"toolAdapter,omitempty"`
	ToolTaskQueue string            `json:"toolTaskQueue,omitempty"`
	ToolGrant     string            `json:"toolGrant,omitempty"`
	ToolConfig    map[string]string `json:"toolConfig,omitempty"`
	AllowedInputs []string          `json:"allowedInputs,omitempty"`
}

// ReadResult is returned by an adapter's Read activity.
type ReadResult struct {
	Summary   string `json:"summary"`
	Data      string `json:"data"`
	Digest    string `json:"digest"`
	SourceURI string `json:"sourceURI,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ReadEvidenceRecord is the metadata-only record stored in EvidenceBundle JSON.
// Raw Data text is never written to Evidence.
type ReadEvidenceRecord struct {
	Step        string `json:"step"`
	Tool        string `json:"tool"`
	ToolAdapter string `json:"toolAdapter"`
	ToolGrant   string `json:"toolGrant"`
	Digest      string `json:"digest"`
	Summary     string `json:"summary"`
	SourceURI   string `json:"sourceURI,omitempty"`
	Bytes       int    `json:"bytes"`
	Truncated   bool   `json:"truncated,omitempty"`
}

// ReadContext passes bounded, digest-verified ReadTool output into the agent
// prompt bundle. It is never serialized into Evidence.
type ReadContext struct {
	Step   string `json:"step"`
	Tool   string `json:"tool"`
	Digest string `json:"digest"`
	Data   string `json:"data"`
}

// ReadToolAdapter is an optional interface implemented only by adapters that
// support read-only data collection under ActivityRead. Existing ToolAdapter
// implementations remain unchanged.
type ReadToolAdapter interface {
	Read(ctx context.Context, in Input, step StepSpec) (ReadResult, error)
}

// BytesDigest computes the canonical SHA-256 digest ("sha256:<hex>") of raw bytes.
func BytesDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

const expectedStepGrammar = "expected: ReadTool{0,4} -> Agent -> Gate [-> Approval] -> Tool [-> Verify [-> Compensate]] (or ReadTool{0,4} -> Agent -> Gate)"

func formatStepSeq(steps []StepSpec) string {
	parts := make([]string, len(steps))
	for i, st := range steps {
		parts[i] = fmt.Sprintf("%d:%s(%s)", i, st.Name, st.Type)
	}
	return "actual: [" + strings.Join(parts, " -> ") + "]; " + expectedStepGrammar
}

// ValidateSteps enforces the single-track GoldenPath step grammar and
// identifier rules (ReadTool{0,4} Agent Gate [Approval] Tool [Verify [Compensate]]
// or ReadTool{0,4} Agent Gate). Both the controller and PathRunWorkflow call
// this function so tampered or replayed workflow inputs fail closed before
// dispatching any step activity.
func ValidateSteps(steps []StepSpec) error {
	if len(steps) == 0 {
		return &StepValidationError{Reason: ReasonStepsEmpty, Message: "steps empty (fail-closed)"}
	}
	seen := make(map[string]struct{}, len(steps))
	counts := make(map[string]int, 7)
	lastIdx := make(map[string]int, 7)
	var readIdxs []int

	for i, s := range steps {
		if !stepIdentRe.MatchString(s.Name) {
			return &StepValidationError{
				Reason:  ReasonStepNameInvalid,
				Message: fmt.Sprintf("step[%d] name %q must match %s", i, s.Name, StepIdentPattern),
			}
		}
		if _, dup := seen[s.Name]; dup {
			return &StepValidationError{
				Reason:  ReasonStepNameDuplicate,
				Message: fmt.Sprintf("duplicate step name %q at step[%d]; %s", s.Name, i, formatStepSeq(steps)),
			}
		}
		seen[s.Name] = struct{}{}

		switch s.Type {
		case StepTypeReadTool, StepTypeTool:
			if s.Ref == "" {
				return &StepValidationError{
					Reason:  ReasonStepRefInvalid,
					Message: fmt.Sprintf("%s step %q must specify ref", s.Type, s.Name),
				}
			}
			if !stepIdentRe.MatchString(s.Ref) {
				return &StepValidationError{
					Reason:  ReasonStepRefInvalid,
					Message: fmt.Sprintf("%s step %q ref %q must match %s", s.Type, s.Name, s.Ref, StepIdentPattern),
				}
			}
			if s.Type == StepTypeReadTool {
				readIdxs = append(readIdxs, i)
			}
		case StepTypeAgent, StepTypeGate, StepTypeApproval, StepTypeVerify, StepTypeCompensate:
			if s.Ref != "" {
				return &StepValidationError{
					Reason:  ReasonStepRefInvalid,
					Message: fmt.Sprintf("%s step %q must not specify ref", s.Type, s.Name),
				}
			}
		default:
			return &StepValidationError{
				Reason:  ReasonStepTypeUnknown,
				Message: fmt.Sprintf("step[%d] %q has unknown type %q; %s", i, s.Name, s.Type, formatStepSeq(steps)),
			}
		}
		counts[s.Type]++
		lastIdx[s.Type] = i
	}

	agentN, gateN := counts[StepTypeAgent], counts[StepTypeGate]
	agentIdx, gateIdx := lastIdx[StepTypeAgent], lastIdx[StepTypeGate]
	if agentN != 1 || gateN != 1 || gateIdx != agentIdx+1 {
		return &StepValidationError{
			Reason:  ReasonStepOrderInvalid,
			Message: "steps must contain one Agent immediately followed by one Gate; " + formatStepSeq(steps),
		}
	}
	if len(readIdxs) > MaxReadToolSteps {
		return &StepValidationError{
			Reason:  ReasonStepOrderInvalid,
			Message: fmt.Sprintf("steps declare %d ReadTool steps (max %d); %s", len(readIdxs), MaxReadToolSteps, formatStepSeq(steps)),
		}
	}
	for _, ri := range readIdxs {
		if ri >= agentIdx {
			return &StepValidationError{
				Reason:  ReasonStepOrderInvalid,
				Message: "ReadTool step must appear before Agent; " + formatStepSeq(steps),
			}
		}
	}
	toolN, appN, verN, compN := counts[StepTypeTool], counts[StepTypeApproval], counts[StepTypeVerify], counts[StepTypeCompensate]
	toolIdx, appIdx, verIdx, compIdx := lastIdx[StepTypeTool], lastIdx[StepTypeApproval], lastIdx[StepTypeVerify], lastIdx[StepTypeCompensate]
	if toolN > 1 || (toolN == 1 && toolIdx <= gateIdx) {
		return &StepValidationError{
			Reason:  ReasonStepOrderInvalid,
			Message: "steps allow at most one Tool step after Gate; " + formatStepSeq(steps),
		}
	}
	if toolN == 0 && (appN > 0 || verN > 0 || compN > 0) {
		return &StepValidationError{
			Reason:  ReasonStepRequiresTool,
			Message: "Approval/Verify/Compensate steps require a Tool step; " + formatStepSeq(steps),
		}
	}
	if appN > 1 || (appN == 1 && (appIdx != gateIdx+1 || toolIdx != appIdx+1)) {
		return &StepValidationError{
			Reason:  ReasonStepOrderInvalid,
			Message: "Approval must appear immediately between Gate and Tool; " + formatStepSeq(steps),
		}
	}
	if toolN == 1 && appN == 0 && toolIdx != gateIdx+1 {
		return &StepValidationError{
			Reason:  ReasonStepOrderInvalid,
			Message: "Tool must immediately follow Gate (or Approval); " + formatStepSeq(steps),
		}
	}
	if verN > 1 || (verN == 1 && verIdx != toolIdx+1) {
		return &StepValidationError{
			Reason:  ReasonStepOrderInvalid,
			Message: "Verify must immediately follow Tool; " + formatStepSeq(steps),
		}
	}
	if compN > 1 || (compN == 1 && (verN == 0 || compIdx != verIdx+1)) {
		return &StepValidationError{
			Reason:  ReasonStepOrderInvalid,
			Message: "Compensate must immediately follow Verify; " + formatStepSeq(steps),
		}
	}
	return nil
}
