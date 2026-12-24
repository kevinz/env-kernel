# ToolGrant Enforcement Design (2026-12-24)

Status: approved batch design (Ben: keep AGY working; no GitHub publish yet).

## Problem
`ToolGrant` is a CRD shell: declared in samples, never checked. README honest
boundary lists it first. An agent whose GoldenPath has a Tool step runs the
tool with no grant check — declaration without enforcement.

## Decision
Enforce in the controller, in `resolveRefs`, after the ToolAdapter is
resolved and before digest locking / workflow start. This is the same
fail-closed point as reference checks (ADR-0005 C3): no grant, no workflow,
PathRun Failed with a named reason. Enforcement is NOT in the agent, NOT in
the Tool Adapter activity (adapter is extension code; kernel must not trust
it to check its own authorization), and NOT admission CEL (cannot list
objects).

## Match rules (all must hold for at least one ToolGrant in the PathRun namespace)
1. `spec.subjectRef.name == run.spec.agentRef.name` (kind, if set, AgentDefinition)
2. `spec.tool == resolved Tool step ref`
3. `spec.toolAdapterRef`, if set, names the resolved ToolAdapter
4. `spec.targetRef.name == run.spec.targetRef.name` (the ResourceBinding)
5. `spec.actions` contains `apply`
6. `spec.maxRisk` >= GoldenPath `spec.risk` (Low<Medium<High<Critical)
7. `spec.expiresAt`, if set, parses RFC3339 and is in the future;
   unparseable = invalid grant (fail closed, never silently ignore)

No matching grant -> refLookupError step `ToolGrantCheck`, reason
`ToolGrantMissing` / `ToolGrantExpired` / `ToolGrantScopeMismatch`
(distinguish: none exist for subject+tool / exists but expired / exists but
scope/risk/action mismatch).

## Evidence
Matched grant name flows controller -> `contract.Input.ToolGrant` ->
sealed evidence Output. Denied runs record the reason in PathRun status
conditions via existing refLookupError path.

## Invariants preserved
- Agent never receives secrets: unchanged, grant carries no credential.
- Platform baseline only tightens: grant can only deny; Cedar gate and
  approval flow unchanged and still apply after grant check.
- Digest locking unchanged; grant check precedes it, nothing submitter-
  controlled enters the match (all fields from registered resources).
- No Tool step -> no grant required (read-only/agent-only paths unaffected).

## Tests (must enter `go test ./...`, hence make verify fast stage)
- no grant -> denied ToolGrantMissing
- expired grant -> denied ToolGrantExpired
- scope mismatch (wrong target / missing apply / maxRisk too low) -> denied
- valid grant -> resolves, grant name recorded
Existing samples (payment-prod, dataset, gate-prometheus) already declare
matching grants, so five-scene demo must not regress.

## Out of scope
Credential Broker (next batch, needs Ben decision), GoldenPath steps
interpreter (deferred), Trigger enforcement, grant status.active reconciler.
