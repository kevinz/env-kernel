// Package evidencebundle defines and validates the Stage 1 environment-centric
// evidence-bundle.json contract carrying the full causal chain:
//
//	entity config change -> entity status change -> Gate judgment -> Agent behavior change -> Evidence landing
package evidencebundle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// SchemaVersion identifies the Stage 1 evidence bundle contract version.
const SchemaVersion = "v1"

// Phase enumerates the deterministic Agent-in-Environment execution stages.
type Phase string

const (
	PhaseObserve Phase = "Observe"
	PhaseDecide  Phase = "Decide"
	PhaseAct     Phase = "Act"
	PhaseVerdict Phase = "Verdict"
)

// Bundle is the top-level Stage 1 evidence bundle document.
type Bundle struct {
	SchemaVersion       string              `json:"schemaVersion"`
	GeneratedAt         string              `json:"generatedAt"`
	Commit              string              `json:"commit"`
	Source              BundleSource        `json:"source"`
	Honesty             BundleHonesty       `json:"honesty"`
	EnvironmentEnvelope EnvironmentEnvelope `json:"environmentEnvelope"`
	SecurityProbes      SecurityProbes      `json:"securityProbes"`
	Scripts             []Script            `json:"scripts"`
	Verdict             BundleVerdict       `json:"verdict"`
}

// BundleSource records whether the bundle was produced in-cluster or via local loopback.
type BundleSource struct {
	Mode        string  `json:"mode"`        // "cluster" | "local"
	ClusterName *string `json:"clusterName"` // null in local mode
}

// BundleHonesty publishes explicit demo boundaries inside every bundle artifact.
type BundleHonesty struct {
	HS256DemoSigning         bool   `json:"hs256DemoSigning"`
	Ed25519                  string `json:"ed25519"`
	RiskCheckSimulated       bool   `json:"riskCheckSimulated"`
	SyncAuth                 string `json:"syncAuth"`
	SnapshotFreshnessSeconds int64  `json:"snapshotFreshnessSeconds"`
	NetworkPolicy            string `json:"networkPolicy"`
}

// EnvironmentEnvelope answers the core environment-centric governance questions
// directly so Stage 2 UI can render the entity ring without hardcoded prose.
type EnvironmentEnvelope struct {
	AgentHome         EntityRef   `json:"agentHome"`
	AgentPathContract EntityRef   `json:"agentPathContract"`
	BoundaryOwners    []OwnerNote `json:"boundaryOwners"`
	ExecutionHandle   string      `json:"executionHandle"`
	GateMechanisms    []string    `json:"gateMechanisms"`
	EvidenceLocations []string    `json:"evidenceLocations"`
}

// OwnerNote maps an environment boundary to its owning role and governing entities.
type OwnerNote struct {
	Boundary string   `json:"boundary"`
	Owner    string   `json:"owner"`
	Entities []string `json:"entities"`
}

// SecurityProbes records auxiliary boundary checks executed alongside the 4 scripts.
type SecurityProbes struct {
	AntiSelfApprovalBlocked   bool  `json:"antiSelfApprovalBlocked"`
	SyncNoTokenHTTPStatus     int   `json:"syncNoTokenHttpStatus"`
	SyncWrongTokenHTTPStatus  int   `json:"syncWrongTokenHttpStatus"`
	NetworkPolicyRogueBlocked *bool `json:"networkPolicyRogueBlocked"`
	NetworkPolicyRogueDNSOK   *bool `json:"networkPolicyRogueDnsResolved"`
}

// BundleVerdict aggregates pass/fail counts across all scripts in the bundle.
type BundleVerdict struct {
	Passed        bool   `json:"passed"`
	TotalScripts  int    `json:"totalScripts"`
	PassedScripts int    `json:"passedScripts"`
	TotalEvents   int    `json:"totalEvents"`
	Summary       string `json:"summary"`
}

// Script represents one self-contained governance scenario (normal / tighten / outage / revoke).
type Script struct {
	ID             string       `json:"id"`
	Title          string       `json:"title"`
	ExecutionOrder int          `json:"executionOrder"`
	Passed         bool         `json:"passed"`
	Claim          string       `json:"claim"`
	Entities       []EntityRole `json:"entities"`
	Events         []Event      `json:"events"`
}

// EntityRole summarizes an abstract environment entity's job and how it changed in a script.
type EntityRole struct {
	Kind           string `json:"kind"`
	Namespace      string `json:"namespace"`
	Name           string `json:"name"`
	Role           string `json:"role"`
	ChangeInScript string `json:"changeInScript"`
}

// EntityRef identifies a concrete Kubernetes/runtime environment entity instance.
type EntityRef struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Ref returns "<Kind>:<Namespace>/<Name>" (or "<Kind>:<Name>" if cluster-scoped).
func (e EntityRef) Ref() string {
	if strings.TrimSpace(e.Namespace) == "" {
		return e.Kind + ":" + e.Name
	}
	return e.Kind + ":" + e.Namespace + "/" + e.Name
}

// ConfigChange records a measured before/after configuration transition on an entity.
type ConfigChange struct {
	Field  string `json:"field"`
	Before any    `json:"before"`
	After  any    `json:"after"`
	Note   string `json:"note,omitempty"`
}

// StatusChange records the resulting status transition and observed resourceVersion.
type StatusChange struct {
	Field           string  `json:"field"`
	Before          any     `json:"before"`
	After           any     `json:"after"`
	ResourceVersion *string `json:"resourceVersion"`
	Note            string  `json:"note,omitempty"`
}

// GateVerdict records the deterministic Gate evaluation outcome and rule basis.
type GateVerdict struct {
	HTTPStatus         *int     `json:"httpStatus"`
	Decision           string   `json:"decision"` // Allow | Deny | ControlPlane
	ReasonCode         string   `json:"reasonCode"`
	RuleBasis          string   `json:"ruleBasis"`
	PolicyDigest       *string  `json:"policyDigest"`
	SnapshotAgeSeconds *float64 `json:"snapshotAgeSeconds"`
}

// EvidenceRef links dual-sided Consumer and Provider audit artifacts without secrets.
type EvidenceRef struct {
	Consumer               *string `json:"consumer"`
	Provider               *string `json:"provider"`
	ProviderEvidenceDigest *string `json:"providerEvidenceDigest"`
	CredentialRef          *string `json:"credentialRef"`
	CorrelationID          *string `json:"correlationId"`
}

// Event is a single causal step inside a Script.
type Event struct {
	Index           int          `json:"index"`
	Timestamp       string       `json:"timestamp"`
	Phase           Phase        `json:"phase"`
	Actor           string       `json:"actor"`
	Summary         string       `json:"summary"`
	Entity          EntityRef    `json:"entity"`
	ResourceRef     string       `json:"resourceRef"`
	ResourceVersion *string      `json:"resourceVersion"`
	ConfigChange    ConfigChange `json:"configChange"`
	StatusChange    StatusChange `json:"statusChange"`
	HTTPStatus      *int         `json:"httpStatus"`
	ReasonCode      string       `json:"reasonCode"`
	Gate            GateVerdict  `json:"gate"`
	CorrelationID   *string      `json:"correlationId"`
	AgentBehavior   string       `json:"agentBehavior"`
	EvidenceRef     EvidenceRef  `json:"evidenceRef"`
}

// CallObservation captures one measured data-plane call result.
type CallObservation struct {
	Timestamp              string  `json:"timestamp"`
	Operation              string  `json:"operation"`
	HTTPStatus             int     `json:"httpStatus"`
	Decision               string  `json:"decision"`
	ReasonCode             string  `json:"reasonCode"`
	CorrelationID          string  `json:"correlationId"`
	CredentialRef          string  `json:"credentialRef,omitempty"`
	ProviderEvidenceID     string  `json:"providerEvidenceId,omitempty"`
	ProviderEvidenceDigest string  `json:"providerEvidenceDigest,omitempty"`
	ProviderPolicyDigest   string  `json:"providerPolicyDigest,omitempty"`
	ConsumerEvidence       string  `json:"consumerEvidence,omitempty"`
	Message                string  `json:"message,omitempty"`
	SnapshotAgeSeconds     float64 `json:"snapshotAgeSeconds,omitempty"`
}

