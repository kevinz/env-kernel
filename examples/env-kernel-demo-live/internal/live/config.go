package live

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultAddr                 = "127.0.0.1:18087"
	DefaultSiteRel              = "examples/env-kernel-demo-site"
	DefaultBundleRel            = "examples/env-kernel-service-binding/evidence/evidence-bundle.json"
	DefaultBaselineRel          = "examples/env-kernel-service-binding/evidence/baseline-bundle.json"
	DefaultKubectlRel           = ".tools/kubectl"
	DefaultKubeconfigRel        = ".tools/kubeconfig"
	DefaultRerunScriptRel       = "examples/env-kernel-service-binding/run.sh"
	DefaultRerunMode            = "--cluster"
	DefaultPulseTimeout         = 5 * time.Second
	DefaultRerunTimeout         = 15 * time.Minute
	DefaultScaleTimeout         = 30 * time.Second
	DefaultRiskNamespace        = "risk-prod"
	DefaultRiskService          = "risk-service"
	DefaultRiskPort             = 8080
	DefaultControllerNamespace  = "envkernel-system"
	DefaultControllerDeployment = "env-kernel-service-binding-controller"
	DefaultLogTailBytes         = 8192
)

// Config holds all runtime settings for the Stage 3 loopback Live wrapper.
// Every field can be configured via CLI flags or DEMO_LIVE_* environment variables.
type Config struct {
	Addr                 string
	RootDir              string
	SiteDir              string
	BundlePath           string
	BaselinePath         string
	Kubectl              string
	Kubeconfig           string
	RerunScript          string
	RerunMode            string
	PulseTimeout         time.Duration
	RerunTimeout         time.Duration
	ScaleTimeout         time.Duration
	RiskNamespace        string
	RiskService          string
	RiskPort             int
	ControllerNamespace  string
	ControllerDeployment string
	LogTailBytes         int
}

// ValidateLoopbackAddr enforces that addr explicitly targets a loopback host
// (127.0.0.0/8, ::1, or localhost) with a valid TCP port (0..65535).
// Wildcard binds (":18087", "0.0.0.0:18087", "[::]:18087"), LAN/tailnet IPs,
// and non-localhost hostnames are rejected before net.Listen is called.
func ValidateLoopbackAddr(addr string) error {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return errors.New("listen address must not be empty")
	}
	host, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if host == "" {
		return fmt.Errorf("listen address %q omits host; must bind loopback (127.0.0.1, ::1, or localhost)", addr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("listen address %q has invalid TCP port %q", addr, portStr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	// Strip optional IPv6 zone if present, though loopback rarely uses zones.
	ipHost := host
	if idx := strings.IndexByte(ipHost, '%'); idx != -1 {
		ipHost = ipHost[:idx]
	}
	ip := net.ParseIP(ipHost)
	if ip == nil {
		return fmt.Errorf("listen host %q is not a loopback IP or localhost", host)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("listen host %q is not loopback; wrapper only binds 127.0.0.1/::1/localhost", host)
	}
	return nil
}

// ResolveAndValidate populates unset fields from RootDir defaults and validates all constraints.
func (c *Config) ResolveAndValidate() error {
	if strings.TrimSpace(c.Addr) == "" {
		c.Addr = DefaultAddr
	}
	if err := ValidateLoopbackAddr(c.Addr); err != nil {
		return err
	}

	root := strings.TrimSpace(c.RootDir)
	if root == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve root dir %q: %w", root, err)
	}
	c.RootDir = absRoot

	resolvePath := func(val, defaultRel string) (string, error) {
		v := strings.TrimSpace(val)
		if v == "" {
			return filepath.Join(absRoot, defaultRel), nil
		}
		return filepath.Abs(v)
	}

	if c.SiteDir, err = resolvePath(c.SiteDir, DefaultSiteRel); err != nil {
		return fmt.Errorf("resolve site dir: %w", err)
	}
	if c.BundlePath, err = resolvePath(c.BundlePath, DefaultBundleRel); err != nil {
		return fmt.Errorf("resolve bundle path: %w", err)
	}
	if c.BaselinePath, err = resolvePath(c.BaselinePath, DefaultBaselineRel); err != nil {
		return fmt.Errorf("resolve baseline path: %w", err)
	}
	if c.RerunScript, err = resolvePath(c.RerunScript, DefaultRerunScriptRel); err != nil {
		return fmt.Errorf("resolve rerun script: %w", err)
	}

	if strings.TrimSpace(c.Kubeconfig) == "" {
		defaultKC := filepath.Join(absRoot, DefaultKubeconfigRel)
		if _, statErr := os.Stat(defaultKC); statErr == nil {
			c.Kubeconfig = defaultKC
		} else if envKC := strings.TrimSpace(os.Getenv("KUBECONFIG")); envKC != "" {
			c.Kubeconfig = envKC
		} else {
			c.Kubeconfig = defaultKC
		}
	} else {
		absKC, kcErr := filepath.Abs(strings.TrimSpace(c.Kubeconfig))
		if kcErr != nil {
			return fmt.Errorf("resolve kubeconfig: %w", kcErr)
		}
		c.Kubeconfig = absKC
	}

	if strings.TrimSpace(c.Kubectl) == "" {
		candidate := filepath.Join(absRoot, DefaultKubectlRel)
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			c.Kubectl = candidate
		} else if lookedUp, lookErr := exec.LookPath("kubectl"); lookErr == nil {
			c.Kubectl = lookedUp
		} else {
			c.Kubectl = candidate
		}
	}

	if strings.TrimSpace(c.RerunMode) == "" {
		c.RerunMode = DefaultRerunMode
	}
	if c.RerunMode != "--cluster" && c.RerunMode != "--local" {
		return fmt.Errorf("invalid rerun mode %q: only --cluster or --local is permitted", c.RerunMode)
	}

	if c.PulseTimeout <= 0 {
		c.PulseTimeout = DefaultPulseTimeout
	}
	if c.RerunTimeout <= 0 {
		c.RerunTimeout = DefaultRerunTimeout
	}
	if c.ScaleTimeout <= 0 {
		c.ScaleTimeout = DefaultScaleTimeout
	}
	if strings.TrimSpace(c.RiskNamespace) == "" {
		c.RiskNamespace = DefaultRiskNamespace
	}
	if strings.TrimSpace(c.RiskService) == "" {
		c.RiskService = DefaultRiskService
	}
	if c.RiskPort <= 0 || c.RiskPort > 65535 {
		c.RiskPort = DefaultRiskPort
	}
	if strings.TrimSpace(c.ControllerNamespace) == "" {
		c.ControllerNamespace = DefaultControllerNamespace
	}
	if strings.TrimSpace(c.ControllerDeployment) == "" {
		c.ControllerDeployment = DefaultControllerDeployment
	}
	if c.LogTailBytes <= 0 {
		c.LogTailBytes = DefaultLogTailBytes
	}
	return nil
}

