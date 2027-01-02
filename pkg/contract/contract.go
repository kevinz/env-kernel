// Package contract defines the stable, domain-free contract shared between
// the env-kernel runtime and out-of-kernel tool adapter extensions.
//
// Extensions import only this package (never internal/*); the kernel never
// imports examples/*.
package contract

import (
	"context"
	"time"
)

const (
	TaskQueue           = "envkernel-pathruns"
	ApprovalSignal      = "approval"
	EmergencyStopSignal = "emergency_stop"
	StatusQuery         = "status"

	// Generic activity names dispatched by the kernel workflow to whichever
	// executor queue handles the tool step.
	ActivityApply      = "Apply"
	ActivityVerify     = "Verify"
	ActivityCompensate = "Compensate"
)

// PromptBundle carries the model prompt and optional context file reference
// supplied by the GoldenPath / context bundle.
type PromptBundle struct {
	SystemPrompt string        `json:"systemPrompt,omitempty"`
	UserPrompt   string        `json:"userPrompt,omitempty"`
	ContextFile  string        `json:"contextFile,omitempty"`
	ReadContexts []ReadContext `json:"readContexts,omitempty"`
}

// ValidationSpec carries declarative checks applied to a model proposal
// before it can be marked complete. Failures enter the gate correction loop.
type ValidationSpec struct {
	RequiredTarget     string   `json:"requiredTarget,omitempty"`
	RequiredSubstrings []string `json:"requiredSubstrings,omitempty"`
}

// ProposalValidator is an optional domain validator injected by a caller or
// host runtime. Returning a non-nil error marks the proposal incomplete so
// the gate returns RejectWithFeedback.
type ProposalValidator func(in Input, p Proposal) error

// Input is the domain-free workflow input passed from the controller to the
// durable execution workflow and forwarded to tool adapter activities.
type Input struct {
	PathRunID   string
	EvidenceDir string
	Environment string
	Risk        string

	// Agent body selection. The Golden Path, gate, approval and executor are
	// unchanged when this switches between mock and an OpenAI-compatible
	// model endpoint.
	AgentProvider string // mock | openai
	ModelEndpoint string
	Model         string

	// Extension-point identity for the data-plane gate. The controller
	// derives these from AgentDefinition + ResourceBinding; the kernel
	// policy stays domain-free.
	Principal    string
	Resource     string
	ResourceKind string

	// Tool adapter routing, resolved by the controller from the GoldenPath
	// Tool step and its ToolAdapter registration (ADR-0005 C1), plus the
	// authorizing same-Project ToolGrant name. Submitters cannot choose it.
	// Empty ToolTaskQueue falls back to the kernel queue.
	Tool          string
	ToolAdapter   string
	ToolTaskQueue string
	ToolGrant     string

	// Platform-managed registration config copied from ToolAdapter.Spec.Config
	// by the controller. Submitter inputs never populate this map.
	ToolConfig map[string]string
	// CompensateDeclared reflects ToolAdapter.Spec.Compensate.Supported,
	// copied by the controller from the registration.
	CompensateDeclared bool

	// Credential holds the platform-managed CredentialBroker requirement
	// resolved from ToolAdapter.Spec.Credential (ADR-0006). Submitter
	// inputs never populate or widen this field.
	Credential *CredentialSpec `json:"credential,omitempty"`

	// Control-plane-locked definition digests (ADR-0005 C2), recorded in
	// evidence. Never submitter-supplied.
	LockedGoldenPathDigest string
	LockedPolicyDigest     string

	// Flattened Cedar policy compiled by the controller at digest lock time
	// (ADR-0007). The tokenless Executor verifies sha256(CompiledPolicy) ==
	// LockedPolicyDigest before caching and evaluating locally.
	CompiledPolicy       string         `json:"compiledPolicy,omitempty"`
	BaselinePolicyDigest string         `json:"baselinePolicyDigest,omitempty"`
	PolicySources        *PolicySources `json:"policySources,omitempty"`

	// Control-plane-resolved step plan interpreted deterministically by
	// PathRunWorkflow. Empty Steps fail closed.
	Steps []StepSpec `json:"steps,omitempty"`

	// Authenticated submitter identity copied from envkernel.io/submitted-by
	// and platform-managed Approval TTL copied from GoldenPath annotation.
	RequestedBy string        `json:"requestedBy,omitempty"`
	ApprovalTTL time.Duration `json:"approvalTTL,omitempty"`

	// Generic domain parameters forwarded to prompt context lookup and tool
	// adapters (for example targetDir).
	Params map[string]string

	// Prompt and declarative validation injected via the GoldenPath /
	// context bundle for model-backed proposals.
	Prompt     PromptBundle
	Validation ValidationSpec

	// Structured proposal supplied by the context bundle for the mock body.
	// A real agent body generates the same Proposal shape; the kernel never
	// learns domain content.
	ProposalTarget  string
	ProposalFiles   []string
	ProposalContent string
	ProposalSummary string

	// Optional mock-body settings to exercise the gate correction loop.
	MockIncompleteAttempts    int
	ProposalIncompleteSummary string
}

