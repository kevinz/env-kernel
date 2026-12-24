# env-kernel-dataset (extension example)

A business-layer extension proving the kernel is general: the same
ownership, gate, approval, durable-execution and evidence contracts that
govern the SRE config-rollback slice also govern a **production dataset
correction** — with the domain logic outside the kernel.

Incident: the `orders-daily` dataset double-counted 2026-12-17 (duplicate
date row, 2× orders/revenue). The `dataset-correction` Golden Path runs:
structured proposal → Cedar gate (`RequireApproval` for high-risk prod) →
human approval → extension tool apply → verify → sealed evidence.

## What is extension, what is kernel

| Piece | Lives in | Notes |
|---|---|---|
| Project `analytics-prod` (Namespace, RBAC, admission binding) | extension manifests | Same shape as `payment-prod`; agent cannot self-approve |
| `AgentDefinition/data-agent`, `ResourceBinding/orders-daily` (kind `Dataset`, form `Bound`), `ToolGrant`, `ToolAdapter/dataset-correction`, `GoldenPath/dataset-correction` | extension manifests | Kernel resource types only |
| Tool Adapter (`internal/adapter`) | extension code | CSV schema validation, idempotent apply by operation ID, verify; production version would call the warehouse API under the same contract |
| Extension Executor (`cmd/dataset-worker`, Temporal worker process) | extension code | Own Temporal task queue `env-kernel-tools-dataset`, no K8s token, mounts only the dataset volume |
| Proposal / gate / approval / evidence / PathRun lifecycle | kernel | Unchanged semantics; Cedar baseline is domain-free |

Dependency direction is extension → kernel contract types
(`pkg/contract` Input/Proposal/ApplyResult, own Go module). The kernel imports nothing from
this directory and contains no dataset/business concepts.

Kernel extension points used (generic, not domain-shaped):

1. **Gate identity from resources** — controller derives Cedar
   principal (`analytics-prod/data-agent`) and resource
   (`Dataset/orders-daily`) from `AgentDefinition` + `ResourceBinding`;
   the baseline Cedar policy permits by deterministic context
   (environment/risk/approved/completeness/blast radius, `secrets/**`
   forbidden), not by per-project permits.
2. **Structured proposal via context bundle** — PathRun inputs carry
   `proposalTarget/proposalContent/proposalSummary` for the mock body; a
   real agent body emits the same `Proposal` shape.
3. **ToolAdapter registration routing** — the `ToolAdapter/dataset-correction`
   resource declares the tool, task queue, schema references, risk,
   idempotency, and verify/compensate contract; the controller resolves the
   GoldenPath Tool step to it and routes only Tool/Verify activities to the
   extension Executor (Temporal worker process). Submitter inputs cannot
   choose routing (`inputs.toolTaskQueue` is rejected at admission,
   ADR-0005). Proposal, gate, approval and evidence stay on the kernel queue.

## Run it

Prerequisite: kernel cluster up (`./scripts/up.sh` or `make demo` from the
repo root, Docker running).

```bash
./examples/env-kernel-dataset/run.sh
```

The script builds/imports the extension Executor (`env-kernel-dataset-worker`)
image, applies the `analytics-prod` Project, asserts that `data-agent`
cannot `update approvals` or `get secrets`, runs one PathRun to
`Succeeded/EvidenceSealed`, and asserts the corrected dataset (single
2026-12-17 row, 1204 orders) plus the sealed `EvidenceBundle` digest.
Re-runnable: each run seeds the bad dataset again and uses a timestamped
PathRun.

Inspect afterwards:

```bash
KUBECONFIG=.tools/kubeconfig kubectl -n analytics-prod \
  get pathruns,approvals,evidencebundles,resourcebindings,toolgrants
```

## Honest boundaries

- The dataset is a Git-backed CSV on a cluster volume (versioned-file
  adapter), not a real warehouse; the adapter contract — validate,
  idempotent apply, verify, compensate by re-applying prior content — is
  the part meant to transfer.
- The mock agent relays the proposal from the context bundle; switching
  this extension to a real LLM body is not yet supported because
  `internal/workflow/llm.go` currently sends no API-key `Authorization`
  header and hardcodes SRE `config-rollback` prompt/validation (tracked
  in [`FIX-QUEUE.md`](../../FIX-QUEUE.md) P1).
- `ToolGrant` scope, risk tier, and optional RFC3339 expiry are enforced
  fail-closed by the controller before digest locking / workflow start
  (never trusted to extension adapter code); the Credential Broker for
  short-lived warehouse credentials and `ToolGrant.status.active`
  reconciliation remain future kernel work (the Executor must never hand
  credentials to the agent).
