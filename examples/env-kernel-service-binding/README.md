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

## Bilateral Gate, Snapshot Freshness & Evidence Isolation

1. **Consumer side (`payment-collab-prod`)**: reuses the kernel's fixed 5-word
   `ToolGrant.spec.conditions` vocabulary (mapping exported operations to
   virtual paths under `allowedPaths`/`forbidPaths`). `ToolAdapter` sets
   `spec.credential.required: true` and wires `obo.Broker`
   (`contract.CredentialBroker`, ADR-0006) into `contract.BrokeredToolAdapter`.
   The Executor stays tokenless (`automountServiceAccountToken: false`) and the
   Agent never receives signing keys or tokens.
2. **Authenticated control-to-data-plane heartbeat (`/internal/sync`)**:
   `binding-controller` pushes a `SyncPayload` (`syncedAt` in RFC3339Nano,
   monotonic `sequence`, `exports`, `bindings`) on every 2s reconcile tick with
   `Authorization: Bearer <SYNC_TOKEN>` (injected from `Secret/sync-token`).
   `risk-service` verifies the bearer token with `subtle.ConstantTimeCompare`
   (`401` on missing/invalid token; `503 SyncAuthNotConfigured` fail-closed when
   `SYNC_TOKEN` is unconfigured) and anchors `lastSyncAt` to its own receive
   clock to avoid clock-skew bypasses.
3. **Provider side (`risk-prod`, `risk-service`)**: enforces the **Provider
   Boundary Gate** on every `/v1/risk-check` request in strict order:
   0. **Snapshot freshness pre-check (`MaxSyncStaleness`, default `10s`)**:
      cold start before first sync returns `503 SnapshotNotReady`; stale
      snapshot (`now - lastSyncAt > 10s`, e.g. `binding-controller` outage)
      returns `503 SnapshotStale`. Both seal a `ProviderAuditRecord`
      (`Decision=Deny`) recording measured `snapshotAgeSeconds`. `/healthz`
      remains `200` (so Kubernetes keeps Service endpoints attached and the Gate
      can serve deterministic `503` + audit records), while `/readyz` exposes
      freshness state (`200` fresh / `503` unready or stale with age).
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
4. **NetworkPolicy (`risk-service-ingress`)**: restricts TCP `8080` ingress on
   `risk-service` strictly to `payment-collab-prod` (data-plane calls) and
   `envkernel-system` (`binding-controller` sync). Unbound Projects such as
   `rogue-prod` are dropped at L3/L4 while DNS and node-local kubelet `/healthz`
   probes remain unaffected.
5. **Dual-sided Evidence & Stage 1 `evidence-bundle.json`**: Provider audit
   files never store Consumer prompts, `ToolGrant` definitions, sync tokens, or
   raw OBO tokens. Passing `--bundle-out <path>` exports the 4-script
   environment-centric causal bundle (`Observe -> Decide -> Act -> Verdict`)
   defined in [`evidence/README.md`](evidence/README.md).

## Acceptance walkthrough (4 core scripts + unbound/quota/security probes)

- **Pre-flight probes**: anti-self-approval CEL blocks `sre-agent`;
  `dataplane-probe sync-probe` verifies unauthenticated and wrong-token
  `PUT /internal/sync` both return `401`; `netpol-probe` (in `--cluster`)
  verifies `payment-collab-prod` reaches `risk-service` (`200`) while
  `rogue-prod` resolves DNS (`dnsResolved=true`) but is blocked at TCP `8080`
  (`reachable=false` within `<= 5s`).
- **Act 1 (Normal binding & invocation)**: `demo-risk-owner` approves;
  `ServiceBinding` reaches `Active` and projects
  `ResourceBinding(form: SharedProvider, bound: true)`; cross-Project
  `ops/evaluate-change` succeeds (`200 OK`) with matching `correlationID`,
  `credentialRef`, and `providerEvidenceDigest`, saving an unexpired OBO token
  for later replay checks.
- **Act 2 (Unbound / pending rejected, `--local`)**: `rogue-prod` with no
  `ServiceBinding` is denied by the OBO Broker before any HTTP call; direct
  unauthenticated call gets `401 MissingOBOToken`; `PendingApproval` binding
  stays `bound=false`.
- **Act 3 (Provider tightens policy)**: `risk-prod` adds `ops/freeze-override`
  to `policyBaseline.forbidOperations` without touching Consumer resources;
  `ops/freeze-override` is blocked with `403 ProviderPolicyDenied` and the new
  `providerPolicyDigest`, while `ops/evaluate-change` still succeeds (`200 OK`).
