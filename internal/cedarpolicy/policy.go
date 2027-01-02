package cedarpolicy

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/cedar-policy/cedar-go"
)

//go:embed policy.cedar
var policyText string

// BaselineMaxFilesChanged is the immutable platform baseline limit enforced by
// permit-apply and permit-propose in policy.cedar. A unit test asserts this
// matches policy.cedar.
const BaselineMaxFilesChanged int64 = 10

// MaxEvaluatedPaths caps the number of deduplicated normalized paths sent into
// Cedar PolicySet evaluation per Gate call after scanning all raw ChangedPaths
// for path-traversal and touchesSecrets violations.
const MaxEvaluatedPaths = 64

const (
	ActionApply         = "apply"
	ActionPropose       = "propose"
	BaselinePermitCount = 2
	BaselineForbidCount = 1
)

type Decision string

const (
	Allow              Decision = "Allow"
	Deny               Decision = "Deny"
	RejectWithFeedback Decision = "RejectWithFeedback"
	RequireApproval    Decision = "RequireApproval"
)

// MatchedPolicy captures structured diagnostic identity from a Cedar policy
// hit (for Evidence provenance and offline replay).
type MatchedPolicy struct {
	PolicyID     string `json:"policyID"`
	AnnotationID string `json:"annotationID,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

type Input struct {
	Principal        string // e.g. project-prod/agent (required)
	Action           string // apply (default) | propose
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
	Decision           Decision
	Reasons            []string
	Policy             string
	PolicyDigest       string
	MatchedPolicies    []MatchedPolicy
	EvalDurationMicros int64
}

// BaselinePolicy returns the embedded platform baseline Cedar source verbatim.
func BaselinePolicy() string {
	return policyText
}

// Digest returns the canonical SHA-256 digest string for any Cedar source text.
func Digest(src string) string {
	sum := sha256.Sum256([]byte(src))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// PolicyDigest returns the SHA-256 of the embedded Cedar baseline source.
// The controller combines it with a GoldenPath policyRef when locking
// PathRun digests (ADR-0005 C2), so a baseline policy change is visible in
// locked digests.
func PolicyDigest() string {
	return Digest(policyText)
}

// Evaluator holds a precompiled Cedar PolicySet so policies are parsed once
// and remain the single source of truth for authorization decisions.
type Evaluator struct {
	name     string
	digest   string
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
	return &Evaluator{name: name, digest: Digest(policySrc), policies: policies}, nil
}

// NormalizePath validates and cleans a proposal path before Cedar evaluation.
// Backslashes, control characters, absolute paths, and traversal segments (..)
// are rejected so forbid rules cannot be bypassed via path obfuscation.
func NormalizePath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("empty path")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "", fmt.Errorf("control character in path %q", raw)
		}
	}
	if strings.Contains(raw, "\\") {
		return "", fmt.Errorf("backslash not allowed in path %q", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("absolute path not allowed: %q", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("parent traversal not allowed in path %q", raw)
		}
	}
	clean := path.Clean(raw)
	clean = strings.TrimPrefix(clean, "./")
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("normalized path escapes root: %q", raw)
	}
	return clean, nil
}

func touchesSecrets(p string) bool {
	for _, seg := range strings.Split(strings.TrimPrefix(p, "./"), "/") {
		if strings.EqualFold(seg, "secrets") {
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
//
// Step 1 intentionally does NOT short-circuit on Cedar forbid hits: tightening
// forbid rules (e.g. requireApproval, maxFilesChanged) depend on approved or
// filesChanged and are resolved accurately by counterfactual probes in Steps 2
// and 3, while hard forbids (e.g. secrets, forbidPaths, allowedPaths, scope,
// environment, maxRisk) continue matching in every probe and still yield Deny.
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
	action := strings.TrimSpace(in.Action)
	if action == "" {
		action = ActionApply
	}
	if action != ActionApply && action != ActionPropose {
		return Result{}, fmt.Errorf("cedarpolicy: unsupported action %q", action)
	}
	in.Action = action

	start := time.Now()
	finish := func(res Result) Result {
		res.Policy = e.name
		res.PolicyDigest = e.digest
		res.EvalDurationMicros = time.Since(start).Microseconds()
		return res
	}

	var paths []string
	secrets := false
	if len(in.ChangedPaths) > 0 {
		capHint := len(in.ChangedPaths)
		if capHint > MaxEvaluatedPaths {
			capHint = MaxEvaluatedPaths
		}
		uniquePaths := make([]string, 0, capHint)
		seenPaths := make(map[string]struct{}, capHint)
		for _, raw := range in.ChangedPaths {
			norm, err := NormalizePath(raw)
			if err != nil {
				return finish(Result{
					Decision: Deny,
					Reasons:  []string{"invalid path (traversal rejected): " + err.Error()},
				}), nil
			}
			if touchesSecrets(norm) {
				secrets = true
			}
			if _, dup := seenPaths[norm]; !dup {
				seenPaths[norm] = struct{}{}
				uniquePaths = append(uniquePaths, norm)
			}
		}
		// Enforce FilesChanged >= deduplicated normalized ChangedPaths count
		// (measured before MaxEvaluatedPaths capping): equivalent spellings of
		// the same file (e.g. "config/a.yaml" and "./config/a.yaml") count as 1
		// file rather than inflating blast radius, while a caller supplying N
		// distinct paths can never under-report FilesChanged < N to bypass
		// maxFilesChanged. Explicit higher FilesChanged values are preserved.
		if len(uniquePaths) > in.FilesChanged {
			in.FilesChanged = len(uniquePaths)
		}
		paths = uniquePaths
		if len(paths) > MaxEvaluatedPaths {
			paths = paths[:MaxEvaluatedPaths]
		}
	} else {
		paths = []string{""}
	}

	// Step 1: evaluate the actual request against the compiled PolicySet.
	allAllowed, matched1, reasons1, err := e.evalAllPaths(in, paths, secrets, in.Approved, in.ProposalComplete, in.FilesChanged)
	if err != nil {
		return Result{}, fmt.Errorf("cedarpolicy: authorization errors: %w", err)
	}
	if allAllowed {
		return finish(Result{
			Decision:        Allow,
			Reasons:         prefixedReasons("cedar permit", reasons1),
			MatchedPolicies: matched1,
		}), nil
	}

	// Step 2: counterfactual probe — would human approval alone permit this request?
	if !in.Approved {
		probeAllowed, probeMatched, probeReasons, err := e.evalAllPaths(in, paths, secrets, true, in.ProposalComplete, in.FilesChanged)
		if err != nil {
			return Result{}, fmt.Errorf("cedarpolicy: approval probe errors: %w", err)
		}
		if probeAllowed {
			combinedReasons := make([]string, 0, len(reasons1)+len(probeReasons))
			combinedReasons = append(combinedReasons, prefixedReasons("cedar forbid", reasons1)...)
			combinedReasons = append(combinedReasons, prefixedReasons("cedar requires approval for permit", probeReasons)...)
			return finish(Result{
				Decision:        RequireApproval,
				Reasons:         combinedReasons,
				MatchedPolicies: mergeMatched(matched1, probeMatched),
			}), nil
		}
	}

	// Step 3: counterfactual probes for agent-correctable proposal attributes.
	if !in.ProposalComplete {
		probeAllowed, probeMatched, probeReasons, err := e.evalAllPaths(in, paths, secrets, true, true, in.FilesChanged)
		if err != nil {
			return Result{}, fmt.Errorf("cedarpolicy: completeness probe errors: %w", err)
		}
		if probeAllowed {
			reasons := []string{"proposal incomplete: proposalComplete=false prevented permit"}
			reasons = append(reasons, prefixedReasons("cedar forbid", reasons1)...)
			reasons = append(reasons, prefixedReasons("cedar permit with complete proposal", probeReasons)...)
			return finish(Result{
				Decision:        RejectWithFeedback,
				Reasons:         reasons,
				MatchedPolicies: mergeMatched(matched1, probeMatched),
			}), nil
		}
	}
	if in.FilesChanged != 1 {
		probeAllowed, probeMatched, probeReasons, err := e.evalAllPaths(in, paths, secrets, true, in.ProposalComplete, 1)
		if err != nil {
			return Result{}, fmt.Errorf("cedarpolicy: blast-radius probe errors: %w", err)
		}
		if probeAllowed {
			reasons := []string{fmt.Sprintf("blast radius rejected by policy: filesChanged=%d prevented permit", in.FilesChanged)}
			reasons = append(reasons, prefixedReasons("cedar forbid", reasons1)...)
			reasons = append(reasons, prefixedReasons("cedar permit with filesChanged=1", probeReasons)...)
			return finish(Result{
				Decision:        RejectWithFeedback,
				Reasons:         reasons,
				MatchedPolicies: mergeMatched(matched1, probeMatched),
			}), nil
		}
	}
	if !in.ProposalComplete && in.FilesChanged != 1 {
		probeAllowed, probeMatched, probeReasons, err := e.evalAllPaths(in, paths, secrets, true, true, 1)
		if err != nil {
			return Result{}, fmt.Errorf("cedarpolicy: combined proposal probe errors: %w", err)
		}
		if probeAllowed {
			reasons := []string{
				fmt.Sprintf("proposal incomplete and blast radius rejected by policy: proposalComplete=false filesChanged=%d prevented permit", in.FilesChanged),
			}
			reasons = append(reasons, prefixedReasons("cedar forbid", reasons1)...)
			reasons = append(reasons, prefixedReasons("cedar permit with complete proposal and filesChanged=1", probeReasons)...)
			return finish(Result{
				Decision:        RejectWithFeedback,
				Reasons:         reasons,
				MatchedPolicies: mergeMatched(matched1, probeMatched),
			}), nil
		}
	}

	// Step 4: hard Deny — either a non-overridable forbid matched or no permit matched.
	if len(matched1) > 0 {
		return finish(Result{
			Decision:        Deny,
			Reasons:         prefixedReasons("cedar forbid", reasons1),
			MatchedPolicies: matched1,
		}), nil
	}
	return finish(Result{
		Decision: Deny,
		Reasons:  []string{"cedar deny: no permit matched"},
	}), nil
}

func (e *Evaluator) evalAllPaths(in Input, paths []string, secrets, approved, complete bool, filesChanged int) (bool, []MatchedPolicy, []string, error) {
	allAllowed := true
	seen := make(map[string]struct{}, 4)
	var matched []MatchedPolicy
	var reasons []string

	for _, p := range paths {
		dec, diag := e.policies.IsAuthorized(cedar.EntityMap{}, buildRequest(in, p, secrets, approved, complete, filesChanged))
		if len(diag.Errors) > 0 {
			return false, nil, nil, fmt.Errorf("%s", formatDiagErrors(diag))
		}
		if dec != cedar.Allow {
			allAllowed = false
		}
		for _, mp := range extractMatchedPolicies(e.policies, diag) {
			if _, exists := seen[mp.PolicyID]; exists {
				continue
			}
			seen[mp.PolicyID] = struct{}{}
			matched = append(matched, mp)
			reason := formatMatchedPolicy(mp)
			if dec != cedar.Allow && p != "" {
				// Name the first path that triggered this policy so multi-file
				// denials are diagnosable without replaying every path.
				reason += " [path=" + p + "]"
			}
			reasons = append(reasons, reason)
		}
	}
	return allAllowed, matched, reasons, nil
}

func buildRequest(in Input, normPath string, secrets, approved, complete bool, filesChanged int) cedar.Request {
	action := in.Action
	if action == "" {
		action = ActionApply
	}
	return cedar.Request{
		Principal: cedar.NewEntityUID("Agent", cedar.String(in.Principal)),
		Action:    cedar.NewEntityUID("Action", cedar.String(action)),
		Resource:  cedar.NewEntityUID(cedar.EntityType(in.ResourceKind), cedar.String(in.Resource)),
		Context: cedar.NewRecord(cedar.RecordMap{
			"environment":      cedar.String(in.Environment),
			"risk":             cedar.String(in.Risk),
			"approved":         cedar.Boolean(approved),
			"proposalComplete": cedar.Boolean(complete),
			"filesChanged":     cedar.Long(filesChanged),
			"touchesSecrets":   cedar.Boolean(secrets),
			"path":             cedar.String(normPath),
		}),
	}
}

func extractMatchedPolicies(ps *cedar.PolicySet, diag cedar.Diagnostic) []MatchedPolicy {
	out := make([]MatchedPolicy, 0, len(diag.Reasons))
	for _, r := range diag.Reasons {
		mp := MatchedPolicy{PolicyID: string(r.PolicyID)}
		if p := ps.Get(r.PolicyID); p != nil {
			anns := p.Annotations()
			mp.AnnotationID = string(anns[annKeyID])
			mp.Reason = string(anns[annKeyReason])
		}
		out = append(out, mp)
	}
	return out
}

func formatMatchedPolicy(mp MatchedPolicy) string {
	switch {
	case mp.AnnotationID != "" && mp.Reason != "":
		return fmt.Sprintf("%s (%s): %s", mp.PolicyID, mp.AnnotationID, mp.Reason)
	case mp.AnnotationID != "":
		return fmt.Sprintf("%s (%s)", mp.PolicyID, mp.AnnotationID)
	case mp.Reason != "":
		return fmt.Sprintf("%s: %s", mp.PolicyID, mp.Reason)
	default:
		return mp.PolicyID
	}
}

func mergeMatched(a, b []MatchedPolicy) []MatchedPolicy {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]MatchedPolicy, 0, len(a)+len(b))
	for _, mp := range a {
		if _, ok := seen[mp.PolicyID]; ok {
			continue
		}
		seen[mp.PolicyID] = struct{}{}
		out = append(out, mp)
	}
	for _, mp := range b {
		if _, ok := seen[mp.PolicyID]; ok {
			continue
		}
		seen[mp.PolicyID] = struct{}{}
		out = append(out, mp)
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
