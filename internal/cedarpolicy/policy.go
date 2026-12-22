package cedarpolicy

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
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
	Principal        string // e.g. project-prod/agent (required)
	Resource         string // e.g. app-config (required)
	ResourceKind     string // e.g. ResourceBinding | GitRepository (required)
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

// PolicyDigest returns the SHA-256 of the embedded Cedar baseline source.
// The controller combines it with a GoldenPath policyRef when locking
// PathRun digests (ADR-0005 C2), so a baseline policy change is visible in
// locked digests.
func PolicyDigest() string {
	sum := sha256.Sum256([]byte(policyText))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Evaluator holds a precompiled Cedar PolicySet so policies are parsed once
// and remain the single source of truth for authorization decisions.
type Evaluator struct {
	name     string
	policies *cedar.PolicySet
}

var (
	defaultEvaluator    *Evaluator
	defaultEvaluatorErr error
	annKeyID            cedar.AnnotationKey
	annKeyReason        cedar.AnnotationKey
)

func init() {
	var err error
	annKeyID, err = cedar.NewAnnotationKey("id")
	if err != nil {
		defaultEvaluatorErr = fmt.Errorf("cedarpolicy: init id annotation key: %w", err)
		return
	}
	annKeyReason, err = cedar.NewAnnotationKey("reason")
	if err != nil {
		defaultEvaluatorErr = fmt.Errorf("cedarpolicy: init reason annotation key: %w", err)
		return
	}
	defaultEvaluator, defaultEvaluatorErr = NewEvaluator("embedded:policy.cedar", policyText)
}

// NewEvaluator compiles a Cedar policy document once for repeated evaluation.
func NewEvaluator(name, policySrc string) (*Evaluator, error) {
	policies, err := cedar.NewPolicySetFromBytes(name, []byte(policySrc))
	if err != nil {
		return nil, fmt.Errorf("parse cedar policy %q: %w", name, err)
	}
	return &Evaluator{name: name, policies: policies}, nil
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

// Evaluate runs the precompiled embedded Cedar policy set.
func Evaluate(in Input) (Result, error) {
	if defaultEvaluatorErr != nil {
		return Result{}, defaultEvaluatorErr
	}
	return defaultEvaluator.Evaluate(in)
}

// Evaluate derives the four-state Gate decision solely from stepwise Cedar
// evaluation and diagnostics (never duplicating .cedar rules in Go).
// Missing Principal, Resource, or ResourceKind fails closed with an error.
func (e *Evaluator) Evaluate(in Input) (Result, error) {
	if e == nil || e.policies == nil {
		return Result{}, fmt.Errorf("cedarpolicy: evaluator not initialized")
	}
	if strings.TrimSpace(in.Principal) == "" {
		return Result{}, fmt.Errorf("cedarpolicy: Principal is required")
	}
	if strings.TrimSpace(in.Resource) == "" {
		return Result{}, fmt.Errorf("cedarpolicy: Resource is required")
	}
	if strings.TrimSpace(in.ResourceKind) == "" {
		return Result{}, fmt.Errorf("cedarpolicy: ResourceKind is required")
	}

	secrets := touchesSecrets(in.ChangedPaths)

	// Step 1: evaluate the actual request against the compiled PolicySet.
	decision, diag := e.policies.IsAuthorized(cedar.EntityMap{}, buildRequest(in, secrets, in.Approved, in.ProposalComplete, in.FilesChanged))
	if len(diag.Errors) > 0 {
		return Result{}, fmt.Errorf("cedarpolicy: authorization errors: %s", formatDiagErrors(diag))
	}
	if decision == cedar.Allow {
		return Result{
			Decision: Allow,
			Reasons:  prefixedReasons("cedar permit", formatDiagReasons(e.policies, diag)),
			Policy:   e.name,
		}, nil
	}
	if len(diag.Reasons) > 0 {
		// A Cedar forbid policy matched explicitly; approval and edits cannot override it.
		return Result{
			Decision: Deny,
			Reasons:  prefixedReasons("cedar forbid", formatDiagReasons(e.policies, diag)),
			Policy:   e.name,
		}, nil
	}

	// Step 2: counterfactual probe — would human approval alone permit this request?
	if !in.Approved {
		probeDec, probeDiag := e.policies.IsAuthorized(cedar.EntityMap{}, buildRequest(in, secrets, true, in.ProposalComplete, in.FilesChanged))
		if len(probeDiag.Errors) > 0 {
			return Result{}, fmt.Errorf("cedarpolicy: approval probe errors: %s", formatDiagErrors(probeDiag))
		}
		if probeDec == cedar.Allow {
			return Result{
				Decision: RequireApproval,
				Reasons:  prefixedReasons("cedar requires approval for permit", formatDiagReasons(e.policies, probeDiag)),
				Policy:   e.name,
			}, nil
		}
	}

	// Step 3: counterfactual probes for agent-correctable proposal attributes.
	if !in.ProposalComplete {
		probeDec, probeDiag := e.policies.IsAuthorized(cedar.EntityMap{}, buildRequest(in, secrets, true, true, in.FilesChanged))
		if len(probeDiag.Errors) > 0 {
			return Result{}, fmt.Errorf("cedarpolicy: completeness probe errors: %s", formatDiagErrors(probeDiag))
		}
		if probeDec == cedar.Allow {
			reasons := append(
				[]string{"proposal incomplete: proposalComplete=false prevented permit"},
				prefixedReasons("cedar permit with complete proposal", formatDiagReasons(e.policies, probeDiag))...,
			)
			return Result{
				Decision: RejectWithFeedback,
				Reasons:  reasons,
				Policy:   e.name,
			}, nil
		}
	}
	if in.FilesChanged != 1 {
		probeDec, probeDiag := e.policies.IsAuthorized(cedar.EntityMap{}, buildRequest(in, secrets, true, in.ProposalComplete, 1))
		if len(probeDiag.Errors) > 0 {
			return Result{}, fmt.Errorf("cedarpolicy: blast-radius probe errors: %s", formatDiagErrors(probeDiag))
		}
		if probeDec == cedar.Allow {
			reasons := append(
				[]string{fmt.Sprintf("blast radius rejected by policy: filesChanged=%d prevented permit", in.FilesChanged)},
				prefixedReasons("cedar permit with filesChanged=1", formatDiagReasons(e.policies, probeDiag))...,
			)
			return Result{
				Decision: RejectWithFeedback,
				Reasons:  reasons,
				Policy:   e.name,
			}, nil
		}
	}
	if !in.ProposalComplete && in.FilesChanged != 1 {
		probeDec, probeDiag := e.policies.IsAuthorized(cedar.EntityMap{}, buildRequest(in, secrets, true, true, 1))
		if len(probeDiag.Errors) > 0 {
			return Result{}, fmt.Errorf("cedarpolicy: combined proposal probe errors: %s", formatDiagErrors(probeDiag))
		}
		if probeDec == cedar.Allow {
			reasons := append(
				[]string{
					fmt.Sprintf("proposal incomplete and blast radius rejected by policy: proposalComplete=false filesChanged=%d prevented permit", in.FilesChanged),
				},
				prefixedReasons("cedar permit with complete proposal and filesChanged=1", formatDiagReasons(e.policies, probeDiag))...,
			)
			return Result{
				Decision: RejectWithFeedback,
				Reasons:  reasons,
				Policy:   e.name,
			}, nil
		}
	}

	// Step 4: default deny when no permit matches.
	return Result{
		Decision: Deny,
		Reasons:  []string{"cedar deny: no permit matched"},
		Policy:   e.name,
	}, nil
}

func buildRequest(in Input, secrets, approved, complete bool, filesChanged int) cedar.Request {
	return cedar.Request{
		Principal: cedar.NewEntityUID("Agent", cedar.String(in.Principal)),
		Action:    cedar.NewEntityUID("Action", "apply"),
		Resource:  cedar.NewEntityUID(cedar.EntityType(in.ResourceKind), cedar.String(in.Resource)),
		Context: cedar.NewRecord(cedar.RecordMap{
			"environment":      cedar.String(in.Environment),
			"risk":             cedar.String(in.Risk),
			"approved":         cedar.Boolean(approved),
			"proposalComplete": cedar.Boolean(complete),
			"filesChanged":     cedar.Long(filesChanged),
			"touchesSecrets":   cedar.Boolean(secrets),
		}),
	}
}

func formatDiagReasons(ps *cedar.PolicySet, diag cedar.Diagnostic) []string {
	out := make([]string, 0, len(diag.Reasons))
	for _, r := range diag.Reasons {
		label := string(r.PolicyID)
		if p := ps.Get(r.PolicyID); p != nil {
			anns := p.Annotations()
			id := string(anns[annKeyID])
			reason := string(anns[annKeyReason])
			switch {
			case id != "" && reason != "":
				label = fmt.Sprintf("%s (%s): %s", r.PolicyID, id, reason)
			case id != "":
				label = fmt.Sprintf("%s (%s)", r.PolicyID, id)
			case reason != "":
				label = fmt.Sprintf("%s: %s", r.PolicyID, reason)
			}
		}
		out = append(out, label)
	}
	return out
}

func formatDiagErrors(diag cedar.Diagnostic) string {
	parts := make([]string, 0, len(diag.Errors))
	for _, e := range diag.Errors {
		parts = append(parts, e.String())
	}
	return strings.Join(parts, "; ")
}

func prefixedReasons(prefix string, diagReasons []string) []string {
	if len(diagReasons) == 0 {
		return []string{prefix}
	}
	out := make([]string, 0, len(diagReasons))
	for _, r := range diagReasons {
		out = append(out, prefix+": "+r)
	}
	return out
}
