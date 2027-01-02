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
	"strings"
	"unicode/utf8"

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
	if strings.TrimSpace(in.ProposalTarget) == "" {
		return contract.Proposal{}, fmt.Errorf("mock proposal requires proposalTarget in input")
	}
	defaultTarget := in.Validation.RequiredTarget
	if defaultTarget != "" {
		if _, err := cedarpolicy.NormalizePath(defaultTarget); err != nil {
			defaultTarget = ""
		}
	}
	files := in.ProposalFiles
	if len(files) > maxProposalFiles {
		return incompleteProposal(in, attempt, defaultTarget, "mock",
			fmt.Sprintf("proposal lists %d files, exceeding max %d", len(files), maxProposalFiles)), nil
	}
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
	complete := in.ProposalContent != ""
	target := in.ProposalTarget
	if complete {
		normTarget, err := cedarpolicy.NormalizePath(target)
		if err != nil {
			return incompleteProposal(in, attempt, defaultTarget, "mock",
				fmt.Sprintf("proposal target %q is invalid: %v", target, err)), nil
		}
		normFiles := make([]string, len(files))
		targetInFiles := false
		for i, f := range files {
			if nf, nerr := cedarpolicy.NormalizePath(f); nerr == nil {
				normFiles[i] = nf
				if nf == normTarget {
					targetInFiles = true
				}
			} else {
				normFiles[i] = f
			}
		}
		if !targetInFiles {
			return incompleteProposal(in, attempt, defaultTarget, "mock",
				fmt.Sprintf("proposal target %q must be included in proposal files", normTarget)), nil
		}
		target = normTarget
		files = normFiles
	}
	p := contract.Proposal{
		Attempt:  attempt,
		Complete: complete,
		Files:    files,
		Target:   target,
		Content:  in.ProposalContent,
		Summary:  in.ProposalSummary,
		Source:   "mock",
	}
	p.Digest = contract.ProposalDigest(in, p)
	return p, nil
}

var scrubbedReadParamKeys = map[string]struct{}{
	"agentprovider": {}, "modelendpoint": {}, "model": {},
	"promptsystem": {}, "promptuser": {}, "promptcontextfile": {},
	"validatortarget": {}, "validatorcontains": {}, "evidencedir": {},
	"tool": {}, "tooltaskqueue": {}, "toolgrant": {},
	"credentialbroker": {}, "credentialref": {}, "credentialscopes": {},
	"credentialmaxttl": {}, "credentialsecret": {}, "brokerref": {},
	"compiledpolicy": {}, "lockedpolicydigest": {}, "baselinepolicydigest": {},
	"policysources": {}, "contextcontent": {}, "targetdir": {},
	"proposaltarget": {}, "proposalfiles": {}, "proposalcontent": {},
	"proposalsummary": {}, "proposalincompletesummary": {}, "mockincompleteattempts": {},
	"approvalttl": {}, "approvalexpiresat": {}, "requestedby": {}, "previewdigest": {},
	"readroot": {}, "readgroup": {}, "readfiles": {},
	"verifythreshold": {},
}

func isScrubbedReadParamKey(k string) bool {
	lk := strings.ToLower(k)
	if _, ok := scrubbedReadParamKeys[lk]; ok {
		return true
	}
	return strings.HasPrefix(lk, "verify.") || strings.HasPrefix(lk, "metrics.")
}

func hasReadParamControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// filterReadParams enforces default-deny allowlist filtering and reserved-key
// scrubbing before params reach a ReadTool activity.
func filterReadParams(params map[string]string, allowed []string) map[string]string {
	if len(params) == 0 || len(allowed) == 0 {
		return nil
	}
	allowSet := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allowSet[k] = struct{}{}
	}
	var out map[string]string
	for k, v := range params {
		if _, ok := allowSet[k]; !ok || isScrubbedReadParamKey(k) {
			continue
		}
		if len(v) < 1 || len(v) > 1024 || hasReadParamControlChar(v) {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[k] = v
	}
	return out
}

// gateActionForSteps derives the Cedar data-plane action from the resolved
// step plan: write paths (containing a Tool step) evaluate Action::"apply";
// read-only paths evaluate Action::"propose". Empty steps default to apply
// (fail-closed) when evaluated directly outside PathRunWorkflow.
func gateActionForSteps(steps []contract.StepSpec) string {
	if len(steps) == 0 {
		return contract.GateActionApply
	}
	for _, s := range steps {
		if s.Type == contract.StepTypeTool {
			return contract.GateActionApply
		}
	}
	return contract.GateActionPropose
}