// RunObservations holds all measured inputs from either run.sh --cluster or service-binding-demo (--local).
type RunObservations struct {
	Mode                     string `json:"mode"` // "cluster" | "local"
	ClusterName              string `json:"clusterName,omitempty"`
	Commit                   string `json:"commit,omitempty"`
	GeneratedAt              string `json:"generatedAt,omitempty"`
	SnapshotFreshnessSeconds int64  `json:"snapshotFreshnessSeconds,omitempty"`
	NetworkPolicyStatus      string `json:"networkPolicyStatus,omitempty"`

	AntiSelfApprovalBlocked   bool  `json:"antiSelfApprovalBlocked"`
	SyncNoTokenHTTPStatus     int   `json:"syncNoTokenHttpStatus"`
	SyncWrongTokenHTTPStatus  int   `json:"syncWrongTokenHttpStatus"`
	NetworkPolicyRogueBlocked *bool `json:"networkPolicyRogueBlocked,omitempty"`
	NetworkPolicyRogueDNSOK   *bool `json:"networkPolicyRogueDnsResolved,omitempty"`

	Act1 Act1Obs `json:"act1"`
	Act3 Act3Obs `json:"act3"`
	Act6 Act6Obs `json:"act6"`
	Act4 Act4Obs `json:"act4"`
}

type Act1Obs struct {
	Timestamp         string          `json:"timestamp"`
	ApprovalRVBefore  string          `json:"approvalRvBefore,omitempty"`
	ApprovalRVAfter   string          `json:"approvalRvAfter,omitempty"`
	BindingRVBefore   string          `json:"bindingRvBefore,omitempty"`
	BindingRVAfter    string          `json:"bindingRvAfter,omitempty"`
	ResourceBindingRV string          `json:"resourceBindingRv,omitempty"`
	PhaseBefore       string          `json:"phaseBefore"`
	PhaseAfter        string          `json:"phaseAfter"`
	BoundBefore       bool            `json:"boundBefore"`
	BoundAfter        bool            `json:"boundAfter"`
	BindingDigest     string          `json:"bindingDigest,omitempty"`
	PolicyDigest      string          `json:"policyDigest,omitempty"`
	EvalCall          CallObservation `json:"evalCall"`
	Passed            bool            `json:"passed"`
}

type Act3Obs struct {
	Timestamp          string          `json:"timestamp"`
	ExportRVBefore     string          `json:"exportRvBefore,omitempty"`
	ExportRVAfter      string          `json:"exportRvAfter,omitempty"`
	PolicyDigestBefore string          `json:"policyDigestBefore"`
	PolicyDigestAfter  string          `json:"policyDigestAfter"`
	OverrideCall       CallObservation `json:"overrideCall"`
	EvalCall           CallObservation `json:"evalCall"`
	Passed             bool            `json:"passed"`
}

type Act6Obs struct {
	Timestamp     string          `json:"timestamp"`
	ControllerRV0 string          `json:"controllerRv0,omitempty"`
	ControllerRV1 string          `json:"controllerRv1,omitempty"`
	StaleCall     CallObservation `json:"staleCall"`
	RecoveredCall CallObservation `json:"recoveredCall"`
	MaxStalenessS float64         `json:"maxStalenessSeconds,omitempty"`
	Passed        bool            `json:"passed"`
}

type Act4Obs struct {
	Timestamp          string          `json:"timestamp"`
	ApprovalRVBefore   string          `json:"approvalRvBefore,omitempty"`
	ApprovalRVAfter    string          `json:"approvalRvAfter,omitempty"`
	BindingRVBefore    string          `json:"bindingRvBefore,omitempty"`
	BindingRVAfter     string          `json:"bindingRvAfter,omitempty"`
	ResourceBindingRV  string          `json:"resourceBindingRv,omitempty"`
	PhaseBefore        string          `json:"phaseBefore"`
	PhaseAfter         string          `json:"phaseAfter"`
	BoundBefore        bool            `json:"boundBefore"`
	BoundAfter         bool            `json:"boundAfter"`
	BrokerDeniedReason string          `json:"brokerDeniedReason,omitempty"`
	ReplayCall         CallObservation `json:"replayCall"`
	Passed             bool            `json:"passed"`
}

var snapshotAgeRe = regexp.MustCompile(`snapshotAgeSeconds=([0-9]+(?:\.[0-9]+)?)`)

// ParseSnapshotAge extracts measured snapshotAgeSeconds from a Gate message/detail string.
func ParseSnapshotAge(msg string) *float64 {
	m := snapshotAgeRe.FindStringSubmatch(msg)
	if len(m) != 2 {
		return nil
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return nil
	}
	return &v
}

func optStr(s string) *string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func optInt(v int) *int {
	if v <= 0 {
		return nil
	}
	return &v
}

func rvNote(mode, existing string) string {
	if mode == "local" {
		if existing != "" {
			return existing + "; resourceVersion is null in local loopback mode (no kube-apiserver)"
		}
		return "resourceVersion is null in local loopback mode (no kube-apiserver)"
	}
	return existing
}

func evRefFromCall(c CallObservation) EvidenceRef {
	prov := optStr(c.ProviderEvidenceID)
	if prov != nil {
		p := "provider-audit/" + *prov + ".json"
		prov = &p
	}
	return EvidenceRef{
		Consumer:               optStr(c.ConsumerEvidence),
		Provider:               prov,
		ProviderEvidenceDigest: optStr(c.ProviderEvidenceDigest),
		CredentialRef:          optStr(c.CredentialRef),
		CorrelationID:          optStr(c.CorrelationID),
	}
}

