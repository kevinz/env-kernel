package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"go.temporal.io/sdk/client"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"envkernel.io/kernel/api/v1alpha1"
	"envkernel.io/kernel/internal/controller"
)

func main() {
	demo := flag.Bool("demo", false, "run the in-memory mock demo instead of the controller manager")
	temporalAddr := flag.String("temporal", "127.0.0.1:7233", "Temporal frontend address; empty disables workflow integration")
	repoPath := flag.String("repo", "", "default git repo path for PathRun execution")
	evidenceDir := flag.String("evidence", "", "default evidence directory")
	flag.Parse()

	if *demo {
		spec := v1alpha1.PathRunSpec{
			GoldenPathRef: v1alpha1.ResourceRef{Kind: "GoldenPath", Name: "config-rollback"},
			AgentRef:      v1alpha1.ResourceRef{Kind: "AgentDefinition", Name: "sre-agent"},
			TargetRef:     v1alpha1.ResourceRef{Kind: "ResourceBinding", Name: "payment-config"},
			DedupeKey:     "demo:payment-prod:config-rollback",
			Pinned: v1alpha1.PinnedDefinitions{
				GoldenPathDigest: "sha256:demo-path",
				PolicyDigest:     "sha256:demo-policy",
			},
		}
		status, _, err := controller.ReconcileMock(spec, v1alpha1.PathRunStatus{}, v1alpha1.RiskHigh, "prod")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		status, result, err := controller.ReconcileMock(spec, status, v1alpha1.RiskHigh, "prod")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("phase=%s step=%s gate=%s reasons=%v\n", status.Phase, status.CurrentStep, result.Decision, result.Reasons)
		return
	}

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	reconciler := &controller.PathRunReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}
	home, _ := os.UserHomeDir()
	reconciler.RepoPath = *repoPath
	if reconciler.RepoPath == "" {
		reconciler.RepoPath = filepath.Join(home, "envkernel-demo/payment-config")
	}
	reconciler.EvidenceDir = *evidenceDir
	if reconciler.EvidenceDir == "" {
		reconciler.EvidenceDir = filepath.Join(home, "envkernel-demo/evidence")
	}
	if *temporalAddr != "" {
		tc, err := client.Dial(client.Options{HostPort: *temporalAddr})
		if err != nil {
			fmt.Fprintln(os.Stderr, "dial temporal:", err)
			os.Exit(1)
		}
		defer tc.Close()
		reconciler.Temporal = tc
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
