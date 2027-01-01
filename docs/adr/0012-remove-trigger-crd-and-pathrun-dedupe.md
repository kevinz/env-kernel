# ADR-0012: Remove `Trigger` CRD (9 to 8 Core Resources) and Enforce `PathRun.spec.dedupeKey` (B1-lite)

Date: 2027-01-01
Status: Accepted (partially supersedes [ADR-0003](0003-resource-model-and-delivery-boundary.md) and the nine-CRD count in [ADR-0005](0005-tooladapter-registration-digest-locking-reference-checks.md)).

## Context

Since M1, `Trigger` (`triggers.envkernel.io`) and `PathRun.spec.triggerRef` existed in `api/v1alpha1/types.go` and `config/crd/` as an unimplemented shell: zero reconciler watched `Trigger`, zero runtime code read `triggerRef`, zero `Trigger` manifests existed in the repository, and `envkernel-controller` carried unused `get/list/watch` RBAC on `triggers`. Meanwhile, `PathRun.spec.dedupeKey` was required by Admission CEL and `ValidatePathRunSpec` as a non-empty string, but the controller performed no deduplication against active runs.

Applying the Kernel Admission Test (`AGENTS.md` §1 — *"If we remove it, does an extension's security, ownership, or audit boundary collapse?"*):

1. **Security & separation-of-duties boundary (Confused Deputy collision)**: Admission CEL (`config/admission/pathrun-policy.yaml`) requires every `PathRun` `CREATE` to carry immutable `metadata.annotations["envkernel.io/submitted-by"] == request.userInfo.username`. The controller copies that identity into `Approval.spec.requestedBy`, and `config/admission/approval-policy.yaml` blocks self-approval via `decidedBy != requestedBy && request.userInfo.username != requestedBy`. If an in-kernel `Trigger` controller created `PathRun` objects on behalf of external events, `request.userInfo.username` would be `system:serviceaccount:envkernel-system:envkernel-controller` — turning the controller into a **Confused Deputy** and erasing the real caller's identity from `submitted-by` unless the controller were granted impersonation or the Admission rule were weakened (violating `AGENTS.md` §5: never widen blast radius).
2. **Ownership boundary**: Event-source systems (Alertmanager webhook adapters, CI jobs, Kubernetes `CronJob`s, or Project-scoped bots) already authenticate directly to the Kubernetes API under their own Project identity, pass Namespace RBAC (`pathruns: create`), satisfy `submitted-by == request.userInfo.username`, and need no kernel-hosted event source CRD.
3. **Audit boundary (`PathRun.spec.triggerRef` removal)**: Keeping `PathRun.spec.triggerRef` after removing `Trigger` would leave an unvalidated submitter-writable `ResourceRef` pointing to a deleted Kind. Caller provenance is already recorded authoritatively by `envkernel.io/submitted-by` (`Approval.spec.requestedBy`) and allowlisted `PathRun.spec.inputs` (such as `incidentID`).

## Decision

### 1. Remove `Trigger` and `PathRun.spec.triggerRef` (9 -> 8 CRDs)

- Delete `Trigger`, `TriggerList`, `TriggerSpec`, `TriggerStatus`, `config/crd/triggers.yaml`, scheme registration, DeepCopy methods, `triggers` from `ClusterRole/envkernel-controller`, and `PathRun.spec.triggerRef` (`api/v1alpha1/types.go` and `config/crd/pathruns.yaml`).
- Partially supersede [ADR-0003](0003-resource-model-and-delivery-boundary.md) and [ADR-0005](0005-tooladapter-registration-digest-locking-reference-checks.md): the kernel resource model is now **8 CRDs**:
  `AgentDefinition`, `GoldenPath`, `PathRun`, `ToolGrant`, `ToolAdapter`, `Approval`, `EvidenceBundle`, and `ResourceBinding`.
- Event-source initiation belongs to external callers (Alertmanager, CI, `CronJob`); the kernel enforces the `PathRun` entry, deduplication, Gate, Approval, execution, and Evidence contract.
- `scripts/ci/check-rbac-static.py` mechanically restricts `envkernel.io` RBAC rules across controller, agent, and approver manifests to those 8 resources.

### 2. Enforce `PathRun.spec.dedupeKey` in `PathRunReconciler` (B1-lite)

