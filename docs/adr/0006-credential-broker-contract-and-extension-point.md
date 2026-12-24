# Credential Broker contract and extension point

Status: accepted (2026-12-24). Implements locked decision #27 in
[`ALIGNMENT.md`](../../ALIGNMENT.md) ("Agents never receive secrets;
executors use short-lived brokered credentials") and builds on
[`0005-tooladapter-registration-digest-locking-reference-checks.md`](0005-tooladapter-registration-digest-locking-reference-checks.md)
and [`docs/toolgrant-enforcement-design-2026-12-24.md`](../toolgrant-enforcement-design-2026-12-24.md).

## Context

`ToolGrant` authorization is now enforced fail-closed in the controller
before digest locking and workflow start. However, a `ToolGrant` authorizes
scope only and carries no credentials. Without a kernel-defined Credential
Broker contract and extension point, tool executors that need access to
external systems are pushed toward static secrets mounted on Executor pods,
submitter-supplied inputs, or ad-hoc secret handling that risks leaking
token values into Temporal workflow history, logs, or `EvidenceBundle`
records.

By decision (2026-12-24), **the kernel defines only the contract and
extension point** — it does **not** mint or issue production secrets inside
the kernel. Real credential issuance belongs to out-of-kernel `env-kernel-*`
extensions (for example, Vault, SPIRE/SPIFFE, or cloud STS adapters)
implementing the same interface.

### Kernel Admission Test

Removing the Credential Broker contract and its fail-closed enforcement
collapses the secret-isolation boundary: executors would fall back to
static credentials or submitter-controlled routing/inputs, and token values
could cross into Temporal history or sealed evidence. It therefore belongs
in the kernel contract layer (`pkg/contract`), while every concrete issuer
stays outside the kernel.

## Decision

### 1. Broker contract interface (`pkg/contract/broker.go`)

The contract lives in `pkg/contract` because it is the single public
boundary allowed by `scripts/ci/check-import-boundary.sh`: out-of-kernel
extensions import only `envkernel.io/kernel/pkg/contract`, never
`internal/*` or `api/*`.

- **Request (`CredentialRequest`)**: identifies the authorized execution
  context — `PathRunID`, `ToolGrant`, `Tool`, `ToolAdapter`, `Principal`,
  `Resource`, `Environment`, `BrokerRef`, `Scopes`, `MaxTTL`, and `Purpose`.
- **Response (`CredentialLease`)**:
  - `Ref` (`CredentialRef`): non-secret audit metadata — `Ref`, `Broker`,
    `Purpose`, `Scopes`, `IssuedAt`, and `ExpiresAt`.
  - `Secret` (`string`, `json:"-"`): ephemeral credential value intended
    exclusively for the Executor process. `CredentialLease.String()` and
    `GoString()` redact `Secret` as `[REDACTED]`.
- **Platform baseline ceiling**: `PlatformMaxCredentialTTL = 15 * time.Minute`.
  A `CredentialSpec` with `Required: true` must declare a non-empty
  `BrokerRef`, non-empty `Scopes` containing no empty or wildcard (`"*"`)
  entry, and `0 < MaxTTL <= PlatformMaxCredentialTTL`. Platform baselines
  can only tighten, never relax.
- **Secret isolation**: `Secret` is passed strictly in-process inside the
  Executor via `context.Context` (`WithCredentialLease` /
  `CredentialLeaseFromContext`). It never enters Temporal workflow history,
  `contract.Input`, `contract.ApplyResult`, `contract.Output`,
  `EvidenceBundle`, or logs. Errors returned by brokers or inner adapters
  have any leaked secret substring scrubbed before leaving
  `BrokeredToolAdapter`.

### 2. Extension registration pattern (aligned with `ToolAdapter`, ADR-0005)

- **Control plane**: An optional `spec.credential`
  (`CredentialRequirement`: `required`, `brokerRef`, `scopes`, `maxTTL`,
  `purpose`) is added to the existing `ToolAdapter` CRD (keeping the kernel
  at nine CRDs). It inherits `ToolAdapter` RBAC: agents are read-only and
  cannot write `tooladapters`. Submitter `PathRun.spec.inputs` cannot
  override or widen `brokerRef`, `scopes`, `maxTTL`, or supply secrets;
  the controller scrubs those keys from `contract.Input.Params`.
- **Runtime plane**: Broker extensions implement `contract.CredentialBroker`
  (`Name() string`, `Issue(ctx, CredentialRequest) (CredentialLease, error)`),
  register into a `contract.BrokerRegistry` inside the Executor process, and
  wrap the `contract.ToolAdapter` with `contract.BrokeredToolAdapter`.

### 3. Ordering with `ToolGrant` and Cedar Gate

Credential brokering always occurs **after** `ToolGrant` enforcement and
Cedar Gate approval:

- **Control plane (`resolveRefs`)**: Reference checks → `ToolAdapter`
  resolution → **`ToolGrant` enforcement** → **`CredentialRequirement`
  validation** → digest locking → workflow start.
- **Data plane (`PathRunWorkflow`)**: `AgentProposal` → Cedar `Gate` →
  `Approval` (when required) → Cedar re-evaluation → **Executor
  `CredentialBroker.Issue` + expiry/ceiling validation** →
  `ToolAdapter.Apply` → `Verify` → `WriteEvidence`.

Every `CredentialRequest` carries the controller-resolved `ToolGrant` name;
if `ToolGrant` is missing, `BrokeredToolAdapter` fails closed before
invoking any broker.

### 4. Fail-closed semantics

- **Control plane**: When `ToolAdapter.spec.credential.required` is `true`
  and `brokerRef` is missing, `PathRun` fails at `CredentialConfigCheck`
  with reason `CredentialBrokerNotConfigured`. When `maxTTL` is missing,
  unparseable, non-positive, or exceeds `15m`, or `scopes` is empty or
  contains `"*"`, `PathRun` fails at `CredentialConfigCheck` with reason
  `CredentialSpecInvalid`. Both record an `EvidenceBundle` condition and
  start no workflow.
- **Runtime plane**: When a required broker is unregistered, unavailable,
  returns an error, denies the request, returns an already-expired lease,
  returns a lease whose TTL exceeds `min(MaxTTL, PlatformMaxCredentialTTL)`,
  or an unwrapped executor returns no `CredentialRef`, the tool `Apply`
  side effect is prevented (or rejected before completion),
  `PathRunWorkflow` stops fail-closed (`Phase: "Denied"` or `"Failed"`,
  `Step: "CredentialBroker"`), and seals an `EvidenceBundle` JSON recording
  the reason and zero secret material.

### 5. Behavior when no broker is registered

Two options were considered:

1. **Unchanged (skip brokering) for all paths** — rejected because a
   `ToolAdapter` declaring `spec.credential.required: true` would silently
   run without a brokered credential, violating fail-closed safety.
2. **Fail-closed for adapters declaring `spec.credential.required: true`;
   unchanged for adapters that do not** *(chosen)* — explicitly rejects
   execution and seals Evidence when a required broker is absent, while
   preserving backward compatibility for existing non-credentialed Golden
   Paths and extensions.

## Consequences

- Kernel stays at nine CRDs; `ToolAdapter.spec.credential` is optional so
  existing manifests remain valid.
- Agents never see credentials; executors receive short-lived scoped leases
  in memory only; sealed Evidence records only non-secret `CredentialRef`
  metadata (`ref`, `broker`, `purpose`, `scopes`, `issuedAt`, `expiresAt`).
- `examples/env-kernel-broker-fake/` proves the extension contract end to
  end with synthetic short-lived demo tokens only; production issuance
  (Vault, SPIRE/SPIFFE, cloud STS) must implement `contract.CredentialBroker`
  outside the kernel.
- Per-step credential brokering for `Verify` / `Compensate` and broker
  revocation callbacks are out of scope for this revision; current
  brokering wraps `Apply` only.
