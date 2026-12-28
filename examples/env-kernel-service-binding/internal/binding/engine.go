// Package binding implements the ServiceExport / ServiceBinding /
// ServiceBindingApproval reconciliation engine, anti-self-approval validation,
// binding digest computation, and core ResourceBinding(SharedProvider) projection.
package binding

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/model"
)

var (
	// ErrInvalidTransition indicates a forbidden ServiceBindingApproval state change.
	ErrInvalidTransition = errors.New("invalid ServiceBindingApproval transition")
	// ErrSelfApproval indicates an attempt to approve/reject one's own binding request.
	ErrSelfApproval = errors.New("self-approval is forbidden")
	// ErrImmutableField indicates modification of an immutable approval identity field.
	ErrImmutableField = errors.New("ServiceBindingApproval identity fields are immutable")
)

func riskRank(r string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "low":
		return 1, true
	case "medium":
		return 2, true
	case "high":
		return 3, true
	case "critical":
		return 4, true
	default:
		return 0, false
	}
}

func normalizeRisk(r string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "low":
		return "Low", true
	case "medium":
		return "Medium", true
	case "high":
		return "High", true
	case "critical":
		return "Critical", true
	default:
		return "", false
	}
}

func maxRisk(a, b string) string {
	ra, oka := riskRank(a)
	rb, okb := riskRank(b)
	switch {
	case oka && okb:
		if rb > ra {
			n, _ := normalizeRisk(b)
			return n
		}
		n, _ := normalizeRisk(a)
		return n
	case oka:
		n, _ := normalizeRisk(a)
		return n
	case okb:
		n, _ := normalizeRisk(b)
		return n
	default:
		return "High"
	}
}

// ValidateApprovalTransition enforces the same separation-of-duties and
// immutability invariants expressed in the ServiceBindingApproval Admission CEL.
func ValidateApprovalTransition(oldObj, newObj model.ServiceBindingApproval, actorUser string) error {
	if oldObj.Spec.BindingRef != newObj.Spec.BindingRef ||
		oldObj.Spec.ExportName != newObj.Spec.ExportName ||
		oldObj.Spec.RequestedBy != newObj.Spec.RequestedBy ||
		oldObj.Spec.RequestedByNamespace != newObj.Spec.RequestedByNamespace ||
		!slices.Equal(oldObj.Spec.RequestedOperations, newObj.Spec.RequestedOperations) ||
		oldObj.Spec.RequestedQuota != newObj.Spec.RequestedQuota {
		return ErrImmutableField
	}

	oldDec := oldObj.Spec.Decision
	newDec := newObj.Spec.Decision

	if newDec == model.ApprovalPending && strings.TrimSpace(newObj.Spec.DecidedBy) != "" {
		return fmt.Errorf("%w: decidedBy must be empty while decision is Pending", ErrInvalidTransition)
	}

	// No state change: spec must remain identical once decided.
	if oldDec == newDec {
		if oldDec != model.ApprovalPending &&
			(oldObj.Spec.DecidedBy != newObj.Spec.DecidedBy || oldObj.Spec.Reason != newObj.Spec.Reason) {
			return fmt.Errorf("%w: decided ServiceBindingApproval cannot alter decidedBy or reason without transitioning", ErrInvalidTransition)
		}
		return nil
	}

	// Terminal states cannot be resurrected.
	if oldDec == model.ApprovalRejected || oldDec == model.ApprovalRevoked {
		return fmt.Errorf("%w: decision %s is terminal and cannot transition to %s", ErrInvalidTransition, oldDec, newDec)
	}

	switch oldDec {
	case model.ApprovalPending:
		if newDec != model.ApprovalApproved && newDec != model.ApprovalRejected {
			return fmt.Errorf("%w: Pending can only transition to Approved or Rejected (got %s)", ErrInvalidTransition, newDec)
		}
	case model.ApprovalApproved:
		if newDec != model.ApprovalRevoked {
			return fmt.Errorf("%w: Approved can only transition to Revoked (got %s)", ErrInvalidTransition, newDec)
		}
	default:
		return fmt.Errorf("%w: unknown prior decision %q", ErrInvalidTransition, oldDec)
	}

	decidedBy := strings.TrimSpace(newObj.Spec.DecidedBy)
	if decidedBy == "" {
		return fmt.Errorf("%w: decidedBy is required when transitioning %s -> %s", ErrInvalidTransition, oldDec, newDec)
	}
	if decidedBy != actorUser {
		return fmt.Errorf("%w: decidedBy %q must equal requesting user %q", ErrInvalidTransition, decidedBy, actorUser)
	}

	// Anti-self-approval: blocks matching username AND matching ServiceAccount
	// identity in either the consumer namespace or the provider namespace.
	if oldDec == model.ApprovalPending {
		if decidedBy == oldObj.Spec.RequestedBy {
			return fmt.Errorf("%w: decidedBy %q equals requestedBy %q", ErrSelfApproval, decidedBy, oldObj.Spec.RequestedBy)
		}
		consumerSA := "system:serviceaccount:" + oldObj.Spec.RequestedByNamespace + ":" + oldObj.Spec.RequestedBy
		providerSA := "system:serviceaccount:" + oldObj.Namespace + ":" + oldObj.Spec.RequestedBy
		if actorUser == consumerSA || actorUser == providerSA {
			return fmt.Errorf("%w: service account %q cannot approve its own request", ErrSelfApproval, actorUser)
		}
	}
	return nil
}

