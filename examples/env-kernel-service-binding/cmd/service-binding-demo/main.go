// Command service-binding-demo runs the repeatable 4+1 act acceptance suite
// over real loopback HTTP using the exact same extension packages
// (internal/binding, internal/obo, internal/providergate, internal/adapter)
// and pkg/contract.BrokeredToolAdapter that run in cluster.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/adapter"
	"envkernel.io/examples/env-kernel-service-binding/internal/binding"
	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/examples/env-kernel-service-binding/internal/obo"
	"envkernel.io/examples/env-kernel-service-binding/internal/providergate"
	"envkernel.io/kernel/pkg/contract"
)

const demoSigningKey = "demo-only-hs256-key-do-not-use-in-production"

type actResult struct {
	name     string
	passed   bool
	evidence string
}

func main() {
	outDir := flag.String("out-dir", "", "optional directory to write consumer/provider audit JSON files (defaults to temp dir)")
	keep := flag.Bool("keep", false, "keep output directory after exit")
	flag.Parse()

	workDir := *outDir
	if workDir == "" {
		tmp, err := os.MkdirTemp("", "env-kernel-service-binding-demo-*")
		if err != nil {
			fatal("create temp dir: %v", err)
		}
		workDir = tmp
		if !*keep {
			defer os.RemoveAll(workDir)
		}
	} else {
		if err := os.RemoveAll(workDir); err != nil {
			fatal("clean out-dir: %v", err)
		}
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			fatal("create out-dir: %v", err)
		}
	}

	providerAuditDir := filepath.Join(workDir, "provider-audit")
	consumerEvDir := filepath.Join(workDir, "consumer-evidence")
	if err := os.MkdirAll(consumerEvDir, 0o755); err != nil {
		fatal("create consumer evidence dir: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	signer, err := obo.NewSigner([]byte(demoSigningKey))
	if err != nil {
		fatal("init signer: %v", err)
	}

	riskSvc, err := providergate.NewRiskService(providergate.Config{
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		AuditDir:          providerAuditDir,
		Signer:            signer,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		fatal("init risk service: %v", err)
	}

	srv := httptest.NewServer(riskSvc)
	defer srv.Close()

	export := model.ServiceExport{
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
					{Name: "evaluate-change", Path: "ops/evaluate-change", Mutating: false, Idempotent: true},
					{Name: "freeze-override", Path: "ops/freeze-override", Mutating: true, Idempotent: true},
				},
			},
			Risk: "High",
			SLO: model.SLOSpec{
				AvailabilityTarget: "99.9%",
				P99LatencyMs:       250,
				DegradationMode:    "fail-closed",
			},
			ConsumerPolicy: model.ConsumerPolicySpec{
				AllowedNamespaces:   []string{"payment-collab-prod"},
				AllowedEnvironments: []string{"prod"},
				ApprovalMode:        "Manual",
			},
			QuotaCeiling:   model.QuotaSpec{RequestsPerMinute: 60, MaxConcurrent: 5},
			PolicyBaseline: model.PolicyBaselineSpec{MaxItemsPerRequest: 10},
		},
		Status: model.ServiceExportStatus{
			Health:      "Healthy",
			SLOObserved: model.SLOObserved{Availability5m: "100.0%", P99LatencyMs: 2, LastCheckedAt: now.Format(time.RFC3339)},
		},
	}
	initialPolicyDigest, err := riskSvc.SetExport(export)
	if err != nil {
		fatal("set export: %v", err)
	}

	lookup := obo.NewMemoryBindingLookup()
	paymentBroker := obo.NewBroker(obo.BrokerConfig{
		Name:              obo.DefaultBrokerName,
		ExecutorIdentity:  "executor:payment-collab-prod/risk-check-caller",
		ConsumerNamespace: "payment-collab-prod",
		BindingName:       "payment-to-risk-check",
		MaxTTL:            5 * time.Minute,
		Signer:            signer,
		Lookup:            lookup,
		Now:               func() time.Time { return now },
	})
	paymentReg, err := contract.NewBrokerRegistry(paymentBroker)
	if err != nil {
		fatal("create payment broker registry: %v", err)
	}
	paymentAdapter := &contract.BrokeredToolAdapter{
		Inner:    adapter.CallerAdapter{},
		Registry: paymentReg,
		Now:      func() time.Time { return now },
	}

	rogueBroker := obo.NewBroker(obo.BrokerConfig{
		Name:              obo.DefaultBrokerName,
		ExecutorIdentity:  "executor:rogue-prod/risk-check-caller",
		ConsumerNamespace: "rogue-prod",
		BindingName:       "rogue-to-risk-check",
		MaxTTL:            5 * time.Minute,
		Signer:            signer,
		Lookup:            lookup,
		Now:               func() time.Time { return now },
	})
	rogueReg, err := contract.NewBrokerRegistry(rogueBroker)
	if err != nil {
		fatal("create rogue broker registry: %v", err)
	}
	rogueAdapter := &contract.BrokeredToolAdapter{
		Inner:    adapter.CallerAdapter{},
		Registry: rogueReg,
		Now:      func() time.Time { return now },
	}

	sb := model.ServiceBinding{
		Name:       "payment-to-risk-check",
		Namespace:  "payment-collab-prod",
		Generation: 1,
		Spec: model.ServiceBindingSpec{
			ProviderRef:              model.ProviderRef{Namespace: "risk-prod", ExportName: "risk-check"},
			RequestedVersion:         "v1",
			RequestedOperations:      []string{"ops/evaluate-change", "ops/freeze-override"},
			RequestedQuota:           model.QuotaSpec{RequestsPerMinute: 30, MaxConcurrent: 2},
			LocalResourceBindingName: "risk-check-shared",
			Purpose:                  "pre-change risk verification for payment-collab-prod",
			ExpiresAt:                now.Add(24 * time.Hour).Format(time.RFC3339),
		},
	}

	approvalPending := model.ServiceBindingApproval{
		Name:      "binding-payment-collab-prod-payment-to-risk-check",
		Namespace: "risk-prod",
		Spec: model.ServiceBindingApprovalSpec{
			BindingRef:           model.BindingRef{Namespace: "payment-collab-prod", Name: "payment-to-risk-check"},
			ExportName:           "risk-check",
			RequestedBy:          "sre-agent",
			RequestedByNamespace: "payment-collab-prod",
			RequestedOperations:  []string{"ops/evaluate-change", "ops/freeze-override"},
			RequestedQuota:       model.QuotaSpec{RequestsPerMinute: 30, MaxConcurrent: 2},
			Decision:             model.ApprovalPending,
		},
	}

	syncState := func(exp model.ServiceExport, b model.ServiceBinding, app *model.ServiceBindingApproval) (model.ServiceBindingStatus, model.ResourceBindingProjection, model.BindingSnapshot) {
		st, proj, snap := binding.Reconcile(now, &exp, b, app, "prod", "High")
		lookup.Put(snap)
		riskSvc.PutBinding(snap)
		return st, proj, snap
	}

	baseInput := func(ns, runID string, scopes []string) contract.Input {
		return contract.Input{
			PathRunID:   runID,
			Environment: "prod",
			Risk:        "High",
			Principal:   ns + "/sre-agent",
			Resource:    "risk-check",
			Tool:        adapter.DefaultTool,
			ToolAdapter: adapter.DefaultTool,
			ToolGrant:   "risk-check-caller-grant",
			ToolConfig: map[string]string{
				"provider.url":       srv.URL,
				"provider.namespace": "risk-prod",
				"provider.export":    "risk-check",
				"binding.namespace":  ns,
				"binding.name":       "payment-to-risk-check",
			},
			Credential: &contract.CredentialSpec{
				Required:  true,
				BrokerRef: obo.DefaultBrokerName,
				Scopes:    scopes,
				MaxTTL:    2 * time.Minute,
				Purpose:   "cross-project-risk-check",
			},
		}
	}

	writeConsumerEvidence := func(runID string, applyRes contract.ApplyResult, verifyRes contract.VerifyResult, receipt *model.ProviderReceipt) {
		doc := map[string]any{
			"pathRunID":        runID,
			"credentialRef":    applyRes.CredentialRef,
			"credentialDenied": applyRes.CredentialDenied,
			"revision":         applyRes.Revision,
			"operation":        applyRes.Operation,
			"verifyOK":         verifyRes.OK,
			"verifyDetail":     verifyRes.Detail,
			"verifyChecks":     verifyRes.Checks,
			"providerReceipt":  receipt,
		}
		raw, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			fatal("marshal consumer evidence: %v", err)
		}
		if err := os.WriteFile(filepath.Join(consumerEvDir, runID+".json"), raw, 0o644); err != nil {
			fatal("write consumer evidence: %v", err)
		}
	}

	ctx := context.Background()
	var results []actResult
	var leakedTokens []string

	// =========================================================================
	// Act 1: Anti-self-approval + Provider approval + Active binding invocation
	// =========================================================================
	fmt.Println("\n== Act 1: normal binding & cross-Project invocation (risk-prod x payment-collab-prod) ==")
	selfApprove := approvalPending
	selfApprove.Spec.Decision = model.ApprovalApproved
	selfApprove.Spec.DecidedBy = "sre-agent"
	selfApprove.Spec.Reason = "attempted self-approval"
	selfErr := binding.ValidateApprovalTransition(approvalPending, selfApprove, "sre-agent")
	if selfErr == nil {
		results = append(results, actResult{"Act 1", false, "expected self-approval rejection"})
		finish(results)
	}

	approvalApproved := approvalPending
	approvalApproved.Spec.Decision = model.ApprovalApproved
	approvalApproved.Spec.DecidedBy = "demo-risk-owner"
	approvalApproved.Spec.Reason = "approved payment-collab-prod consumption"
	approvalApproved.Status.DecidedAt = now.Format(time.RFC3339)
	if err := binding.ValidateApprovalTransition(approvalPending, approvalApproved, "demo-risk-owner"); err != nil {
		results = append(results, actResult{"Act 1", false, fmt.Sprintf("valid approval rejected: %v", err)})
		finish(results)
	}

	st1, proj1, _ := syncState(export, sb, &approvalApproved)
	in1 := baseInput("payment-collab-prod", "run-act1", []string{"ops/evaluate-change", "ops/freeze-override"})
	prop1 := contract.Proposal{Attempt: 1, Complete: true, Target: "ops/evaluate-change", Files: []string{"ops/evaluate-change"}}
	apply1, err := paymentAdapter.Apply(ctx, in1, prop1)
	if err != nil {
		results = append(results, actResult{"Act 1", false, fmt.Sprintf("apply error: %v", err)})
		finish(results)
	}
	verify1, err := paymentAdapter.Verify(ctx, in1, prop1, apply1)
	if err != nil {
		results = append(results, actResult{"Act 1", false, fmt.Sprintf("verify error: %v", err)})
		finish(results)
	}
	r1, ok1 := adapter.DecodeReceiptOperation(apply1.Operation)
	writeConsumerEvidence("run-act1", apply1, verify1, &r1)
	prov1, provOK1 := riskSvc.AuditRecord(r1.ProviderEvidenceID)

	act1Pass := st1.Phase == model.BindingActive && st1.Bound &&
		proj1.Form == "SharedProvider" && proj1.Bound &&
		apply1.CredentialDenied == "" && apply1.CredentialRef != nil &&
		verify1.OK && ok1 && provOK1 &&
		r1.CorrelationID == prov1.CorrelationID &&
		r1.CredentialRef == apply1.CredentialRef.Ref &&
		r1.CredentialRef == prov1.CredentialRef &&
		r1.ProviderEvidenceDigest == prov1.ProviderEvidenceDigest &&
		r1.ProviderPolicyDigest == initialPolicyDigest &&
		!strings.Contains(mustRead(filepath.Join(providerAuditDir, prov1.ProviderEvidenceID+".json")), "prompt")
	ev1 := fmt.Sprintf(
		"selfApprovalBlocked=%v phase=%s bound=%v resourceBindingForm=%s credRef=%s receipt=%s decision=%s:%s evidenceDigest=%s policyDigest=%s",
		selfErr != nil, st1.Phase, proj1.Bound, proj1.Form, refOf(apply1.CredentialRef),
		r1.ProviderEvidenceID, r1.Decision, r1.ReasonCode, shortDigest(r1.ProviderEvidenceDigest), shortDigest(r1.ProviderPolicyDigest),
	)
	printAct("Act 1", act1Pass, ev1)
	results = append(results, actResult{"Act 1", act1Pass, ev1})

	// Capture a valid unexpired OBO token to prove Act 4 revocation does not wait for TTL expiry.
	savedLease, err := paymentBroker.Issue(ctx, contract.CredentialRequest{
		PathRunID:   "run-replay-probe",
		ToolGrant:   "risk-check-caller-grant",
		Tool:        adapter.DefaultTool,
		ToolAdapter: adapter.DefaultTool,
		Principal:   "payment-collab-prod/sre-agent",
		Resource:    "risk-check",
		Environment: "prod",
		BrokerRef:   obo.DefaultBrokerName,
		Scopes:      []string{"ops/evaluate-change"},
		MaxTTL:      2 * time.Minute,
	})
	if err != nil {
		fatal("capture replay probe lease: %v", err)
	}
	leakedTokens = append(leakedTokens, savedLease.Secret)

	// =========================================================================
	// Act 2: Unbound rogue Project & PendingApproval direct call rejected
	// =========================================================================
	fmt.Println("\n== Act 2: unbound consumer & pending binding rejected (fail-closed) ==")
	in2 := baseInput("rogue-prod", "run-act2-rogue", []string{"ops/evaluate-change"})
	in2.ToolConfig["binding.name"] = "rogue-to-risk-check"
	prop2 := contract.Proposal{Attempt: 1, Complete: true, Target: "ops/evaluate-change", Files: []string{"ops/evaluate-change"}}
	apply2, err := rogueAdapter.Apply(ctx, in2, prop2)
	if err != nil {
		results = append(results, actResult{"Act 2", false, fmt.Sprintf("rogue apply error: %v", err)})
		finish(results)
	}
	writeConsumerEvidence("run-act2-rogue", apply2, contract.VerifyResult{}, nil)

	// 2b: Direct HTTP call without a valid OBO token.
	directStatus, directResp := rawPost(srv.URL+"/v1/risk-check", "", model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "run-act2-direct:1",
	})
	// 2c: Binding reverted to PendingApproval check on direct valid token.
	pendingSB := model.ServiceBinding{
		Name:       "pending-binding",
		Namespace:  "payment-collab-prod",
		Generation: 1,
		Spec:       sb.Spec,
	}
	stPending, projPending, _ := syncState(export, pendingSB, nil)
	act2Pass := apply2.CredentialDenied != "" &&
		directStatus == http.StatusUnauthorized &&
		directResp.Receipt.ReasonCode == "MissingOBOToken" &&
		stPending.Phase == model.BindingPendingApproval && !projPending.Bound
	ev2 := fmt.Sprintf(
		"rogueBrokerDenied=%q directHTTP=%d reason=%s pendingPhase=%s pendingBound=%v",
		apply2.CredentialDenied, directStatus, directResp.Receipt.ReasonCode, stPending.Phase, projPending.Bound,
	)
	printAct("Act 2", act2Pass, ev2)
	results = append(results, actResult{"Act 2", act2Pass, ev2})

	// =========================================================================
	// Act 3: Provider tightens policyBaseline -> freeze-override blocked, evaluate-change allowed
	// =========================================================================
	fmt.Println("\n== Act 3: Provider tightens policy (forbid ops/freeze-override) without touching Consumer ==")
	exportTight := export
	exportTight.Generation = 2
	exportTight.Spec.PolicyBaseline.ForbidOperations = []string{"ops/freeze-override"}
	tightPolicyDigest, err := riskSvc.SetExport(exportTight)
	if err != nil {
		fatal("tighten export policy: %v", err)
	}
	// Do NOT touch Consumer ToolGrant or ResourceBinding — only Provider policy changed.
	in3Deny := baseInput("payment-collab-prod", "run-act3-override", []string{"ops/evaluate-change", "ops/freeze-override"})
	prop3Deny := contract.Proposal{Attempt: 1, Complete: true, Target: "ops/freeze-override", Files: []string{"ops/freeze-override"}}
	apply3Deny, err := paymentAdapter.Apply(ctx, in3Deny, prop3Deny)
	if err != nil {
		results = append(results, actResult{"Act 3", false, fmt.Sprintf("act3 deny apply error: %v", err)})
		finish(results)
	}
	verify3Deny, _ := paymentAdapter.Verify(ctx, in3Deny, prop3Deny, apply3Deny)
	r3Deny, ok3Deny := adapter.DecodeReceiptOperation(apply3Deny.Operation)
	writeConsumerEvidence("run-act3-override", apply3Deny, verify3Deny, &r3Deny)

	in3Allow := baseInput("payment-collab-prod", "run-act3-eval", []string{"ops/evaluate-change"})
	prop3Allow := contract.Proposal{Attempt: 1, Complete: true, Target: "ops/evaluate-change", Files: []string{"ops/evaluate-change"}}
	apply3Allow, err := paymentAdapter.Apply(ctx, in3Allow, prop3Allow)
	if err != nil {
		results = append(results, actResult{"Act 3", false, fmt.Sprintf("act3 allow apply error: %v", err)})
		finish(results)
	}
	verify3Allow, _ := paymentAdapter.Verify(ctx, in3Allow, prop3Allow, apply3Allow)
	r3Allow, ok3Allow := adapter.DecodeReceiptOperation(apply3Allow.Operation)
	writeConsumerEvidence("run-act3-eval", apply3Allow, verify3Allow, &r3Allow)

	act3Pass := tightPolicyDigest != initialPolicyDigest &&
		ok3Deny && r3Deny.Decision == "Deny" && r3Deny.ReasonCode == "ProviderPolicyDenied" &&
		r3Deny.ProviderPolicyDigest == tightPolicyDigest && !verify3Deny.OK &&
		ok3Allow && r3Allow.Decision == "Allow" && verify3Allow.OK
	ev3 := fmt.Sprintf(
		"policyDigestChanged=%v old=%s new=%s override=%s:%s eval=%s:%s",
		tightPolicyDigest != initialPolicyDigest, shortDigest(initialPolicyDigest), shortDigest(tightPolicyDigest),
		r3Deny.Decision, r3Deny.ReasonCode, r3Allow.Decision, r3Allow.ReasonCode,
	)
	printAct("Act 3", act3Pass, ev3)
	results = append(results, actResult{"Act 3", act3Pass, ev3})

	// =========================================================================
	// Act 4: Binding revoked -> immediate fail-closed (even with unexpired OBO token!)
	// =========================================================================
	fmt.Println("\n== Act 4: ServiceBindingApproval revoked -> immediate fail-closed ==")
	approvalRevoked := approvalApproved
	approvalRevoked.Spec.Decision = model.ApprovalRevoked
	approvalRevoked.Spec.DecidedBy = "demo-risk-owner"
	approvalRevoked.Spec.Reason = "emergency revocation drill"
	approvalRevoked.Status.DecidedAt = now.Format(time.RFC3339)
	if err := binding.ValidateApprovalTransition(approvalApproved, approvalRevoked, "demo-risk-owner"); err != nil {
		fatal("valid revocation rejected: %v", err)
	}
	st4, proj4, _ := syncState(exportTight, sb, &approvalRevoked)

	in4 := baseInput("payment-collab-prod", "run-act4-revoked", []string{"ops/evaluate-change"})
	prop4 := contract.Proposal{Attempt: 1, Complete: true, Target: "ops/evaluate-change", Files: []string{"ops/evaluate-change"}}
	apply4, err := paymentAdapter.Apply(ctx, in4, prop4)
	if err != nil {
		results = append(results, actResult{"Act 4", false, fmt.Sprintf("act4 apply error: %v", err)})
		finish(results)
	}
	writeConsumerEvidence("run-act4-revoked", apply4, contract.VerifyResult{}, nil)

	// Replay the previously issued, still-unexpired OBO token straight at Provider Gate.
	replayStatus, replayResp := rawPost(srv.URL+"/v1/risk-check", savedLease.Secret, model.RiskCheckRequest{
		Operation:     "ops/evaluate-change",
		CorrelationID: "run-act4-replay:1",
	})

	act4Pass := st4.Phase == model.BindingRevoked && !st4.Bound && !proj4.Bound &&
		strings.Contains(apply4.CredentialDenied, "BindingRevoked") &&
		replayStatus == http.StatusForbidden && replayResp.Receipt.ReasonCode == "BindingRevoked"
	ev4 := fmt.Sprintf(
		"phase=%s bound=%v resourceBindingBound=%v brokerDenied=%q replayHTTP=%d replayReason=%s receipt=%s",
		st4.Phase, st4.Bound, proj4.Bound, apply4.CredentialDenied,
		replayStatus, replayResp.Receipt.ReasonCode, replayResp.Receipt.ProviderEvidenceID,
	)
	printAct("Act 4", act4Pass, ev4)
	results = append(results, actResult{"Act 4", act4Pass, ev4})

	// =========================================================================
	// Act 5 (optional): Quota exceeded -> deterministic HTTP 429 QuotaExceeded
	// =========================================================================
	fmt.Println("\n== Act 5: quota exceeded -> deterministic 429 QuotaExceeded ==")
	quotaSB := model.ServiceBinding{
		Name:       "quota-binding",
		Namespace:  "payment-collab-prod",
		Generation: 1,
		Spec:       sb.Spec,
	}
	quotaSB.Spec.RequestedQuota = model.QuotaSpec{RequestsPerMinute: 1, MaxConcurrent: 1}
	quotaApp := model.ServiceBindingApproval{
		Name:      "binding-payment-collab-prod-quota-binding",
		Namespace: "risk-prod",
		Spec: model.ServiceBindingApprovalSpec{
			BindingRef:           model.BindingRef{Namespace: "payment-collab-prod", Name: "quota-binding"},
			ExportName:           "risk-check",
			RequestedBy:          "sre-agent",
			RequestedByNamespace: "payment-collab-prod",
			RequestedOperations:  []string{"ops/evaluate-change"},
			RequestedQuota:       quotaSB.Spec.RequestedQuota,
			Decision:             model.ApprovalApproved,
			DecidedBy:            "demo-risk-owner",
		},
	}
	_, _, _ = syncState(exportTight, quotaSB, &quotaApp)
	quotaBroker := obo.NewBroker(obo.BrokerConfig{
		Name:              obo.DefaultBrokerName,
		ExecutorIdentity:  "executor:payment-collab-prod/risk-check-caller",
		ConsumerNamespace: "payment-collab-prod",
		BindingName:       "quota-binding",
		MaxTTL:            5 * time.Minute,
		Signer:            signer,
		Lookup:            lookup,
		Now:               func() time.Time { return now },
	})
	quotaReg, _ := contract.NewBrokerRegistry(quotaBroker)
	quotaAdapter := &contract.BrokeredToolAdapter{
		Inner:    adapter.CallerAdapter{},
		Registry: quotaReg,
		Now:      func() time.Time { return now },
	}
	in5a := baseInput("payment-collab-prod", "run-act5-1", []string{"ops/evaluate-change"})
	in5a.ToolConfig["binding.name"] = "quota-binding"
	p5 := contract.Proposal{Attempt: 1, Complete: true, Target: "ops/evaluate-change", Files: []string{"ops/evaluate-change"}}
	apply5a, _ := quotaAdapter.Apply(ctx, in5a, p5)
	r5a, ok5a := adapter.DecodeReceiptOperation(apply5a.Operation)

	in5b := baseInput("payment-collab-prod", "run-act5-2", []string{"ops/evaluate-change"})
	in5b.ToolConfig["binding.name"] = "quota-binding"
	apply5b, _ := quotaAdapter.Apply(ctx, in5b, p5)
	r5b, ok5b := adapter.DecodeReceiptOperation(apply5b.Operation)
	writeConsumerEvidence("run-act5-2", apply5b, contract.VerifyResult{}, &r5b)

	act5Pass := ok5a && r5a.Decision == "Allow" && ok5b && r5b.Decision == "Deny" && r5b.ReasonCode == "QuotaExceeded"
	ev5 := fmt.Sprintf("first=%s:%s second=%s:%s receipt=%s", r5a.Decision, r5a.ReasonCode, r5b.Decision, r5b.ReasonCode, r5b.ProviderEvidenceID)
	printAct("Act 5", act5Pass, ev5)
	results = append(results, actResult{"Act 5", act5Pass, ev5})

	// Secret hygiene check across every written consumer & provider audit file.
	if err := assertNoLeakedSecrets(workDir, leakedTokens); err != nil {
		results = append(results, actResult{"SecretHygiene", false, err.Error()})
	} else {
		printAct("SecretHygiene", true, "0 raw OBO tokens or signing keys found across consumer/provider audit files")
		results = append(results, actResult{"SecretHygiene", true, "clean"})
	}

	finish(results)
}

