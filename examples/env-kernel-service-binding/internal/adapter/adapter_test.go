package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/binding"
	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/examples/env-kernel-service-binding/internal/obo"
	"envkernel.io/examples/env-kernel-service-binding/internal/providergate"
	"envkernel.io/kernel/pkg/contract"
)

func TestBrokeredCallerAdapterIntegration(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	const syncTok = "adapter-test-sync-token-32bytes!!"
	signer, err := obo.NewSigner([]byte("adapter-test-signing-key-32bytes!"))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	svc, err := providergate.NewRiskService(providergate.Config{
		ProviderNamespace: "risk-prod",
		ExportName:        "risk-check",
		AuditDir:          t.TempDir(),
		Signer:            signer,
		SyncToken:         syncTok,
		MaxSyncStaleness:  10 * time.Second,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRiskService: %v", err)
	}
	exp := model.ServiceExport{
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
			Risk:           "High",
			QuotaCeiling:   model.QuotaSpec{RequestsPerMinute: 60, MaxConcurrent: 5},
			PolicyBaseline: model.PolicyBaselineSpec{MaxItemsPerRequest: 10},
		},
	}
	_, _ = svc.SetExport(exp)

	srv := httptest.NewServer(svc)
	defer srv.Close()

	snap := model.BindingSnapshot{
		ConsumerNamespace:   "payment-collab-prod",
		BindingName:         "payment-to-risk-check",
		ProviderNamespace:   "risk-prod",
		ExportName:          "risk-check",
		Phase:               model.BindingActive,
		Bound:               true,
		EffectiveVersion:    "v1",
		EffectiveOperations: []string{"ops/evaluate-change", "ops/freeze-override"},
		EffectiveQuota:      model.QuotaSpec{RequestsPerMinute: 30, MaxConcurrent: 2},
		BindingDigest:       "sha256:binding-abc",
	}
	syncBody, _ := json.Marshal(binding.SyncPayload{
		SyncedAt: now.Format(time.RFC3339Nano),
		Sequence: 1,
		Exports:  []model.ServiceExport{exp},
		Bindings: []model.BindingSnapshot{snap},
	})
	syncReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/internal/sync", bytes.NewReader(syncBody))
	syncReq.Header.Set("Content-Type", "application/json")
	syncReq.Header.Set("Authorization", "Bearer "+syncTok)
	syncResp, err := http.DefaultClient.Do(syncReq)
	if err != nil || syncResp.StatusCode != http.StatusOK {
		t.Fatalf("initial /internal/sync failed: resp=%v err=%v", syncResp, err)
	}
	syncResp.Body.Close()

	lookup := obo.NewMemoryBindingLookup()
	lookup.Put(snap)

	broker := obo.NewBroker(obo.BrokerConfig{
		ExecutorIdentity:  "executor:payment-collab-prod/risk-check-caller",
		ConsumerNamespace: "payment-collab-prod",
		BindingName:       "payment-to-risk-check",
		MaxTTL:            5 * time.Minute,
		Signer:            signer,
		Lookup:            lookup,
		Now:               func() time.Time { return now },
	})
	reg, err := contract.NewBrokerRegistry(broker)
	if err != nil {
		t.Fatalf("NewBrokerRegistry: %v", err)
	}
	wrapped := &contract.BrokeredToolAdapter{
		Inner:    CallerAdapter{},
		Registry: reg,
		Now:      func() time.Time { return now },
	}

	in := contract.Input{
		PathRunID:   "run-int-1",
		Environment: "prod",
		Risk:        "High",
		Principal:   "payment-collab-prod/sre-agent",
		Resource:    "risk-check",
		Tool:        DefaultTool,
		ToolAdapter: DefaultTool,
		ToolGrant:   "risk-check-caller-grant",
		ToolConfig: map[string]string{
			"provider.url": srv.URL,
		},
		// Attempted submitter override must be ignored.
		Params: map[string]string{
			"provider.url": "http://127.0.0.1:1",
		},
		Credential: &contract.CredentialSpec{
			Required:  true,
			BrokerRef: obo.DefaultBrokerName,
			Scopes:    []string{"ops/evaluate-change", "ops/freeze-override"},
			MaxTTL:    2 * time.Minute,
		},
	}
	p := contract.Proposal{Attempt: 1, Complete: true, Target: "ops/evaluate-change", Files: []string{"ops/evaluate-change"}}

	res, err := wrapped.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if res.CredentialDenied != "" || res.CredentialRef == nil {
		t.Fatalf("expected credential issued, got %+v", res)
	}
	ver, err := wrapped.Verify(context.Background(), in, p, res)
	if err != nil || !ver.OK {
		t.Fatalf("expected Verify OK, got ver=%+v err=%v", ver, err)
	}
	receipt, ok := DecodeReceiptOperation(res.Operation)
	if !ok || receipt.CredentialRef != res.CredentialRef.Ref || receipt.CorrelationID != "run-int-1:1" {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}

	// Tighten Provider policy -> Verify reports OK=false with new policy digest.
	exp.Spec.PolicyBaseline.ForbidOperations = []string{"ops/freeze-override"}
	newDigest, _ := svc.SetExport(exp)
	pDeny := contract.Proposal{Attempt: 1, Complete: true, Target: "ops/freeze-override", Files: []string{"ops/freeze-override"}}
	resDeny, err := wrapped.Apply(context.Background(), in, pDeny)
	if err != nil {
		t.Fatalf("Apply denied failed: %v", err)
	}
	verDeny, _ := wrapped.Verify(context.Background(), in, pDeny, resDeny)
	if verDeny.OK || !strings.Contains(verDeny.Checks[0].Expression, newDigest) {
		t.Fatalf("expected Verify fail with new policyDigest, got %+v", verDeny)
	}

	// Snapshot staleness -> Provider Gate returns 503 SnapshotStale with receipt; Adapter Verify fails closed cleanly.
	lookup.Put(snap)
	now = now.Add(15 * time.Second)
	resStale, err := wrapped.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatalf("Apply stale returned transport error instead of receipt: %v", err)
	}
	if !strings.HasPrefix(resStale.Revision, "denied:SnapshotStale:") {
		t.Fatalf("expected denied:SnapshotStale revision, got %+v", resStale)
	}
	verStale, _ := wrapped.Verify(context.Background(), in, p, resStale)
	if verStale.OK || !strings.Contains(verStale.Detail, "Deny:SnapshotStale") {
		t.Fatalf("expected Verify fail on SnapshotStale, got %+v", verStale)
	}

	// Revoke binding -> Broker fails closed before calling Provider.
	rev := snap
	rev.Phase = model.BindingRevoked
	rev.Bound = false
	lookup.Put(rev)
	resRev, err := wrapped.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatalf("Apply revoked returned error instead of CredentialDenied: %v", err)
	}
	if !strings.Contains(resRev.CredentialDenied, "BindingRevoked") {
		t.Fatalf("expected BindingRevoked credential denial, got %+v", resRev)
	}
}
