package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// ErrActionBusy indicates another whitelisted action is currently running.
var ErrActionBusy = errors.New("another action is currently running")

// Action name constants (fixed whitelist; no user arguments accepted).
const (
	ActionRerun           = "rerun"
	ActionControllerStop  = "controller-stop"
	ActionControllerStart = "controller-start"
)

// Action state constants exposed in /api/actions/status and /api/pulse.
const (
	StateIdle    = "idle"
	StateRunning = "running"
	StateDone    = "done"
	StateFailed  = "failed"
)

// ActionStatus represents the serialized state of the single-lock write runner.
type ActionStatus struct {
	State      string  `json:"state"`
	Action     *string `json:"action"`
	StartedAt  *string `json:"startedAt"`
	FinishedAt *string `json:"finishedAt"`
	ExitCode   *int    `json:"exitCode"`
	LogTail    string  `json:"logTail"`
}

var (
	ansiEscapeRE = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	bearerLeakRE = regexp.MustCompile(`(?i)(Authorization:\s*Bearer\s+)\S+`)
	jwtLeakRE    = regexp.MustCompile(`eyJhbGci[A-Za-z0-9_-]*\.[A-Za-z0-9_-]*\.[A-Za-z0-9_-]*`)
)

// tailBuffer captures streaming command output while retaining at most maxBytes
// of recent UTF-8-clean, secret-scrubbed log output.
type tailBuffer struct {
	mu       sync.Mutex
	maxBytes int
	buf      []byte
}

func newTailBuffer(maxBytes int) *tailBuffer {
	if maxBytes <= 0 {
		maxBytes = DefaultLogTailBytes
	}
	return &tailBuffer{maxBytes: maxBytes}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.appendLocked(p)
	return len(p), nil
}

func (t *tailBuffer) Printf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	_, _ = t.Write([]byte(msg))
}

func (t *tailBuffer) appendLocked(p []byte) {
	if len(p) == 0 {
		return
	}
	if len(p) >= t.maxBytes {
		t.buf = append(t.buf[:0], p[len(p)-t.maxBytes:]...)
		return
	}
	overflow := len(t.buf) + len(p) - t.maxBytes
	if overflow > 0 {
		copy(t.buf, t.buf[overflow:])
		t.buf = t.buf[:len(t.buf)-overflow]
	}
	t.buf = append(t.buf, p...)
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	raw := append([]byte(nil), t.buf...)
	maxBytes := t.maxBytes
	t.mu.Unlock()

	// Advance past any leading partial UTF-8 continuation bytes caused by ring truncation.
	for len(raw) > 0 && !utf8.Valid(raw) {
		r, size := utf8.DecodeRune(raw)
		if r == utf8.RuneError && size == 1 {
			raw = raw[1:]
			continue
		}
		break
	}

	cleaned := ansiEscapeRE.ReplaceAllString(string(raw), "")
	cleaned = bearerLeakRE.ReplaceAllString(cleaned, "${1}[REDACTED]")
	cleaned = jwtLeakRE.ReplaceAllString(cleaned, "[REDACTED_JWT]")
	if len(cleaned) > maxBytes {
		cleaned = trimUTF8Tail(cleaned, maxBytes)
	}
	return cleaned
}

func trimUTF8Tail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	sub := s[len(s)-maxBytes:]
	for len(sub) > 0 && !utf8.RuneStart(sub[0]) {
		sub = sub[1:]
	}
	return sub
}

// ActionRunner serializes all write actions under a single mutex and streams bounded logs.
type ActionRunner struct {
	cfg Config
	now func() time.Time

	mu      sync.Mutex
	state   string
	action  *string
	started *string
	ended   *string
	code    *int
	logs    *tailBuffer
}

func NewActionRunner(cfg Config, nowFn func() time.Time) *ActionRunner {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &ActionRunner{
		cfg:   cfg,
		now:   nowFn,
		state: StateIdle,
		logs:  newTailBuffer(cfg.LogTailBytes),
	}
}

// Status returns a snapshot of the current write-action state.
func (r *ActionRunner) Status() ActionStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked()
}

func (r *ActionRunner) statusLocked() ActionStatus {
	return ActionStatus{
		State:      r.state,
		Action:     cloneStrPtr(r.action),
		StartedAt:  cloneStrPtr(r.started),
		FinishedAt: cloneStrPtr(r.ended),
		ExitCode:   cloneIntPtr(r.code),
		LogTail:    r.logs.String(),
	}
}

// Trigger starts one of the three whitelisted actions asynchronously if idle,
// or returns ErrActionBusy alongside the active ActionStatus when busy.
func (r *ActionRunner) Trigger(action string) (ActionStatus, error) {
	switch action {
	case ActionRerun, ActionControllerStop, ActionControllerStart:
	default:
		return ActionStatus{}, fmt.Errorf("unsupported action %q", action)
	}

	r.mu.Lock()
	if r.state == StateRunning {
		curr := r.statusLocked()
		r.mu.Unlock()
		return curr, ErrActionBusy
	}

	startedAt := r.now().UTC().Format(time.RFC3339)
	actCopy := action
	logs := newTailBuffer(r.cfg.LogTailBytes)
	r.state = StateRunning
	r.action = &actCopy
	r.started = &startedAt
	r.ended = nil
	r.code = nil
	r.logs = logs
	snap := r.statusLocked()
	r.mu.Unlock()

	go r.execute(action, logs)
	return snap, nil
}

