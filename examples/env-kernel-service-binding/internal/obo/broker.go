package obo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/binding"
	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/kernel/pkg/contract"
)

// DefaultBrokerName is the registered broker name referenced by ToolAdapter.spec.credential.brokerRef.
const DefaultBrokerName = "obo-service-binding"

// BindingLookup retrieves the current BindingSnapshot for a Consumer binding.
type BindingLookup interface {
	LookupBinding(ctx context.Context, consumerNS, bindingName string) (model.BindingSnapshot, bool, error)
}

// MemoryBindingLookup is an in-memory BindingLookup used by unit tests and --local mode.
type MemoryBindingLookup struct {
	mu    sync.RWMutex
	items map[string]model.BindingSnapshot
}

// NewMemoryBindingLookup constructs an empty MemoryBindingLookup.
func NewMemoryBindingLookup() *MemoryBindingLookup {
	return &MemoryBindingLookup{items: make(map[string]model.BindingSnapshot)}
}

// Put stores or updates a BindingSnapshot.
func (m *MemoryBindingLookup) Put(s model.BindingSnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[s.Ref()] = s
}

// LookupBinding returns the current snapshot for consumerNS/bindingName.
func (m *MemoryBindingLookup) LookupBinding(_ context.Context, consumerNS, bindingName string) (model.BindingSnapshot, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.items[consumerNS+"/"+bindingName]
	return s, ok, nil
}

// HTTPBindingLookup queries the extension controller's read-only binding endpoint.
// It uses no Kubernetes token so the Executor stays strictly tokenless.
type HTTPBindingLookup struct {
	BaseURL string
	Client  *http.Client
}

// LookupBinding fetches GET <BaseURL>/v1/bindings/<consumerNS>/<bindingName>.
func (h *HTTPBindingLookup) LookupBinding(ctx context.Context, consumerNS, bindingName string) (model.BindingSnapshot, bool, error) {
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	u := strings.TrimRight(h.BaseURL, "/") + "/v1/bindings/" + consumerNS + "/" + bindingName
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return model.BindingSnapshot{}, false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return model.BindingSnapshot{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return model.BindingSnapshot{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return model.BindingSnapshot{}, false, fmt.Errorf("binding lookup HTTP %d", resp.StatusCode)
	}
	var snap model.BindingSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		return model.BindingSnapshot{}, false, err
	}
	return snap, true, nil
}

// BrokerConfig configures an OBO CredentialBroker instance.
type BrokerConfig struct {
	Name              string
	Issuer            string
	ExecutorIdentity  string
	ConsumerNamespace string
	BindingName       string
	MaxTTL            time.Duration
	Signer            *Signer
	Lookup            BindingLookup
	Now               func() time.Time
}

// Broker implements contract.CredentialBroker by verifying live ServiceBinding
// state and issuing short-lived (TTL <= 5m) OBO delegation tokens.
type Broker struct {
	name              string
	issuer            string
	executorIdentity  string
	consumerNamespace string
	bindingName       string
	maxTTL            time.Duration
	signer            *Signer
	lookup            BindingLookup
	now               func() time.Time
}

var _ contract.CredentialBroker = (*Broker)(nil)

// NewBroker constructs a Broker.
func NewBroker(cfg BrokerConfig) *Broker {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = DefaultBrokerName
	}
	issuer := strings.TrimSpace(cfg.Issuer)
	if issuer == "" {
		issuer = "env-kernel-service-binding-broker"
	}
	maxTTL := cfg.MaxTTL
	if maxTTL <= 0 || maxTTL > MaxOBOTTL {
		maxTTL = MaxOBOTTL
	}
	if maxTTL > contract.PlatformMaxCredentialTTL {
		maxTTL = contract.PlatformMaxCredentialTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Broker{
		name:              name,
		issuer:            issuer,
		executorIdentity:  strings.TrimSpace(cfg.ExecutorIdentity),
		consumerNamespace: strings.TrimSpace(cfg.ConsumerNamespace),
		bindingName:       strings.TrimSpace(cfg.BindingName),
		maxTTL:            maxTTL,
		signer:            cfg.Signer,
		lookup:            cfg.Lookup,
		now:               nowFn,
	}
}

// Name returns the broker registration name.
func (b *Broker) Name() string { return b.name }

