// risk-service runs the deterministic risk-check shared service in risk-prod
// fronted by the Provider Boundary Gate. It mounts no Kubernetes token.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"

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
	flag.Parse()

	key := os.Getenv(*keyEnv)
	signer, err := obo.NewSigner([]byte(key))
	if err != nil {
		log.Fatalf("initialize OBO signer from %s: %v", *keyEnv, err)
	}

	svc, err := providergate.NewRiskService(providergate.Config{
		ProviderNamespace: *exportNS,
		ExportName:        *exportName,
		AuditDir:          *auditDir,
		Signer:            signer,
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

	log.Printf("risk-service listening on %s export=%s/%s policyDigest=%s auditDir=%s",
		*addr, *exportNS, *exportName, digest, *auditDir)
	if err := http.ListenAndServe(*addr, svc); err != nil {
		log.Fatalf("risk-service failed: %v", err)
	}
}
