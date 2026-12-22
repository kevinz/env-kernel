# AGENTS.md — Collaboration Contract for `env-kernel`

This file holds only judgment rules that cannot be fully mechanized.
For locked architecture invariants, read [`ALIGNMENT.md`](ALIGNMENT.md) and [`docs/adr/`](docs/adr/) instead of expecting copies here.
Mechanized checks (domain words, import boundaries, static RBAC/token rules, CRD schema drift, self-approval Admission CEL, and `gofmt`/`go vet`/`go test -race`) live in `scripts/ci/*` and `.github/workflows/ci.yaml`.

## 1. Kernel Admission Test

Before adding any concept, type, or field to the kernel (`api/`, `internal/`, `pkg/`):

- Ask: **If we remove it, does an extension's security, ownership, or audit boundary collapse?**
- If **yes**, it may belong in the kernel — document the decision in `docs/adr/`.
- If **no**, it belongs outside the kernel in an extension (`examples/env-kernel-*`).
- Positive example: `ToolAdapter` passed this test because removing it forces execution routing into submitter-controlled `PathRun.spec.inputs`, collapsing the routing boundary.

## 2. Truthful Reporting & Measured Numbers

- Report **only measured values** from commands actually executed in the current session.
- Never extrapolate, round up into a pass, or claim an unrun check passed.
- Label anything not run in its target environment explicitly (for example, GitHub Actions workflows committed locally must be marked as not yet run on GitHub until verified after push).
- On failures or partial work, state the exact failing command and output rather than masking or rebuilding state to hide it.

## 3. Sync Honest Boundaries With Code Changes

- Every change that adds, removes, or hardens a capability must update the "Verified end-to-end / Not yet implemented" honest-boundary disclosures in [`README.md`](README.md) (English) and [`DEMO.md`](DEMO.md) (Chinese) in the **same** batch.
- Keep English and Chinese boundaries aligned in scope and precision — never overstate (e.g. distinguish strict-client rejection vs. non-strict pruning on CRD unknown fields).
- Record queue status updates in [`FIX-QUEUE.md`](FIX-QUEUE.md) without rewriting historical queue entries.

## 4. Plain Language & Terminology

- In user-facing prose, prefer **Executor** over bare "worker" (you may note "Temporal worker process" in parentheses when referring to the runtime process).
- Give a one-phrase plain explanation when introducing a kernel term for the first time (Project, Golden Path, PathRun, Gate, Approval, EvidenceBundle, ToolAdapter).
- Avoid internal shorthand, private machine names, or uncontextualized milestone jargon in public docs.

## 5. Failure Philosophy

- **Do not widen blast radius.** Stop or isolate rather than granting broader permissions, loosening policies, or skipping checks.
- **Bounded retries only.** Never implement unbounded loops or unbounded agent self-repair.
- **Route failures explicitly.** Verification failures go to deterministic compensation or human escalation — never swallow errors silently or disguise infrastructure/transport errors as proposal defects.

## 6. Mandatory Verification Gates

Before declaring a change complete, run:

- **Fast checks (no cluster needed):**
  - `gofmt -l api cmd internal pkg examples` (must be empty)
  - `go vet ./... && go test -race ./...` in repo root, `examples/env-kernel-dataset`, and `examples/env-kernel-gate-prometheus`
  - `./scripts/ci/check-domain-words.sh`
  - `./scripts/ci/check-import-boundary.sh`
  - `python3 scripts/ci/check-rbac-static.py`
  - `python3 scripts/ci/check-crd-schema.py`
  - `shellcheck scripts/*.sh scripts/ci/*.sh examples/*/run.sh` (if installed locally)
- **Full end-to-end gate (local cluster required):**
  - `make verify` (runs module `vet`/`test`, five-scene demo, `dataset` extension, and `gate-prometheus` two-act extension)

## 7. Workspace & Safety Boundaries

- Keep all changes and downloaded tools inside the repository (and `.tools/`); never touch unrelated user files, host kubeconfigs, or unrelated containers.
- Never commit secrets, real endpoints, or credentials; if something looks like a secret, report its path only, never its value.
- Do not push to remotes or modify git remotes unless explicitly requested.
