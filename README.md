# env-kernel

How do you let enterprise agents change production systems without handing them broad credentials and a shell? `env-kernel` is a Kubernetes-native control plane (9 CRDs, a Go controller, Temporal for durable workflows, and embedded Cedar for policy checks) built to constrain that path.

Instead of acting directly on infrastructure, an agent runs inside a **Project** (a Kubernetes Namespace that scopes ownership) and can only submit structured change proposals along a **Golden Path** (a versioned change contract). Each execution (**PathRun**) passes through a deterministic **Gate** that checks policy, pauses for human **Approval** on high-risk changes, hands execution to a separate tokenless **Executor** (a Temporal worker pod) that applies changes idempotently, and seals the audit trail into an **EvidenceBundle** (URI + digest). Run `make demo` to verify the full loop locally across five automated scenes on the built-in SRE config-rollback slice (`payment-prod`), then see [`examples/env-kernel-dataset/`](examples/env-kernel-dataset/) for a business-layer extension slice.

## Quickstart (out of the box)

You only need a running Docker daemon, `bash`, and `curl` or `wget` (used only if `kubectl`, `k3d`, or `kind` is missing from `PATH`). The bootstrap script reuses any `kubectl`, `k3d`, or `kind` binaries already on `PATH`, downloads missing ones at pinned versions into `.tools/`, and writes a repo-local `.tools/kubeconfig` instead of touching your own kubeconfig.

```bash
git clone https://github.com/kevinz/env-kernel.git
cd env-kernel
make demo     # local cluster + in-cluster kernel + five narrated scenes
make down     # delete the local cluster
```

`scripts/demo-five-scenes.sh` drives all five scenes end to end (tagging each `PathRun` with `envkernel.io/submitted-by`, impersonating a dedicated demo approver `--as=demo-human` to patch `Approval` resources after verifying that spoofed `decidedBy`, human-submitter self-approval, and empty `decidedBy` are rejected by Admission CEL). Each scene proves one governance property:

1. **Normal rollback** — even the happy path runs through a governed contract, not ad-hoc shell access.
2. **Over-privilege denied** — embedded Cedar blocks a proposal touching `secrets/` before it ever reaches approval or execution.
3. **Gate feedback loop** — the Gate rejects an incomplete proposal with structured feedback, and the agent fixes and resubmits it (`attempt=2`).
4. **Durable recovery** — killing the Executor (Temporal worker process) mid-approval does not lose state or duplicate work; after restart, the workflow finishes with a single operation commit.
5. **Agent body swap** — updating `AgentDefinition.spec.provider` (a platform-managed resource, not `PathRun.spec.inputs`) from mock to an OpenAI-compatible endpoint swaps only the agent body while the Golden Path, Gate, Approval, and Executor stay fixed.

What `make demo` sets up under the hood:

- **In-cluster topology:** Bootstraps a single-node `k3d` cluster (`k3s`, falling back to `ENVKERNEL_CLUSTER=kind` when needed) and applies the 9 CRDs, RBAC rules, admission policies, and the `payment-prod` sample Project. It then builds and imports container images to run Temporal (`auto-setup` + Postgres), the Go controller, the Executor (Temporal worker process), and `fake-model` inside the cluster.
- **Identity & admission checks (`scripts/up.sh`):** Before any scene runs, startup assertions verify role and admission boundaries: the controller ServiceAccount can `get tooladapters` but cannot `get secrets`, the `sre-agent` ServiceAccount cannot `update approvals`, `get secrets`, or `create tooladapters`, and the Executor pod mounts no Kubernetes token (`automountServiceAccountToken: false`). Startup also confirms that Admission rejects both malformed `PathRun` objects and any `PathRun` carrying `inputs.toolTaskQueue`.
- **Useful variations:** Run `./scripts/up.sh` to bootstrap the cluster only, `./scripts/demo-five-scenes.sh 1 3` to run selected scenes, or `KUBECONFIG=.tools/kubeconfig kubectl -n payment-prod get pathruns,approvals,evidencebundles` to inspect live resources.

