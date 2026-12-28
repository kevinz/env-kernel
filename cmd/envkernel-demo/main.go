// envkernel-demo is a legacy M2 direct-to-Temporal debug CLI that bypasses
// the Kubernetes control plane (RBAC, Admission, and PathRun controller).
// It is excluded from the default `make build` target. For the full
// end-to-end governed flow, use `make demo` or scripts/demo-five-scenes.sh.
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
	"envkernel.io/kernel/pkg/contract"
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
		targetDir := fs.String("target-dir", "", "target directory passed in toolConfig.targetDir")
		toolQueue := fs.String("tool-queue", "", "tool adapter Temporal task queue")
		principal := fs.String("principal", "", "Cedar principal identity (e.g. namespace/agent)")
		resource := fs.String("resource", "", "Cedar resource name")
		resourceKind := fs.String("resource-kind", "", "Cedar resource kind (e.g. GitRepository or Dataset)")
		proposalTarget := fs.String("proposal-target", "", "structured proposal target path")
		proposalContent := fs.String("proposal-content", "", "structured proposal content")
		proposalSummary := fs.String("proposal-summary", "", "structured proposal summary")
		incompleteAttempts := fs.Int("incomplete-attempts", 0, "mock incomplete attempts before complete proposal")
		evidence := fs.String("evidence", "", "evidence dir")
		wait := fs.Bool("wait", false, "wait for result")
		_ = fs.Parse(os.Args[2:])
		if *id == "" || *targetDir == "" || *proposalTarget == "" {
			fatal(fmt.Errorf("-id, -target-dir, and -proposal-target are required"))
		}
		if *principal == "" || *resource == "" || *resourceKind == "" {
			fatal(fmt.Errorf("-principal, -resource, and -resource-kind are required (fail-closed Cedar evaluation)"))
		}
		if *evidence == "" {
			*evidence = filepath.Join(os.TempDir(), "envkernel-evidence")
		}
		in := contract.Input{
			PathRunID:              *id,
			EvidenceDir:            *evidence,
			Environment:            "prod",
			Risk:                   "High",
			Principal:              *principal,
			Resource:               *resource,
			ResourceKind:           *resourceKind,
			ToolTaskQueue:          *toolQueue,
			ToolConfig:             map[string]string{"targetDir": *targetDir},
			ProposalTarget:         *proposalTarget,
			ProposalContent:        *proposalContent,
			ProposalSummary:        *proposalSummary,
			MockIncompleteAttempts: *incompleteAttempts,
		}
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: "pathrun-" + *id, TaskQueue: contract.TaskQueue,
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
		proposalDigest := fs.String("digest", "", "proposal digest (queried from workflow if omitted)")
		_ = fs.Parse(os.Args[2:])
		digestVal := *proposalDigest
		if digestVal == "" {
			resp, err := c.QueryWorkflow(ctx, "pathrun-"+*id, "", contract.StatusQuery)
			if err != nil {
				fatal(err)
			}
			var st contract.State
			if err := resp.Get(&st); err != nil {
				fatal(err)
			}
			if st.ProposalDigest == "" {
				fatal(fmt.Errorf("workflow pathrun-%s has empty proposalDigest", *id))
			}
			digestVal = st.ProposalDigest
		}
		if err := c.SignalWorkflow(ctx, "pathrun-"+*id, "", contract.ApprovalSignal,
			contract.Approval{Approved: true, By: *by, Reason: "demo approval", ProposalDigest: digestVal}); err != nil {
			fatal(err)
		}
		fmt.Println("approval signal sent")
	case "query":
		fs := flag.NewFlagSet("query", flag.ExitOnError)
		id := fs.String("id", "", "pathrun id")
		_ = fs.Parse(os.Args[2:])
		resp, err := c.QueryWorkflow(ctx, "pathrun-"+*id, "", contract.StatusQuery)
		if err != nil {
			fatal(err)
		}
		var st contract.State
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
		var out contract.Output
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
	var out contract.Output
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
