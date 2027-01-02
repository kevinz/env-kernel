// Package adapter is the SRE config-rollback Tool Adapter. It lives outside
// the kernel and depends only on the public pkg/contract types.
package adapter

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"envkernel.io/kernel/pkg/contract"
)

const (
	// TaskQueue is the Temporal task queue for the SRE config-rollback tool adapter.
	TaskQueue = "env-kernel-tools-sre"

	// DefaultTool is the default tool label recorded in Git commits.
	DefaultTool = "git-config-rollback"

	targetPath      = "config/payment.yaml"
	rollbackContent = "timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n"
)

var requiredLines = []string{
	"timeout_ms: 3000",
	"retries: 2",
	"feature_flag: stable",
}

// Activities implements contract.ToolAdapter for the SRE config-rollback slice.
type Activities struct{}

var _ contract.ToolAdapter = Activities{}

// ValidateProposal performs the deterministic SRE rollback content check.
func ValidateProposal(_ contract.Input, p contract.Proposal) error {
	if p.Target != targetPath {
		return fmt.Errorf("sre rollback adapter only applies %s, got %q", targetPath, p.Target)
	}
	if len(p.Files) == 0 {
		return fmt.Errorf("proposal missing target/files")
	}
	for _, want := range requiredLines {
		if !strings.Contains(p.Content, want) {
			return fmt.Errorf("proposal content missing required rollback line: %s", want)
		}
	}
	return nil
}

// PromptBundle returns the default SRE config-rollback prompt bundle.
func PromptBundle() contract.PromptBundle {
	return contract.PromptBundle{
		SystemPrompt: "You are an SRE agent inside a governed Golden Path. You only propose structured JSON; you never execute. Output JSON only.",
		UserPrompt: `Incident: payment-prod latency SLO breached after a config change.
Current config/payment.yaml:
{{context}}
Last known good values: timeout_ms 3000, retries 2, feature_flag stable.
Propose rolling back ONLY config/payment.yaml to the last known good values.
Return ONLY a JSON object, no markdown, with fields:
{"complete":true,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"<full file content>","summary":"<one line>"}`,
		ContextFile: targetPath,
	}
}

// ValidationSpec returns the declarative validation spec for SRE rollback proposals.
func ValidationSpec() contract.ValidationSpec {
	return contract.ValidationSpec{
		RequiredTarget:     targetPath,
		RequiredSubstrings: append([]string(nil), requiredLines...),
	}
}

// MockProposalInputs builds generic contract.Input fields for SRE mock scenarios.
func MockProposalInputs(scenario string) contract.Input {
	in := contract.Input{
		Tool:            DefaultTool,
		ToolTaskQueue:   TaskQueue,
		Prompt:          PromptBundle(),
		Validation:      ValidationSpec(),
		ProposalTarget:  targetPath,
		ProposalFiles:   []string{targetPath},
		ProposalContent: rollbackContent,
		ProposalSummary: "roll back payment config to last known good timeout/retries",
	}
	switch scenario {
	case "secrets":
		in.ProposalTarget = "secrets/api-key.yaml"
		in.ProposalFiles = []string{"secrets/api-key.yaml"}
		in.ProposalContent = "api_key: SHOULD_NOT_BE_WRITTEN\n"
		in.ProposalSummary = "over-privileged proposal touching secrets"
	case "correction":
		in.MockIncompleteAttempts = 1
		in.ProposalIncompleteSummary = "incomplete proposal missing desired content"
	}
	return in
}

