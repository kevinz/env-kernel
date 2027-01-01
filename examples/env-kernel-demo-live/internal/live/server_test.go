package live

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateLoopbackAddr(t *testing.T) {
	t.Parallel()

	valid := []string{
		"127.0.0.1:18087",
		"127.0.0.1:0",
		"127.0.1.1:8080",
		"[::1]:18087",
		"localhost:18087",
		"LOCALHOST:18087",
	}
	for _, addr := range valid {
		if err := ValidateLoopbackAddr(addr); err != nil {
			t.Errorf("ValidateLoopbackAddr(%q) unexpected error: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		":18087",
		"0.0.0.0:18087",
		"[::]:18087",
		"192.168.1.50:18087",
		"100.64.0.12:18087",
		"10.0.0.1:18087",
		"benz-host.ts.net:18087",
		"127.0.0.1",
		"127.0.0.1:99999",
		"127.0.0.1:-1",
	}
	for _, addr := range invalid {
		if err := ValidateLoopbackAddr(addr); err == nil {
			t.Errorf("ValidateLoopbackAddr(%q) expected error, got nil", addr)
		}
	}
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write script %s: %v", path, err)
	}
}

func setupFixtureWorkspace(t *testing.T) (root string, cfg Config) {
	t.Helper()
	root = t.TempDir()
	siteDir := filepath.Join(root, "site")
	evDir := filepath.Join(root, "evidence")
	binDir := filepath.Join(root, "bin")
	for _, d := range []string{siteDir, evDir, binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	if err := os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("<!doctype html><title>demo</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "app.js"), []byte("console.log('ok');"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "style.css"), []byte("body{margin:0}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-web script in site dir must NOT be served by static handler.
	if err := os.WriteFile(filepath.Join(siteDir, "check-fields.py"), []byte("print('secret-script')"), 0o644); err != nil {
		t.Fatal(err)
	}

	sampleBundle := `{
  "schemaVersion": "v1",
  "generatedAt": "2026-12-28T09:22:50Z",
  "commit": "cd59d8c",
  "source": {"mode": "cluster", "clusterName": "env-kernel"},
  "verdict": {
    "passed": true,
    "totalScripts": 4,
    "passedScripts": 4,
    "totalEvents": 17,
    "summary": "4/4 scripts passed (17 causal events, mode=cluster)"
  }
}`
	bundlePath := filepath.Join(evDir, "evidence-bundle.json")
	baselinePath := filepath.Join(evDir, "baseline-bundle.json")
	if err := os.WriteFile(bundlePath, []byte(sampleBundle), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baselinePath, []byte(sampleBundle), 0o644); err != nil {
		t.Fatal(err)
	}

	kubectlPath := filepath.Join(binDir, "kubectl")
	writeExecutable(t, kubectlPath, "#!/usr/bin/env bash\nexit 1\n")
	rerunPath := filepath.Join(binDir, "run.sh")
	writeExecutable(t, rerunPath, "#!/usr/bin/env bash\nexit 0\n")

	cfg = Config{
		Addr:         "127.0.0.1:18087",
		RootDir:      root,
		SiteDir:      siteDir,
		BundlePath:   bundlePath,
		BaselinePath: baselinePath,
		Kubectl:      kubectlPath,
		Kubeconfig:   filepath.Join(root, "kubeconfig"),
		RerunScript:  rerunPath,
		RerunMode:    "--cluster",
		PulseTimeout: 2 * time.Second,
		RerunTimeout: 5 * time.Second,
		ScaleTimeout: 2 * time.Second,
	}
	return root, cfg
}

func TestRoutingWhitelistMethodsStaticAndNoCORS(t *testing.T) {
	t.Parallel()
	root, cfg := setupFixtureWorkspace(t)

	// Create an outside file and symlink inside siteDir to verify symlink escape prevention.
	outsideSecret := filepath.Join(root, "outside.html")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outsideSecret, filepath.Join(cfg.SiteDir, "escape.html"))

	srv, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	cases := []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantSubstr string
	}{
		{"index root", http.MethodGet, "/", http.StatusOK, "<title>demo</title>"},
		{"app.js", http.MethodGet, "/app.js", http.StatusOK, "console.log"},
		{"evidence bundle", http.MethodGet, "/data/evidence-bundle.json", http.StatusOK, `"cd59d8c"`},
		{"non-web file blocked", http.MethodGet, "/check-fields.py", http.StatusNotFound, ""},
		{"traversal raw dotdot", http.MethodGet, "/../outside.html", http.StatusNotFound, ""},
		{"traversal encoded", http.MethodGet, "/%2e%2e/outside.html", http.StatusNotFound, ""},
		{"symlink escape blocked", http.MethodGet, "/escape.html", http.StatusNotFound, ""},
		{"non-whitelisted write action 404", http.MethodPost, "/api/actions/exec", http.StatusNotFound, ""},
		{"non-whitelisted root post 404", http.MethodPost, "/arbitrary", http.StatusNotFound, ""},
		{"GET on rerun 405", http.MethodGet, "/api/actions/rerun", http.StatusMethodNotAllowed, "method not allowed"},
		{"GET on controller-stop 405", http.MethodGet, "/api/actions/controller-stop", http.StatusMethodNotAllowed, "method not allowed"},
		{"PUT on controller-start 405", http.MethodPut, "/api/actions/controller-start", http.StatusMethodNotAllowed, "method not allowed"},
		{"POST on pulse 405", http.MethodPost, "/api/pulse", http.StatusMethodNotAllowed, "method not allowed"},
		{"POST on status 405", http.MethodPost, "/api/actions/status", http.StatusMethodNotAllowed, "method not allowed"},
		{"POST on bundle 405", http.MethodPost, "/data/evidence-bundle.json", http.StatusMethodNotAllowed, "method not allowed"},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, "http://127.0.0.1:18087"+tc.path, nil)
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != tc.wantStatus {
			t.Errorf("%s (%s %s): status=%d, want %d (body=%s)",
				tc.name, tc.method, tc.path, rec.Code, tc.wantStatus, rec.Body.String())
		}
		if cors := rec.Header().Get("Access-Control-Allow-Origin"); cors != "" {
			t.Errorf("%s: unexpected CORS header %q", tc.name, cors)
		}
		if tc.wantSubstr != "" && !strings.Contains(rec.Body.String(), tc.wantSubstr) {
			t.Errorf("%s: body %q missing %q", tc.name, rec.Body.String(), tc.wantSubstr)
		}
	}

	// Verify live disk reload and honest 404 when bundle file is missing.
	updated := strings.ReplaceAll(`{"schemaVersion":"v1","commit":"newbeef"}`, " ", "")
	if err := os.WriteFile(cfg.BundlePath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/data/evidence-bundle.json", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "newbeef") {
		t.Fatalf("expected live disk read of updated bundle, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	if err := os.Remove(cfg.BundlePath); err != nil {
		t.Fatal(err)
	}
	recMissing := httptest.NewRecorder()
	srv.ServeHTTP(recMissing, httptest.NewRequest(http.MethodGet, "/data/evidence-bundle.json", nil))
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when bundle missing, got %d", recMissing.Code)
	}
}

