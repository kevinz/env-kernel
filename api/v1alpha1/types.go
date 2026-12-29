// Package v1alpha1 defines the Agentic Platform Kernel resource model.
//
// A Project is one application system in one environment and is implemented
// by a Kubernetes Namespace. These types intentionally model only the kernel
// contract: ownership, Golden Paths, PathRuns, identity/authz boundaries,
// gates, durable execution handles, and evidence.
package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

const (
	Group   = "envkernel.io"
	Version = "v1alpha1"
)

type RiskLevel string

const (
	RiskLow      RiskLevel = "Low"
	RiskMedium   RiskLevel = "Medium"
	RiskHigh     RiskLevel = "High"
	RiskCritical RiskLevel = "Critical"
)

type ResourceRef struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	UID       string `json:"uid,omitempty"`
}

type GitRef struct {
	Repository string `json:"repository"`
	Revision   string `json:"revision"`
	Path       string `json:"path"`
	Digest     string `json:"digest"`
}

type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

type AgentDefinitionSpec struct {
	DisplayName    string    `json:"displayName,omitempty"`
	Provider       string    `json:"provider,omitempty"` // mock | openai
	ModelEndpoint  string    `json:"modelEndpoint,omitempty"`
	Model          string    `json:"model,omitempty"`
	SkillRefs      []GitRef  `json:"skillRefs,omitempty"`
	PromptRef      *GitRef   `json:"promptRef,omitempty"`
	ServiceAccount string    `json:"serviceAccount"`
	MaxRisk        RiskLevel `json:"maxRisk"`
}

type AgentDefinitionStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Ready              bool        `json:"ready,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
}

type StepType string

const (
	StepAgent      StepType = "Agent"
	StepGate       StepType = "Gate"
	StepApproval   StepType = "Approval"
	StepTool       StepType = "Tool"
	StepVerify     StepType = "Verify"
	StepCompensate StepType = "Compensate"
	StepReadTool   StepType = "ReadTool"
)

type GoldenPathStep struct {
	Name string   `json:"name"`
	Type StepType `json:"type"`
	Ref  string   `json:"ref,omitempty"`
}

type GoldenPathSpec struct {
	DisplayName   string           `json:"displayName,omitempty"`
	Owner         string           `json:"owner"`
	Definition    GitRef           `json:"definition"`
	PolicyRef     GitRef           `json:"policyRef"`
	Risk          RiskLevel        `json:"risk"`
	Steps         []GoldenPathStep `json:"steps"`
	AllowedInputs []string         `json:"allowedInputs,omitempty"`
}

type GoldenPathStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Ready              bool        `json:"ready,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
}

type PathRunPhase string

const (
	PathRunPending         PathRunPhase = "Pending"
	PathRunRunning         PathRunPhase = "Running"
	PathRunWaitingApproval PathRunPhase = "WaitingApproval"
	PathRunSucceeded       PathRunPhase = "Succeeded"
	PathRunFailed          PathRunPhase = "Failed"
	PathRunCancelled       PathRunPhase = "Cancelled"
	PathRunSuperseded      PathRunPhase = "Superseded"
)

func (p PathRunPhase) Terminal() bool {
	switch p {
	case PathRunSucceeded, PathRunFailed, PathRunCancelled, PathRunSuperseded:
		return true
	default:
		return false
	}
}

// PinnedDefinitions are the definition digests locked by the control plane
// into PathRun.status.pinned at first reconcile (ADR-0005 C2). The same
// struct may appear in spec.pinned from older clients; that copy is
// deprecated, ignored, and never trusted.
type PinnedDefinitions struct {
	GoldenPathDigest     string   `json:"goldenPathDigest"`
	PolicyDigest         string   `json:"policyDigest"`
	BaselinePolicyDigest string   `json:"baselinePolicyDigest,omitempty"`
	ToolGrantName        string   `json:"toolGrantName,omitempty"`
	ToolGrantGeneration  int64    `json:"toolGrantGeneration,omitempty"`
	SkillDigests         []string `json:"skillDigests,omitempty"`
	ReadToolGrants       []string `json:"readToolGrants,omitempty"` // ordered "<step>:<grantName>@<gen>"
	PromptDigest         string   `json:"promptDigest,omitempty"`
	AgentGeneration      int64    `json:"agentGeneration,omitempty"`
}

