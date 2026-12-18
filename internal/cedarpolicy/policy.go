package cedarpolicy

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/cedar-policy/cedar-go"
)

//go:embed policy.cedar
var policyText string

type Decision string

const (
	Allow              Decision = "Allow"
	Deny               Decision = "Deny"
	RejectWithFeedback Decision = "RejectWithFeedback"
	RequireApproval    Decision = "RequireApproval"
)

type Input struct {
	Principal        string // e.g. payment-prod/sre-agent
	Resource         string // e.g. payment-api-config
	Environment      string
	Risk             string
	Approved         bool
	ProposalComplete bool
	FilesChanged     int
	ChangedPaths     []string
}

type Result struct {
	Decision Decision
	Reasons  []string
	Policy   string
}

func touchesSecrets(paths []string) bool {
	for _, p := range paths {
		clean := strings.TrimPrefix(p, "./")
		if clean == "secrets" || strings.HasPrefix(clean, "secrets/") || strings.Contains(clean, "/secrets/") {
			return true
		}
	}
	return false
}

// Evaluate runs the embedded Cedar policy set locally. Cedar itself returns
// allow/deny; the kernel maps a deny caused solely by missing approval on a
// high-risk production change to RequireApproval, and incomplete/oversized
// proposals to RejectWithFeedback so the agent can correct them.
func Evaluate(in Input) (Result, error) {
	if in.Principal == "" {
		in.Principal = "payment-prod/sre-agent"
	}
	if in.Resource == "" {
		in.Resource = "payment-api-config"
	}
	secrets := touchesSecrets(in.ChangedPaths)

	policies, err := cedar.NewPolicySetFromBytes("policy.cedar", []byte(policyText))
	if err != nil {
		return Result{}, fmt.Errorf("parse cedar policy: %w", err)
	}
	req := cedar.Request{
		Principal: cedar.NewEntityUID("Agent", cedar.String(in.Principal)),
		Action:    cedar.NewEntityUID("Action", "apply"),
		Resource:  cedar.NewEntityUID("GitRepository", cedar.String(in.Resource)),
		Context: cedar.NewRecord(cedar.RecordMap{
			"environment":      cedar.String(in.Environment),
			"risk":             cedar.String(in.Risk),
			"approved":         cedar.Boolean(in.Approved),
			"proposalComplete": cedar.Boolean(in.ProposalComplete),
			"filesChanged":     cedar.Long(in.FilesChanged),
			"touchesSecrets":   cedar.Boolean(secrets),
		}),
	}
	decision, diag := cedar.Authorize(policies, cedar.EntityMap{}, req)
	_ = diag

	if decision == cedar.Allow {
		return Result{Decision: Allow, Reasons: []string{"cedar permit: apply allowed"}, Policy: "embedded:policy.cedar"}, nil
	}
	// Cedar denied. Classify deterministically for the gate contract.
	switch {
	case secrets:
		return Result{Decision: Deny, Reasons: []string{"cedar forbid: proposal touches secrets/**"}, Policy: "embedded:policy.cedar"}, nil
	case !in.ProposalComplete:
		return Result{Decision: RejectWithFeedback, Reasons: []string{"proposal incomplete: include target file, desired content and verification"}, Policy: "embedded:policy.cedar"}, nil
	case in.FilesChanged > 10:
		return Result{Decision: RejectWithFeedback, Reasons: []string{"blast radius too large: split proposal to <=10 files"}, Policy: "embedded:policy.cedar"}, nil
	case in.Environment == "prod" && (in.Risk == "High" || in.Risk == "Critical") && !in.Approved:
		return Result{Decision: RequireApproval, Reasons: []string{"cedar permit requires approved=true for high-risk prod apply"}, Policy: "embedded:policy.cedar"}, nil
	default:
		return Result{Decision: Deny, Reasons: []string{"cedar deny: no permit matched"}, Policy: "embedded:policy.cedar"}, nil
	}
}