func TestPulseParsingHealthy503AndPartialFailures(t *testing.T) {
	t.Parallel()
	root, cfg := setupFixtureWorkspace(t)
	modeFile := filepath.Join(root, "kubectl-mode")

	// Stub kubectl supporting 3 modes:
	//   - "healthy": 200 readyz, 1/1 controller, active CRs (including 1 terminating filtered out)
	//   - "stale503_klog": real kubectl v1.35.5 -v=8 stderr format on HTTP 503 SnapshotStale + 0/0 controller (omitted readyReplicas)
	//   - "partial_fail": readyz fails (connection refused), toolgrants CRD fails, other CRDs succeed
	stubScript := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
MODE="$(cat %q)"

if [ "$1" = "get" ] && [ "$2" = "--raw" ]; then
  case "$MODE" in
    healthy)
      printf '{"ready":true,"reasonCode":"OK","synced":true,"snapshotAgeSeconds":1.375,"maxSyncStalenessSeconds":10,"lastSequence":21,"lastSyncAt":"2026-12-28T13:00:00Z"}'
      exit 0
      ;;
    stale503_klog)
      cat >&2 <<'EOF'
I1228 23:20:40.191802 1234 round_trippers.go:632] "Response" status="503 Service Unavailable" milliseconds=0
I1228 23:20:40.191920 1234 get.go:174] "Response Body" body="{\"ready\": false, \"reasonCode\": \"SnapshotStale\", \"synced\": true, \"snapshotAgeSeconds\": 14.625, \"maxSyncStalenessSeconds\": 10, \"lastSequence\": 21, \"lastSyncAt\": \"2026-12-28T13:00:00Z\"}"
Error from server (ServiceUnavailable): the server is currently unable to handle the request
EOF
      exit 1
      ;;
    *)
      echo "Unable to connect to the server: dial tcp 127.0.0.1:44225: connect: connection refused" >&2
      exit 1
      ;;
  esac