- **Act 6 (Controller outage -> `503 SnapshotStale` -> recovery `200 OK`)**:
  `binding-controller` heartbeat stops (`replicas=0` in `--cluster`; clock
  advanced `> 10s` without sync in `--local`); once `snapshotAgeSeconds > 10s`,
  `/v1/risk-check` fails closed with `503 SnapshotStale` (eliminating the 5m
  token-TTL fail-open window) and seals a `ProviderAuditRecord`; restoring
  controller heartbeat recovers `/v1/risk-check` to `200 OK`.
- **Act 4 (Binding revoked -> immediate fail-closed)**: `demo-risk-owner`
  transitions `ServiceBindingApproval` to terminal `Revoked`; `ServiceBinding`
  and `ResourceBinding.status.bound` flip to `Revoked`/`false`; new calls fail
  at the Broker and replaying the still-unexpired Act 1 OBO token straight at
  Provider Gate returns `403 BindingRevoked`.
- **Act 5 (Quota exceeded, `--local`)**: with `requestsPerMinute: 1`, the first
  call succeeds and the second returns `429 QuotaExceeded`.

Run locally (no Docker required; executes real loopback HTTP, authenticated
`/internal/sync`, freshness fail-closed, real `cedar-go`, and dual-sided JSON
audit files):

```bash
./examples/env-kernel-service-binding/run.sh --local \
  --bundle-out examples/env-kernel-service-binding/evidence/evidence-bundle.json
```

Run in-cluster (requires Docker and a running kernel cluster from `./scripts/up.sh`;
drives real in-cluster HTTP requests via `cmd/dataplane-probe`; `run.sh` forwards
host `HTTP(S)_PROXY` and `GOPROXY` as Docker build-args — e.g.
`GOPROXY=https://goproxy.cn,direct` — and `Dockerfile` caches `go mod download`
independently of source or `evidence/*.json` bundle updates):

```bash
./examples/env-kernel-service-binding/run.sh --cluster \
  --bundle-out examples/env-kernel-service-binding/evidence/evidence-bundle.json
```

Run unit & integration tests:

```bash
cd examples/env-kernel-service-binding
go vet ./... && go test -race -v ./...
```

## Honest boundaries

- **Demo-only symmetric OBO signing (`HS256`; `Ed25519` not yet implemented)**:
  `internal/obo` uses symmetric HMAC-SHA256 (`HS256`) with a shared demo key
  (`Secret/obo-signing-key`). Asymmetric `Ed25519` signing and production
  SPIRE/SPIFFE JWT-SVID or Vault OIDC/STS issuance are **not yet implemented**.
- **Demo-only static `/internal/sync` bearer secret**: `SYNC_TOKEN` uses a
  shared Kubernetes `Secret/sync-token` verified via
  `subtle.ConstantTimeCompare` (`401` on missing/wrong token, `503` when
  unconfigured), not mTLS or SPIFFE workload identity.
- **Snapshot freshness ceiling & `/readyz` probe decoupling**: `MaxSyncStaleness`
  defaults to `10s` (5x the 2s controller resync tick). Kubernetes
  `readinessProbe` intentionally stays on `/healthz` (process liveness) rather
  than `/readyz` (snapshot freshness) so `Service/risk-service` retains
  endpoints during a controller outage and Consumers receive deterministic
  `503 SnapshotStale` + sealed `ProviderAuditRecord` from the Gate instead of
  `kube-proxy` connection refusal.
- **NetworkPolicy CNI dependency**: `NetworkPolicy/risk-service-ingress` is
  enforced on CNI controllers with NetworkPolicy support (such as k3s's embedded
  `kube-router`, verified by `rogue-prod` `netpol-probe` in `run.sh --cluster`);
  clusters using a CNI without NetworkPolicy enforcement (e.g. bare `kindnet`)
  do not enforce L3/L4 drops.
- **Simulated business scoring, in-memory quota & SLO counters**: `risk-check`
  verdicts/scores are deterministic simulation logic; `limiter.go` and `/v1/slo`
  use single-replica in-process memory.
- **`ProviderReceipt` carrier (D4) & no kernel `SharedProvider` check yet (D1)**:
  serialized into `ApplyResult.Operation` / `VerifyResult.Checks` with zero
  `pkg/contract` or `internal/controller/resolve.go` changes.
- **Verification status**: unit tests (`go vet ./... && go test -race ./...`)
  and repeatable `./run.sh --local --bundle-out ...` (`9/9` checks including
  sync auth `401/503`, cold-start `503 SnapshotNotReady`, Act 6 `503 SnapshotStale`
  + recovery `200`, Act 4 revocation replay `403`, and secret-free causal
  bundle) were executed in the Stage 1 implementation workspace (no Docker);
  in-cluster `./run.sh --cluster --bundle-out ...` (control plane +
  `dataplane-probe` data plane + `NetworkPolicy` rogue probe) runs on the
  Docker/k3s acceptance host.
