// Package model defines the extension CRD types (collab.envkernel.io/v1alpha1)
// and runtime cross-Project service-binding contracts.
//
// This module stays strictly outside the env-kernel core: it imports only
// envkernel.io/kernel/pkg/contract (never api/* or internal/*).
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

const (
	Group   = "collab.envkernel.io"
	Version = "v1alpha1"
)

// Condition mirrors standard Kubernetes status condition shape.
type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

// EndpointRef identifies the Provider-internal Service backing a ServiceExport.
type EndpointRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Port int64  `json:"port"`
}

// OperationSpec declares one operation exported by a ServiceExport.
// Path is a normalized virtual path (no leading slash) used to align with
// Consumer ToolGrant allowedPaths / forbidPaths rules (D3).
type OperationSpec struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Mutating   bool   `json:"mutating"`
	Idempotent bool   `json:"idempotent"`
}

// APISpec defines the exported API surface and version.
type APISpec struct {
	Version     string          `json:"version"`
	Protocol    string          `json:"protocol"`
	EndpointRef EndpointRef     `json:"endpointRef"`
	Operations  []OperationSpec `json:"operations"`
}

// SLOSpec declares the Provider service-level objective and degradation mode.
type SLOSpec struct {
	AvailabilityTarget string `json:"availabilityTarget"`
	P99LatencyMs       int64  `json:"p99LatencyMs"`
	DegradationMode    string `json:"degradationMode"`
}

// ConsumerPolicySpec governs which Consumer Projects may bind and how
// binding requests are approved.
type ConsumerPolicySpec struct {
	AllowedNamespaces   []string `json:"allowedNamespaces,omitempty"`
	AllowedEnvironments []string `json:"allowedEnvironments,omitempty"`
	ApprovalMode        string   `json:"approvalMode"` // Manual | DeclarativeGrant
}

// QuotaSpec defines per-binding rate and concurrency limits.
type QuotaSpec struct {
	RequestsPerMinute int64 `json:"requestsPerMinute"`
	MaxConcurrent     int64 `json:"maxConcurrent"`
}

// PolicyBaselineSpec holds Provider-owned deterministic tightening rules
// evaluated locally by the Provider Boundary Gate.
type PolicyBaselineSpec struct {
	ForbidOperations   []string `json:"forbidOperations,omitempty"`
	MaxItemsPerRequest int64    `json:"maxItemsPerRequest"`
}

// SLOObserved carries observed health/SLO telemetry reported by the Provider.
type SLOObserved struct {
	Availability5m string `json:"availability5m,omitempty"`
	P99LatencyMs   int64  `json:"p99LatencyMs,omitempty"`
	LastCheckedAt  string `json:"lastCheckedAt,omitempty"`
}

// ServiceExportSpec declares a shared service offered by a Provider Project.
type ServiceExportSpec struct {
	ServiceName    string             `json:"serviceName"`
	API            APISpec            `json:"api"`
	Risk           string             `json:"risk"` // Low | Medium | High | Critical
	SLO            SLOSpec            `json:"slo"`
	ConsumerPolicy ConsumerPolicySpec `json:"consumerPolicy"`
	QuotaCeiling   QuotaSpec          `json:"quotaCeiling"`
	PolicyBaseline PolicyBaselineSpec `json:"policyBaseline"`
}

// ServiceExportStatus reports the serving state and active policy digest.
type ServiceExportStatus struct {
	Ready                bool        `json:"ready,omitempty"`
	ObservedGeneration   int64       `json:"observedGeneration,omitempty"`
	ServedVersion        string      `json:"servedVersion,omitempty"`
	Health               string      `json:"health,omitempty"` // Healthy | Degraded | Unavailable
	ActiveBindings       int64       `json:"activeBindings,omitempty"`
	ProviderPolicyDigest string      `json:"providerPolicyDigest,omitempty"`
	SLOObserved          SLOObserved `json:"sloObserved,omitempty"`
	Conditions           []Condition `json:"conditions,omitempty"`
}

// ServiceExport represents a Provider Project's exported service contract.
type ServiceExport struct {
	Name       string              `json:"name"`
	Namespace  string              `json:"namespace"`
	Generation int64               `json:"generation,omitempty"`
	Spec       ServiceExportSpec   `json:"spec"`
	Status     ServiceExportStatus `json:"status,omitempty"`
}

// ApprovalDecision represents the lifecycle state of a ServiceBindingApproval.
type ApprovalDecision string

const (
	ApprovalPending  ApprovalDecision = "Pending"
	ApprovalApproved ApprovalDecision = "Approved"
	ApprovalRejected ApprovalDecision = "Rejected"
	ApprovalRevoked  ApprovalDecision = "Revoked"
)