// ComputeProviderPolicyDigest hashes the Provider's active API operations and
// policyBaseline tightening rules deterministically.
func ComputeProviderPolicyDigest(exp model.ServiceExport) string {
	ops := make([]string, 0, len(exp.Spec.API.Operations))
	for _, op := range exp.Spec.API.Operations {
		ops = append(ops, strings.TrimSpace(op.Path))
	}
	sort.Strings(ops)

	forbids := make([]string, 0, len(exp.Spec.PolicyBaseline.ForbidOperations))
	for _, op := range exp.Spec.PolicyBaseline.ForbidOperations {
		trimmed := strings.TrimSpace(op)
		if trimmed != "" {
			forbids = append(forbids, trimmed)
		}
	}
	sort.Strings(forbids)

	return model.CanonicalSHA256(struct {
		Provider           string   `json:"provider"`
		Export             string   `json:"export"`
		Version            string   `json:"version"`
		Operations         []string `json:"operations"`
		ForbidOperations   []string `json:"forbidOperations"`
		MaxItemsPerRequest int64    `json:"maxItemsPerRequest"`
	}{
		Provider:           exp.Namespace,
		Export:             exp.Name,
		Version:            exp.Spec.API.Version,
		Operations:         ops,
		ForbidOperations:   forbids,
		MaxItemsPerRequest: exp.Spec.PolicyBaseline.MaxItemsPerRequest,
	})
}

// ComputeBindingDigest hashes the negotiated binding contract (export/binding
// generations, effective operations, quota, and current Provider policy digest).
func ComputeBindingDigest(exp model.ServiceExport, b model.ServiceBinding, effOps []string, effQuota model.QuotaSpec, policyDigest string) string {
	sortedOps := slices.Clone(effOps)
	sort.Strings(sortedOps)
	return model.CanonicalSHA256(struct {
		ProviderNS       string          `json:"providerNS"`
		ExportName       string          `json:"exportName"`
		ExportGeneration int64           `json:"exportGeneration"`
		ConsumerNS       string          `json:"consumerNS"`
		BindingName      string          `json:"bindingName"`
		BindingGen       int64           `json:"bindingGeneration"`
		Version          string          `json:"version"`
		Operations       []string        `json:"operations"`
		Quota            model.QuotaSpec `json:"quota"`
		PolicyDigest     string          `json:"policyDigest"`
	}{
		ProviderNS:       exp.Namespace,
		ExportName:       exp.Name,
		ExportGeneration: exp.Generation,
		ConsumerNS:       b.Namespace,
		BindingName:      b.Name,
		BindingGen:       b.Generation,
		Version:          exp.Spec.API.Version,
		Operations:       sortedOps,
		Quota:            effQuota,
		PolicyDigest:     policyDigest,
	})
}

