# env-kernel-broker-fake (demo-only Credential Broker extension)

> **DEMO ONLY — NOT FOR PRODUCTION SECRET ISSUANCE.**
> This extension mints synthetic random tokens (`fake-demo-tok-...`) strictly
> to prove the `env-kernel` Credential Broker contract (`pkg/contract`,
> [ADR-0006](../../docs/adr/0006-credential-broker-contract-and-extension-point.md))
> end to end. Production deployments must implement the exact same
> `contract.CredentialBroker` interface outside the kernel using Vault,
> SPIRE/SPIFFE, cloud STS, or an equivalent secret authority.

## What this extension proves

- **Contract boundary:** Independent Go module importing only
  `envkernel.io/kernel/pkg/contract` (enforced by
  `scripts/ci/check-import-boundary.sh`).
- **Executor-side registration:** Registers `FakeBroker` into
  `contract.BrokerRegistry` and wraps a `contract.ToolAdapter` with
  `contract.BrokeredToolAdapter`.
- **Fail-closed safety:** Rejects missing `ToolGrant`, disallowed/wildcard
  scopes, denied principals, unregistered brokers, and expired leases before
  invoking `Inner.Apply`.
- **TTL clamping:** Enforces `min(req.MaxTTL, broker.maxTTL, contract.PlatformMaxCredentialTTL)`.
- **Zero secret leakage:** Token values travel strictly in-process via
  `context.Context`; `ApplyResult`, `CredentialRef`, serialized JSON, and
  logs contain only non-secret reference metadata (`fake-cred-...`, broker
  name, purpose, scopes, `issuedAt`, `expiresAt`).

## Run it

```bash
cd examples/env-kernel-broker-fake
go test -race ./...
go run ./cmd/broker-fake-demo
```

## Honest boundaries

- Issues synthetic in-memory random tokens only — no Vault, SPIRE, KMS, OIDC,
  or real external credential authority is contacted.
- Standalone CLI / `go test` extension; not deployed as a cluster sidecar in
  `make demo`.
- Per-step credential brokering for `Verify`/`Compensate` and broker-side
  revocation callbacks are out of scope for ADR-0006.
