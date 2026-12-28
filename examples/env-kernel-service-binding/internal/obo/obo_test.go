package obo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/kernel/pkg/contract"
)

const testKey = "test-only-hs256-signing-key-32-bytes!"

func TestSignerRoundTripAndRejects(t *testing.T) {
	signer, err := NewSigner([]byte(testKey))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	aud := Audience("risk-prod", "risk-check")

	tok, err := signer.Sign(Claims{
		Iss:        "test-broker",
		Aud:        aud,
		Act:        "executor:payment-collab-prod/risk-check-caller",
		Obo:        "payment-collab-prod/sre-agent",
		Sub:        "payment-collab-prod",
		BindingRef: "payment-collab-prod/payment-to-risk-check",
		PathRunID:  "run-1",
		ToolGrant:  "grant-1",
		CredRef:    "obo-cred-1234",
		Scopes:     []string{"ops/evaluate-change"},
		Iat:        now.Unix(),
		Exp:        now.Add(2 * time.Minute).Unix(),
		Jti:        "jti-1",
	})
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	got, err := signer.Verify(tok, aud, now.Add(30*time.Second))
	if err != nil {
		t.Fatalf("Verify valid token: %v", err)
	}
	if got.Act != "executor:payment-collab-prod/risk-check-caller" || got.Obo != "payment-collab-prod/sre-agent" {
		t.Fatalf("unexpected identity claims: %+v", got)
	}

	// Tampered signature.
	tampered := tok[:len(tok)-2] + "aa"
	if _, err := signer.Verify(tampered, aud, now); !errors.Is(err, ErrTokenSignature) {
		t.Fatalf("expected ErrTokenSignature, got %v", err)
	}

	// Wrong audience.
	if _, err := signer.Verify(tok, Audience("other-ns", "other"), now); !errors.Is(err, ErrTokenAudience) {
		t.Fatalf("expected ErrTokenAudience, got %v", err)
	}

	// Expired token.
	if _, err := signer.Verify(tok, aud, now.Add(2*time.Minute)); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expected ErrTokenExpired, got %v", err)
	}

	// Wildcard scope rejected at sign time.
	_, err = signer.Sign(Claims{
		Aud: aud, Act: "a", Obo: "b", BindingRef: "ns/b", CredRef: "c", PathRunID: "r",
		Scopes: []string{"*"}, Iat: now.Unix(), Exp: now.Add(time.Minute).Unix(),
	})
	if !errors.Is(err, ErrTokenClaims) {
		t.Fatalf("expected ErrTokenClaims for wildcard scope, got %v", err)
	}
}

func TestBrokerIssueTTLAndLiveness(t *testing.T) {
	signer, _ := NewSigner([]byte(testKey))
	now := time.Unix(1_800_000_000, 0).UTC()
	lookup := NewMemoryBindingLookup()
	lookup.Put(model.BindingSnapshot{
		ConsumerNamespace:   "payment-collab-prod",
		BindingName:         "payment-to-risk-check",
		ProviderNamespace:   "risk-prod",
		ExportName:          "risk-check",
		Phase:               model.BindingActive,
		Bound:               true,
		EffectiveVersion:    "v1",
		EffectiveOperations: []string{"ops/evaluate-change"},
		BindingDigest:       "sha256:abc",
	})

	broker := NewBroker(BrokerConfig{
		ExecutorIdentity:  "executor:payment-collab-prod/risk-check-caller",
		ConsumerNamespace: "payment-collab-prod",
		BindingName:       "payment-to-risk-check",
		MaxTTL:            5 * time.Minute,
		Signer:            signer,
		Lookup:            lookup,
		Now:               func() time.Time { return now },
	})

	req := contract.CredentialRequest{
		PathRunID:   "run-1",
		ToolGrant:   "grant-1",
		Tool:        "risk-check-caller",
		ToolAdapter: "risk-check-caller",
		Principal:   "payment-collab-prod/sre-agent",
		Resource:    "risk-check",
		Environment: "prod",
		BrokerRef:   DefaultBrokerName,
		Scopes:      []string{"ops/evaluate-change"},
		MaxTTL:      12 * time.Minute, // exceeds 5m OBO cap -> clamped
	}

	lease, err := broker.Issue(context.Background(), req)
	if err != nil {
		t.Fatalf("Issue active binding: %v", err)
	}
	if lease.Ref.ExpiresAt.Sub(now) != MaxOBOTTL {
		t.Fatalf("expected TTL clamped to %s, got %s", MaxOBOTTL, lease.Ref.ExpiresAt.Sub(now))
	}
	// Secret must never appear in String(), GoString(), or JSON.
	if strings.Contains(lease.String(), lease.Secret) || strings.Contains(lease.GoString(), lease.Secret) {
		t.Fatalf("lease String/GoString leaked secret")
	}
	raw, _ := json.Marshal(lease)
	if strings.Contains(string(raw), lease.Secret) {
		t.Fatalf("lease JSON leaked secret: %s", string(raw))
	}

	// Out-of-scope request fails closed.
	badScope := req
	badScope.Scopes = []string{"ops/freeze-override"}
	if _, err := broker.Issue(context.Background(), badScope); !errors.Is(err, contract.ErrCredentialDenied) {
		t.Fatalf("expected ErrCredentialDenied for unbound scope, got %v", err)
	}

	// Revoked binding fails closed immediately.
	lookup.Put(model.BindingSnapshot{
		ConsumerNamespace: "payment-collab-prod",
		BindingName:       "payment-to-risk-check",
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		Phase:             model.BindingRevoked,
		Bound:             false,
	})
	if _, err := broker.Issue(context.Background(), req); !errors.Is(err, contract.ErrCredentialDenied) {
		t.Fatalf("expected ErrCredentialDenied for revoked binding, got %v", err)
	}

	// Expired binding fails closed.
	lookup.Put(model.BindingSnapshot{
		ConsumerNamespace:   "payment-collab-prod",
		BindingName:         "payment-to-risk-check",
		ProviderNamespace:   "risk-prod",
		ExportName:          "risk-check",
		Phase:               model.BindingActive,
		Bound:               true,
		EffectiveOperations: []string{"ops/evaluate-change"},
		ExpiresAt:           now.Add(-time.Second).Format(time.RFC3339),
	})
	if _, err := broker.Issue(context.Background(), req); !errors.Is(err, contract.ErrCredentialDenied) {
		t.Fatalf("expected ErrCredentialDenied for expired binding, got %v", err)
	}
}
