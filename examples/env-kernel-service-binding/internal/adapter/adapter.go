// Package adapter implements the Consumer-side ToolAdapter that calls a
// Provider ServiceExport using an in-process OBO CredentialLease (ADR-0006)
// and serializes the returned ProviderReceipt into contract fields (D4).
package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/kernel/pkg/contract"
)

const (
	// TaskQueue is the Temporal task queue polled by service-caller-worker.
	TaskQueue = "env-kernel-tools-service-binding"

	// DefaultTool is the registered tool name on the Consumer ToolAdapter.
	DefaultTool = "risk-check-caller"

	// ReceiptPrefix marks a serialized ProviderReceipt inside ApplyResult.Operation (D4).
	ReceiptPrefix = "provider-receipt:"
)

// CallerAdapter implements contract.ToolAdapter. It reads trusted routing and
// binding configuration exclusively from in.ToolConfig (platform-managed
// ToolAdapter.spec.config) and never from submitter in.Params.
type CallerAdapter struct {
	HTTPClient *http.Client
}

var _ contract.ToolAdapter = CallerAdapter{}

func (a CallerAdapter) httpClient() *http.Client {
	if a.HTTPClient != nil {
		return a.HTTPClient
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// EncodeReceiptOperation serializes a ProviderReceipt into ApplyResult.Operation
// without requiring changes to pkg/contract (D4).
func EncodeReceiptOperation(r model.ProviderReceipt) (string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return ReceiptPrefix + string(raw), nil
}

// DecodeReceiptOperation extracts a ProviderReceipt from ApplyResult.Operation.
func DecodeReceiptOperation(op string) (model.ProviderReceipt, bool) {
	if !strings.HasPrefix(op, ReceiptPrefix) {
		return model.ProviderReceipt{}, false
	}
	var r model.ProviderReceipt
	if err := json.Unmarshal([]byte(strings.TrimPrefix(op, ReceiptPrefix)), &r); err != nil {
		return model.ProviderReceipt{}, false
	}
	return r, true
}

func scrub(msg, secret string) string {
	if secret == "" || msg == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[REDACTED]")
}

// Apply invokes the Provider risk-check endpoint with the in-process OBO lease.
// Deterministic Provider denials (HTTP 401/403/429) return (ApplyResult, nil)
// carrying the sealed ProviderReceipt so Temporal does not retry and Verify
// surfaces the exact receipt and reasonCode into EvidenceBundle.
func (a CallerAdapter) Apply(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
	providerURL := strings.TrimRight(strings.TrimSpace(in.ToolConfig["provider.url"]), "/")
	if providerURL == "" {
		return contract.ApplyResult{}, errors.New("missing trusted ToolConfig key provider.url")
	}

	lease, ok := contract.CredentialLeaseFromContext(ctx)
	if !ok || lease.Secret == "" {
		return contract.ApplyResult{
			CredentialDenied: "missing in-process OBO credential lease",
		}, nil
	}

	op := strings.TrimSpace(p.Target)
	if len(p.Files) > 0 && strings.TrimSpace(p.Files[0]) != "" {
		op = strings.TrimSpace(p.Files[0])
	}
	op = strings.TrimPrefix(op, "/")
	if op == "" {
		return contract.ApplyResult{}, errors.New("proposal target/files must specify an exported operation path")
	}

	attempt := p.Attempt
	if attempt < 1 {
		attempt = 1
	}
	correlationID := fmt.Sprintf("%s:%d", in.PathRunID, attempt)

	items := p.Files
	if len(items) == 0 {
		items = []string{op}
	}

	payload, err := json.Marshal(model.RiskCheckRequest{
		Operation:     op,
		CorrelationID: correlationID,
		Items:         items,
	})
	if err != nil {
		return contract.ApplyResult{}, err
	}

	endpoint := providerURL + "/v1/risk-check"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return contract.ApplyResult{}, errors.New(scrub(err.Error(), lease.Secret))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+lease.Secret)
	req.Header.Set("X-Correlation-ID", correlationID)
	req.Header.Set("Idempotency-Key", correlationID)

	resp, err := a.httpClient().Do(req)
	if err != nil {
		return contract.ApplyResult{}, errors.New(scrub(err.Error(), lease.Secret))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return contract.ApplyResult{}, errors.New(scrub(err.Error(), lease.Secret))
	}

	var parsed model.RiskCheckResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return contract.ApplyResult{}, fmt.Errorf("provider HTTP %d invalid JSON: %s", resp.StatusCode, scrub(strings.TrimSpace(string(body)), lease.Secret))
	}

	// Ensure Provider did not echo back our secret in any field.
	if parsed.Receipt.CredentialRef == lease.Secret {
		parsed.Receipt.CredentialRef = lease.Ref.Ref
	}
	encodedOp, err := EncodeReceiptOperation(parsed.Receipt)
	if err != nil {
		return contract.ApplyResult{}, err
	}

	rev := parsed.Receipt.ProviderEvidenceID
	if !parsed.Allowed {
		rev = "denied:" + parsed.Receipt.ReasonCode
		if parsed.Receipt.ProviderEvidenceID != "" {
			rev += ":" + parsed.Receipt.ProviderEvidenceID
		}
	}

	return contract.ApplyResult{
		Revision:  rev,
		Operation: encodedOp,
		Duplicate: parsed.Duplicate,
	}, nil
}