// Reconcile computes the deterministic ServiceBindingStatus, the projected core
// ResourceBinding(form: SharedProvider), and the live BindingSnapshot consumed
// by the OBO Broker and Provider Boundary Gate.
func Reconcile(
	now time.Time,
	exp *model.ServiceExport,
	binding model.ServiceBinding,
	approval *model.ServiceBindingApproval,
	consumerEnv string,
	localRisk string,
) (model.ServiceBindingStatus, model.ResourceBindingProjection, model.BindingSnapshot) {
	ts := now.UTC().Format(time.RFC3339)
	targetName := binding.Spec.LocalResourceBindingName
	if strings.TrimSpace(targetName) == "" {
		targetName = binding.Name
	}

	proj := model.ResourceBindingProjection{
		Namespace: binding.Namespace,
		Name:      targetName,
		Form:      "SharedProvider",
		TargetRef: model.KernelRef{
			Kind:      "ServiceExport",
			Name:      binding.Spec.ProviderRef.ExportName,
			Namespace: binding.Spec.ProviderRef.Namespace,
		},
		ProviderRef: model.KernelRef{
			Kind:      "ServiceBinding",
			Name:      binding.Name,
			Namespace: binding.Namespace,
		},
		Risk:  maxRisk(localRisk, "High"),
		Bound: false,
	}

	snap := model.BindingSnapshot{
		ConsumerNamespace: binding.Namespace,
		BindingName:       binding.Name,
		ProviderNamespace: binding.Spec.ProviderRef.Namespace,
		ExportName:        binding.Spec.ProviderRef.ExportName,
		Phase:             model.BindingExportUnavailable,
		Bound:             false,
		ExpiresAt:         binding.Spec.ExpiresAt,
		UpdatedAt:         ts,
	}

	fail := func(phase model.BindingPhase, reason, msg string) (model.ServiceBindingStatus, model.ResourceBindingProjection, model.BindingSnapshot) {
		cond := model.Condition{
			Type:               "Bound",
			Status:             "False",
			Reason:             reason,
			Message:            msg,
			LastTransitionTime: ts,
		}
		st := model.ServiceBindingStatus{
			Phase:      phase,
			Bound:      false,
			Conditions: []model.Condition{cond},
		}
		if approval != nil {
			st.Approval = model.ApprovalSummary{
				State:       approval.Spec.Decision,
				ApprovalRef: &model.BindingRef{Namespace: approval.Namespace, Name: approval.Name},
				DecidedBy:   approval.Spec.DecidedBy,
				DecidedAt:   approval.Status.DecidedAt,
				Reason:      approval.Spec.Reason,
			}
		}
		if exp != nil {
			st.ObservedExportGeneration = exp.Generation
			st.EffectiveRisk = maxRisk(exp.Spec.Risk, localRisk)
			st.ProviderHealth = providerHealthFromExport(*exp, ts)
			proj.Risk = st.EffectiveRisk
		}
		proj.Bound = false
		proj.Conditions = []model.Condition{cond}
		snap.Phase = phase
		snap.Bound = false
		snap.Reason = reason
		snap.EffectiveRisk = st.EffectiveRisk
		return st, proj, snap
	}

	if exp == nil {
		return fail(model.BindingExportUnavailable, "ExportNotFound",
			fmt.Sprintf("ServiceExport %s/%s not found", binding.Spec.ProviderRef.Namespace, binding.Spec.ProviderRef.ExportName))
	}
	if exp.Status.Health == "Unavailable" {
		return fail(model.BindingExportUnavailable, "ExportUnavailable",
			fmt.Sprintf("ServiceExport %s/%s reports health=Unavailable", exp.Namespace, exp.Name))
	}

	// Lease expiry check (fail-closed on unparseable or past timestamps).
	if strings.TrimSpace(binding.Spec.ExpiresAt) != "" {
		expTime, err := time.Parse(time.RFC3339, strings.TrimSpace(binding.Spec.ExpiresAt))
		if err != nil {
			return fail(model.BindingRevoked, "InvalidExpiry",
				fmt.Sprintf("binding expiresAt %q is not valid RFC3339: %v", binding.Spec.ExpiresAt, err))
		}
		if !expTime.After(now) {
			return fail(model.BindingRevoked, "BindingExpired",
				fmt.Sprintf("binding expired at %s", expTime.UTC().Format(time.RFC3339)))
		}
	}

	// Consumer namespace whitelist check.
	if len(exp.Spec.ConsumerPolicy.AllowedNamespaces) > 0 &&
		!slices.Contains(exp.Spec.ConsumerPolicy.AllowedNamespaces, binding.Namespace) {
		return fail(model.BindingRejected, "ConsumerNotAllowed",
			fmt.Sprintf("consumer namespace %q is not in ServiceExport allowedNamespaces", binding.Namespace))
	}

	// Consumer environment whitelist check.
	if len(exp.Spec.ConsumerPolicy.AllowedEnvironments) > 0 && consumerEnv != "" &&
		!slices.Contains(exp.Spec.ConsumerPolicy.AllowedEnvironments, consumerEnv) {
		return fail(model.BindingRejected, "EnvironmentNotAllowed",
			fmt.Sprintf("consumer environment %q is not in ServiceExport allowedEnvironments", consumerEnv))
	}

	// API version check.
	if binding.Spec.RequestedVersion != exp.Spec.API.Version {
		return fail(model.BindingRejected, "VersionMismatch",
			fmt.Sprintf("requestedVersion %q does not match exported version %q", binding.Spec.RequestedVersion, exp.Spec.API.Version))
	}

	// Requested operations must be a non-empty subset of exported operations.
	if len(binding.Spec.RequestedOperations) == 0 {
		return fail(model.BindingRejected, "NoOperationsRequested", "requestedOperations must be non-empty")
	}
	exportedOps := make(map[string]bool, len(exp.Spec.API.Operations))
	for _, op := range exp.Spec.API.Operations {
		exportedOps[strings.TrimSpace(op.Path)] = true
	}
	effOps := make([]string, 0, len(binding.Spec.RequestedOperations))
	seenOps := make(map[string]bool, len(binding.Spec.RequestedOperations))
	for _, rawOp := range binding.Spec.RequestedOperations {
		op := strings.TrimSpace(rawOp)
		if !exportedOps[op] {
			return fail(model.BindingRejected, "OperationNotExported",
				fmt.Sprintf("requested operation %q is not exported by %s/%s", op, exp.Namespace, exp.Name))
		}
		if !seenOps[op] {
			seenOps[op] = true
			effOps = append(effOps, op)
		}
	}
	sort.Strings(effOps)

	// Requested quota must be positive and within Provider quotaCeiling.
	q := binding.Spec.RequestedQuota
	if q.RequestsPerMinute <= 0 || q.MaxConcurrent <= 0 {
		return fail(model.BindingRejected, "InvalidQuota", "requestedQuota values must be positive")
	}
	if exp.Spec.QuotaCeiling.RequestsPerMinute > 0 && q.RequestsPerMinute > exp.Spec.QuotaCeiling.RequestsPerMinute {
		return fail(model.BindingRejected, "QuotaExceedsCeiling",
			fmt.Sprintf("requested requestsPerMinute %d exceeds ceiling %d", q.RequestsPerMinute, exp.Spec.QuotaCeiling.RequestsPerMinute))
	}
	if exp.Spec.QuotaCeiling.MaxConcurrent > 0 && q.MaxConcurrent > exp.Spec.QuotaCeiling.MaxConcurrent {
		return fail(model.BindingRejected, "QuotaExceedsCeiling",
			fmt.Sprintf("requested maxConcurrent %d exceeds ceiling %d", q.MaxConcurrent, exp.Spec.QuotaCeiling.MaxConcurrent))
	}

	// Approval workflow evaluation.
	mode := strings.TrimSpace(exp.Spec.ConsumerPolicy.ApprovalMode)
	if mode == "" {
		mode = "Manual"
	}
	if mode == "Manual" {
		if approval == nil {
			return fail(model.BindingPendingApproval, "AwaitingApprovalResource",
				fmt.Sprintf("waiting for ServiceBindingApproval in provider namespace %s", exp.Namespace))
		}
		if approval.Namespace != exp.Namespace ||
			approval.Spec.BindingRef.Namespace != binding.Namespace ||
			approval.Spec.BindingRef.Name != binding.Name ||
			approval.Spec.ExportName != exp.Name {
			return fail(model.BindingRejected, "ApprovalRefMismatch",
				"ServiceBindingApproval does not match this ServiceBinding/ServiceExport")
		}
		switch approval.Spec.Decision {
		case model.ApprovalPending:
			return fail(model.BindingPendingApproval, "PendingProviderApproval",
				"waiting for Provider owner decision on ServiceBindingApproval")
		case model.ApprovalRejected:
			return fail(model.BindingRejected, "ProviderRejected",
				fmt.Sprintf("rejected by %s: %s", approval.Spec.DecidedBy, approval.Spec.Reason))
		case model.ApprovalRevoked:
			return fail(model.BindingRevoked, "ProviderRevoked",
				fmt.Sprintf("revoked by %s: %s", approval.Spec.DecidedBy, approval.Spec.Reason))
		case model.ApprovalApproved:
			// Continue to Active.
		default:
			return fail(model.BindingPendingApproval, "UnknownApprovalDecision",
				fmt.Sprintf("unexpected approval decision %q", approval.Spec.Decision))
		}
	} else if mode != "DeclarativeGrant" {
		return fail(model.BindingRejected, "UnsupportedApprovalMode",
			fmt.Sprintf("unsupported approvalMode %q", mode))
	}

	policyDigest := ComputeProviderPolicyDigest(*exp)
	bindingDigest := ComputeBindingDigest(*exp, binding, effOps, q, policyDigest)
	effRisk := maxRisk(exp.Spec.Risk, localRisk)

	cond := model.Condition{
		Type:               "Bound",
		Status:             "True",
		Reason:             "ProviderApproved",
		Message:            fmt.Sprintf("bound to %s/%s (%s)", exp.Namespace, exp.Name, exp.Spec.API.Version),
		LastTransitionTime: ts,
	}
	if mode == "DeclarativeGrant" {
		cond.Reason = "DeclarativeGrantMatched"
	}

	status := model.ServiceBindingStatus{
		Phase:                    model.BindingActive,
		Bound:                    true,
		ObservedExportGeneration: exp.Generation,
		EffectiveVersion:         exp.Spec.API.Version,
		EffectiveRisk:            effRisk,
		EffectiveOperations:      effOps,
		EffectiveQuota:           q,
		BindingDigest:            bindingDigest,
		ProviderHealth:           providerHealthFromExport(*exp, ts),
		Conditions:               []model.Condition{cond},
	}
	if approval != nil {
		status.Approval = model.ApprovalSummary{
			State:       approval.Spec.Decision,
			ApprovalRef: &model.BindingRef{Namespace: approval.Namespace, Name: approval.Name},
			DecidedBy:   approval.Spec.DecidedBy,
			DecidedAt:   approval.Status.DecidedAt,
			Reason:      approval.Spec.Reason,
		}
	}

	proj.Risk = effRisk
	proj.Bound = true
	proj.Conditions = []model.Condition{cond}

	snap.Phase = model.BindingActive
	snap.Bound = true
	snap.EffectiveVersion = exp.Spec.API.Version
	snap.EffectiveRisk = effRisk
	snap.EffectiveOperations = effOps
	snap.EffectiveQuota = q
	snap.BindingDigest = bindingDigest
	snap.Reason = cond.Reason
	return status, proj, snap
}

