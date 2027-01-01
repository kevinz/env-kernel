package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"envkernel.io/kernel/pkg/contract"
)

const (
	badConfig  = "timeout_ms: 30000\nretries: 10\nfeature_flag: experimental\n"
	goodConfig = "timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(repo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "config/payment.yaml"), []byte(badConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("-c", "user.name=demo", "-c", "user.email=demo@envkernel.io", "commit", "-m", "bad config")
	return repo
}

func newVectorServer(t *testing.T, fn func(call int32) []map[string]any) *httptest.Server {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "vector",
				"result":     fn(n),
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testProposal() contract.Proposal {
	return contract.Proposal{
		Complete: true,
		Files:    []string{"config/payment.yaml"},
		Target:   "config/payment.yaml",
		Content:  goodConfig,
		Summary:  "rollback payment config",
		Digest:   "sha256:test",
	}
}

func TestVerifyPassesAfterPollingVector(t *testing.T) {
	repo := initTestRepo(t)
	srv := newVectorServer(t, func(call int32) []map[string]any {
		val := "0.20"
		if call >= 2 {
			val = "0.01"
		}
		return []map[string]any{{"metric": map[string]string{}, "value": []any{1700000000.0, val}}}
	})

	in := contract.Input{
		PathRunID: "test-pass",
		ToolConfig: map[string]string{
			"targetDir":             repo,
			"metrics.url":           srv.URL,
			"verify.query":          `avg_over_time(payment_error_rate{job="payment-demo"}[10s])`,
			"verify.threshold":      "0.05",
			"verify.comparator":     "<=",
			"verify.timeoutSeconds": "1",
			"verify.pollSeconds":    "0.05",
		},
	}
	p := testProposal()
	act := Activities{}
	apply, err := act.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}
	res, err := act.Verify(context.Background(), in, p, apply)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.OK {
		t.Fatalf("expected Verify OK, got %+v", res)
	}
	if len(res.Checks) != 2 || !res.Checks[1].Passed || res.Checks[1].Observed != "0.01" {
		t.Fatalf("unexpected checks: %+v", res.Checks)
	}
	if !strings.Contains(res.Detail, "2 attempt") {
		t.Fatalf("expected attempt count in detail, got %q", res.Detail)
	}
}

func TestVerifyFailsOnThresholdAndNoDataWithoutError(t *testing.T) {
	repo := initTestRepo(t)
	p := testProposal()
	act := Activities{}
	in := contract.Input{
		PathRunID:  "test-fail",
		ToolConfig: map[string]string{"targetDir": repo},
	}
	apply, err := act.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: value exceeds threshold.
	srvHigh := newVectorServer(t, func(int32) []map[string]any {
		return []map[string]any{{"metric": map[string]string{}, "value": []any{1700000000.0, "0.20"}}}
	})
	in.ToolConfig = map[string]string{
		"targetDir":             repo,
		"metrics.url":           srvHigh.URL,
		"verify.query":          `avg_over_time(payment_error_rate{job="payment-demo"}[10s])`,
		"verify.threshold":      "0.05",
		"verify.comparator":     "<=",
		"verify.timeoutSeconds": "0.15",
		"verify.pollSeconds":    "0.05",
	}
	res, err := act.Verify(context.Background(), in, p, apply)
	if err != nil {
		t.Fatalf("verify threshold failure must return nil error, got %v", err)
	}
	if res.OK || len(res.Checks) != 2 || res.Checks[1].Passed || res.Checks[1].Observed != "0.2" {
		t.Fatalf("unexpected threshold fail result: %+v", res)
	}

	// Case 2: empty vector (no-data).
	srvEmpty := newVectorServer(t, func(int32) []map[string]any {
		return []map[string]any{}
	})
	in.ToolConfig["metrics.url"] = srvEmpty.URL
	resEmpty, err := act.Verify(context.Background(), in, p, apply)
	if err != nil {
		t.Fatalf("verify no-data must return nil error, got %v", err)
	}
	if resEmpty.OK || resEmpty.Checks[1].Passed || resEmpty.Checks[1].Observed != "no-data" {
		t.Fatalf("unexpected no-data result: %+v", resEmpty)
	}

	// Case 3: scalar response passing.
	srvScalar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "scalar", "result": []any{1700000000.0, "0.02"}},
		})
	}))
	t.Cleanup(srvScalar.Close)
	in.ToolConfig["metrics.url"] = srvScalar.URL
	resScalar, err := act.Verify(context.Background(), in, p, apply)
	if err != nil || !resScalar.OK || resScalar.Checks[1].Observed != "0.02" {
		t.Fatalf("unexpected scalar result: res=%+v err=%v", resScalar, err)
	}

	// Case 4: missing/invalid metric config returns OK=false, nil error.
	in.ToolConfig = map[string]string{"targetDir": repo}
	resCfg, err := act.Verify(context.Background(), in, p, apply)
	if err != nil || resCfg.OK || !strings.Contains(resCfg.Detail, "invalid ToolConfig") {
		t.Fatalf("unexpected invalid config result: res=%+v err=%v", resCfg, err)
	}
}

