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
)

type GoldenPathStep struct {
	Name string   `json:"name"`
	Type StepType `json:"type"`
	Ref  string   `json:"ref,omitempty"`
}

type GoldenPathSpec struct {
	DisplayName string           `json:"displayName,omitempty"`
	Owner       string           `json:"owner"`
	Definition  GitRef           `json:"definition"`
	PolicyRef   GitRef           `json:"policyRef"`
	Risk        RiskLevel        `json:"risk"`
	Steps       []GoldenPathStep `json:"steps"`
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

type PinnedDefinitions struct {
	GoldenPathDigest string   `json:"goldenPathDigest"`
	PolicyDigest     string   `json:"policyDigest"`
	SkillDigests     []string `json:"skillDigests,omitempty"`
	PromptDigest     string   `json:"promptDigest,omitempty"`
	AgentGeneration  int64    `json:"agentGeneration,omitempty"`
}

type PathRunSpec struct {
	GoldenPathRef ResourceRef       `json:"goldenPathRef"`
	AgentRef      ResourceRef       `json:"agentRef"`
	TargetRef     ResourceRef       `json:"targetRef"`
	TriggerRef    *ResourceRef      `json:"triggerRef,omitempty"`
	DedupeKey     string            `json:"dedupeKey"`
	Inputs        map[string]string `json:"inputs,omitempty"`
	Pinned        PinnedDefinitions `json:"pinned"`
	Supersedes    string            `json:"supersedes,omitempty"`
	Suspended     bool              `json:"suspended,omitempty"`
}

type PathRunStatus struct {
	Phase              PathRunPhase `json:"phase,omitempty"`
	WorkflowID         string       `json:"workflowID,omitempty"`
	CurrentStep        string       `json:"currentStep,omitempty"`
	ApprovalRef        *ResourceRef `json:"approvalRef,omitempty"`
	EvidenceRef        *ResourceRef `json:"evidenceRef,omitempty"`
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

type ToolGrantSpec struct {
	SubjectRef ResourceRef `json:"subjectRef"`
	Tool       string      `json:"tool"`
	TargetRef  ResourceRef `json:"targetRef"`
	Actions    []string    `json:"actions"`
	MaxRisk    RiskLevel   `json:"maxRisk"`
	ExpiresAt  string      `json:"expiresAt,omitempty"`
}

type ToolGrantStatus struct {
	Active     bool        `json:"active,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}

type ApprovalDecision string

const (
	ApprovalPending  ApprovalDecision = "Pending"
	ApprovalApproved ApprovalDecision = "Approved"
	ApprovalRejected ApprovalDecision = "Rejected"
)

type ApprovalSpec struct {
	PathRunRef     ResourceRef      `json:"pathRunRef"`
	Step           string           `json:"step"`
	ProposalDigest string           `json:"proposalDigest"`
	RequestedBy    string           `json:"requestedBy"`
	Decision       ApprovalDecision `json:"decision"`
	DecidedBy      string           `json:"decidedBy,omitempty"`
	Reason         string           `json:"reason,omitempty"`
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
	Bound      bool        `json:"bound,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}

// Kubernetes object wrappers. The spec/status structs above remain the domain
// contract; these wrappers make them usable by controller-runtime.

type AgentDefinition struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AgentDefinitionSpec   `json:"spec,omitempty"`
	Status            AgentDefinitionStatus `json:"status,omitempty"`
}
type AgentDefinitionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentDefinition `json:"items"`
}

type GoldenPath struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              GoldenPathSpec   `json:"spec,omitempty"`
	Status            GoldenPathStatus `json:"status,omitempty"`
}
type GoldenPathList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GoldenPath `json:"items"`
}

type PathRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PathRunSpec   `json:"spec,omitempty"`
	Status            PathRunStatus `json:"status,omitempty"`
}
type PathRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PathRun `json:"items"`
}

type Trigger struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              TriggerSpec   `json:"spec,omitempty"`
	Status            TriggerStatus `json:"status,omitempty"`
}
type TriggerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Trigger `json:"items"`
}

type ToolGrant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ToolGrantSpec   `json:"spec,omitempty"`
	Status            ToolGrantStatus `json:"status,omitempty"`
}
type ToolGrantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ToolGrant `json:"items"`
}

type Approval struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ApprovalSpec   `json:"spec,omitempty"`
	Status            ApprovalStatus `json:"status,omitempty"`
}
type ApprovalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Approval `json:"items"`
}

type EvidenceBundle struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              EvidenceBundleSpec   `json:"spec,omitempty"`
	Status            EvidenceBundleStatus `json:"status,omitempty"`
}
type EvidenceBundleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EvidenceBundle `json:"items"`
}

type ResourceBinding struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ResourceBindingSpec   `json:"spec,omitempty"`
	Status            ResourceBindingStatus `json:"status,omitempty"`
}
type ResourceBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ResourceBinding `json:"items"`
}
