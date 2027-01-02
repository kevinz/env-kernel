# ADR-0013: Core2 hardening of the steps interpreter and conditions compiler

Date: 2027-01-02
Status: Accepted — implemented in two batches on branch `core-opt-2027-01-02`
(stacked on ADR-0012 Trigger removal, not yet pushed).

## Context

A grilling self-audit of the two core mechanisms — the `GoldenPath.spec.steps`
single-track interpreter (ADR-0008/0011) and the `ToolGrant.spec.conditions`
forbid-only Cedar compiler (ADR-0007) — produced 23 findings (13 evidenced
defects, 3 real gaps, 5 optimization candidates, 2 deliberate non-goals), each
backed by a reproducible in-process probe. The load-bearing defects were not
in the algebra (pure-forbid compilation plus AST permit locking does enforce
the four-state order `Allow > RequireApproval > RejectWithFeedback > Deny`
monotonically) but at the front ends and failure exits:

- `Proposal.Target` was not bound to `Proposal.Files`: the Gate evaluated
  `Files` while adapters write `Target`, so a desynchronized proposal could
  write `secrets/` under an `Allow`.
- `PathRunWorkflow` did not re-validate step topology, so tampered/replayed
  inputs could double-`Apply` or skip the Gate with a second `Agent` step.
- Path-pattern normalization was not isomorphic with runtime normalization
  (`config/./critical/` compiled but never matched), `targetsSecrets` could be
  bypassed with wildcards (`*`, `sec*`, `*/x`), and `Secrets/` (capital S)
  passed the Gate while the approval preview redacted it as sensitive.
- Activity failures returned bare workflow errors and skipped Evidence
  sealing; terminal step/reason were flattened to `GateDenied`/`Failed` in
  `PathRun.status`.
- A decorative `Compensate` step bound to an adapter with
  `compensate.supported: false` was silently accepted (including in the
  `payment-prod` and `dataset` samples).

## Decision

1. **Proposal binding.** Complete proposals must satisfy normalized
   `Target ∈ Files` at parse/mock time; `CedarEvaluate` evaluates the
   deduplicated `Target ∪ Files` union with `FilesChanged` counted on the
   union. Built-in adapters reject out-of-root, absolute, `..`, and `.git/`
   targets (including symlink escape) in `Apply`/`Verify`.
2. **Shared topology validation.** `pkg/contract.ValidateSteps` is the single
   grammar + identifier (`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`) validator called
   by both the controller and the workflow entry; `Agent` resets gate state,
   `Tool` is single-shot. Topology errors print the actual sequence and the
   expected grammar.
3. **Path front end.** `validatePathPattern` normalizes isomorphically with
   runtime `NormalizePath`; `targetsSecrets` rejects segment wildcards that
   can match a `secrets` segment; `touchesSecrets` is case-insensitive without
   changing `policy.cedar` (`BaselinePolicyDigest` unchanged).
   `forbidPaths`/`allowedPaths` are canonicalized (sorted, deduplicated) so
   equivalent conditions yield identical `PolicyDigest`. Write-grant
   `environments` mismatches fail pre-start (`GrantEnvironmentDenied`), like
   read grants. `mockDriver` evaluates the real mock proposal paths.
   Evaluation caps Cedar paths at 64 after a full traversal/secrets scan, so
   an oversized model `files` list cannot amplify counterfactual probes.
4. **Failure exits.** Activity errors seal Evidence with
   `TerminalStep`/`TerminalReason` (external cancellation excepted); tool
   failures are no longer mislabelled `CredentialBroker`. The controller
   projects the real terminal step/reason onto `PathRun.status`
   (`Ready=False` condition); only Gate-step denials keep the historical
   `GateDenied` label. Skipped `Approval`/`Compensate` steps leave audit
   records, and Evidence seals a summary projection of the resolved steps.
5. **Capability honesty.** `Verify`/`Compensate` steps require the adapter to
   declare the matching capability before workflow start
   (`VerifyCapabilityUnsupported` / `CompensateCapabilityUnsupported`);
   decorative `Compensate` steps were removed from the `payment-prod` and
   `dataset` samples. No-op duplicate applies (target already at proposal
   content, zero operation commits) verify successfully.
6. **Inputs reach the model.** Controller-allowlisted `PathRun` inputs are
   injected into the LLM prompt inside an `<untrusted_pathrun_inputs>` fence
   (sorted, close-tag escaped, reserved keys scrubbed); empty inputs leave
   prompts byte-identical. No template interpolation.
7. **Proof strength.** `TestMonotonicityProperty1000` now asserts the
   four-state rank invariant and progressive tightening, with wildcard,
   dot-segment, and case-variant samples in the random pools.

## Deliberate non-goals (unchanged)

No YAML branching/parallel/variables/loops (ADR-0008 prohibition list stands),
no ninth CRD, no parameter/SQL/time-window condition language, no
`maxContentBytes` field this round (single-proposal volume is bounded only by
the 1 MiB model-response cap), and `Proposal.Content` remains a single-target
payload (`Files` is the blast-radius/path-gate list). `*` in path patterns
matches across `/` recursively; exclude subtrees with `forbidPaths`.
`maxFilesChanged` keeps no CRD `maximum` so the policy-compiler demo can
still demonstrate compile-time `PolicyRelaxationRejected` for `50`.

## Consequences

- Equivalent `conditions` now produce identical digests (one-time digest
  change for previously unsorted/duplicated declarations).
- GoldenPaths whose step names/refs violate the identifier pattern, or that
  declare unsupported `Verify`/`Compensate` steps, now fail pre-start with
  Evidence instead of failing (or silently not compensating) mid-run.
- Replay compatibility: workflow code changed; in-flight histories from
  before this batch are not replay-compatible (same stance as ADR-0008/0011).
