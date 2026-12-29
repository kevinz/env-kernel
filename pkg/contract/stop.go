package contract

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

const (
	MaxStopReasonBytes = 256
	stopMACVersion     = "stop-v1"

	CompensationNotNeeded   = "not_needed"
	CompensationSucceeded   = "succeeded"
	CompensationFailed      = "failed"
	CompensationNotDeclared = "not_declared"
)

// EmergencyStop is the platform-authenticated in-flight emergency stop signal.
type EmergencyStop struct {
	RequestedBy string `json:"requestedBy"`
	Reason      string `json:"reason"`
	Signature   string `json:"signature"`
}

// EmergencyStopRecord is sealed into EvidenceBundle JSON on emergency stop.
type EmergencyStopRecord struct {
	RequestedBy        string `json:"requestedBy"`
	Reason             string `json:"reason"`
	StoppedAtStep      string `json:"stoppedAtStep"`
	ApplyDispatched    bool   `json:"applyDispatched"`
	Applied            bool   `json:"applied"`
	AppliedRevision    string `json:"appliedRevision,omitempty"`
	CompensationStatus string `json:"compensationStatus"` // not_needed | succeeded | failed | not_declared
	CompensateRevision string `json:"compensateRevision,omitempty"`
}

// VerifyStopSignatureRequest carries the exact fields bound by the emergency
// stop signal HMAC-SHA256 tag (domain-separated via version "stop-v1").
type VerifyStopSignatureRequest struct {
	WorkflowID  string `json:"workflowID"`
	PathRunID   string `json:"pathRunID"`
	RequestedBy string `json:"requestedBy"`
	Reason      string `json:"reason"`
	Signature   string `json:"signature"`
}

type stopMACPayload struct {
	Version     string `json:"version"`
	WorkflowID  string `json:"workflowID"`
	PathRunID   string `json:"pathRunID"`
	RequestedBy string `json:"requestedBy"`
	Reason      string `json:"reason"`
}

// SignEmergencyStopSignal signs the canonical domain-separated emergency stop
// MAC payload ("stop-v1") with HMAC-SHA256.
func SignEmergencyStopSignal(key string, req VerifyStopSignatureRequest) (string, error) {
	trimmed := strings.TrimSpace(key)
	if len(trimmed) < MinApprovalHMACKeyBytes {
		return "", errors.New("approval/stop HMAC key is missing or shorter than minimum length")
	}
	payload, err := marshalStopMACPayload(req)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, []byte(trimmed))
	_, _ = mac.Write(payload)
	return approvalMACPrefix + hex.EncodeToString(mac.Sum(nil)), nil
}

// VerifyEmergencyStopSignal validates an emergency stop signal HMAC tag against
// primaryKey and optional prevKey (rotation). Reasons are fixed categories with
// no attacker-controlled input echoed back.
func VerifyEmergencyStopSignal(primaryKey, prevKey string, req VerifyStopSignatureRequest) VerifySignatureResult {
	primary := strings.TrimSpace(primaryKey)
	if len(primary) < MinApprovalHMACKeyBytes {
		return VerifySignatureResult{Valid: false, Reason: "hmac_key_missing"}
	}
	sigHex, ok := strings.CutPrefix(strings.TrimSpace(req.Signature), approvalMACPrefix)
	if !ok || len(sigHex) != sha256.Size*2 {
		return VerifySignatureResult{Valid: false, Reason: "signature_malformed"}
	}
	gotMAC, err := hex.DecodeString(sigHex)
	if err != nil {
		return VerifySignatureResult{Valid: false, Reason: "signature_malformed"}
	}
	payload, err := marshalStopMACPayload(req)
	if err != nil {
		return VerifySignatureResult{Valid: false, Reason: "payload_invalid"}
	}
	if verifyMAC(primary, payload, gotMAC) {
		return VerifySignatureResult{Valid: true}
	}
	if prev := strings.TrimSpace(prevKey); len(prev) >= MinApprovalHMACKeyBytes {
		if verifyMAC(prev, payload, gotMAC) {
			return VerifySignatureResult{Valid: true}
		}
	}
	return VerifySignatureResult{Valid: false, Reason: "signature_mismatch"}
}

// SanitizeStopReason strips control characters, bounds UTF-8 length to
// MaxStopReasonBytes, and reports whether a non-blank reason remains.
func SanitizeStopReason(raw string) (string, bool) {
	cleaned := stripControls(raw, false)
	bounded, _ := truncatePreviewUTF8(cleaned, MaxStopReasonBytes)
	trimmed := strings.TrimSpace(bounded)
	if trimmed == "" {
		return "", false
	}
	return bounded, true
}

func marshalStopMACPayload(req VerifyStopSignatureRequest) ([]byte, error) {
	return json.Marshal(stopMACPayload{
		Version:     stopMACVersion,
		WorkflowID:  req.WorkflowID,
		PathRunID:   req.PathRunID,
		RequestedBy: req.RequestedBy,
		Reason:      req.Reason,
	})
}