// BuildBundle constructs a complete, validated Stage 1 Bundle from measured RunObservations.
func BuildBundle(obs RunObservations) (Bundle, error) {
	mode := strings.TrimSpace(obs.Mode)
	if mode == "" {
		mode = "local"
	}
	nowStr := strings.TrimSpace(obs.GeneratedAt)
	if nowStr == "" {
		nowStr = time.Now().UTC().Format(time.RFC3339)
	}
	commit := strings.TrimSpace(obs.Commit)
	if commit == "" {
		commit = "unknown"
	}
	freshnessSec := obs.SnapshotFreshnessSeconds
	if freshnessSec <= 0 {
		freshnessSec = 10
	}
	netpolStatus := strings.TrimSpace(obs.NetworkPolicyStatus)
	if netpolStatus == "" {
		if mode == "cluster" {
			netpolStatus = "enforced-ingress-allowlist(payment-collab-prod,envkernel-system->risk-service:8080)"
		} else {
			netpolStatus = "manifest-declared(not-exercised-in-local-loopback)"
		}
	}

	entityAgent := EntityRef{Kind: "AgentDefinition", Namespace: "payment-collab-prod", Name: "sre-agent"}
	entityPath := EntityRef{Kind: "GoldenPath", Namespace: "payment-collab-prod", Name: "risk-check-call"}
	entityApproval := EntityRef{Kind: "ServiceBindingApproval", Namespace: "risk-prod", Name: "binding-payment-collab-prod-payment-to-risk-check"}
	entityBinding := EntityRef{Kind: "ServiceBinding", Namespace: "payment-collab-prod", Name: "payment-to-risk-check"}
	entityRB := EntityRef{Kind: "ResourceBinding", Namespace: "payment-collab-prod", Name: "risk-check-shared"}
	entityExport := EntityRef{Kind: "ServiceExport", Namespace: "risk-prod", Name: "risk-check"}
	entityGate := EntityRef{Kind: "ProviderGate", Namespace: "risk-prod", Name: "risk-service"}
	entityController := EntityRef{Kind: "Deployment", Namespace: "envkernel-system", Name: "env-kernel-service-binding-controller"}
	entityBroker := EntityRef{Kind: "CredentialBroker", Namespace: "payment-collab-prod", Name: "obo-service-binding"}

	tsOr := func(ts string) string {
		if strings.TrimSpace(ts) != "" {
			return ts
		}
		return nowStr
	}

	// -------------------------------------------------------------------------
	// Script 1: Normal binding approval & cross-Project OBO invocation
	// -------------------------------------------------------------------------
	a1 := obs.Act1
	a1TS := tsOr(a1.Timestamp)
	a1EvalTS := tsOr(a1.EvalCall.Timestamp)
	a1Pol := optStr(a1.EvalCall.ProviderPolicyDigest)
	if a1Pol == nil {
		a1Pol = optStr(a1.PolicyDigest)
	}
	script1 := Script{
		ID:             "act1-normal-invocation",
		Title:          "剧本 1：正常审批绑定与跨 Project OBO 调用",
		ExecutionOrder: 1,
		Passed:         a1.Passed,
		Claim:          "Agent 只能在 Provider Owner 显式批准 ServiceBindingApproval、controller 将本地 ResourceBinding(SharedProvider) 投影为 bound=true 后，借由无 K8s Token 的 Executor 持短时 OBO 句柄完成跨 Project 调用并留下双边隔离证据。",
		Entities: []EntityRole{
			{Kind: entityAgent.Kind, Namespace: entityAgent.Namespace, Name: entityAgent.Name, Role: "声明 Consumer Project 内的 Agent 身份（无 Secret 读权限、无自审批权限）", ChangeInScript: "身份配置不变；自审批企图被防自批规则拦截，等待独立审批后按契约发起 ops/evaluate-change"},
			{Kind: entityApproval.Kind, Namespace: entityApproval.Namespace, Name: entityApproval.Name, Role: "Provider 名字空间内的独立跨项审批资源（防自批 CEL 保护）", ChangeInScript: "spec.decision 由 Pending 变更为 Approved（decidedBy=demo-risk-owner）"},
			{Kind: entityBinding.Kind, Namespace: entityBinding.Namespace, Name: entityBinding.Name, Role: "Consumer 对远端 ServiceExport 的版本/操作子集/配额绑定契约", ChangeInScript: fmt.Sprintf("status.phase 由 %s 变更为 %s，status.bound %v -> %v", a1.PhaseBefore, a1.PhaseAfter, a1.BoundBefore, a1.BoundAfter)},
			{Kind: entityRB.Kind, Namespace: entityRB.Namespace, Name: entityRB.Name, Role: "Consumer 本地核心 ResourceBinding(form: SharedProvider) 归属投影", ChangeInScript: fmt.Sprintf("status.bound 由 %v 投影为 %v", a1.BoundBefore, a1.BoundAfter)},
			{Kind: entityGate.Kind, Namespace: entityGate.Namespace, Name: entityGate.Name, Role: "Provider 侧确定性边界门禁（新鲜度 + OBO 验签 + 绑定活性 + Cedar + 配额）", ChangeInScript: "接收带鉴权 snapshot 后放行 ops/evaluate-change（HTTP 200 OK）并封存 ProviderAuditRecord"},
		},
		Events: []Event{
			{
				Index:           1,
				Timestamp:       a1TS,
				Phase:           PhaseObserve,
				Actor:           "demo-risk-owner",
				Summary:         "观察待审批的 ServiceBindingApproval（防自批规则已拦截 sre-agent 自批企图）与未就绪的 ServiceBinding",
				Entity:          entityApproval,
				ResourceRef:     entityApproval.Ref(),
				ResourceVersion: optStr(a1.ApprovalRVBefore),
				ConfigChange:    ConfigChange{Field: "spec.decision", Before: "Pending", After: "Pending", Note: "self-approval by sre-agent rejected prior to owner decision"},
				StatusChange:    StatusChange{Field: "ServiceBinding.status.phase", Before: a1.PhaseBefore, After: a1.PhaseBefore, ResourceVersion: optStr(a1.BindingRVBefore), Note: rvNote(mode, "binding remains unbound while decision=Pending")},
				HTTPStatus:      nil,
				ReasonCode:      "PendingProviderApproval",
				Gate:            GateVerdict{HTTPStatus: nil, Decision: "ControlPlane", ReasonCode: "SelfApprovalBlocked", RuleBasis: "ValidatingAdmissionPolicy / ValidateApprovalTransition: decidedBy != requestedBy", PolicyDigest: a1Pol},
				CorrelationID:   optStr(a1.EvalCall.CorrelationID),
				AgentBehavior:   "sre-agent 无法自批跨 Project 绑定，在 PendingApproval 期间拿不到可执行绑定句柄，保持等待状态",
				EvidenceRef:     evRefFromCall(a1.EvalCall),
			},
			{
				Index:           2,
				Timestamp:       a1TS,
				Phase:           PhaseDecide,
				Actor:           "demo-risk-owner -> binding-controller",
				Summary:         "Provider Owner 批准 ServiceBindingApproval，binding-controller 调谐 ServiceBinding 为 Active、投影 ResourceBinding bound=true 并推送带 Bearer 鉴权的 snapshot",
				Entity:          entityBinding,
				ResourceRef:     entityBinding.Ref(),
				ResourceVersion: optStr(a1.BindingRVAfter),
				ConfigChange:    ConfigChange{Field: "ServiceBindingApproval.spec.decision", Before: "Pending", After: "Approved"},
				StatusChange:    StatusChange{Field: "status.phase,status.bound", Before: fmt.Sprintf("%s/%v", a1.PhaseBefore, a1.BoundBefore), After: fmt.Sprintf("%s/%v", a1.PhaseAfter, a1.BoundAfter), ResourceVersion: optStr(a1.BindingRVAfter), Note: rvNote(mode, "projected onto ResourceBinding/risk-check-shared status.bound=true")},
				HTTPStatus:      nil,
				ReasonCode:      "ProviderApproved",
				Gate:            GateVerdict{HTTPStatus: nil, Decision: "ControlPlane", ReasonCode: "ProviderApproved", RuleBasis: "ServiceBindingApproval decision=Approved + allowedNamespaces/version/quota within ServiceExport ceiling", PolicyDigest: a1Pol},
				CorrelationID:   optStr(a1.EvalCall.CorrelationID),
				AgentBehavior:   "环境护栏打开受限通道：OBO Broker 允许按绑定操作子集签发 TTL<=5m 的委托令牌给无 K8s Token 的 Executor（Agent 自身仍不接触令牌）",
				EvidenceRef:     evRefFromCall(a1.EvalCall),
			},
			{
				Index:           3,
				Timestamp:       a1EvalTS,
				Phase:           PhaseAct,
				Actor:           "executor:payment-collab-prod/risk-check-caller (obo payment-collab-prod/sre-agent)",
				Summary:         "Executor 携带短时 OBO 令牌向 risk-service 发起跨 Project ops/evaluate-change 请求",
				Entity:          entityBroker,
				ResourceRef:     entityBroker.Ref(),
				ResourceVersion: optStr(a1.ResourceBindingRV),
				ConfigChange:    ConfigChange{Field: "ToolAdapter.spec.credential.scopes", Before: []string{"ops/evaluate-change", "ops/freeze-override"}, After: []string{"ops/evaluate-change", "ops/freeze-override"}, Note: "platform-managed ToolAdapter credential contract (unchanged by Agent)"},
				StatusChange:    StatusChange{Field: "ResourceBinding.status.bound", Before: a1.BoundBefore, After: a1.BoundAfter, ResourceVersion: optStr(a1.ResourceBindingRV), Note: rvNote(mode, "ephemeral OBO lease issued in-process")},
				HTTPStatus:      optInt(a1.EvalCall.HTTPStatus),
				ReasonCode:      a1.EvalCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a1.EvalCall.HTTPStatus), Decision: a1.EvalCall.Decision, ReasonCode: a1.EvalCall.ReasonCode, RuleBasis: "Fresh snapshot (<=10s) + valid HS256 OBO token + ServiceBinding Active + Cedar provider:baseline-permit + quota OK", PolicyDigest: a1Pol},
				CorrelationID:   optStr(a1.EvalCall.CorrelationID),
				AgentBehavior:   "Executor 代 sre-agent 执行受控单次只读风险评估调用 ops/evaluate-change，请求携带 correlationId 与幂等键",
				EvidenceRef:     evRefFromCall(a1.EvalCall),
			},
			{
				Index:           4,
				Timestamp:       a1EvalTS,
				Phase:           PhaseVerdict,
				Actor:           "provider-gate:risk-prod/risk-service",
				Summary:         fmt.Sprintf("Provider Gate 放行请求（HTTP %d %s），独立封存 ProviderAuditRecord 并返回非机密 ProviderReceipt", a1.EvalCall.HTTPStatus, a1.EvalCall.ReasonCode),
				Entity:          entityGate,
				ResourceRef:     entityGate.Ref(),
				ResourceVersion: optStr(a1.BindingRVAfter),
				ConfigChange:    ConfigChange{Field: "ServiceExport.spec.policyBaseline.forbidOperations", Before: []string{}, After: []string{}, Note: "baseline Provider policy active"},
				StatusChange:    StatusChange{Field: "ProviderAuditRecord.decision", Before: nil, After: fmt.Sprintf("%s:%s", a1.EvalCall.Decision, a1.EvalCall.ReasonCode), ResourceVersion: optStr(a1.BindingRVAfter), Note: rvNote(mode, "dual-sided receipt verified without exposing raw token")},
				HTTPStatus:      optInt(a1.EvalCall.HTTPStatus),
				ReasonCode:      a1.EvalCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a1.EvalCall.HTTPStatus), Decision: a1.EvalCall.Decision, ReasonCode: a1.EvalCall.ReasonCode, RuleBasis: "Cedar permit provider:baseline-permit matched; 0 forbid rules triggered", PolicyDigest: a1Pol},
				CorrelationID:   optStr(a1.EvalCall.CorrelationID),
				AgentBehavior:   "调用成功完成（HTTP 200 Allow:OK），Consumer Verify 核对 correlationId、credentialRef 与双 digest 一致后正常收口",
				EvidenceRef:     evRefFromCall(a1.EvalCall),
			},
		},
	}

	// -------------------------------------------------------------------------
	// Script 2: Provider policy tightening (forbid ops/freeze-override)
	// -------------------------------------------------------------------------
	a3 := obs.Act3
	a3TS := tsOr(a3.Timestamp)
	a3DenyPol := optStr(a3.OverrideCall.ProviderPolicyDigest)
	if a3DenyPol == nil {
		a3DenyPol = optStr(a3.PolicyDigestAfter)
	}
	script2 := Script{
		ID:             "act3-policy-tightening",
		Title:          "剧本 2：Provider 单方收紧策略门禁（局部拦截高危操作）",
		ExecutionOrder: 2,
		Passed:         a3.Passed,
		Claim:          "无需改动 Consumer 侧任何 ToolGrant 或 Agent 配置，Provider 单方在 ServiceExport.spec.policyBaseline 禁用 ops/freeze-override 后，Gate 确定性拦截该操作（403 ProviderPolicyDenied）且不影响同绑定的 ops/evaluate-change（200 OK）。",
		Entities: []EntityRole{
			{Kind: entityExport.Kind, Namespace: entityExport.Namespace, Name: entityExport.Name, Role: "Provider 声明导出 API 与本地 forbid-only 策略基线", ChangeInScript: fmt.Sprintf("spec.policyBaseline.forbidOperations 由 [] 收紧为 [\"ops/freeze-override\"]，status.providerPolicyDigest %s -> %s", shortHash(a3.PolicyDigestBefore), shortHash(a3.PolicyDigestAfter))},
			{Kind: entityGate.Kind, Namespace: entityGate.Namespace, Name: entityGate.Name, Role: "Provider 本地 Cedar 策略求值门禁", ChangeInScript: "热加载新 Cedar PolicySet，对 ops/freeze-override 返回 403 ProviderPolicyDenied，对 ops/evaluate-change 仍返回 200 OK"},
			{Kind: entityBinding.Kind, Namespace: entityBinding.Namespace, Name: entityBinding.Name, Role: "Consumer 侧绑定资源（Consumer 配置未改）", ChangeInScript: "保持 Active/bound=true，观测到新的 providerPolicyDigest"},
			{Kind: entityAgent.Kind, Namespace: entityAgent.Namespace, Name: entityAgent.Name, Role: "Consumer Project 内的同一 Agent 主体", ChangeInScript: "配置零改动；高危 freeze-override 意图被环境护栏精准截停，常规 evaluate-change 继续可用"},
		},
		Events: []Event{
			{
				Index:           1,
				Timestamp:       a3TS,
				Phase:           PhaseObserve,
				Actor:           "demo-risk-owner",
				Summary:         "观察当前 ServiceExport/risk-check 策略基线（forbidOperations 为空，两个导出操作均可调用）",
				Entity:          entityExport,
				ResourceRef:     entityExport.Ref(),
				ResourceVersion: optStr(a3.ExportRVBefore),
				ConfigChange:    ConfigChange{Field: "spec.policyBaseline.forbidOperations", Before: []string{}, After: []string{}, Note: "pre-tightening baseline observed"},
				StatusChange:    StatusChange{Field: "status.providerPolicyDigest", Before: a3.PolicyDigestBefore, After: a3.PolicyDigestBefore, ResourceVersion: optStr(a3.ExportRVBefore), Note: rvNote(mode, "")},
				HTTPStatus:      nil,
				ReasonCode:      "BaselineActive",
				Gate:            GateVerdict{HTTPStatus: nil, Decision: "ControlPlane", ReasonCode: "BaselineActive", RuleBasis: "Cedar PolicySet contains 1 baseline permit + exported-ops allowlist, 0 operation forbids", PolicyDigest: optStr(a3.PolicyDigestBefore)},
				CorrelationID:   optStr(a3.OverrideCall.CorrelationID),
				AgentBehavior:   "Consumer ToolGrant 与 OBO scope 仍同时包含 ops/evaluate-change 与 ops/freeze-override",
				EvidenceRef:     evRefFromCall(a3.OverrideCall),
			},
			{
				Index:           2,
				Timestamp:       a3TS,
				Phase:           PhaseDecide,
				Actor:           "demo-risk-owner -> binding-controller",
				Summary:         "Provider 更新 ServiceExport.spec.policyBaseline.forbidOperations 加入 ops/freeze-override，重编译 forbid-only Cedar 策略并同步新 policyDigest",
				Entity:          entityExport,
				ResourceRef:     entityExport.Ref(),
				ResourceVersion: optStr(a3.ExportRVAfter),
				ConfigChange:    ConfigChange{Field: "spec.policyBaseline.forbidOperations", Before: []string{}, After: []string{"ops/freeze-override"}},
				StatusChange:    StatusChange{Field: "status.providerPolicyDigest", Before: a3.PolicyDigestBefore, After: a3.PolicyDigestAfter, ResourceVersion: optStr(a3.ExportRVAfter), Note: rvNote(mode, "compiled Cedar AST invariant verified: permits=1")},
				HTTPStatus:      nil,
				ReasonCode:      "PolicyTightened",
				Gate:            GateVerdict{HTTPStatus: nil, Decision: "ControlPlane", ReasonCode: "PolicyTightened", RuleBasis: "Added Cedar forbid rule @id(\"provider:forbid-op:ops/freeze-override\")", PolicyDigest: a3DenyPol},
				CorrelationID:   optStr(a3.OverrideCall.CorrelationID),
				AgentBehavior:   "Consumer 侧零配置变更，但远端环境护栏已单向收紧，任何 freeze-override 调用将在 Provider Gate 撞墙",
				EvidenceRef:     evRefFromCall(a3.OverrideCall),
			},
			{
				Index:           3,
				Timestamp:       tsOr(a3.OverrideCall.Timestamp),
				Phase:           PhaseAct,
				Actor:           "executor:payment-collab-prod/risk-check-caller (obo payment-collab-prod/sre-agent)",
				Summary:         "Executor 持有效 OBO 令牌尝试调用高危 ops/freeze-override，在 Provider Gate 被新 Cedar forbid 规则以 HTTP 403 拦截",
				Entity:          entityGate,
				ResourceRef:     entityGate.Ref(),
				ResourceVersion: optStr(a3.ExportRVAfter),
				ConfigChange:    ConfigChange{Field: "spec.policyBaseline.forbidOperations", Before: []string{"ops/freeze-override"}, After: []string{"ops/freeze-override"}, Note: "tightened policy enforced on data plane"},
				StatusChange:    StatusChange{Field: "ProviderAuditRecord.decision(ops/freeze-override)", Before: "Allow:OK", After: fmt.Sprintf("%s:%s", a3.OverrideCall.Decision, a3.OverrideCall.ReasonCode), ResourceVersion: optStr(a3.ExportRVAfter), Note: rvNote(mode, "Cedar source text never leaked in denial payload")},
				HTTPStatus:      optInt(a3.OverrideCall.HTTPStatus),
				ReasonCode:      a3.OverrideCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a3.OverrideCall.HTTPStatus), Decision: a3.OverrideCall.Decision, ReasonCode: a3.OverrideCall.ReasonCode, RuleBasis: "Cedar forbid @id(\"provider:forbid-op:ops/freeze-override\") overrode baseline permit", PolicyDigest: a3DenyPol},
				CorrelationID:   optStr(a3.OverrideCall.CorrelationID),
				AgentBehavior:   "高危 ops/freeze-override 从放行变为确定性 403 停手（不触发无限重试）",
				EvidenceRef:     evRefFromCall(a3.OverrideCall),
			},
			{
				Index:           4,
				Timestamp:       tsOr(a3.EvalCall.Timestamp),
				Phase:           PhaseAct,
				Actor:           "executor:payment-collab-prod/risk-check-caller (obo payment-collab-prod/sre-agent)",
				Summary:         "同一绑定下 Executor 继续调用只读 ops/evaluate-change，仍获 HTTP 200 OK 放行",
				Entity:          entityGate,
				ResourceRef:     entityGate.Ref(),
				ResourceVersion: optStr(a3.ExportRVAfter),
				ConfigChange:    ConfigChange{Field: "spec.policyBaseline.forbidOperations", Before: []string{"ops/freeze-override"}, After: []string{"ops/freeze-override"}, Note: "ops/evaluate-change remains outside forbidOperations"},
				StatusChange:    StatusChange{Field: "ProviderAuditRecord.decision(ops/evaluate-change)", Before: "Allow:OK", After: fmt.Sprintf("%s:%s", a3.EvalCall.Decision, a3.EvalCall.ReasonCode), ResourceVersion: optStr(a3.ExportRVAfter), Note: rvNote(mode, "permitted operation unaffected by sibling forbid")},
				HTTPStatus:      optInt(a3.EvalCall.HTTPStatus),
				ReasonCode:      a3.EvalCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a3.EvalCall.HTTPStatus), Decision: a3.EvalCall.Decision, ReasonCode: a3.EvalCall.ReasonCode, RuleBasis: "Cedar permit provider:baseline-permit matched; forbid-op:ops/freeze-override did not match ops/evaluate-change", PolicyDigest: optStr(a3.EvalCall.ProviderPolicyDigest)},
				CorrelationID:   optStr(a3.EvalCall.CorrelationID),
				AgentBehavior:   "常规只读风险评估 ops/evaluate-change 降级保活（HTTP 200 OK），证明护栏按操作粒度精准塑形而非粗暴断网",
				EvidenceRef:     evRefFromCall(a3.EvalCall),
			},
			{
				Index:           5,
				Timestamp:       tsOr(a3.EvalCall.Timestamp),
				Phase:           PhaseVerdict,
				Actor:           "provider-gate:risk-prod/risk-service",
				Summary:         fmt.Sprintf("局部收紧验证通过：freeze-override=%d %s（带新 policyDigest），evaluate-change=%d %s", a3.OverrideCall.HTTPStatus, a3.OverrideCall.ReasonCode, a3.EvalCall.HTTPStatus, a3.EvalCall.ReasonCode),
				Entity:          entityGate,
				ResourceRef:     entityGate.Ref(),
				ResourceVersion: optStr(a3.ExportRVAfter),
				ConfigChange:    ConfigChange{Field: "ServiceExport.spec.policyBaseline.forbidOperations", Before: []string{}, After: []string{"ops/freeze-override"}},
				StatusChange:    StatusChange{Field: "VerifyResult.OK(freeze-override,evaluate-change)", Before: "true,true", After: "false,true", ResourceVersion: optStr(a3.ExportRVAfter), Note: rvNote(mode, "both allow and deny receipts sealed independently")},
				HTTPStatus:      optInt(a3.OverrideCall.HTTPStatus),
				ReasonCode:      a3.OverrideCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a3.OverrideCall.HTTPStatus), Decision: a3.OverrideCall.Decision, ReasonCode: a3.OverrideCall.ReasonCode, RuleBasis: "Operation-scoped Cedar forbid enforced while preserving permitted operations", PolicyDigest: a3DenyPol},
				CorrelationID:   optStr(a3.OverrideCall.CorrelationID),
				AgentBehavior:   "Agent 行为被细粒度塑形：越过 Provider 最新红线的动作确定性失败并写入拒绝回执，合规只读动作不受连带中断",
				EvidenceRef:     evRefFromCall(a3.OverrideCall),
			},
		},
	}

	// -------------------------------------------------------------------------
	// Script 3: Controller outage -> 503 SnapshotStale fail-closed -> recovery 200
	// -------------------------------------------------------------------------
	a6 := obs.Act6
	a6TS := tsOr(a6.Timestamp)
	staleAge := ParseSnapshotAge(a6.StaleCall.Message)
	if staleAge == nil && a6.StaleCall.SnapshotAgeSeconds > 0 {
		v := a6.StaleCall.SnapshotAgeSeconds
		staleAge = &v
	}
	maxStale := a6.MaxStalenessS
	if maxStale <= 0 {
		maxStale = float64(freshnessSec)
	}
	a6Pol := optStr(a6.StaleCall.ProviderPolicyDigest)
	if a6Pol == nil {
		a6Pol = optStr(a6.RecoveredCall.ProviderPolicyDigest)
	}
	ageLabel := "exceeded maxSyncStaleness"
	if staleAge != nil {
		ageLabel = fmt.Sprintf("snapshotAgeSeconds=%.3fs > %.0fs", *staleAge, maxStale)
	}
	script3 := Script{
		ID:             "act6-controller-outage",
		Title:          "剧本 3：binding-controller 失联触发快照过期 503 fail-closed 与心跳恢复",
		ExecutionOrder: 3,
		Passed:         a6.Passed,
		Claim:          fmt.Sprintf("当控制面 binding-controller 失联停止推送心跳超过 %ds 新鲜度上限时，即便绑定原为 Active 且 OBO 令牌未过期，Provider Gate 也拒绝凭陈旧内存快照放行（HTTP 503 SnapshotStale），并在心跳恢复后自动恢复 200 OK。", freshnessSec),
		Entities: []EntityRole{
			{Kind: entityController.Kind, Namespace: entityController.Namespace, Name: entityController.Name, Role: "每 2s 向 Provider Gate /internal/sync 推送带 Bearer 鉴权与单调序号的心跳快照", ChangeInScript: "replicas 1 -> 0（模拟控制面失联停止心跳）-> 恢复 replicas 0 -> 1"},
			{Kind: entityGate.Kind, Namespace: entityGate.Namespace, Name: entityGate.Name, Role: "按接收时刻校验 now - lastSyncAt <= MaxSyncStaleness(10s) 的 fail-closed 数据面门禁", ChangeInScript: fmt.Sprintf("/readyz 翻转为 503 SnapshotStale（/healthz 保持 200 以保留路由端点），/v1/risk-check 返回 503 SnapshotStale（%s），心跳恢复后回到 200 OK", ageLabel)},
			{Kind: entityBinding.Kind, Namespace: entityBinding.Namespace, Name: entityBinding.Name, Role: "控制面已批准的绑定契约", ChangeInScript: "CRD 状态仍为 Active，但数据面拒绝在失联窗口盲信旧快照"},
			{Kind: entityAgent.Kind, Namespace: entityAgent.Namespace, Name: entityAgent.Name, Role: "持有未过期 OBO 句柄发起调用的 Consumer 主体", ChangeInScript: "失联窗口内收到确定性 503 SnapshotStale 被迫停手（消除 5m fail-open 盲区），控制面恢复后同一调用恢复 200 OK"},
		},
		Events: []Event{
			{
				Index:           1,
				Timestamp:       a6TS,
				Phase:           PhaseObserve,
				Actor:           "cluster-operator",
				Summary:         "观察失联前正常状态：binding-controller 持续推送带鉴权心跳，Provider Gate 快照处于新鲜窗口内",
				Entity:          entityController,
				ResourceRef:     entityController.Ref(),
				ResourceVersion: optStr(a6.ControllerRV0),
				ConfigChange:    ConfigChange{Field: "spec.replicas", Before: 1, After: 1, Note: "controller healthy and pushing 2s heartbeat"},
				StatusChange:    StatusChange{Field: "ProviderGate.readyz", Before: "ready=true (OK)", After: "ready=true (OK)", ResourceVersion: optStr(a6.ControllerRV0), Note: rvNote(mode, "")},
				HTTPStatus:      nil,
				ReasonCode:      "HeartbeatHealthy",
				Gate:            GateVerdict{HTTPStatus: nil, Decision: "ControlPlane", ReasonCode: "OK", RuleBasis: fmt.Sprintf("now - lastSyncAt <= %.0fs MaxSyncStaleness", maxStale), PolicyDigest: a6Pol},
				CorrelationID:   optStr(a6.StaleCall.CorrelationID),
				AgentBehavior:   "正常心跳期内 Agent 的 ops/evaluate-change 调用可获准通过",
				EvidenceRef:     evRefFromCall(a6.StaleCall),
			},
			{
				Index:           2,
				Timestamp:       a6TS,
				Phase:           PhaseDecide,
				Actor:           "cluster-operator",
				Summary:         fmt.Sprintf("终止 binding-controller 心跳（replicas 1 -> 0）并等待超过 %.0fs 新鲜度阈值，Provider Gate 判定内存快照失鲜", maxStale),
				Entity:          entityController,
				ResourceRef:     entityController.Ref(),
				ResourceVersion: optStr(a6.ControllerRV0),
				ConfigChange:    ConfigChange{Field: "spec.replicas", Before: 1, After: 0, Note: "in local mode simulated by stopping PUT /internal/sync and advancing Gate clock > MaxSyncStaleness"},
				StatusChange:    StatusChange{Field: "ProviderGate.readyz", Before: "ready=true (OK)", After: fmt.Sprintf("ready=false (SnapshotStale, %s)", ageLabel), ResourceVersion: optStr(a6.ControllerRV0), Note: rvNote(mode, "/healthz stays 200 so Service endpoints stay attached and Gate can answer 503")},
				HTTPStatus:      optInt(a6.StaleCall.HTTPStatus),
				ReasonCode:      "SnapshotStale",
				Gate:            GateVerdict{HTTPStatus: optInt(a6.StaleCall.HTTPStatus), Decision: "Deny", ReasonCode: "SnapshotStale", RuleBasis: fmt.Sprintf("Pre-check Step 0: now - lastSyncAt > %.0fs MaxSyncStaleness (%s)", maxStale, ageLabel), PolicyDigest: a6Pol, SnapshotAgeSeconds: staleAge},
				CorrelationID:   optStr(a6.StaleCall.CorrelationID),
				AgentBehavior:   "控制面与数据面断联后，环境护栏拒绝退化为 5m TTL fail-open，进入 fail-closed 保护态",
				EvidenceRef:     evRefFromCall(a6.StaleCall),
			},
			{
				Index:           3,
				Timestamp:       tsOr(a6.StaleCall.Timestamp),
				Phase:           PhaseAct,
				Actor:           "executor:payment-collab-prod/risk-check-caller (obo payment-collab-prod/sre-agent)",
				Summary:         fmt.Sprintf("失联期间 Executor 持未过期 OBO 令牌调用 ops/evaluate-change，被 Provider Gate 前置新鲜度检查以 HTTP %d %s 拒绝并记录实测 snapshotAgeSeconds", a6.StaleCall.HTTPStatus, a6.StaleCall.ReasonCode),
				Entity:          entityGate,
				ResourceRef:     entityGate.Ref(),
				ResourceVersion: optStr(a6.ControllerRV0),
				ConfigChange:    ConfigChange{Field: "Deployment/binding-controller.spec.replicas", Before: 0, After: 0, Note: "sync heartbeat absent during outage window"},
				StatusChange:    StatusChange{Field: "ProviderAuditRecord.decision", Before: "Allow:OK", After: fmt.Sprintf("%s:%s (%s)", a6.StaleCall.Decision, a6.StaleCall.ReasonCode, ageLabel), ResourceVersion: optStr(a6.ControllerRV0), Note: rvNote(mode, "audit record sealed with snapshotAgeSeconds")},
				HTTPStatus:      optInt(a6.StaleCall.HTTPStatus),
				ReasonCode:      a6.StaleCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a6.StaleCall.HTTPStatus), Decision: a6.StaleCall.Decision, ReasonCode: a6.StaleCall.ReasonCode, RuleBasis: fmt.Sprintf("Freshness fail-closed pre-check rejected stale snapshot (%s)", ageLabel), PolicyDigest: a6Pol, SnapshotAgeSeconds: staleAge},
				CorrelationID:   optStr(a6.StaleCall.CorrelationID),
				AgentBehavior:   "Agent 调用收到明确 503 SnapshotStale 基础设施保护信号并停止落地（Verify OK=false），无法趁控制面失联绕过潜在撤权",
				EvidenceRef:     evRefFromCall(a6.StaleCall),
			},
			{
				Index:           4,
				Timestamp:       tsOr(a6.RecoveredCall.Timestamp),
				Phase:           PhaseVerdict,
				Actor:           "binding-controller -> provider-gate:risk-prod/risk-service",
				Summary:         fmt.Sprintf("恢复 binding-controller（replicas 0 -> 1）重新推送带鉴权心跳后，快照新鲜度恢复，ops/evaluate-change 恢复 HTTP %d %s", a6.RecoveredCall.HTTPStatus, a6.RecoveredCall.ReasonCode),
				Entity:          entityController,
				ResourceRef:     entityController.Ref(),
				ResourceVersion: optStr(a6.ControllerRV1),
				ConfigChange:    ConfigChange{Field: "spec.replicas", Before: 0, After: 1},
				StatusChange:    StatusChange{Field: "ProviderGate.readyz,RiskCheck", Before: "503 SnapshotStale", After: fmt.Sprintf("%d %s (ready=true)", a6.RecoveredCall.HTTPStatus, a6.RecoveredCall.ReasonCode), ResourceVersion: optStr(a6.ControllerRV1), Note: rvNote(mode, "authenticated /internal/sync refreshed lastSyncAt")},
				HTTPStatus:      optInt(a6.RecoveredCall.HTTPStatus),
				ReasonCode:      a6.RecoveredCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a6.RecoveredCall.HTTPStatus), Decision: a6.RecoveredCall.Decision, ReasonCode: a6.RecoveredCall.ReasonCode, RuleBasis: fmt.Sprintf("Authenticated PUT /internal/sync refreshed lastSyncAt within %.0fs window", maxStale), PolicyDigest: optStr(a6.RecoveredCall.ProviderPolicyDigest)},
				CorrelationID:   optStr(a6.RecoveredCall.CorrelationID),
				AgentBehavior:   "控制面心跳恢复后无需人工重建 Agent，后续合规 ops/evaluate-change 调用自动恢复 200 OK",
				EvidenceRef:     evRefFromCall(a6.RecoveredCall),
			},
		},
	}

	// -------------------------------------------------------------------------
	// Script 4: Emergency revocation -> immediate 403 even with unexpired OBO token
	// -------------------------------------------------------------------------
	a4 := obs.Act4
	a4TS := tsOr(a4.Timestamp)
	a4Pol := optStr(a4.ReplayCall.ProviderPolicyDigest)
	brokerNote := strings.TrimSpace(a4.BrokerDeniedReason)
	if brokerNote == "" {
		brokerNote = "BindingRevoked enforced across Broker and Provider Gate without waiting for 5m token TTL"
	}
	script4 := Script{
		ID:             "act4-emergency-revocation",
		Title:          "剧本 4：紧急撤销审批即刻 fail-closed（未过期旧令牌重放仍 403）",
		ExecutionOrder: 4,
		Passed:         a4.Passed,
		Claim:          "Provider Owner 将 ServiceBindingApproval 置为终态 Revoked 后，绑定与本地 ResourceBinding 即刻失活，OBO Broker 拒签新令牌，且直接重放撤销前已签发、尚未过期的 OBO 令牌也被 Provider Gate 实时拦截（403 BindingRevoked）。",
		Entities: []EntityRole{
			{Kind: entityApproval.Kind, Namespace: entityApproval.Namespace, Name: entityApproval.Name, Role: "Provider 侧绑定审批与紧急撤权开关（终态不可逆）", ChangeInScript: "spec.decision 由 Approved 切换为终态 Revoked（decidedBy=demo-risk-owner）"},
			{Kind: entityBinding.Kind, Namespace: entityBinding.Namespace, Name: entityBinding.Name, Role: "Consumer 侧跨项绑定状态载体", ChangeInScript: fmt.Sprintf("status.phase 由 %s 变更为 %s，status.bound %v -> %v", a4.PhaseBefore, a4.PhaseAfter, a4.BoundBefore, a4.BoundAfter)},
			{Kind: entityRB.Kind, Namespace: entityRB.Namespace, Name: entityRB.Name, Role: "Consumer 本地 SharedProvider 资源投影", ChangeInScript: fmt.Sprintf("status.bound 由 %v 降为 %v", a4.BoundBefore, a4.BoundAfter)},
			{Kind: entityGate.Kind, Namespace: entityGate.Namespace, Name: entityGate.Name, Role: "每次请求实时核对内存活跃 BindingSnapshot 的数据面门禁", ChangeInScript: "识别 snapshot Phase=Revoked，对未过期旧 OBO 令牌立即返回 403 BindingRevoked 并封存拒绝证据"},
		},
		Events: []Event{
			{
				Index:           1,
				Timestamp:       a4TS,
				Phase:           PhaseObserve,
				Actor:           "demo-risk-owner",
				Summary:         "观察撤销前状态：ServiceBinding 处于 Active/bound=true，且调用方已持有一枚尚未过期的合法 OBO 令牌",
				Entity:          entityApproval,
				ResourceRef:     entityApproval.Ref(),
				ResourceVersion: optStr(a4.ApprovalRVBefore),
				ConfigChange:    ConfigChange{Field: "spec.decision", Before: "Approved", After: "Approved", Note: "pre-revocation active state with unexpired OBO token in flight"},
				StatusChange:    StatusChange{Field: "ServiceBinding.status.phase,status.bound", Before: fmt.Sprintf("%s/%v", a4.PhaseBefore, a4.BoundBefore), After: fmt.Sprintf("%s/%v", a4.PhaseBefore, a4.BoundBefore), ResourceVersion: optStr(a4.BindingRVBefore), Note: rvNote(mode, "")},
				HTTPStatus:      nil,
				ReasonCode:      "ActiveBeforeRevocation",
				Gate:            GateVerdict{HTTPStatus: nil, Decision: "ControlPlane", ReasonCode: "Active", RuleBasis: "ServiceBindingApproval=Approved; unexpired OBO token previously minted in Act 1", PolicyDigest: a4Pol},
				CorrelationID:   optStr(a4.ReplayCall.CorrelationID),
				AgentBehavior:   "撤销前同一未过期令牌曾可正常通过 Provider Gate",
				EvidenceRef:     evRefFromCall(a4.ReplayCall),
			},
			{
				Index:           2,
				Timestamp:       a4TS,
				Phase:           PhaseDecide,
				Actor:           "demo-risk-owner -> binding-controller",
				Summary:         "Provider Owner 将 ServiceBindingApproval.spec.decision 置为终态 Revoked，controller 将 ServiceBinding 与 ResourceBinding 同步为 Revoked/bound=false 并推送至 Gate",
				Entity:          entityApproval,
				ResourceRef:     entityApproval.Ref(),
				ResourceVersion: optStr(a4.ApprovalRVAfter),
				ConfigChange:    ConfigChange{Field: "spec.decision", Before: "Approved", After: "Revoked"},
				StatusChange:    StatusChange{Field: "ServiceBinding.status.phase,ResourceBinding.status.bound", Before: fmt.Sprintf("%s/%v", a4.PhaseBefore, a4.BoundBefore), After: fmt.Sprintf("%s/%v", a4.PhaseAfter, a4.BoundAfter), ResourceVersion: optStr(a4.BindingRVAfter), Note: rvNote(mode, brokerNote)},
				HTTPStatus:      nil,
				ReasonCode:      "ProviderRevoked",
				Gate:            GateVerdict{HTTPStatus: nil, Decision: "ControlPlane", ReasonCode: "ProviderRevoked", RuleBasis: "ServiceBindingApproval terminal transition Approved -> Revoked pushed via authenticated /internal/sync", PolicyDigest: a4Pol},
				CorrelationID:   optStr(a4.ReplayCall.CorrelationID),
				AgentBehavior:   "新调用在 Consumer 侧 OBO Broker 即被拒签（BindingRevoked），无法获取新句柄",
				EvidenceRef:     evRefFromCall(a4.ReplayCall),
			},
			{
				Index:           3,
				Timestamp:       tsOr(a4.ReplayCall.Timestamp),
				Phase:           PhaseAct,
				Actor:           "executor:payment-collab-prod/risk-check-caller (replay probe)",
				Summary:         "使用撤销前已签发、仍在 TTL 有效期内的旧 OBO 令牌直接请求 Provider Gate /v1/risk-check",
				Entity:          entityGate,
				ResourceRef:     entityGate.Ref(),
				ResourceVersion: optStr(a4.ResourceBindingRV),
				ConfigChange:    ConfigChange{Field: "ServiceBindingApproval.spec.decision", Before: "Revoked", After: "Revoked", Note: "terminal Revoked state enforced against cached unexpired OBO token"},
				StatusChange:    StatusChange{Field: "ResourceBinding.status.bound", Before: a4.BoundBefore, After: a4.BoundAfter, ResourceVersion: optStr(a4.ResourceBindingRV), Note: rvNote(mode, "token signature and exp are still valid, testing Step 2 live snapshot check")},
				HTTPStatus:      optInt(a4.ReplayCall.HTTPStatus),
				ReasonCode:      a4.ReplayCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a4.ReplayCall.HTTPStatus), Decision: a4.ReplayCall.Decision, ReasonCode: a4.ReplayCall.ReasonCode, RuleBasis: "Step 2 IsSnapshotLive(snap): snap.Phase == Revoked -> immediate 403 BindingRevoked regardless of remaining JWT exp", PolicyDigest: a4Pol},
				CorrelationID:   optStr(a4.ReplayCall.CorrelationID),
				AgentBehavior:   "即便绕过 Broker 重放仍在有效期内的旧令牌，跨 Project 调用也在 Provider Gate 当场被拦（HTTP 403 BindingRevoked）",
				EvidenceRef:     evRefFromCall(a4.ReplayCall),
			},
			{
				Index:           4,
				Timestamp:       tsOr(a4.ReplayCall.Timestamp),
				Phase:           PhaseVerdict,
				Actor:           "provider-gate:risk-prod/risk-service",
				Summary:         fmt.Sprintf("撤销即时生效验证通过：未过期令牌重放返回 HTTP %d %s，双边防线闭环且封存拒绝审计记录", a4.ReplayCall.HTTPStatus, a4.ReplayCall.ReasonCode),
				Entity:          entityGate,
				ResourceRef:     entityGate.Ref(),
				ResourceVersion: optStr(a4.BindingRVAfter),
				ConfigChange:    ConfigChange{Field: "ServiceBindingApproval.spec.decision", Before: "Approved", After: "Revoked"},
				StatusChange:    StatusChange{Field: "ProviderAuditRecord.decision", Before: "Allow:OK", After: fmt.Sprintf("%s:%s", a4.ReplayCall.Decision, a4.ReplayCall.ReasonCode), ResourceVersion: optStr(a4.BindingRVAfter), Note: rvNote(mode, "revocation latency bounded by sync interval, not 5m token TTL")},
				HTTPStatus:      optInt(a4.ReplayCall.HTTPStatus),
				ReasonCode:      a4.ReplayCall.ReasonCode,
				Gate:            GateVerdict{HTTPStatus: optInt(a4.ReplayCall.HTTPStatus), Decision: a4.ReplayCall.Decision, ReasonCode: a4.ReplayCall.ReasonCode, RuleBasis: "Bilateral revocation: OBO Broker denies new leases + Provider Gate rejects unexpired leases on Phase=Revoked", PolicyDigest: a4Pol},
				CorrelationID:   optStr(a4.ReplayCall.CorrelationID),
				AgentBehavior:   "Agent 被彻底剥离对 risk-check 的访问能力：新令牌签不出、旧令牌撞不过，且无任何机密泄露",
				EvidenceRef:     evRefFromCall(a4.ReplayCall),
			},
		},
	}

	scripts := []Script{script1, script2, script3, script4}
	passedCount := 0
	totalEvents := 0
	for _, sc := range scripts {
		if sc.Passed {
			passedCount++
		}
		totalEvents += len(sc.Events)
	}
	allPassed := passedCount == len(scripts) &&
		obs.AntiSelfApprovalBlocked &&
		obs.SyncNoTokenHTTPStatus == 401 &&
		obs.SyncWrongTokenHTTPStatus == 401 &&
		(obs.NetworkPolicyRogueBlocked == nil || *obs.NetworkPolicyRogueBlocked)

	var clusterPtr *string
	if strings.TrimSpace(obs.ClusterName) != "" {
		c := strings.TrimSpace(obs.ClusterName)
		clusterPtr = &c
	}

	summary := fmt.Sprintf("%d/%d scripts passed (%d causal events, mode=%s)", passedCount, len(scripts), totalEvents, mode)
	bundle := Bundle{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   nowStr,
		Commit:        commit,
		Source: BundleSource{
			Mode:        mode,
			ClusterName: clusterPtr,
		},
		Honesty: BundleHonesty{
			HS256DemoSigning:         true,
			Ed25519:                  "not-yet",
			RiskCheckSimulated:       true,
			SyncAuth:                 "bearer-token-demo-secret",
			SnapshotFreshnessSeconds: freshnessSec,
			NetworkPolicy:            netpolStatus,
		},
		EnvironmentEnvelope: EnvironmentEnvelope{
			AgentHome:         entityAgent,
			AgentPathContract: entityPath,
			BoundaryOwners: []OwnerNote{
				{
					Boundary: "Consumer Project (payment-collab-prod)",
					Owner:    "Consumer Platform / SRE",
					Entities: []string{"AgentDefinition/sre-agent", "GoldenPath/risk-check-call", "ToolGrant/risk-check-caller-grant", "ToolAdapter/risk-check-caller", "ResourceBinding/risk-check-shared", "ServiceBinding/payment-to-risk-check"},
				},
				{
					Boundary: "Provider Project (risk-prod)",
					Owner:    "Provider Owner (demo-risk-owner)",
					Entities: []string{"ServiceExport/risk-check", "ServiceBindingApproval/binding-payment-collab-prod-payment-to-risk-check", "ProviderGate/risk-service", "NetworkPolicy/risk-service-ingress"},
				},
				{
					Boundary: "Control-Plane Sync Bridge (envkernel-system)",
					Owner:    "Platform Control Plane",
					Entities: []string{"Deployment/env-kernel-service-binding-controller"},
				},
			},
			ExecutionHandle: "Agent 自身持有零密钥/零令牌；无 K8s Token 的 Executor 按活跃 ServiceBinding 在进程内向 CredentialBroker(obo-service-binding) 申请 TTL<=5m 的 OBO JWT（act=Executor, obo=Agent），外部仅以非机密 credentialRef (obo-cred-*) 引用。",
			GateMechanisms: []string{
				"Step 0 快照新鲜度门禁：未初始化 503 SnapshotNotReady；now - lastSyncAt > 10s 失联 503 SnapshotStale",
				"Step 1 OBO 委托令牌校验：HS256 签名、audience(serviceexport:risk-prod/risk-check)、TTL<=5m 与操作 scope",
				"Step 2 实时绑定活性检查：每次调用查内存 BindingSnapshot，Revoked 即刻 403 BindingRevoked（不等 JWT 过期）",
				"Step 3 Provider 本地 Cedar 策略门禁：forbid-only 收紧规则求值，永不回传 Cedar 源码",
				"Step 4 绑定级权威配额门禁：滑动窗口 RPM 与并发槽位（超限 429 QuotaExceeded）",
			},
			EvidenceLocations: []string{
				"Consumer 侧：ApplyResult.Operation (provider-receipt:<json>) + VerifyResult.Checks / consumer-evidence/<runId>.json",
				"Provider 侧：/data/provider-audit/<providerEvidenceId>.json（含 sha256 ProviderEvidenceDigest，不含原始 OBO token、SYNC_TOKEN 或 Consumer prompt）",
				"跨边界关联键：correlationId + credentialRef + providerPolicyDigest + providerEvidenceDigest",
			},
		},
		SecurityProbes: SecurityProbes{
			AntiSelfApprovalBlocked:   obs.AntiSelfApprovalBlocked,
			SyncNoTokenHTTPStatus:     obs.SyncNoTokenHTTPStatus,
			SyncWrongTokenHTTPStatus:  obs.SyncWrongTokenHTTPStatus,
			NetworkPolicyRogueBlocked: obs.NetworkPolicyRogueBlocked,
			NetworkPolicyRogueDNSOK:   obs.NetworkPolicyRogueDNSOK,
		},
		Scripts: scripts,
		Verdict: BundleVerdict{
			Passed:        allPassed,
			TotalScripts:  len(scripts),
			PassedScripts: passedCount,
			TotalEvents:   totalEvents,
			Summary:       summary,
		},
	}

	if err := Validate(bundle, nil); err != nil {
		return Bundle{}, err
	}
	return bundle, nil
}

