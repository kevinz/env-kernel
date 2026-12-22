// dataset-worker is the extension executor: it registers only the
// dataset-correction apply/verify activities, on its own Temporal task
// queue, with no Kubernetes token. The kernel workflow routes the
// Tool/Verify steps here when a PathRun names this queue.
package main

import (
	"flag"
	"log"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"envkernel.io/examples/env-kernel-dataset/internal/adapter"
	"envkernel.io/kernel/pkg/contract"
)

func main() {
	addr := flag.String("temporal", "127.0.0.1:7233", "Temporal frontend address")
	flag.Parse()

	c, err := client.Dial(client.Options{HostPort: *addr})
	if err != nil {
		log.Fatalf("dial temporal: %v", err)
	}
	defer c.Close()

	w := worker.New(c, adapter.TaskQueue, worker.Options{})
	act := &adapter.Activities{}
	w.RegisterActivityWithOptions(act.Apply, activity.RegisterOptions{Name: contract.ActivityApply})
	w.RegisterActivityWithOptions(act.Verify, activity.RegisterOptions{Name: contract.ActivityVerify})
	w.RegisterActivityWithOptions(act.Compensate, activity.RegisterOptions{Name: contract.ActivityCompensate})
	log.Printf("env-kernel-dataset worker listening taskqueue=%s temporal=%s", adapter.TaskQueue, *addr)
	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatalf("worker: %v", err)
	}
}
