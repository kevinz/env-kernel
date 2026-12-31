package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// trackedCRD describes one CRD counted in /api/pulse.resources.
// Scope matches the Stage 3 brief cluster inventory:
//   - 9 frozen kernel CRDs (.envkernel.io)
//   - 2 cross-project binding CRDs (.collab.envkernel.io): servicebindings, servicebindingapprovals
type trackedCRD struct {
	Key  string
	FQDN string
}

var trackedCRDs = []trackedCRD{
	{Key: "agentdefinitions", FQDN: "agentdefinitions.envkernel.io"},
	{Key: "approvals", FQDN: "approvals.envkernel.io"},
	{Key: "evidencebundles", FQDN: "evidencebundles.envkernel.io"},
	{Key: "goldenpaths", FQDN: "goldenpaths.envkernel.io"},
	{Key: "pathruns", FQDN: "pathruns.envkernel.io"},
	{Key: "resourcebindings", FQDN: "resourcebindings.envkernel.io"},
	{Key: "tooladapters", FQDN: "tooladapters.envkernel.io"},
	{Key: "toolgrants", FQDN: "toolgrants.envkernel.io"},
	{Key: "triggers", FQDN: "triggers.envkernel.io"},
	{Key: "servicebindings", FQDN: "servicebindings.collab.envkernel.io"},
	{Key: "servicebindingapprovals", FQDN: "servicebindingapprovals.collab.envkernel.io"},
}

// ControllerPulse reports desired vs ready replicas for binding-controller.
type ControllerPulse struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Desired   int    `json:"desired"`
	Ready     int    `json:"ready"`
}

// BundlePulse summarizes the current on-disk evidence-bundle.json.
type BundlePulse struct {
	Passed        *bool   `json:"passed"`
	PassedScripts *int    `json:"passedScripts"`
	TotalScripts  *int    `json:"totalScripts"`
	TotalEvents   *int    `json:"totalEvents"`
	Summary       *string `json:"summary"`
	GeneratedAt   *string `json:"generatedAt"`
	Commit        *string `json:"commit"`
	Mode          *string `json:"mode"`
	ClusterName   *string `json:"clusterName"`
}

// PulseResponse is the JSON payload returned by GET /api/pulse.
// Any unavailable datum is set to null and accompanied by an entry in Errors.
type PulseResponse struct {
	Live                    bool             `json:"live"`
	CheckedAt               string           `json:"checkedAt"`
	Ready                   *bool            `json:"ready"`
	Reason                  *string          `json:"reason"`
	SnapshotAgeSeconds      *float64         `json:"snapshotAgeSeconds"`
	MaxSyncStalenessSeconds *float64         `json:"maxSyncStalenessSeconds"`
	LastSyncAt              *string          `json:"lastSyncAt"`
	LastSequence            *int64           `json:"lastSequence"`
	Controller              *ControllerPulse `json:"controller"`
	Resources               map[string]*int  `json:"resources"`
	Bundle                  *BundlePulse     `json:"bundle"`
	Action                  ActionStatus     `json:"action"`
	Errors                  []string         `json:"errors"`
}

// PulseCollector gathers cluster and bundle telemetry with bounded per-call timeouts
// and coalesces concurrent in-flight polls so multiple tabs cannot spawn process storms.
type PulseCollector struct {
	cfg    Config
	runner *ActionRunner
	now    func() time.Time

	sfMu     sync.Mutex
	inFlight *pulseCall
}

type pulseCall struct {
	done chan struct{}
	resp PulseResponse
}

func NewPulseCollector(cfg Config, runner *ActionRunner, nowFn func() time.Time) *PulseCollector {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &PulseCollector{
		cfg:    cfg,
		runner: runner,
		now:    nowFn,
	}
}

// Collect returns a fresh PulseResponse, coalescing strictly concurrent callers.
func (p *PulseCollector) Collect(ctx context.Context) PulseResponse {
	p.sfMu.Lock()
	if p.inFlight != nil {
		call := p.inFlight
		p.sfMu.Unlock()
		select {
		case <-call.done:
			return call.resp
		case <-ctx.Done():
			return p.emptyCancelledResponse(ctx.Err())
		}
	}
	call := &pulseCall{done: make(chan struct{})}
	p.inFlight = call
	p.sfMu.Unlock()

	resp := p.collectOnce(ctx)

	p.sfMu.Lock()
	call.resp = resp
	p.inFlight = nil
	close(call.done)
	p.sfMu.Unlock()

	return resp
}

