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

	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/examples/env-kernel-service-binding/internal/obo"
)

const testKey = "provider-gate-test-hs256-key-32b!"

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
	if _, err := svc.SetExport(exp); err != nil {
		t.Fatalf("SetExport: %v", err)
	}
	svc.PutBinding(model.BindingSnapshot{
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
	})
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
