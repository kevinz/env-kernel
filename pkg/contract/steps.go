package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
)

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