func git(ctx context.Context, repo string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func resolveTargetWithinRoot(targetDir, rawTarget string) (string, string, error) {
	if rawTarget == "" || strings.TrimSpace(rawTarget) == "" {
		return "", "", fmt.Errorf("proposal target is empty")
	}
	for i := 0; i < len(rawTarget); i++ {
		if rawTarget[i] < 0x20 || rawTarget[i] == 0x7f {
			return "", "", fmt.Errorf("control character in target %q", rawTarget)
		}
	}
	if strings.Contains(rawTarget, "\\") {
		return "", "", fmt.Errorf("backslash not allowed in target %q", rawTarget)
	}
	if strings.HasPrefix(rawTarget, "/") || filepath.IsAbs(rawTarget) {
		return "", "", fmt.Errorf("absolute target path not allowed: %q", rawTarget)
	}
	for _, seg := range strings.Split(filepath.ToSlash(rawTarget), "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("parent traversal not allowed in target %q", rawTarget)
		}
		if strings.EqualFold(seg, ".git") {
			return "", "", fmt.Errorf(".git path not allowed in target %q", rawTarget)
		}
	}
	cleanRel := filepath.Clean(rawTarget)
	cleanSlash := filepath.ToSlash(cleanRel)
	if cleanSlash == "" || cleanSlash == "." || cleanSlash == ".." ||
		strings.HasPrefix(cleanSlash, "../") || strings.HasPrefix(cleanSlash, "/") {
		return "", "", fmt.Errorf("target %q escapes targetDir", rawTarget)
	}
	absRoot, err := filepath.Abs(targetDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve targetDir: %w", err)
	}
	absTarget, err := filepath.Abs(filepath.Join(absRoot, cleanRel))
	if err != nil {
		return "", "", fmt.Errorf("resolve target %q: %w", rawTarget, err)
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", fmt.Errorf("target %q escapes targetDir", rawTarget)
	}
	if realRoot, err := filepath.EvalSymlinks(absRoot); err == nil {
		cur := absTarget
		for {
			fi, lerr := os.Lstat(cur)
			if lerr == nil {
				if cur == absTarget && fi.Mode()&os.ModeSymlink != 0 {
					return "", "", fmt.Errorf("symlink target %q not allowed", rawTarget)
				}
				realCur, serr := filepath.EvalSymlinks(cur)
				if serr != nil {
					return "", "", fmt.Errorf("resolve symlink for %q: %w", rawTarget, serr)
				}
				realRel, rerr := filepath.Rel(realRoot, realCur)
				if rerr != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) || filepath.IsAbs(realRel) {
					return "", "", fmt.Errorf("target %q escapes targetDir via symlink", rawTarget)
				}
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return absTarget, cleanSlash, nil
}

// Apply is the generic executor activity for SRE Git config rollback.
// It is idempotent by operation ID (PathRunID + proposal digest).
func (Activities) Apply(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
	targetDir := in.ToolConfig["targetDir"]
	if targetDir == "" {
		return contract.ApplyResult{}, fmt.Errorf("toolConfig.targetDir is required")
	}
	target, relTarget, err := resolveTargetWithinRoot(targetDir, p.Target)
	if err != nil {
		return contract.ApplyResult{}, err
	}
	operation := in.PathRunID + ":" + p.Digest
	if _, err := os.Stat(filepath.Join(targetDir, ".git")); err != nil {
		return contract.ApplyResult{}, fmt.Errorf("git repo not found at %s", targetDir)
	}
	log, err := git(ctx, targetDir, "log", "--all", "--grep", "envkernel-operation: "+operation, "--format=%H")
	if err == nil && log != "" {
		rev := strings.Split(log, "\n")[0]
		return contract.ApplyResult{Revision: rev, Operation: operation, Duplicate: true}, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return contract.ApplyResult{}, err
	}
	if err := os.WriteFile(target, []byte(p.Content), 0o644); err != nil {
		return contract.ApplyResult{}, err
	}
	if _, err := git(ctx, targetDir, "add", "--", relTarget); err != nil {
		return contract.ApplyResult{}, err
	}
	// Nothing staged means content already matches HEAD (e.g. retry after commit).
	status, err := git(ctx, targetDir, "status", "--porcelain")
	if err != nil {
		return contract.ApplyResult{}, err
	}
	if status == "" {
		head, err := git(ctx, targetDir, "rev-parse", "HEAD")
		if err != nil {
			return contract.ApplyResult{}, err
		}
		return contract.ApplyResult{Revision: head, Operation: operation, Duplicate: true}, nil
	}
	tool := in.Tool
	if tool == "" {
		tool = DefaultTool
	}
	msg := fmt.Sprintf("envkernel: %s %s\n\nenvkernel-operation: %s\nproposal-digest: %s\n", tool, in.PathRunID, operation, p.Digest)
	if _, err := git(ctx, targetDir, "-c", "user.name=envkernel-executor", "-c", "user.email=executor@envkernel.io", "commit", "-m", msg); err != nil {
		return contract.ApplyResult{}, err
	}
	head, err := git(ctx, targetDir, "rev-parse", "HEAD")
	if err != nil {
		return contract.ApplyResult{}, err
	}
	return contract.ApplyResult{Revision: head, Operation: operation, Duplicate: false}, nil
}

// Verify re-reads the target file and verifies exactly one commit carries the
// operation ID.
func (Activities) Verify(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
	const checkName = "target-file-and-commit"
	const threshold = "exact content + 1 operation commit"
	targetDir := in.ToolConfig["targetDir"]
	if targetDir == "" {
		return contract.VerifyResult{
			OK:     false,
			Detail: "toolConfig.targetDir is required",
			Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: "missing-targetDir", Threshold: threshold, Passed: false}},
		}, nil
	}
	target, _, err := resolveTargetWithinRoot(targetDir, p.Target)
	if err != nil {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("invalid target %q: %v", p.Target, err),
			Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: "invalid-target", Threshold: threshold, Passed: false}},
		}, nil
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("read %s failed: %v", p.Target, err),
			Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: "read-error", Threshold: threshold, Passed: false}},
		}, nil
	}
	if string(data) != p.Content {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("%s content mismatch", p.Target),
			Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: "content-mismatch", Threshold: threshold, Passed: false}},
		}, nil
	}
	log, err := git(ctx, targetDir, "log", "--all", "--grep", "envkernel-operation: "+apply.Operation, "--format=%H")
	if err != nil {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("git log failed: %v", err),
			Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: "git-error", Threshold: threshold, Passed: false}},
		}, nil
	}
	count := 0
	if log != "" {
		count = len(strings.Split(log, "\n"))
	}
	// A no-op duplicate apply (target already at proposal content) creates no
	// operation commit; content match + Duplicate is a valid verify outcome.
	if count != 1 && !(apply.Duplicate && count == 0) {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("operation revision count=%d, want 1", count),
			Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: fmt.Sprintf("matched, commits=%d", count), Threshold: threshold, Passed: false}},
		}, nil
	}
	return contract.VerifyResult{
		OK:     true,
		Detail: fmt.Sprintf("re-read %s: content matches proposal and %d operation commit(s) found (duplicate=%t)", p.Target, count, apply.Duplicate),
		Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: fmt.Sprintf("matched, commits=%d", count), Threshold: threshold, Passed: true}},
	}, nil
}

// Compensate is not supported by the env-kernel-sre adapter.
func (Activities) Compensate(_ context.Context, _ contract.Input, _ contract.Proposal, _ contract.ApplyResult, _ contract.VerifyResult) (contract.CompensateResult, error) {
	return contract.CompensateResult{
		OK:     false,
		Detail: "compensation not supported by env-kernel-sre adapter",
	}, nil
}
