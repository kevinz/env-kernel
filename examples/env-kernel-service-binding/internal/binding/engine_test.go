package binding

import (
	"errors"
	"testing"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/model"
)

func sampleExport() model.ServiceExport {
	return model.ServiceExport{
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
			Risk: "High",
			SLO:  model.SLOSpec{AvailabilityTarget: "99.9%", P99LatencyMs: 250, DegradationMode: "fail-closed"},
			ConsumerPolicy: model.ConsumerPolicySpec{
				AllowedNamespaces:   []string{"payment-collab-prod"},
				AllowedEnvironments: []string{"prod"},
				ApprovalMode:        "Manual",
			},
			QuotaCeiling:   model.QuotaSpec{RequestsPerMinute: 60, MaxConcurrent: 5},
			PolicyBaseline: model.PolicyBaselineSpec{MaxItemsPerRequest: 10},
		},
		Status: model.ServiceExportStatus{
			Ready:  true,
			Health: "Healthy",
		},
	}
}

func sampleBinding(now time.Time) model.ServiceBinding {
	return model.ServiceBinding{
		Name:       "payment-to-risk-check",
		Namespace:  "payment-collab-prod",
		Generation: 1,
		Spec: model.ServiceBindingSpec{
			ProviderRef:              model.ProviderRef{Namespace: "risk-prod", ExportName: "risk-check"},
			RequestedVersion:         "v1",
			RequestedOperations:      []string{"ops/evaluate-change", "ops/freeze-override"},
			RequestedQuota:           model.QuotaSpec{RequestsPerMinute: 30, MaxConcurrent: 2},
			LocalResourceBindingName: "risk-check-shared",
			ExpiresAt:                now.Add(24 * time.Hour).Format(time.RFC3339),
		},
	}
}

func sampleApproval(dec model.ApprovalDecision, decidedBy string) model.ServiceBindingApproval {
	return model.ServiceBindingApproval{
		Name:      "binding-payment-collab-prod-payment-to-risk-check",
		Namespace: "risk-prod",
		Spec: model.ServiceBindingApprovalSpec{
			BindingRef:           model.BindingRef{Namespace: "payment-collab-prod", Name: "payment-to-risk-check"},
			ExportName:           "risk-check",
			RequestedBy:          "sre-agent",
			RequestedByNamespace: "payment-collab-prod",
			RequestedOperations:  []string{"ops/evaluate-change", "ops/freeze-override"},
			RequestedQuota:       model.QuotaSpec{RequestsPerMinute: 30, MaxConcurrent: 2},
			Decision:             dec,
			DecidedBy:            decidedBy,
		},
	}
}

func TestValidateApprovalTransition(t *testing.T) {
	pending := sampleApproval(model.ApprovalPending, "")

	// Self-approval by username rejected.
	self := sampleApproval(model.ApprovalApproved, "sre-agent")
	if err := ValidateApprovalTransition(pending, self, "sre-agent"); !errors.Is(err, ErrSelfApproval) {
		t.Fatalf("expected ErrSelfApproval, got %v", err)
	}

	// Self-approval via consumer ServiceAccount rejected.
	saActor := "system:serviceaccount:payment-collab-prod:sre-agent"
	saAttempt := sampleApproval(model.ApprovalApproved, saActor)
	if err := ValidateApprovalTransition(pending, saAttempt, saActor); !errors.Is(err, ErrSelfApproval) {
		t.Fatalf("expected ErrSelfApproval for consumer SA, got %v", err)
	}

	// Spoofed decidedBy rejected.
	spoof := sampleApproval(model.ApprovalApproved, "demo-risk-owner")
	if err := ValidateApprovalTransition(pending, spoof, "attacker"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition for spoofed decidedBy, got %v", err)
	}

	// Valid Pending -> Approved.
	approved := sampleApproval(model.ApprovalApproved, "demo-risk-owner")
	if err := ValidateApprovalTransition(pending, approved, "demo-risk-owner"); err != nil {
		t.Fatalf("valid Pending->Approved failed: %v", err)
	}

	// Valid Approved -> Revoked.
	revoked := sampleApproval(model.ApprovalRevoked, "demo-risk-owner")
	if err := ValidateApprovalTransition(approved, revoked, "demo-risk-owner"); err != nil {
		t.Fatalf("valid Approved->Revoked failed: %v", err)
	}

	// Terminal Revoked -> Approved rejected.
	if err := ValidateApprovalTransition(revoked, approved, "demo-risk-owner"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition for Revoked->Approved, got %v", err)
	}

	// Immutable identity field change rejected.
	mutated := approved
	mutated.Spec.ExportName = "other-export"
	if err := ValidateApprovalTransition(pending, mutated, "demo-risk-owner"); !errors.Is(err, ErrImmutableField) {
		t.Fatalf("expected ErrImmutableField, got %v", err)
	}
}

