// binding-controller watches collab.envkernel.io/v1alpha1 CRDs via the
// Kubernetes dynamic client (without importing envkernel.io/kernel/api/v1alpha1),
// reconciles ServiceBinding status, projects status onto core
// ResourceBinding(form: SharedProvider), pushes live snapshots to the Provider
// Boundary Gate, and serves read-only binding snapshots to Consumer OBO Brokers.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"envkernel.io/examples/env-kernel-service-binding/internal/binding"
)

func main() {
	kubeconfig := flag.String("kubeconfig", "", "optional kubeconfig path (defaults to in-cluster)")
	addr := flag.String("addr", ":8090", "HTTP listen address for read-only binding lookups")
	riskSyncURL := flag.String("risk-sync-url", "http://risk-service.risk-prod.svc.cluster.local:8080", "Provider Gate sync base URL")
	resync := flag.Duration("resync", 3*time.Second, "reconciliation interval")
	flag.Parse()

	var (
		cfg *rest.Config
		err error
	)
	if *kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		log.Fatalf("build kube config: %v", err)
	}

	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		log.Fatalf("create dynamic client: %v", err)
	}

	rec := &binding.K8sReconciler{
		Client:      dyn,
		RiskSyncURL: *riskSyncURL,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{Addr: *addr, Handler: rec}
	go func() {
		log.Printf("binding-controller serving read-only API on %s (sync=%s)", *addr, *riskSyncURL)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server: %v", err)
		}
	}()

	ticker := time.NewTicker(*resync)
	defer ticker.Stop()

	if err := rec.ReconcileOnce(ctx); err != nil {
		log.Printf("initial reconcile warning: %v", err)
	}
	for {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
			return
		case <-ticker.C:
			if err := rec.ReconcileOnce(ctx); err != nil {
				log.Printf("reconcile error: %v", err)
			}
		}
	}
}
