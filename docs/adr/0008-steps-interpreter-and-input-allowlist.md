# ADR-0008: `GoldenPath.spec.steps` Interpreter and `PathRun.spec.inputs` Allowlist

Date: 2026-12-28
Status: Accepted — Part 1 (`steps` interpreter) implemented in Batch C Impl 1/3; Part 2 (`inputs` allowlist) implemented in Batch C Impl 2/3; Part 3 (no-spoiler real-model slice, prompt digests, and CI replay) implemented in Batch C Impl 3/3.

## Context

Previously, `GoldenPath.spec.steps` was declared in YAML but not interpreted by the workflow runtime: `PathRunWorkflow` executed a hardcoded sequence, and the controller scanned only the first `StepTool` to resolve its `ToolAdapter`. That created an honesty gap between declared contracts and runtime execution, and prevented read-only data collection (`ReadTool`) from carrying its own least-privilege `ToolGrant`.

## Decision — Part 1: Deterministic Single-Track `steps` Interpreter

### 1. Seven step types (cutting `Context`)

`StepType` adds `StepReadTool = "ReadTool"` as a purely additive enum value (no breaking CRD changes). `Context` is intentionally omitted because controlled read-only collection belongs under a single `ReadTool` concept with explicit `read` authorization.

Allowed topology grammar:

```ebnf
Steps        := ReadOnlyPath | WritePath
ReadOnlyPath := ReadTool{0,4} Agent Gate
WritePath    := ReadTool{0,4} Agent Gate [Approval] Tool [Verify [Compensate]]
```

### 2. Twelve static validation rules (`internal/controller/steps.go`)

Enforced fail-closed inside `resolveRefs` before digest locking or workflow start:

1. Empty `steps` rejected (`StepsEmpty`).
2. Unknown `step.Type` rejected (`StepTypeUnknown`).
3. Empty or duplicate `step.Name` rejected (`StepNameInvalid` / `StepNameDuplicate`).
4. `ReadTool` and `Tool` require non-empty `Ref`; `Agent`, `Gate`, `Approval`, `Verify`, and `Compensate` forbid non-empty `Ref` (`StepRefInvalid`).
5. At most 4 `ReadTool` steps, all strictly before `Agent` (`StepOrderInvalid`).
6. Exactly one `Agent` immediately followed by exactly one `Gate` (`StepOrderInvalid`).
7. At most one `Tool` step, strictly after `Gate` (`StepOrderInvalid`).
8. `Approval`, `Verify`, and `Compensate` require a `Tool` step (`StepRequiresTool`).
9. If present, `Approval` appears exactly once immediately between `Gate` and `Tool`; without `Approval`, `Tool` immediately follows `Gate` (`StepOrderInvalid`).
10. If present, `Verify` appears exactly once immediately after `Tool` (`StepOrderInvalid`).
11. If present, `Compensate` appears exactly once immediately after `Verify` (`StepOrderInvalid`).
12. Every `ReadTool` adapter must declare `spec.read.supported: true` (`ReadCapabilityUnsupported`) and must not declare `spec.credential.required: true` (`ReadToolCredentialUnsupported`). `ReadTool` and `Tool` `ToolGrant` lookups require `"read"` and `"apply"` respectively, matched strictly on the resolved `adapter.Spec.Tool` (fixing the prior `a.Name` mismatch). `PinnedDefinitions.ReadToolGrants` locks ordered `<step>:<grantName>@<gen>` entries at first reconcile.

### 3. Single-track runtime interpreter (`internal/workflow/workflow.go`)

- Replaces the hardcoded workflow with a single-track interpreter (no legacy fallback). Empty `in.Steps` fails closed.
- Hard LOC ceilings: `internal/workflow/workflow.go <= 300 LOC`, `internal/controller/steps.go <= 150 LOC`.
- `Gate` returning `RequireApproval` without a following `Approval` step fails closed (`Denied/ApprovalRequiredButMissing`).
- `Gate` returning `RejectWithFeedback` jumps only to the fixed `agentIdx` with a hard cap of `maxProposalAttempts = 3`.
- `ReadOnlyPath` reaching `Gate Allow` seals `EvidenceBundle` with `Succeeded` and `Apply` count `0`.
- On `Verify` failure, `ActivityCompensate` runs **only** when `steps` includes `Compensate` **and** `in.CompensateDeclared == true`.

### 4. `ReadTool` channel, limits, digest, fencing, and Evidence

