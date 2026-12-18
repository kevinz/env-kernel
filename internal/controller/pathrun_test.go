package controller

import (
	"testing"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/gate"
)

func validSpec() v1alpha1.PathRunSpec {
	return v1alpha1.PathRunSpec{
		GoldenPathRef: v1alpha1.ResourceRef{Kind: "GoldenPath", Name: "config-rollback"},
		AgentRef:      v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
		TargetRef:     v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
		DedupeKey:     "alert-123:payment-prod:config-rollback",
		Pinned: v1alpha1.PinnedDefinitions{
			GoldenPathDigest: "sha256:path",
			PolicyDigest:     "sha256:policy",
		},
	}
}

func TestPathRunSpecImmutableExceptSuspend(t *testing.T) {
	old := validSpec()
	changed := old
	changed.Inputs = map[string]string{"revision": "other"}
	if err := ValidatePathRunUpdate(old, changed); err == nil {
		t.Fatal("expected immutable spec error")
	}
	suspended := old
	suspended.Suspended = true
	if err := ValidatePathRunUpdate(old, suspended); err != nil {
		t.Fatalf("suspend should be allowed: %v", err)
	}
}

func TestMockHighRiskProdWaitsApproval(t *testing.T) {
	spec := validSpec()
	status, _, err := ReconcileMock(spec, v1alpha1.PathRunStatus{}, v1alpha1.RiskHigh, "prod")
	if err != nil {
		t.Fatal(err)
	}
	status, result, err := ReconcileMock(spec, status, v1alpha1.RiskHigh, "prod")
	if err != nil {
		t.Fatal(err)
	}
	if status.Phase != v1alpha1.PathRunWaitingApproval || result.Decision != gate.RequireApproval {
		t.Fatalf("got phase=%s decision=%s", status.Phase, result.Decision)
	}
}

func TestGateDeniesSecrets(t *testing.T) {
	result := gate.Evaluate(gate.Input{Risk: v1alpha1.RiskLow, Environment: "test", TouchesSecrets: true, ProposalComplete: true})
	if result.Decision != gate.Deny {
		t.Fatalf("got %s", result.Decision)
	}
}