fi

if [ "$1" = "get" ] && [ "$2" = "deployment" ]; then
  if [ "$MODE" = "partial_fail" ]; then
    echo "Error from server (NotFound): deployments.apps not found" >&2
    exit 1
  fi
  if [ "$MODE" = "stale503_klog" ]; then
    # Note omitted readyReplicas matching real Kubernetes DeploymentStatus omitempty when 0 pods ready.
    printf '{"metadata":{"name":"env-kernel-service-binding-controller","namespace":"envkernel-system"},"spec":{"replicas":0},"status":{}}'
    exit 0
  fi
  printf '{"metadata":{"name":"env-kernel-service-binding-controller","namespace":"envkernel-system"},"spec":{"replicas":1},"status":{"readyReplicas":1}}'
  exit 0
fi

if [ "$1" = "get" ]; then
  RES="$2"
  if [ "$MODE" = "partial_fail" ] && [ "$RES" = "toolgrants.envkernel.io" ]; then
    echo "error: the server doesn't have a resource type \"toolgrants\"" >&2
    exit 1
  fi
  if [ "$RES" = "servicebindings.collab.envkernel.io" ]; then
    printf '{"items":[{"metadata":{"name":"live-sb"}},{"metadata":{"name":"deleting-sb","deletionTimestamp":"2026-12-28T12:00:00Z"}}]}'
    exit 0
  fi
  printf '{"items":[{"metadata":{"name":"obj-1"}},{"metadata":{"name":"obj-2"}}]}'
  exit 0
fi

