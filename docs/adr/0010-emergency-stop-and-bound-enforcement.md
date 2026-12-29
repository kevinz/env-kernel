# ADR-0010: In-Flight Emergency Stop and `ResourceBinding.status.bound` Enforcement

Date: 2026-12-29
Status: Accepted (implemented; cluster `make verify` 11/11 PASS on Docker-enabled acceptance host, 2026-12-29)

## Context

Two security and honesty gaps remained open after ADR-0007, ADR-0008, and ADR-0009:

1. **No authenticated in-flight emergency stop (Option A gap)**: In Batch A/B, `PathRun.spec.suspended` was restricted strictly to pre-start `Pending` runs ("Option A") because an earlier `Temporal.CancelWorkflow` draft skipped `seal()` and post-`Apply` `Compensate`. However, operators lacked any supported control-plane kill switch once a `PathRun` entered `Running` (e.g., hung `ReadTool`/`AgentProposal`) or `WaitingApproval`.
2. **`ResourceBinding.status.bound` unenforced**: Although `ResourceBinding` declared `status.bound` (and `examples/env-kernel-service-binding` dynamically projected `SharedProvider` binding liveness into `status.bound`), `resolveRefs` and `WaitingApproval` never checked `status.bound == true`, allowing unbound or revoked targets to start or proceed to `Apply`.

Hard constraints: keep the nine core CRDs unchanged (`PathRunSpec` adds zero fields), keep `internal/workflow/workflow.go <= 300 LOC` and `internal/controller/steps.go <= 150 LOC`, and make **zero** changes to frozen `examples/env-kernel-service-binding/**` or extension Go modules.

## Decisions

### 1. Two-phase `PathRun.spec.suspended` overturning Option A (zero `PathRunSpec` changes)

- **Phase A — Pre-start reversible pause**: While a `PathRun` has not started (`status.workflowID == ""` and `status.phase` empty or `Pending`), `spec.suspended` remains a reversible toggle (`false <-> true` at `Pending/Suspended`).
- **Phase B — In-flight irrevocable emergency stop**: Once execution has started (`status.workflowID != ""` or `status.phase in {Running, WaitingApproval}`), `spec.suspended` can transition **only** `false -> true` (unsetting `true -> false` is rejected by Admission CEL; operators must submit a new `PathRun` with `supersedes`).
- **Authenticated operator & bounded reason via immutable annotations**:
  - Admission CEL (`config/admission/pathrun-policy.yaml`) **forbids** `envkernel.io/suspend-requested-by` and `envkernel.io/suspend-reason` on `CREATE` and whenever unstarted or `spec.suspended != true`, closing the pre-plant lockout attack where a submitter could pre-set `suspend-requested-by` at `CREATE` to block future approver emergency stops.
  - On the started `false -> true` `UPDATE`, CEL requires `envkernel.io/suspend-requested-by == request.userInfo.username` (trimmed non-empty, rejecting `envkernel-controller` and `system:serviceaccount:envkernel-system:*`), requires `envkernel.io/suspend-reason` (`1..256` UTF-8 bytes, trimmed non-empty, no control characters `[\x00-\x1f\x7f]`), freezes both annotations permanently once written (including on terminal runs), and locks `metadata.finalizers` and `metadata.ownerReferences` on `UPDATE`.
  - Human self-stop (`suspend-requested-by == submitted-by`) is intentionally permitted across all three layers because emergency stop converges toward `Apply=0` rather than escalating privilege.
- **RBAC boundary**: The three non-frozen `Role/envkernel-approver` manifests (`payment-prod`, `analytics-prod`, `payment-metrics-prod`) grant `patch` on `pathruns` (separated from read-only `evidencebundles`). `Role/envkernel-agent` is explicitly denied `patch`/`update`/`delete` on `pathruns` (enforced by `scripts/ci/check-rbac-static.py` and `scripts/up.sh`) so a compromised agent cannot DoS sibling remediation runs.

### 2. Domain-separated `stop-v1` HMAC signal, verify-before-cancel DoS defense, and honest projection

- **Domain separation (`stop-v1`)**: `pkg/contract/stop.go` defines `EmergencyStopSignal = "emergency_stop"` and canonical HMAC-SHA256 payload `Version: "stop-v1"` binding `(version, workflowID, pathRunID, requestedBy, reason)`. It reuses `Secret/envkernel-approval-hmac` (`ENVKERNEL_APPROVAL_HMAC_KEY` + `PREV_KEY` rotation + `subtle.ConstantTimeCompare`) while strictly preventing cross-channel MAC replay between `ApprovalSignal` (`"v1"`) and `EmergencyStopSignal` (`"stop-v1"`).
- **Verify-before-cancel DoS defense (`internal/workflow/stop.go`)**:
  - `VerifyEmergencyStopSignature` always returns `(VerifySignatureResult, nil)` so invalid tags never trigger Temporal retry amplification.
  - When racing `EmergencyStopSignal` against in-flight `ReadTool`, `AgentProposal`, `CedarEvaluate`, or `Verify` futures via `workflow.NewSelector`, the workflow **keeps the activity future running while verifying the MAC**. Forged signals (`<= MaxInvalidSignals = 8`) are logged with fixed reason categories only (never echoing attacker `RequestedBy`/`Reason`) without interrupting in-flight LLM/tool work; `> 8` pre-`Apply` forged signals fail closed (`Denied/EmergencyStopSignalFlood`, `Apply=0`), while post-`Apply` invalid floods are ignored so unauthenticated callers can never force a `Compensate` revert.
  - Only after MAC verification and non-controller identity checks succeed does the workflow cancel the child activity context, abandon the pre-`Apply` future, cancel the Approval TTL timer, and seal `EvidenceBundle` JSON (`phase: "Cancelled"`, `emergencyStop` record).