func commandEnv(cfg Config) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+3)

	var origPath, origNoProxy string
	for _, kv := range base {
		switch {
		case strings.HasPrefix(kv, "KUBECONFIG="):
			continue
		case strings.HasPrefix(kv, "NO_PROXY="):
			origNoProxy = strings.TrimPrefix(kv, "NO_PROXY=")
		case strings.HasPrefix(kv, "no_proxy="):
			if origNoProxy == "" {
				origNoProxy = strings.TrimPrefix(kv, "no_proxy=")
			}
		case strings.HasPrefix(kv, "PATH="):
			origPath = strings.TrimPrefix(kv, "PATH=")
		default:
			out = append(out, kv)
		}
	}

	// Ensure loopback apiserver traffic (127.0.0.1:44225) never routes through
	// an ambient HTTP_PROXY/HTTPS_PROXY on the host (matching run.sh convention).
	noProxy := "127.0.0.1,localhost,::1,0.0.0.0"
	if strings.TrimSpace(origNoProxy) != "" {
		noProxy = origNoProxy + "," + noProxy
	}
	out = append(out, "NO_PROXY="+noProxy, "no_proxy="+noProxy)

	if cfg.Kubeconfig != "" {
		out = append(out, "KUBECONFIG="+cfg.Kubeconfig)
	}

	// Ensure child scripts (such as examples/env-kernel-service-binding/run.sh,
	// which resolves `command -v kubectl` and `$HOME/.local/go/bin/go`) locate
	// the configured kubectl directory and local Go toolchain on benz hosts.
	var pathParts []string
	if filepath.IsAbs(cfg.Kubectl) {
		pathParts = append(pathParts, filepath.Dir(cfg.Kubectl))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		localGo := filepath.Join(home, ".local", "go", "bin")
		if info, statErr := os.Stat(localGo); statErr == nil && info.IsDir() {
			pathParts = append(pathParts, localGo)
		}
	}
	if origPath != "" {
		pathParts = append(pathParts, origPath)
	}
	if len(pathParts) > 0 {
		out = append(out, "PATH="+strings.Join(pathParts, string(os.PathListSeparator)))
	}
	return out
}