// effectiveProposalPaths returns the deduplicated union of p.Files and any
// non-empty p.Target so a proposal bypassing AgentProposal can never omit its
// write Target from Cedar path and blast-radius evaluation. Valid relative
// paths are deduplicated by normalized form; malformed paths are kept verbatim
// so CedarEvaluate fails closed with hard Deny.
func effectiveProposalPaths(p contract.Proposal) []string {
	if len(p.Files) == 0 && strings.TrimSpace(p.Target) == "" {
		return nil
	}
	seenNorm := make(map[string]struct{}, len(p.Files)+1)
	out := make([]string, 0, len(p.Files)+1)
	add := func(raw string) {
		if norm, err := cedarpolicy.NormalizePath(raw); err == nil {
			if _, dup := seenNorm[norm]; dup {
				return
			}
			seenNorm[norm] = struct{}{}
			out = append(out, norm)
			return
		}
		out = append(out, raw)
	}
	for _, f := range p.Files {
		add(f)
	}
	if strings.TrimSpace(p.Target) != "" {
		add(p.Target)
	}
	return out
}

func (Activities) CedarEvaluate(ctx context.Context, in contract.Input, p contract.Proposal, approved bool) (contract.GateResult, error) {
	evalPaths := effectiveProposalPaths(p)
	cedarIn := cedarpolicy.Input{
		Principal:        in.Principal,
		Action:           gateActionForSteps(in.Steps),
		Resource:         in.Resource,
		ResourceKind:     in.ResourceKind,
		Environment:      in.Environment,
		Risk:             in.Risk,
		Approved:         approved,
		ProposalComplete: p.Complete,
		FilesChanged:     len(evalPaths),
		ChangedPaths:     evalPaths,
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

// VerifyApprovalSignature verifies the platform-channel HMAC-SHA256 tag on an
// approval signal. Invalid signatures or missing keys always return (result, nil)
// so Temporal never amplifies failures via activity retries.
func (Activities) VerifyApprovalSignature(_ context.Context, req contract.VerifySignatureRequest) (contract.VerifySignatureResult, error) {
	primary := os.Getenv(contract.ApprovalHMACKeyEnv)
	prev := os.Getenv(contract.ApprovalHMACPrevKeyEnv)
	return contract.VerifyApprovalSignal(primary, prev, req), nil
}

// VerifyEmergencyStopSignature verifies the platform-channel HMAC-SHA256 tag on
// a domain-separated ("stop-v1") emergency stop signal. Always returns
// (result, nil) so invalid signatures or missing keys never trigger retries.
func (Activities) VerifyEmergencyStopSignature(_ context.Context, req contract.VerifyStopSignatureRequest) (contract.VerifySignatureResult, error) {
	primary := os.Getenv(contract.ApprovalHMACKeyEnv)
	prev := os.Getenv(contract.ApprovalHMACPrevKeyEnv)
	return contract.VerifyEmergencyStopSignal(primary, prev, req), nil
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
	if len(out.ReadResults) > 0 {
		// Record metadata/reference only; raw ReadTool data is never persisted.
		doc["readResults"] = out.ReadResults
	}
	if out.SystemPromptDigest != "" {
		doc["systemPromptDigest"] = out.SystemPromptDigest
	} else if strings.TrimSpace(in.Prompt.SystemPrompt) != "" {
		doc["systemPromptDigest"] = contract.BytesDigest([]byte(in.Prompt.SystemPrompt))
	}
	if out.UserPromptDigest != "" {
		doc["userPromptDigest"] = out.UserPromptDigest
	} else if strings.TrimSpace(in.Prompt.UserPrompt) != "" {
		doc["userPromptDigest"] = contract.BytesDigest([]byte(in.Prompt.UserPrompt))
	}
	if strings.TrimSpace(in.Prompt.UserPrompt) != "" {
		doc["userPromptTemplateDigest"] = contract.BytesDigest([]byte(in.Prompt.UserPrompt))
	}
	if out.CredentialRef != nil {
		// Record non-secret credential metadata (ref, broker, purpose, scopes,
		// issuedAt, expiresAt) only; secret values never reach Evidence.
		doc["credentialRef"] = out.CredentialRef
	}
	if out.CancelStep != "" {
		doc["cancelStep"] = out.CancelStep
	}
	if out.TerminalStep != "" {
		doc["terminalStep"] = out.TerminalStep
	}
	if out.TerminalReason != "" {
		doc["terminalReason"] = out.TerminalReason
	}
	if len(in.Steps) > 0 {
		// Seal the resolved execution plan (summary projection only;
		// ToolConfig may carry platform-internal paths and stays out).
		steps := make([]map[string]string, 0, len(in.Steps))
		for _, st := range in.Steps {
			steps = append(steps, map[string]string{
				"name": st.Name, "type": st.Type, "ref": st.Ref,
				"toolAdapter": st.ToolAdapter, "toolGrant": st.ToolGrant,
			})
		}
		doc["steps"] = steps
	}
	if out.EmergencyStop != nil {
		doc["emergencyStop"] = out.EmergencyStop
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

// truncateUTF8 cuts s to at most maxBytes on a valid UTF-8 rune boundary.
func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// processReadResult verifies the SHA-256 digest of raw ReadTool data, applies
// per-step and total byte limits, and separates prompt context from metadata-only
// evidence records.
func processReadResult(step contract.StepSpec, res contract.ReadResult, remainingBudget int) (contract.ReadContext, contract.ReadEvidenceRecord, error) {
	if !strings.HasPrefix(res.Digest, "sha256:") || res.Digest != contract.BytesDigest([]byte(res.Data)) {
		return contract.ReadContext{}, contract.ReadEvidenceRecord{}, fmt.Errorf(
			"read tool %q step %q digest mismatch: got %q", step.Ref, step.Name, res.Digest)
	}
	limit := contract.MaxReadToolDataBytes
	if remainingBudget < limit {
		limit = remainingBudget
	}
	if limit < 0 {
		limit = 0
	}
	data, dataTrunc := truncateUTF8(res.Data, limit)
	summary, sumTrunc := truncateUTF8(res.Summary, contract.MaxReadToolSummaryBytes)
	finalDigest := res.Digest
	if dataTrunc {
		finalDigest = contract.BytesDigest([]byte(data))
	}
	rc := contract.ReadContext{
		Step:   step.Name,
		Tool:   step.Ref,
		Digest: finalDigest,
		Data:   data,
	}
	ev := contract.ReadEvidenceRecord{
		Step:        step.Name,
		Tool:        step.Ref,
		ToolAdapter: step.ToolAdapter,
		ToolGrant:   step.ToolGrant,
		Digest:      finalDigest,
		Summary:     summary,
		SourceURI:   res.SourceURI,
		Bytes:       len(data),
		Truncated:   res.Truncated || dataTrunc || sumTrunc,
	}
	return rc, ev, nil
}

func newPolicyDecisionRecord(attempt int, stage, action string, in contract.Input, p contract.Proposal, approved bool, gate contract.GateResult) contract.PolicyDecisionRecord {
	if action == "" {
		action = contract.GateActionApply
	}
	paths := effectiveProposalPaths(p)
	return contract.PolicyDecisionRecord{
		Attempt:      attempt,
		Stage:        stage,
		PolicyDigest: gate.PolicyDigest,
		Request: contract.PolicyEvalRequest{
			Principal:        in.Principal,
			Action:           action,
			ResourceKind:     in.ResourceKind,
			Resource:         in.Resource,
			Environment:      in.Environment,
			Risk:             in.Risk,
			Approved:         approved,
			ProposalComplete: p.Complete,
			FilesChanged:     len(paths),
			ChangedPaths:     paths,
		},
		Decision:           gate.Decision,
		Reasons:            gate.Reasons,
		MatchedPolicies:    gate.MatchedPolicies,
		EvalDurationMicros: gate.EvalDurationMicros,
	}
}

func formatGateRecord(label string, gate contract.GateResult) string {
	if len(gate.Reasons) == 0 {
		return fmt.Sprintf("%s=%s", label, gate.Decision)
	}
	return fmt.Sprintf("%s=%s reasons=[%s]", label, gate.Decision, strings.Join(gate.Reasons, "; "))
}