func (p *PulseCollector) emptyCancelledResponse(err error) PulseResponse {
	res := make(map[string]*int, len(trackedCRDs))
	for _, crd := range trackedCRDs {
		res[crd.Key] = nil
	}
	return PulseResponse{
		Live:      true,
		CheckedAt: p.now().UTC().Format(time.RFC3339),
		Resources: res,
		Action:    p.runner.Status(),
		Errors:    []string{fmt.Sprintf("pulse cancelled: %v", err)},
	}
}

func (p *PulseCollector) collectOnce(parentCtx context.Context) PulseResponse {
	resources := make(map[string]*int, len(trackedCRDs))
	for _, crd := range trackedCRDs {
		resources[crd.Key] = nil
	}

	resp := PulseResponse{
		Live:      true,
		CheckedAt: p.now().UTC().Format(time.RFC3339),
		Resources: resources,
		Action:    p.runner.Status(),
		Errors:    []string{},
	}

	var mu sync.Mutex
	addErr := func(msg string) {
		mu.Lock()
		resp.Errors = append(resp.Errors, msg)
		mu.Unlock()
	}

	// Bound concurrent kubectl subprocesses (at most 6 at a time) while keeping
	// total wall-clock latency close to a single kubectl call (~50-250ms on k3d).
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup

	// 1. Read on-disk evidence-bundle.json summary (no kubectl needed).
	wg.Add(1)
	go func() {
		defer wg.Done()
		bp, err := readBundlePulse(p.cfg.BundlePath)
		if err != nil {
			addErr("bundle: " + err.Error())
			return
		}
		mu.Lock()
		resp.Bundle = bp
		mu.Unlock()
	}()

	// 2. Probe risk-service /readyz via Kubernetes apiserver Service proxy.
	//
	// Why `kubectl get --raw /api/v1/namespaces/<ns>/services/<svc>:<port>/proxy/readyz`
	// instead of `kubectl port-forward`:
	//   1) Rollout resilience: `POST /api/actions/rerun` runs `rollout restart
	//      deployment/risk-service`. A background `kubectl port-forward` pins a
	//      SPDY/WebSocket stream to a single Pod UID and breaks permanently when
	//      that Pod terminates, requiring supervisor loops and port management.
	//      Apiserver Service proxy is stateless per request and routes via current
	//      Service Endpoints (`risk-service` keeps `readinessProbe` on `/healthz`,
	//      so Endpoints stay active even when `/readyz` returns 503 SnapshotStale).
	//   2) Zero extra host sockets: reuses the loopback apiserver (`127.0.0.1:44225`)
	//      without opening an additional local TCP port.
	//   3) 503 body preservation: when `/readyz` returns HTTP 503 SnapshotStale,
	//      `kubectl get --raw` exits 1 and omits stdout because the JSON body is
	//      not a `metav1.Status`. Passing `-v=8` causes client-go / klog to emit
	//      `"Response Body"` on stderr either as `body="..."` (no newline) or as
	//      `body=<\n\t{...}\n >` (real kubectl v1.35+ when HTTP JSON ends with `\n`),
	//      allowing us to decode `snapshotAgeSeconds`, `ready=false`, and
	//      `reasonCode="SnapshotStale"` before any trailing `err=<...>` line.
	wg.Add(1)
	go func() {
		defer wg.Done()
		sem <- struct{}{}
		defer func() { <-sem }()

		rz, err := p.fetchReadyz(parentCtx)
		if err != nil {
			addErr("readyz: " + err.Error())
			return
		}
		mu.Lock()
		resp.Ready = rz.Ready
		resp.Reason = rz.Reason
		resp.SnapshotAgeSeconds = rz.SnapshotAgeSeconds
		resp.MaxSyncStalenessSeconds = rz.MaxSyncStalenessSeconds
		resp.LastSyncAt = rz.LastSyncAt
		resp.LastSequence = rz.LastSequence
		mu.Unlock()
	}()

	// 3. Query binding-controller Deployment desired/ready replicas.
	wg.Add(1)
	go func() {
		defer wg.Done()
		sem <- struct{}{}
		defer func() { <-sem }()

		cp, err := p.fetchController(parentCtx)
		if err != nil {
			addErr("controller: " + err.Error())
			return
		}
		mu.Lock()
		resp.Controller = cp
		mu.Unlock()
	}()

	// 4. Count active CRs across all namespaces (-A) for 9 core + 2 extension CRDs.
	// Counting rule (口径): number of items in `kubectl get <fqdn> -A -o json` whose
	// `metadata.deletionTimestamp` is empty (non-terminating live CR objects).
	// If an individual CRD query fails, only that CRD key is null + recorded in errors[].
	for _, crd := range trackedCRDs {
		crd := crd
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			cnt, err := p.fetchCRDCount(parentCtx, crd.FQDN)
			if err != nil {
				addErr(fmt.Sprintf("resources.%s: %v", crd.Key, err))
				return
			}
			mu.Lock()
			v := cnt
			resp.Resources[crd.Key] = &v
			mu.Unlock()
		}()
	}

	wg.Wait()
	sort.Strings(resp.Errors)
	return resp
}