// BindingRef identifies a Consumer ServiceBinding object.
type BindingRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ServiceBindingApprovalSpec lives in the Provider Project namespace so the
// Provider owner approves, rejects, or revokes bindings without reusing the
// immutable single-Project kernel Approval resource (D2).
type ServiceBindingApprovalSpec struct {
	BindingRef           BindingRef       `json:"bindingRef"`
	ExportName           string           `json:"exportName"`
	RequestedBy          string           `json:"requestedBy"`
	RequestedByNamespace string           `json:"requestedByNamespace"`
	RequestedOperations  []string         `json:"requestedOperations"`
	RequestedQuota       QuotaSpec        `json:"requestedQuota"`
	Decision             ApprovalDecision `json:"decision"`
	DecidedBy            string           `json:"decidedBy,omitempty"`
	Reason               string           `json:"reason,omitempty"`
}

// ServiceBindingApprovalStatus records when the latest decision was made.
type ServiceBindingApprovalStatus struct {
	DecidedAt  string      `json:"decidedAt,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}

// ServiceBindingApproval represents Provider owner approval/revocation state.
type ServiceBindingApproval struct {
	Name       string                       `json:"name"`
	Namespace  string                       `json:"namespace"`
	Generation int64                        `json:"generation,omitempty"`
	Spec       ServiceBindingApprovalSpec   `json:"spec"`
	Status     ServiceBindingApprovalStatus `json:"status,omitempty"`
}

// BindingPhase represents the negotiated lifecycle phase of a ServiceBinding.
type BindingPhase string

const (
	BindingPendingApproval   BindingPhase = "PendingApproval"
	BindingActive            BindingPhase = "Active"
	BindingRejected          BindingPhase = "Rejected"
	BindingSuspended         BindingPhase = "Suspended"
	BindingRevoked           BindingPhase = "Revoked"
	BindingExportUnavailable BindingPhase = "ExportUnavailable"
)

// ProviderRef points to the Provider Project's ServiceExport.
type ProviderRef struct {
	Namespace  string `json:"namespace"`
	ExportName string `json:"exportName"`
}

// ProviderHealth projects Provider SLO health into Consumer ServiceBinding status.
type ProviderHealth struct {
	Health             string `json:"health,omitempty"`
	AvailabilityTarget string `json:"availabilityTarget,omitempty"`
	P99LatencyMs       int64  `json:"p99LatencyMs,omitempty"`
	ObservedP99Ms      int64  `json:"observedP99Ms,omitempty"`
	Availability5m     string `json:"availability5m,omitempty"`
	LastSyncedAt       string `json:"lastSyncedAt,omitempty"`
}

// ApprovalSummary summarizes the Provider-side ServiceBindingApproval state.
type ApprovalSummary struct {
	State       ApprovalDecision `json:"state,omitempty"`
	ApprovalRef *BindingRef      `json:"approvalRef,omitempty"`
	DecidedBy   string           `json:"decidedBy,omitempty"`
	DecidedAt   string           `json:"decidedAt,omitempty"`
	Reason      string           `json:"reason,omitempty"`
}

// ServiceBindingSpec is written in the Consumer Project namespace to request
// access to a Provider ServiceExport.
type ServiceBindingSpec struct {
	ProviderRef              ProviderRef `json:"providerRef"`
	RequestedVersion         string      `json:"requestedVersion"`
	RequestedOperations      []string    `json:"requestedOperations"`
	RequestedQuota           QuotaSpec   `json:"requestedQuota"`
	LocalResourceBindingName string      `json:"localResourceBindingName"`
	Purpose                  string      `json:"purpose,omitempty"`
	ExpiresAt                string      `json:"expiresAt,omitempty"`
}

// ServiceBindingStatus is populated exclusively by the extension controller.
type ServiceBindingStatus struct {
	Phase                    BindingPhase    `json:"phase,omitempty"`
	Bound                    bool            `json:"bound,omitempty"`
	ObservedExportGeneration int64           `json:"observedExportGeneration,omitempty"`
	EffectiveVersion         string          `json:"effectiveVersion,omitempty"`
	EffectiveRisk            string          `json:"effectiveRisk,omitempty"`
	EffectiveOperations      []string        `json:"effectiveOperations,omitempty"`
	EffectiveQuota           QuotaSpec       `json:"effectiveQuota,omitempty"`
	BindingDigest            string          `json:"bindingDigest,omitempty"`
	ProviderHealth           ProviderHealth  `json:"providerHealth,omitempty"`
	Approval                 ApprovalSummary `json:"approval,omitempty"`
	Conditions               []Condition     `json:"conditions,omitempty"`
}

// ServiceBinding represents a Consumer Project's binding contract.
type ServiceBinding struct {
	Name       string               `json:"name"`
	Namespace  string               `json:"namespace"`
	Generation int64                `json:"generation,omitempty"`
	Spec       ServiceBindingSpec   `json:"spec"`
	Status     ServiceBindingStatus `json:"status,omitempty"`
}

// KernelRef mirrors envkernel.io/v1alpha1 ResourceRef without importing kernel api/.
type KernelRef struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// ResourceBindingProjection models the status/metadata projected onto the
// Consumer Project's core envkernel.io/v1alpha1 ResourceBinding(form: SharedProvider).
type ResourceBindingProjection struct {
	Namespace   string      `json:"namespace"`
	Name        string      `json:"name"`
	Form        string      `json:"form"` // always "SharedProvider"
	TargetRef   KernelRef   `json:"targetRef"`
	ProviderRef KernelRef   `json:"providerRef"`
	Risk        string      `json:"risk"`
	Bound       bool        `json:"bound"`
	Conditions  []Condition `json:"conditions,omitempty"`
}

// BindingSnapshot is the compact runtime liveness record shared between the
// extension controller, Consumer OBO Broker, and Provider Boundary Gate.
type BindingSnapshot struct {
	ConsumerNamespace   string       `json:"consumerNamespace"`
	BindingName         string       `json:"bindingName"`
	ProviderNamespace   string       `json:"providerNamespace"`
	ExportName          string       `json:"exportName"`
	Phase               BindingPhase `json:"phase"`
	Bound               bool         `json:"bound"`
	EffectiveVersion    string       `json:"effectiveVersion"`
	EffectiveRisk       string       `json:"effectiveRisk"`
	EffectiveOperations []string     `json:"effectiveOperations"`
	EffectiveQuota      QuotaSpec    `json:"effectiveQuota"`
	BindingDigest       string       `json:"bindingDigest"`
	ExpiresAt           string       `json:"expiresAt,omitempty"`
	Reason              string       `json:"reason,omitempty"`
	UpdatedAt           string       `json:"updatedAt,omitempty"`
}

// Ref returns "<consumerNamespace>/<bindingName>".
func (s BindingSnapshot) Ref() string {
	return s.ConsumerNamespace + "/" + s.BindingName
}

// ProviderReceipt is the non-secret signed/hashed attestation returned by the
// Provider Boundary Gate and serialized into Consumer contract fields (D4).
type ProviderReceipt struct {
	ProviderProject        string `json:"providerProject"`
	ServiceExport          string `json:"serviceExport"`
	ExportVersion          string `json:"exportVersion"`
	BindingRef             string `json:"bindingRef"`
	BindingDigest          string `json:"bindingDigest"`
	CorrelationID          string `json:"correlationID"`
	CredentialRef          string `json:"credentialRef,omitempty"`
	ProviderEvidenceID     string `json:"providerEvidenceID"`
	ProviderEvidenceDigest string `json:"providerEvidenceDigest"`
	ProviderPolicyDigest   string `json:"providerPolicyDigest"`
	Decision               string `json:"decision"` // Allow | Deny
	ReasonCode             string `json:"reasonCode"`
	DecidedAt              string `json:"decidedAt"`
}

// ProviderAuditRecord is sealed independently inside the Provider's audit
// storage. It deliberately omits raw OBO tokens, Consumer prompts, ToolGrants,
// and Provider Cedar policy source text.
type ProviderAuditRecord struct {
	ProviderEvidenceID     string `json:"providerEvidenceID"`
	ProviderProject        string `json:"providerProject"`
	ServiceExport          string `json:"serviceExport"`
	ExportVersion          string `json:"exportVersion"`
	ConsumerProject        string `json:"consumerProject,omitempty"`
	BindingRef             string `json:"bindingRef,omitempty"`
	BindingDigest          string `json:"bindingDigest,omitempty"`
	ActorExecutor          string `json:"actorExecutor,omitempty"`
	OnBehalfOfAgent        string `json:"onBehalfOfAgent,omitempty"`
	PathRunID              string `json:"pathRunID,omitempty"`
	CorrelationID          string `json:"correlationID"`
	CredentialRef          string `json:"credentialRef,omitempty"`
	Operation              string `json:"operation,omitempty"`
	ItemCount              int64  `json:"itemCount,omitempty"`
	Decision               string `json:"decision"`
	ReasonCode             string `json:"reasonCode"`
	Detail                 string `json:"detail,omitempty"`
	ProviderPolicyDigest   string `json:"providerPolicyDigest"`
	DecidedAt              string `json:"decidedAt"`
	ProviderEvidenceDigest string `json:"providerEvidenceDigest,omitempty"`
}

// RiskCheckRequest is the Consumer -> Provider data-plane invocation payload.
type RiskCheckRequest struct {
	Operation     string            `json:"operation"`
	CorrelationID string            `json:"correlationID"`
	Items         []string          `json:"items,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// RiskCheckResponse is returned by the Provider risk-check service on both
// allow and deterministic gate denials.
type RiskCheckResponse struct {
	Allowed           bool            `json:"allowed"`
	Verdict           string          `json:"verdict,omitempty"`
	TicketID          string          `json:"ticketID,omitempty"`
	RiskScore         int64           `json:"riskScore,omitempty"`
	Duplicate         bool            `json:"duplicate,omitempty"`
	RetryAfterSeconds int64           `json:"retryAfterSeconds,omitempty"`
	Message           string          `json:"message,omitempty"`
	Receipt           ProviderReceipt `json:"receipt"`
}

// CanonicalSHA256 computes a deterministic "sha256:<hex>" digest of v.
func CanonicalSHA256(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("CanonicalSHA256 marshal: %v", err))
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
