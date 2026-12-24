// Package broker implements a DEMO-ONLY fake CredentialBroker extension.
//
// WARNING: This package mints synthetic random tokens purely to prove the
// env-kernel Credential Broker contract (pkg/contract, ADR-0006) end to end.
// It is NOT suitable for production secret issuance. Production deployments
// implement the exact same contract.CredentialBroker interface backed by
// Vault, SPIRE/SPIFFE, cloud STS, or an equivalent secret authority outside
// the kernel.
package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"envkernel.io/kernel/pkg/contract"
)

// DefaultBrokerName is the default registry name for FakeBroker.
const DefaultBrokerName = "fake-demo"

// Config configures a demo FakeBroker instance.
type Config struct {
	Name               string
	AllowedScopes      []string
	DeniedPrincipals   []string
	MaxTTL             time.Duration
	Now                func() time.Time
	DenyFunc           func(contract.CredentialRequest) error
	ForceExpiredOffset time.Duration
}

// FakeBroker implements contract.CredentialBroker using synthetic, ephemeral
// demo tokens. It never logs or persists secret values.
type FakeBroker struct {
	name               string
	allowedScopes      map[string]bool
	deniedPrincipals   map[string]bool
	maxTTL             time.Duration
	now                func() time.Time
	denyFunc           func(contract.CredentialRequest) error
	forceExpiredOffset time.Duration
}

var _ contract.CredentialBroker = (*FakeBroker)(nil)

// New creates a new demo FakeBroker.
func New(cfg Config) *FakeBroker {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = DefaultBrokerName
	}
	maxTTL := cfg.MaxTTL
	if maxTTL <= 0 || maxTTL > contract.PlatformMaxCredentialTTL {
		maxTTL = contract.PlatformMaxCredentialTTL
	}
	var allowed map[string]bool
	if len(cfg.AllowedScopes) > 0 {
		allowed = make(map[string]bool, len(cfg.AllowedScopes))
		for _, s := range cfg.AllowedScopes {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				allowed[trimmed] = true
			}
		}
	}
	var denied map[string]bool
	if len(cfg.DeniedPrincipals) > 0 {
		denied = make(map[string]bool, len(cfg.DeniedPrincipals))
		for _, p := range cfg.DeniedPrincipals {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				denied[trimmed] = true
			}
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &FakeBroker{
		name:               name,
		allowedScopes:      allowed,
		deniedPrincipals:   denied,
		maxTTL:             maxTTL,
		now:                nowFn,
		denyFunc:           cfg.DenyFunc,
		forceExpiredOffset: cfg.ForceExpiredOffset,
	}
}

// Name returns the broker registration name.
func (b *FakeBroker) Name() string {
	return b.name
}

// Issue validates the authorized CredentialRequest and returns a short-lived
// synthetic CredentialLease. Errors never contain token material.
func (b *FakeBroker) Issue(ctx context.Context, req contract.CredentialRequest) (contract.CredentialLease, error) {
	if err := ctx.Err(); err != nil {
		return contract.CredentialLease{}, err
	}
	if strings.TrimSpace(req.PathRunID) == "" ||
		strings.TrimSpace(req.ToolGrant) == "" ||
		strings.TrimSpace(req.Tool) == "" ||
		strings.TrimSpace(req.Principal) == "" ||
		strings.TrimSpace(req.Resource) == "" {
		return contract.CredentialLease{}, fmt.Errorf("%w: incomplete credential request metadata", contract.ErrCredentialDenied)
	}
	if len(req.Scopes) == 0 {
		return contract.CredentialLease{}, fmt.Errorf("%w: at least one scope is required", contract.ErrCredentialDenied)
	}
	if req.MaxTTL <= 0 {
		return contract.CredentialLease{}, fmt.Errorf("%w: maxTTL must be positive", contract.ErrCredentialDenied)
	}
	if b.deniedPrincipals[req.Principal] {
		return contract.CredentialLease{}, fmt.Errorf("%w: principal %q denied by broker policy", contract.ErrCredentialDenied, req.Principal)
	}
	for _, scope := range req.Scopes {
		trimmed := strings.TrimSpace(scope)
		if trimmed == "" || trimmed == "*" {
			return contract.CredentialLease{}, fmt.Errorf("%w: scope %q is not allowed", contract.ErrCredentialDenied, scope)
		}
		if b.allowedScopes != nil && !b.allowedScopes[trimmed] {
			return contract.CredentialLease{}, fmt.Errorf("%w: scope %q is not allowed by broker %q", contract.ErrCredentialDenied, trimmed, b.name)
		}
	}
	if b.denyFunc != nil {
		if err := b.denyFunc(req); err != nil {
			return contract.CredentialLease{}, fmt.Errorf("%w: %v", contract.ErrCredentialDenied, err)
		}
	}

	ttl := req.MaxTTL
	if ttl > b.maxTTL {
		ttl = b.maxTTL
	}
	if ttl > contract.PlatformMaxCredentialTTL {
		ttl = contract.PlatformMaxCredentialTTL
	}

	refID, err := randomHex(8)
	if err != nil {
		return contract.CredentialLease{}, fmt.Errorf("generate fake credential ref: %w", err)
	}
	token, err := randomHex(24)
	if err != nil {
		return contract.CredentialLease{}, fmt.Errorf("generate fake demo token: %w", err)
	}

	issuedAt := b.now().UTC()
	expiresAt := issuedAt.Add(ttl)
	if b.forceExpiredOffset != 0 {
		expiresAt = issuedAt.Add(b.forceExpiredOffset)
	}
	purpose := strings.TrimSpace(req.Purpose)
	if purpose == "" {
		purpose = "tool-apply:" + req.Tool
	}

	return contract.CredentialLease{
		Ref: contract.CredentialRef{
			Ref:       "fake-cred-" + refID,
			Broker:    b.name,
			Purpose:   purpose,
			Scopes:    slices.Clone(req.Scopes),
			IssuedAt:  issuedAt,
			ExpiresAt: expiresAt,
		},
		Secret: "fake-demo-tok-" + token,
	}, nil
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
