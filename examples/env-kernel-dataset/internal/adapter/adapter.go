// Package adapter is the dataset-correction Tool Adapter: the business
// domain logic of this extension. It lives outside the kernel and only
// depends on the kernel's public contract types (pkg/contract) —
// dependency direction is extension -> kernel, never back.
//
// Contract (same as every registered tool adapter): structured proposal
// in, deterministic validation, idempotent apply keyed by operation ID
// (PathRunID + proposal digest), verify, and a compensation story
// (re-apply the previous file content as a new PathRun; the versioned
// dataset keeps every state). A production adapter would call the
// warehouse API instead of a Git-backed file; the contract is unchanged.
package adapter

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"envkernel.io/kernel/pkg/contract"
)

// TaskQueue is this extension's Temporal task queue. The kernel workflow
// routes only the Tool/Verify steps here; proposal, gate, approval and
// evidence stay on the kernel queue.
const TaskQueue = "env-kernel-tools-dataset"

// Activities implements contract.ToolAdapter and registers under the
// kernel's generic activity names (Apply / Verify) on the extension queue,
// so the kernel workflow needs no domain knowledge to call it.
type Activities struct{}

var _ contract.ToolAdapter = Activities{}

// ValidateDataset is the adapter's deterministic schema check: header,
// parseable numbers, one row per date. It runs before any write, so a
// malformed correction can never land.
func ValidateDataset(content string) error {
	r := csv.NewReader(strings.NewReader(content))
	rows, err := r.ReadAll()
	if err != nil {
		return fmt.Errorf("dataset CSV does not parse: %w", err)
	}
	if len(rows) < 2 {
		return fmt.Errorf("dataset needs a header and at least one row")
	}
	if strings.Join(rows[0], ",") != "date,orders,revenue" {
		return fmt.Errorf("unexpected header %q, want date,orders,revenue", strings.Join(rows[0], ","))
	}
	seen := map[string]bool{}
	for i, row := range rows[1:] {
		if len(row) != 3 {
			return fmt.Errorf("row %d: want 3 fields, got %d", i+2, len(row))
		}
		if seen[row[0]] {
			return fmt.Errorf("row %d: duplicate date %s", i+2, row[0])
		}
		seen[row[0]] = true
		if _, err := strconv.Atoi(row[1]); err != nil {
			return fmt.Errorf("row %d: orders not an integer: %q", i+2, row[1])
		}
		if _, err := strconv.ParseFloat(row[2], 64); err != nil {
			return fmt.Errorf("row %d: revenue not a number: %q", i+2, row[2])
		}
	}
	return nil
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

// Apply is the generic apply activity (registered as contract.ActivityApply).
// Idempotent by operation ID: a retry after commit returns the same revision.
func (Activities) Apply(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
	if p.Target != "data/orders_daily.csv" {
		return contract.ApplyResult{}, fmt.Errorf("dataset adapter only applies data/orders_daily.csv, got %q", p.Target)
	}
	if err := ValidateDataset(p.Content); err != nil {
		return contract.ApplyResult{}, err
	}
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
		return contract.ApplyResult{}, fmt.Errorf("dataset repo not found at %s", targetDir)
	}
	if log, err := git(ctx, targetDir, "log", "--all", "--grep", "envkernel-operation: "+operation, "--format=%H"); err == nil && log != "" {
		return contract.ApplyResult{Revision: strings.Split(log, "\n")[0], Operation: operation, Duplicate: true}, nil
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
	msg := fmt.Sprintf("env-kernel-dataset: correction %s\n\nenvkernel-operation: %s\nproposal-digest: %s\nsummary: %s\n",
		in.PathRunID, operation, p.Digest, p.Summary)
	if _, err := git(ctx, targetDir, "-c", "user.name=env-kernel-dataset-executor",
		"-c", "user.email=executor@envkernel.io", "commit", "-m", msg); err != nil {
		return contract.ApplyResult{}, err
	}
	head, err := git(ctx, targetDir, "rev-parse", "HEAD")
	if err != nil {
		return contract.ApplyResult{}, err
	}
	return contract.ApplyResult{Revision: head, Operation: operation, Duplicate: false}, nil
}

// Verify re-reads the dataset: content matches the proposal, schema is
// valid, and exactly one revision carries the operation ID.
func (Activities) Verify(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
	const checkName = "dataset-schema-and-commit"
	const threshold = "valid CSV schema + exact content + 1 operation commit"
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
	if p.Target != "data/orders_daily.csv" {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("dataset adapter only verifies data/orders_daily.csv, got %q", p.Target),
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
	if err := ValidateDataset(string(data)); err != nil {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("schema validation failed: %v", err),
			Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: "schema-invalid", Threshold: threshold, Passed: false}},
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
	// No-op duplicate apply creates no operation commit (see sre adapter).
	if count != 1 && !(apply.Duplicate && count == 0) {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("operation revision count=%d, want 1", count),
			Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: fmt.Sprintf("valid, commits=%d", count), Threshold: threshold, Passed: false}},
		}, nil
	}
	return contract.VerifyResult{
		OK:     true,
		Detail: fmt.Sprintf("re-read %s: CSV schema valid, content matches proposal, and %d operation commit(s) found (duplicate=%t)", p.Target, count, apply.Duplicate),
		Checks: []contract.VerifyCheck{{Name: checkName, Expression: p.Target, Observed: fmt.Sprintf("valid, commits=%d", count), Threshold: threshold, Passed: true}},
	}, nil
}

// Compensate is not supported by the env-kernel-dataset adapter.
func (Activities) Compensate(_ context.Context, _ contract.Input, _ contract.Proposal, _ contract.ApplyResult, _ contract.VerifyResult) (contract.CompensateResult, error) {
	return contract.CompensateResult{
		OK:     false,
		Detail: "compensation not supported by env-kernel-dataset adapter",
	}, nil
}
