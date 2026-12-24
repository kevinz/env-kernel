package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"envkernel.io/kernel/pkg/contract"
)

type recordingAdapter struct {
	called    bool
	gotSecret string
}

func (a *recordingAdapter) Apply(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
	a.called = true
	if lease, ok := contract.CredentialLeaseFromContext(ctx); ok {
		a.gotSecret = lease.Secret
	}
	return contract.ApplyResult{Revision: "rev-1", Operation: in.PathRunID + ":" + p.Digest}, nil
}

func (a *recordingAdapter) Verify(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
	return contract.VerifyResult{OK: true}, nil
}

func (a *recordingAdapter) Compensate(context.Context, contract.Input, contract.Proposal, contract.ApplyResult, contract.VerifyResult) (contract.CompensateResult, error) {
	return contract.CompensateResult{OK: false}, nil
}

func baseInput() contract.Input {
	return contract.Input{
		PathRunID:   "run-1",
		ToolGrant:   "grant-1",
		Tool:        "demo-tool",
		ToolAdapter: "demo-adapter",
		Principal:   "demo-ns/agent",
		Resource:    "demo-resource",
		Environment: "prod",
		Credential: &contract.CredentialSpec{
			Required:  true,
			BrokerRef: DefaultBrokerName,
			Scopes:    []string{"repo:write"},
			MaxTTL:    5 * time.Minute,
			Purpose:   "demo-apply",
		},
	}
}

func TestFakeBrokerNormalFlowAndNoSecretLeak(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	b := New(Config{
		AllowedScopes: []string{"repo:write"},
		MaxTTL:        3 * time.Minute, // tighter than requested 5m
		Now:           func() time.Time { return now },
	})
	reg, err := contract.NewBrokerRegistry(b)
	if err != nil {
		t.Fatal(err)
	}
	inner := &recordingAdapter{}
	adapter := &contract.BrokeredToolAdapter{
		Inner:    inner,
		Registry: reg,
		Now:      func() time.Time { return now },
	}

	res, err := adapter.Apply(context.Background(), baseInput(), contract.Proposal{Digest: "sha256:p1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !inner.called {
		t.Fatal("expected inner Apply to be called")
	}
	if !strings.HasPrefix(inner.gotSecret, "fake-demo-tok-") {
		t.Fatalf("expected synthetic demo token in executor context, got empty/unexpected value")
	}
	if res.CredentialRef == nil || !strings.HasPrefix(res.CredentialRef.Ref, "fake-cred-") || res.CredentialRef.Broker != DefaultBrokerName {
		t.Fatalf("unexpected CredentialRef: %+v", res.CredentialRef)
	}
	if wantExp := now.Add(3 * time.Minute); !res.CredentialRef.ExpiresAt.Equal(wantExp) {
		t.Fatalf("expected TTL clamped to %s, got %s", wantExp, res.CredentialRef.ExpiresAt)
	}

	serialized, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), inner.gotSecret) {
		t.Fatalf("serialized ApplyResult leaked secret: %s", serialized)
	}
	if strings.Contains(logBuf.String(), inner.gotSecret) {
		t.Fatalf("logs leaked secret: %s", logBuf.String())
	}
}

func TestFakeBrokerDenialsAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	t.Run("disallowed scope denied", func(t *testing.T) {
		b := New(Config{AllowedScopes: []string{"repo:read"}, Now: func() time.Time { return now }})
		reg, _ := contract.NewBrokerRegistry(b)
		inner := &recordingAdapter{}
		adapter := &contract.BrokeredToolAdapter{Inner: inner, Registry: reg, Now: func() time.Time { return now }}
		res, err := adapter.Apply(context.Background(), baseInput(), contract.Proposal{})
		if err != nil {
			t.Fatal(err)
		}
		if inner.called || !strings.Contains(res.CredentialDenied, contract.ErrCredentialDenied.Error()) {
			t.Fatalf("expected scope denial, got res=%+v called=%v", res, inner.called)
		}
	})

	t.Run("denied principal rejected", func(t *testing.T) {
		b := New(Config{DeniedPrincipals: []string{"demo-ns/agent"}, Now: func() time.Time { return now }})
		reg, _ := contract.NewBrokerRegistry(b)
		inner := &recordingAdapter{}
		adapter := &contract.BrokeredToolAdapter{Inner: inner, Registry: reg, Now: func() time.Time { return now }}
		res, err := adapter.Apply(context.Background(), baseInput(), contract.Proposal{})
		if err != nil {
			t.Fatal(err)
		}
		if inner.called || !strings.Contains(res.CredentialDenied, "denied") {
			t.Fatalf("expected principal denial, got res=%+v called=%v", res, inner.called)
		}
	})

	t.Run("missing ToolGrant rejected directly by broker", func(t *testing.T) {
		b := New(Config{Now: func() time.Time { return now }})
		_, err := b.Issue(context.Background(), contract.CredentialRequest{
			PathRunID: "run-1",
			Tool:      "demo-tool",
			Principal: "demo-ns/agent",
			Resource:  "demo-resource",
			Scopes:    []string{"repo:write"},
			MaxTTL:    time.Minute,
		})
		if !errors.Is(err, contract.ErrCredentialDenied) {
			t.Fatalf("expected ErrCredentialDenied when ToolGrant missing, got %v", err)
		}
	})

	t.Run("expired lease rejected by executor", func(t *testing.T) {
		b := New(Config{
			Now:                func() time.Time { return now },
			ForceExpiredOffset: -5 * time.Second,
		})
		reg, _ := contract.NewBrokerRegistry(b)
		inner := &recordingAdapter{}
		adapter := &contract.BrokeredToolAdapter{Inner: inner, Registry: reg, Now: func() time.Time { return now }}
		res, err := adapter.Apply(context.Background(), baseInput(), contract.Proposal{})
		if err != nil {
			t.Fatal(err)
		}
		if inner.called || !strings.Contains(res.CredentialDenied, contract.ErrCredentialExpired.Error()) {
			t.Fatalf("expected expiry rejection, got res=%+v called=%v", res, inner.called)
		}
	})

	t.Run("unregistered broker fails closed", func(t *testing.T) {
		reg, _ := contract.NewBrokerRegistry()
		inner := &recordingAdapter{}
		adapter := &contract.BrokeredToolAdapter{Inner: inner, Registry: reg, Now: func() time.Time { return now }}
		res, err := adapter.Apply(context.Background(), baseInput(), contract.Proposal{})
		if err != nil {
			t.Fatal(err)
		}
		if inner.called || !strings.Contains(res.CredentialDenied, contract.ErrBrokerNotRegistered.Error()) {
			t.Fatalf("expected ErrBrokerNotRegistered, got res=%+v called=%v", res, inner.called)
		}
	})

	t.Run("unrequired path passes through", func(t *testing.T) {
		inner := &recordingAdapter{}
		adapter := &contract.BrokeredToolAdapter{Inner: inner}
		in := baseInput()
		in.Credential = nil
		res, err := adapter.Apply(context.Background(), in, contract.Proposal{Digest: "sha256:p1"})
		if err != nil || !inner.called || res.CredentialRef != nil {
			t.Fatalf("expected pass-through, got res=%+v err=%v called=%v", res, err, inner.called)
		}
	})
}