// Issue enforces live ServiceBinding authorization and returns an ephemeral
// CredentialLease holding a signed OBO token strictly in Secret (json:"-").
func (b *Broker) Issue(ctx context.Context, req contract.CredentialRequest) (contract.CredentialLease, error) {
	if err := ctx.Err(); err != nil {
		return contract.CredentialLease{}, err
	}
	if b.signer == nil || b.lookup == nil {
		return contract.CredentialLease{}, fmt.Errorf("%w: broker not initialized", contract.ErrCredentialDenied)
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
	for _, sc := range req.Scopes {
		trimmed := strings.TrimSpace(sc)
		if trimmed == "" || trimmed == "*" {
			return contract.CredentialLease{}, fmt.Errorf("%w: scope %q is not allowed", contract.ErrCredentialDenied, sc)
		}
	}

	consumerNS := b.consumerNamespace
	if consumerNS == "" {
		if idx := strings.Index(req.Principal, "/"); idx > 0 {
			consumerNS = req.Principal[:idx]
		}
	}
	bindingName := b.bindingName
	if consumerNS == "" || bindingName == "" {
		return contract.CredentialLease{}, fmt.Errorf("%w: consumer binding reference not configured", contract.ErrCredentialDenied)
	}

	snap, found, err := b.lookup.LookupBinding(ctx, consumerNS, bindingName)
	if err != nil {
		return contract.CredentialLease{}, fmt.Errorf("%w: binding lookup failed: %v", contract.ErrCredentialDenied, err)
	}
	if !found {
		return contract.CredentialLease{}, fmt.Errorf("%w: ServiceBinding %s/%s not found", contract.ErrCredentialDenied, consumerNS, bindingName)
	}
	now := b.now().UTC()
	if live, reason := binding.IsSnapshotLive(snap, now); !live {
		return contract.CredentialLease{}, fmt.Errorf("%w: ServiceBinding %s is not live (%s)", contract.ErrCredentialDenied, snap.Ref(), reason)
	}
	for _, sc := range req.Scopes {
		trimmed := strings.TrimSpace(sc)
		if !slices.Contains(snap.EffectiveOperations, trimmed) {
			return contract.CredentialLease{}, fmt.Errorf("%w: scope %q is not bound on %s", contract.ErrCredentialDenied, trimmed, snap.Ref())
		}
	}

	ttl := req.MaxTTL
	if ttl > b.maxTTL {
		ttl = b.maxTTL
	}
	if ttl > MaxOBOTTL {
		ttl = MaxOBOTTL
	}
	if ttl > contract.PlatformMaxCredentialTTL {
		ttl = contract.PlatformMaxCredentialTTL
	}

	refHex, err := randomHex(8)
	if err != nil {
		return contract.CredentialLease{}, fmt.Errorf("generate credential ref: %w", err)
	}
	jtiHex, err := randomHex(8)
	if err != nil {
		return contract.CredentialLease{}, fmt.Errorf("generate jti: %w", err)
	}
	credRef := "obo-cred-" + refHex
	expiresAt := now.Add(ttl)

	executorID := b.executorIdentity
	if executorID == "" {
		executorID = "executor:" + consumerNS + "/" + req.ToolAdapter
	}

	token, err := b.signer.Sign(Claims{
		Iss:           b.issuer,
		Aud:           Audience(snap.ProviderNamespace, snap.ExportName),
		Act:           executorID,
		Obo:           req.Principal,
		Sub:           consumerNS,
		BindingRef:    snap.Ref(),
		BindingDigest: snap.BindingDigest,
		PathRunID:     req.PathRunID,
		ToolGrant:     req.ToolGrant,
		CredRef:       credRef,
		Scopes:        slices.Clone(req.Scopes),
		Iat:           now.Unix(),
		Exp:           expiresAt.Unix(),
		Jti:           jtiHex,
	})
	if err != nil {
		return contract.CredentialLease{}, fmt.Errorf("%w: sign obo token failed", contract.ErrCredentialDenied)
	}

	purpose := strings.TrimSpace(req.Purpose)
	if purpose == "" {
		purpose = "service-binding:" + snap.ProviderNamespace + "/" + snap.ExportName
	}

	return contract.CredentialLease{
		Ref: contract.CredentialRef{
			Ref:       credRef,
			Broker:    b.name,
			Purpose:   purpose,
			Scopes:    slices.Clone(req.Scopes),
			IssuedAt:  now,
			ExpiresAt: expiresAt,
		},
		Secret: token,
	}, nil
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
