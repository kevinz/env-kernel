package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"envkernel.io/examples/env-kernel-demo-live/internal/live"
)

func envStr(getenv func(string) string, key, fallback string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envDuration(getenv func(string) string, key string, fallback time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid duration in %s=%q: %w", key, v, err)
	}
	return d, nil
}

func envInt(getenv func(string) string, key string, fallback int) (int, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid integer in %s=%q: %w", key, v, err)
	}
	return n, nil
}

func parseConfig(args []string, getenv func(string) string, errOut io.Writer) (live.Config, error) {
	var cfg live.Config

	pulseTimeoutDef, err := envDuration(getenv, "DEMO_LIVE_PULSE_TIMEOUT", live.DefaultPulseTimeout)
	if err != nil {
		return cfg, err
	}
	rerunTimeoutDef, err := envDuration(getenv, "DEMO_LIVE_RERUN_TIMEOUT", live.DefaultRerunTimeout)
	if err != nil {
		return cfg, err
	}
	scaleTimeoutDef, err := envDuration(getenv, "DEMO_LIVE_SCALE_TIMEOUT", live.DefaultScaleTimeout)
	if err != nil {
		return cfg, err
	}
	riskPortDef, err := envInt(getenv, "DEMO_LIVE_RISK_PORT", live.DefaultRiskPort)
	if err != nil {
		return cfg, err
	}
	logTailDef, err := envInt(getenv, "DEMO_LIVE_LOG_TAIL_BYTES", live.DefaultLogTailBytes)
	if err != nil {
		return cfg, err
	}

	fs := flag.NewFlagSet("demo-live", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.StringVar(&cfg.Addr, "addr", envStr(getenv, "DEMO_LIVE_ADDR", live.DefaultAddr), "loopback listen address (must be 127.0.0.1, ::1, or localhost)")
	fs.StringVar(&cfg.RootDir, "root", envStr(getenv, "DEMO_LIVE_ROOT", "."), "repository root directory")
	fs.StringVar(&cfg.SiteDir, "site", envStr(getenv, "DEMO_LIVE_SITE", ""), "static demo-site directory (default <root>/examples/env-kernel-demo-site)")
	fs.StringVar(&cfg.BundlePath, "bundle", envStr(getenv, "DEMO_LIVE_BUNDLE", ""), "evidence-bundle.json path (default <root>/examples/env-kernel-service-binding/evidence/evidence-bundle.json)")
	fs.StringVar(&cfg.BaselinePath, "baseline", envStr(getenv, "DEMO_LIVE_BASELINE", ""), "baseline-bundle.json path (default <root>/examples/env-kernel-service-binding/evidence/baseline-bundle.json)")
	fs.StringVar(&cfg.Kubectl, "kubectl", envStr(getenv, "DEMO_LIVE_KUBECTL", ""), "kubectl binary path (default <root>/.tools/kubectl, falling back to PATH)")
	fs.StringVar(&cfg.Kubeconfig, "kubeconfig", envStr(getenv, "DEMO_LIVE_KUBECONFIG", ""), "kubeconfig file path (default <root>/.tools/kubeconfig)")
	fs.StringVar(&cfg.RerunScript, "rerun-script", envStr(getenv, "DEMO_LIVE_RERUN_SCRIPT", ""), "service-binding run.sh path (default <root>/examples/env-kernel-service-binding/run.sh)")
	fs.StringVar(&cfg.RerunMode, "rerun-mode", envStr(getenv, "DEMO_LIVE_RERUN_MODE", live.DefaultRerunMode), "run.sh mode flag (--cluster or --local)")
	fs.DurationVar(&cfg.PulseTimeout, "pulse-timeout", pulseTimeoutDef, "per-kubectl-call timeout inside /api/pulse")
	fs.DurationVar(&cfg.RerunTimeout, "rerun-timeout", rerunTimeoutDef, "bounded timeout for POST /api/actions/rerun")
	fs.DurationVar(&cfg.ScaleTimeout, "scale-timeout", scaleTimeoutDef, "bounded timeout for kubectl scale actions")
	fs.StringVar(&cfg.RiskNamespace, "risk-namespace", envStr(getenv, "DEMO_LIVE_RISK_NAMESPACE", live.DefaultRiskNamespace), "namespace of Provider risk-service")
	fs.StringVar(&cfg.RiskService, "risk-service", envStr(getenv, "DEMO_LIVE_RISK_SERVICE", live.DefaultRiskService), "Service name of Provider risk-service")
	fs.IntVar(&cfg.RiskPort, "risk-port", riskPortDef, "Service port of Provider risk-service")
	fs.StringVar(&cfg.ControllerNamespace, "controller-namespace", envStr(getenv, "DEMO_LIVE_CONTROLLER_NAMESPACE", live.DefaultControllerNamespace), "namespace of binding-controller Deployment")
	fs.StringVar(&cfg.ControllerDeployment, "controller-deployment", envStr(getenv, "DEMO_LIVE_CONTROLLER_DEPLOYMENT", live.DefaultControllerDeployment), "name of binding-controller Deployment")
	fs.IntVar(&cfg.LogTailBytes, "log-tail-bytes", logTailDef, "maximum bytes retained in action logTail")

	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func run(ctx context.Context, args []string, getenv func(string) string, errOut io.Writer) int {
	cfg, err := parseConfig(args, getenv, errOut)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(errOut, "[fatal] invalid flags/env: %v\n", err)
		return 2
	}

	srvHandler, err := live.NewServer(cfg, time.Now)
	if err != nil {
		fmt.Fprintf(errOut, "[fatal] invalid configuration: %v\n", err)
		return 2
	}
	resolved := srvHandler.Config()

	ln, err := net.Listen("tcp", resolved.Addr)
	if err != nil {
		fmt.Fprintf(errOut, "[fatal] listen %s: %v\n", resolved.Addr, err)
		return 1
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); !ok || !tcpAddr.IP.IsLoopback() {
		_ = ln.Close()
		fmt.Fprintf(errOut, "[fatal] resolved socket %s is not loopback; refusing to start\n", ln.Addr())
		return 2
	}

	httpSrv := &http.Server{
		Handler:           srvHandler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	logger := log.New(errOut, "", log.LstdFlags)
	logger.Printf("env-kernel-demo-live listening on http://%s (loopback-only; expose strictly via tailscale serve)", ln.Addr())
	logger.Printf("site=%s bundle=%s baseline=%s kubectl=%s kubeconfig=%s",
		resolved.SiteDir, resolved.BundlePath, resolved.BaselinePath, resolved.Kubectl, resolved.Kubeconfig)

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(errOut, "[fatal] http server error: %v\n", err)
		return 1
	}
	return 0
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stderr))
}
