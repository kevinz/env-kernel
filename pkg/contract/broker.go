package contract

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// PlatformMaxCredentialTTL is the platform baseline upper bound on any
// broker-issued credential lease. Project or ToolAdapter declarations may
// only tighten this ceiling, never relax it.
const PlatformMaxCredentialTTL = 15 * time.Minute

var (
	ErrBrokerNotRegistered   = errors.New("credential broker not registered")
	ErrCredentialDenied      = errors.New("credential request denied")
	ErrCredentialExpired     = errors.New("credential lease expired")
	ErrCredentialInvalid     = errors.New("credential lease invalid")
	ErrCredentialSpecInvalid = errors.New("credential requirement invalid")
)

// CredentialSpec is the domain-free credential requirement resolved from a
// platform-managed ToolAdapter registration and carried in contract.Input.
// Submitter inputs never populate or widen these fields.
type CredentialSpec struct {
	Required  bool          `json:"required"`
	BrokerRef string        `json:"brokerRef,omitempty"`
	Scopes    []string      `json:"scopes,omitempty"`
	MaxTTL    time.Duration `json:"maxTTL,omitempty"`
	Purpose   string        `json:"purpose,omitempty"`
}

// Validate checks platform baseline constraints on a CredentialSpec.
// When Required is false, validation succeeds immediately so existing
// non-credentialed tool paths remain unchanged.
func (s CredentialSpec) Validate() error {
	if !s.Required {
		return nil
	}
	if strings.TrimSpace(s.BrokerRef) == "" {
		return fmt.Errorf("%w: brokerRef is required", ErrCredentialSpecInvalid)
	}
	if len(s.Scopes) == 0 {
		return fmt.Errorf("%w: at least one scope is required", ErrCredentialSpecInvalid)
	}
	for _, scope := range s.Scopes {
		trimmed := strings.TrimSpace(scope)
		if trimmed == "" {
			return fmt.Errorf("%w: empty scope is not allowed", ErrCredentialSpecInvalid)
		}
		if trimmed == "*" {
			return fmt.Errorf("%w: wildcard scope %q is not allowed", ErrCredentialSpecInvalid, scope)
		}
	}
	if s.MaxTTL <= 0 {
		return fmt.Errorf("%w: maxTTL must be positive", ErrCredentialSpecInvalid)
	}
	if s.MaxTTL > PlatformMaxCredentialTTL {
		return fmt.Errorf("%w: maxTTL %s exceeds platform ceiling %s", ErrCredentialSpecInvalid, s.MaxTTL, PlatformMaxCredentialTTL)
	}
	return nil
}

// CredentialRequest is sent by the Executor to a registered CredentialBroker
// after ToolGrant authorization and Cedar Gate approval.
type CredentialRequest struct {
	PathRunID   string
	ToolGrant   string
	Tool        string
	ToolAdapter string
	Principal   string
	Resource    string
	Environment string
	BrokerRef   string
	Scopes      []string
	MaxTTL      time.Duration
	Purpose     string
}