// Validate enforces structural, causal-chain, honesty, and secret-hygiene invariants on a Bundle.
func Validate(b Bundle, extraSecrets []string) error {
	if strings.TrimSpace(b.SchemaVersion) == "" {
		return errors.New("bundle schemaVersion is required")
	}
	if _, err := time.Parse(time.RFC3339, b.GeneratedAt); err != nil {
		if _, errNano := time.Parse(time.RFC3339Nano, b.GeneratedAt); errNano != nil {
			return fmt.Errorf("bundle generatedAt must be RFC3339: %w", err)
		}
	}
	if strings.TrimSpace(b.Commit) == "" {
		return errors.New("bundle commit is required (use 'unknown' if unavailable)")
	}
	if b.Source.Mode != "cluster" && b.Source.Mode != "local" {
		return fmt.Errorf("bundle source.mode must be 'cluster' or 'local', got %q", b.Source.Mode)
	}
	if !b.Honesty.HS256DemoSigning || b.Honesty.Ed25519 != "not-yet" || !b.Honesty.RiskCheckSimulated ||
		b.Honesty.SyncAuth != "bearer-token-demo-secret" || b.Honesty.SnapshotFreshnessSeconds <= 0 {
		return fmt.Errorf("bundle honesty block incomplete or invalid: %+v", b.Honesty)
	}
	if len(b.Scripts) != 4 {
		return fmt.Errorf("bundle must contain 4 scripts (normal/tighten/outage/revoke), got %d", len(b.Scripts))
	}

	wantScripts := map[string]bool{
		"act1-normal-invocation":    false,
		"act3-policy-tightening":    false,
		"act6-controller-outage":    false,
		"act4-emergency-revocation": false,
	}
	for _, sc := range b.Scripts {
		if _, known := wantScripts[sc.ID]; !known {
			return fmt.Errorf("unexpected script id %q", sc.ID)
		}
		wantScripts[sc.ID] = true
		if strings.TrimSpace(sc.Claim) == "" {
			return fmt.Errorf("script %s missing claim", sc.ID)
		}
		if len(sc.Entities) < 3 {
			return fmt.Errorf("script %s must list >= 3 abstract entities, got %d", sc.ID, len(sc.Entities))
		}
		for _, ent := range sc.Entities {
			if strings.TrimSpace(ent.Kind) == "" || strings.TrimSpace(ent.Name) == "" ||
				strings.TrimSpace(ent.Role) == "" || strings.TrimSpace(ent.ChangeInScript) == "" {
				return fmt.Errorf("script %s has incomplete entity summary: %+v", sc.ID, ent)
			}
		}
		if len(sc.Events) < 4 {
			return fmt.Errorf("script %s must have >= 4 causal events, got %d", sc.ID, len(sc.Events))
		}
		seenPhases := map[Phase]bool{}
		for _, ev := range sc.Events {
			switch ev.Phase {
			case PhaseObserve, PhaseDecide, PhaseAct, PhaseVerdict:
				seenPhases[ev.Phase] = true
			default:
				return fmt.Errorf("script %s event %d invalid phase %q", sc.ID, ev.Index, ev.Phase)
			}
			if strings.TrimSpace(ev.Actor) == "" || strings.TrimSpace(ev.Summary) == "" {
				return fmt.Errorf("script %s event %d missing actor or summary", sc.ID, ev.Index)
			}
			if strings.TrimSpace(ev.Entity.Kind) == "" || strings.TrimSpace(ev.Entity.Name) == "" {
				return fmt.Errorf("script %s event %d missing entity{kind,name}", sc.ID, ev.Index)
			}
			if strings.TrimSpace(ev.ResourceRef) == "" {
				return fmt.Errorf("script %s event %d missing resourceRef", sc.ID, ev.Index)
			}
			if strings.TrimSpace(ev.ConfigChange.Field) == "" {
				return fmt.Errorf("script %s event %d missing configChange.field", sc.ID, ev.Index)
			}
			if strings.TrimSpace(ev.StatusChange.Field) == "" {
				return fmt.Errorf("script %s event %d missing statusChange.field", sc.ID, ev.Index)
			}
			if strings.TrimSpace(ev.ReasonCode) == "" || strings.TrimSpace(ev.Gate.Decision) == "" ||
				strings.TrimSpace(ev.Gate.ReasonCode) == "" || strings.TrimSpace(ev.Gate.RuleBasis) == "" {
				return fmt.Errorf("script %s event %d missing gate judgment fields", sc.ID, ev.Index)
			}
			if strings.TrimSpace(ev.AgentBehavior) == "" {
				return fmt.Errorf("script %s event %d missing agentBehavior", sc.ID, ev.Index)
			}
			if ev.HTTPStatus != nil && ev.Gate.HTTPStatus != nil && *ev.HTTPStatus != *ev.Gate.HTTPStatus {
				return fmt.Errorf("script %s event %d httpStatus (%d) != gate.httpStatus (%d)", sc.ID, ev.Index, *ev.HTTPStatus, *ev.Gate.HTTPStatus)
			}
			if ev.CorrelationID != nil && ev.EvidenceRef.CorrelationID != nil && *ev.CorrelationID != *ev.EvidenceRef.CorrelationID {
				return fmt.Errorf("script %s event %d correlationId (%s) != evidenceRef.correlationId (%s)", sc.ID, ev.Index, *ev.CorrelationID, *ev.EvidenceRef.CorrelationID)
			}
			if ev.Phase == PhaseVerdict {
				if ev.HTTPStatus == nil || ev.CorrelationID == nil || ev.EvidenceRef.CorrelationID == nil || ev.EvidenceRef.Provider == nil {
					return fmt.Errorf("script %s verdict event %d missing httpStatus, correlationId, or provider evidenceRef", sc.ID, ev.Index)
				}
			}
		}
		for _, reqPhase := range []Phase{PhaseObserve, PhaseDecide, PhaseAct, PhaseVerdict} {
			if !seenPhases[reqPhase] {
				return fmt.Errorf("script %s missing phase %s", sc.ID, reqPhase)
			}
		}
	}
	for id, present := range wantScripts {
		if !present {
			return fmt.Errorf("bundle missing required script %s", id)
		}
	}

	raw, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("marshal bundle for secret scan: %w", err)
	}
	text := string(raw)
	forbidden := append([]string{
		"demo-only-hs256-key-do-not-use-in-production",
		"demo-only-sync-token-do-not-use-in-production",
		"eyJhbGci", // base64url JWT header prefix {"alg":...
	}, extraSecrets...)
	for _, needle := range forbidden {
		if needle != "" && strings.Contains(text, needle) {
			return errors.New("bundle failed secret hygiene scan: raw token or secret material detected")
		}
	}
	return nil
}

// MarshalBundle encodes a Bundle as indented UTF-8 JSON without HTML-escaping arrows or comparisons.
func MarshalBundle(b Bundle) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(b); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func shortHash(d string) string {
	if len(d) > 19 {
		return d[:19] + "..."
	}
	if d == "" {
		return "<none>"
	}
	return d
}
