package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/binding"
	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/examples/env-kernel-service-binding/internal/obo"
	"envkernel.io/examples/env-kernel-service-binding/internal/providergate"
)

func TestDataplaneProbeCallSaveReuseAndSyncProbe(t *testing.T) {
	const (
		signingKey = "probe-unit-test-hs256-key-32byte"
		syncToken  = "probe-unit-test-sync-token-32byt"
	)
	t.Setenv("OBO_SIGNING_KEY", signingKey)

	now := time.Now().UTC()
	signer, err := obo.NewSigner([]byte(signingKey))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	svc, err := providergate.NewRiskService(providergate.Config{
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		AuditDir:          t.TempDir(),
		Signer:            signer,
		SyncToken:         syncToken,
		MaxSyncStaleness:  10 * time.Second,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRiskService: %v", err)
	}
	srv := httptest.NewServer(svc)
	defer srv.Close()

	exp := model.ServiceExport{
		Name:       "risk-check",
		Namespace:  "risk-prod",
		Generation: 1,
		Spec: model.ServiceExportSpec{
			ServiceName: "risk-check",
			API: model.APISpec{
				Version:     "v1",
				Protocol:    "http-json",
				EndpointRef: model.EndpointRef{Kind: "Service", Name: "risk-service", Port: 8080},
				Operations: []model.OperationSpec{
					{Name: "evaluate-change", Path: "ops/evaluate-change"},
					{Name: "freeze-override", Path: "ops/freeze-override", Mutating: true},
				},
			},
			Risk:           "High",
			QuotaCeiling:   model.QuotaSpec{RequestsPerMinute: 60, MaxConcurrent: 5},
			PolicyBaseline: model.PolicyBaselineSpec{MaxItemsPerRequest: 10},
		},
	}
	pushSync := func(phase model.BindingPhase, bound bool) {
		t.Helper()
		payload := binding.SyncPayload{
			SyncedAt: now.Format(time.RFC3339Nano),
			Sequence: 1,
			Exports:  []model.ServiceExport{exp},
			Bindings: []model.BindingSnapshot{{
				ConsumerNamespace:   "payment-collab-prod",
				BindingName:         "payment-to-risk-check",
				ProviderNamespace:   "risk-prod",
				ExportName:          "risk-check",
				Phase:               phase,
				Bound:               bound,
				EffectiveVersion:    "v1",
				EffectiveOperations: []string{"ops/evaluate-change", "ops/freeze-override"},
				EffectiveQuota:      model.QuotaSpec{RequestsPerMinute: 30, MaxConcurrent: 2},
				BindingDigest:       "sha256:test",
			}},
		}
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPut, srv.URL+"/internal/sync", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+syncToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("pushSync failed: resp=%v err=%v", resp, err)
		}
		resp.Body.Close()
	}
	pushSync(model.BindingActive, true)

	// 1. sync-probe checks 401/401.
	var syncBuf bytes.Buffer
	if err := run([]string{"sync-probe", "-url", srv.URL}, strings.NewReader(""), &syncBuf); err != nil {
		t.Fatalf("sync-probe: %v", err)
	}
	var sp syncProbeOutput
	if err := json.Unmarshal(syncBuf.Bytes(), &sp); err != nil {
		t.Fatalf("decode sync-probe output: %v", err)
	}
	if sp.NoTokenHTTPStatus != http.StatusUnauthorized || sp.WrongTokenHTTPStatus != http.StatusUnauthorized {
		t.Fatalf("expected 401/401 from sync-probe, got %+v", sp)
	}

	// 2. call with -save-token returns 200 OK, writes 0600 token file, and NEVER prints token to stdout.
	tokPath := filepath.Join(t.TempDir(), "saved.tok")
	var callBuf bytes.Buffer
	if err := run([]string{"call", "-url", srv.URL, "-op", "ops/evaluate-change", "-save-token", tokPath}, strings.NewReader(""), &callBuf); err != nil {
		t.Fatalf("call evaluate-change: %v", err)
	}
	savedTokBytes, err := os.ReadFile(tokPath)
	if err != nil || len(savedTokBytes) == 0 {
		t.Fatalf("read saved token: %v", err)
	}
	info, err := os.Stat(tokPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 token file perm, got %v", info.Mode().Perm())
	}
	if strings.Contains(callBuf.String(), string(savedTokBytes)) || strings.Contains(callBuf.String(), signingKey) {
		t.Fatalf("dataplane-probe stdout leaked secret token or signing key: %s", callBuf.String())
	}
	var c1 callOutput
	if err := json.Unmarshal(callBuf.Bytes(), &c1); err != nil {
		t.Fatalf("decode call output: %v", err)
	}
	if c1.HTTPStatus != http.StatusOK || c1.ReasonCode != "OK" {
		t.Fatalf("expected 200 OK, got %+v", c1)
	}

	// 3. Revoke binding and replay saved unexpired token via -token-file -> 403 BindingRevoked.
	pushSync(model.BindingRevoked, false)
	var replayBuf bytes.Buffer
	if err := run([]string{"call", "-url", srv.URL, "-op", "ops/evaluate-change", "-token-file", tokPath}, strings.NewReader(""), &replayBuf); err != nil {
		t.Fatalf("replay call: %v", err)
	}
	if strings.Contains(replayBuf.String(), string(savedTokBytes)) {
		t.Fatalf("replay stdout leaked saved token")
	}
	var c2 callOutput
	if err := json.Unmarshal(replayBuf.Bytes(), &c2); err != nil {
		t.Fatalf("decode replay output: %v", err)
	}
	if c2.HTTPStatus != http.StatusForbidden || c2.ReasonCode != "BindingRevoked" {
		t.Fatalf("expected 403 BindingRevoked on replay, got %+v", c2)
	}

	// 4. netpol-probe against local server succeeds.
	var npBuf bytes.Buffer
	if err := run([]string{"netpol-probe", "-url", srv.URL + "/healthz", "-timeout", "2s"}, strings.NewReader(""), &npBuf); err != nil {
		t.Fatalf("netpol-probe: %v", err)
	}
	var np netpolProbeOutput
	if err := json.Unmarshal(npBuf.Bytes(), &np); err != nil || !np.Reachable || np.HTTPStatus != http.StatusOK {
		t.Fatalf("expected reachable 200 netpol-probe, got %+v err=%v", np, err)
	}
}
