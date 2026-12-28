package providergate

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/binding"
	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/examples/env-kernel-service-binding/internal/obo"
)

// Config initializes a RiskService instance.
type Config struct {
	ProviderNamespace string
	ExportName        string
	AuditDir          string
	Signer            *obo.Signer
	Now               func() time.Time
}

type cachedResult struct {
	resp model.RiskCheckResponse
}

// RiskService hosts the deterministic risk-check shared service fronted by
// the Provider Boundary Gate.
type RiskService struct {
	providerNS string
	exportName string
	auditDir   string
	signer     *obo.Signer
	now        func() time.Time
	limiter    *Limiter

	mu           sync.RWMutex
	export       model.ServiceExport
	policy       *PolicyBundle
	bindings     map[string]model.BindingSnapshot
	idempotency  map[string]cachedResult
	auditRecords map[string]model.ProviderAuditRecord
	totalReqs    int64
	errorReqs    int64
}

// NewRiskService creates a RiskService with an optional AuditDir for sealing
// independent ProviderAuditRecord JSON files.
func NewRiskService(cfg Config) (*RiskService, error) {
	if cfg.Signer == nil {
		return nil, fmt.Errorf("risk service requires an OBO signer")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if cfg.AuditDir != "" {
		if err := os.MkdirAll(cfg.AuditDir, 0o755); err != nil {
			return nil, fmt.Errorf("create audit dir: %w", err)
		}
	}
	return &RiskService{
		providerNS:   cfg.ProviderNamespace,
		exportName:   cfg.ExportName,
		auditDir:     cfg.AuditDir,
		signer:       cfg.Signer,
		now:          nowFn,
		limiter:      NewLimiter(nowFn),
		bindings:     make(map[string]model.BindingSnapshot),
		idempotency:  make(map[string]cachedResult),
		auditRecords: make(map[string]model.ProviderAuditRecord),
	}, nil
}

// SetExport compiles and atomically replaces the active ServiceExport and
// Provider Cedar policy bundle.
func (s *RiskService) SetExport(exp model.ServiceExport) (string, error) {
	pb, err := CompileExportPolicy(exp)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.providerNS = exp.Namespace
	s.exportName = exp.Name
	exp.Status.ProviderPolicyDigest = pb.Digest
	exp.Status.ServedVersion = exp.Spec.API.Version
	exp.Status.Ready = true
	if exp.Status.Health == "" {
		exp.Status.Health = "Healthy"
	}
	s.export = exp
	s.policy = pb
	return pb.Digest, nil
}

// PutBinding atomically updates the live BindingSnapshot for a Consumer binding.
func (s *RiskService) PutBinding(snap model.BindingSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bindings[snap.Ref()] = snap
}

// PolicyDigest returns the currently active Provider policy digest.
func (s *RiskService) PolicyDigest() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.policy == nil {
		return ""
	}
	return s.policy.Digest
}

// AuditRecord retrieves an independent ProviderAuditRecord by ID.
func (s *RiskService) AuditRecord(id string) (model.ProviderAuditRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.auditRecords[id]
	return rec, ok
}

// ServeHTTP exposes /healthz, /v1/slo, /v1/audit/{id}, /internal/sync, and /v1/risk-check.
func (s *RiskService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/healthz":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	case r.URL.Path == "/v1/slo" && r.Method == http.MethodGet:
		s.handleSLO(w)
	case strings.HasPrefix(r.URL.Path, "/v1/audit/") && r.Method == http.MethodGet:
		s.handleGetAudit(w, r)
	case r.URL.Path == "/internal/sync" && r.Method == http.MethodPut:
		s.handleSync(w, r)
	case r.URL.Path == "/v1/risk-check" && r.Method == http.MethodPost:
		s.handleRiskCheck(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *RiskService) handleSLO(w http.ResponseWriter) {
	s.mu.RLock()
	total, errs := s.totalReqs, s.errorReqs
	digest := ""
	if s.policy != nil {
		digest = s.policy.Digest
	}
	s.mu.RUnlock()

	avail := 100.0
	if total > 0 {
		avail = float64(total-errs) / float64(total) * 100.0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"availability5m":       fmt.Sprintf("%.1f%%", avail),
		"p99LatencyMs":         int64(2),
		"lastCheckedAt":        s.now().UTC().Format(time.RFC3339),
		"providerPolicyDigest": digest,
		"totalRequests":        total,
	})
}