// IsSnapshotLive verifies whether a BindingSnapshot permits invocation at now.
func IsSnapshotLive(s model.BindingSnapshot, now time.Time) (bool, string) {
	if s.Phase == model.BindingRevoked {
		return false, "BindingRevoked"
	}
	if s.Phase != model.BindingActive || !s.Bound {
		return false, "BindingNotActive"
	}
	if strings.TrimSpace(s.ExpiresAt) != "" {
		exp, err := time.Parse(time.RFC3339, strings.TrimSpace(s.ExpiresAt))
		if err != nil || !exp.After(now) {
			return false, "BindingExpired"
		}
	}
	return true, "Active"
}

func providerHealthFromExport(exp model.ServiceExport, ts string) model.ProviderHealth {
	health := exp.Status.Health
	if health == "" {
		if exp.Status.Ready {
			health = "Healthy"
		} else {
			health = "Healthy"
		}
	}
	return model.ProviderHealth{
		Health:             health,
		AvailabilityTarget: exp.Spec.SLO.AvailabilityTarget,
		P99LatencyMs:       exp.Spec.SLO.P99LatencyMs,
		ObservedP99Ms:      exp.Status.SLOObserved.P99LatencyMs,
		Availability5m:     exp.Status.SLOObserved.Availability5m,
		LastSyncedAt:       ts,
	}
}
