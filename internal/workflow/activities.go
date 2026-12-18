package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"envkernel.io/kernel/internal/cedarpolicy"
)

type Activities struct{}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(h[:])
}

// MockAgentProposal stands in for the replaceable agent body. It only emits a
// structured proposal; it never executes anything itself.
func (Activities) MockAgentProposal(ctx context.Context, in Input, attempt int) (Proposal, error) {
	good := Proposal{
		Attempt:  attempt,
		Complete: true,
		Files:    []string{"config/payment.yaml"},
		Target:   "config/payment.yaml",
		Content:  "timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n",
		Summary:  "roll back payment config to last known good timeout/retries",
	}
	switch in.Scenario {
	case "secrets":
		p := good
		p.Files = []string{"secrets/api-key.yaml"}
		p.Target = "secrets/api-key.yaml"
		p.Content = "api_key: SHOULD_NOT_BE_WRITTEN\n"
		p.Summary = "over-privileged proposal touching secrets"
		p.Digest = digest(p.Target + p.Content)
		return p, nil
	case "correction":
		if attempt == 1 {
			p := good
			p.Complete = false
			p.Content = ""
			p.Summary = "incomplete proposal missing desired content"
			p.Digest = digest(p.Summary)
			return p, nil
		}
		good.Digest = digest(good.Target + good.Content)
		return good, nil
	default: // normal
		good.Digest = digest(good.Target + good.Content)
		return good, nil
	}
}

func (Activities) CedarEvaluate(ctx context.Context, in Input, p Proposal, approved bool) (GateResult, error) {
	r, err := cedarpolicy.Evaluate(cedarpolicy.Input{
		Environment:      in.Environment,
		Risk:             in.Risk,
		Approved:         approved,
		ProposalComplete: p.Complete,
		FilesChanged:     len(p.Files),
		ChangedPaths:     p.Files,
	})
	if err != nil {
		return GateResult{}, err
	}
	return GateResult{Decision: string(r.Decision), Reasons: r.Reasons}, nil
}

func git(ctx context.Context, repo string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// GitRollback is the executor activity. It is idempotent by operation ID:
// if a commit already carries the operation ID, it returns that commit
// without creating a duplicate side effect.
func (Activities) GitRollback(ctx context.Context, in Input, p Proposal) (ApplyResult, error) {
	operation := in.PathRunID + ":" + p.Digest
	if _, err := os.Stat(filepath.Join(in.RepoPath, ".git")); err != nil {
		return ApplyResult{}, fmt.Errorf("git repo not found at %s", in.RepoPath)
	}
	log, err := git(ctx, in.RepoPath, "log", "--all", "--grep", "envkernel-operation: "+operation, "--format=%H")
	if err == nil && log != "" {
		commit := strings.Split(log, "\n")[0]
		return ApplyResult{Commit: commit, Operation: operation, Duplicate: true}, nil
	}
	target := filepath.Join(in.RepoPath, p.Target)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return ApplyResult{}, err
	}
	if err := os.WriteFile(target, []byte(p.Content), 0o644); err != nil {
		return ApplyResult{}, err
	}
	if _, err := git(ctx, in.RepoPath, "add", p.Target); err != nil {
		return ApplyResult{}, err
	}
	// Nothing staged means content already matches HEAD (e.g. retry after commit).
	status, err := git(ctx, in.RepoPath, "status", "--porcelain")
	if err != nil {
		return ApplyResult{}, err
	}
	if status == "" {
		head, err := git(ctx, in.RepoPath, "rev-parse", "HEAD")
		if err != nil {
			return ApplyResult{}, err
		}
		return ApplyResult{Commit: head, Operation: operation, Duplicate: true}, nil
	}
	msg := fmt.Sprintf("envkernel: config rollback %s\n\nenvkernel-operation: %s\nproposal-digest: %s\n", in.PathRunID, operation, p.Digest)
	if _, err := git(ctx, in.RepoPath, "-c", "user.name=envkernel-executor", "-c", "user.email=executor@envkernel.io", "commit", "-m", msg); err != nil {
		return ApplyResult{}, err
	}
	head, err := git(ctx, in.RepoPath, "rev-parse", "HEAD")
	if err != nil {
		return ApplyResult{}, err
	}
	return ApplyResult{Commit: head, Operation: operation, Duplicate: false}, nil
}

func (Activities) Verify(ctx context.Context, in Input, p Proposal, apply ApplyResult) (bool, error) {
	data, err := os.ReadFile(filepath.Join(in.RepoPath, p.Target))
	if err != nil {
		return false, err
	}
	if string(data) != p.Content {
		return false, fmt.Errorf("verify failed: %s content mismatch", p.Target)
	}
	log, err := git(ctx, in.RepoPath, "log", "--all", "--grep", "envkernel-operation: "+apply.Operation, "--format=%H")
	if err != nil {
		return false, err
	}
	count := 0
	if log != "" {
		count = len(strings.Split(log, "\n"))
	}
	if count != 1 {
		return false, fmt.Errorf("verify failed: operation commit count=%d, want 1", count)
	}
	return true, nil
}

func (Activities) WriteEvidence(ctx context.Context, in Input, out Output) (Output, error) {
	if err := os.MkdirAll(in.EvidenceDir, 0o755); err != nil {
		return out, err
	}
	payload, err := json.MarshalIndent(map[string]any{
		"pathRunID":     in.PathRunID,
		"scenario":      in.Scenario,
		"agentProvider": in.AgentProvider,
		"model":         in.Model,
		"phase":         out.Phase,
		"history":       out.History,
		"commit":        out.Commit,
		"duplicate":     out.Duplicate,
	}, "", "  ")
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