**Scene 5 real-model override:** By default, Scene 5 uses the in-cluster `fake-model` service so no GPU or API key is required. To test against a real model instead, point `MODEL_ENDPOINT` and `MODEL` at an OpenAI-compatible endpoint reachable from the Executor (Temporal worker) pod (when an API key is injected into the pod, `internal/workflow/llm.go` sends it as an `Authorization: Bearer` header; prompt and proposal validation come from the GoldenPath context bundle — a real authenticated endpoint is not part of the automated verification, see honest boundaries below):

```bash
MODEL_ENDPOINT=http://<host>:8080/v1 MODEL=qwen2.5-7b-instruct make demo
```

**First-run timing:** In a full cold start—cluster deleted, all env-kernel and third-party images removed, Docker build cache pruned, and `.tools/` cleared—an end-to-end run took **602s (~10 min)** with all five scenes passing; warm-cache runs take **~2–3 min**. Network downloads (k3d, k3s/Temporal/Postgres images, and Go modules) account for most cold-start time. Tool downloads resume automatically and fall back from `k3d` to `kind` if `k3d` cannot be fetched.

## Kernel scope

The kernel behind that walkthrough is deliberately small. It contains only:

1. Project / ownership resource model
2. Golden Path and PathRun contracts
3. Identity and authorization boundaries
4. Deterministic gates
5. Durable execution
6. Evidence

Agent bodies, concrete tools, UI, model gateways, knowledge bases, and full observability platforms sit outside the kernel. Inside the cluster, the kernel expresses these boundaries through a fixed set of Kubernetes resources.

## Resource model (9 CRDs)

All kernel resources belong to the `envkernel.io/v1alpha1` API group, and each **Project** maps to a Kubernetes Namespace. Authorization splits across three layers: Kubernetes RBAC guards control-plane access, Admission CEL validates required `PathRun` reference fields, rejects platform-managed keys in `PathRun.spec.inputs` (routing, agent body, prompt, validator, evidence directory, grant, credential, and policy keys), requires an immutable `envkernel.io/submitted-by` annotation matching `request.userInfo.username` on CREATE, and enforces `Approval` separation of duties and immutability (`decidedBy == request.userInfo.username`, `decidedBy != requestedBy && request.userInfo.username != requestedBy`, transitions only from `Pending`, identity fields and decided spec immutable), and embedded Cedar evaluates data-plane operations that leave the API server. At reconcile time, the controller verifies reference existence, kind, and same-Project membership (ADR-0005; `SubjectAccessReview` is not yet implemented).

| Resource | Job |
|---|---|
| `AgentDefinition` | Declares agent identity and swappable model config (mock or OpenAI-compatible endpoint) |
| `GoldenPath` | Defines a versioned path contract: steps, risk, and definition/policy references (the controller computes and locks digests; submitters do not declare them) |
| `PathRun` | Represents one execution of a `GoldenPath`; requires immutable `envkernel.io/submitted-by` annotation, rejects 30 platform-managed keys in `spec.inputs`, and locks definition digests and ToolAdapter routing into status on first reconcile; `status` mirrors Temporal workflow state (`spec.suspended=true` pauses only before workflow start while `Pending`) |
| `Trigger` | Declares an event source for starting a `PathRun` (CRD shell only; reconciler not yet implemented) |
| `ToolGrant` | Authorizes an `AgentDefinition` to apply a tool against a bound target `ResourceBinding` within a `maxRisk` tier and optional RFC3339 `expiresAt` (optionally pinned to a `ToolAdapter`), plus optional tightening `spec.conditions` (`environments`, `requireApproval`, `maxFilesChanged`, `forbidPaths`, `allowedPaths`) compiled into forbid-only Cedar rules (ADR-0007); enforced fail-closed (single match required, `ToolGrantAmbiguous` on duplicates) before digest locking / workflow start, and re-verified for liveness before forwarding `Approved` (`status.active` reconciler not yet implemented) |
| `ToolAdapter` | Platform-managed tool registration contract: tool name, Temporal task-queue binding, schema references, risk, idempotency, dry-run/verify/compensate declarations, and optional `spec.credential` requirement for short-lived brokered credentials (ADR-0006); the controller routes execution from here, never from submitter inputs |
| `Approval` | Human decision as a resource; `proposalDigest` binds the canonical JSON `contract.ProposalDigest` (`Target`/`Files`/`Content`/`Summary`/`Tool`/`ToolAdapter`), `requestedBy` carries the authenticated submitter (`envkernel.io/submitted-by`, fail-closed when missing), and `ValidatingAdmissionPolicy` covers both `CREATE` (`Pending` + empty `decidedBy`) and `UPDATE` (separation of duties: `decidedBy` equals requesting user and both differ from `requestedBy`, transitions only from `Pending`, identity fields and decided spec immutable) |
| `EvidenceBundle` | References the sealed audit record (URI + digest) for a `PathRun` |
| `ResourceBinding` | Registers an external target (Git repo, dataset, etc.) into the Project's ownership and risk model |

