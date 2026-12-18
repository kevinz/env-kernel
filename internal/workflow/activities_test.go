package workflow

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGitRollbackIdempotentByOperationID(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(repo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "config/payment.yaml"), []byte("timeout_ms: 30000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("-c", "user.name=demo", "-c", "user.email=demo@envkernel.io", "commit", "-m", "bad config")

	in := Input{PathRunID: "test-1", RepoPath: repo}
	p := Proposal{Complete: true, Files: []string{"config/payment.yaml"}, Target: "config/payment.yaml", Content: "timeout_ms: 3000\n", Digest: "sha256:test"}
	act := Activities{}
	first, err := act.GitRollback(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}
	second, err := act.GitRollback(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}
	if first.Commit != second.Commit || !second.Duplicate {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
	ok, err := act.Verify(context.Background(), in, p, first)
	if err != nil || !ok {
		t.Fatalf("verify ok=%v err=%v", ok, err)
	}
}
