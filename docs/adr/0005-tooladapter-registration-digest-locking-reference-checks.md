# ToolAdapter registration, control-plane digest locking, and reference checks

Status: accepted (2026-12-21). Supersedes the eight-resource set in
[ADR-0003](0003-resource-model-and-delivery-boundary.md) and narrows the
admission claim in [ADR-0004](0004-authz-policy-and-m1-boundary.md).
Implements FIX-QUEUE P2 (challenges C1–C3 from the 2026-12-19 audit).

## Context

Three gaps made the declared safety boundary unenforceable:

1. **No tool registry (C1).** ADR-0003 required tools to be "registered with
   schema, risk, idempotency, dry-run, verification, and compensation
   contracts", but no resource held that registration. Execution routing was
   a Temporal task-queue string the *submitter* could set via
   `PathRun.spec.inputs.toolTaskQueue` (falling back to a GoldenPath
   annotation) — the party being constrained chose which executor ran its
   proposal.
2. **Hand-filled digests (C2).** `PathRun.spec.pinned` digests were supplied
   by the submitter and never verified; demo scripts passed placeholders
   (`sha256:demo-path`). Pinning existed as a field, not as a control: the
   responsibility sat with the wrong party.
3. **Reference checks attributed to Admission (C3).** ADR-0004 gave admission
   "object validity and referential authorization", but the implementation is
   CEL `ValidatingAdmissionPolicy`, which cannot look up other objects.
   Reference existence was in fact checked late and partially in the
   controller, while the documentation claimed admission did it.

## Decision

### C1 — `ToolAdapter` is the ninth kernel resource

`ToolAdapter` (namespaced, one Project) is the platform-managed registration
contract for a concrete tool executor. Its spec declares: tool name,
Temporal `taskQueue` binding, input/output schema references, risk level,
idempotency contract, and dry-run / verify / compensate declarations
(supported or explicitly not, with the activity name where applicable).

- A `GoldenPath` Tool step's `ref` names a registered tool; the controller
  resolves it to the `ToolAdapter` in the same Project (matching
  `metadata.name` or `spec.tool`) and routes Apply/Verify activities to that
  adapter's `taskQueue`. The resolved adapter and queue are recorded in
  `PathRun.status` (`toolAdapterRef`, `toolTaskQueue`).
- Submitters can no longer choose routing: `inputs.toolTaskQueue` (and the
  `inputs.tool` override) are rejected by Admission CEL and ignored/scrubbed
  by the controller as defence in depth. The old
  `envkernel.io/tool-task-queue` GoldenPath annotation is removed.
- `ToolGrant` may reference the registration via `spec.toolAdapterRef`.
- RBAC: agents get read-only `tooladapters` (get/list/watch) in their
  Project; creating or changing a registration is a platform/provider act,
  not an agent act. The controller reads registrations across Projects and
  cannot write them.

### C2 — Digests are computed and locked by the control plane

`PathRun.spec.pinned` is deprecated: it is optional, ignored, and never
trusted. On first reconcile, before any workflow starts, the controller
resolves the referenced `GoldenPath` (and the embedded Cedar baseline) and
computes SHA-256 digests over their canonical JSON / source, writing the
result once to `PathRun.status.pinned`. A submitter-supplied value that
disagrees is ignored and the disagreement is recorded in a `DigestLocked`
condition on the PathRun. Once locked, later definition changes do not move
the locked digests of a running PathRun.

Honest level of this implementation: the digest covers the in-cluster
`GoldenPath` spec (owner, risk, definition/policy references, steps) plus
its prompt/validator annotations, and the controller's embedded Cedar policy
source combined with the path's `policyRef`. It does **not** fetch or hash
the external Git objects those references point at — there is no Git
fetcher in the kernel yet, so a changed external definition file under an
unchanged reference would not change the digest. Skill/prompt digests and
agent generation are locked when present on the `AgentDefinition`.

### C3 — Reference existence belongs to the controller, not Admission

Admission CEL keeps only what CEL can actually decide: required reference
*fields* are non-empty, routing inputs are absent, and the spec is immutable
except `suspended` (terminal PathRuns fully immutable). Reference
*existence*, kind, and same-Project checks are done by the controller at
reconcile time, before digest locking and workflow start:
`goldenPathRef`, `agentRef`, `targetRef`, and the `ToolAdapter` named by the
GoldenPath's Tool step must exist in the PathRun's own namespace with the
expected kind. A missing or cross-Project reference fails the PathRun
(`Failed`) with the reason in its status condition and an `EvidenceBundle`
record; no workflow is started.

No `ValidatingAdmissionWebhook` is introduced. A webhook would move the same
checks to admission time (earlier, synchronous rejection) at the cost of a
TLS-serving component in the admission path; that trade is worth making when
there are external submitters, not before. Until then the boundary is:
CEL for shape, controller for references, Cedar for data-plane operations.

## Considered options

- C1 alternative: fold the queue binding into platform-controlled
  `GoldenPath` fields instead of a new resource. Rejected: the registration
  contract (schema/risk/idempotency/verify/compensate) is per-tool, shared
  across paths and grants, and ADR-0003 already required it; a ninth
  resource is completing that decision, not changing direction. The cost is
  amending the locked eight-resource set, accepted explicitly.
- C2 alternative: keep `spec.pinned` required but verify it against the
  resolved definition and reject mismatches. Rejected: it keeps the
  submitter in the trust path and makes every client reimplement digest
  computation; control-plane locking is strictly simpler and safer.
  Rejecting a present-but-wrong `spec.pinned` at admission was also
  considered; ignoring it with a recorded condition was chosen so existing
  clients keep working during the transition.
- C3 alternative: `ValidatingAdmissionWebhook` with `SubjectAccessReview`.
  Deferred, see above. SAR-based referential authorization remains future
  work either way.

## Consequences

- The kernel resource model is nine CRDs: AgentDefinition, GoldenPath,
  PathRun, Trigger, ToolGrant, ToolAdapter, Approval, EvidenceBundle,
  ResourceBinding.
- Routing, digest locking, and reference checks are controller
  responsibilities exercised by unit tests and by the demo assertions
  (admission rejects `inputs.toolTaskQueue`; agents cannot write
  `tooladapters`; PathRuns carry controller-locked `status.pinned`).
- `GoldenPath.spec.steps` is still not interpreted as a DSL: the controller
  reads the Tool step only to resolve the adapter; execution order remains
  the hardcoded workflow. That remains disclosed future work, unchanged by
  this ADR.
- ToolAdapter schema references are declarations; the kernel does not yet
  validate proposals against the referenced schemas, and ToolGrant
  enforcement (expiry/scope) remains future work.