// Verify checks the ProviderReceipt carried in apply.Operation and emits a
// structured VerifyCheck for offline dual-sided audit cross-verification.
func (CallerAdapter) Verify(_ context.Context, in contract.Input, p contract.Proposal, apply contract.ApplyResult) (contract.VerifyResult, error) {
	receipt, ok := DecodeReceiptOperation(apply.Operation)
	if !ok {
		return contract.VerifyResult{
			OK:     false,
			Detail: "missing or invalid ProviderReceipt in apply.Operation",
			Checks: []contract.VerifyCheck{{
				Name:       "provider-receipt",
				Expression: "correlationID+evidenceDigest+policyDigest+credentialRef",
				Observed:   "missing-receipt",
				Threshold:  "Allow with valid digest",
				Passed:     false,
			}},
		}, nil
	}

	attempt := p.Attempt
	if attempt < 1 {
		attempt = 1
	}
	wantCorr := fmt.Sprintf("%s:%d", in.PathRunID, attempt)

	checksOK := receipt.Decision == "Allow" &&
		receipt.CorrelationID == wantCorr &&
		receipt.ProviderEvidenceID != "" &&
		strings.HasPrefix(receipt.ProviderEvidenceDigest, "sha256:") &&
		strings.HasPrefix(receipt.ProviderPolicyDigest, "sha256:")

	if apply.CredentialRef != nil && receipt.CredentialRef != apply.CredentialRef.Ref {
		checksOK = false
	}

	expr := fmt.Sprintf(
		"correlationID=%s bindingRef=%s providerEvidenceID=%s providerEvidenceDigest=%s providerPolicyDigest=%s credentialRef=%s",
		receipt.CorrelationID,
		receipt.BindingRef,
		receipt.ProviderEvidenceID,
		receipt.ProviderEvidenceDigest,
		receipt.ProviderPolicyDigest,
		receipt.CredentialRef,
	)
	observed := receipt.Decision + ":" + receipt.ReasonCode
	detail := fmt.Sprintf("provider receipt %s (%s) evidence=%s", receipt.ProviderEvidenceID, observed, receipt.ProviderEvidenceDigest)
	if !checksOK {
		detail = fmt.Sprintf("provider gate denied or receipt mismatch: %s correlationID=%s policyDigest=%s",
			observed, receipt.CorrelationID, receipt.ProviderPolicyDigest)
	}

	return contract.VerifyResult{
		OK:     checksOK,
		Detail: detail,
		Checks: []contract.VerifyCheck{{
			Name:       "provider-receipt",
			Expression: expr,
			Observed:   observed,
			Threshold:  "Allow:OK with matching correlationID, credentialRef, and sha256 digests",
			Passed:     checksOK,
		}},
	}, nil
}

// Compensate reports that read/advisory risk-check calls have no destructive side effects.
func (CallerAdapter) Compensate(_ context.Context, _ contract.Input, _ contract.Proposal, _ contract.ApplyResult, _ contract.VerifyResult) (contract.CompensateResult, error) {
	return contract.CompensateResult{
		OK:     false,
		Detail: "risk-check has no destructive side effects to compensate",
	}, nil
}