- **Scope**: Same Project (`Namespace`), active (non-terminal: `!status.phase.Terminal()`, covering uninitialized `""`, `Pending` including `spec.suspended=true`, `Running`, and `WaitingApproval`) `PathRun`s with identical `spec.dedupeKey`.
- **Checkpoint & self-exclusion**: Runs in `PathRunReconciler.Reconcile` after `ValidatePathRunSpec` (and after the 409 suspended-workflow `DescribeWorkflowExecution` probe), strictly before `resolveRefs`, digest locking, Temporal workflow start, or `Approval` creation. Guarded by `!isPathRunStarted(&run)` (`workflowID == ""` and phase not `Running`/`WaitingApproval`) and `isSamePathRun` (`UID` equality when present, `Namespace/Name` fallback for synthetic fixtures), so an already-started `PathRun` re-entering `Reconcile` is never killed by itself or by a newcomer.
- **Precedence & anti-double-kill**: Active siblings sharing `spec.dedupeKey` are ordered by a strict total order `(isPathRunStarted, CreationTimestamp, UID, Name)`:
  1. An already-started execution always precedes an unstarted newcomer (preventing informer cache lag from letting an older unstarted object launch a second workflow alongside a running one).
  2. Among unstarted runs, earlier `CreationTimestamp` wins.
  3. Equal `CreationTimestamp` (common under Kubernetes 1-second RFC3339 timestamp granularity) breaks ties deterministically on `UID` and then `Name`.
  Under a consistent list view, concurrent submissions with the same `dedupeKey` admit **exactly one** winner and fail the loser closed.
- **Fail-closed outcome**: The blocked newcomer transitions via `pathruns/status` to `status.phase = Failed`, `status.currentStep = DedupeCheck`, `Ready = False` with `Reason = DuplicateDedupeKey` and `Message` naming the conflicting active `PathRun`, records an `EvidenceBundle` condition, starts zero Temporal workflows (`workflowID` stays empty), creates zero `Approval` objects, and leaves the active winner untouched.
- **Terminal reruns & RBAC**: Terminal phases (`Succeeded`, `Failed`, `Cancelled`, `Superseded`) release `dedupeKey` so deterministic-key reruns succeed. The controller uses its existing `get/list/watch` on `pathruns` and writes only `pathruns/status` (zero write permission on the `pathruns` main resource).

## Considered Options

- **Keep `Trigger` as a dormant CRD shell**: Rejected; an unimplemented CRD widens API/RBAC surface and leaves claims further from verified code.
- **Implement an in-kernel `Trigger` reconciler, webhook server, or cron scheduler**: Rejected; collides with `submitted-by == request.userInfo.username` (Confused Deputy) and duplicates external event routers without strengthening any kernel security boundary.
- **Strong atomic locking via Kubernetes `Lease` resources or a mutating/validating webhook**: Rejected; adds controller write permissions on coordination resources or operational webhook complexity disproportionate to B1-lite's goal when per-run Temporal workflow execution (`pathrun-<uid>`) is already idempotent.

## Consequences & Honest Boundaries

- **Best-effort `list`-then-start race window**: `r.List` reads the controller-runtime informer cache before workflow start and is **not** an atomic compare-and-swap in etcd. Under informer cache lag or concurrent reconciles before status propagation, two same-key `PathRun`s submitted in a tight race can both start; B1-lite provides best-effort operational deduplication against duplicate alert/retry deliveries, **not** a strong single-flight guarantee.
- **Single-active `PathRun` per `target + GoldenPath` remains unimplemented**: B1-lite checks only `spec.dedupeKey` equality within a Namespace; two runs with different `dedupeKey` values targeting the same `ResourceBinding` and `GoldenPath` are not serialized.
- **Paused `Pending` runs hold their `dedupeKey`**: An unstarted `PathRun` with `spec.suspended=true` (`Pending/Suspended`) is non-terminal and blocks later same-key submissions fail-closed until it is resumed to a terminal phase, emergency-stopped, or deleted.
- **Low cost to revisit if needed**: Re-adding an event-trigger resource later is straightforward, provided a real integration demonstrates why an out-of-kernel caller cannot preserve caller identity and separation of duties.