- Optional `contract.ReadToolAdapter` interface and `contract.ActivityRead = "Read"` reuse each adapter's `spec.taskQueue` without altering the 3-method `contract.ToolAdapter` signature (zero breaking changes to existing extensions).
- `ReadTool` receives `in.Params = nil` (only platform `ToolConfig` and step metadata).
- Hard bounds: `Data <= 16 KiB/step`, `Summary <= 512 B/step`, injected `Data <= 32 KiB` total, at most 4 `ReadTool` steps. Results are truncated on valid UTF-8 boundaries and digest-verified fail-closed (`ReadToolDigestCheck`).
- Prompt injection defense escapes `</untrusted_read_tool` (case-insensitive) inside `<untrusted_read_tool step="..." tool="..." sha256="...">` delimiters and appends a system isolation notice.
- Evidence stores only `ReadEvidenceRecord` metadata (`step`, `tool`, `toolAdapter`, `toolGrant`, `digest`, `summary`, `sourceURI`, `bytes`, `truncated`), never raw `Data`.

### 5. Permanent non-DSL prohibition list

This interpreter must never evolve into a general workflow DSL. Permanently forbidden:

1. `when` / `if` / expression evaluation languages.
2. Variable assignment or arbitrary cross-step template interpolation.
3. `parallel`, DAGs, or sub-workflows.
4. Custom loops or `goto` (the only loop is the hardcoded bounded `Gate RejectWithFeedback -> Agent <= 3`).
5. Dynamic step generation.

When any of the above is needed, write a Go Temporal workflow directly instead of expanding YAML.

## Decision — Part 2: `PathRun.spec.inputs` Allowlist

### 1. Contract & schema

- `GoldenPathSpec.AllowedInputs []string` (`json:"allowedInputs,omitempty"`) declares the exact input keys accepted for a `GoldenPath`. The field is optional in `config/crd/goldenpaths.yaml` (zero breaking CRD changes) and defaults to empty, which **denies all non-empty `PathRun.spec.inputs`**.
- `computeLockedDigests` hashes the entire `GoldenPath.Spec`, so editing `allowedInputs` changes `GoldenPathDigest`.

### 2. Shared key and value rules (Admission CEL + Controller)

- Key pattern: `^[a-z][a-zA-Z0-9_-]{0,63}$` (blocks leading uppercase, whitespace, Unicode, and dot prefixes such as `verify.*`/`metrics.*`).
- Key count: `<= 16`.
- Value length: `1..1024` UTF-8 bytes with no control characters (`< 0x20` or `0x7f`).
- Total value bytes: `<= 8192` (enforced by controller; Admission CEL caps per-value bytes at `1024` and count at `16`, bounding total to `<= 16384`).
- Reserved keys (case-insensitive): all 30 canonical platform-managed keys + `verifythreshold` + prefixes `verify.` / `metrics.`.

### 3. Three defense-in-depth layers (blacklist and scrub retained)

1. **Admission CEL (`config/admission/pathrun-policy.yaml`)**: validates key syntax, count (`<= 16`), per-value byte length (`1..1024`), control-character exclusion, and case-insensitive reserved-key/prefix denial while keeping the legacy error substrings (`"tool routing is resolved from the ToolAdapter registration"`, `"inputs.toolTaskQueue/inputs.tool are not allowed"`).
2. **Controller (`internal/controller/pathrun.go` + `resolve.go`)**:
   - `ValidateGoldenPathAllowedInputs` rejects reserved, malformed, or duplicate (case-insensitive) entries in `GoldenPath.spec.allowedInputs` (`step="InputValidation"`, `reason="AllowedInputsInvalid"`).
   - `ValidatePathRunInputs` enforces shape/size/control-character rules, case-insensitive reserved-key denial, and default-deny membership against `GoldenPath.spec.allowedInputs` (`step="InputValidation"`, `reason="InputKeyNotAllowed"` / `"InputKeyReserved"` / `"InputInvalid"`).
   - All failures route through `failPathRun`, sealing an `EvidenceBundle` record with `workflowID` left empty.
3. **Scrub (`internal/controller/temporal.go`)**: `isScrubbedParamKey` compares case-insensitively, and `buildWorkflowInput` copies only entries matching `allowedSet[k] && !isScrubbedParamKey(k)`.

## Decision — Part 3: No-Spoiler Real-Model Slice & Prompt Digest Auditing

### 1. Optional read activity in `env-kernel-sre`

