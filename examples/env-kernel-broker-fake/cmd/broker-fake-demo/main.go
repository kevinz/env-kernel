// Command broker-fake-demo exercises the demo-only FakeBroker extension
// standalone through contract.BrokerRegistry and contract.BrokeredToolAdapter.
// It prints only non-secret CredentialRef metadata and redacted lease strings.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"envkernel.io/examples/env-kernel-broker-fake/broker"
	"envkernel.io/kernel/pkg/contract"
)

type demoAdapter struct{}

func (demoAdapter) Apply(ctx context.Context, in contract.Input, p contract.Proposal) (contract.ApplyResult, error) {
	lease, ok := contract.CredentialLeaseFromContext(ctx)
	if !ok {
		return contract.ApplyResult{}, fmt.Errorf("expected credential lease in executor context")
	}
	// Lease is consumed strictly in-process; never printed or returned.
	_ = lease.Secret
	fmt.Printf("executor received redacted lease: %s\n", lease)
	return contract.ApplyResult{
		Revision:  "demo-rev-1",
		Operation: in.PathRunID + ":" + p.Digest,
	}, nil
}

func (demoAdapter) Verify(context.Context, contract.Input, contract.Proposal, contract.ApplyResult) (contract.VerifyResult, error) {
	return contract.VerifyResult{OK: true, Detail: "demo verify ok"}, nil
}

func (demoAdapter) Compensate(context.Context, contract.Input, contract.Proposal, contract.ApplyResult, contract.VerifyResult) (contract.CompensateResult, error) {
	return contract.CompensateResult{OK: false, Detail: "not supported in demo"}, nil
}

func main() {
	fake := broker.New(broker.Config{
		Name:          broker.DefaultBrokerName,
		AllowedScopes: []string{"config:write"},
		MaxTTL:        5 * time.Minute,
	})
	reg, err := contract.NewBrokerRegistry(fake)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	adapter := &contract.BrokeredToolAdapter{
		Inner:    demoAdapter{},
		Registry: reg,
	}

	okInput := contract.Input{
		PathRunID:   "demo-run-1",
		ToolGrant:   "demo-grant-1",
		Tool:        "demo-config-apply",
		ToolAdapter: "demo-config-apply",
		Principal:   "demo-ns/demo-agent",
		Resource:    "demo-target",
		Environment: "demo",
		Credential: &contract.CredentialSpec{
			Required:  true,
			BrokerRef: broker.DefaultBrokerName,
			Scopes:    []string{"config:write"},
			MaxTTL:    2 * time.Minute,
			Purpose:   "demo-apply",
		},
	}
	res, err := adapter.Apply(context.Background(), okInput, contract.Proposal{Digest: "sha256:demo"})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	raw, _ := json.MarshalIndent(res, "", "  ")
	fmt.Printf("normal apply result (ref only, no secret):\n%s\n", raw)

	deniedInput := okInput
	deniedInput.Credential = &contract.CredentialSpec{
		Required:  true,
		BrokerRef: broker.DefaultBrokerName,
		Scopes:    []string{"admin:all"},
		MaxTTL:    2 * time.Minute,
	}
	deniedRes, err := adapter.Apply(context.Background(), deniedInput, contract.Proposal{Digest: "sha256:demo"})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("denied apply result: credentialDenied=%q\n", deniedRes.CredentialDenied)
}
