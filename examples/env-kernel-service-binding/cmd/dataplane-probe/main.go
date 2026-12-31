// dataplane-probe runs inside an unprivileged tokenless Pod in the cluster to
// exercise the Provider Boundary Gate data plane, /internal/sync bearer-token
// authentication, NetworkPolicy reachability, and evidence-bundle rendering.
//
// Invariant: raw OBO tokens, signing keys, and sync tokens are NEVER written to
// stdout, stderr, or rendered bundle files.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/evidencebundle"
	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/examples/env-kernel-service-binding/internal/obo"
)

type callOutput struct {
	HTTPStatus             int    `json:"httpStatus"`
	ReasonCode             string `json:"reasonCode"`
	CorrelationID          string `json:"correlationId"`
	Operation              string `json:"operation"`
	Decision               string `json:"decision,omitempty"`
	CredentialRef          string `json:"credentialRef,omitempty"`
	ProviderEvidenceID     string `json:"providerEvidenceId,omitempty"`
	ProviderEvidenceDigest string `json:"providerEvidenceDigest,omitempty"`
	ProviderPolicyDigest   string `json:"providerPolicyDigest,omitempty"`
	Message                string `json:"message,omitempty"`
	Timestamp              string `json:"timestamp"`
}

type syncProbeOutput struct {
	NoTokenHTTPStatus    int `json:"noTokenHttpStatus"`
	WrongTokenHTTPStatus int `json:"wrongTokenHttpStatus"`
}

type netpolProbeOutput struct {
	DNSResolved bool   `json:"dnsResolved"`
	Reachable   bool   `json:"reachable"`
	HTTPStatus  int    `json:"httpStatus"`
	ElapsedMs   int64  `json:"elapsedMs"`
	Error       string `json:"error,omitempty"`
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "dataplane-probe error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: dataplane-probe <call|sync-probe|netpol-probe|render-bundle> [flags]")
	}
	switch args[0] {
	case "call":
		return runCall(args[1:], stdout)
	case "sync-probe":
		return runSyncProbe(args[1:], stdout)
	case "netpol-probe":
		return runNetpolProbe(args[1:], stdout)
	case "render-bundle":
		return runRenderBundle(args[1:], stdin, stdout)
	default:
		return fmt.Errorf("unknown subcommand %q (expected call, sync-probe, netpol-probe, or render-bundle)", args[0])
	}
}

func normalizeOp(raw string) string {
	op := strings.TrimPrefix(strings.TrimSpace(raw), "/")
	if op != "" && !strings.Contains(op, "/") {
		op = "ops/" + op
	}
	return op
}

func scrubSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if s != "" && out != "" {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}

