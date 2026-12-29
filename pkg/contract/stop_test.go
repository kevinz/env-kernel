package contract

import (
	"strings"
	"testing"
)

func TestEmergencyStopSignalHMACAndDomainSeparation(t *testing.T) {
	primary := "primary-stop-hmac-key-0123456789abcdef"
	prev := "previous-stop-hmac-key-fedcba9876543210"

	req := VerifyStopSignatureRequest{
		WorkflowID:  "pathrun-uid-123",
		PathRunID:   "uid-123",
		RequestedBy: "demo-human",
		Reason:      "abort rollout immediately",
	}

	tag, err := SignEmergencyStopSignal(primary, req)
	if err != nil {
		t.Fatalf("SignEmergencyStopSignal failed: %v", err)
	}
	req.Signature = tag

	if res := VerifyEmergencyStopSignal(primary, "", req); !res.Valid {
		t.Fatalf("expected valid primary verification, got %+v", res)
	}

	// Key rotation: signed by prevKey validates when prevKey is supplied.
	prevTag, err := SignEmergencyStopSignal(prev, req)
	if err != nil {
		t.Fatalf("sign with prevKey failed: %v", err)
	}
	rotReq := req
	rotReq.Signature = prevTag
	if res := VerifyEmergencyStopSignal(primary, prev, rotReq); !res.Valid {
		t.Fatalf("expected valid prevKey rotation verification, got %+v", res)
	}
	if res := VerifyEmergencyStopSignal(primary, "", rotReq); res.Valid || res.Reason != "signature_mismatch" {
		t.Fatalf("expected signature_mismatch without prevKey, got %+v", res)
	}

	// Tampering any bound field invalidates the MAC.
	for _, tc := range []struct {
		name   string
		mutate func(*VerifyStopSignatureRequest)
	}{
		{"workflowID", func(r *VerifyStopSignatureRequest) { r.WorkflowID = "pathrun-other" }},
		{"pathRunID", func(r *VerifyStopSignatureRequest) { r.PathRunID = "uid-other" }},
		{"requestedBy", func(r *VerifyStopSignatureRequest) { r.RequestedBy = "attacker" }},
		{"reason", func(r *VerifyStopSignatureRequest) { r.Reason = "modified reason" }},
	} {
		t.Run("tamper-"+tc.name, func(t *testing.T) {
			cp := req
			tc.mutate(&cp)
			if res := VerifyEmergencyStopSignal(primary, prev, cp); res.Valid || res.Reason != "signature_mismatch" {
				t.Fatalf("expected signature_mismatch on %s tamper, got %+v", tc.name, res)
			}
		})
	}

	// Domain separation: an Approval "v1" MAC must never verify as a "stop-v1" MAC, and vice versa.
	appReq := VerifySignatureRequest{
		WorkflowID:     req.WorkflowID,
		PathRunID:      req.PathRunID,
		Approved:       false,
		By:             req.RequestedBy,
		ProposalDigest: "sha256:" + strings.Repeat("a", 64),
		PreviewDigest:  "sha256:" + strings.Repeat("b", 64),
		ExpiresAt:      "2026-12-30T00:00:00Z",
	}
	appTag, err := SignApprovalSignal(primary, appReq)
	if err != nil {
		t.Fatalf("SignApprovalSignal: %v", err)
	}
	crossToStop := req
	crossToStop.Signature = appTag
	if res := VerifyEmergencyStopSignal(primary, prev, crossToStop); res.Valid || res.Reason != "signature_mismatch" {
		t.Fatalf("domain separation broken: approval tag verified as emergency stop: %+v", res)
	}
	crossToApproval := appReq
	crossToApproval.Signature = tag
	if res := VerifyApprovalSignal(primary, prev, crossToApproval); res.Valid || res.Reason != "signature_mismatch" {
		t.Fatalf("domain separation broken: emergency stop tag verified as approval: %+v", res)
	}

	// Missing/short key and malformed tags return fixed non-echoing categories.
	if _, err := SignEmergencyStopSignal("short", req); err == nil {
		t.Fatal("expected error for short signing key")
	}
	if res := VerifyEmergencyStopSignal("", prev, req); res.Valid || res.Reason != "hmac_key_missing" {
		t.Fatalf("expected hmac_key_missing, got %+v", res)
	}
	badSig := req
	badSig.Signature = "not-a-valid-hmac-tag"
	if res := VerifyEmergencyStopSignal(primary, "", badSig); res.Valid || res.Reason != "signature_malformed" {
		t.Fatalf("expected signature_malformed, got %+v", res)
	}
}

func TestSanitizeStopReason(t *testing.T) {
	if _, ok := SanitizeStopReason("   \n\t\x00  "); ok {
		t.Fatal("expected blank/control-only reason to fail")
	}
	got, ok := SanitizeStopReason("stop\nnow\x00please")
	if !ok || got != "stop now please" {
		t.Fatalf("got (%q, %v) want (\"stop now please\", true)", got, ok)
	}
	longUTF8 := strings.Repeat("急", 100) // 300 bytes > 256
	bounded, ok := SanitizeStopReason(longUTF8)
	if !ok || len(bounded) > MaxStopReasonBytes || len(bounded)%3 != 0 {
		t.Fatalf("expected valid UTF-8 truncation <= %d bytes, got len=%d", MaxStopReasonBytes, len(bounded))
	}
}