type PathRunSpec struct {
	GoldenPathRef ResourceRef       `json:"goldenPathRef"`
	AgentRef      ResourceRef       `json:"agentRef"`
	TargetRef     ResourceRef       `json:"targetRef"`
	TriggerRef    *ResourceRef      `json:"triggerRef,omitempty"`
	DedupeKey     string            `json:"dedupeKey"`
	Inputs        map[string]string `json:"inputs,omitempty"`
	// Deprecated: submitter-supplied digests are ignored. The controller
	// computes and locks digests into Status.Pinned (ADR-0005 C2).
	Pinned     *PinnedDefinitions `json:"pinned,omitempty"`
	Supersedes string             `json:"supersedes,omitempty"`
	Suspended  bool               `json:"suspended,omitempty"`
}

type PathRunStatus struct {
	Phase       PathRunPhase `json:"phase,omitempty"`
	WorkflowID  string       `json:"workflowID,omitempty"`
	CurrentStep string       `json:"currentStep,omitempty"`
	ApprovalRef *ResourceRef `json:"approvalRef,omitempty"`
	EvidenceRef *ResourceRef `json:"evidenceRef,omitempty"`
	// Pinned holds the control-plane-locked definition digests, written
	// once by the controller before the workflow starts (ADR-0005 C2).
	Pinned *PinnedDefinitions `json:"pinned,omitempty"`
	// ToolAdapterRef and ToolTaskQueue record the registration the
	// controller resolved for the GoldenPath Tool step (ADR-0005 C1).
	// Routing comes from the ToolAdapter, never from submitter inputs.
	ToolAdapterRef     *ResourceRef `json:"toolAdapterRef,omitempty"`
	ToolTaskQueue      string       `json:"toolTaskQueue,omitempty"`
	ObservedGeneration int64        `json:"observedGeneration,omitempty"`
	Conditions         []Condition  `json:"conditions,omitempty"`
}

type TriggerSpec struct {
	Source        string      `json:"source"`
	GoldenPathRef ResourceRef `json:"goldenPathRef"`
	AgentRef      ResourceRef `json:"agentRef"`
	TargetRef     ResourceRef `json:"targetRef"`
	DedupeWindow  string      `json:"dedupeWindow,omitempty"`
	Enabled       bool        `json:"enabled"`
}

type TriggerStatus struct {
	LastTriggeredAt string       `json:"lastTriggeredAt,omitempty"`
	LastPathRunRef  *ResourceRef `json:"lastPathRunRef,omitempty"`
	Conditions      []Condition  `json:"conditions,omitempty"`
}

// ToolGrantConditions declares optional data-plane tightening rules on a
// ToolGrant (ADR-0007). Declarations can only tighten the immutable platform
// baseline policy; attempts to relax the baseline fail closed at compile time.
type ToolGrantConditions struct {
	Environments    []string `json:"environments,omitempty"`
	RequireApproval *bool    `json:"requireApproval,omitempty"`
	MaxFilesChanged *int64   `json:"maxFilesChanged,omitempty"`
	ForbidPaths     []string `json:"forbidPaths,omitempty"`
	AllowedPaths    []string `json:"allowedPaths,omitempty"`
}

type ToolGrantSpec struct {
	SubjectRef ResourceRef `json:"subjectRef"`
	Tool       string      `json:"tool"`
	// ToolAdapterRef optionally binds the grant to a ToolAdapter
	// registration in the same Project (ADR-0005 C1).
	ToolAdapterRef *ResourceRef         `json:"toolAdapterRef,omitempty"`
	TargetRef      ResourceRef          `json:"targetRef"`
	Actions        []string             `json:"actions"`
	MaxRisk        RiskLevel            `json:"maxRisk"`
	ExpiresAt      string               `json:"expiresAt,omitempty"`
	Conditions     *ToolGrantConditions `json:"conditions,omitempty"`
}

