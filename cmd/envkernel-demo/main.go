package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.temporal.io/sdk/client"

	"envkernel.io/kernel/internal/workflow"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	addr := os.Getenv("TEMPORAL_ADDRESS")
	if addr == "" {
		addr = "127.0.0.1:7233"
	}
	c, err := client.Dial(client.Options{HostPort: addr})
	if err != nil {
		fatal(err)
	}
	defer c.Close()
	ctx := context.Background()

	switch os.Args[1] {
	case "start":
		fs := flag.NewFlagSet("start", flag.ExitOnError)
		id := fs.String("id", "", "pathrun id")
		scenario := fs.String("scenario", "normal", "normal|secrets|correction")
		repo := fs.String("repo", "", "git repo path")
		evidence := fs.String("evidence", "", "evidence dir")
		wait := fs.Bool("wait", false, "wait for result")
		_ = fs.Parse(os.Args[2:])
		if *id == "" || *repo == "" {
			fatal(fmt.Errorf("-id and -repo are required"))
		}
		if *evidence == "" {
			*evidence = filepath.Join(os.TempDir(), "envkernel-evidence")
		}
		in := workflow.Input{
			PathRunID: *id, Scenario: *scenario, RepoPath: *repo,
			EvidenceDir: *evidence, Environment: "prod", Risk: "High",
		}
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: "pathrun-" + *id, TaskQueue: workflow.TaskQueue,
		}, workflow.PathRunWorkflow, in)
		if err != nil {
			fatal(err)
		}
		fmt.Printf("workflowID=%s runID=%s\n", run.GetID(), run.GetRunID())
		if *wait {
			printResult(ctx, run)
		}
	case "approve":
		fs := flag.NewFlagSet("approve", flag.ExitOnError)
		id := fs.String("id", "", "pathrun id")
		by := fs.String("by", "ben", "approver")
		_ = fs.Parse(os.Args[2:])
		if err := c.SignalWorkflow(ctx, "pathrun-"+*id, "", workflow.ApprovalSignal,
			workflow.Approval{Approved: true, By: *by, Reason: "demo approval"}); err != nil {
			fatal(err)
		}
		fmt.Println("approval signal sent")
	case "query":
		fs := flag.NewFlagSet("query", flag.ExitOnError)
		id := fs.String("id", "", "pathrun id")
		_ = fs.Parse(os.Args[2:])
		resp, err := c.QueryWorkflow(ctx, "pathrun-"+*id, "", workflow.StatusQuery)
		if err != nil {
			fatal(err)
		}
		var st workflow.State
		if err := resp.Get(&st); err != nil {
			fatal(err)
		}
		printJSON(st)
	case "result":
		fs := flag.NewFlagSet("result", flag.ExitOnError)
		id := fs.String("id", "", "pathrun id")
		timeout := fs.Duration("timeout", 60*time.Second, "wait timeout")
		_ = fs.Parse(os.Args[2:])
		run := c.GetWorkflow(ctx, "pathrun-"+*id, "")
		ctx2, cancel := context.WithTimeout(ctx, *timeout)
		defer cancel()
		var out workflow.Output
		if err := run.Get(ctx2, &out); err != nil {
			fatal(err)
		}
		printJSON(out)
	default:
		usage()
		os.Exit(2)
	}
}

func printResult(ctx context.Context, run client.WorkflowRun) {
	var out workflow.Output
	if err := run.Get(ctx, &out); err != nil {
		fatal(err)
	}
	printJSON(out)
}

func printJSON(v any) {
	data, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(data))
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: envkernel-demo start|approve|query|result [flags]")
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
