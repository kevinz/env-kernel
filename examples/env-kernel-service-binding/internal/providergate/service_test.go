package providergate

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
)

const (
	testKey       = "provider-gate-test-hs256-key-32b!"
	testSyncToken = "provider-gate-test-sync-token-32b"
)

func doSync(t *testing.T, h http.Handler, syncToken string, payload binding.SyncPayload) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal sync payload: %v", err)
	}
	req := httptest.NewRequest(http.MethodPut, "/internal/sync", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if syncToken != "" {
		req.Header.Set("Authorization", "Bearer "+syncToken)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func setupService(t *testing.T, now time.Time, rpm int64) (*RiskService, *obo.Signer, model.ServiceExport, string) {
	t.Helper()
	auditDir := t.TempDir()
	signer, err := obo.NewSigner([]byte(testKey))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	svc, err := NewRiskService(Config{
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		AuditDir:          auditDir,
		Signer:            signer,
		SyncToken:         testSyncToken,
		MaxSyncStaleness:  10 * time.Second,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRiskService: %v", err)
	}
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
	snap := model.BindingSnapshot{
		ConsumerNamespace:   "payment-collab-prod",
		BindingName:         "payment-to-risk-check",
		ProviderNamespace:   "risk-prod",
		ExportName:          "risk-check",
		Phase:               model.BindingActive,
		Bound:               true,
		EffectiveVersion:    "v1",
		EffectiveOperations: []string{"ops/evaluate-change", "ops/freeze-override"},
		EffectiveQuota:      model.QuotaSpec{RequestsPerMinute: rpm, MaxConcurrent: 2},
		BindingDigest:       "sha256:binding-1",
	}
	code, _ := doSync(t, svc, testSyncToken, binding.SyncPayload{
		SyncedAt: now.Format(time.RFC3339Nano),
		Sequence: 1,
		Exports:  []model.ServiceExport{exp},
		Bindings: []model.BindingSnapshot{snap},
	})
	if code != http.StatusOK {
		t.Fatalf("initial sync failed: %d", code)
	}
	return svc, signer, exp, auditDir
}

func mintToken(t *testing.T, signer *obo.Signer, now time.Time, scopes []string) string {
	t.Helper()
	tok, err := signer.Sign(obo.Claims{
		Iss:           "test-broker",
		Aud:           obo.Audience("risk-prod", "risk-check"),
		Act:           "executor:payment-collab-prod/risk-check-caller",
		Obo:           "payment-collab-prod/sre-agent",
		Sub:           "payment-collab-prod",
		BindingRef:    "payment-collab-prod/payment-to-risk-check",
		BindingDigest: "sha256:binding-1",
		PathRunID:     "run-1",
		ToolGrant:     "grant-1",
		CredRef:       "obo-cred-test123",
		Scopes:        scopes,
		Iat:           now.Unix(),
		Exp:           now.Add(2 * time.Minute).Unix(),
		Jti:           "jti-1",
	})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return tok
}

func doCall(t *testing.T, h http.Handler, tok string, req model.RiskCheckRequest) (int, model.RiskCheckResponse) {
	t.Helper()
	raw, _ := json.Marshal(req)
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/risk-check", bytes.NewReader(raw))
	if tok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httpReq)
	var out model.RiskCheckResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response (%d): %v body=%s", rr.Code, err, rr.Body.String())
	}
	return rr.Code, out
}

func TestProviderGateHappyIdempotentTightenRevokeQuota(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	svc, signer, exp, auditDir := setupService(t, now, 10)
	tok := mintToken(t, signer, now, []string{"ops/evaluate-change", "ops/freeze-override"})

	// Happy path.
	code, resp := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "run-1:1",
		Items:         []string{"ops/evaluate-change"},
	})
	if code != http.StatusOK || !resp.Allowed || resp.Receipt.Decision != "Allow" {
		t.Fatalf("expected 200 Allow, got %d %+v", code, resp)
	}

	// Verify independent audit file exists and contains NO raw OBO token.
	auditBytes, err := os.ReadFile(filepath.Join(auditDir, resp.Receipt.ProviderEvidenceID+".json"))
	if err != nil {
		t.Fatalf("read audit file: %v", err)
	}
	if strings.Contains(string(auditBytes), tok) {
		t.Fatalf("provider audit record leaked raw OBO token")
	}

	// Idempotent replay returns Duplicate=true and identical receipt.
	code2, resp2 := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "run-1:1",
	})
	if code2 != http.StatusOK || !resp2.Duplicate || resp2.Receipt.ProviderEvidenceID != resp.Receipt.ProviderEvidenceID {
		t.Fatalf("expected idempotent duplicate, got %d %+v", code2, resp2)
	}

	// Tighten Provider policy -> freeze-override denied without leaking Cedar source.
	oldDigest := svc.PolicyDigest()
	exp.Spec.PolicyBaseline.ForbidOperations = []string{"ops/freeze-override"}
	newDigest, err := svc.SetExport(exp)
	if err != nil {
		t.Fatalf("SetExport tightened: %v", err)
	}
	if oldDigest == newDigest {
		t.Fatalf("expected policy digest to change")
	}
	code3, resp3 := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/freeze-override",
		CorrelationID: "run-2:1",
	})
	if code3 != http.StatusForbidden || resp3.Receipt.ReasonCode != "ProviderPolicyDenied" || resp3.Receipt.ProviderPolicyDigest != newDigest {
		t.Fatalf("expected 403 ProviderPolicyDenied, got %d %+v", code3, resp3)
	}
	if strings.Contains(resp3.Message, "forbid (") {
		t.Fatalf("provider leaked Cedar source in response message")
	}

	// Revoke binding -> same unexpired token immediately rejected with 403 BindingRevoked.
	svc.PutBinding(model.BindingSnapshot{
		ConsumerNamespace: "payment-collab-prod",
		BindingName:       "payment-to-risk-check",
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		Phase:             model.BindingRevoked,
		Bound:             false,
	})
	code4, resp4 := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "run-3:1",
	})
	if code4 != http.StatusForbidden || resp4.Receipt.ReasonCode != "BindingRevoked" {
		t.Fatalf("expected 403 BindingRevoked, got %d %+v", code4, resp4)
	}
}

