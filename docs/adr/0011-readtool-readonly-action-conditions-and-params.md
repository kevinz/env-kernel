# ADR-0011: `ReadTool` Read-Only Action, Condition Handling, Allowlisted Params, and Demo Integration

Date: 2027-01-01
Status: Accepted (implements fixes for the `ReadTool` findings from the 2027-01-01 self-audit; builds on [ADR-0006](0006-credential-broker-contract-and-extension-point.md), [ADR-0007](0007-policy-compilation-layer.md), and [ADR-0008](0008-steps-interpreter-and-input-allowlist.md)).

## Context

After [ADR-0008](0008-steps-interpreter-and-input-allowlist.md) shipped the 7-step single-track interpreter, four concrete `ReadTool` defects remained:

1. **Read-only deadlock on `prod+High` and `SharedProvider`/`ExternalUnowned`**: Static rule 8 (`internal/controller/steps.go`) forbids declaring `Approval` without a `Tool` step, while Cedar modeled only a single `Action::"apply"` permit (`permitCount == 1`) and `policycompiler` emitted `approved == false` forbids for `SharedProvider`/`ExternalUnowned`. Any `ReadOnlyPath` (`ReadTool{0,4} Agent Gate`) on `prod+High` or those ownership forms hit `ApprovalRequiredButMissing`.
2. **Silent ignore of `ToolGrant.spec.conditions` on read grants**: `resolveRefs` checked subject/tool/target/maxRisk/expiresAt for read grants, but `policycompiler.Compile` received only write-tool `Adapter`/`Grant`.
3. **Allowlisted params stripped & read credentials blocked**: `PathRunWorkflow` unconditionally set `readIn.Params = nil` (even for keys validated against `GoldenPath.spec.allowedInputs`), and `validateReadToolAdapter` rejected `spec.credential.required: true` with `ReadToolCredentialUnsupported`.
4. **Zero usage in cluster demo manifests**: `config/samples/payment-prod.yaml` and `examples/env-kernel-sre/manifests/tooladapter.yaml` declared no `spec.read`, `readRoot`/`readGroup`, `allowedInputs`, `ReadTool` step, or read `ToolGrant`.

## Decision

### 1. Separate Cedar `Action::"propose"` from `Action::"apply"` with mutual exclusion

- Embedded `internal/cedarpolicy/policy.cedar` defines **two** baseline permits (`BaselinePermitCount = 2`):
  - `@id("permit-apply")` (`Action::"apply"`) — unchanged write-path rules (still requires human approval on `prod` with `High`/`Critical` risk).
  - `@id("permit-propose")` (`Action::"propose"`) — allows read-only proposals when `touchesSecrets == false && proposalComplete == true && filesChanged <= 10`.
- `@id("forbid-secrets")` covers `action in [Action::"apply", Action::"propose"]`, so secret-touching proposals are hard-denied on both paths.
- `internal/policycompiler` remains strictly **forbid-only** (`Allow(Baseline U Compiled) <= Allow(Baseline)` holds algebraically for both actions):
  - `compiled:scope` and `compiled:effective-risk` bind both actions.
  - Bidirectional mutual exclusion: `ReadOnly: true` emits `compiled:forbid-apply-on-readonly-path` (`action == Action::"apply"`); `ReadOnly: false` emits `compiled:forbid-propose-on-write-path` (`action == Action::"propose"`).
  - `SharedProvider` and `ExternalUnowned` `requireApproval` forbids and write `ToolGrant` conditions stay scoped to `Action::"apply"`.
  - Post-compile AST verification asserts exact `permitCount == 2`, exact permit `@id` set `{"permit-apply", "permit-propose"}`, and exact `forbidCount == 1 + expectedForbids`.
- Both `mockDriver` (`internal/controller/reconciler.go`) and `temporalDriver` (`internal/workflow/workflow.go` + `activities.go`) derive the evaluated action identically from whether the path contains a `Tool` step. `PathRunWorkflow` tracks `gateAllowedAction` and fails closed before `StepTypeTool` unless `gateAllowedAction == "apply"`.
- `PolicyDecisionRecord.Request.Action` records the true evaluated action (`"propose"` or `"apply"`) for offline Evidence replay.

### 2. Zero silent ignore for `ToolGrant.spec.conditions` on `ReadTool`

Validated and compiled in `policycompiler.Compile` (called by `resolveRefs` before workflow start, so rejections leave `Read=0`, `Apply=0`, empty `workflowID`, and an `EvidenceBundle` condition):