func (s *RiskService) handleGetAudit(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/audit/")
	rec, ok := s.AuditRecord(id)
	if !ok {
		http.Error(w, "audit record not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *RiskService) handleSync(w http.ResponseWriter, r *http.Request) {
	var payload binding.SyncPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&payload); err != nil {
		http.Error(w, fmt.Sprintf("decode sync payload: %v", err), http.StatusBadRequest)
		return
	}
	for _, exp := range payload.Exports {
		if exp.Namespace == s.providerNS && exp.Name == s.exportName {
			if _, err := s.SetExport(exp); err != nil {
				http.Error(w, fmt.Sprintf("compile export policy: %v", err), http.StatusInternalServerError)
				return
			}
		}
	}
	for _, snap := range payload.Bindings {
		if snap.ProviderNamespace == s.providerNS && snap.ExportName == s.exportName {
			s.PutBinding(snap)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"synced": true, "policyDigest": s.PolicyDigest()})
}

func (s *RiskService) handleRiskCheck(w http.ResponseWriter, r *http.Request) {
	start := s.now().UTC()
	var req model.RiskCheckRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request body: %v", err), http.StatusBadRequest)
		return
	}
	req.Operation = strings.TrimPrefix(strings.TrimSpace(req.Operation), "/")
	if req.CorrelationID == "" {
		req.CorrelationID = strings.TrimSpace(r.Header.Get("X-Correlation-ID"))
	}
	if req.CorrelationID == "" {
		req.CorrelationID = "unknown-" + randomID(6)
	}
	itemCount := int64(len(req.Items))
	if itemCount == 0 {
		itemCount = 1
	}

	s.mu.RLock()
	exp := s.export
	pol := s.policy
	s.mu.RUnlock()

	policyDigest := ""
	if pol != nil {
		policyDigest = pol.Digest
	}
	exportVersion := exp.Spec.API.Version
	exportRef := s.providerNS + "/" + s.exportName
	expectedAud := obo.Audience(s.providerNS, s.exportName)

	deny := func(httpStatus int, reasonCode, detail string, claims *obo.Claims, snap *model.BindingSnapshot, retryAfter int64) {
		s.mu.Lock()
		s.totalReqs++
		if httpStatus >= 500 {
			s.errorReqs++
		}
		s.mu.Unlock()

		rec := model.ProviderAuditRecord{
			ProviderEvidenceID:   "prov-ev-" + randomID(8),
			ProviderProject:      s.providerNS,
			ServiceExport:        s.exportName,
			ExportVersion:        exportVersion,
			CorrelationID:        req.CorrelationID,
			Operation:            req.Operation,
			ItemCount:            itemCount,
			Decision:             "Deny",
			ReasonCode:           reasonCode,
			Detail:               detail,
			ProviderPolicyDigest: policyDigest,
			DecidedAt:            start.Format(time.RFC3339),
		}
		if claims != nil {
			rec.ConsumerProject = claims.Sub
			rec.BindingRef = claims.BindingRef
			rec.BindingDigest = claims.BindingDigest
			rec.ActorExecutor = claims.Act
			rec.OnBehalfOfAgent = claims.Obo
			rec.PathRunID = claims.PathRunID
			rec.CredentialRef = claims.CredRef
		}
		if snap != nil && rec.BindingDigest == "" {
			rec.BindingDigest = snap.BindingDigest
		}
		receipt := s.sealAudit(rec)
		if retryAfter > 0 {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
		}
		writeJSON(w, httpStatus, model.RiskCheckResponse{
			Allowed:           false,
			RetryAfterSeconds: retryAfter,
			Message:           detail,
			Receipt:           receipt,
		})
	}

	// Step 1: Verify short-lived OBO token signature, audience, expiry, and scope.
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(authHdr, "Bearer ") {
		deny(http.StatusUnauthorized, "MissingOBOToken", "Authorization Bearer OBO token is required", nil, nil, 0)
		return
	}
	rawToken := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
	claims, err := s.signer.Verify(rawToken, expectedAud, start)
	if err != nil {
		deny(http.StatusUnauthorized, "InvalidOBOToken", err.Error(), nil, nil, 0)
		return
	}
	if !slices.Contains(claims.Scopes, req.Operation) {
		deny(http.StatusForbidden, "ScopeDenied", fmt.Sprintf("OBO token does not authorize operation %q", req.Operation), &claims, nil, 0)
		return
	}

	// Step 2: Real-time ServiceBinding liveness check (never rely on token TTL alone).
	s.mu.RLock()
	snap, found := s.bindings[claims.BindingRef]
	s.mu.RUnlock()
	if !found {
		deny(http.StatusForbidden, "BindingNotFound", fmt.Sprintf("ServiceBinding %s is not registered on provider", claims.BindingRef), &claims, nil, 0)
		return
	}
	if live, reason := binding.IsSnapshotLive(snap, start); !live {
		deny(http.StatusForbidden, reason, fmt.Sprintf("ServiceBinding %s rejected (%s)", claims.BindingRef, reason), &claims, &snap, 0)
		return
	}
	if !slices.Contains(snap.EffectiveOperations, req.Operation) {
		deny(http.StatusForbidden, "OperationNotBound", fmt.Sprintf("operation %q is not included in binding %s", req.Operation, claims.BindingRef), &claims, &snap, 0)
		return
	}

	// Step 3: Local Provider Cedar policy evaluation (fail-closed; never leak source).
	if pol == nil {
		deny(http.StatusForbidden, "ProviderPolicyMissing", "provider policy bundle not loaded", &claims, &snap, 0)
		return
	}
	allowed, reasonCode := pol.Evaluate(claims.Obo, exportRef, req.Operation, itemCount)
	if !allowed {
		deny(http.StatusForbidden, reasonCode, fmt.Sprintf("provider boundary gate denied operation %q", req.Operation), &claims, &snap, 0)
		return
	}

	// Idempotent replay check before consuming quota or re-executing.
	idemKey := claims.BindingRef + "|" + req.CorrelationID
	s.mu.RLock()
	prev, exists := s.idempotency[idemKey]
	s.mu.RUnlock()
	if exists {
		dup := prev.resp
		dup.Duplicate = true
		writeJSON(w, http.StatusOK, dup)
		return
	}

	// Step 4: Authoritative per-binding quota / rate limit check.
	ok, retryAfter, release := s.limiter.Acquire(claims.BindingRef, snap.EffectiveQuota)
	if !ok {
		deny(http.StatusTooManyRequests, "QuotaExceeded",
			fmt.Sprintf("binding %s exceeded quota (%d rpm / %d concurrent)", claims.BindingRef, snap.EffectiveQuota.RequestsPerMinute, snap.EffectiveQuota.MaxConcurrent),
			&claims, &snap, retryAfter)
		return
	}
	defer release()

	// Step 5: Deterministic risk-check business logic.
	verdict := "ApprovedForChange"
	ticketID := ""
	score := int64(18)
	if req.Operation == "ops/freeze-override" {
		verdict = "OverrideGranted"
		score = 62
		sum := sha256.Sum256([]byte(idemKey))
		ticketID = "OVR-" + strings.ToUpper(hex.EncodeToString(sum[:4]))
	}

	// Step 6: Seal independent ProviderAuditRecord and return ProviderReceipt.
	s.mu.Lock()
	s.totalReqs++
	s.mu.Unlock()

	rec := model.ProviderAuditRecord{
		ProviderEvidenceID:   "prov-ev-" + randomID(8),
		ProviderProject:      s.providerNS,
		ServiceExport:        s.exportName,
		ExportVersion:        exportVersion,
		ConsumerProject:      claims.Sub,
		BindingRef:           claims.BindingRef,
		BindingDigest:        snap.BindingDigest,
		ActorExecutor:        claims.Act,
		OnBehalfOfAgent:      claims.Obo,
		PathRunID:            claims.PathRunID,
		CorrelationID:        req.CorrelationID,
		CredentialRef:        claims.CredRef,
		Operation:            req.Operation,
		ItemCount:            itemCount,
		Decision:             "Allow",
		ReasonCode:           "OK",
		Detail:               verdict,
		ProviderPolicyDigest: policyDigest,
		DecidedAt:            start.Format(time.RFC3339),
	}
	receipt := s.sealAudit(rec)

	resp := model.RiskCheckResponse{
		Allowed:   true,
		Verdict:   verdict,
		TicketID:  ticketID,
		RiskScore: score,
		Duplicate: false,
		Message:   fmt.Sprintf("%s for %s", verdict, req.Operation),
		Receipt:   receipt,
	}

	s.mu.Lock()
	s.idempotency[idemKey] = cachedResult{resp: resp}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, resp)
}

