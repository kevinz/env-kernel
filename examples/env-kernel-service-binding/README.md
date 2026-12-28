# env-kernel-service-binding (extension example)

An out-of-kernel extension implementing **multi-Project cross-namespace service
collaboration** (`risk-prod` exporting `risk-check` × `payment-collab-prod`
consuming it) with **zero modifications to the `env-kernel` core** (the 9 kernel
CRDs, `api/`, `internal/`, and `pkg/` stay untouched).

Dependency direction is strictly unidirectional: this module imports only
`envkernel.io/kernel/pkg/contract` from `envkernel.io/kernel`. Control-plane
reconciliation talks to Kubernetes CRDs through `k8s.io/client-go/dynamic` and
`unstructured.Unstructured`.

## Resource model (`collab.envkernel.io/v1alpha1`)

- **`ServiceExport`** (Provider namespace, `risk-prod`): declares API operations
  (normalized virtual paths), version, risk floor, SLO target, allowed consumer
  namespaces/environments, `approvalMode` (`Manual` | `DeclarativeGrant`),
  `quotaCeiling`, and Provider-owned `policyBaseline` (`forbidOperations`,
  `maxItemsPerRequest`).
- **`ServiceBindingApproval`** (Provider namespace, `risk-prod`): separate
  approval/revocation resource so the immutable single-Project kernel `Approval`
  resource is left unchanged. Protected by `ValidatingAdmissionPolicy` CEL
  enforcing immutable identity fields, `Pending -> Approved|Rejected`,
  `Approved -> Revoked`, terminal immutability for `Rejected`/`Revoked`,
  `decidedBy == request.userInfo.username`, and anti-self-approval across
  namespaces.
- **`ServiceBinding`** (Consumer namespace, `payment-collab-prod`): requests a
  version, operation subset, quota, and optional RFC3339 lease expiry; status
  reports binding phase, health/SLO, effective risk/operations/quota, and
  `bindingDigest`. The extension controller projects liveness onto the Consumer
  Project's core `ResourceBinding(form: SharedProvider)`.

## Bilateral Gate & Evidence isolation

1. **Consumer side (`payment-collab-prod`)**: reuses the kernel's fixed 5-word
   `ToolGrant.spec.conditions` vocabulary (mapping exported operations to
   virtual paths under `allowedPaths`/`forbidPaths`). `ToolAdapter` sets
   `spec.credential.required: true` and wires `obo.Broker`
   (`contract.CredentialBroker`, ADR-0006) into `contract.BrokeredToolAdapter`.
   The Executor stays tokenless (`automountServiceAccountToken: false`) and the
   Agent never receives signing keys or tokens.
2. **Provider side (`risk-prod`, `risk-service`)**: enforces the **Provider
   Boundary Gate** on every request in strict order:
   1. Verify short-lived OBO token signature, audience, expiry, and scope
      (`act=Executor`, `obo=Agent`, `TTL <= 5m`).
   2. Live `ServiceBinding` liveness check (revocation is fail-closed
      immediately without waiting for token TTL expiry).
   3. Local Provider Cedar evaluation (`forbid`-only tightening; Cedar source is
      never returned to consumers).
   4. Authoritative per-binding quota / rate-limit check (`429 QuotaExceeded`).
   5. Seal independent `ProviderAuditRecord` JSON and return a non-secret
      `ProviderReceipt` (`providerEvidenceID`, `providerEvidenceDigest`,
      `providerPolicyDigest`, `correlationID`, `credentialRef`).
3. **Dual-sided Evidence cross-verification**: Provider audit files never store
   Consumer prompts, `ToolGrant` definitions, or raw OBO tokens. Consumer
   `ApplyResult.Operation` and `VerifyResult.Checks` serialize the
   `ProviderReceipt` (Phase 1 carrier with zero `pkg/contract` changes).

## Acceptance walkthrough (Acts 1–4 + Act 5 quota)

- **Act 1 (Normal binding & invocation)**: anti-self-approval rejects
  `sre-agent`; `demo-risk-owner` approves; `ServiceBinding` reaches `Active` and
  projects `ResourceBinding(form: SharedProvider, bound: true)`; cross-Project
  `ops/evaluate-change` succeeds with matching `correlationID`,
  `credentialRef.ref`, and `providerEvidenceDigest` on both sides.
- **Act 2 (Unbound / pending rejected)**: `rogue-prod` with no `ServiceBinding`
  is denied by the OBO Broker before any HTTP call; direct unauthenticated call
  gets `401 MissingOBOToken`; `PendingApproval` binding stays `bound=false`.
- **Act 3 (Provider tightens policy)**: `risk-prod` adds `ops/freeze-override`
  to `policyBaseline.forbidOperations` without touching Consumer resources;
  `ops/freeze-override` is blocked with `403 ProviderPolicyDenied` and the new
  `providerPolicyDigest`, while `ops/evaluate-change` still succeeds.
- **Act 4 (Binding revoked -> immediate fail-closed)**: `demo-risk-owner`
  transitions `ServiceBindingApproval` to `Revoked`; `ServiceBinding` and
  `ResourceBinding.status.bound` flip to `Revoked`/`false`; new calls fail at
  the Broker and replaying a still-unexpired OBO token straight at Provider Gate
  returns `403 BindingRevoked`.
- **Act 5 (Quota exceeded)**: with `requestsPerMinute: 1`, the first call
  succeeds and the second returns `429 QuotaExceeded` with a `ProviderReceipt`.

Run locally (no Docker required; executes real loopback HTTP, real `cedar-go`,
and dual-sided JSON audit files):

```bash
./examples/env-kernel-service-binding/run.sh --local
```

Run in-cluster (requires Docker and a running kernel cluster from `./scripts/up.sh`):

```bash
./examples/env-kernel-service-binding/run.sh --cluster
```

Run unit & integration tests:

```bash
cd examples/env-kernel-service-binding
go vet ./... && go test -race -v ./...
```

## Honest boundaries

- **Demo-only OBO token signing**: `internal/obo` uses symmetric HMAC-SHA256
  (`HS256`) with a shared demo key. Production deployments must replace it with
  SPIRE/SPIFFE JWT-SVID or Vault OIDC/STS behind `contract.CredentialBroker`.
- **In-memory single-replica rate limiter**: `internal/providergate/limiter.go`
  tracks a 60-second sliding window in process memory; multi-replica production
  requires a shared gateway or Redis limiter.
- **In-process SLO telemetry**: `/v1/slo` reports simple in-memory counters and
  a synthetic latency reading; no APM/burn-rate observability platform is built.
- **`ProviderReceipt` carrier (D4)**: serialized into `ApplyResult.Operation`
  (`provider-receipt:<json>`) and `VerifyResult.Checks` to avoid modifying
  `pkg/contract` in Phase 1.
- **Virtual-path mapping (D3)**: API operations are mapped to `allowedPaths` /
  `forbidPaths` virtual paths to preserve the fixed 5-word policy compiler
  vocabulary. Complex business predicates live in the Provider Gate.
- **No kernel `SharedProvider` check yet (D1 Phase 1)**: `internal/controller/resolve.go`
  is unmodified in Phase 1; runtime safety is enforced fail-closed by the OBO
  Broker and Provider Boundary Gate.
- **Cluster execution status**: in this sandbox environment, `/var/run/docker.sock`
  is not accessible to the unprivileged execution user, so `Dockerfile` build
  and `./run.sh --cluster` were **not** executed here; unit tests, `go vet`,
  static checks, and repeatable `./run.sh --local` (Acts 1–5) were verified.
