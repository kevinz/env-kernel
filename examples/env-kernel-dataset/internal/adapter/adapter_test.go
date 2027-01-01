package adapter

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"envkernel.io/kernel/pkg/contract"
)

const corrected = "date,orders,revenue\n2026-12-16,1180,96410.25\n2026-12-17,1204,98231.50\n"

func TestValidateDataset(t *testing.T) {
	if err := ValidateDataset(corrected); err != nil {
		t.Fatal(err)
	}
	dup := "date,orders,revenue\n2026-12-17,1204,98231.50\n2026-12-17,1204,98231.50\n"
	if err := ValidateDataset(dup); err == nil {
		t.Fatal("duplicate date must be rejected")
	}
	if err := ValidateDataset("date,orders\n2026-12-17,1204\n"); err == nil {
		t.Fatal("wrong header must be rejected")
	}
}

func TestApplyIdempotentAndVerified(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(repo, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	bad := "date,orders,revenue\n2026-12-17,2408,196463.00\n2026-12-17,2408,196463.00\n"
	if err := os.WriteFile(filepath.Join(repo, "data/orders_daily.csv"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("-c", "user.name=demo", "-c", "user.email=demo@envkernel.io", "commit", "-m", "bad duplicated row")

	in := contract.Input{PathRunID: "test-dataset-1", ToolConfig: map[string]string{"targetDir": repo}, Tool: "dataset-correction"}
	p := contract.Proposal{Complete: true, Files: []string{"data/orders_daily.csv"},
		Target: "data/orders_daily.csv", Content: corrected, Summary: "dedupe 2026-12-17", Digest: "sha256:test"}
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
	// A malformed correction never lands.
	bad2 := p
	bad2.Content = "date,orders,revenue\n2026-12-17,1204,98231.50\n2026-12-17,1204,98231.50\n"
	bad2.Digest = "sha256:bad"
	if _, err := act.Apply(context.Background(), in, bad2); err == nil {
		t.Fatal("duplicate-date proposal must be rejected by the adapter")
	}

	outside := t.TempDir()
	for _, badTarget := range []string{"", "../escape.csv", filepath.Join(outside, "orders_daily.csv"), ".git/config", "data/../.git/config"} {
		badT := p
		badT.Target = badTarget
		if _, err := act.Apply(context.Background(), in, badT); err == nil {
			t.Fatalf("Apply must reject target %q", badTarget)
		}
		vres, verr := act.Verify(context.Background(), in, badT, first)
		if verr != nil || vres.OK {
			t.Fatalf("Verify must return OK=false without error for target %q, got res=%+v err=%v", badTarget, vres, verr)
		}
	}
}
