package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"unicode/utf8"
)

func testContractHMACKey(tag string) string {
	return "contract-test-" + tag + "-" + "0123456789abcdef"
}

func TestBuildProposalPreviewRedactsSecretsAndSensitivePaths(t *testing.T) {
	t.Run("sensitive paths fully redact content", func(t *testing.T) {
		secretVal := "my-" + "raw-" + "credential-" + "999"
		for _, target := range []string{
			"secrets/api-key.yaml",
			"config/tls.pem",
			"certs/server.key",
			".env",
			"deploy/.env.prod",
			"app/credentials.json",
		} {
			p := BuildProposalPreview(Input{Tool: "t"}, Proposal{
				Target:  target,
				Files:   []string{target},
				Content: "value: " + secretVal + "\n",
				Summary: "update file",
			})
			if !p.Redacted || p.ContentPreview != sensitivePathRedaction {
				t.Fatalf("target=%s expected full sensitive path redaction, got %+v", target, p)
			}
			if strings.Contains(p.ContentPreview, secretVal) {
				t.Fatalf("target=%s leaked secret value in preview", target)
			}
		}
	})

	t.Run("PEM, bearer, kv secrets, long hex, and high-entropy base64 redacted", func(t *testing.T) {
		pemHeader := "-----BEGIN " + "PRIVATE KEY-----"
		pemFooter := "-----END " + "PRIVATE KEY-----"
		pemBody := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw"
		bearerTok := "eyJhbGciOiJIUzI1NiJ9." + "payload." + "sig12345"
		pwVal := "Sup3r" + "Pass!" + "2026"
		apiVal := "ak_" + "live_" + "9876543210abc"
		hexTok := "a1b2c3d4e5f60718" + "293a4b5c6d7e8f90"
		b64Tok := "aB3dE5fG7hI9jK1lM3nO" + "5pQ7rS9tU1vW3xY5zA2B=="
		sum := sha256.Sum256([]byte("legit"))
		legitDigest := "sha256:" + hex.EncodeToString(sum[:])

		content := strings.Join([]string{
			pemHeader,
			pemBody,
			pemFooter,
			"Authorization: Bearer " + bearerTok,
			"password: " + pwVal,
			"api_key=" + apiVal,
			"raw_hex: " + hexTok,
			"encoded_blob: " + b64Tok,
			"checksum: " + legitDigest,
			"token_bucket: 100",
			"password_policy_min_len: 12",
		}, "\n")

		p := BuildProposalPreview(Input{}, Proposal{
			Target:  "config/app.yaml",
			Files:   []string{"config/app.yaml", "a\x00b\tc"},
			Content: content,
			Summary: "Authorization: Bearer " + bearerTok + "\x07",
		})
		if !p.Redacted {
			t.Fatalf("expected Redacted=true, got %+v", p)
		}
		for _, secret := range []string{pemBody, bearerTok, pwVal, apiVal, hexTok, b64Tok} {
			if strings.Contains(p.ContentPreview, secret) {
				t.Fatalf("contentPreview leaked secret %q:\n%s", secret, p.ContentPreview)
			}
			if strings.Contains(p.Summary, secret) {
				t.Fatalf("summary leaked secret %q: %q", secret, p.Summary)
			}
		}
		// False-positive exemptions.
		if !strings.Contains(p.ContentPreview, legitDigest) {
			t.Fatalf("sha256 digest was falsely redacted:\n%s", p.ContentPreview)
		}
		if !strings.Contains(p.ContentPreview, "token_bucket: 100") {
			t.Fatalf("token_bucket was falsely redacted:\n%s", p.ContentPreview)
		}
		if !strings.Contains(p.ContentPreview, "password_policy_min_len: 12") {
			t.Fatalf("password_policy_min_len was falsely redacted:\n%s", p.ContentPreview)
		}
		if strings.ContainsAny(p.Files[1], "\x00\t") || strings.ContainsAny(p.Summary, "\x07") {
			t.Fatalf("control chars not stripped: files=%q summary=%q", p.Files[1], p.Summary)
		}
	})

	t.Run("redacts before truncating at UTF-8 boundary and tracks totals", func(t *testing.T) {
		secretVal := strings.Repeat("a1b2c3d4", 4)
		prefix := strings.Repeat("a", MaxPreviewContentBytes-12)
		content := prefix + "\npassword: " + secretVal + "\n" + strings.Repeat("中", 200)
		files := make([]string, MaxPreviewFiles+5)
		for i := range files {
			files[i] = "dir/file-" + strings.Repeat("x", MaxPreviewFileLen+10)
		}
		p := BuildProposalPreview(Input{}, Proposal{
			Target:  "config/app.yaml",
			Files:   files,
			Content: content,
			Summary: strings.Repeat("s", MaxPreviewSummaryBytes+50),
		})
		if !p.Truncated || !p.Redacted {
			t.Fatalf("expected Truncated=true and Redacted=true, got %+v", p)
		}
		if p.FilesTotal != int64(len(files)) || len(p.Files) != MaxPreviewFiles {
			t.Fatalf("files count mismatch: total=%d len=%d", p.FilesTotal, len(p.Files))
		}
		if p.ContentBytes != int64(len(content)) {
			t.Fatalf("contentBytes mismatch: got=%d want=%d", p.ContentBytes, len(content))
		}
		if len(p.ContentPreview) > MaxPreviewContentBytes || !utf8.ValidString(p.ContentPreview) {
			t.Fatalf("invalid truncated content: len=%d valid=%v", len(p.ContentPreview), utf8.ValidString(p.ContentPreview))
		}
		if len(p.Summary) > MaxPreviewSummaryBytes || !utf8.ValidString(p.Summary) {
			t.Fatalf("invalid truncated summary: len=%d valid=%v", len(p.Summary), utf8.ValidString(p.Summary))
		}
		if strings.Contains(p.ContentPreview, secretVal[:10]) {
			t.Fatalf("straddling secret leaked into truncated preview")
		}
	})

	t.Run("PreviewDigest normalizes nil files and is deterministic", func(t *testing.T) {
		p1 := ProposalPreview{Target: "a.yaml", Files: nil, FilesTotal: 0, ContentBytes: 0}
		p2 := ProposalPreview{Target: "a.yaml", Files: []string{}, FilesTotal: 0, ContentBytes: 0}
		d1, d2 := PreviewDigest(p1), PreviewDigest(p2)
		if d1 != d2 || !strings.HasPrefix(d1, "sha256:") || len(d1) != len("sha256:")+64 {
			t.Fatalf("unexpected preview digests: %q vs %q", d1, d2)
		}
	})
}

