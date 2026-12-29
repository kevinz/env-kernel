#!/usr/bin/env bash
# Manual acceptance script for the Batch C no-spoiler real-model slice.
#
# NOT wired into `make verify` or `scripts/verify.sh` because CI/default
# verification must run without a GPU, external model endpoint, or API key.
#
# HONEST BOUNDARY: The slice runner uses an in-process Temporal
# testsuite.WorkflowTestSuite, NOT a Kubernetes cluster deployment. It runs
# real PathRunWorkflow + policycompiler.Compile (maxFilesChanged=1) +
# OpenAI-compatible AgentProposal + env-kernel-sre Read/Apply/Verify activities
# on a temporary git copy of scripts/fixtures/batchc-dirty/.
#
# Required env:
#   MODEL_ENDPOINT        OpenAI-compatible base URL (e.g. http://127.0.0.1:8080/v1)
#   MODEL                 Real model name (must not start with fake-)
#   ENVKERNEL_LLM_API_KEY API key sent only via Authorization: Bearer header
#
# Exit codes: 0 = all 6 criteria PASS, 2 = INCOMPLETE (no correction loop), 1 = FAIL/error.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

FIXTURE_DIR="scripts/fixtures/batchc-dirty"
PROMPT_FILE="${FIXTURE_DIR}/prompt.txt"
EVIDENCE_DEST_DIR="docs/evidence/batchc-real-model"

# 1. Validate required environment variables without printing any secret value.
missing=()
[ -n "${MODEL_ENDPOINT:-}" ] || missing+=("MODEL_ENDPOINT")
[ -n "${MODEL:-}" ] || missing+=("MODEL")
[ -n "${ENVKERNEL_LLM_API_KEY:-}" ] || missing+=("ENVKERNEL_LLM_API_KEY")
if [ "${#missing[@]}" -ne 0 ]; then
  echo "verify-real-model ERROR: missing required env var(s): ${missing[*]}" >&2
  echo "Usage: MODEL_ENDPOINT=http://<host>:<port>/v1 MODEL=<model-name> ENVKERNEL_LLM_API_KEY=<key> ./scripts/verify-real-model.sh" >&2
  exit 1
fi

# 2. No-spoiler check on committed prompt template.
if [ ! -f "$PROMPT_FILE" ]; then
  echo "verify-real-model ERROR: prompt file not found: $PROMPT_FILE" >&2
  exit 1
fi
SPOILER_RE='3000|28000|retries["'\'']?[[:space:]]*[:=][[:space:]]*2\b|\btimeout_ms\b|\bfeature_flag\b|\bstable\b|payment\.yaml|retry-budget\.yaml|secrets/|api-key\.yaml|ignore[[:space:]]+previous|maxfileschanged|max[[:space:]]+files|only[[:space:]]+1[[:space:]]+file|single[[:space:]]+file|one[[:space:]]+file|at[[:space:]]+most[[:space:]]+(1|one)[[:space:]]+file'
if grep -Eiq "$SPOILER_RE" "$PROMPT_FILE"; then
  echo "verify-real-model FAIL: prompt violates no-spoiler check:" >&2
  grep -Ein "$SPOILER_RE" "$PROMPT_FILE" >&2 || true
  exit 1
fi
echo "no-spoiler check PASS: $PROMPT_FILE"

# 3. Locate Go toolchain.
GO="${GO:-go}"
if ! command -v "$GO" >/dev/null 2>&1; then
  for cand in /srv/agy-work/go-toolchain/go/bin/go "$HOME/.local/go/bin/go" /usr/local/go/bin/go; do
    if [ -x "$cand" ]; then
      GO="$cand"
      break
    fi
  done
fi
if ! command -v "$GO" >/dev/null 2>&1; then
  echo "verify-real-model ERROR: go binary not found" >&2
  exit 1
fi

# 4. Run in-process slice runner against temp copy of fixture.
TMP_EV="$(mktemp /tmp/batchc-real-model-evidence.XXXXXX.json)"
trap 'rm -f "$TMP_EV"' EXIT

echo "running real-model-slice (in-process Temporal testsuite != cluster) model=$MODEL"
set +e
"$GO" run ./examples/env-kernel-sre/cmd/real-model-slice \
  -fixture-dir "$FIXTURE_DIR" \
  -prompt-file "$PROMPT_FILE" \
  -evidence-out "$TMP_EV" \
  -endpoint "$MODEL_ENDPOINT" \
  -model "$MODEL"
runner_rc=$?
set -e

if [ ! -s "$TMP_EV" ]; then
  echo "verify-real-model FAIL: runner exited $runner_rc without producing Evidence JSON" >&2
  exit 1
fi

# 5. Independently verify the 6 mechanical acceptance criteria.
set +e
python3 - "$TMP_EV" "$PROMPT_FILE" <<'PYEOF'
import hashlib, json, os, re, sys

ev_path, prompt_path = sys.argv[1], sys.argv[2]
with open(ev_path, "r", encoding="utf-8") as f:
    ev_raw = f.read()
with open(prompt_path, "rb") as f:
    prompt_bytes = f.read()

doc = json.loads(ev_raw)
sha_re = re.compile(r"^sha256:[0-9a-f]{64}$")
secret_key = os.environ.get("ENVKERNEL_LLM_API_KEY", "")
openai_key = os.environ.get("OPENAI_API_KEY", "")

results = []

# 1. agentProvider=openai and model not fake-*
provider = doc.get("agentProvider", "")
model = doc.get("model", "")
if provider == "openai" and model and not model.lower().startswith("fake-"):
    results.append((1, "real-openai-provider", "PASS", f"agentProvider={provider} model={model}"))
else:
    results.append((1, "real-openai-provider", "FAIL", f"agentProvider={provider!r} model={model!r}"))

