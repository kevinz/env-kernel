package contract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type stubBroker struct {
	name  string
	issue func(ctx context.Context, req CredentialRequest) (CredentialLease, error)
}

func (b stubBroker) Name() string { return b.name }
func (b stubBroker) Issue(ctx context.Context, req CredentialRequest) (CredentialLease, error) {
	return b.issue(ctx, req)
}

type stubToolAdapter struct {
	apply      func(ctx context.Context, in Input, p Proposal) (ApplyResult, error)
	verify     func(ctx context.Context, in Input, p Proposal, apply ApplyResult) (VerifyResult, error)
	compensate func(ctx context.Context, in Input, p Proposal, apply ApplyResult, verify VerifyResult) (CompensateResult, error)
}

func (s stubToolAdapter) Apply(ctx context.Context, in Input, p Proposal) (ApplyResult, error) {
	return s.apply(ctx, in, p)
}
func (s stubToolAdapter) Verify(ctx context.Context, in Input, p Proposal, apply ApplyResult) (VerifyResult, error) {
	if s.verify != nil {
		return s.verify(ctx, in, p, apply)
	}
	return VerifyResult{OK: true}, nil
}
func (s stubToolAdapter) Compensate(ctx context.Context, in Input, p Proposal, apply ApplyResult, verify VerifyResult) (CompensateResult, error) {
	if s.compensate != nil {
		return s.compensate(ctx, in, p, apply, verify)
	}
	return CompensateResult{OK: true}, nil
}

