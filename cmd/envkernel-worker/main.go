package main

import (
	"flag"
	"log"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"envkernel.io/kernel/internal/workflow"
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

	w := worker.New(c, contract.TaskQueue, worker.Options{})
	w.RegisterWorkflow(workflow.PathRunWorkflow)
	w.RegisterActivity(&workflow.Activities{})
	log.Printf("envkernel worker listening taskqueue=%s temporal=%s", contract.TaskQueue, *addr)
	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatalf("worker: %v", err)
	}
}