How the demo verifies each of the six kernel capabilities:

| Capability | Verified by |
|---|---|
| Project / ownership model | `payment-prod` namespace; `up.sh` verifies Admission rejects a malformed `PathRun` |
| Golden Path / PathRun contracts | Scenes 1–5 all run the same `config-rollback` path |
| Identity / authz boundaries | `up.sh` checks controller SA cannot `get secrets`; `sre-agent` SA cannot `update approvals` or `get secrets` |
| Deterministic gates | Scene 2 (Cedar deny), Scene 3 (`RejectWithFeedback`) |
| Durable execution | Scene 4 (Executor (Temporal worker) killed mid-approval, single commit) |
| Evidence | Every scene ends with a sealed `EvidenceBundle` digest |

Domain workflows plug in outside the kernel as extensions.

## Extensions

Core contracts stay inside the kernel; everything domain-specific ships as an extension. Deterministic **Gate** checks come in two forms: a pre-execution **policy Gate** evaluated by embedded Cedar inside the kernel, and a post-apply **metric Gate** implemented by an out-of-kernel `Verify` activity reading platform-managed thresholds from `ToolAdapter.spec.config`.

- [`examples/env-kernel-dataset/`](examples/env-kernel-dataset/) — runs a production dataset correction inside an `analytics-prod` Project. It binds a `Dataset` target via `ResourceBinding`, defines a `dataset-correction` `GoldenPath`, and dispatches work to its own Tool Adapter Executor (Temporal worker) listening on a separate Temporal task queue declared by its `ToolAdapter` registration (no Kubernetes token). It follows the exact same proposal → Cedar gate → approval → apply → verify → evidence chain as the SRE slice while keeping dataset domain logic outside the kernel. Run it after `make demo`/`./scripts/up.sh`:

  ```bash
  ./examples/env-kernel-dataset/run.sh
  ```

- [`examples/env-kernel-gate-prometheus/`](examples/env-kernel-gate-prometheus/) — runs a config rollback with a **metric Gate** inside a `payment-metrics-prod` Project. Thresholds and query configuration live exclusively in platform-managed `ToolAdapter.spec.config` (agents cannot write `tooladapters`, and submitter `inputs` override attempts are ignored). It scrapes a demo-only synthetic `fake-exporter` via single-replica Prometheus in two acts: Act A recovers and seals `Succeeded`, Act B stays unhealthy so `Verify` fails without retrying and generic `Compensate` commits a `git revert` before sealing `Failed`. Run it after `make demo`/`./scripts/up.sh`:

  ```bash
  ./examples/env-kernel-gate-prometheus/run.sh
  ```

- [`examples/env-kernel-broker-fake/`](examples/env-kernel-broker-fake/) — a **demo-only** fake **Credential Broker** extension implementing `contract.CredentialBroker` ([ADR-0006](docs/adr/0006-credential-broker-contract-and-extension-point.md)) as an independent Go module. It issues synthetic random tokens purely to prove the broker registration, fail-closed denial/expiry, and secret-free `EvidenceBundle` contract end to end; production deployments replace it with Vault, SPIRE/SPIFFE, or cloud STS behind the same interface:

  ```bash
  cd examples/env-kernel-broker-fake && go test -race ./... && go run ./cmd/broker-fake-demo
  ```

