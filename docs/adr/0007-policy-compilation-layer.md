# Policy compilation layer (forbid-only tightening from ToolGrant.spec.conditions)

Status: accepted (2026-12-25). Builds on
[`0004-authz-policy-and-m1-boundary.md`](0004-authz-policy-and-m1-boundary.md),
[`0005-tooladapter-registration-digest-locking-reference-checks.md`](0005-tooladapter-registration-digest-locking-reference-checks.md),
and [`0006-credential-broker-contract-and-extension-point.md`](0006-credential-broker-contract-and-extension-point.md).
Implements the design finalized in [`docs/policy-compiler-design.md`](../policy-compiler-design.md).

## Context

Previously, data-plane policy tightening required editing the embedded
`internal/cedarpolicy/policy.cedar` source file and rebuilding the kernel
binaries. Teams could not tighten `environments`, `requireApproval`,
`maxFilesChanged`, `forbidPaths`, or `allowedPaths` declaratively per
`ToolGrant` without touching the platform baseline.

At the same time, three subtle gaps existed in the pre-compilation path:

1. **`forbid` short-circuit in `internal/cedarpolicy/policy.go`**: Step 1
   returned hard `Deny` immediately on any `forbid` hit, which would misclassify
   tightening `forbid` rules (`requireApproval`, `maxFilesChanged`) as hard
   `Deny` instead of `RequireApproval` or `RejectWithFeedback`.
2. **Risk sourced only from `GoldenPath.spec.risk`**: a low-risk `GoldenPath`
   could bypass a higher-risk Project namespace label, `ResourceBinding`, or
   `ToolAdapter`.
3. **Order-dependent multi-`ToolGrant` matching**: `resolveToolGrant` returned
   the lexicographically first matching grant, which creates hidden ambiguity
   once grants carry different `spec.conditions`.

### Kernel Admission Test

Removing declarative policy compilation forces either hand-edited `.cedar`
files (breaking tenant self-service tightening) or runtime policy lookups from
an Executor that intentionally holds no Kubernetes API token (collapsing the
tokenless-executor boundary). Compiling tightening conditions inside the
controller and pinning the compiled artifact into Temporal preserves both the
RBAC/tokenless boundaries and the immutable platform baseline.

## Decision

### 1. Declarations live in `ToolGrant.spec.conditions` (no 10th CRD)

The kernel remains at nine CRDs. An optional structured
`ToolGrantConditions` field (`environments`, `requireApproval`,
`maxFilesChanged` as `*int64`, `forbidPaths`, `allowedPaths`) is added to
`ToolGrant.spec`. Agents remain read-only on `toolgrants`, and OpenAPI v3
structural schemas (`config/crd/toolgrants.yaml`) validate field shapes.

### 2. Compile at first reconcile / digest lock, pass via `contract.Input`

During `PathRun` first reconcile (`resolveRefs` -> `lockDigests`), the
controller flattens:

- `effectiveEnvironment` (from `Namespace` label `envkernel.io/environment`,
  defaulting to `"prod"`).
- `effectiveRisk = max(Namespace.risk, ResourceBinding.risk, GoldenPath.risk, ToolAdapter.risk)`.
  Invalid non-empty risk values fail closed; `AgentDefinition.spec.maxRisk`
  (when set) and `ToolGrant.spec.maxRisk` must be `>= effectiveRisk`.
- Exact `principal` (`Agent::"<ns>/<sa>"`) and `resource`
  (`<ResourceKind>::"<name>"`) scope bindings.
- `ToolGrant.spec.conditions` tightening rules.

`PathRun.status.pinned` stores only lightweight digests and provenance
(`policyDigest`, `baselinePolicyDigest`, `toolGrantName`,
`toolGrantGeneration`). The full compiled Cedar text, baseline digest, and
`policySources` flow through `contract.Input` into Temporal history. The
tokenless Executor verifies `sha256(compiledPolicy) == lockedPolicyDigest`
(fail-closed) before storing/reusing the compiled `*cedarpolicy.Evaluator` in a
bounded LRU cache (`DefaultCacheCapacity = 256`).

### 3. Immutable baseline + forbid-only compilation (algebraic monotonicity)

The embedded `internal/cedarpolicy/policy.cedar` remains verbatim as Section 1
(incrementally extended so `forbid-secrets` also matches `context.path`).
`internal/policycompiler` appends ONLY `forbid` statements in Section 2 and
never emits `permit`. Post-compile AST verification re-parses the output with
`cedar-go` and asserts `permitCount == 1` and exact expected `forbidCount`.

Because Cedar enforces `forbid` over `permit`,
`Allow(Baseline U Compiled) <= Allow(Baseline)` holds algebraically even if a
bug existed in a generated condition.

### 4. Four locked POC decisions