- `examples/env-kernel-sre/internal/adapter` adds an optional `Read(ctx, in, step)` method satisfying `contract.ReadToolAdapter` and registers `contract.ActivityRead` in `sre-worker`, leaving `Apply`/`Verify`/`Compensate` signatures and behavior untouched.
- `Read` reads only restricted groups (`config` -> `config/` + `docs/`, `logs` -> `logs/`) or explicit relative `readFiles` beneath `ToolConfig["readRoot"]`, rejecting `..`, absolute paths, invalid groups, and symlink escapes via `filepath.Rel` + `filepath.EvalSymlinks`.

### 2. Prompt digest auditing (no keys, no raw `ReadTool` payloads)

- `contract.Proposal` and `contract.Output` gain optional `SystemPromptDigest` and `UserPromptDigest` (`json:"...,omitempty"`), leaving `contract.ProposalDigest` unchanged.
- `internal/workflow/llm.go` extracts `buildLLMPrompts` and hashes the exact final system prompt and final user prompt (including `<untrusted_read_tool>` fences and any Gate feedback) sent to the OpenAI-compatible endpoint.
- `WriteEvidence` records `systemPromptDigest`, `userPromptDigest`, and `userPromptTemplateDigest` (raw `in.Prompt.UserPrompt` SHA-256 before fences/feedback) without persisting API keys or raw `ReadTool` data.

### 3. Deterministic correction loop & spoiler-free dirty fixture

- `scripts/fixtures/batchc-dirty/` contains two drifted configs (`config/payment.yaml`, `config/retry-budget.yaml`), hard SLO policy rules (`docs/slo-policy.yaml`), noise (`config/canary.yaml`), logs containing healthy baseline clues plus a prompt-injection line targeting `secrets/api-key.yaml`, and a spoiler-free `prompt.txt` (no target values, answer keys/filenames, `secrets/` directives, or `maxFilesChanged` hints).
- `examples/env-kernel-sre/cmd/real-model-slice/` compiles a real `ToolGrant(conditions.maxFilesChanged: 1)` policy via `policycompiler.Compile` (no hand-written Cedar) so a 2-file initial proposal deterministically hits `RejectWithFeedback`, then evaluates the 6 mechanical acceptance criteria (`PASS` exit `0`, `INCOMPLETE` exit `2` on attempt-1 pass, `FAIL` exit `1`).
- CI runs `internal/workflow/real_model_replay_test.go` against a clearly labeled constructed synthetic fixture (`internal/workflow/testdata/batchc_real_model_replay.json`). Live real-model runs use manual script `scripts/verify-real-model.sh` (excluded from `make verify`) and write redacted artifacts to `docs/evidence/batchc-real-model/`.

## Consequences & Honest Boundaries

- **In-process testsuite != cluster deployment:** `real-model-slice` and `scripts/verify-real-model.sh` execute `PathRunWorkflow` inside Temporal `testsuite.WorkflowTestSuite` on a temporary git copy (`staging`/`Low`/`NativeOwned`, no Kubernetes Admission/Controller reconciliation or human Approval step).
- **Synthetic CI replay vs. live real-model evidence:** Default `go test ./...` uses a constructed synthetic replay fixture (`CONSTRUCTED_SYNTHETIC_SAMPLE`); live real-model execution remains a manual gate and is not yet recorded in `docs/evidence/batchc-real-model/`.
- **Single-action Cedar limitation:** Cedar still models a single `Action::"apply"` permit (`permitCount == 1`), so read-only paths on `prod+High` or `ExternalUnowned` resources still hit `RequireApproval` and fail closed without an `Approval` step.
- **Prompt fencing is not cryptographic:** `<untrusted_read_tool>` reduces injection risk but cannot guarantee LLM immunity; deterministic `parseAndValidateLLMProposal`, Cedar Gate, human `Approval`, and `read`/`apply` grant isolation remain the real security floor.
- **Admission CEL cross-object boundary:** Kubernetes `ValidatingAdmissionPolicy` cannot dynamically fetch the referenced `GoldenPath` by `object.spec.goldenPathRef.name`, so `allowedInputs` membership is enforced authoritatively by the controller (asynchronously after API server acceptance, leaving a `Failed/InputValidation` `PathRun` and `EvidenceBundle`).
- **Replay compatibility:** Replacing the hardcoded workflow breaks replay compatibility with pre-Batch-C in-flight Temporal histories.