- [`examples/env-kernel-service-binding/`](examples/env-kernel-service-binding/) — an out-of-kernel **multi-Project service-binding** extension (`collab.envkernel.io/v1alpha1`: `ServiceExport`, `ServiceBindingApproval`, `ServiceBinding`) demonstrating `risk-prod` (`risk-check`) × `payment-collab-prod` with zero kernel changes, bilateral Gates (Consumer 5-word virtual-path mapping + Provider Cedar/quota/live revocation), short-lived OBO delegation tokens (`TTL <= 5m`, demo HS256), and dual-sided isolated Evidence linked by `ProviderReceipt`. Verified via unit tests and `./examples/env-kernel-service-binding/run.sh --local` (Acts 1–5); Docker image build and in-cluster `--cluster` control-plane run verified 2026-12-27 (admission CEL self-approval block, binding Active/Revoked projection).

Extension rules: depend on kernel contracts only (never the reverse), register tools as `ToolAdapter` resources with schema/risk/idempotency/dry-run/verify/compensation declarations, keep domain concepts out of the kernel, and name extension projects `env-kernel-*`.

With the target architecture and extension model in view, it is equally important to be explicit about what this POC verifies end to end today versus what remains unimplemented.

## Current scope & honest boundaries

This repository is an evolving POC. As part of publishing honest boundaries, the table below maps what is verified end-to-end against what is **not yet implemented**:

| Verified end-to-end | Not yet implemented / honest boundaries |
|---|---|
| Single-command `make demo` bootstraps a local `k3d`/`kind` cluster and runs all 5 scenes in-cluster with a dedicated controller SA and tokenless Executor (Temporal worker). | **`GoldenPath.spec.steps` is not interpreted:** workflow execution order is hardcoded in Go (`PathRunWorkflow`); the controller reads the Tool step only to resolve its `ToolAdapter`; step DSL interpretation is future work. |
| `PathRun` reconcile resolves same-Project references (`GoldenPath`/`AgentDefinition`/`ResourceBinding`/`ToolAdapter`) and enforces a matching `ToolGrant`, locks control-plane digests + routing into `status.pinned`/`status.toolTaskQueue`, starts Temporal workflow (`pathrun-<uid>`), projects canonical `contract.ProposalDigest(in, p)` (fixed-order JSON over `Target`/`Files`/`Content`/`Summary`/`Tool`/`ToolAdapter`, `Files: nil` normalized to `[]`, order preserved; same operator used in both mock activity and controller `mockProposalDigest`) into `Approval.spec.proposalDigest` (empty digest refuses to create a fake `Approval`; mismatched existing `Approval` errors out), forwards `Approval` decisions with `ProposalDigest` as signals (verified fail-closed in the workflow before `Apply`, **and** recomputed via `contract.ProposalDigest(in, proposal)` immediately before `Apply`), and seals `EvidenceBundle` (URI + digest). Missing/cross-Project references or denied `ToolGrant` checks fail the `PathRun` with an `EvidenceBundle` record before any workflow starts. | **Digest locking & approval boundaries (ADR-0005):** `status.pinned` digests are SHA-256 over the in-cluster `GoldenPath` spec + annotations and over the `policyRef` + embedded Cedar baseline; submitter `spec.pinned` is deprecated and ignored. External Git objects behind the references are **not** fetched or hashed yet. **Blind signing:** `Approval` binds only the opaque `sha256:...` digest without a human-readable diff preview. **Temporal signal authentication:** `SignalWorkflow` has no sender auth (any caller reaching Temporal gRPC can send an approval signal with the matching digest, bypassing K8s Approval CEL). **No Approval TTL:** stale approved decisions never expire. Older/in-flight workflows that do not expose or check `ProposalDigest` fail closed. |
| Embedded Cedar (`internal/cedarpolicy`) is the sole Gate evaluator (dead `internal/gate/` package removed); evaluates data-plane proposals (`secrets/**` forbid, high-risk prod `RequireApproval`, incomplete proposal `RejectWithFeedback`). | **`Trigger` is a CRD shell only:** no reconciler or event-source runtime enforcement exists yet. |
| `spec.suspended=true` pauses an unstarted `PathRun` at `Pending/Suspended` (flipping to `false` starts execution); Admission CEL rejects changing `spec.suspended` once `status.phase` leaves empty/`Pending`, and the controller never invokes `CancelWorkflow` on already-started runs (logs + records `SuspendRejected/AlreadyStarted` condition and continues normal reconciliation/approval forwarding). | **No in-flight kill switch yet (Option A):** `spec.suspended` is strictly pre-start pause (overturning the earlier `CancelWorkflow` draft, which was semantically dishonest and could skip `seal()`/`Compensate` after `Apply`). Explicit in-flight cancellation with `workflow.NewDisconnectedContext` evidence sealing/compensation is future work. `CANCELED`/`TERMINATED` remain projected honestly if cancelled externally in Temporal, though external cancellation may skip evidence sealing. |
| Scene 4 kills and restarts the Executor (Temporal worker) mid-approval and verifies a single operation commit. | **Compensation is partially implemented; uncertain-outcome escalation is unimplemented:** generic `Compensate` dispatch on `Verify` failure is implemented in the kernel workflow when `ToolAdapter.spec.compensate.supported=true`. Only `examples/env-kernel-gate-prometheus/` implements a demo-grade `git revert` compensation; `env-kernel-sre` and `env-kernel-dataset` still declare `compensate.supported=false`. |
| Scene 5 switches proposal source between `mock` and `fake-model` (and previously against a local unauthenticated Qwen2.5-7B endpoint) on the same `config-rollback` path. | **`dedupeKey` deduplication and single-active-`PathRun` enforcement are not implemented.** |
| `examples/env-kernel-dataset/` runs a business-layer dataset correction through the same Gate/Approval/Evidence lifecycle with a separate Executor task queue. | |
| `up.sh` asserts controller SA `get secrets=no`/`get tooladapters=yes`, `sre-agent` SA `update approvals=no`, `get secrets=no`, `create tooladapters=no`, malformed `PathRun` Admission denial, and `inputs.toolTaskQueue` Admission denial. Both Admission CEL and controller `ValidatePathRunSpec` reject all 30 platform-managed `PathRun.spec.inputs` keys (including `contextContent`, `targetDir`, `proposal*`, `mockIncompleteAttempts`) by key presence; `buildWorkflowInput` scrubs all 30 reserved keys plus `verifyThreshold`, `verify.*`, and `metrics.*` from `Params` as defense in depth. `targetDir` lives exclusively in platform-managed `ToolAdapter.spec.config`, and mock proposals live in `GoldenPath` annotations (`envkernel.io/mock-proposal-*`). `readContextState` no longer accepts `contextContent` or `Params["targetDir"]`. | **Admission CEL & blacklist stopgap boundary (ADR-0005):** the 30-key blacklist is a stopgap; replacing it with a `GoldenPath` `allowedInputs` allowlist belongs to Batch C. CEL validates reference-field shape, rejects reserved `inputs` keys, verifies immutable `envkernel.io/submitted-by` against `request.userInfo.username` on CREATE, forbids post-`Pending` changes to `spec.suspended`, and enforces spec immutability on every Project namespace; it cannot look up other objects (no webhook, no `SubjectAccessReview`). `ToolAdapter` schema references are declarations only. |
| **Self-approval prevention & `Approval` `CREATE`+`UPDATE` CEL:** `config/admission/approval-policy.yaml` covers both `CREATE` (forces `decision == 'Pending'` and empty `decidedBy`) and `UPDATE` (identity-field immutability, `Pending`-only transitions, decided-spec immutability, non-empty `decidedBy == request.userInfo.username`, exact `decidedBy != requestedBy && request.userInfo.username != requestedBy`). Controller `requestedBy` fails closed when `envkernel.io/submitted-by` is missing or empty (SA fallback exists only behind the explicit `AllowMissingSubmittedByForTests` unit-test flag). `demo-five-scenes.sh` exercises direct `CREATE` `Approved`/`Pending+decidedBy`, spoofed/missing `submitted-by` on `CREATE`, `UPDATE` `submitted-by` immutability, spoofed `decidedBy` self-approval, and post-`Pending` `suspended=true` rejection. | **Proxy submission, dual accounts & demo impersonation:** when a Trigger/CI bot/Agent SA submits on behalf of a human, `requestedBy` records the proxy identity — Kubernetes `userInfo.username` cannot detect natural-person equivalence across dual accounts or delegated triggers. Local demo scripts use cluster-admin impersonation (`--as=demo-human` / `--as=demo-data-owner` / `--as=demo-sre-lead`); real deployments must authenticate approvers directly. |
| **CRD strong schemas & drift check:** all 9 CRDs enforce structural OpenAPI v3 schemas (no `x-kubernetes-preserve-unknown-fields: true`, no `additionalProperties: false`), `controller-gen` DeepCopy (no `encoding/json`), status-aligned printer columns (`Phase`/`Step`/`WorkflowID`, etc.), and `scripts/ci/check-crd-schema.py` drift checks. Type, enum, and required-field violations are always rejected by the API server. | **CRD unknown-field & `GitRef.digest` boundary:** unknown fields are rejected by strict clients (`kubectl` default strict field validation) and silently pruned by non-strict clients (`kubectl apply --validate=false`) — do not assume unknown fields are universally rejected. `GitRef.digest` stays optional because control-plane locking (`status.pinned`, ADR-0005) is authoritative. |
| **Local static & boundary CI checks (`scripts/ci/`):** `check-domain-words.sh` (zero domain words in `api/`/`internal/`/`pkg/` non-test Go files; `cmd/` excluded as demo wiring), `check-import-boundary.sh` (unidirectional kernel/extension imports), `check-rbac-static.py` (worker tokenless, no controller/agent `secrets`, no agent `approvals` write, approver bindings limited to the three demo Users), and `check-crd-schema.py` all run locally. | **GitHub Actions CI status:** baseline `.github/workflows/ci.yaml` and `.github/workflows/demo.yaml` were verified on GitHub Actions on 2026-12-22 (`ci` green; `demo` five scenes passed in 5m51s). The 2026-12-24 `ci.yaml` additions (`test -x` script exec-bit check and `gitleaks`) are syntax-validated locally (`actionlint` + PyYAML), await manual paste (GitHub App lacks `workflows` permission), and have **not** been executed on GitHub Actions yet. |
| Unit tests cover Gate, Cedar policy, workflow activities (including `VerifyResult` checks and `Compensate` dispatch), LLM parsing and `fake-model` correction loop e2e, reference resolution, `ToolGrant` enforcement & evidence propagation, Credential Broker contract/fail-closed/expiry/redaction, digest locking, `ToolConfig` propagation, and routing/credential-input scrubbing (`make test`); `make verify` runs vet/test for all four modules (root, dataset, gate-prometheus, broker-fake) plus the five scenes, dataset extension, and metric Gate extension (two acts). | **Real-model path is demo-grade:** the LLM client sends an API-key `Authorization` header when a key is injected into the Executor pod and takes prompt/validation from the GoldenPath context bundle; `go test` verifies the OpenAI-compatible correction loop against `cmd/fake-model` (`fake-sre-correction-1`), while in-cluster scene 5 defaults to `fake-model` (`fake-sre-1`). A real authenticated endpoint is not part of the automated verification. |
| | **Demo topology & targets:** single-replica Temporal `auto-setup` + Postgres with **no volume** (writes to container layer; lost on Pod restart); `examples/env-kernel-gate-prometheus/` uses a single-replica non-persistent Prometheus (`emptyDir`) scraping a synthetic `fake-exporter`; simulated Git/CSV targets on cluster volumes (no real production systems); runs on a full `k3s`/`kind` node (API-server-only is future work); tested on Linux/WSL2 `amd64` only (`macOS`/`arm64` untested). |
| **Controller-enforced `ToolGrant` authorization & Policy Compilation Layer (ADR-0007, unit-tested + property-tested + benchmarked + `scripts/demo-policy-compiler.sh`):** for any `GoldenPath` with a `Tool` step, `resolveRefs` enforces **exactly one** active same-Project `ToolGrant` (multi-match fails closed with `ToolGrantAmbiguous`) matching `AgentDefinition` subject, tool ref, optional `ToolAdapter` ref, target `ResourceBinding`, `apply` action, `maxRisk >= effectiveRisk` where `effectiveRisk = max(Namespace.risk, ResourceBinding.risk, ResourceBinding.form floor, GoldenPath.risk, ToolAdapter.risk)`, and optional future RFC3339 `expiresAt`. `ResourceBinding.spec.form` enforces both risk floors/approval rules (`NativeOwned` no floor, `Bound` `Medium` floor, `SharedProvider` / `ExternalUnowned` `High` floor + forbid-only `requireApproval` even in `test`/`dev` with all-`Low` risk; missing/invalid form fails closed) and structural invariants inside `policycompiler.Compile` (`SharedProvider` requires non-empty `spec.providerRef.name`; `ExternalUnowned` requires non-empty `spec.externalID`). At digest lock time, `internal/policycompiler` flattens ownership-form rules and `ToolGrant.spec.conditions` into **forbid-only** Cedar rules appended to the verbatim embedded `policy.cedar` baseline, AST-verifies `permitCount == 1`, pins `policyDigest`/`baselinePolicyDigest`/`toolGrantName`/`toolGrantGeneration` into `status.pinned`, and passes `compiledPolicy` + `policySources` via `contract.Input` to the tokenless Executor (digest-verified bounded LRU cache, per-path `context.path` evaluation, traversal fail-closed, non-short-circuit counterfactual probes). Baseline relaxations (`maxFilesChanged > 10`, `requireApproval: false`, `allowedPaths` targeting `secrets`) are hard-rejected at compile time (`PolicyRelaxationRejected`) with an `EvidenceBundle` and zero workflow. Before forwarding `Approved`, the controller re-checks `ToolGrant` liveness (`ToolGrantRevoked` aborts the waiting workflow cleanly). Sealed Evidence includes `compiledPolicy`, dual digests, `policySources`, and `policyDecisions[]` (with `evalDurationMicros`) for offline replay. Measured (2026-12-25, Linux amd64, Go 1.27.5, Intel Core Ultra 7 265K): `TestMonotonicityProperty1000` PASS (`seed=20261225`, `1000` trials, `0` relaxations); cached eval `1.5–2.7 µs/op` (`rules=1, paths=1`), `34.6–70 µs/op` (`rules=50, paths=10`), `106–211 µs/op` (`rules=200, paths=10`); compile + AST verify `52–410 µs/op` (`forbidPaths=0..64`). | **Policy compilation & ownership-form boundaries (ADR-0007):** structural invariants check CRD field presence only — they do not verify external ownership against a cloud/CMDB source of truth, and `ResourceBinding.status.bound` is not enforced yet. No 10th CRD (`PolicyPackage`); no external Git `policyRef` fetching; no N-level organization tree; no runtime Cedar `EntityMap` snapshots (flat scope bindings + context facts); no standalone `ToolGrant` pre-compile reconciler / `status.active`; no hot-reload of in-flight `PathRun` policies (strict pinning; revocation checked at approval forwarding); approver RBAC/groups remain in K8s RBAC + Admission CEL (not compiled into Cedar); no secondary Cedar re-evaluation on out-of-kernel extension executors; `Trigger` enforcement remains unimplemented. |
| **Credential Broker contract & extension point (ADR-0006, unit-tested + demo extension):** `pkg/contract/broker.go` defines `CredentialBroker`, `BrokerRegistry`, `BrokeredToolAdapter`, `CredentialRequest`, `CredentialRef`, and redacted `CredentialLease` (`json:"-"` + `String()`/`GoString()` redaction + error scrubbing, `15m` platform TTL ceiling, no wildcard scopes). Platform-managed `ToolAdapter.spec.credential` is validated fail-closed by the controller **after** `ToolGrant` (submitter inputs scrubbed). When `required: true`, missing/unregistered/denied/expired/over-TTL brokers fail closed before `Apply` runs and seal non-secret `EvidenceBundle` JSON; non-credentialed paths remain unchanged. [`examples/env-kernel-broker-fake/`](examples/env-kernel-broker-fake/) exercises the extension contract standalone. | **No production secret issuance inside the kernel:** the kernel defines only the contract and extension point. `examples/env-kernel-broker-fake/` issues synthetic demo-only tokens — real secret issuance (Vault, SPIRE/SPIFFE, cloud STS) must be implemented as an out-of-kernel `contract.CredentialBroker` extension. In-cluster `make demo` scenes still use non-credentialed `ToolAdapter`s (no broker sidecar deployed); per-step brokering for `Verify`/`Compensate` is out of scope. |
| **Multi-Project `service-binding` extension POC (zero kernel changes, unit-tested + `--local` 4+1 acts + `--cluster` control plane):** [`examples/env-kernel-service-binding/`](examples/env-kernel-service-binding/) (`collab.envkernel.io/v1alpha1`, importing only `pkg/contract`) implements `ServiceExport`, `ServiceBindingApproval` (with anti-self-approval Admission CEL), `ServiceBinding` with `ResourceBinding(form: SharedProvider)` projection, Provider Boundary Gate (OBO verify → live binding check → local Cedar → in-memory quota → independent audit + `ProviderReceipt`), and repeatable `./examples/env-kernel-service-binding/run.sh --local` (Acts 1–5 including revocation replay and quota exceed). | **Service-binding extension boundaries:** uses demo HS256 OBO signing (not SPIRE/Vault), single-replica in-memory sliding-window rate limiter, synthetic in-process SLO counters, `ProviderReceipt` serialized in `ApplyResult.Operation`/`VerifyResult.Checks`, and Phase 1 does not yet add `SharedProvider` `status.bound` enforcement to `internal/controller/resolve.go`. Docker build and `./run.sh --cluster` control-plane assertions verified 2026-12-27 on a Docker-enabled Linux host; data-plane acts verified via `--local` loopback. |