func TestVerifyIgnoresParamsOverrideAttempts(t *testing.T) {
	repo := initTestRepo(t)
	srv := newVectorServer(t, func(int32) []map[string]any {
		return []map[string]any{{"metric": map[string]string{}, "value": []any{1700000000.0, "0.20"}}}
	})

	in := contract.Input{
		PathRunID: "test-override",
		Params: map[string]string{
			"targetDir":             "/attacker/dir",
			"verify.threshold":      "999",
			"verifyThreshold":       "999",
			"verify.comparator":     ">=",
			"metrics.url":           "http://127.0.0.1:1",
			"verify.timeoutSeconds": "999",
		},
		ToolConfig: map[string]string{
			"targetDir":             repo,
			"metrics.url":           srv.URL,
			"verify.query":          `avg_over_time(payment_error_rate{job="payment-demo"}[10s])`,
			"verify.threshold":      "0.05",
			"verify.comparator":     "<=",
			"verify.timeoutSeconds": "0.15",
			"verify.pollSeconds":    "0.05",
		},
	}
	p := testProposal()
	act := Activities{}
	apply, err := act.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}
	res, err := act.Verify(context.Background(), in, p, apply)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OK {
		t.Fatalf("submitter Params override must be ignored; got OK=true: %+v", res)
	}
	if !strings.Contains(res.Checks[1].Threshold, "<= 0.05") {
		t.Fatalf("expected ToolConfig threshold in check, got %q", res.Checks[1].Threshold)
	}
}

func TestCompensateRevertsAndIsIdempotent(t *testing.T) {
	repo := initTestRepo(t)
	in := contract.Input{
		PathRunID:  "test-comp",
		ToolConfig: map[string]string{"targetDir": repo},
	}
	p := testProposal()
	act := Activities{}
	apply, err := act.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}
	verify := contract.VerifyResult{OK: false, Detail: "metric threshold unmet"}
	comp1, err := act.Compensate(context.Background(), in, p, apply, verify)
	if err != nil {
		t.Fatal(err)
	}
	if !comp1.OK || comp1.Duplicate || comp1.Revision == "" {
		t.Fatalf("unexpected first compensate result: %+v", comp1)
	}
	got, err := os.ReadFile(filepath.Join(repo, "config/payment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != badConfig {
		t.Fatalf("expected reverted bad config, got %q", string(got))
	}
	logOut, err := git(context.Background(), repo, "log", "-1", "--format=%B")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logOut, "envkernel-compensate: test-comp:sha256:test") {
		t.Fatalf("missing compensate marker in commit message:\n%s", logOut)
	}

	comp2, err := act.Compensate(context.Background(), in, p, apply, verify)
	if err != nil {
		t.Fatal(err)
	}
	if !comp2.OK || !comp2.Duplicate || comp2.Revision != comp1.Revision {
		t.Fatalf("expected idempotent duplicate compensate: first=%+v second=%+v", comp1, comp2)
	}
}

func TestApplyAndVerifyRejectOutOfRootAndGitTargets(t *testing.T) {
	repo := initTestRepo(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "escape.yaml"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape-link")); err != nil {
		t.Fatal(err)
	}
	in := contract.Input{
		PathRunID:  "test-bounds",
		ToolConfig: map[string]string{"targetDir": repo},
	}
	act := Activities{}
	badTargets := []string{
		"",
		".",
		"./",
		"../escape.yaml",
		"config/../../escape.yaml",
		filepath.Join(outside, "escape.yaml"),
		".git/config",
		".git/hooks/post-commit",
		".GIT/config",
		"sub/.git/config",
		`config\payment.yaml`,
		"escape-link/escape.yaml",
	}
	for _, target := range badTargets {
		p := contract.Proposal{Complete: true, Files: []string{target}, Target: target, Content: goodConfig, Digest: "sha256:bad"}
		if _, err := act.Apply(context.Background(), in, p); err == nil {
			t.Fatalf("Apply must reject target %q", target)
		}
		vres, verr := act.Verify(context.Background(), in, p, contract.ApplyResult{Operation: "op"})
		if verr != nil {
			t.Fatalf("Verify returned unexpected error for %q: %v", target, verr)
		}
		if vres.OK {
			t.Fatalf("Verify must return OK=false for target %q, got %+v", target, vres)
		}
	}
}
