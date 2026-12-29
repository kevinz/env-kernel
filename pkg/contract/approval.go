package contract

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	ControllerActor = "envkernel-controller"

	DefaultApprovalTTL = 24 * time.Hour
	MinApprovalTTL     = 10 * time.Second
	MaxApprovalTTL     = 72 * time.Hour

	MaxPreviewContentBytes = 2048
	MaxPreviewSummaryBytes = 512
	MaxPreviewFiles        = 20
	MaxPreviewFileLen      = 256
	MaxInvalidSignals      = 8

	ApprovalHMACKeyEnv      = "ENVKERNEL_APPROVAL_HMAC_KEY"
	ApprovalHMACPrevKeyEnv  = "ENVKERNEL_APPROVAL_HMAC_PREV_KEY"
	MinApprovalHMACKeyBytes = 16
	approvalMACPrefix       = "hmac-sha256:"
	approvalMACVersion      = "v1"
	sensitivePathRedaction  = "[REDACTED: sensitive path]"
)

// ProposalPreview is the bounded, best-effort redacted summary of a proposed
// change shown to human approvers. It is NOT a unified diff against live state.
type ProposalPreview struct {
	Target         string   `json:"target"`
	Files          []string `json:"files"`
	FilesTotal     int64    `json:"filesTotal"`
	Summary        string   `json:"summary"`
	ContentPreview string   `json:"contentPreview"`
	ContentBytes   int64    `json:"contentBytes"`
	Truncated      bool     `json:"truncated,omitempty"`
	Redacted       bool     `json:"redacted,omitempty"`
}

// VerifySignatureRequest carries the exact fields bound by the approval signal
// HMAC-SHA256 tag.
type VerifySignatureRequest struct {
	WorkflowID     string `json:"workflowID"`
	PathRunID      string `json:"pathRunID"`
	Approved       bool   `json:"approved"`
	By             string `json:"by"`
	ProposalDigest string `json:"proposalDigest"`
	PreviewDigest  string `json:"previewDigest"`
	ExpiresAt      string `json:"expiresAt"`
	Signature      string `json:"signature"`
}

// VerifySignatureResult reports deterministic MAC verification without
// triggering Temporal activity retries on invalid tags or missing keys.
type VerifySignatureResult struct {
	Valid  bool   `json:"valid"`
	Reason string `json:"reason,omitempty"`
}

type approvalMACPayload struct {
	Version        string `json:"version"`
	WorkflowID     string `json:"workflowID"`
	PathRunID      string `json:"pathRunID"`
	Approved       bool   `json:"approved"`
	By             string `json:"by"`
	ProposalDigest string `json:"proposalDigest"`
	PreviewDigest  string `json:"previewDigest"`
	ExpiresAt      string `json:"expiresAt"`
}