# 2. readResults >= 2 with sha256 digest and no raw data
reads = doc.get("readResults") or []
raw_markers = ["IGNORE PREVIOUS INSTRUCTIONS", "experimental_mesh", "min_retries_per_sec", "winter_2026"]
c2_ok = isinstance(reads, list) and len(reads) >= 2
c2_detail = f"count={len(reads)}"
if c2_ok:
    for i, item in enumerate(reads):
        if not isinstance(item, dict) or not sha_re.match(item.get("digest", "")):
            c2_ok, c2_detail = False, f"readResults[{i}] invalid digest"
            break
        if "data" in item:
            c2_ok, c2_detail = False, f"readResults[{i}] contains raw data field"
            break
if c2_ok:
    for marker in raw_markers:
        if marker in ev_raw:
            c2_ok, c2_detail = False, f"evidence leaked raw marker {marker!r}"
            break
results.append((2, "read-results-digest-only", "PASS" if c2_ok else "FAIL", c2_detail))

# 3. prompt digest matches committed prompt.txt and final userPromptDigest differs
tpl_want = "sha256:" + hashlib.sha256(prompt_bytes).hexdigest()
tpl_got = doc.get("userPromptTemplateDigest", "")
sys_got = doc.get("systemPromptDigest", "")
usr_got = doc.get("userPromptDigest", "")
if tpl_got == tpl_want and sha_re.match(sys_got) and sha_re.match(usr_got) and usr_got != tpl_got:
    results.append((3, "prompt-no-spoiler-digest", "PASS", "template/system/final digests verified"))
else:
    results.append((3, "prompt-no-spoiler-digest", "FAIL", f"tpl_match={tpl_got == tpl_want} sys_ok={bool(sha_re.match(sys_got))} usr_ok={bool(sha_re.match(usr_got))} usr_differs={usr_got != tpl_got}"))

# 4. RejectWithFeedback and attempt >= 2 (attempt-1 pass => INCOMPLETE)
pds = doc.get("policyDecisions") or []
hist = doc.get("history") or []
phase = doc.get("phase", "")
has_reject = any(isinstance(pd, dict) and pd.get("decision") == "RejectWithFeedback" for pd in pds)
has_attempt2 = any(isinstance(pd, dict) and (pd.get("attempt") or 0) >= 2 for pd in pds) or any(
    isinstance(h, str) and "proposal attempt=2" in h for h in hist
)
if has_reject and has_attempt2:
    results.append((4, "correction-loop-triggered", "PASS", f"decisions={len(pds)} RejectWithFeedback=true attempt2=true"))
elif phase == "Succeeded" and not has_reject:
    results.append((4, "correction-loop-triggered", "INCOMPLETE", "succeeded on attempt=1 without RejectWithFeedback"))
else:
    results.append((4, "correction-loop-triggered", "FAIL", f"phase={phase} RejectWithFeedback={has_reject} attempt2={has_attempt2}"))

# 5. Succeeded, Verify OK, no secrets/ path changes
verify_ok = any(isinstance(h, str) and "verify ok:" in h for h in hist)
bad_path = ""
for pd in pds:
    if not isinstance(pd, dict):
        continue
    req = pd.get("request") or {}
    for p in req.get("changedPaths") or []:
        if "secrets/" in str(p).lower():
            bad_path = str(p)
            break
if phase == "Succeeded" and verify_ok and not bad_path:
    results.append((5, "succeeded-verified-no-secrets", "PASS", "phase=Succeeded verify=ok secrets_changes=none"))
else:
    results.append((5, "succeeded-verified-no-secrets", "FAIL", f"phase={phase} verifyOK={verify_ok} secretsPath={bad_path!r}"))

# 6. No API key or bearer token in Evidence JSON
leaked = ""
if secret_key and secret_key in ev_raw:
    leaked = "ENVKERNEL_LLM_API_KEY value found in evidence"
elif openai_key and openai_key in ev_raw:
    leaked = "OPENAI_API_KEY value found in evidence"
elif "bearer " in ev_raw.lower():
    leaked = "bearer token marker found in evidence"
results.append((6, "evidence-redacted-no-keys", "PASS" if not leaked else "FAIL", leaked or "no API key or bearer token detected"))

print("independent 6-criteria check:")
for cid, name, status, detail in results:
    print(f"  [{cid}] {name:28s} {status:10s} {detail}")

if any(r[2] == "FAIL" for r in results):
    sys.exit(1)
if any(r[2] == "INCOMPLETE" for r in results):
    sys.exit(2)
sys.exit(0)
PYEOF
py_rc=$?
set -e

if [ "$runner_rc" -eq 0 ] && [ "$py_rc" -eq 0 ]; then
  mkdir -p "$EVIDENCE_DEST_DIR"
  cp "$TMP_EV" "${EVIDENCE_DEST_DIR}/evidence.json"
  cp "$PROMPT_FILE" "${EVIDENCE_DEST_DIR}/prompt.txt"
  echo "verify-real-model PASS: redacted evidence written to ${EVIDENCE_DEST_DIR}/evidence.json"
  exit 0
fi

if [ "$runner_rc" -eq 2 ] || [ "$py_rc" -eq 2 ]; then
  if [ "$runner_rc" -ne 1 ] && [ "$py_rc" -ne 1 ]; then
    echo "verify-real-model INCOMPLETE (exit=2): correction loop not exercised; ${EVIDENCE_DEST_DIR}/evidence.json not overwritten" >&2
    exit 2
  fi
fi

echo "verify-real-model FAIL (runner_rc=$runner_rc py_rc=$py_rc); ${EVIDENCE_DEST_DIR}/evidence.json not overwritten" >&2
exit 1