func (s *RiskService) sealAudit(rec model.ProviderAuditRecord) model.ProviderReceipt {
	// Compute digest over record body before attaching ProviderEvidenceDigest.
	rec.ProviderEvidenceDigest = ""
	digest := model.CanonicalSHA256(rec)
	rec.ProviderEvidenceDigest = digest

	s.mu.Lock()
	s.auditRecords[rec.ProviderEvidenceID] = rec
	s.mu.Unlock()

	if s.auditDir != "" {
		raw, err := json.MarshalIndent(rec, "", "  ")
		if err == nil {
			_ = os.WriteFile(filepath.Join(s.auditDir, rec.ProviderEvidenceID+".json"), raw, 0o644)
		}
	}

	return model.ProviderReceipt{
		ProviderProject:        rec.ProviderProject,
		ServiceExport:          rec.ServiceExport,
		ExportVersion:          rec.ExportVersion,
		BindingRef:             rec.BindingRef,
		BindingDigest:          rec.BindingDigest,
		CorrelationID:          rec.CorrelationID,
		CredentialRef:          rec.CredentialRef,
		ProviderEvidenceID:     rec.ProviderEvidenceID,
		ProviderEvidenceDigest: rec.ProviderEvidenceDigest,
		ProviderPolicyDigest:   rec.ProviderPolicyDigest,
		Decision:               rec.Decision,
		ReasonCode:             rec.ReasonCode,
		DecidedAt:              rec.DecidedAt,
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randomID(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