type readyzDecoded struct {
	Ready                   *bool
	Reason                  *string
	SnapshotAgeSeconds      *float64
	MaxSyncStalenessSeconds *float64
	LastSyncAt              *string
	LastSequence            *int64
}

type rawReadyzJSON struct {
	Kind                    string   `json:"kind"`
	Ready                   *bool    `json:"ready"`
	ReasonCode              *string  `json:"reasonCode"`
	Reason                  *string  `json:"reason"`
	SnapshotAgeSeconds      *float64 `json:"snapshotAgeSeconds"`
	MaxSyncStalenessSeconds *float64 `json:"maxSyncStalenessSeconds"`
	LastSyncAt              *string  `json:"lastSyncAt"`
	LastSequence            *int64   `json:"lastSequence"`
}

func (p *PulseCollector) fetchReadyz(parentCtx context.Context) (*readyzDecoded, error) {
	proxyPath := fmt.Sprintf(
		"/api/v1/namespaces/%s/services/%s:%d/proxy/readyz",
		p.cfg.RiskNamespace,
		p.cfg.RiskService,
		p.cfg.RiskPort,
	)
	stdout, stderr, cmdErr := p.runKubectl(parentCtx, "get", "--raw", proxyPath, "-v=8")

	// Try stdout first (HTTP 200 on real kubectl, or stub kubectl writing 200/503 JSON to stdout).
	if rz, ok := parseReadyzBytes(stdout); ok {
		return rz, nil
	}
	// Next, inspect stderr for HTTP 503 JSON body (real kubectl -v=8 / -v=6 or stub writing to stderr).
	if rz, ok := extractReadyzFromStderr(stderr); ok {
		return rz, nil
	}

	if cmdErr != nil {
		return nil, fmt.Errorf("%s", summarizeKubectlFailure(stderr, cmdErr))
	}
	return nil, errors.New("unexpected non-readyz payload from service proxy")
}

func parseReadyzBytes(b []byte) (*readyzDecoded, bool) {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var raw rawReadyzJSON
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, false
	}
	// Reject Kubernetes metav1.Status errors (e.g. 404 Service NotFound) where
	// `kind == "Status"` and `ready` is absent.
	if strings.EqualFold(raw.Kind, "Status") || raw.Ready == nil {
		return nil, false
	}
	reason := raw.ReasonCode
	if reason == nil || *reason == "" {
		reason = raw.Reason
	}
	return &readyzDecoded{
		Ready:                   raw.Ready,
		Reason:                  reason,
		SnapshotAgeSeconds:      raw.SnapshotAgeSeconds,
		MaxSyncStalenessSeconds: raw.MaxSyncStalenessSeconds,
		LastSyncAt:              raw.LastSyncAt,
		LastSequence:            raw.LastSequence,
	}, true
}

