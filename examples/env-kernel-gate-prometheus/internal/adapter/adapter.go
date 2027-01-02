// Package adapter implements the out-of-kernel config-rollback Tool Adapter
// with deterministic Prometheus metric verification and Git-revert compensation.
// It depends only on pkg/contract (unidirectional dependency: extension -> kernel).
package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"envkernel.io/kernel/pkg/contract"
)

const (
	// TaskQueue is the Temporal task queue polled by gate-prometheus-worker.
	TaskQueue = "env-kernel-tools-gate-prometheus"

	// DefaultTool is the default tool label recorded in Git commits.
	DefaultTool = "git-config-rollback-metrics"
)

var rangeWindowRe = regexp.MustCompile(`\[([0-9]+[smhdwy])\]`)

// Activities implements contract.ToolAdapter with Prometheus instant-query
// verification and idempotent git-revert compensation.
type Activities struct {
	HTTPClient *http.Client
}

var _ contract.ToolAdapter = Activities{}

func (a Activities) httpClient() *http.Client {
	if a.HTTPClient != nil {
		return a.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Second}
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

// Apply writes p.Content to p.Target inside ToolConfig["targetDir"] and commits it.
// Idempotent by operation ID (PathRunID + proposal digest).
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
	existing, err := git(ctx, targetDir, "log", "--all", "--grep", "envkernel-operation: "+operation, "--format=%H")
	if err == nil && existing != "" {
		rev := strings.Split(existing, "\n")[0]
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

type metricConfig struct {
	metricsURL     string
	query          string
	threshold      float64
	thresholdRaw   string
	comparator     string
	timeout        time.Duration
	timeoutRaw     string
	pollInterval   time.Duration
	thresholdLabel string
}

func parseMetricConfig(cfg map[string]string) (metricConfig, error) {
	mc := metricConfig{
		metricsURL:   strings.TrimRight(strings.TrimSpace(cfg["metrics.url"]), "/"),
		query:        strings.TrimSpace(cfg["verify.query"]),
		thresholdRaw: strings.TrimSpace(cfg["verify.threshold"]),
		comparator:   strings.TrimSpace(cfg["verify.comparator"]),
		timeoutRaw:   strings.TrimSpace(cfg["verify.timeoutSeconds"]),
	}
	pollRaw := strings.TrimSpace(cfg["verify.pollSeconds"])
	if mc.metricsURL == "" {
		return mc, fmt.Errorf("missing ToolConfig key metrics.url")
	}
	if mc.query == "" {
		return mc, fmt.Errorf("missing ToolConfig key verify.query")
	}
	if mc.thresholdRaw == "" {
		return mc, fmt.Errorf("missing ToolConfig key verify.threshold")
	}
	th, err := strconv.ParseFloat(mc.thresholdRaw, 64)
	if err != nil || math.IsNaN(th) || math.IsInf(th, 0) {
		return mc, fmt.Errorf("invalid ToolConfig verify.threshold %q", mc.thresholdRaw)
	}
	mc.threshold = th
	switch mc.comparator {
	case "<=", "<", ">=", ">":
	default:
		return mc, fmt.Errorf("invalid ToolConfig verify.comparator %q (want <=, <, >=, or >)", mc.comparator)
	}
	if mc.timeoutRaw == "" {
		return mc, fmt.Errorf("missing ToolConfig key verify.timeoutSeconds")
	}
	timeoutSec, err := strconv.ParseFloat(mc.timeoutRaw, 64)
	if err != nil || math.IsNaN(timeoutSec) || math.IsInf(timeoutSec, 0) || timeoutSec <= 0 {
		return mc, fmt.Errorf("invalid ToolConfig verify.timeoutSeconds %q", mc.timeoutRaw)
	}
	mc.timeout = time.Duration(timeoutSec * float64(time.Second))
	if pollRaw == "" {
		return mc, fmt.Errorf("missing ToolConfig key verify.pollSeconds")
	}
	pollSec, err := strconv.ParseFloat(pollRaw, 64)
	if err != nil || math.IsNaN(pollSec) || math.IsInf(pollSec, 0) || pollSec <= 0 {
		return mc, fmt.Errorf("invalid ToolConfig verify.pollSeconds %q", pollRaw)
	}
	mc.pollInterval = time.Duration(pollSec * float64(time.Second))

	if m := rangeWindowRe.FindStringSubmatch(mc.query); len(m) == 2 {
		mc.thresholdLabel = fmt.Sprintf("%s %s (window %s, timeout %ss)", mc.comparator, mc.thresholdRaw, m[1], mc.timeoutRaw)
	} else {
		mc.thresholdLabel = fmt.Sprintf("%s %s (timeout %ss)", mc.comparator, mc.thresholdRaw, mc.timeoutRaw)
	}
	return mc, nil
}

func compare(observed float64, comparator string, threshold float64) bool {
	switch comparator {
	case "<=":
		return observed <= threshold
	case "<":
		return observed < threshold
	case ">=":
		return observed >= threshold
	case ">":
		return observed > threshold
	default:
		return false
	}
}

func formatFloat(v float64) string {
	rounded := math.Round(v*10000) / 10000
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

type promResponse struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	Data   struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

type promVectorSample struct {
	Value [2]any `json:"value"`
}

func parseSampleValue(raw any) (float64, error) {
	s, ok := raw.(string)
	if !ok {
		return 0, fmt.Errorf("sample value is not a string: %T", raw)
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("sample value %q is not a finite float", s)
	}
	return v, nil
}

func (a Activities) queryPrometheus(ctx context.Context, metricsURL, query string) (float64, bool, error) {
	u := metricsURL + "/api/v1/query?query=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, false, err
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, false, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, false, fmt.Errorf("prometheus HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var pr promResponse
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, false, fmt.Errorf("decode prometheus response: %w", err)
	}
	if pr.Status != "success" {
		return 0, false, fmt.Errorf("prometheus status=%s error=%s", pr.Status, pr.Error)
	}
	switch pr.Data.ResultType {
	case "vector":
		var samples []promVectorSample
		if err := json.Unmarshal(pr.Data.Result, &samples); err != nil {
			return 0, false, fmt.Errorf("decode vector result: %w", err)
		}
		if len(samples) == 0 {
			return 0, false, nil
		}
		v, err := parseSampleValue(samples[0].Value[1])
		if err != nil {
			return 0, false, err
		}
		return v, true, nil
	case "scalar":
		var scalar [2]any
		if err := json.Unmarshal(pr.Data.Result, &scalar); err != nil {
			return 0, false, fmt.Errorf("decode scalar result: %w", err)
		}
		v, err := parseSampleValue(scalar[1])
		if err != nil {
			return 0, false, err
		}
		return v, true, nil
	default:
		return 0, false, fmt.Errorf("unsupported prometheus resultType %q", pr.Data.ResultType)
	}
}

// Verify checks the target file and unique operation commit, then polls
// Prometheus using ONLY in.ToolConfig (never in.Params) until the threshold
// passes or verify.timeoutSeconds elapses. Deterministic verification failures
// (including missing/invalid config, no-data, query errors, and unmet
// thresholds) return (VerifyResult{OK: false, ...}, nil) so Temporal does not
// retry and multiply the polling window.
func (a Activities) Verify(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
	const fileCheckName = "target-file-and-commit"
	const fileThreshold = "exact content + 1 operation commit"
	targetDir := in.ToolConfig["targetDir"]
	if targetDir == "" {
		return contract.VerifyResult{
			OK:     false,
			Detail: "toolConfig.targetDir is required",
			Checks: []contract.VerifyCheck{{Name: fileCheckName, Expression: p.Target, Observed: "missing-targetDir", Threshold: fileThreshold, Passed: false}},
		}, nil
	}
	target, _, err := resolveTargetWithinRoot(targetDir, p.Target)
	if err != nil {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("invalid target %q: %v", p.Target, err),
			Checks: []contract.VerifyCheck{{Name: fileCheckName, Expression: p.Target, Observed: "invalid-target", Threshold: fileThreshold, Passed: false}},
		}, nil
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("read %s failed: %v", p.Target, err),
			Checks: []contract.VerifyCheck{{Name: fileCheckName, Expression: p.Target, Observed: "read-error", Threshold: fileThreshold, Passed: false}},
		}, nil
	}
	if string(data) != p.Content {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("%s content mismatch", p.Target),
			Checks: []contract.VerifyCheck{{Name: fileCheckName, Expression: p.Target, Observed: "content-mismatch", Threshold: fileThreshold, Passed: false}},
		}, nil
	}
	logOut, err := git(ctx, targetDir, "log", "--all", "--grep", "envkernel-operation: "+apply.Operation, "--format=%H")
	if err != nil {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("git log failed: %v", err),
			Checks: []contract.VerifyCheck{{Name: fileCheckName, Expression: p.Target, Observed: "git-error", Threshold: fileThreshold, Passed: false}},
		}, nil
	}
	count := 0
	if logOut != "" {
		count = len(strings.Split(logOut, "\n"))
	}
	// No-op duplicate apply creates no operation commit (see sre adapter).
	if count != 1 && !(apply.Duplicate && count == 0) {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("operation revision count=%d, want 1", count),
			Checks: []contract.VerifyCheck{{Name: fileCheckName, Expression: p.Target, Observed: fmt.Sprintf("matched, commits=%d", count), Threshold: fileThreshold, Passed: false}},
		}, nil
	}
	fileCheck := contract.VerifyCheck{
		Name:       fileCheckName,
		Expression: p.Target,
		Observed:   fmt.Sprintf("matched, commits=%d", count),
		Threshold:  fileThreshold,
		Passed:     true,
	}

	// Trusted metric configuration comes exclusively from ToolAdapter.spec.config.
	mc, err := parseMetricConfig(in.ToolConfig)
	if err != nil {
		return contract.VerifyResult{
			OK:     false,
			Detail: fmt.Sprintf("invalid ToolConfig: %v", err),
			Checks: []contract.VerifyCheck{
				fileCheck,
				{
					Name:       "slo-threshold",
					Expression: strings.TrimSpace(in.ToolConfig["verify.query"]),
					Observed:   "config-error",
					Threshold:  strings.TrimSpace(in.ToolConfig["verify.comparator"] + " " + in.ToolConfig["verify.threshold"]),
					Passed:     false,
				},
			},
		}, nil
	}

	deadline := time.Now().Add(mc.timeout)
	attempts := 0
	lastObserved := "no-data"
	var lastErr error
	for {
		attempts++
		val, hasData, qErr := a.queryPrometheus(ctx, mc.metricsURL, mc.query)
		if qErr != nil {
			lastErr = qErr
			lastObserved = "query-error"
		} else if !hasData {
			lastErr = nil
			lastObserved = "no-data"
		} else {
			lastErr = nil
			lastObserved = formatFloat(val)
			if compare(val, mc.comparator, mc.threshold) {
				sloCheck := contract.VerifyCheck{
					Name:       "slo-threshold",
					Expression: mc.query,
					Observed:   lastObserved,
					Threshold:  mc.thresholdLabel,
					Passed:     true,
				}
				return contract.VerifyResult{
					OK:     true,
					Detail: fmt.Sprintf("verified %s and metric check passed after %d attempt(s) (observed=%s, threshold=%s)", p.Target, attempts, lastObserved, mc.thresholdLabel),
					Checks: []contract.VerifyCheck{fileCheck, sloCheck},
				}, nil
			}
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := mc.pollInterval
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			sloCheck := contract.VerifyCheck{
				Name:       "slo-threshold",
				Expression: mc.query,
				Observed:   lastObserved,
				Threshold:  mc.thresholdLabel,
				Passed:     false,
			}
			return contract.VerifyResult{
				OK:     false,
				Detail: fmt.Sprintf("verification cancelled after %d attempt(s) (lastObserved=%s, err=%v)", attempts, lastObserved, ctx.Err()),
				Checks: []contract.VerifyCheck{fileCheck, sloCheck},
			}, nil
		case <-timer.C:
		}
	}

	sloCheck := contract.VerifyCheck{
		Name:       "slo-threshold",
		Expression: mc.query,
		Observed:   lastObserved,
		Threshold:  mc.thresholdLabel,
		Passed:     false,
	}
	detail := fmt.Sprintf("metric threshold unmet after %d attempt(s) (observed=%s, threshold=%s)", attempts, lastObserved, mc.thresholdLabel)
	if lastErr != nil {
		detail = fmt.Sprintf("metric query failed after %d attempt(s) (observed=%s, threshold=%s, lastErr=%v)", attempts, lastObserved, mc.thresholdLabel, lastErr)
	}
	return contract.VerifyResult{
		OK:     false,
		Detail: detail,
		Checks: []contract.VerifyCheck{fileCheck, sloCheck},
	}, nil
}