The independent read-only audit report ([`AGY-AUDIT-2026-12-19.md`](AGY-AUDIT-2026-12-19.md)) and prioritized remediation queue ([`FIX-QUEUE.md`](FIX-QUEUE.md)) are published in this repository as part of its honest boundaries. P0/P1 align disclosures, startup assertions, and the kernel/extension boundary; P2 (ToolAdapter registration, digest locking, controller reference checks) is recorded in [`docs/adr/0005-tooladapter-registration-digest-locking-reference-checks.md`](docs/adr/0005-tooladapter-registration-digest-locking-reference-checks.md); remaining items stay openly tracked in the queue.

## Demo acceptance

A passing `make demo` run verifies five outcomes:

1. A normal config rollback succeeds through the governed path.
2. Cedar denies an over-privileged proposal before execution.
3. The Gate rejects an incomplete proposal with feedback, and the agent corrects it.
4. A PathRun recovers after its Executor (Temporal worker) is killed, with no duplicate side effects.
5. Swapping the agent or model body leaves the Golden Path unchanged.

## Development

```bash
make test        # unit tests (gate, Cedar policy, workflow, controller resolution/locking)
make verify      # vet/test (root + dataset + gate-prometheus) -> five scenes -> dataset -> gate-prometheus
make vet
make build       # controller + worker + demo + fake-model binaries
make images      # docker images for controller / worker / fake-model
make mock-demo   # in-memory mock PathRun, no cluster
```

## Documentation

- [`DEMO.md`](DEMO.md) — scene-by-scene narration (Chinese)
- [`AGENTS.md`](AGENTS.md) — collaboration contract and judgment rules for agents
- [`AGY-AUDIT-2026-12-19.md`](AGY-AUDIT-2026-12-19.md) — independent read-only audit report
- [`FIX-QUEUE.md`](FIX-QUEUE.md) — prioritized remediation queue (P0–P3)
- [`ALIGNMENT.md`](ALIGNMENT.md) & [`docs/adr/`](docs/adr/) — locked architecture decisions
- [`GLOSSARY.md`](GLOSSARY.md) — canonical kernel terminology
- [`DESIGN.md`](DESIGN.md) — v0.2 historical draft (code in `api/v1alpha1/` is authoritative)

## License

Apache-2.0. See `LICENSE`.
