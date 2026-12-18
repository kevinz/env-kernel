package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// AgentProposal is the replaceable agent body. The Golden Path contract is the
// structured Proposal; whether it comes from the mock or a real model endpoint
// is an AgentDefinition choice, not a path change. Parse/validation failures
// return an incomplete proposal so Cedar/Gate maps them to
// RejectWithFeedback and the workflow correction loop feeds the reason back.
func (a Activities) AgentProposal(ctx context.Context, in Input, attempt int, feedback string) (Proposal, error) {
	if in.AgentProvider == "openai" {
		return a.llmProposal(ctx, in, attempt, feedback)
	}
	p, err := a.MockAgentProposal(ctx, in, attempt)
	if err == nil && p.Source == "" {
		p.Source = "mock"
	}
	return p, err
}

type llmProposalJSON struct {
	Complete bool     `json:"complete"`
	Files    []string `json:"files"`
	Target   string   `json:"target"`
	Content  string   `json:"content"`
	Summary  string   `json:"summary"`
}

func incompleteProposal(attempt int, source, reason string) Proposal {
	return Proposal{
		Attempt:  attempt,
		Complete: false,
		Files:    []string{"config/payment.yaml"},
		Target:   "config/payment.yaml",
		Summary:  reason,
		Digest:   digest(reason),
		Source:   source,
	}
}

// parseLLMProposal extracts and validates the structured proposal. Anything
// unusable becomes an incomplete proposal (gate feedback), never free text
// entering the execution chain.
func parseLLMProposal(attempt int, source, raw string) Proposal {
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return incompleteProposal(attempt, source, "model output was not a JSON proposal object; return JSON only")
	}
	var parsed llmProposalJSON
	if err := json.Unmarshal([]byte(raw[start:end+1]), &parsed); err != nil {
		return incompleteProposal(attempt, source, "model JSON proposal did not parse: "+err.Error())
	}
	content := parsed.Content
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	p := Proposal{
		Attempt:  attempt,
		Complete: parsed.Complete,
		Files:    parsed.Files,
		Target:   parsed.Target,
		Content:  content,
		Summary:  parsed.Summary,
		Source:   source,
	}
	if len(p.Files) == 0 && p.Target != "" {
		p.Files = []string{p.Target}
	}
	// Deterministic completeness check: the rollback target content must be
	// the last-known-good values from the context bundle.
	if p.Complete {
		for _, want := range []string{"timeout_ms: 3000", "retries: 2", "feature_flag: stable"} {
			if !strings.Contains(p.Content, want) {
				return incompleteProposal(attempt, source,
					"proposal content missing required rollback line: "+want)
			}
		}
		if p.Target == "" || len(p.Files) == 0 {
			return incompleteProposal(attempt, source, "proposal missing target/files")
		}
	}
	p.Digest = digest(p.Target + p.Content)
	return p
}

func (Activities) llmProposal(ctx context.Context, in Input, attempt int, feedback string) (Proposal, error) {
	endpoint := strings.TrimSuffix(in.ModelEndpoint, "/")
	model := in.Model
	if model == "" {
		model = "qwen2.5-7b-instruct"
	}
	source := "openai:" + model
	if endpoint == "" {
		return incompleteProposal(attempt, source, "model endpoint not configured"), nil
	}

	current := ""
	if data, err := os.ReadFile(filepath.Join(in.RepoPath, "config/payment.yaml")); err == nil {
		current = string(data)
	}
	user := fmt.Sprintf(`Incident: payment-prod latency SLO breached after a config change.
Current config/payment.yaml:
%s
Last known good values: timeout_ms 3000, retries 2, feature_flag stable.
Propose rolling back ONLY config/payment.yaml to the last known good values.
Return ONLY a JSON object, no markdown, with fields:
{"complete":true,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"<full file content>","summary":"<one line>"}`, current)
	if feedback != "" {
		user += "\nGate feedback on your previous proposal: " + feedback +
			"\nFix it and return the corrected JSON object only."
	}

	body, _ := json.Marshal(map[string]any{
		"model":       model,
		"temperature": 0,
		"messages": []map[string]string{
			{"role": "system", "content": "You are an SRE agent inside a governed Golden Path. You only propose structured JSON; you never execute. Output JSON only."},
			{"role": "user", "content": user},
		},
	})
	reqCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Proposal{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return incompleteProposal(attempt, source, "model endpoint unreachable: "+err.Error()), nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Proposal{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return incompleteProposal(attempt, source,
			fmt.Sprintf("model endpoint status %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))), nil
	}
	var chat struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &chat); err != nil || len(chat.Choices) == 0 {
		return incompleteProposal(attempt, source, "model response had no choices"), nil
	}
	return parseLLMProposal(attempt, source, chat.Choices[0].Message.Content), nil
}