// Proposal is the structured change proposed by an agent body.
type Proposal struct {
	Attempt            int
	Complete           bool
	Files              []string
	Target             string
	Content            string
	Summary            string
	Digest             string
	Source             string // mock | openai:<model>
	SystemPromptDigest string `json:"systemPromptDigest,omitempty"`
	UserPromptDigest   string `json:"userPromptDigest,omitempty"`
}

// GateResult is the deterministic gate outcome for a proposal.
type GateResult struct {
	Decision           string          `json:"decision"`
	Reasons            []string        `json:"reasons,omitempty"`
	PolicyDigest       string          `json:"policyDigest,omitempty"`
	MatchedPolicies    []MatchedPolicy `json:"matchedPolicies,omitempty"`
	EvalDurationMicros int64           `json:"evalDurationMicros"`
}

// ApplyResult is returned by an adapter's Apply activity.
type ApplyResult struct {
	Revision         string
	Operation        string
	Duplicate        bool
	CredentialRef    *CredentialRef `json:"credentialRef,omitempty"`
	CredentialDenied string         `json:"credentialDenied,omitempty"`
}

// VerifyCheck records one deterministic post-apply verification check.
type VerifyCheck struct {
	Name       string `json:"name"`
	Expression string `json:"expression,omitempty"`
	Observed   string `json:"observed,omitempty"`
	Threshold  string `json:"threshold,omitempty"`
	Passed     bool   `json:"passed"`
}

// VerifyResult is returned by an adapter's Verify activity.
type VerifyResult struct {
	OK     bool          `json:"ok"`
	Detail string        `json:"detail,omitempty"`
	Checks []VerifyCheck `json:"checks,omitempty"`
}

// CompensateResult is returned by an adapter's Compensate activity.
type CompensateResult struct {
	OK        bool   `json:"ok"`
	Detail    string `json:"detail,omitempty"`
	Revision  string `json:"revision,omitempty"`
	Duplicate bool   `json:"duplicate,omitempty"`
}

// Output is the terminal workflow output sealed into evidence.
type Output struct {
	PathRunID          string
	Phase              string // Succeeded | Failed | Denied | Cancelled
	History            []string
	PolicyDecisions    []PolicyDecisionRecord `json:"policyDecisions,omitempty"`
	ReadResults        []ReadEvidenceRecord   `json:"readResults,omitempty"`
	Revision           string
	Duplicate          bool
	CredentialRef      *CredentialRef `json:"credentialRef,omitempty"`
	SystemPromptDigest string         `json:"systemPromptDigest,omitempty"`
	UserPromptDigest   string         `json:"userPromptDigest,omitempty"`
	CancelStep         string         `json:"cancelStep,omitempty"`
	// TerminalStep/TerminalReason carry the workflow's terminal step and
	// human-readable reason so the controller can project them onto
	// PathRun.status instead of flattening every failure to GateDenied/Failed.
	TerminalStep   string               `json:"terminalStep,omitempty"`
	TerminalReason string               `json:"terminalReason,omitempty"`
	EmergencyStop  *EmergencyStopRecord `json:"emergencyStop,omitempty"`
	Evidence       string
	Digest         string
}

// Approval is the human approval signal forwarded from an Approval resource.
type Approval struct {
	Approved       bool
	By             string
	Reason         string
	ProposalDigest string
	PreviewDigest  string `json:"previewDigest,omitempty"`
	ExpiresAt      string `json:"expiresAt,omitempty"`
	Signature      string `json:"signature,omitempty"`
}

// State is the live workflow state exposed via StatusQuery.
type State struct {
	Phase             string
	Step              string
	ProposalDigest    string
	ProposalPreview   *ProposalPreview `json:"proposalPreview,omitempty"`
	PreviewDigest     string           `json:"previewDigest,omitempty"`
	ApprovalExpiresAt string           `json:"approvalExpiresAt,omitempty"`
	History           []string
}

// ToolAdapter is the contract implemented by every out-of-kernel tool
// executor registered under ActivityApply / ActivityVerify / ActivityCompensate.
type ToolAdapter interface {
	Apply(ctx context.Context, in Input, p Proposal) (ApplyResult, error)
	Verify(ctx context.Context, in Input, p Proposal, apply ApplyResult) (VerifyResult, error)
	Compensate(ctx context.Context, in Input, p Proposal, apply ApplyResult, verify VerifyResult) (CompensateResult, error)
}
