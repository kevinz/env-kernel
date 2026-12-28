package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"envkernel.io/kernel/internal/cedarpolicy"
	"envkernel.io/kernel/pkg/contract"
)

// Activities hosts the domain-free kernel workflow activities (proposal,
// gate evaluation, and evidence sealing). Tool Apply/Verify activities live
// outside the kernel on adapter task queues.
type Activities struct {
	HTTPClient        *http.Client
	APIKey            string
	ProposalValidator contract.ProposalValidator
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(h[:])
}

// MockAgentProposal stands in for the replaceable agent body. It relays the
// structured proposal supplied by the context bundle; it never learns domain
// content or executes anything itself.
func (Activities) MockAgentProposal(ctx context.Context, in contract.Input, attempt int) (contract.Proposal, error) {
	if in.ProposalTarget == "" {
		return contract.Proposal{}, fmt.Errorf("mock proposal requires proposalTarget in input")
	}
	files := in.ProposalFiles
	if len(files) == 0 {
		files = []string{in.ProposalTarget}
	}
	if attempt <= in.MockIncompleteAttempts {
		summary := in.ProposalIncompleteSummary
		if summary == "" {
			summary = "incomplete proposal missing desired content"
		}
		p := contract.Proposal{
			Attempt:  attempt,
			Complete: false,
			Files:    files,
			Target:   in.ProposalTarget,
			Summary:  summary,
			Source:   "mock",
		}
		p.Digest = contract.ProposalDigest(in, p)
		return p, nil
	}
	p := contract.Proposal{
		Attempt:  attempt,
		Complete: in.ProposalContent != "",
		Files:    files,
		Target:   in.ProposalTarget,
		Content:  in.ProposalContent,
		Summary:  in.ProposalSummary,
		Source:   "mock",
	}
	p.Digest = contract.ProposalDigest(in, p)
	return p, nil
}

func (Activities) CedarEvaluate(ctx context.Context, in contract.Input, p contract.Proposal, approved bool) (contract.GateResult, error) {
	cedarIn := cedarpolicy.Input{
		Principal:        in.Principal,
		Resource:         in.Resource,
		ResourceKind:     in.ResourceKind,
		Environment:      in.Environment,
		Risk:             in.Risk,
		Approved:         approved,
		ProposalComplete: p.Complete,
		FilesChanged:     len(p.Files),
		ChangedPaths:     p.Files,
	}
	var (
		r   cedarpolicy.Result
		err error
	)
	if in.CompiledPolicy != "" {
		if in.LockedPolicyDigest == "" {
			return contract.GateResult{}, fmt.Errorf("cedar evaluation fail-closed: lockedPolicyDigest is required when compiledPolicy is present")
		}
		r, err = cedarpolicy.EvaluateCompiled(in.LockedPolicyDigest, in.CompiledPolicy, cedarIn)
	} else {
		r, err = cedarpolicy.Evaluate(cedarIn)
	}
	if err != nil {
		return contract.GateResult{}, err
	}
	matched := make([]contract.MatchedPolicy, 0, len(r.MatchedPolicies))
	for _, mp := range r.MatchedPolicies {
		matched = append(matched, contract.MatchedPolicy{
			PolicyID:     mp.PolicyID,
			AnnotationID: mp.AnnotationID,
			Reason:       mp.Reason,
		})
	}
	return contract.GateResult{
		Decision:           string(r.Decision),
		Reasons:            r.Reasons,
		PolicyDigest:       r.PolicyDigest,
		MatchedPolicies:    matched,
		EvalDurationMicros: r.EvalDurationMicros,
	}, nil
}

func (Activities) WriteEvidence(ctx context.Context, in contract.Input, out contract.Output) (contract.Output, error) {
	if err := os.MkdirAll(in.EvidenceDir, 0o755); err != nil {
		return out, err
	}
	doc := map[string]any{
		"pathRunID":              in.PathRunID,
		"agentProvider":          in.AgentProvider,
		"model":                  in.Model,
		"principal":              in.Principal,
		"resource":               in.Resource,
		"resourceKind":           in.ResourceKind,
		"tool":                   in.Tool,
		"toolAdapter":            in.ToolAdapter,
		"toolTaskQueue":          in.ToolTaskQueue,
		"toolGrant":              in.ToolGrant,
		"lockedGoldenPathDigest": in.LockedGoldenPathDigest,
		"lockedPolicyDigest":     in.LockedPolicyDigest,
		"phase":                  out.Phase,
		"history":                out.History,
		"revision":               out.Revision,
		"duplicate":              out.Duplicate,
	}
	if in.BaselinePolicyDigest != "" {
		doc["baselinePolicyDigest"] = in.BaselinePolicyDigest
	}
	if in.CompiledPolicy != "" {
		doc["compiledPolicy"] = in.CompiledPolicy
	}
	if in.PolicySources != nil {
		doc["policySources"] = in.PolicySources
	}
	if len(out.PolicyDecisions) > 0 {
		doc["policyDecisions"] = out.PolicyDecisions
	}
	if out.CredentialRef != nil {
		// Record non-secret credential metadata (ref, broker, purpose, scopes,
		// issuedAt, expiresAt) only; secret values never reach Evidence.
		doc["credentialRef"] = out.CredentialRef
	}
	payload, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return out, err
	}
	path := filepath.Join(in.EvidenceDir, in.PathRunID+".json")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		return out, err
	}
	out.Evidence = path
	out.Digest = digest(string(payload))
	return out, nil
}