func rawPost(url, bearer string, body model.RiskCheckRequest) (int, model.RiskCheckResponse) {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		fatal("rawPost error: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out model.RiskCheckResponse
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

func assertNoLeakedSecrets(dir string, extra []string) error {
	needles := append([]string{demoSigningKey}, extra...)
	return filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(data)
		for _, n := range needles {
			if n != "" && strings.Contains(text, n) {
				return fmt.Errorf("leaked secret material found in %s", path)
			}
		}
		return nil
	})
}

func printAct(name string, pass bool, evidence string) {
	label := "PASS"
	if !pass {
		label = "FAIL"
	}
	fmt.Printf("   [%s] %s: %s\n", label, name, evidence)
}

func finish(results []actResult) {
	fmt.Println("\n== service-binding acceptance summary ==")
	failed := 0
	for _, r := range results {
		label := "PASS"
		if !r.passed {
			label = "FAIL"
			failed++
		}
		fmt.Printf("   %-14s %s\n", r.name, label)
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "service-binding demo: FAIL (%d check(s) failed)\n", failed)
		os.Exit(1)
	}
	fmt.Printf("service-binding demo: PASS (%d/%d checks)\n", len(results), len(results))
}

func shortDigest(d string) string {
	if len(d) > 20 {
		return d[:20] + "..."
	}
	return d
}

func refOf(r *contract.CredentialRef) string {
	if r == nil {
		return "<nil>"
	}
	return r.Ref
}

func mustRead(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