// CredentialRef is the non-secret audit metadata recorded in workflow
// history and sealed EvidenceBundle JSON. It must never hold secret values.
type CredentialRef struct {
	Ref       string    `json:"ref"`
	Broker    string    `json:"broker"`
	Purpose   string    `json:"purpose,omitempty"`
	Scopes    []string  `json:"scopes,omitempty"`
	IssuedAt  time.Time `json:"issuedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// CredentialLease carries the non-secret audit reference plus the ephemeral
// secret value delivered strictly in-process to the Executor. Secret is
// excluded from JSON serialization and redacted by String and GoString.
type CredentialLease struct {
	Ref    CredentialRef `json:"ref"`
	Secret string        `json:"-"`
}

// String redacts Secret so formatted logs cannot leak credential material.
func (l CredentialLease) String() string {
	return fmt.Sprintf("CredentialLease{ref=%q broker=%q purpose=%q expiresAt=%s secret=[REDACTED]}",
		l.Ref.Ref, l.Ref.Broker, l.Ref.Purpose, l.Ref.ExpiresAt.UTC().Format(time.RFC3339))
}

// GoString redacts Secret for %#v formatting.
func (l CredentialLease) GoString() string {
	return l.String()
}

// Validate checks that a lease is structurally complete, non-expired at now,
// and does not exceed the effective TTL ceiling min(maxTTL, PlatformMaxCredentialTTL).
func (l CredentialLease) Validate(now time.Time, maxTTL time.Duration) error {
	if strings.TrimSpace(l.Ref.Ref) == "" {
		return fmt.Errorf("%w: empty credential ref", ErrCredentialInvalid)
	}
	if strings.TrimSpace(l.Ref.Broker) == "" {
		return fmt.Errorf("%w: empty credential broker name", ErrCredentialInvalid)
	}
	if l.Secret == "" {
		return fmt.Errorf("%w: empty credential secret", ErrCredentialInvalid)
	}
	if l.Ref.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: missing expiresAt", ErrCredentialInvalid)
	}
	if !l.Ref.ExpiresAt.After(now) {
		return fmt.Errorf("%w: ref=%s expired at %s", ErrCredentialExpired, l.Ref.Ref, l.Ref.ExpiresAt.UTC().Format(time.RFC3339))
	}
	ceiling := PlatformMaxCredentialTTL
	if maxTTL > 0 && maxTTL < ceiling {
		ceiling = maxTTL
	}
	// Allow 1s skew tolerance for clock rounding between broker and executor.
	if l.Ref.ExpiresAt.After(now.Add(ceiling + time.Second)) {
		return fmt.Errorf("%w: ref=%s expiresAt %s exceeds ceiling %s",
			ErrCredentialInvalid, l.Ref.Ref, l.Ref.ExpiresAt.UTC().Format(time.RFC3339), ceiling)
	}
	return nil
}

// CredentialBroker is the extension contract for issuing short-lived, scoped
// credentials to an Executor. The kernel never mints production secrets;
// Vault, SPIRE/SPIFFE, or cloud STS extensions implement this interface.
type CredentialBroker interface {
	Name() string
	Issue(ctx context.Context, req CredentialRequest) (CredentialLease, error)
}

// BrokerRegistry stores registered CredentialBroker extensions inside an
// Executor process, mirroring the ToolAdapter registration boundary.
type BrokerRegistry struct {
	mu      sync.RWMutex
	brokers map[string]CredentialBroker
}

// NewBrokerRegistry constructs a registry pre-populated with brokers.
func NewBrokerRegistry(brokers ...CredentialBroker) (*BrokerRegistry, error) {
	r := &BrokerRegistry{brokers: make(map[string]CredentialBroker, len(brokers))}
	for _, b := range brokers {
		if err := r.Register(b); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Register adds a broker by Name. Nil, unnamed, and duplicate registrations
// are rejected.
func (r *BrokerRegistry) Register(b CredentialBroker) error {
	if b == nil {
		return errors.New("cannot register nil credential broker")
	}
	name := strings.TrimSpace(b.Name())
	if name == "" {
		return errors.New("cannot register credential broker with empty name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.brokers == nil {
		r.brokers = make(map[string]CredentialBroker)
	}
	if _, exists := r.brokers[name]; exists {
		return fmt.Errorf("credential broker %q already registered", name)
	}
	r.brokers[name] = b
	return nil
}

// Resolve returns the registered broker for name, or ErrBrokerNotRegistered.
// A nil registry is treated as empty (fail-closed).
func (r *BrokerRegistry) Resolve(name string) (CredentialBroker, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: %q", ErrBrokerNotRegistered, name)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.brokers[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrBrokerNotRegistered, name)
	}
	return b, nil
}

type credentialLeaseContextKey struct{}

// WithCredentialLease attaches an ephemeral CredentialLease to ctx for
// in-process consumption by a ToolAdapter implementation inside the Executor.
func WithCredentialLease(ctx context.Context, lease CredentialLease) context.Context {
	return context.WithValue(ctx, credentialLeaseContextKey{}, lease)
}

// CredentialLeaseFromContext retrieves the CredentialLease attached by
// BrokeredToolAdapter. Callers must never log or serialize lease.Secret.
func CredentialLeaseFromContext(ctx context.Context) (CredentialLease, bool) {
	if ctx == nil {
		return CredentialLease{}, false
	}
	lease, ok := ctx.Value(credentialLeaseContextKey{}).(CredentialLease)
	return lease, ok
}

// BrokeredToolAdapter wraps a ToolAdapter inside the Executor process to
// enforce CredentialBroker issuance, expiry validation, and secret scrubbing
// before invoking Inner.Apply. When Input.Credential is nil or Required is
// false, calls pass through unchanged.
type BrokeredToolAdapter struct {
	Inner    ToolAdapter
	Registry *BrokerRegistry
	Now      func() time.Time
}

var _ ToolAdapter = (*BrokeredToolAdapter)(nil)

func scrubSecret(msg, secret string) string {
	if secret == "" || msg == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[REDACTED]")
}

func (a *BrokeredToolAdapter) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Apply resolves the declared CredentialBroker, issues and validates a
// short-lived lease, attaches it to the in-process context, and invokes
// Inner.Apply. Only non-secret CredentialRef metadata or a CredentialDenied
// reason leaves the Executor.
func (a *BrokeredToolAdapter) Apply(ctx context.Context, in Input, p Proposal) (ApplyResult, error) {
	if a.Inner == nil {
		return ApplyResult{}, errors.New("brokered tool adapter inner adapter is nil")
	}
	if in.Credential == nil || !in.Credential.Required {
		return a.Inner.Apply(ctx, in, p)
	}
	if strings.TrimSpace(in.ToolGrant) == "" {
		return ApplyResult{CredentialDenied: "toolGrant missing: credential broker requires prior ToolGrant authorization"}, nil
	}
	if err := in.Credential.Validate(); err != nil {
		return ApplyResult{CredentialDenied: err.Error()}, nil
	}
	broker, err := a.Registry.Resolve(in.Credential.BrokerRef)
	if err != nil {
		return ApplyResult{CredentialDenied: err.Error()}, nil
	}
	purpose := in.Credential.Purpose
	if strings.TrimSpace(purpose) == "" {
		purpose = "tool-apply:" + in.Tool
	}
	req := CredentialRequest{
		PathRunID:   in.PathRunID,
		ToolGrant:   in.ToolGrant,
		Tool:        in.Tool,
		ToolAdapter: in.ToolAdapter,
		Principal:   in.Principal,
		Resource:    in.Resource,
		Environment: in.Environment,
		BrokerRef:   in.Credential.BrokerRef,
		Scopes:      slices.Clone(in.Credential.Scopes),
		MaxTTL:      in.Credential.MaxTTL,
		Purpose:     purpose,
	}
	lease, err := broker.Issue(ctx, req)
	if err != nil {
		return ApplyResult{CredentialDenied: "broker error: " + scrubSecret(err.Error(), lease.Secret)}, nil
	}
	if err := lease.Validate(a.now(), in.Credential.MaxTTL); err != nil {
		return ApplyResult{CredentialDenied: scrubSecret(err.Error(), lease.Secret)}, nil
	}
	execCtx := WithCredentialLease(ctx, lease)
	res, err := a.Inner.Apply(execCtx, in, p)
	if err != nil {
		return ApplyResult{}, errors.New(scrubSecret(err.Error(), lease.Secret))
	}
	refCopy := lease.Ref
	refCopy.Scopes = slices.Clone(lease.Ref.Scopes)
	res.CredentialRef = &refCopy
	res.CredentialDenied = ""
	return res, nil
}

// Verify delegates directly to Inner.Verify.
func (a *BrokeredToolAdapter) Verify(ctx context.Context, in Input, p Proposal, apply ApplyResult) (VerifyResult, error) {
	if a.Inner == nil {
		return VerifyResult{}, errors.New("brokered tool adapter inner adapter is nil")
	}
	return a.Inner.Verify(ctx, in, p, apply)
}

// Compensate delegates directly to Inner.Compensate.
func (a *BrokeredToolAdapter) Compensate(ctx context.Context, in Input, p Proposal, apply ApplyResult, verify VerifyResult) (CompensateResult, error) {
	if a.Inner == nil {
		return CompensateResult{}, errors.New("brokered tool adapter inner adapter is nil")
	}
	return a.Inner.Compensate(ctx, in, p, apply, verify)
}