func TestApprovalHMACSignVerifyAndTamperRejection(t *testing.T) {
	primary := testContractHMACKey("primary")
	prev := testContractHMACKey("prev")
	req := VerifySignatureRequest{
		WorkflowID:     "pathrun-uid-1",
		PathRunID:      "uid-1",
		Approved:       true,
		By:             "bob",
		ProposalDigest: "sha256:prop-1",
		PreviewDigest:  "sha256:prev-1",
		ExpiresAt:      "2026-12-29T00:00:00Z",
	}

	if _, err := SignApprovalSignal("", req); err == nil {
		t.Fatal("expected error signing with empty key")
	}
	if _, err := SignApprovalSignal("short", req); err == nil {
		t.Fatal("expected error signing with short key")
	}

	sig, err := SignApprovalSignal(primary, req)
	if err != nil {
		t.Fatalf("sign failed: %v", err)
	}
	req.Signature = sig

	if res := VerifyApprovalSignal(primary, "", req); !res.Valid {
		t.Fatalf("expected valid signature with primary key, got %+v", res)
	}

	// Rotation: signed by prev, verified with new primary + prev.
	oldSig, err := SignApprovalSignal(prev, req)
	if err != nil {
		t.Fatal(err)
	}
	rotReq := req
	rotReq.Signature = oldSig
	if res := VerifyApprovalSignal(primary, prev, rotReq); !res.Valid {
		t.Fatalf("expected valid signature with prev key rotation, got %+v", res)
	}

	// Missing primary key fails closed even if prev is set.
	if res := VerifyApprovalSignal("", prev, rotReq); res.Valid || res.Reason != "hmac_key_missing" {
		t.Fatalf("expected hmac_key_missing, got %+v", res)
	}

	// Malformed signature reports fixed reason without echoing input.
	mal := req
	mal.Signature = "bad-attacker-payload"
	mal.By = "evil-actor-name"
	if res := VerifyApprovalSignal(primary, "", mal); res.Valid || res.Reason != "signature_malformed" || strings.Contains(res.Reason, "evil") {
		t.Fatalf("unexpected malformed result: %+v", res)
	}

	// Tampering any single bound field fails verification.
	tampers := []func(*VerifySignatureRequest){
		func(r *VerifySignatureRequest) { r.WorkflowID += "-x" },
		func(r *VerifySignatureRequest) { r.PathRunID += "-x" },
		func(r *VerifySignatureRequest) { r.Approved = !r.Approved },
		func(r *VerifySignatureRequest) { r.By = "charlie" },
		func(r *VerifySignatureRequest) { r.ProposalDigest = "sha256:prop-2" },
		func(r *VerifySignatureRequest) { r.PreviewDigest = "sha256:prev-2" },
		func(r *VerifySignatureRequest) { r.ExpiresAt = "2026-12-30T00:00:00Z" },
	}
	for i, fn := range tampers {
		tampered := req
		fn(&tampered)
		if res := VerifyApprovalSignal(primary, prev, tampered); res.Valid || res.Reason != "signature_mismatch" {
			t.Fatalf("tamper[%d] unexpectedly accepted or wrong reason: %+v", i, res)
		}
	}
}
