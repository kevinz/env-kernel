package gate

import "envkernel.io/kernel/api/v1alpha1"

type Decision string

const (
	Allow              Decision = "Allow"
	Deny               Decision = "Deny"
	RejectWithFeedback Decision = "RejectWithFeedback"
	RequireApproval    Decision = "RequireApproval"
)

type Input struct {
	Risk             v1alpha1.RiskLevel
	Environment      string
	TouchesSecrets   bool
	FilesChanged     int
	ProposalComplete bool
}

type Result struct {
	Decision Decision
	Reasons  []string
}

// Evaluate is deliberately deterministic. The model may supply evidence, but
// it cannot lower its own risk or choose the gate outcome.
func Evaluate(in Input) Result {
	if in.TouchesSecrets {
		return Result{Decision: Deny, Reasons: []string{"proposal touches secrets"}}
	}
	if !in.ProposalComplete {
		return Result{Decision: RejectWithFeedback, Reasons: []string{"proposal is incomplete"}}
	}
	if in.FilesChanged > 10 {
		return Result{Decision: RejectWithFeedback, Reasons: []string{"blast radius too large: split the proposal"}}
	}
	if in.Environment == "prod" && (in.Risk == v1alpha1.RiskHigh || in.Risk == v1alpha1.RiskCritical) {
		return Result{Decision: RequireApproval, Reasons: []string{"high-risk production change"}}
	}
	return Result{Decision: Allow, Reasons: []string{"within deterministic gate policy"}}
}