func TestCredentialSpecValidate(t *testing.T) {
	cases := []struct {
		name    string
		spec    CredentialSpec
		wantErr bool
	}{
		{name: "not required passes empty", spec: CredentialSpec{Required: false}},
		{
			name: "valid spec",
			spec: CredentialSpec{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}, MaxTTL: 5 * time.Minute},
		},
		{
			name: "valid at platform ceiling",
			spec: CredentialSpec{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}, MaxTTL: PlatformMaxCredentialTTL},
		},
		{
			name:    "missing brokerRef",
			spec:    CredentialSpec{Required: true, Scopes: []string{"repo:write"}, MaxTTL: 5 * time.Minute},
			wantErr: true,
		},
		{
			name:    "empty scopes",
			spec:    CredentialSpec{Required: true, BrokerRef: "vault", MaxTTL: 5 * time.Minute},
			wantErr: true,
		},
		{
			name:    "blank scope entry",
			spec:    CredentialSpec{Required: true, BrokerRef: "vault", Scopes: []string{" "}, MaxTTL: 5 * time.Minute},
			wantErr: true,
		},
		{
			name:    "wildcard scope rejected",
			spec:    CredentialSpec{Required: true, BrokerRef: "vault", Scopes: []string{"*"}, MaxTTL: 5 * time.Minute},
			wantErr: true,
		},
		{
			name:    "zero ttl",
			spec:    CredentialSpec{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}, MaxTTL: 0},
			wantErr: true,
		},
		{
			name:    "negative ttl",
			spec:    CredentialSpec{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}, MaxTTL: -time.Second},
			wantErr: true,
		},
		{
			name:    "exceeds platform ceiling",
			spec:    CredentialSpec{Required: true, BrokerRef: "vault", Scopes: []string{"repo:write"}, MaxTTL: PlatformMaxCredentialTTL + time.Second},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.spec.Validate()
			if tc.wantErr && !errors.Is(err, ErrCredentialSpecInvalid) {
				t.Fatalf("expected ErrCredentialSpecInvalid, got %v", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestCredentialLeaseRedactionAndValidate(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	const secret = "tok-super-secret-value-12345"
	lease := CredentialLease{
		Ref: CredentialRef{
			Ref:       "cred-ref-1",
			Broker:    "fake-demo",
			Purpose:   "tool-apply:git-rollback",
			Scopes:    []string{"repo:write"},
			IssuedAt:  now,
			ExpiresAt: now.Add(5 * time.Minute),
		},
		Secret: secret,
	}

	data, err := json.Marshal(lease)
	if err != nil {
		t.Fatalf("marshal lease: %v", err)
	}
	if strings.Contains(string(data), secret) {
		t.Fatalf("JSON marshaling leaked secret: %s", data)
	}
	for _, formatted := range []string{
		fmt.Sprintf("%s", lease),
		fmt.Sprintf("%v", lease),
		fmt.Sprintf("%+v", lease),
		fmt.Sprintf("%#v", lease),
	} {
		if strings.Contains(formatted, secret) {
			t.Fatalf("formatting leaked secret: %s", formatted)
		}
		if !strings.Contains(formatted, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in formatted lease: %s", formatted)
		}
	}

	if err := lease.Validate(now, 5*time.Minute); err != nil {
		t.Fatalf("expected valid lease, got %v", err)
	}

	expired := lease
	expired.Ref.ExpiresAt = now.Add(-time.Second)
	if !errors.Is(expired.Validate(now, 5*time.Minute), ErrCredentialExpired) {
		t.Fatalf("expected ErrCredentialExpired for past expiresAt")
	}

	atNow := lease
	atNow.Ref.ExpiresAt = now
	if !errors.Is(atNow.Validate(now, 5*time.Minute), ErrCredentialExpired) {
		t.Fatalf("expected ErrCredentialExpired when expiresAt equals now")
	}

	tooLong := lease
	tooLong.Ref.ExpiresAt = now.Add(10 * time.Minute)
	if !errors.Is(tooLong.Validate(now, 5*time.Minute), ErrCredentialInvalid) {
		t.Fatalf("expected ErrCredentialInvalid when expiresAt exceeds maxTTL")
	}

	missingSecret := lease
	missingSecret.Secret = ""
	if !errors.Is(missingSecret.Validate(now, 5*time.Minute), ErrCredentialInvalid) {
		t.Fatalf("expected ErrCredentialInvalid when secret is empty")
	}

	missingRef := lease
	missingRef.Ref.Ref = ""
	if !errors.Is(missingRef.Validate(now, 5*time.Minute), ErrCredentialInvalid) {
		t.Fatalf("expected ErrCredentialInvalid when ref is empty")
	}
}

func TestBrokerRegistry(t *testing.T) {
	var nilReg *BrokerRegistry
	if _, err := nilReg.Resolve("vault"); !errors.Is(err, ErrBrokerNotRegistered) {
		t.Fatalf("expected ErrBrokerNotRegistered on nil registry, got %v", err)
	}

	b := stubBroker{name: "vault", issue: func(context.Context, CredentialRequest) (CredentialLease, error) {
		return CredentialLease{}, nil
	}}
	reg, err := NewBrokerRegistry(b)
	if err != nil {
		t.Fatalf("NewBrokerRegistry: %v", err)
	}
	if err := reg.Register(b); err == nil {
		t.Fatal("expected duplicate registration error")
	}
	if err := reg.Register(nil); err == nil {
		t.Fatal("expected nil broker registration error")
	}
	if err := reg.Register(stubBroker{name: "  "}); err == nil {
		t.Fatal("expected empty name registration error")
	}
	got, err := reg.Resolve("vault")
	if err != nil || got.Name() != "vault" {
		t.Fatalf("expected resolved vault broker, got %v / %v", got, err)
	}
	if _, err := reg.Resolve("missing"); !errors.Is(err, ErrBrokerNotRegistered) {
		t.Fatalf("expected ErrBrokerNotRegistered for missing broker, got %v", err)
	}
}

func TestBrokeredToolAdapter(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	t.Run("pass through when credential not required", func(t *testing.T) {
		called := false
		adapter := &BrokeredToolAdapter{
			Inner: stubToolAdapter{apply: func(ctx context.Context, in Input, p Proposal) (ApplyResult, error) {
				called = true
				if _, ok := CredentialLeaseFromContext(ctx); ok {
					t.Fatal("unexpected lease on unrequired path")
				}
				return ApplyResult{Revision: "rev-1"}, nil
			}},
		}
		res, err := adapter.Apply(context.Background(), Input{PathRunID: "r1"}, Proposal{})
		if err != nil || !called || res.Revision != "rev-1" || res.CredentialRef != nil {
			t.Fatalf("unexpected result: res=%+v err=%v called=%v", res, err, called)
		}
	})

	t.Run("missing ToolGrant denied before broker", func(t *testing.T) {
		brokerCalled := false
		reg, _ := NewBrokerRegistry(stubBroker{name: "demo", issue: func(context.Context, CredentialRequest) (CredentialLease, error) {
			brokerCalled = true
			return CredentialLease{}, nil
		}})
		adapter := &BrokeredToolAdapter{
			Registry: reg,
			Inner: stubToolAdapter{apply: func(context.Context, Input, Proposal) (ApplyResult, error) {
				t.Fatal("inner Apply must not run")
				return ApplyResult{}, nil
			}},
		}
		res, err := adapter.Apply(context.Background(), Input{
			PathRunID:  "r1",
			Credential: &CredentialSpec{Required: true, BrokerRef: "demo", Scopes: []string{"repo:write"}, MaxTTL: time.Minute},
		}, Proposal{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if brokerCalled || !strings.Contains(res.CredentialDenied, "toolGrant missing") {
			t.Fatalf("expected toolGrant denial before broker call, got res=%+v brokerCalled=%v", res, brokerCalled)
		}
	})

	t.Run("unregistered broker denied fail-closed", func(t *testing.T) {
		reg, _ := NewBrokerRegistry()
		adapter := &BrokeredToolAdapter{
			Registry: reg,
			Inner: stubToolAdapter{apply: func(context.Context, Input, Proposal) (ApplyResult, error) {
				t.Fatal("inner Apply must not run")
				return ApplyResult{}, nil
			}},
		}
		res, err := adapter.Apply(context.Background(), Input{
			PathRunID:  "r1",
			ToolGrant:  "grant-1",
			Credential: &CredentialSpec{Required: true, BrokerRef: "missing", Scopes: []string{"repo:write"}, MaxTTL: time.Minute},
		}, Proposal{})
		if err != nil || !strings.Contains(res.CredentialDenied, ErrBrokerNotRegistered.Error()) {
			t.Fatalf("expected unregistered broker denial, got res=%+v err=%v", res, err)
		}
	})

	t.Run("broker denial and secret scrubbing", func(t *testing.T) {
		const secret = "leaked-in-err-token"
		reg, _ := NewBrokerRegistry(stubBroker{name: "demo", issue: func(context.Context, CredentialRequest) (CredentialLease, error) {
			return CredentialLease{Secret: secret}, fmt.Errorf("%w: rejected %s", ErrCredentialDenied, secret)
		}})
		adapter := &BrokeredToolAdapter{
			Registry: reg,
			Inner: stubToolAdapter{apply: func(context.Context, Input, Proposal) (ApplyResult, error) {
				t.Fatal("inner Apply must not run")
				return ApplyResult{}, nil
			}},
		}
		res, err := adapter.Apply(context.Background(), Input{
			PathRunID:  "r1",
			ToolGrant:  "grant-1",
			Credential: &CredentialSpec{Required: true, BrokerRef: "demo", Scopes: []string{"repo:write"}, MaxTTL: time.Minute},
		}, Proposal{})
		if err != nil || res.CredentialDenied == "" {
			t.Fatalf("expected denial, got res=%+v err=%v", res, err)
		}
		if strings.Contains(res.CredentialDenied, secret) {
			t.Fatalf("denial leaked secret: %q", res.CredentialDenied)
		}
	})

	t.Run("expired lease rejected before inner Apply", func(t *testing.T) {
		const secret = "expired-secret-token"
		reg, _ := NewBrokerRegistry(stubBroker{name: "demo", issue: func(context.Context, CredentialRequest) (CredentialLease, error) {
			return CredentialLease{
				Ref:    CredentialRef{Ref: "cred-exp", Broker: "demo", IssuedAt: now.Add(-2 * time.Minute), ExpiresAt: now.Add(-time.Second)},
				Secret: secret,
			}, nil
		}})
		adapter := &BrokeredToolAdapter{
			Registry: reg,
			Now:      func() time.Time { return now },
			Inner: stubToolAdapter{apply: func(context.Context, Input, Proposal) (ApplyResult, error) {
				t.Fatal("inner Apply must not run with expired lease")
				return ApplyResult{}, nil
			}},
		}
		res, err := adapter.Apply(context.Background(), Input{
			PathRunID:  "r1",
			ToolGrant:  "grant-1",
			Credential: &CredentialSpec{Required: true, BrokerRef: "demo", Scopes: []string{"repo:write"}, MaxTTL: time.Minute},
		}, Proposal{})
		if err != nil || !strings.Contains(res.CredentialDenied, ErrCredentialExpired.Error()) {
			t.Fatalf("expected expired denial, got res=%+v err=%v", res, err)
		}
		if strings.Contains(res.CredentialDenied, secret) {
			t.Fatalf("denial leaked expired secret: %q", res.CredentialDenied)
		}
	})

	t.Run("normal issuance passes lease in context and returns ref only", func(t *testing.T) {
		const secret = "ephemeral-ok-secret-999"
		reg, _ := NewBrokerRegistry(stubBroker{name: "demo", issue: func(_ context.Context, req CredentialRequest) (CredentialLease, error) {
			if req.ToolGrant != "grant-1" || req.Purpose != "tool-apply:git-rollback" {
				t.Fatalf("unexpected request: %+v", req)
			}
			return CredentialLease{
				Ref: CredentialRef{
					Ref:       "cred-ok-1",
					Broker:    "demo",
					Purpose:   req.Purpose,
					Scopes:    req.Scopes,
					IssuedAt:  now,
					ExpiresAt: now.Add(2 * time.Minute),
				},
				Secret: secret,
			}, nil
		}})
		var gotSecret string
		adapter := &BrokeredToolAdapter{
			Registry: reg,
			Now:      func() time.Time { return now },
			Inner: stubToolAdapter{apply: func(ctx context.Context, in Input, p Proposal) (ApplyResult, error) {
				lease, ok := CredentialLeaseFromContext(ctx)
				if !ok {
					t.Fatal("expected CredentialLease in context")
				}
				gotSecret = lease.Secret
				return ApplyResult{Revision: "rev-42"}, nil
			}},
		}
		res, err := adapter.Apply(context.Background(), Input{
			PathRunID:  "r1",
			Tool:       "git-rollback",
			ToolGrant:  "grant-1",
			Credential: &CredentialSpec{Required: true, BrokerRef: "demo", Scopes: []string{"repo:write"}, MaxTTL: 5 * time.Minute},
		}, Proposal{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotSecret != secret {
			t.Fatalf("inner adapter did not receive expected secret")
		}
		if res.CredentialRef == nil || res.CredentialRef.Ref != "cred-ok-1" || res.CredentialDenied != "" {
			t.Fatalf("unexpected ApplyResult: %+v", res)
		}
		raw, _ := json.Marshal(res)
		if strings.Contains(string(raw), secret) {
			t.Fatalf("serialized ApplyResult leaked secret: %s", raw)
		}
	})

	t.Run("inner Apply error scrubs secret", func(t *testing.T) {
		const secret = "inner-err-secret-777"
		reg, _ := NewBrokerRegistry(stubBroker{name: "demo", issue: func(context.Context, CredentialRequest) (CredentialLease, error) {
			return CredentialLease{
				Ref:    CredentialRef{Ref: "cred-ok-2", Broker: "demo", IssuedAt: now, ExpiresAt: now.Add(time.Minute)},
				Secret: secret,
			}, nil
		}})
		adapter := &BrokeredToolAdapter{
			Registry: reg,
			Now:      func() time.Time { return now },
			Inner: stubToolAdapter{apply: func(context.Context, Input, Proposal) (ApplyResult, error) {
				return ApplyResult{}, fmt.Errorf("remote rejected bearer %s", secret)
			}},
		}
		_, err := adapter.Apply(context.Background(), Input{
			PathRunID:  "r1",
			ToolGrant:  "grant-1",
			Credential: &CredentialSpec{Required: true, BrokerRef: "demo", Scopes: []string{"repo:write"}, MaxTTL: time.Minute},
		}, Proposal{})
		if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected scrubbed error, got %v", err)
		}
	})
}