func extractReadyzFromStderr(stderr []byte) (*readyzDecoded, bool) {
	// Case 1: direct JSON written to stderr by a stub.
	if rz, ok := parseReadyzBytes(stderr); ok {
		return rz, true
	}

	text := string(stderr)

	// Case 2 (preferred): kubectl -v=8 klog structured `"Response Body"` entry.
	// Depending on whether the HTTP response body contains a newline (for example
	// the trailing '\n' emitted by Go's json.Encoder.Encode), klog/v2 formats
	// `body` either as:
	//   - single-line Go quoted string: `"Response Body" body="{\"ready\": ...}"`
	//   - multi-line bracketed block:   `"Response Body" body=<\n\t{...}\n >`
	// Matching `"Response Body" body=` first ensures we never mis-grab the
	// subsequent `request.go` `"Body was not decodable" err=<...>` block.
	const responseBodyMarker = `"Response Body" body=`
	for search := text; ; {
		idx := strings.Index(search, responseBodyMarker)
		if idx == -1 {
			break
		}
		rest := search[idx+len(responseBodyMarker):]
		if rawBody, consumed, ok := extractKlogStringValue(rest); ok {
			if rz, ok := parseReadyzBytes([]byte(rawBody)); ok {
				return rz, true
			}
			search = rest[consumed:]
			continue
		}
		search = rest
	}

	// Case 3: kubectl -v=6 fallback when `-v=8` `"Response Body"` is absent:
	// `Object 'Kind' is missing in '{...}'` (inside `err="..."` or `err=<\n\t...\n >`).
	const v6Marker = "Object 'Kind' is missing in '"
	if idx := strings.Index(text, v6Marker); idx != -1 {
		rest := text[idx+len(v6Marker):]
		if end := strings.Index(rest, "'\""); end != -1 {
			candidate := strings.ReplaceAll(rest[:end], `\"`, `"`)
			if rz, ok := parseReadyzBytes([]byte(candidate)); ok {
				return rz, true
			}
		}
		if end := strings.Index(rest, "'\n >"); end != -1 {
			candidate := unindentKlogLines(rest[:end])
			if rz, ok := parseReadyzBytes([]byte(candidate)); ok {
				return rz, true
			}
		}
	}

	return nil, false
}

func extractKlogStringValue(s string) (string, int, bool) {
	if len(s) == 0 {
		return "", 0, false
	}
	switch s[0] {
	case '"':
		quoted, ok := leadingGoQuotedLiteral(s)
		if !ok {
			return "", 0, false
		}
		unquoted, err := strconv.Unquote(quoted)
		if err != nil {
			return "", len(quoted), false
		}
		return unquoted, len(quoted), true
	case '<':
		return leadingKlogMultilineBlock(s)
	default:
		return "", 0, false
	}
}

// leadingKlogMultilineBlock parses klog/v2's multi-line string serialization
// (`writeStringValue` in k8s.io/klog/v2/internal/serialize/keyvalues.go):
//
//	body=<
//		{"ready":false,...}
//	 >
//
// Content lines are prefixed with '\t' while the closing delimiter is "\n >"
// on its own line (followed by EOF, '\n', '\r', or ' ').
func leadingKlogMultilineBlock(s string) (string, int, bool) {
	var headerLen int
	switch {
	case strings.HasPrefix(s, "<\n"):
		headerLen = 2
	case strings.HasPrefix(s, "<\r\n"):
		headerLen = 3
	default:
		return "", 0, false
	}

	const closeDelim = "\n >"
	sub := s[1:]
	offset := 0
	for {
		rel := strings.Index(sub[offset:], closeDelim)
		if rel == -1 {
			return "", 0, false
		}
		pos := offset + rel
		after := pos + len(closeDelim)
		if after == len(sub) || sub[after] == '\n' || sub[after] == '\r' || sub[after] == ' ' {
			posInS := 1 + pos
			consumed := 1 + after
			if posInS <= headerLen {
				return "", consumed, true
			}
			rawBlock := strings.TrimSuffix(s[headerLen:posInS], "\r")
			return unindentKlogLines(rawBlock), consumed, true
		}
		offset = pos + 1
	}
}

func unindentKlogLines(block string) string {
	lines := strings.Split(block, "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		lines[i] = strings.TrimPrefix(line, "\t")
	}
	return strings.Join(lines, "\n")
}

func leadingGoQuotedLiteral(s string) (string, bool) {
	if len(s) == 0 || s[0] != '"' {
		return "", false
	}
	escaped := false
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			return s[:i+1], true
		}
	}
	return "", false
}