- `environments`: **enforced** — validated, checked immediately against `effectiveEnv` (`ReadGrantEnvironmentDenied` on mismatch), compiled into `read-grant:<name>:environments` (`action in [Action::"apply", Action::"propose"]`), and recorded in `PolicySources.ReadToolGrants`.
- `requireApproval`: `false` -> `PolicyRelaxationRejected`; `true` -> `ReadGrantConditionUnsupported` (`ReadTool` runs before `Gate`/`Approval`).
- `maxFilesChanged`: `> 10` -> `PolicyRelaxationRejected`; `<= 10` -> `ReadGrantConditionUnsupported` (`ReadTool` mutates 0 files).
- `forbidPaths`: `ReadGrantConditionUnsupported` (read scope lives in platform-managed `ToolAdapter.spec.config`).
- `allowedPaths`: targeting `secrets` -> `PolicyRelaxationRejected`; otherwise -> `ReadGrantConditionUnsupported`.
- Shared `read+apply` grants work cleanly when `conditions` is nil or contains only `environments`; write-only conditions on a grant matched for `ReadTool` fail closed with `ReadGrantConditionUnsupported`, instructing operators to split dedicated `read` and `apply` grants.

### 3. Allowlisted `Params` into `ReadTool` (three layers)

- `StepSpec.AllowedInputs` carries the controller-copied `GoldenPath.spec.allowedInputs` slice onto each `ReadTool` step.
- `PathRunWorkflow` passes `filterReadParams(in.Params, step.AllowedInputs)` (default-deny when empty, case-insensitive reserved-key scrubbing, `1..1024 B`, no ASCII control chars).
- `readRoot`, `readGroup`, and `readFiles` join `platformReservedInputKeys` (37 keys total) in both `internal/controller/pathrun.go` and `config/admission/pathrun-policy.yaml`.
- In `examples/env-kernel-sre/internal/adapter/read.go`, `in.Params` is **never** passed into filesystem paths; it is rendered only as bounded, sanitized, sorted query metadata (`--- query params ---` header in `Data` covered by `Digest`, compact `params=[...]` suffix in `Summary`, stripping control chars and `<`/`>`, capped at `<= 8` keys and `<= 128` bytes per value).

### 4. Keep `ReadToolCredentialUnsupported` fail-closed

The repo currently contains only the `CredentialBroker` contract and a demo-only `env-kernel-broker-fake` issuer (not deployed in-cluster; no Vault/SPIRE/STS integration). Enabling `spec.credential.required: true` on `ReadTool` without a real issuer would add unverified paper capability, so `ReadToolCredentialUnsupported` stays fail-closed.

### 5. Demo manifest integration (compatible with PVC `subPath` isolation)

- `ToolAdapter/git-config-rollback` in `config/samples/payment-prod.yaml` and `examples/env-kernel-sre/manifests/tooladapter.yaml` adds `spec.config.readRoot: "/data/payment-config"` (strictly inside `envkernel-sre-worker`'s `subPath: payment-config` mount), `spec.config.readGroup: "config"`, and `spec.read: {supported: true, activity: Read}`.
- Separate read grant `ToolGrant/git-config-rollback-payment-config-read` (`actions: ["read"]`, `conditions.environments: ["prod"]`) keeps `scripts/demo-policy-compiler.sh` Acts 1–4 isolated from `ReadGrantConditionUnsupported`.
- `GoldenPath/config-rollback` adds `allowedInputs: ["incidentID"]` and a leading `ReadTool` step (`read-config`).
- `GoldenPath/config-diagnose` provides a ready-to-run `prod+High` read-only path (`read-config -> propose -> gate`, `allowedInputs: ["incidentID"]`) applied by `scripts/up.sh` (without auto-submitting a `PathRun`).
- `scripts/up.sh` filters out `kind: PathRun` documents instead of hardcoding `NR<=5`; `scripts/demo-five-scenes.sh` passes `inputs: {incidentID: "INC-$name"}` and asserts `"readResults"` in `assert_evidence`.

## Consequences & Honest Boundaries

- **Escape hatch**: The 7-step interpreter stays strictly non-Turing-complete (no multi-round dynamic read loops, no `DryRun`, no multi-write-tool orchestration, no brokered `ReadTool` credentials). Workloads needing those capabilities should implement a governed **Go Temporal Workflow** directly against `pkg/contract` (reusing Cedar Gate, Approval, `CredentialBroker`, and Evidence sealing) rather than expanding YAML.
- **Direct Temporal call boundary**: `StepSpec.AllowedInputs` + `filterReadParams` prevents workflow-input oversharing, but is not a substitute for Temporal mTLS/ACL — a rogue caller with Temporal write access could forge both `Params` and `StepSpec.AllowedInputs`.
- **Replay compatibility**: Updating `policy.cedar` changes `BaselinePolicyDigest`; pre-change in-flight Temporal histories using the old baseline digest are not replay-compatible with the new baseline.
- **No core CRD changes**: All nine CRDs (`api/v1alpha1/types.go` and `config/crd/*.yaml`) remain unchanged.