1. **Baseline relaxation hard-rejected at compile time**: `maxFilesChanged > 10`,
   `requireApproval: false`, or `allowedPaths` targeting `secrets` fails closed
   with `step="PolicyCompile"`, `reason="PolicyRelaxationRejected"`, records an
   `EvidenceBundle` condition, and starts zero Temporal workflows.
2. **Approval-time `ToolGrant` liveness check**: before forwarding an
   `Approved` signal to Temporal (and in `mockDriver` before
   `WaitingApproval -> Succeeded`), the controller re-checks that the pinned
   `ToolGrant` still exists, matches scope/risk, and has not expired. If
   revoked or expired, it refuses to forward `Approved`, sends a best-effort
   `Approved: false` abort signal to Temporal, and fails the `PathRun` at
   `ApprovalGrantCheck/ToolGrantRevoked` with Evidence.
3. **Multi-`ToolGrant` ambiguity fail-closed**: `resolveToolGrant` collects all
   matching active grants; when more than one matches, it fails closed with
   `ToolGrantCheck/ToolGrantAmbiguous` (aligned with `ToolAdapterAmbiguous`).
4. **Baseline evolution**: POC keeps `policy.cedar` embedded and unchanged in
   structure, compiling only the tightening layer. Declarative compilation of
   the platform baseline itself is deferred to Phase 2.

### 5. Non-short-circuit counterfactual probes and per-path evaluation

`internal/cedarpolicy/policy.go`:

- Normalizes every path in `ChangedPaths` before evaluation; backslashes,
  control characters, absolute paths, and `..` segments fail closed as `Deny`.
- Evaluates every path individually via `context.path` so Cedar `like` stays
  the single rule engine (`forbid-secrets`, `forbidPaths`, `allowedPaths`).
- Removes the Step 1 `forbid` short-circuit so counterfactual probes in Steps 2
  and 3 complete. Tightening forbids (`requireApproval`, `maxFilesChanged`)
  accurately yield `RequireApproval` / `RejectWithFeedback`, while hard forbids
  continue matching every probe and still yield `Deny`.

### 6. Auditable, offline-reproducible Evidence

`WriteEvidence` seals `compiledPolicy`, `lockedPolicyDigest`,
`baselinePolicyDigest`, `policySources` (including `ToolGrant` UID, generation,
resourceVersion, and conditions snapshot), and `policyDecisions[]` (exact eval
request, decision, reasons, `matchedPolicies`, and `evalDurationMicros`).
`internal/workflow/policy_replay_test.go` proves offline digest verification
and deterministic Cedar replay with zero cluster access.

## Measured Performance (2026-12-25, Linux amd64, Go 1.27.5, Intel Core Ultra 7 265K)

Measured with `go test -bench=Benchmark -benchmem -count=3 ./internal/cedarpolicy/... ./internal/policycompiler/...`:

- **Hot-path cached evaluation (`BenchmarkEvaluateCompiled`)**:
  - `rules=1, paths=1`: Allow `1,491–1,529 ns/op`, RequireApproval `2,657–2,672 ns/op`, RejectWithFeedback `2,591–2,627 ns/op`, Deny `1,543–1,552 ns/op`.
  - `rules=50, paths=10`: Allow `34,514–34,718 ns/op`, RequireApproval `67,660–70,139 ns/op`, RejectWithFeedback `67,575–68,070 ns/op`, Deny `69,715–70,208 ns/op`.
  - `rules=200, paths=10`: Allow `105,714–106,069 ns/op`, RequireApproval `208,367–210,177 ns/op`, RejectWithFeedback `208,867–209,886 ns/op`, Deny `211,035–212,299 ns/op`.
- **Control-plane compile + AST verify (`BenchmarkCompilePolicy`)**:
  - `forbidPaths=0`: `51,773–55,676 ns/op`
  - `forbidPaths=1`: `58,291–58,467 ns/op`
  - `forbidPaths=20`: `155,053–155,749 ns/op`
  - `forbidPaths=64`: `407,211–409,790 ns/op`
- **Monotonicity property test**: `TestMonotonicityProperty1000` (`seed=20261225`, `trials=1000`, `0 relaxations`, `0.20s`).

## Honest Boundaries (Not in POC)

- No 10th CRD (`PolicyPackage`).
- No external Git `policyRef` fetching/hashing.
- No N-level organization hierarchy tree.
- No runtime Cedar `EntityMap` snapshots (flat scope bindings + context facts).
- No standalone `ToolGrant` pre-compile reconciler / `status.active` update.
- No hot-reload of in-flight `PathRun` policies (strict pinning; revocation is
  enforced at approval-signal forwarding via `ToolGrantRevoked`).
- Approver identity/RBAC remains in K8s RBAC + Admission CEL (not compiled into
  Cedar).
- No secondary Cedar re-evaluation on out-of-kernel extension executors.
