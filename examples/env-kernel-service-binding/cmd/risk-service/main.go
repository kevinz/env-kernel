// risk-service runs the deterministic risk-check shared service in risk-prod
// fronted by the Provider Boundary Gate. It mounts no Kubernetes token.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"strings"

	"envkernel.io/examples/env-kernel-service-binding/internal/model"
	"envkernel.io/examples/env-kernel-service-binding/internal/obo"
	"envkernel.io/examples/env-kernel-service-binding/internal/providergate"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	auditDir := flag.String("audit-dir", "/data/provider-audit", "directory for sealed ProviderAuditRecord JSON files")
	exportNS := flag.String("export-ns", "risk-prod", "Provider Project namespace")
	exportName := flag.String("export-name", "risk-check", "ServiceExport name")
	keyEnv := flag.String("signing-key-env", "OBO_SIGNING_KEY", "env var holding DEMO-ONLY HS256 OBO signing key")
	syncTokenEnv := flag.String("sync-token-env", "SYNC_TOKEN", "env var holding DEMO-ONLY bearer token for /internal/sync")
	maxStaleness := flag.Duration("sync-max-staleness", providergate.DefaultMaxSyncStaleness, "maximum snapshot age before fail-closed 503 SnapshotStale")
	flag.Parse()

	key := os.Getenv(*keyEnv)
	signer, err := obo.NewSigner([]byte(key))
	if err != nil {
		log.Fatalf("initialize OBO signer from %s: %v", *keyEnv, err)
	}

	syncToken := strings.TrimSpace(os.Getenv(*syncTokenEnv))
	if syncToken == "" {
		log.Printf("WARNING: %s is not configured; /internal/sync is fail-closed (HTTP 503) and /v1/risk-check will reject with 503 SnapshotNotReady", *syncTokenEnv)
	}

	svc, err := providergate.NewRiskService(providergate.Config{
		ProviderNamespace: *exportNS,
		ExportName:        *exportName,
		AuditDir:          *auditDir,
		Signer:            signer,
		SyncToken:         syncToken,
		MaxSyncStaleness:  *maxStaleness,
	})
	if err != nil {
		log.Fatalf("init risk service: %v", err)
	}

	// Seed default ServiceExport baseline until binding-controller pushes live spec.
	seed := model.ServiceExport{
		Name:       *exportName,
		Namespace:  *exportNS,
		Generation: 1,
		Spec: model.ServiceExportSpec{
			ServiceName: *exportName,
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
				AllowedNamespaces: []string{"payment-collab-prod"},
				ApprovalMode:      "Manual",
			},
			QuotaCeiling:   model.QuotaSpec{RequestsPerMinute: 60, MaxConcurrent: 5},
			PolicyBaseline: model.PolicyBaselineSpec{MaxItemsPerRequest: 10},
		},
	}
	digest, err := svc.SetExport(seed)
	if err != nil {
		log.Fatalf("seed service export policy: %v", err)
	}

	log.Printf("risk-service listening on %s export=%s/%s policyDigest=%s auditDir=%s syncAuthConfigured=%v maxSyncStaleness=%s",
		*addr, *exportNS, *exportName, digest, *auditDir, syncToken != "", *maxStaleness)
	if err := http.ListenAndServe(*addr, svc); err != nil {
		log.Fatalf("risk-service failed: %v", err)
	}
}
