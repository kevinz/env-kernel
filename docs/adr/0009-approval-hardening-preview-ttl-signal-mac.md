# ADR-0009: Approval Hardening (Preview, TTL, and Signal HMAC)

Date: 2026-12-28
Status: Accepted (implemented; cluster `make verify` pending on Docker-enabled host)

## Context

Following ADR-0005 and ADR-0008, three approval-plane boundaries remained explicitly open in `README.md` and `DEMO.md`:

1. **Blind signing**: `Approval` bound only an opaque `sha256:...` `proposalDigest` with no human-readable summary of the proposed change.
2. **No Approval TTL**: stale pending or approved decisions never expired.
3. **Unauthenticated Temporal approval signals & incomplete self-approval closure**: any caller able to reach Temporal gRPC could forge an approval signal carrying the queried `ProposalDigest`, bypassing Kubernetes Admission CEL; `Input.RequestedBy` was not populated for workflow-layer self-approval checks; and `envkernel-controller` identity was not explicitly blocked from `Approved` decisions at all three layers.

## Decisions

### 1. Bounded, best-effort redacted `proposalPreview` + `previewDigest`

- `api/v1alpha1.ApprovalSpec` adds optional `proposalPreview` (using `int64` counters for `filesTotal` and `contentBytes` to satisfy `check-crd-schema.py`), `previewDigest`, and `expiresAt`. No new CRD or breaking field removal is introduced.
- `pkg/contract.BuildProposalPreview` is the single operator used by both Temporal workflows and the controller mock driver. Sensitive paths (`secrets/`, `*.pem`, `*.key`, `.env`, `credentials`) fully redact `contentPreview` to `[REDACTED: sensitive path]`. PEM blocks, `Bearer` tokens, secret-like key/value lines, high-entropy long hex (`>= 32`), and long Base64 (`>= 40`) are redacted while exempting canonical `sha256:<64hex>` digests and benign names (`token_bucket`, `password_policy_min_len`). Redaction runs **before** UTF-8-safe truncation (`<= 2048 B` content, `<= 512 B` summary, `<= 20` files, `<= 256 B`/file).
- `PreviewDigest` hashes the redacted, truncated preview so approvers sign exactly what they inspect, while `ProposalDigest` continues binding the full raw proposal.
- The workflow exposes `ProposalPreview`/`PreviewDigest`/`ApprovalExpiresAt` atomically only upon entering `StepTypeApproval` (never right after `AgentProposal`), and clears them on exit.

### 2. Workflow-authoritative Approval TTL

- `workflow.Now(ctx).Add(ttl)` is the single authoritative deadline source (default `24h`, bounds `10s..72h`, configurable only via platform-managed `GoldenPath` annotation `envkernel.io/approval-ttl`). The controller copies `state.ApprovalExpiresAt` verbatim into `Approval.spec.expiresAt` and never computes its own independent workflow clock.
- The workflow arms a cancellable `workflow.NewTimer(timerCtx, ttl)` and re-checks `workflow.Now(ctx).Before(deadline)` and `sig.ExpiresAt == deadlineStr` after MAC verification so same-tick races fail closed (`Denied/ApprovalExpired`).
- On the forwarding side, the controller checks wall-clock expiry before forwarding any decision. If expired, it emits a signed `Approved=false` abort signal as `envkernel-controller`, annotates `Expired`, and fails closed. Because `Approval.status.decidedAt` has no trusted server-side writer, decisions made before expiry but forwarded after expiry are rejected.
- `approvalTTL`, `approvalExpiresAt`, `requestedBy`, and `previewDigest` are added to the case-insensitive reserved input keys in both `pathrun.go` and `pathrun-policy.yaml`.

### 3. Platform-channel HMAC-SHA256 signal authentication, DoS defense, and self-approval closure

- Every approval and abort signal carries an `hmac-sha256:<hex>` tag over canonical domain-separated payload v1 (`version`, `workflowID`, `pathRunID`, `approved`, `by`, `proposalDigest`, `previewDigest`, `expiresAt`).
- Keys (`ENVKERNEL_APPROVAL_HMAC_KEY`, required `>= 16 B`; optional `ENVKERNEL_APPROVAL_HMAC_PREV_KEY` for rotation) are created idempotently by `scripts/up.sh` into `Secret/envkernel-approval-hmac` before `deploy.yaml` is applied, and mounted via `secretKeyRef` **only** into `envkernel-controller` and `envkernel-worker` (zero `secrets` RBAC; worker remains tokenless; `envkernel-sre-worker`, `fake-model`, agents, and extension workers never receive them).
- `VerifyApprovalSignature` uses `subtle.ConstantTimeCompare` and **always returns `(result, nil)`** so invalid tags or missing keys never trigger Temporal retry amplification. Invalid signals are ignored in a loop up to `MaxInvalidSignals = 8` (then fail closed with `Denied/ApprovalSignalFlood`) so a single forged signal cannot kill a waiting approval. Invalid-signal audit entries record only fixed reason categories and counts, never attacker-controlled `By` or `Reason` text.
- `buildWorkflowInput` populates `Input.RequestedBy` from `envkernel.io/submitted-by` (fail-closed if missing). Admission CEL, controller forwarding, and post-MAC workflow checks all normalize identities (`trim` + `lowerAscii`/lowercase) and unconditionally reject `envkernel-controller` and `system:serviceaccount:envkernel-system:*` with `Approved=true` **even when the HMAC signature is valid**.
- `config/admission/approval-policy.yaml` protects optional `proposalPreview`/`previewDigest`/`expiresAt` with ternary immutability (`has(old) ? (has(new) && new == old) : !has(new)`) so legacy objects without these fields remain compatible.
- `cmd/envkernel-demo approve` is disabled (fail-closed) and points operators to `kubectl patch approval`.

## Rejected Alternatives

1. **Pure identity claim (`By` without MAC)**: Rejected. Any caller reaching Temporal gRPC could query `StatusQuery` for digests and deadline and forge `By`, leaving Admission CEL bypassable.
2. **Controller wall-clock TTL calculation**: Rejected. Computing `expiresAt` in the controller independently of `workflow.NewTimer` introduces clock-skew and recovery-delay drift windows.
3. **Granting HMAC key to `cmd/envkernel-demo`**: Rejected. Shipping a direct-to-Temporal CLI with signing authority would preserve an official bypass around Kubernetes `Approval` Admission CEL.

## Trust Level & Residual Honest Boundaries

- **HMAC is a platform-channel MAC, not a human signature**: It proves `envkernel-controller` forwarded a decision from Kubernetes, not that a human cryptographically signed it. Key compromise, controller/worker compromise, or absent Temporal mTLS/ACL (allowing a rogue worker on `envkernel-pathruns`) remains a residual risk.
- **Proposed-content preview is not a unified diff**: The kernel has no live before-state; truncation (`> 2 KiB` or `> 20` files) and best-effort regex redaction (not DLP) leave residual blind spots. Redacted snippets are persisted in etcd, backups, API audit logs, and Temporal query payloads for the first time.
- **Delegated/dual accounts**: Kubernetes `userInfo.username` cannot equate dual accounts or proxy submissions by Triggers/Bots.
- **Expiry-forward race**: Decisions made before `expiresAt` but forwarded after `expiresAt` fail closed because `decidedAt` is not server-stamped.
- **Replay compatibility**: Adding `NewTimer` and `VerifyApprovalSignature` breaks replay compatibility with pre-hardening in-flight `WaitingApproval` workflow histories.