- **Race closure & post-`Apply` honesty**:
  - **Stop vs. Approval**: The controller skips `syncApprovalSignal` whenever `spec.suspended == true`, and the workflow drains `EmergencyStopSignal` ahead of `ApprovalSignal` before `Select`, after `VerifyApprovalSignature`, and immediately before `ActivityApply`, guaranteeing `Apply=0` whenever stop arrives prior to `Apply` dispatch.
  - **`409` zombie workflow probe**: When `spec.suspended == true`, `status.workflowID == ""`, and `status.pinned != nil`, the controller probes `DescribeWorkflowExecution("pathrun-" + uid)` before classifying the run as `Pending/Suspended`, recovering and stopping any workflow whose `Status().Update` lost a `409 Conflict` race.
  - **Status-based idempotency**: Because `ClusterRole/envkernel-controller` has no write permission on `pathruns` main resources, signal-forwarding idempotency is recorded in `PathRun.status.conditions["EmergencyStopSignalSent"]`.
  - **In-flight `Apply` and `EmergencyStopLate`**: An already-dispatched `ActivityApply` is never abandoned mid-flight. If `Apply` succeeds (or stop arrives during `Verify`), Evidence records `applyDispatched=true, applied=true` and runs `ActivityCompensate` when both `steps` and `ToolAdapter.spec.compensate.supported` declare it (`EmergencyStoppedCompensated` / `EmergencyStopCompensateFailed` / `EmergencyStoppedAfterApply`). If the Temporal workflow already completed (`Succeeded`/`Denied`/`Failed`) before the stop signal took effect, `projectTerminalState` preserves the true terminal outcome and attaches `EmergencyStopLate` (`Reason: WorkflowAlreadyCompleted`) rather than falsely reporting `Cancelled`.

### 3. `ResourceBinding.status.bound` + conditional `status.observedGeneration` enforcement

- **Three-form enforcement + `NativeOwned` exemption**: `resolveRefs` (pre-start) and `WaitingApproval` (both proactively while `Approval` is `Pending` and synchronously before forwarding `Approved`, across `temporalDriver` and `mockDriver`) require `ResourceBinding.status.bound == true` for `Bound`, `SharedProvider`, and `ExternalUnowned` forms (`ResourceBindingNotBound` pre-start with `workflowID=""`; `ResourceBindingUnbound` mid-approval sending a controller-signed `Approved=false` abort signal and annotating `"Unbound"`). `NativeOwned` represents Project-internal resources with no external binder handshake and is exempt from `status.bound` (submitters cannot write `ResourceBinding.spec.form`).
- **Conditional `status.observedGeneration` freshness**: `api/v1alpha1.ResourceBindingStatus` adds optional `ObservedGeneration int64` (synced to `config/crd/resourcebindings.yaml`). Whenever `status.observedGeneration > 0` and `metadata.generation > 0`, mismatches fail closed with `ResourceBindingStale`. Because frozen `examples/env-kernel-service-binding` does not write `status.observedGeneration` (`0`), `observedGeneration == 0` is accepted for backward compatibility.
- **Read-only kernel & anti-self-binding guards**: The kernel never writes `ResourceBinding.status`. `scripts/ci/check-rbac-static.py` and `scripts/up.sh` mechanically verify that `envkernel-controller`, `envkernel-agent`, and `envkernel-approver` hold zero write permissions on `resourcebindings` and `resourcebindings/status`.

## Rejected Alternatives

1. **Adding `PathRunSpec.emergencyStop` struct**: Rejected. Introduces dual-toggle ambiguity alongside `spec.suspended` and expands core CRD schema unnecessarily when Admission-verified annotations (`suspend-requested-by`, `suspend-reason`) already match `submitted-by`.
2. **Reusing `Temporal.CancelWorkflow` or `ApprovalSignal`**: Rejected. `CancelWorkflow` can bypass `seal()`/`Compensate`; `ApprovalSignal` binds `previewDigest`/`expiresAt` absent on non-approval steps and breaks cryptographic domain separation.
3. **Unconditional `observedGeneration == generation` or `2s` polling unbind kills during `Running`**: Rejected. Unconditional `observedGeneration` breaks frozen `service-binding` (`observedGeneration == 0`); `2s` polling cannot Deterministically catch `< 50 ms` non-approval runs and could erroneously revert already-applied changes during `Verify`.

## Residual Honest Boundaries

- **Post-`Apply` emergency stop**: Once `ActivityApply` is dispatched in flight (or completed prior to `Verify`), `Apply=0` cannot be guaranteed; automatic rollback runs only when declared in `steps` and `ToolAdapter.spec.compensate.supported=true` (`gate-prometheus` only; `sre` and `dataset` declare `false`). Late stops after workflow completion preserve true terminal state with `EmergencyStopLate`.
- **Cooperative activity exit**: Abandoning pre-`Apply` futures halts workflow progression immediately, while underlying HTTP/tool processes exit cooperatively on context cancellation/timeout.
- **RBAC & frozen extension manifest**: `envkernel-agent` cannot self-stop (preventing cross-run DoS); frozen `examples/env-kernel-service-binding` keeps its original `envkernel-approver` Role (platform admin performs emergency stop there).
- **Simulated demo binders & non-approval window**: Only `service-binding` runs a live binder controller (without `observedGeneration`); built-in `Bound` demo scripts patch `/status` via platform identity to simulate an external binder (not live cloud/CMDB ownership verification). Non-approval paths have a brief post-start-to-`Apply` window where the tokenless Executor does not re-query Kubernetes.
- **Replay compatibility**: Wiring `EmergencyStopSignal` and `VerifyEmergencyStopSignature` breaks replay compatibility with pre-ADR-0010 in-flight Temporal histories.
