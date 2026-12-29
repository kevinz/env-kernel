package main

import (
	"strings"
	"testing"
)

func TestDemoApproveCommandFailClosed(t *testing.T) {
	err := rejectApproveCommand()
	if err == nil {
		t.Fatal("expected envkernel-demo approve to fail closed")
	}
	msg := err.Error()
	for _, want := range []string{"disabled", "HMAC-SHA256", "kubectl patch approval"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q missing expected guidance %q", msg, want)
		}
	}
}