type ToolGrantStatus struct {
	Active     bool        `json:"active,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}

// CapabilityDeclaration states whether a tool adapter supports one part of
// the registration contract (dry-run / verify / compensate) and, when it
// does, which activity implements it. Unsupported capabilities must be
// declared explicitly rather than omitted silently.
type CapabilityDeclaration struct {
	Supported bool   `json:"supported"`
	Activity  string `json:"activity,omitempty"`
	Notes     string `json:"notes,omitempty"`
}

// CredentialRequirement declares that a ToolAdapter requires short-lived,
// scoped credentials issued by a registered CredentialBroker extension
// before Executor tool invocation (ADR-0006). Platform-managed on
// ToolAdapter; agents cannot write tooladapters and submitter inputs
// cannot override or widen brokerRef, scopes, or maxTTL.
type CredentialRequirement struct {
	Required  bool     `json:"required"`
	BrokerRef string   `json:"brokerRef,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
	MaxTTL    string   `json:"maxTTL,omitempty"`
	Purpose   string   `json:"purpose,omitempty"`
}

// ToolAdapterSpec is the platform-managed registration contract for one
// concrete tool executor (ADR-0005 C1, the ninth kernel resource). The
// controller resolves a GoldenPath Tool step to a ToolAdapter in the same
// Project and routes execution to TaskQueue; submitters cannot choose
// routing through PathRun inputs.
type ToolAdapterSpec struct {
	// Tool is the tool name a GoldenPath Tool step references.
	Tool string `json:"tool"`
	// TaskQueue is the Temporal task queue the adapter's executor polls.
	TaskQueue string `json:"taskQueue"`
	// InputSchemaRef / OutputSchemaRef reference the proposal/result
	// schemas (declarations; kernel-side schema validation is future work).
	InputSchemaRef  *GitRef   `json:"inputSchemaRef,omitempty"`
	OutputSchemaRef *GitRef   `json:"outputSchemaRef,omitempty"`
	Risk            RiskLevel `json:"risk"`
	// Idempotency declares the deduplication contract, e.g.
	// "operation-id: PathRunID + proposal digest".
	Idempotency string `json:"idempotency"`
	// Config holds platform-managed registration configuration copied into the
	// workflow input by the controller, never populated from submitter inputs.
	Config map[string]string `json:"config,omitempty"`
	// Credential declares an optional CredentialBroker requirement enforced
	// fail-closed after ToolGrant authorization (ADR-0006).
	Credential *CredentialRequirement `json:"credential,omitempty"`
	DryRun     CapabilityDeclaration  `json:"dryRun"`
	Verify     CapabilityDeclaration  `json:"verify"`
	Compensate CapabilityDeclaration  `json:"compensate"`
	Read       *CapabilityDeclaration `json:"read,omitempty"`
}

type ToolAdapterStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Ready              bool        `json:"ready,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
}

type ApprovalDecision string

const (
	ApprovalPending  ApprovalDecision = "Pending"
	ApprovalApproved ApprovalDecision = "Approved"
	ApprovalRejected ApprovalDecision = "Rejected"
)

// ProposalPreview is the bounded, redacted summary of a proposed change
// displayed to human approvers. It is NOT a unified diff against live state.
type ProposalPreview struct {
	Target         string   `json:"target"`
	Files          []string `json:"files,omitempty"`
	FilesTotal     int64    `json:"filesTotal"`
	Summary        string   `json:"summary,omitempty"`
	ContentPreview string   `json:"contentPreview,omitempty"`
	ContentBytes   int64    `json:"contentBytes"`
	Truncated      bool     `json:"truncated,omitempty"`
	Redacted       bool     `json:"redacted,omitempty"`
}

type ApprovalSpec struct {
	PathRunRef      ResourceRef      `json:"pathRunRef"`
	Step            string           `json:"step"`
	ProposalDigest  string           `json:"proposalDigest"`
	RequestedBy     string           `json:"requestedBy"`
	Decision        ApprovalDecision `json:"decision"`
	DecidedBy       string           `json:"decidedBy,omitempty"`
	Reason          string           `json:"reason,omitempty"`
	ProposalPreview *ProposalPreview `json:"proposalPreview,omitempty"`
	PreviewDigest   string           `json:"previewDigest,omitempty"`
	ExpiresAt       string           `json:"expiresAt,omitempty"`
}

type ApprovalStatus struct {
	DecidedAt  string      `json:"decidedAt,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}

type EvidenceBundleSpec struct {
	PathRunRef ResourceRef `json:"pathRunRef"`
}

type EvidenceBundleStatus struct {
	Sealed     bool        `json:"sealed,omitempty"`
	URI        string      `json:"uri,omitempty"`
	Digest     string      `json:"digest,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}

type OwnershipForm string

const (
	OwnershipNativeOwned     OwnershipForm = "NativeOwned"
	OwnershipBound           OwnershipForm = "Bound"
	OwnershipSharedProvider  OwnershipForm = "SharedProvider"
	OwnershipExternalUnowned OwnershipForm = "ExternalUnowned"
)

type ResourceBindingSpec struct {
	Form        OwnershipForm `json:"form"`
	TargetRef   ResourceRef   `json:"targetRef"`
	ProviderRef *ResourceRef  `json:"providerRef,omitempty"`
	ExternalID  string        `json:"externalID,omitempty"`
	Risk        RiskLevel     `json:"risk"`
}

type ResourceBindingStatus struct {
	Bound              bool        `json:"bound,omitempty"`
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
}

// Kubernetes object wrappers. The spec/status structs above remain the domain
// contract; these wrappers make them usable by controller-runtime.

// +kubebuilder:object:root=true
type AgentDefinition struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AgentDefinitionSpec   `json:"spec,omitempty"`
	Status            AgentDefinitionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type AgentDefinitionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentDefinition `json:"items"`
}

// +kubebuilder:object:root=true
type GoldenPath struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              GoldenPathSpec   `json:"spec,omitempty"`
	Status            GoldenPathStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type GoldenPathList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GoldenPath `json:"items"`
}

// +kubebuilder:object:root=true
type PathRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PathRunSpec   `json:"spec,omitempty"`
	Status            PathRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PathRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PathRun `json:"items"`
}

// +kubebuilder:object:root=true
type Trigger struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              TriggerSpec   `json:"spec,omitempty"`
	Status            TriggerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type TriggerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Trigger `json:"items"`
}

// +kubebuilder:object:root=true
type ToolGrant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ToolGrantSpec   `json:"spec,omitempty"`
	Status            ToolGrantStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ToolGrantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ToolGrant `json:"items"`
}

// +kubebuilder:object:root=true
type ToolAdapter struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ToolAdapterSpec   `json:"spec,omitempty"`
	Status            ToolAdapterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ToolAdapterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ToolAdapter `json:"items"`
}

// +kubebuilder:object:root=true
type Approval struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ApprovalSpec   `json:"spec,omitempty"`
	Status            ApprovalStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ApprovalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Approval `json:"items"`
}

// +kubebuilder:object:root=true
type EvidenceBundle struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              EvidenceBundleSpec   `json:"spec,omitempty"`
	Status            EvidenceBundleStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type EvidenceBundleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EvidenceBundle `json:"items"`
}

// +kubebuilder:object:root=true
type ResourceBinding struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ResourceBindingSpec   `json:"spec,omitempty"`
	Status            ResourceBindingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ResourceBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ResourceBinding `json:"items"`
}