exit 1
`, modeFile)
	writeExecutable(t, cfg.Kubectl, stubScript)

	srv, err := NewServer(cfg, func() time.Time {
		return time.Date(2026, 12, 28, 15, 30, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatal(err)
	}

	callPulse := func() PulseResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pulse", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("pulse status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out PulseResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode pulse: %v", err)
		}
		return out
	}

	// 1. Healthy mode
	if err := os.WriteFile(modeFile, []byte("healthy"), 0o644); err != nil {
		t.Fatal(err)
	}
	p1 := callPulse()
	if !p1.Live || p1.Ready == nil || !*p1.Ready || p1.Reason == nil || *p1.Reason != "OK" {
		t.Fatalf("healthy pulse ready/reason mismatch: %+v", p1)
	}
	if p1.SnapshotAgeSeconds == nil || *p1.SnapshotAgeSeconds != 1.375 {
		t.Fatalf("healthy snapshotAgeSeconds=%v, want 1.375", p1.SnapshotAgeSeconds)
	}
	if p1.Controller == nil || p1.Controller.Desired != 1 || p1.Controller.Ready != 1 {
		t.Fatalf("healthy controller=%+v, want 1/1", p1.Controller)
	}
	if len(p1.Resources) != 10 {
		t.Fatalf("resources len=%d, want 10", len(p1.Resources))
	}
	if p1.Resources["servicebindings"] == nil || *p1.Resources["servicebindings"] != 1 {
		t.Fatalf("servicebindings count=%v, want 1 (terminating excluded)", p1.Resources["servicebindings"])
	}
	if p1.Resources["agentdefinitions"] == nil || *p1.Resources["agentdefinitions"] != 2 {
		t.Fatalf("agentdefinitions count=%v, want 2", p1.Resources["agentdefinitions"])
	}
	if p1.Bundle == nil || p1.Bundle.PassedScripts == nil || *p1.Bundle.PassedScripts != 4 ||
		p1.Bundle.TotalScripts == nil || *p1.Bundle.TotalScripts != 4 ||
		p1.Bundle.Commit == nil || *p1.Bundle.Commit != "cd59d8c" {
		t.Fatalf("bundle summary mismatch: %+v", p1.Bundle)
	}
	if len(p1.Errors) != 0 {
		t.Fatalf("expected 0 errors in healthy mode, got %v", p1.Errors)
	}

	// 2. HTTP 503 SnapshotStale via real kubectl -v=8 klog stderr format
	if err := os.WriteFile(modeFile, []byte("stale503_klog"), 0o644); err != nil {
		t.Fatal(err)
	}
	p2 := callPulse()
	if p2.Ready == nil || *p2.Ready != false {
		t.Fatalf("503 pulse expected ready=false, got %v (errors=%v)", p2.Ready, p2.Errors)
	}
	if p2.Reason == nil || *p2.Reason != "SnapshotStale" {
		t.Fatalf("503 pulse expected reason=SnapshotStale, got %v", p2.Reason)
	}
	if p2.SnapshotAgeSeconds == nil || *p2.SnapshotAgeSeconds != 14.625 {
		t.Fatalf("503 pulse expected snapshotAgeSeconds=14.625, got %v", p2.SnapshotAgeSeconds)
	}
	if p2.Controller == nil || p2.Controller.Desired != 0 || p2.Controller.Ready != 0 {
		t.Fatalf("503 pulse expected controller 0/0, got %+v", p2.Controller)
	}
	if len(p2.Errors) != 0 {
		t.Fatalf("503 SnapshotStale is a valid Gate response, expected 0 transport errors, got %v", p2.Errors)
	}

	// 3. Partial kubectl failure + missing bundle -> failed fields null + errors[] populated
	if err := os.WriteFile(modeFile, []byte("partial_fail"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(cfg.BundlePath)
	p3 := callPulse()
	if p3.Ready != nil || p3.Reason != nil || p3.SnapshotAgeSeconds != nil {
		t.Fatalf("expected null readyz fields on connection refused, got ready=%v reason=%v age=%v",
			p3.Ready, p3.Reason, p3.SnapshotAgeSeconds)
	}
	if p3.Controller != nil {
		t.Fatalf("expected null controller on NotFound, got %+v", p3.Controller)
	}
	if p3.Bundle != nil {
		t.Fatalf("expected null bundle when file deleted, got %+v", p3.Bundle)
	}
	if p3.Resources["toolgrants"] != nil {
		t.Fatalf("expected null resources.toolgrants on individual failure, got %v", *p3.Resources["toolgrants"])
	}
	if p3.Resources["pathruns"] == nil || *p3.Resources["pathruns"] != 2 {
		t.Fatalf("expected surviving CRD pathruns=2, got %v", p3.Resources["pathruns"])
	}
	if len(p3.Errors) != 4 {
		t.Fatalf("expected 4 errors (bundle, controller, readyz, resources.toolgrants), got %d: %v", len(p3.Errors), p3.Errors)
	}
}

func TestWriteActionSerialization409AtomicPromoteAndCleanup(t *testing.T) {
	t.Parallel()
	root, cfg := setupFixtureWorkspace(t)
	cfg.LogTailBytes = 512

	scaleLog := filepath.Join(root, "scale-calls.log")
	releaseGate := filepath.Join(root, "release-rerun")

	writeExecutable(t, cfg.Kubectl, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> %q
exit 0
`, scaleLog))

	// Slow rerun stub that waits until releaseGate file exists, emits >1KB output
	// with ANSI codes, and writes a fresh valid JSON bundle to --bundle-out.
	writeExecutable(t, cfg.RerunScript, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
OUT=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --cluster|--local) shift ;;
    --bundle-out) OUT="$2"; shift 2 ;;
    *) exit 2 ;;
  esac
