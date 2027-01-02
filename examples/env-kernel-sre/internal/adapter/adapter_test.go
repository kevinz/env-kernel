package adapter

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"envkernel.io/kernel/pkg/contract"
)

func TestApplyIdempotentAndVerified(t *testing.T) {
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

	in := contract.Input{PathRunID: "test-1", ToolConfig: map[string]string{"targetDir": repo}}
	p := contract.Proposal{Complete: true, Files: []string{"config/payment.yaml"}, Target: "config/payment.yaml", Content: "timeout_ms: 3000\n", Digest: "sha256:test"}
	act := Activities{}
	first, err := act.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}
	second, err := act.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}
	if first.Revision != second.Revision || !second.Duplicate {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
	res, err := act.Verify(context.Background(), in, p, first)
	if err != nil || !res.OK {
		t.Fatalf("verify res=%+v err=%v", res, err)
	}
	if res.Detail == "" || len(res.Checks) != 1 || !res.Checks[0].Passed {
		t.Fatalf("expected verify detail and passing check, got %+v", res)
	}
	comp, err := act.Compensate(context.Background(), in, p, first, res)
	if err != nil || comp.OK || comp.Detail == "" {
		t.Fatalf("expected not-supported compensate result, got comp=%+v err=%v", comp, err)
	}
}

func TestValidateProposal(t *testing.T) {
	good := contract.Proposal{
		Complete: true,
		Files:    []string{"config/payment.yaml"},
		Target:   "config/payment.yaml",
		Content:  "timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n",
	}
	if err := ValidateProposal(contract.Input{}, good); err != nil {
		t.Fatalf("expected valid proposal, got %v", err)
	}

	wrongTarget := good
	wrongTarget.Target = "config/other.yaml"
	if err := ValidateProposal(contract.Input{}, wrongTarget); err == nil {
		t.Fatal("expected wrong target to fail validation")
	}

	missingLine := good
	missingLine.Content = "timeout_ms: 9999\n"
	if err := ValidateProposal(contract.Input{}, missingLine); err == nil {
		t.Fatal("expected missing rollback line to fail validation")
	}
}

func TestMockProposalInputs(t *testing.T) {
	normal := MockProposalInputs("normal")
	if normal.ToolTaskQueue != TaskQueue || normal.ProposalTarget != "config/payment.yaml" || normal.MockIncompleteAttempts != 0 {
		t.Fatalf("unexpected normal input: %+v", normal)
	}
	secrets := MockProposalInputs("secrets")
	if secrets.ProposalTarget != "secrets/api-key.yaml" {
		t.Fatalf("unexpected secrets input: %+v", secrets)
	}
	correction := MockProposalInputs("correction")
	if correction.MockIncompleteAttempts != 1 || correction.ProposalIncompleteSummary == "" {
		t.Fatalf("unexpected correction input: %+v", correction)
	}
}

func TestApplyAndVerifyRejectOutOfRootAndGitTargets(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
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
	if err := os.WriteFile(filepath.Join(repo, "config/payment.yaml"), []byte("timeout_ms: 3000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "escape.yaml"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape-link")); err != nil {
		t.Fatal(err)
	}
	run("add", "config/payment.yaml")
	run("-c", "user.name=demo", "-c", "user.email=demo@envkernel.io", "commit", "-m", "init")

	in := contract.Input{PathRunID: "test-bounds", ToolConfig: map[string]string{"targetDir": repo}}
	act := Activities{}
	badTargets := []string{
		"",
		".",
		"./",
		"../escape.yaml",
		"config/../../escape.yaml",
		filepath.Join(outside, "escape.yaml"),
		".git/config",
		".git/hooks/post-commit",
		".GIT/config",
		"sub/.git/config",
		`config\payment.yaml`,
		"escape-link/escape.yaml",
	}
	for _, target := range badTargets {
		p := contract.Proposal{Complete: true, Files: []string{target}, Target: target, Content: "x: 1\n", Digest: "sha256:bad"}
		if _, err := act.Apply(context.Background(), in, p); err == nil {
			t.Fatalf("Apply must reject target %q", target)
		}
		vres, verr := act.Verify(context.Background(), in, p, contract.ApplyResult{Operation: "op"})
		if verr != nil {
			t.Fatalf("Verify returned unexpected error for %q: %v", target, verr)
		}
		if vres.OK {
			t.Fatalf("Verify must return OK=false for target %q, got %+v", target, vres)
		}
	}
}

// S-06: when the target already holds the proposal content, Apply is a no-op
// duplicate with no operation commit; Verify must accept that outcome.
func TestVerifyAcceptsNoOpDuplicateApply(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(repo, "config/payment.yaml"), []byte("timeout_ms: 3000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("-c", "user.name=demo", "-c", "user.email=demo@envkernel.io", "commit", "-m", "already rolled back")

	in := contract.Input{PathRunID: "test-noop", ToolConfig: map[string]string{"targetDir": repo}}
	p := contract.Proposal{Complete: true, Files: []string{"config/payment.yaml"}, Target: "config/payment.yaml", Content: "timeout_ms: 3000\n", Digest: "sha256:test"}
	act := Activities{}
	apply, err := act.Apply(context.Background(), in, p)
	if err != nil {
		t.Fatal(err)
	}
	if !apply.Duplicate {
		t.Fatalf("expected no-op duplicate apply, got %+v", apply)
	}
	res, err := act.Verify(context.Background(), in, p, apply)
	if err != nil || !res.OK {
		t.Fatalf("verify must accept no-op duplicate: res=%+v err=%v", res, err)
	}
}
