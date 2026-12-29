// service-caller-worker is the tokenless Consumer-side Executor (Temporal
// worker process) for the service-binding extension. It wires an OBO
// CredentialBroker into contract.BrokeredToolAdapter and registers generic
// Apply/Verify/Compensate activities on its own Temporal task queue.
package main

import (
	"flag"
	"log"
	"os"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"envkernel.io/examples/env-kernel-service-binding/internal/adapter"
	"envkernel.io/examples/env-kernel-service-binding/internal/obo"
	"envkernel.io/kernel/pkg/contract"
)

func main() {
	temporalAddr := flag.String("temporal", "127.0.0.1:7233", "Temporal frontend address")
	bindingAPI := flag.String("binding-api", "http://env-kernel-service-binding-controller.envkernel-system.svc.cluster.local:8090", "read-only binding controller URL")
	bindingNS := flag.String("binding-ns", "payment-collab-prod", "Consumer Project namespace")
	bindingName := flag.String("binding-name", "payment-to-risk-check", "Consumer ServiceBinding name")
	executorID := flag.String("executor-id", "executor:payment-collab-prod/risk-check-caller", "Executor identity placed in OBO act claim")
	keyEnv := flag.String("signing-key-env", "OBO_SIGNING_KEY", "env var holding DEMO-ONLY HS256 OBO signing key")
	flag.Parse()

	signer, err := obo.NewSigner([]byte(os.Getenv(*keyEnv)))
	if err != nil {
		log.Fatalf("initialize OBO signer from %s: %v", *keyEnv, err)
	}

	broker := obo.NewBroker(obo.BrokerConfig{
		Name:              obo.DefaultBrokerName,
		ExecutorIdentity:  *executorID,
		ConsumerNamespace: *bindingNS,
		BindingName:       *bindingName,
		MaxTTL:            5 * time.Minute,
		Signer:            signer,
		Lookup:            &obo.HTTPBindingLookup{BaseURL: *bindingAPI},
	})
	reg, err := contract.NewBrokerRegistry(broker)
	if err != nil {
		log.Fatalf("create broker registry: %v", err)
	}

	wrapped := &contract.BrokeredToolAdapter{
		Inner:    adapter.CallerAdapter{},
		Registry: reg,
	}

	c, err := client.Dial(client.Options{HostPort: *temporalAddr})
	if err != nil {
		log.Fatalf("dial temporal: %v", err)
	}
	defer c.Close()

	w := worker.New(c, adapter.TaskQueue, worker.Options{})
	w.RegisterActivityWithOptions(wrapped.Apply, activity.RegisterOptions{Name: contract.ActivityApply})
	w.RegisterActivityWithOptions(wrapped.Verify, activity.RegisterOptions{Name: contract.ActivityVerify})
	w.RegisterActivityWithOptions(wrapped.Compensate, activity.RegisterOptions{Name: contract.ActivityCompensate})
	log.Printf("env-kernel-service-binding worker listening taskqueue=%s temporal=%s binding=%s/%s",
		adapter.TaskQueue, *temporalAddr, *bindingNS, *bindingName)
	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatalf("worker: %v", err)
	}
}