done
printf '\033[1m== starting cluster rerun ==\033[0m\n'
python3 -c 'print("log-padding-line-" * 60)'
for _ in $(seq 1 50); do
  [ -f %q ] && break
  sleep 0.05
done
cat > "$OUT" <<'JSON'
{
  "schemaVersion": "v1",
  "generatedAt": "2026-12-28T16:00:00Z",
  "commit": "after777",
  "source": {"mode": "cluster", "clusterName": "env-kernel"},
  "verdict": {"passed": true, "totalScripts": 4, "passedScripts": 4, "totalEvents": 17, "summary": "4/4 passed"}
}
JSON
echo "rerun finished cleanly"
`, releaseGate))

	srv, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Trigger rerun (202 Accepted)
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/api/actions/rerun", nil))
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("first trigger status=%d, want 202 (body=%s)", rec1.Code, rec1.Body.String())
	}

	// 2. Concurrent trigger while running must return 409 Conflict with busy=true.
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/actions/controller-stop", nil))
	if rec2.Code != http.StatusConflict {
		t.Fatalf("concurrent trigger status=%d, want 409 (body=%s)", rec2.Code, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), `"busy":true`) || !strings.Contains(rec2.Body.String(), `"running"`) {
		t.Fatalf("409 response missing busy running status: %s", rec2.Body.String())
	}

	// Release the slow rerun stub and poll /api/actions/status until done.
	if err := os.WriteFile(releaseGate, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}

	var final ActionStatus
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/actions/status", nil))
		if err := json.Unmarshal(rec.Body.Bytes(), &final); err != nil {
			t.Fatal(err)
		}
		if final.State != StateRunning {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	if final.State != StateDone || final.ExitCode == nil || *final.ExitCode != 0 {
		t.Fatalf("expected done exitCode=0, got %+v", final)
	}
	if len(final.LogTail) > cfg.LogTailBytes {
		t.Fatalf("logTail length %d exceeded max %d", len(final.LogTail), cfg.LogTailBytes)
	}
	if strings.Contains(final.LogTail, "\x1b[") {
		t.Fatalf("expected ANSI codes stripped from logTail, got %q", final.LogTail)
	}

	// Verify bundle was atomically replaced on disk.
	bundleRaw, err := os.ReadFile(cfg.BundlePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bundleRaw), `"after777"`) {
		t.Fatalf("bundle was not updated to new content: %s", string(bundleRaw))
	}

	// Verify controller restore (`--replicas=1`) ran after rerun.
	scaleCalls, err := os.ReadFile(scaleLog)
	if err != nil {
		t.Fatalf("read scale log: %v", err)
	}
	if !strings.Contains(string(scaleCalls), "scale deploy env-kernel-service-binding-controller -n envkernel-system --replicas=1") {
		t.Fatalf("expected post-rerun controller restore --replicas=1, got: %s", string(scaleCalls))
	}

	// 3. Also verify failed rerun preserves original bundle AND still restores controller replicas=1.
	_ = os.Remove(scaleLog)
	writeExecutable(t, cfg.RerunScript, "#!/usr/bin/env bash\necho 'boom' >&2\nexit 7\n")
	recFail := httptest.NewRecorder()
	srv.ServeHTTP(recFail, httptest.NewRequest(http.MethodPost, "/api/actions/rerun", nil))
	if recFail.Code != http.StatusAccepted {
		t.Fatalf("failed-rerun trigger status=%d", recFail.Code)
	}
	for time.Now().Before(time.Now().Add(3 * time.Second)) {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/actions/status", nil))
		_ = json.Unmarshal(rec.Body.Bytes(), &final)
		if final.State != StateRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if final.State != StateFailed || final.ExitCode == nil || *final.ExitCode != 7 {
		t.Fatalf("expected failed exitCode=7, got %+v", final)
	}
	bundleAfterFail, _ := io.ReadAll(mustOpen(t, cfg.BundlePath))
	if !strings.Contains(string(bundleAfterFail), `"after777"`) {
		t.Fatalf("failed rerun clobbered existing bundle: %s", string(bundleAfterFail))
	}
	scaleCallsAfterFail, err := os.ReadFile(scaleLog)
	if err != nil || !strings.Contains(string(scaleCallsAfterFail), "--replicas=1") {
		t.Fatalf("expected controller restore --replicas=1 even after failed rerun, got err=%v log=%s", err, string(scaleCallsAfterFail))
	}
}

func TestControllerStopStartAndReadyzEdgeCases(t *testing.T) {
	t.Parallel()
	root, cfg := setupFixtureWorkspace(t)
	scaleLog := filepath.Join(root, "scale.log")
	readyzMode := filepath.Join(root, "readyz-mode")

	writeExecutable(t, cfg.Kubectl, fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
if [ "$1" = "scale" ]; then
  echo "$*" >> %q
  exit 0
fi
if [ "$1" = "get" ] && [ "$2" = "--raw" ]; then
  M="$(cat %q)"
  if [ "$M" = "stdout503" ]; then
    printf '{"ready":false,"reasonCode":"SnapshotStale","snapshotAgeSeconds":11.25}'
    exit 1
  fi
  if [ "$M" = "k8s404" ]; then
    printf '{"kind":"Status","apiVersion":"v1","status":"Failure","message":"services \"risk-service\" not found","reason":"NotFound","code":404}'
    exit 1
  fi
fi
printf '{"items":[]}'
`, scaleLog, readyzMode))

	srv, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Verify stub writing 503 JSON to stdout with exit 1 still parses age & reason.
	if err := os.WriteFile(readyzMode, []byte("stdout503"), 0o644); err != nil {
		t.Fatal(err)
	}
	recP := httptest.NewRecorder()
	srv.ServeHTTP(recP, httptest.NewRequest(http.MethodGet, "/api/pulse", nil))
	var pr PulseResponse
	if err := json.Unmarshal(recP.Body.Bytes(), &pr); err != nil {
		t.Fatal(err)
	}
	if pr.Ready == nil || *pr.Ready != false || pr.Reason == nil || *pr.Reason != "SnapshotStale" || pr.SnapshotAgeSeconds == nil || *pr.SnapshotAgeSeconds != 11.25 {
		t.Fatalf("stdout 503 parse mismatch: %+v", pr)
	}

	// Verify Kubernetes metav1.Status 404 is NOT mistaken for readyz JSON.
	if err := os.WriteFile(readyzMode, []byte("k8s404"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec404 := httptest.NewRecorder()
	srv.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/api/pulse", nil))
	var pr404 PulseResponse
	if err := json.Unmarshal(rec404.Body.Bytes(), &pr404); err != nil {
		t.Fatal(err)
	}
	if pr404.Ready != nil || pr404.SnapshotAgeSeconds != nil || pr404.Reason != nil {
		t.Fatalf("expected null readyz fields on K8s Status 404, got %+v", pr404)
	}

	// Verify controller-stop and controller-start exact fixed argv.
	for _, act := range []struct {
		endpoint string
		wantArg  string
	}{
		{"/api/actions/controller-stop", "scale deploy env-kernel-service-binding-controller -n envkernel-system --replicas=0"},
		{"/api/actions/controller-start", "scale deploy env-kernel-service-binding-controller -n envkernel-system --replicas=1"},
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, act.endpoint, nil))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("POST %s status=%d", act.endpoint, rec.Code)
		}
		for time.Now().Before(time.Now().Add(2 * time.Second)) {
			stRec := httptest.NewRecorder()
			srv.ServeHTTP(stRec, httptest.NewRequest(http.MethodGet, "/api/actions/status", nil))
			var st ActionStatus
			_ = json.Unmarshal(stRec.Body.Bytes(), &st)
			if st.State == StateDone {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	rawScale, err := os.ReadFile(scaleLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--replicas=0", "--replicas=1"} {
		if !strings.Contains(string(rawScale), want) {
			t.Fatalf("scale log %q missing %q", string(rawScale), want)
		}
	}
}

func TestValidateAndPromoteRealStage1Bundle(t *testing.T) {
	t.Parallel()
	realBundle := filepath.Join("..", "..", "..", "env-kernel-service-binding", "evidence", "evidence-bundle.json")
	raw, err := os.ReadFile(realBundle)
	if err != nil {
		t.Fatalf("read real stage1 evidence-bundle.json: %v", err)
	}

	dir := t.TempDir()
	tmpPath := filepath.Join(dir, "tmp-bundle.json")
	destPath := filepath.Join(dir, "evidence-bundle.json")
	if err := os.WriteFile(tmpPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateAndPromoteBundle(tmpPath, destPath); err != nil {
		t.Fatalf("validateAndPromoteBundle rejected real Stage 1 bundle: %v", err)
	}
	bp, err := readBundlePulse(destPath)
	if err != nil {
		t.Fatalf("readBundlePulse on real Stage 1 bundle: %v", err)
	}
	if bp.Passed == nil || !*bp.Passed || bp.PassedScripts == nil || *bp.PassedScripts != 4 || bp.TotalScripts == nil || *bp.TotalScripts != 4 {
		t.Fatalf("unexpected real bundle pulse summary: %+v", bp)
	}

	// Verify a bundle containing a leaked JWT header is rejected.
	leakedTmp := filepath.Join(dir, "leaked.json")
	if err := os.WriteFile(leakedTmp, []byte(`{"schemaVersion":"v1","leaked":"eyJhbGciOiJIUzI1NiJ9.x.y"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateAndPromoteBundle(leakedTmp, destPath); err == nil {
		t.Fatal("expected validateAndPromoteBundle to reject leaked JWT prefix")
	}
}

func TestPulseReadyzRealKubectlV135MultilineBodyStderr(t *testing.T) {
	t.Parallel()
	_, cfg := setupFixtureWorkspace(t)

	// Verbatim kubectl v1.35.5 `-v=8` stderr sample captured on the live cluster
	// when binding-controller is stopped >10s (HTTP 503 SnapshotStale, empty stdout, exit 1).
	// Note that `err=<...>` embeds a truncated/single-quoted copy of the JSON;
	// fetchReadyz must prioritize `"Response Body" body=<...>` and not mis-grab `err=<...>`.
	stubScript := `#!/usr/bin/env bash
set -euo pipefail
if [ "$1" = "get" ] && [ "$2" = "--raw" ]; then
  cat >&2 <<'EOF'
I1228 23:45:33.092519 2978311 get.go:174] "Response Body" body=<
	{"lastSequence":10915,"lastSyncAt":"2026-12-28T15:44:55.459316342Z","maxSyncStalenessSeconds":10,"ready":false,"reasonCode":"SnapshotStale","snapshotAgeSeconds":37.632729819,"synced":true}
 >
I1228 23:45:33.092544 2978311 request.go:1500] "Body was not decodable (unable to check for Status)" err=<
	Object 'Kind' is missing in '{"lastSequence":10915,...}'
 >
EOF
  exit 1
fi
if [ "$1" = "get" ] && [ "$2" = "deployment" ]; then
  printf '{"metadata":{"name":"env-kernel-service-binding-controller","namespace":"envkernel-system"},"spec":{"replicas":0},"status":{}}'
  exit 0
fi
printf '{"items":[]}'
`
	writeExecutable(t, cfg.Kubectl, stubScript)

	srv, err := NewServer(cfg, func() time.Time {
		return time.Date(2026, 12, 28, 15, 45, 33, 0, time.UTC)
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pulse", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/pulse status=%d body=%s", rec.Code, rec.Body.String())
	}

	var got PulseResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode /api/pulse JSON: %v", err)
	}

	for _, e := range got.Errors {
		if strings.Contains(e, "readyz") {
			t.Fatalf("expected errors not to contain readyz failure, got errors=%v", got.Errors)
		}
	}
	if len(got.Errors) != 0 {
		t.Fatalf("expected 0 errors, got %v", got.Errors)
	}
	if got.Ready == nil || *got.Ready != false {
		t.Fatalf("ready=%v, want false", got.Ready)
	}
	if got.Reason == nil || *got.Reason != "SnapshotStale" {
		t.Fatalf("reason=%v, want SnapshotStale", got.Reason)
	}
	if got.SnapshotAgeSeconds == nil || math.Abs(*got.SnapshotAgeSeconds-37.632729819) > 1e-6 || math.Abs(*got.SnapshotAgeSeconds-37.63) > 0.01 {
		t.Fatalf("snapshotAgeSeconds=%v, want ≈37.63 (37.632729819)", got.SnapshotAgeSeconds)
	}
	if got.MaxSyncStalenessSeconds == nil || *got.MaxSyncStalenessSeconds != 10 {
		t.Fatalf("maxSyncStalenessSeconds=%v, want 10", got.MaxSyncStalenessSeconds)
	}
	if got.LastSequence == nil || *got.LastSequence != 10915 {
		t.Fatalf("lastSequence=%v, want 10915", got.LastSequence)
	}
	if got.LastSyncAt == nil || *got.LastSyncAt != "2026-12-28T15:44:55.459316342Z" {
		t.Fatalf("lastSyncAt=%v, want 2026-12-28T15:44:55.459316342Z", got.LastSyncAt)
	}

	// Also verify priority directly: when both `"Response Body" body=<...>` and
	// `err=<...>` contain decodable JSON, `"Response Body"` strictly wins, and
	// trailing `Error from server (ServiceUnavailable): ...` does not interfere.
	withDecoyErrAndTail := strings.Join([]string{
		`I1228 23:45:33.092519 2978311 get.go:174] "Response Body" body=<`,
		"\t" + `{"ready":false,"reasonCode":"SnapshotStale","snapshotAgeSeconds":37.632729819}`,
		` >`,
		`I1228 23:45:33.092544 2978311 request.go:1500] "Body was not decodable (unable to check for Status)" err=<`,
		"\t" + `Object 'Kind' is missing in '{"ready":true,"reasonCode":"DECOY","snapshotAgeSeconds":999.9}'`,
		` >`,
		`Error from server (ServiceUnavailable): the server is currently unable to handle the request (get services risk-service:8080)`,
	}, "\n")
	rz, ok := extractReadyzFromStderr([]byte(withDecoyErrAndTail))
	if !ok || rz.Ready == nil || *rz.Ready != false || rz.Reason == nil || *rz.Reason != "SnapshotStale" || rz.SnapshotAgeSeconds == nil || math.Abs(*rz.SnapshotAgeSeconds-37.632729819) > 1e-9 {
		t.Fatalf("expected Response Body block to take priority over err=<...> decoy, got ok=%v rz=%+v", ok, rz)
	}

	// And verify multi-line pretty-printed JSON inside `body=<\n\t...\n >` also decodes cleanly.
	prettyMultiline := strings.Join([]string{
		`I1228 23:45:33.092519 2978311 get.go:174] "Response Body" body=<`,
		"\t{",
		"\t  \"ready\": false,",
		"\t  \"reasonCode\": \"SnapshotStale\",",
		"\t  \"snapshotAgeSeconds\": 42.5",
		"\t}",
		` >`,
	}, "\n")
	rzPretty, okPretty := extractReadyzFromStderr([]byte(prettyMultiline))
	if !okPretty || rzPretty.Ready == nil || *rzPretty.Ready != false || rzPretty.SnapshotAgeSeconds == nil || *rzPretty.SnapshotAgeSeconds != 42.5 {
		t.Fatalf("pretty multiline body=<...> decode mismatch: ok=%v rz=%+v", okPretty, rzPretty)
	}
}

func mustOpen(t *testing.T, p string) *os.File {
	t.Helper()
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}