func TestProviderGateQuotaExceeded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	svc, signer, _, _ := setupService(t, now, 1)
	tok := mintToken(t, signer, now, []string{"ops/evaluate-change"})

	code1, resp1 := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "q-1:1",
	})
	if code1 != http.StatusOK || !resp1.Allowed {
		t.Fatalf("expected first request allowed, got %d %+v", code1, resp1)
	}
	code2, resp2 := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "q-2:1",
	})
	if code2 != http.StatusTooManyRequests || resp2.Receipt.ReasonCode != "QuotaExceeded" || resp2.RetryAfterSeconds < 1 {
		t.Fatalf("expected 429 QuotaExceeded, got %d %+v", code2, resp2)
	}
}

func TestProviderGateSyncAuth(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	signer, err := obo.NewSigner([]byte(testKey))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	// 1. Unconfigured SYNC_TOKEN -> 503 fail-closed even when caller sends a bearer header.
	unconfigured, err := NewRiskService(Config{
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		Signer:            signer,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRiskService unconfigured: %v", err)
	}
	if code, out := doSync(t, unconfigured, "", binding.SyncPayload{}); code != http.StatusServiceUnavailable || out["reasonCode"] != "SyncAuthNotConfigured" {
		t.Fatalf("expected 503 SyncAuthNotConfigured without header, got %d %+v", code, out)
	}
	if code, out := doSync(t, unconfigured, "some-token", binding.SyncPayload{}); code != http.StatusServiceUnavailable || out["reasonCode"] != "SyncAuthNotConfigured" {
		t.Fatalf("expected 503 SyncAuthNotConfigured with header, got %d %+v", code, out)
	}

	// 2. Configured SYNC_TOKEN -> missing 401, wrong 401, right 200.
	configured, err := NewRiskService(Config{
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		Signer:            signer,
		SyncToken:         testSyncToken,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRiskService configured: %v", err)
	}

	if code, out := doSync(t, configured, "", binding.SyncPayload{}); code != http.StatusUnauthorized || out["reasonCode"] != "MissingSyncToken" {
		t.Fatalf("expected 401 MissingSyncToken, got %d %+v", code, out)
	}
	// Wrong token (different length and identical length).
	if code, out := doSync(t, configured, "wrong-short", binding.SyncPayload{}); code != http.StatusUnauthorized || out["reasonCode"] != "InvalidSyncToken" {
		t.Fatalf("expected 401 InvalidSyncToken (short), got %d %+v", code, out)
	}
	sameLenWrong := strings.Repeat("x", len(testSyncToken))
	if code, out := doSync(t, configured, sameLenWrong, binding.SyncPayload{}); code != http.StatusUnauthorized || out["reasonCode"] != "InvalidSyncToken" {
		t.Fatalf("expected 401 InvalidSyncToken (same len), got %d %+v", code, out)
	}

	codeOK, outOK := doSync(t, configured, testSyncToken, binding.SyncPayload{
		SyncedAt: now.Format(time.RFC3339Nano),
		Sequence: 7,
	})
	if codeOK != http.StatusOK || outOK["synced"] != true {
		t.Fatalf("expected 200 synced=true, got %d %+v", codeOK, outOK)
	}
	rawOut, _ := json.Marshal(outOK)
	if strings.Contains(string(rawOut), testSyncToken) {
		t.Fatalf("sync response leaked sync token")
	}
}

func TestProviderGateSnapshotFreshnessAndReadyz(t *testing.T) {
	cur := time.Unix(1_800_000_000, 0).UTC()
	auditDir := t.TempDir()
	signer, err := obo.NewSigner([]byte(testKey))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	svc, err := NewRiskService(Config{
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		AuditDir:          auditDir,
		Signer:            signer,
		SyncToken:         testSyncToken,
		MaxSyncStaleness:  10 * time.Second,
		Now:               func() time.Time { return cur },
	})
	if err != nil {
		t.Fatalf("NewRiskService: %v", err)
	}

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
				},
			},
			Risk:           "High",
			QuotaCeiling:   model.QuotaSpec{RequestsPerMinute: 60, MaxConcurrent: 5},
			PolicyBaseline: model.PolicyBaselineSpec{MaxItemsPerRequest: 10},
		},
	}
	// Even with seeded export baseline (matching cmd/risk-service startup), cold start has never synced.
	if _, err := svc.SetExport(exp); err != nil {
		t.Fatalf("seed SetExport: %v", err)
	}

	cur = cur.Add(2 * time.Second)
	tok := mintToken(t, signer, cur, []string{"ops/evaluate-change"})

	// Cold start: /healthz is 200, /readyz is 503 SnapshotNotReady, /v1/risk-check is 503 SnapshotNotReady.
	hz := httptest.NewRecorder()
	svc.ServeHTTP(hz, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hz.Code != http.StatusOK {
		t.Fatalf("expected /healthz 200, got %d", hz.Code)
	}
	rz := httptest.NewRecorder()
	svc.ServeHTTP(rz, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rz.Code != http.StatusServiceUnavailable || !strings.Contains(rz.Body.String(), "SnapshotNotReady") {
		t.Fatalf("expected /readyz 503 SnapshotNotReady, got %d %s", rz.Code, rz.Body.String())
	}

	codeCold, respCold := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "cold-1:1",
	})
	if codeCold != http.StatusServiceUnavailable || respCold.Receipt.Decision != "Deny" || respCold.Receipt.ReasonCode != "SnapshotNotReady" {
		t.Fatalf("expected 503 SnapshotNotReady, got %d %+v", codeCold, respCold)
	}
	coldRec, ok := svc.AuditRecord(respCold.Receipt.ProviderEvidenceID)
	if !ok || coldRec.Decision != "Deny" || !strings.Contains(coldRec.Detail, "snapshotAgeSeconds=2.000") {
		t.Fatalf("expected ProviderAuditRecord with snapshotAgeSeconds=2.000, got ok=%v rec=%+v", ok, coldRec)
	}

	// Authenticated sync arrives (with skewed controller timestamp +60s to prove Gate uses receive clock).
	snap := model.BindingSnapshot{
		ConsumerNamespace:   "payment-collab-prod",
		BindingName:         "payment-to-risk-check",
		ProviderNamespace:   "risk-prod",
		ExportName:          "risk-check",
		Phase:               model.BindingActive,
		Bound:               true,
		EffectiveVersion:    "v1",
		EffectiveOperations: []string{"ops/evaluate-change"},
		EffectiveQuota:      model.QuotaSpec{RequestsPerMinute: 30, MaxConcurrent: 2},
		BindingDigest:       "sha256:binding-1",
	}
	syncCode, _ := doSync(t, svc, testSyncToken, binding.SyncPayload{
		SyncedAt: cur.Add(60 * time.Second).Format(time.RFC3339Nano),
		Sequence: 1,
		Exports:  []model.ServiceExport{exp},
		Bindings: []model.BindingSnapshot{snap},
	})
	if syncCode != http.StatusOK {
		t.Fatalf("sync failed: %d", syncCode)
	}

	rz2 := httptest.NewRecorder()
	svc.ServeHTTP(rz2, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rz2.Code != http.StatusOK {
		t.Fatalf("expected /readyz 200 after sync, got %d %s", rz2.Code, rz2.Body.String())
	}
	codeAllow, respAllow := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "fresh-1:1",
	})
	if codeAllow != http.StatusOK || !respAllow.Allowed {
		t.Fatalf("expected 200 Allow after sync, got %d %+v", codeAllow, respAllow)
	}

	// Advance clock by 12s (> 10s MaxSyncStaleness): even though skewed controller timestamp was +60s,
	// Gate anchored lastSyncAt on receive clock so snapshot is now 12s old -> 503 SnapshotStale.
	cur = cur.Add(12 * time.Second)
	hzStale := httptest.NewRecorder()
	svc.ServeHTTP(hzStale, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hzStale.Code != http.StatusOK {
		t.Fatalf("expected /healthz to remain 200 when stale, got %d", hzStale.Code)
	}
	rzStale := httptest.NewRecorder()
	svc.ServeHTTP(rzStale, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rzStale.Code != http.StatusServiceUnavailable || !strings.Contains(rzStale.Body.String(), "SnapshotStale") {
		t.Fatalf("expected /readyz 503 SnapshotStale, got %d %s", rzStale.Code, rzStale.Body.String())
	}

	codeStale, respStale := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "stale-1:1",
	})
	if codeStale != http.StatusServiceUnavailable || respStale.Receipt.Decision != "Deny" || respStale.Receipt.ReasonCode != "SnapshotStale" {
		t.Fatalf("expected 503 SnapshotStale, got %d %+v", codeStale, respStale)
	}
	staleRec, ok := svc.AuditRecord(respStale.Receipt.ProviderEvidenceID)
	if !ok || staleRec.Decision != "Deny" || !strings.Contains(staleRec.Detail, "snapshotAgeSeconds=12.000") {
		t.Fatalf("expected ProviderAuditRecord with snapshotAgeSeconds=12.000, got ok=%v rec=%+v", ok, staleRec)
	}

	// Verify neither sync token nor OBO token leaked into audit files.
	auditBytes, err := os.ReadFile(filepath.Join(auditDir, staleRec.ProviderEvidenceID+".json"))
	if err != nil {
		t.Fatalf("read stale audit file: %v", err)
	}
	if strings.Contains(string(auditBytes), testSyncToken) || strings.Contains(string(auditBytes), tok) {
		t.Fatalf("stale audit file leaked secret token")
	}

	// Heartbeat renewal (including controller restart resetting sequence to 1) restores service.
	syncCode2, _ := doSync(t, svc, testSyncToken, binding.SyncPayload{
		SyncedAt: cur.Format(time.RFC3339Nano),
		Sequence: 1,
		Exports:  []model.ServiceExport{exp},
		Bindings: []model.BindingSnapshot{snap},
	})
	if syncCode2 != http.StatusOK {
		t.Fatalf("heartbeat renewal failed: %d", syncCode2)
	}
	codeRecovered, respRecovered := doCall(t, svc, tok, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "recovered-1:1",
	})
	if codeRecovered != http.StatusOK || !respRecovered.Allowed {
		t.Fatalf("expected 200 Allow after heartbeat renewal, got %d %+v", codeRecovered, respRecovered)
	}
}