func (r *ActionRunner) execute(action string, logs *tailBuffer) {
	var exitCode int
	var runErr error

	switch action {
	case ActionRerun:
		exitCode, runErr = r.execRerun(logs)
	case ActionControllerStop:
		exitCode, runErr = r.execScaleController(logs, 0)
	case ActionControllerStart:
		exitCode, runErr = r.execScaleController(logs, 1)
	}

	if runErr != nil && exitCode == 0 {
		exitCode = 1
	}
	finishedAt := r.now().UTC().Format(time.RFC3339)
	finalState := StateDone
	if runErr != nil || exitCode != 0 {
		finalState = StateFailed
	}

	r.mu.Lock()
	r.state = finalState
	r.ended = &finishedAt
	r.code = &exitCode
	r.mu.Unlock()
}

func (r *ActionRunner) execScaleController(logs *tailBuffer, replicas int) (int, error) {
	repArg := fmt.Sprintf("--replicas=%d", replicas)
	args := []string{
		"scale",
		"deploy",
		r.cfg.ControllerDeployment,
		"-n",
		r.cfg.ControllerNamespace,
		repArg,
	}
	logs.Printf("$ %s %s\n", filepath.Base(r.cfg.Kubectl), strings.Join(args, " "))
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.ScaleTimeout)
	defer cancel()
	return runFixedCommand(ctx, r.cfg, r.cfg.Kubectl, args, logs)
}

func (r *ActionRunner) execRerun(logs *tailBuffer) (int, error) {
	bundleDir := filepath.Dir(r.cfg.BundlePath)
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		logs.Printf("[error] create bundle directory %s: %v\n", bundleDir, err)
		r.restoreControllerAfterRerun(logs)
		return 1, err
	}

	// Create temporary file in the same directory as BundlePath so os.Rename
	// performs an atomic same-filesystem rename(2) without EXDEV across mounts.
	tmpFile, err := os.CreateTemp(bundleDir, ".evidence-bundle-*.json.tmp")
	if err != nil {
		logs.Printf("[error] create temp bundle file: %v\n", err)
		r.restoreControllerAfterRerun(logs)
		return 1, err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	args := []string{r.cfg.RerunMode, "--bundle-out", tmpPath}
	logs.Printf("$ %s %s\n", r.cfg.RerunScript, strings.Join(args, " "))

	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.RerunTimeout)
	defer cancel()

	code, runErr := runFixedCommand(ctx, r.cfg, r.cfg.RerunScript, args, logs)

	// Unconditionally restore binding-controller replicas=1 before releasing the
	// action lock, regardless of whether run.sh succeeded, failed, or timed out.
	restoreErr := r.restoreControllerAfterRerun(logs)

	if runErr != nil {
		logs.Printf("[error] rerun failed (exit=%d): %v\n", code, runErr)
		return code, runErr
	}

	if err := validateAndPromoteBundle(tmpPath, r.cfg.BundlePath); err != nil {
		logs.Printf("[error] bundle validation/promote failed: %v\n", err)
		return 1, err
	}
	logs.Printf("[ok] atomically promoted new bundle -> %s\n", r.cfg.BundlePath)

	if restoreErr != nil {
		return 1, restoreErr
	}
	return 0, nil
}

func (r *ActionRunner) restoreControllerAfterRerun(logs *tailBuffer) error {
	args := []string{
		"scale",
		"deploy",
		r.cfg.ControllerDeployment,
		"-n",
		r.cfg.ControllerNamespace,
		"--replicas=1",
	}
	logs.Printf("[cleanup] $ %s %s\n", filepath.Base(r.cfg.Kubectl), strings.Join(args, " "))
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.ScaleTimeout)
	defer cancel()
	code, err := runFixedCommand(ctx, r.cfg, r.cfg.Kubectl, args, logs)
	if err != nil {
		logs.Printf("[cleanup] warning: failed to restore controller replicas=1 (exit=%d): %v\n", code, err)
		return fmt.Errorf("restore controller replicas=1: %w", err)
	}
	return nil
}

func validateAndPromoteBundle(tmpPath, destPath string) error {
	raw, err := os.ReadFile(tmpPath)
	if err != nil {
		return fmt.Errorf("read generated bundle: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("generated bundle is empty")
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("generated bundle is not valid JSON: %w", err)
	}
	// Mechanical secret zero-tolerance check aligned with internal/evidencebundle/bundle.go:
	// note that environmentEnvelope.evidenceLocations prose mentions the env name
	// "SYNC_TOKEN", so check actual demo secret values, env assignments, and JWT headers.
	for _, forbidden := range []string{
		"demo-only-hs256-key-do-not-use-in-production",
		"demo-only-sync-token-do-not-use-in-production",
		"OBO_SIGNING_KEY=",
		"SYNC_TOKEN=",
		"eyJhbGci",
	} {
		if bytes.Contains(raw, []byte(forbidden)) {
			return fmt.Errorf("generated bundle contains forbidden secret marker %q", forbidden)
		}
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("chmod temp bundle: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("atomic rename bundle: %w", err)
	}
	return nil
}

func runFixedCommand(ctx context.Context, cfg Config, bin string, args []string, logs *tailBuffer) (int, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = cfg.RootDir
	cmd.Env = commandEnv(cfg)
	cmd.Stdout = logs
	cmd.Stderr = logs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 3 * time.Second

	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		logs.Printf("[timeout] command exceeded deadline\n")
		return -1, fmt.Errorf("command timed out: %w", ctx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), err
	}
	return -1, err
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
