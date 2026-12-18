# env-kernel

A small environment kernel for enterprise agents. Core contracts inside, everything else is an extension.

This repository implements the Agentic Platform Kernel thesis: agents should live inside an environment supplied by the platform, not on a blank machine with broad credentials and a prompt. The kernel is general across resource layers — DevOps resources today, business resources through the same ownership, gate, approval and evidence contracts; the first resident is an SRE Agent and the first slice is production config rollback.

The thesis: agents should not be given a blank machine, broad credentials, and a prompt. They should live inside a **Project** — one application system in one environment — where the platform supplies ownership, context, triggers, Golden Paths, permission boundaries, deterministic gates, durable execution, and evidence. The agent body is thin and replaceable; differentiation lies in the environment-supply layer.

## Kernel scope

The kernel contains only:

1. Project / ownership resource model
2. Golden Path and PathRun contracts
3. Identity and authorization boundaries
4. Deterministic gates
5. Durable execution
6. Evidence

Agent bodies, concrete tools, UI, model gateways, knowledge bases, and full observability platforms sit outside the kernel.

## Resource model

API group: `envkernel.io/v1alpha1`

- `AgentDefinition`
- `GoldenPath`
- `PathRun`
- `Trigger`
- `ToolGrant`
- `Approval`
- `EvidenceBundle`
- `ResourceBinding`

A Project is implemented by a Kubernetes Namespace. Control-plane authorization uses Kubernetes RBAC, admission performs referential checks, and Cedar evaluates data-plane operations that leave the API server.

## Milestones

- **M1:** repository skeleton, CRDs, RBAC, admission policy, controller semantic skeleton, mock PathRun, controller-runtime reconcile against kind.
- **M2 (verified 2026-12-17 on 5070 WSL):** Temporal durable execution, embedded Cedar data-plane authorization, real Git config-rollback vertical slice. Normal rollback, secrets-proposal denial, gate correction loop, and worker-kill recovery without duplicate commits were demonstrated against a Temporal dev server and local Git repositories.
- **Controller↔Temporal + scene 5 (verified 2026-12-17 on 5070 WSL):** PathRun reconcile starts the Temporal workflow (ID `pathrun-<uid>`, reject-duplicate reuse), Approval CRD decisions are forwarded as signals, workflow state projects back to PathRun status, and EvidenceBundle status is sealed with URI+digest. The same Golden Path ran with the proposal source switched to a local Qwen2.5-7B OpenAI-compatible endpoint (structured JSON proposal; parse/validation failures become gate feedback) and back to the mock agent, both ending `Succeeded/EvidenceSealed` with a single rollback commit. Agent selection lives on `AgentDefinition.spec.provider/modelEndpoint/model`, overridable per PathRun via `spec.inputs`.

## Demo acceptance

1. Normal config rollback succeeds.
2. Over-privileged proposal is denied.
3. Gate rejects with feedback and the agent corrects the proposal.
4. Worker is killed and the PathRun recovers without duplicate side effects.
5. Agent/model body is replaced while the Golden Path remains unchanged.

## Development

```bash
make test
make demo        # in-memory mock PathRun
make build       # controller + worker + demo binaries
```

M2 demo (Temporal dev server on 127.0.0.1:7233):

```bash
temporal server start-dev --ip 127.0.0.1 --port 7233 --ui-port 8233
./scripts/setup-demo-git.sh ~/envkernel-demo/payment-config
go run ./cmd/envkernel-worker &
go run ./cmd/envkernel-demo start -id normal-1 -scenario normal -repo ~/envkernel-demo/payment-config
go run ./cmd/envkernel-demo query -id normal-1
go run ./cmd/envkernel-demo approve -id normal-1
go run ./cmd/envkernel-demo result -id normal-1
```

See `ALIGNMENT.md`, `GLOSSARY.md`, `DESIGN.md`, and `docs/adr/` for the locked decisions behind this skeleton.

## License

Apache-2.0. See `LICENSE`.
