package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunRefusesNonLoopbackFlagsAndEnv(t *testing.T) {
	t.Parallel()
	emptyEnv := func(string) string { return "" }

	for _, badAddr := range []string{"0.0.0.0:18087", ":18087", "[::]:18087", "192.168.1.2:18087", "100.64.0.9:18087"} {
		var stderr bytes.Buffer
		code := run(context.Background(), []string{"-addr", badAddr}, emptyEnv, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit for -addr %q, got 0", badAddr)
		}
		if !strings.Contains(stderr.String(), "loopback") {
			t.Fatalf("expected loopback refusal for %q, got: %s", badAddr, stderr.String())
		}
	}

	// Verify DEMO_LIVE_ADDR env is also checked and rejected if non-loopback.
	var envStderr bytes.Buffer
	code := run(context.Background(), nil, func(k string) string {
		if k == "DEMO_LIVE_ADDR" {
			return "0.0.0.0:18087"
		}
		return ""
	}, &envStderr)
	if code == 0 || !strings.Contains(envStderr.String(), "loopback") {
		t.Fatalf("expected DEMO_LIVE_ADDR=0.0.0.0:18087 rejection, got code=%d stderr=%s", code, envStderr.String())
	}
}