func (p *PulseCollector) fetchController(parentCtx context.Context) (*ControllerPulse, error) {
	stdout, stderr, err := p.runKubectl(
		parentCtx,
		"get", "deployment", p.cfg.ControllerDeployment,
		"-n", p.cfg.ControllerNamespace,
		"-o", "json",
	)
	if err != nil {
		return nil, fmt.Errorf("%s", summarizeKubectlFailure(stderr, err))
	}

	var doc struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Spec *struct {
			Replicas *int `json:"replicas"`
		} `json:"spec"`
		Status struct {
			ReadyReplicas *int `json:"readyReplicas"`
		} `json:"status"`
	}
	if uErr := json.Unmarshal(stdout, &doc); uErr != nil {
		return nil, fmt.Errorf("decode deployment JSON: %w", uErr)
	}
	if doc.Metadata.Name == "" && doc.Spec == nil {
		return nil, errors.New("deployment response missing metadata and spec")
	}

	// In Kubernetes apps/v1 DeploymentSpec, nil spec.replicas defaults to 1,
	// whereas `--replicas=0` serializes `"replicas": 0`.
	desired := 1
	if doc.Spec != nil && doc.Spec.Replicas != nil {
		desired = *doc.Spec.Replicas
	}
	// In Kubernetes apps/v1 DeploymentStatus, readyReplicas has `omitempty`,
	// so an omitted field on a valid Deployment JSON means 0 ready pods.
	ready := 0
	if doc.Status.ReadyReplicas != nil {
		ready = *doc.Status.ReadyReplicas
	}

	ns := doc.Metadata.Namespace
	if ns == "" {
		ns = p.cfg.ControllerNamespace
	}
	name := doc.Metadata.Name
	if name == "" {
		name = p.cfg.ControllerDeployment
	}
	return &ControllerPulse{
		Namespace: ns,
		Name:      name,
		Desired:   desired,
		Ready:     ready,
	}, nil
}

func (p *PulseCollector) fetchCRDCount(parentCtx context.Context, fqdn string) (int, error) {
	stdout, stderr, err := p.runKubectl(parentCtx, "get", fqdn, "-A", "-o", "json")
	if err != nil {
		return 0, fmt.Errorf("%s", summarizeKubectlFailure(stderr, err))
	}
	var list struct {
		Items []struct {
			Metadata struct {
				DeletionTimestamp string `json:"deletionTimestamp"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if uErr := json.Unmarshal(stdout, &list); uErr != nil {
		return 0, fmt.Errorf("decode %s list JSON: %w", fqdn, uErr)
	}
	if list.Items == nil {
		return 0, fmt.Errorf("%s list JSON missing items array", fqdn)
	}
	active := 0
	for _, it := range list.Items {
		if strings.TrimSpace(it.Metadata.DeletionTimestamp) == "" {
			active++
		}
	}
	return active, nil
}

func (p *PulseCollector) runKubectl(parentCtx context.Context, args ...string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(parentCtx, p.cfg.PulseTimeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, p.cfg.Kubectl, args...)
	cmd.Dir = p.cfg.RootDir
	cmd.Env = commandEnv(p.cfg)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 1 * time.Second

	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return stdout.Bytes(), stderr.Bytes(), fmt.Errorf("kubectl timed out after %s", p.cfg.PulseTimeout)
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

func summarizeKubectlFailure(stderr []byte, cmdErr error) string {
	lines := strings.Split(strings.TrimRight(string(stderr), "\r\n"), "\n")
	// Prefer the final non-klog error line (e.g. "Error from server ..."), avoiding verbose -v=8 trace spam.
	for i := len(lines) - 1; i >= 0; i-- {
		rawLine := strings.TrimRight(lines[i], "\r")
		if rawLine == " >" || strings.HasPrefix(rawLine, "\t") {
			continue
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if len(line) > 5 && (line[0] == 'I' || line[0] == 'W') && line[1] >= '0' && line[1] <= '9' {
			continue
		}
		if len(line) > 240 {
			line = line[:240] + "..."
		}
		return line
	}
	return cmdErr.Error()
}

func readBundlePulse(path string) (*BundlePulse, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		GeneratedAt *string `json:"generatedAt"`
		Commit      *string `json:"commit"`
		Source      *struct {
			Mode        *string `json:"mode"`
			ClusterName *string `json:"clusterName"`
		} `json:"source"`
		Verdict *struct {
			Passed        *bool   `json:"passed"`
			PassedScripts *int    `json:"passedScripts"`
			TotalScripts  *int    `json:"totalScripts"`
			TotalEvents   *int    `json:"totalEvents"`
			Summary       *string `json:"summary"`
		} `json:"verdict"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("invalid bundle JSON: %w", err)
	}
	out := &BundlePulse{
		GeneratedAt: doc.GeneratedAt,
		Commit:      doc.Commit,
	}
	if doc.Source != nil {
		out.Mode = doc.Source.Mode
		out.ClusterName = doc.Source.ClusterName
	}
	if doc.Verdict != nil {
		out.Passed = doc.Verdict.Passed
		out.PassedScripts = doc.Verdict.PassedScripts
		out.TotalScripts = doc.Verdict.TotalScripts
		out.TotalEvents = doc.Verdict.TotalEvents
		out.Summary = doc.Verdict.Summary
	}
	return out, nil
}