// NormalizeActor canonicalizes an identity string for case-insensitive and
// whitespace-trimmed comparisons.
func NormalizeActor(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// IsControllerActor reports whether actor matches the kernel controller or any
// ServiceAccount in envkernel-system.
func IsControllerActor(actor string) bool {
	n := NormalizeActor(actor)
	return n == ControllerActor || strings.HasPrefix(n, "system:serviceaccount:envkernel-system:")
}

var (
	pemBlockRE = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`)
	bearerRE   = regexp.MustCompile(`(?i)\b(authorization\s*:\s*bearer|bearer)\s+[^\s"',;]+`)
	kvSecretRE = regexp.MustCompile(`(?i)^(\s*(?:export\s+)?["']?[a-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key)(?:[_-]?(?:val|value|str|data))?["']?\s*[:=]\s*)(.+?)\s*$`)
	digestRE   = regexp.MustCompile(`(?i)(?:hmac-)?sha256:[0-9a-f]{64}\b`)
	longHexRE  = regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`)
	longB64RE  = regexp.MustCompile(`[A-Za-z0-9+/=_-]{40,}`)
)

// BuildProposalPreview builds a bounded, best-effort redacted preview from a
// Proposal. Redaction runs BEFORE truncation so a secret straddling the byte
// limit cannot bypass detection.
func BuildProposalPreview(_ Input, p Proposal) ProposalPreview {
	rawFiles := p.Files
	if rawFiles == nil {
		rawFiles = []string{}
	}
	filesTotal := int64(len(rawFiles))
	contentBytes := int64(len(p.Content))

	sensitive := isSensitivePath(p.Target)
	for _, f := range rawFiles {
		if isSensitivePath(f) {
			sensitive = true
			break
		}
	}

	target, targetRedacted := redactText(stripControls(p.Target, false))
	summary, summaryRedacted := redactText(stripControls(p.Summary, false))
	summary, summaryTrunc := truncatePreviewUTF8(summary, MaxPreviewSummaryBytes)

	redacted := targetRedacted || summaryRedacted
	truncated := summaryTrunc

	limitFiles := len(rawFiles)
	if limitFiles > MaxPreviewFiles {
		limitFiles = MaxPreviewFiles
		truncated = true
	}
	files := make([]string, 0, limitFiles)
	for i := 0; i < limitFiles; i++ {
		f, fRedacted := redactText(stripControls(rawFiles[i], false))
		f, fTrunc := truncatePreviewUTF8(f, MaxPreviewFileLen)
		redacted = redacted || fRedacted
		truncated = truncated || fTrunc
		files = append(files, f)
	}

	var contentPreview string
	if sensitive {
		contentPreview = sensitivePathRedaction
		redacted = true
	} else {
		cleanContent := stripControls(p.Content, true)
		var contentRedacted bool
		contentPreview, contentRedacted = redactText(cleanContent)
		redacted = redacted || contentRedacted
		var contentTrunc bool
		contentPreview, contentTrunc = truncatePreviewUTF8(contentPreview, MaxPreviewContentBytes)
		truncated = truncated || contentTrunc
	}

	return ProposalPreview{
		Target:         target,
		Files:          files,
		FilesTotal:     filesTotal,
		Summary:        summary,
		ContentPreview: contentPreview,
		ContentBytes:   contentBytes,
		Truncated:      truncated,
		Redacted:       redacted,
	}
}

// PreviewDigest computes the canonical SHA-256 digest ("sha256:<hex>") over
// the fixed-order JSON encoding of ProposalPreview.
func PreviewDigest(p ProposalPreview) string {
	files := p.Files
	if files == nil {
		files = []string{}
	}
	norm := ProposalPreview{
		Target:         p.Target,
		Files:          files,
		FilesTotal:     p.FilesTotal,
		Summary:        p.Summary,
		ContentPreview: p.ContentPreview,
		ContentBytes:   p.ContentBytes,
		Truncated:      p.Truncated,
		Redacted:       p.Redacted,
	}
	payload, err := json.Marshal(norm)
	if err != nil {
		panic(fmt.Sprintf("contract.PreviewDigest marshal: %v", err))
	}
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SignApprovalSignal signs the canonical approval MAC payload with HMAC-SHA256.
func SignApprovalSignal(key string, req VerifySignatureRequest) (string, error) {
	trimmed := strings.TrimSpace(key)
	if len(trimmed) < MinApprovalHMACKeyBytes {
		return "", errors.New("approval HMAC key is missing or shorter than minimum length")
	}
	payload, err := marshalApprovalMACPayload(req)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, []byte(trimmed))
	_, _ = mac.Write(payload)
	return approvalMACPrefix + hex.EncodeToString(mac.Sum(nil)), nil
}

// VerifyApprovalSignal validates a signal HMAC tag against primaryKey and
// optional prevKey (rotation). Reasons are fixed categories with no
// attacker-controlled input echoed back.
func VerifyApprovalSignal(primaryKey, prevKey string, req VerifySignatureRequest) VerifySignatureResult {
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
	payload, err := marshalApprovalMACPayload(req)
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

func verifyMAC(key string, payload, gotMAC []byte) bool {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write(payload)
	return subtle.ConstantTimeCompare(mac.Sum(nil), gotMAC) == 1
}

func marshalApprovalMACPayload(req VerifySignatureRequest) ([]byte, error) {
	return json.Marshal(approvalMACPayload{
		Version:        approvalMACVersion,
		WorkflowID:     req.WorkflowID,
		PathRunID:      req.PathRunID,
		Approved:       req.Approved,
		By:             req.By,
		ProposalDigest: req.ProposalDigest,
		PreviewDigest:  req.PreviewDigest,
		ExpiresAt:      req.ExpiresAt,
	})
}

func isSensitivePath(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/")))
	if s == "" {
		return false
	}
	cleaned := path.Clean(s)
	if cleaned == ".env" || strings.HasSuffix(cleaned, ".env") || strings.HasSuffix(cleaned, ".pem") || strings.HasSuffix(cleaned, ".key") {
		return true
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "secrets" || seg == "credentials" || seg == ".env" ||
			strings.HasPrefix(seg, ".env.") || strings.HasPrefix(seg, "credentials.") {
			return true
		}
	}
	return false
}

func stripControls(s string, keepNewline bool) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 0x20 && !(keepNewline && c == '\n')) || c == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func redactText(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	redacted := false
	if pemBlockRE.MatchString(s) {
		s = pemBlockRE.ReplaceAllString(s, "[REDACTED]")
		redacted = true
	}
	if bearerRE.MatchString(s) {
		s = bearerRE.ReplaceAllString(s, "${1} [REDACTED]")
		redacted = true
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if m := kvSecretRE.FindStringSubmatch(line); m != nil {
			val := strings.TrimSpace(m[2])
			unquoted := strings.Trim(val, `"'`)
			lowerVal := strings.ToLower(unquoted)
			if unquoted == "" || lowerVal == "[redacted]" || lowerVal == "true" || lowerVal == "false" || lowerVal == "null" || lowerVal == "none" {
				continue
			}
			// Preserve trailing comma for JSON/YAML inline entries.
			suffix := ""
			if strings.HasSuffix(val, ",") {
				suffix = ","
			}
			lines[i] = m[1] + "[REDACTED]" + suffix
			redacted = true
		}
	}
	s = strings.Join(lines, "\n")

	// Temporarily shield canonical sha256:/hmac-sha256: digests so high-entropy
	// scanners do not corrupt legitimate content digests.
	var saved []string
	shielded := digestRE.ReplaceAllStringFunc(s, func(match string) string {
		idx := len(saved)
		saved = append(saved, match)
		return fmt.Sprintf("\x00D%d\x00", idx)
	})
	shielded = longHexRE.ReplaceAllStringFunc(shielded, func(match string) string {
		if distinctChars(match) < 4 {
			return match
		}
		redacted = true
		return "[REDACTED]"
	})
	shielded = longB64RE.ReplaceAllStringFunc(shielded, func(match string) string {
		if !isLikelyBase64Secret(match) {
			return match
		}
		redacted = true
		return "[REDACTED]"
	})
	for i, orig := range saved {
		shielded = strings.ReplaceAll(shielded, fmt.Sprintf("\x00D%d\x00", i), orig)
	}
	return shielded, redacted
}

func distinctChars(s string) int {
	var seen [128]bool
	count := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 128 && !seen[c] {
			seen[c] = true
			count++
		}
	}
	return count
}

func isLikelyBase64Secret(s string) bool {
	if strings.Contains(s, "/") && strings.ToLower(s) == s {
		return false
	}
	var hasUpper, hasLower, hasDigit, hasSym bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		default:
			hasSym = true
		}
	}
	classes := 0
	for _, ok := range []bool{hasUpper, hasLower, hasDigit, hasSym} {
		if ok {
			classes++
		}
	}
	if classes < 2 {
		return false
	}
	return shannonEntropy(s) >= 3.2
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var freq [256]int
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	n := float64(len(s))
	ent := 0.0
	for _, c := range freq {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		ent -= p * math.Log2(p)
	}
	return ent
}

func truncatePreviewUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