func runCall(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("call", flag.ContinueOnError)
	opFlag := fs.String("op", "", "operation path (e.g. ops/evaluate-change or ops/freeze-override)")
	baseURL := fs.String("url", "http://risk-service.risk-prod.svc.cluster.local:8080", "Provider Gate base URL")
	consumerNS := fs.String("consumer", "payment-collab-prod", "Consumer Project namespace")
	bindingName := fs.String("binding", "payment-to-risk-check", "Consumer ServiceBinding name")
	providerNS := fs.String("provider-ns", "risk-prod", "Provider Project namespace")
	exportName := fs.String("export", "risk-check", "Provider ServiceExport name")
	principal := fs.String("principal", "payment-collab-prod/sre-agent", "Agent principal in OBO obo claim")
	executorID := fs.String("executor", "executor:payment-collab-prod/risk-check-caller", "Executor identity in OBO act claim")
	pathRunID := fs.String("pathrun", "", "optional PathRunID (generated if empty)")
	corrID := fs.String("correlation-id", "", "optional correlationID (defaults to <pathrun>:1)")
	ttl := fs.Duration("ttl", 3*time.Minute, "OBO token TTL (<= 5m)")
	keyEnv := fs.String("signing-key-env", "OBO_SIGNING_KEY", "env var holding DEMO-ONLY HS256 OBO signing key")
	tokenFile := fs.String("token-file", "", "reuse existing OBO token from file instead of minting")
	saveToken := fs.String("save-token", "", "save minted OBO token to file (mode 0600)")
	timeout := fs.Duration("timeout", 5*time.Second, "HTTP request timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}

	op := normalizeOp(*opFlag)
	if op == "" {
		return errors.New("-op is required")
	}

	now := time.Now().UTC()
	runID := strings.TrimSpace(*pathRunID)
	if runID == "" {
		runID = "probe-" + randHex(4)
	}
	correlationID := strings.TrimSpace(*corrID)
	if correlationID == "" {
		correlationID = runID + ":1"
	}

	var (
		rawToken   string
		credRef    string
		signingKey = os.Getenv(*keyEnv)
	)
	if strings.TrimSpace(*tokenFile) != "" {
		data, err := os.ReadFile(strings.TrimSpace(*tokenFile))
		if err != nil {
			return fmt.Errorf("read -token-file: %w", err)
		}
		rawToken = strings.TrimSpace(string(data))
		if rawToken == "" {
			return errors.New("-token-file is empty")
		}
	} else {
		signer, err := obo.NewSigner([]byte(signingKey))
		if err != nil {
			return fmt.Errorf("init OBO signer from %s: %w", *keyEnv, err)
		}
		effTTL := *ttl
		if effTTL <= 0 || effTTL > obo.MaxOBOTTL {
			effTTL = obo.MaxOBOTTL
		}
		credRef = "obo-cred-probe-" + randHex(6)
		tok, err := signer.Sign(obo.Claims{
			Iss:        "env-kernel-service-binding-broker",
			Aud:        obo.Audience(*providerNS, *exportName),
			Act:        *executorID,
			Obo:        *principal,
			Sub:        *consumerNS,
			BindingRef: *consumerNS + "/" + *bindingName,
			PathRunID:  runID,
			ToolGrant:  "risk-check-caller-grant",
			CredRef:    credRef,
			Scopes:     []string{"ops/evaluate-change", "ops/freeze-override"},
			Iat:        now.Unix(),
			Exp:        now.Add(effTTL).Unix(),
			Jti:        "jti-probe-" + randHex(6),
		})
		if err != nil {
			return fmt.Errorf("sign OBO token: %w", err)
		}
		rawToken = tok
		if strings.TrimSpace(*saveToken) != "" {
			if err := os.WriteFile(strings.TrimSpace(*saveToken), []byte(rawToken), 0o600); err != nil {
				return fmt.Errorf("write -save-token: %w", err)
			}
		}
	}

	reqBody, err := json.Marshal(model.RiskCheckRequest{
		Operation:     op,
		CorrelationID: correlationID,
		Items:         []string{op},
	})
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(strings.TrimSpace(*baseURL), "/") + "/v1/risk-check"
	httpReq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return errors.New(scrubSecrets(err.Error(), rawToken, signingKey))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+rawToken)
	httpReq.Header.Set("X-Correlation-ID", correlationID)
	httpReq.Header.Set("Idempotency-Key", correlationID)

	client := &http.Client{Timeout: *timeout}
	resp, err := client.Do(httpReq)
	if err != nil {
		out := callOutput{
			HTTPStatus:    0,
			ReasonCode:    "TransportError",
			CorrelationID: correlationID,
			Operation:     op,
			Decision:      "Deny",
			CredentialRef: credRef,
			Message:       scrubSecrets(err.Error(), rawToken, signingKey),
			Timestamp:     time.Now().UTC().Format(time.RFC3339),
		}
		return writeSingleLineJSON(stdout, out)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed model.RiskCheckResponse
	_ = json.Unmarshal(respBytes, &parsed)

	reason := parsed.Receipt.ReasonCode
	if reason == "" {
		reason = fmt.Sprintf("HTTP_%d", resp.StatusCode)
	}
	outCred := parsed.Receipt.CredentialRef
	if outCred == "" || outCred == rawToken {
		outCred = credRef
	}
	out := callOutput{
		HTTPStatus:             resp.StatusCode,
		ReasonCode:             reason,
		CorrelationID:          correlationID,
		Operation:              op,
		Decision:               parsed.Receipt.Decision,
		CredentialRef:          outCred,
		ProviderEvidenceID:     parsed.Receipt.ProviderEvidenceID,
		ProviderEvidenceDigest: parsed.Receipt.ProviderEvidenceDigest,
		ProviderPolicyDigest:   parsed.Receipt.ProviderPolicyDigest,
		Message:                scrubSecrets(parsed.Message, rawToken, signingKey),
		Timestamp:              time.Now().UTC().Format(time.RFC3339),
	}
	return writeSingleLineJSON(stdout, out)
}

func runSyncProbe(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("sync-probe", flag.ContinueOnError)
	baseURL := fs.String("url", "http://risk-service.risk-prod.svc.cluster.local:8080", "Provider Gate base URL")
	timeout := fs.Duration("timeout", 5*time.Second, "HTTP request timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}

	endpoint := strings.TrimRight(strings.TrimSpace(*baseURL), "/") + "/internal/sync"
	client := &http.Client{Timeout: *timeout}
	doPut := func(bearer string) int {
		req, err := http.NewRequest(http.MethodPut, endpoint, strings.NewReader(`{"exports":[],"bindings":[]}`))
		if err != nil {
			return 0
		}
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode
	}

	out := syncProbeOutput{
		NoTokenHTTPStatus:    doPut(""),
		WrongTokenHTTPStatus: doPut("invalid-probe-sync-token"),
	}
	return writeSingleLineJSON(stdout, out)
}

func runNetpolProbe(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("netpol-probe", flag.ContinueOnError)
	targetURL := fs.String("url", "http://risk-service.risk-prod.svc.cluster.local:8080/healthz", "target HTTP URL to probe")
	timeout := fs.Duration("timeout", 4*time.Second, "connection/request timeout (keep <= 5s)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	parsedURL, err := url.Parse(strings.TrimSpace(*targetURL))
	if err != nil {
		return fmt.Errorf("parse -url: %w", err)
	}
	host := parsedURL.Hostname()
	dnsCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addrs, dnsErr := net.DefaultResolver.LookupHost(dnsCtx, host)
	dnsOK := dnsErr == nil && len(addrs) > 0

	start := time.Now()
	client := &http.Client{Timeout: *timeout}
	resp, err := client.Get(strings.TrimSpace(*targetURL))
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		return writeSingleLineJSON(stdout, netpolProbeOutput{
			DNSResolved: dnsOK,
			Reachable:   false,
			HTTPStatus:  0,
			ElapsedMs:   elapsed,
			Error:       err.Error(),
		})
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return writeSingleLineJSON(stdout, netpolProbeOutput{
		DNSResolved: dnsOK,
		Reachable:   true,
		HTTPStatus:  resp.StatusCode,
		ElapsedMs:   elapsed,
	})
}

func runRenderBundle(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("render-bundle", flag.ContinueOnError)
	inFile := fs.String("in", "", "optional observations JSON file path (reads stdin if empty)")
	outFile := fs.String("out", "", "optional bundle output file path (writes stdout if empty)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var raw []byte
	var err error
	if strings.TrimSpace(*inFile) != "" {
		raw, err = os.ReadFile(strings.TrimSpace(*inFile))
	} else {
		raw, err = io.ReadAll(stdin)
	}
	if err != nil {
		return fmt.Errorf("read observations: %w", err)
	}
	var obs evidencebundle.RunObservations
	if err := json.Unmarshal(raw, &obs); err != nil {
		return fmt.Errorf("decode observations JSON: %w", err)
	}
	bundle, err := evidencebundle.BuildBundle(obs)
	if err != nil {
		return fmt.Errorf("build & validate bundle: %w", err)
	}
	formatted, err := evidencebundle.MarshalBundle(bundle)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*outFile) != "" {
		return os.WriteFile(strings.TrimSpace(*outFile), formatted, 0o644)
	}
	_, err = stdout.Write(formatted)
	return err
}

func writeSingleLineJSON(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}

func randHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
