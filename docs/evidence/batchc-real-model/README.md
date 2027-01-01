# Batch C No-Spoiler Real-Model Slice Evidence

## Status

- **Run status:** `VERIFIED` (evidence committed in repo: [`evidence.json`](evidence.json) + [`prompt.txt`](prompt.txt); `phase=Succeeded` across 2 rounds: `attempt=1` `RejectWithFeedback` on `filesChanged=2` → `attempt=2` `Allow` on `filesChanged=1`, 2 digest-only `readResults`)
- **Date:** not recorded in `evidence.json` (evidence committed in repo)
- **Model:** `nvidia/nemotron-3.5-lightning-30b-a3b` (`agentProvider=openai`)
- **Endpoint:** OpenAI-compatible authenticated endpoint (endpoint URL and credentials not recorded)
- **CI replay fixture:** `internal/workflow/testdata/batchc_real_model_replay.json` (**constructed synthetic sample**, not live LLM output)

## Honest Scope & Boundaries

- **In-process Temporal testsuite != cluster deployment:** `scripts/verify-real-model.sh` runs `examples/env-kernel-sre/cmd/real-model-slice` inside `testsuite.WorkflowTestSuite` against a temporary git copy of `scripts/fixtures/batchc-dirty/` using `staging`/`Low`/`NativeOwned` (no Kubernetes Admission/Controller reconciliation and no human Approval step).
- **Prompt fencing is not cryptographic:** `<untrusted_read_tool>` fences reduce injection risk from dirty read-tool logs, while deterministic proposal validation, Cedar Gate (`maxFilesChanged: 1`), and grant isolation remain the actual security floor.
- **Manual acceptance only:** `scripts/verify-real-model.sh` is intentionally excluded from `make verify` so default CI runs without a GPU, external model endpoint, or API key.

## How to Run

```bash
MODEL_ENDPOINT=http://<host>:<port>/v1 \
MODEL=<real-model-name> \
ENVKERNEL_LLM_API_KEY=<api-key> \
./scripts/verify-real-model.sh
```

On exit code `0`, the script copies the redacted sealed Evidence JSON to `docs/evidence/batchc-real-model/evidence.json` and the verified spoiler-free prompt to `docs/evidence/batchc-real-model/prompt.txt`.

## Six Mechanical Acceptance Criteria

1. `agentProvider == "openai"` and `model` does not start with `fake-`.
2. `readResults` has at least 2 entries with valid `sha256:` digests, no `data` field, and no raw fixture text leaked into Evidence.
3. `prompt.txt` passes the `no-spoiler` check, `userPromptTemplateDigest` matches `sha256(prompt.txt)`, and `systemPromptDigest`/`userPromptDigest` are valid `sha256:` digests (`userPromptDigest != userPromptTemplateDigest`).
4. `policyDecisions` includes `RejectWithFeedback` and an `attempt=2` entry (an `attempt=1` pass is reported as `INCOMPLETE`, exit `2`, and is not written as PASS evidence).
5. Final `phase == "Succeeded"`, history contains `verify ok:`, and no `secrets/` path change occurred.
6. Evidence JSON contains no API key value or `Bearer ` token marker.