func TestReconcileLifecycleAndProjection(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	exp := sampleExport()
	b := sampleBinding(now)

	// Missing export -> ExportUnavailable.
	st, proj, snap := Reconcile(now, nil, b, nil, "prod", "Medium")
	if st.Phase != model.BindingExportUnavailable || proj.Bound || snap.Bound {
		t.Fatalf("expected ExportUnavailable, got phase=%s bound=%v", st.Phase, proj.Bound)
	}

	// Pending approval -> PendingApproval, ResourceBinding.bound=false.
	pending := sampleApproval(model.ApprovalPending, "")
	st, proj, _ = Reconcile(now, &exp, b, &pending, "prod", "Medium")
	if st.Phase != model.BindingPendingApproval || st.Bound || proj.Bound || proj.Form != "SharedProvider" {
		t.Fatalf("unexpected pending state: %+v proj=%+v", st, proj)
	}

	// Approved -> Active, projected SharedProvider bound=true, effectiveRisk=max(High, Medium)=High.
	approved := sampleApproval(model.ApprovalApproved, "demo-risk-owner")
	st, proj, snap = Reconcile(now, &exp, b, &approved, "prod", "Medium")
	if st.Phase != model.BindingActive || !st.Bound || !proj.Bound || proj.Risk != "High" || st.BindingDigest == "" {
		t.Fatalf("unexpected active state: %+v proj=%+v", st, proj)
	}
	if live, reason := IsSnapshotLive(snap, now); !live {
		t.Fatalf("expected snapshot live, got %s", reason)
	}

	// Tightening export policy changes bindingDigest.
	expTight := exp
	expTight.Generation = 2
	expTight.Spec.PolicyBaseline.ForbidOperations = []string{"ops/freeze-override"}
	stTight, _, _ := Reconcile(now, &expTight, b, &approved, "prod", "Medium")
	if stTight.BindingDigest == st.BindingDigest {
		t.Fatalf("expected bindingDigest change when provider policy tightens")
	}

	// Revoked -> Revoked, bound=false.
	revoked := sampleApproval(model.ApprovalRevoked, "demo-risk-owner")
	stRev, projRev, snapRev := Reconcile(now, &exp, b, &revoked, "prod", "Medium")
	if stRev.Phase != model.BindingRevoked || stRev.Bound || projRev.Bound {
		t.Fatalf("unexpected revoked state: %+v proj=%+v", stRev, projRev)
	}
	if live, reason := IsSnapshotLive(snapRev, now); live || reason != "BindingRevoked" {
		t.Fatalf("expected BindingRevoked, got live=%v reason=%s", live, reason)
	}

	// Disallowed consumer namespace -> Rejected.
	rogue := b
	rogue.Namespace = "rogue-prod"
	stRogue, _, _ := Reconcile(now, &exp, rogue, &approved, "prod", "High")
	if stRogue.Phase != model.BindingRejected || stRogue.Bound {
		t.Fatalf("expected Rejected for rogue namespace, got %+v", stRogue)
	}

	// Expired binding -> Revoked.
	expired := b
	expired.Spec.ExpiresAt = now.Add(-time.Minute).Format(time.RFC3339)
	stExp, _, _ := Reconcile(now, &exp, expired, &approved, "prod", "High")
	if stExp.Phase != model.BindingRevoked || stExp.Bound {
		t.Fatalf("expected Revoked for expired binding, got %+v", stExp)
	}
}
