// Package obo implements DEMO-GRADE short-lived On-Behalf-Of (OBO) delegation
// tokens and a contract.CredentialBroker backed by live ServiceBinding lookups.
//
// WARNING: Signer uses HMAC-SHA256 (HS256) with a shared demo key purely to
// prove the ADR-0006 broker contract and cross-Project OBO semantics. Production
// deployments replace Signer/Broker with SPIRE/SPIFFE JWT-SVID or Vault OIDC/STS
// implementing the exact same contract.CredentialBroker interface.
package obo

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MaxOBOTTL caps OBO delegation token lifetime at 5 minutes (strictly under
// the kernel's 15m PlatformMaxCredentialTTL).
const MaxOBOTTL = 5 * time.Minute

var (
	ErrTokenMalformed = errors.New("obo token malformed")
	ErrTokenSignature = errors.New("obo token signature invalid")
	ErrTokenExpired   = errors.New("obo token expired")
	ErrTokenAudience  = errors.New("obo token audience mismatch")
	ErrTokenClaims    = errors.New("obo token claims invalid")
)

// Claims encodes the dual-subject delegation identity (act=Executor, obo=Agent).
type Claims struct {
	Iss           string   `json:"iss"`
	Aud           string   `json:"aud"`
	Act           string   `json:"act"`
	Obo           string   `json:"obo"`
	Sub           string   `json:"sub"`
	BindingRef    string   `json:"bindingRef"`
	BindingDigest string   `json:"bindingDigest,omitempty"`
	PathRunID     string   `json:"pathRunID"`
	ToolGrant     string   `json:"toolGrant"`
	CredRef       string   `json:"credRef"`
	Scopes        []string `json:"scopes"`
	Iat           int64    `json:"iat"`
	Exp           int64    `json:"exp"`
	Jti           string   `json:"jti"`
}

// Audience returns the canonical Provider audience string.
func Audience(providerNS, exportName string) string {
	return "serviceexport:" + providerNS + "/" + exportName
}

// Signer signs and verifies HS256 OBO delegation tokens.
type Signer struct {
	secret []byte
}

// NewSigner constructs a Signer using the provided shared key (must be >= 16 bytes).
func NewSigner(secret []byte) (*Signer, error) {
	if len(secret) < 16 {
		return nil, errors.New("obo signing key must be at least 16 bytes")
	}
	cp := make([]byte, len(secret))
	copy(cp, secret)
	return &Signer{secret: cp}, nil
}

// Sign produces a compact "header.payload.signature" HS256 token.
func (s *Signer) Sign(c Claims) (string, error) {
	if err := validateClaimsStructure(c); err != nil {
		return "", err
	}
	headerJSON, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}{Alg: "HS256", Typ: "JWT"})
	if err != nil {
		return "", err
	}
	payloadJSON, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	h := base64.RawURLEncoding.EncodeToString(headerJSON)
	p := base64.RawURLEncoding.EncodeToString(payloadJSON)
	unsigned := h + "." + p
	sig := s.computeMAC(unsigned)
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Verify checks token structure, algorithm, HMAC signature, expiration, and audience.
func (s *Signer) Verify(token, expectedAud string, now time.Time) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, ErrTokenMalformed
	}
	unsigned := parts[0] + "." + parts[1]
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Claims{}, ErrTokenMalformed
	}
	wantSig := s.computeMAC(unsigned)
	if !hmac.Equal(gotSig, wantSig) {
		return Claims{}, ErrTokenSignature
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, ErrTokenMalformed
	}
	var hdr struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil || hdr.Alg != "HS256" {
		return Claims{}, ErrTokenMalformed
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, ErrTokenMalformed
	}
	var c Claims
	if err := json.Unmarshal(payloadBytes, &c); err != nil {
		return Claims{}, ErrTokenMalformed
	}
	if err := validateClaimsStructure(c); err != nil {
		return Claims{}, err
	}
	if expectedAud != "" && c.Aud != expectedAud {
		return Claims{}, fmt.Errorf("%w: got %q want %q", ErrTokenAudience, c.Aud, expectedAud)
	}
	if now.Unix() >= c.Exp {
		return Claims{}, fmt.Errorf("%w: exp=%d now=%d", ErrTokenExpired, c.Exp, now.Unix())
	}
	return c, nil
}

func (s *Signer) computeMAC(unsigned string) []byte {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(unsigned))
	return mac.Sum(nil)
}

func validateClaimsStructure(c Claims) error {
	switch {
	case strings.TrimSpace(c.Aud) == "":
		return fmt.Errorf("%w: aud is required", ErrTokenClaims)
	case strings.TrimSpace(c.Act) == "":
		return fmt.Errorf("%w: act (executor) is required", ErrTokenClaims)
	case strings.TrimSpace(c.Obo) == "":
		return fmt.Errorf("%w: obo (agent) is required", ErrTokenClaims)
	case strings.TrimSpace(c.BindingRef) == "":
		return fmt.Errorf("%w: bindingRef is required", ErrTokenClaims)
	case strings.TrimSpace(c.CredRef) == "":
		return fmt.Errorf("%w: credRef is required", ErrTokenClaims)
	case strings.TrimSpace(c.PathRunID) == "":
		return fmt.Errorf("%w: pathRunID is required", ErrTokenClaims)
	case len(c.Scopes) == 0:
		return fmt.Errorf("%w: scopes must be non-empty", ErrTokenClaims)
	case c.Exp <= c.Iat:
		return fmt.Errorf("%w: exp must be after iat", ErrTokenClaims)
	}
	for _, sc := range c.Scopes {
		trimmed := strings.TrimSpace(sc)
		if trimmed == "" || trimmed == "*" {
			return fmt.Errorf("%w: invalid scope %q", ErrTokenClaims, sc)
		}
	}
	return nil
}