// Compensate reverts the Apply commit and commits the revert with an
// idempotent envkernel-compensate marker.
func (Activities) Compensate(ctx context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult, verify contract.VerifyResult) (contract.CompensateResult, error) {
	targetDir := in.ToolConfig["targetDir"]
	if targetDir == "" {
		return contract.CompensateResult{OK: false, Detail: "toolConfig.targetDir is required"}, nil
	}
	if apply.Revision == "" {
		return contract.CompensateResult{OK: false, Detail: "apply.Revision is required for revert"}, nil
	}
	operation := in.PathRunID + ":" + p.Digest
	existing, err := git(ctx, targetDir, "log", "--all", "--grep", "envkernel-compensate: "+operation, "--format=%H")
	if err == nil && existing != "" {
		rev := strings.Split(existing, "\n")[0]
		return contract.CompensateResult{
			OK:        true,
			Revision:  rev,
			Duplicate: true,
			Detail:    fmt.Sprintf("already compensated apply revision %s", apply.Revision),
		}, nil
	}
	if _, err := git(ctx, targetDir, "revert", "--no-commit", apply.Revision); err != nil {
		_, _ = git(ctx, targetDir, "revert", "--abort")
		return contract.CompensateResult{
			OK:     false,
			Detail: fmt.Sprintf("revert apply revision %s failed: %v", apply.Revision, err),
		}, nil
	}
	msg := fmt.Sprintf("envkernel-compensate: %s\n\nreverted-revision: %s\nverify-detail: %s\n", operation, apply.Revision, verify.Detail)
	if _, err := git(ctx, targetDir, "-c", "user.name=envkernel-executor", "-c", "user.email=executor@envkernel.io", "commit", "-m", msg); err != nil {
		return contract.CompensateResult{
			OK:     false,
			Detail: fmt.Sprintf("commit revert for apply revision %s failed: %v", apply.Revision, err),
		}, nil
	}
	head, err := git(ctx, targetDir, "rev-parse", "HEAD")
	if err != nil {
		return contract.CompensateResult{
			OK:     false,
			Detail: fmt.Sprintf("read revert revision failed: %v", err),
		}, nil
	}
	return contract.CompensateResult{
		OK:        true,
		Revision:  head,
		Duplicate: false,
		Detail:    fmt.Sprintf("reverted apply revision %s", apply.Revision),
	}, nil
}
