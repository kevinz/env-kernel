package contract

const (
	// GateActionApply is the Cedar data-plane action evaluated for write paths
	// containing a Tool step.
	GateActionApply = "apply"
	// GateActionPropose is the Cedar data-plane action evaluated for read-only
	// paths without a Tool step.
	GateActionPropose = "propose"
)

// PolicyProjectSource captures Project (Namespace) provenance for policy compilation.
type PolicyProjectSource struct {
	Namespace    string `json:"namespace"`
	ProjectLabel string `json:"projectLabel,omitempty"`
	Environment  string `json:"environment"`
	RiskLabel    string `json:"riskLabel,omitempty"`
}

// PolicyObjectSource captures a Kubernetes object reference and risk tier
// that fed into policy compilation.
type PolicyObjectSource struct {
	Name           string `json:"name"`
	UID            string `json:"uid,omitempty"`
	Generation     int64  `json:"generation,omitempty"`
	Risk           string `json:"risk,omitempty"`
	Form           string `json:"form,omitempty"`
	TargetKind     string `json:"targetKind,omitempty"`
	TargetName     string `json:"targetName,omitempty"`
	ServiceAccount string `json:"serviceAccount,omitempty"`
	MaxRisk        string `json:"maxRisk,omitempty"`
}

// PolicyConditionsSnapshot captures the tightening conditions compiled from a ToolGrant.
type PolicyConditionsSnapshot struct {
	Environments    []string `json:"environments,omitempty"`
	RequireApproval *bool    `json:"requireApproval,omitempty"`
	MaxFilesChanged *int64   `json:"maxFilesChanged,omitempty"`
	ForbidPaths     []string `json:"forbidPaths,omitempty"`
	AllowedPaths    []string `json:"allowedPaths,omitempty"`
}

// PolicyGrantSource captures the authorizing ToolGrant provenance (including
// UID, generation, and resourceVersion to distinguish recreation or edits).
type PolicyGrantSource struct {
	Name            string                    `json:"name"`
	UID             string                    `json:"uid,omitempty"`
	Generation      int64                     `json:"generation,omitempty"`
	ResourceVersion string                    `json:"resourceVersion,omitempty"`
	MaxRisk         string                    `json:"maxRisk"`
	ExpiresAt       string                    `json:"expiresAt,omitempty"`
	Conditions      *PolicyConditionsSnapshot `json:"conditions,omitempty"`
}

// PolicySources records full declaration provenance in Evidence so audits can
// verify which declarations produced a compiled policy without cluster access.
type PolicySources struct {
	CompilerVersion      string              `json:"compilerVersion"`
	EffectiveEnvironment string              `json:"effectiveEnvironment"`
	EffectiveRisk        string              `json:"effectiveRisk"`
	Project              PolicyProjectSource `json:"project"`
	GoldenPath           PolicyObjectSource  `json:"goldenPath"`
	ResourceBinding      PolicyObjectSource  `json:"resourceBinding"`
	Agent                PolicyObjectSource  `json:"agent"`
	ToolAdapter          *PolicyObjectSource `json:"toolAdapter,omitempty"`
	ToolGrant            *PolicyGrantSource  `json:"toolGrant,omitempty"`
	ReadToolGrants       []PolicyGrantSource `json:"readToolGrants,omitempty"`
}

// MatchedPolicy identifies a Cedar policy statement that contributed to a Gate decision.
type MatchedPolicy struct {
	PolicyID     string `json:"policyID"`
	AnnotationID string `json:"annotationID,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// PolicyEvalRequest captures the exact Gate inputs evaluated by Cedar so
// sealed Evidence can be replayed offline.
type PolicyEvalRequest struct {
	Principal        string   `json:"principal"`
	Action           string   `json:"action"`
	ResourceKind     string   `json:"resourceKind"`
	Resource         string   `json:"resource"`
	Environment      string   `json:"environment"`
	Risk             string   `json:"risk"`
	Approved         bool     `json:"approved"`
	ProposalComplete bool     `json:"proposalComplete"`
	FilesChanged     int      `json:"filesChanged"`
	ChangedPaths     []string `json:"changedPaths,omitempty"`
}

// PolicyDecisionRecord captures one structured Gate evaluation inside Evidence.
type PolicyDecisionRecord struct {
	Attempt            int               `json:"attempt"`
	Stage              string            `json:"stage"` // pre-approval | post-approval
	PolicyDigest       string            `json:"policyDigest"`
	Request            PolicyEvalRequest `json:"request"`
	Decision           string            `json:"decision"`
	Reasons            []string          `json:"reasons,omitempty"`
	MatchedPolicies    []MatchedPolicy   `json:"matchedPolicies,omitempty"`
	EvalDurationMicros int64             `json:"evalDurationMicros"`
}
