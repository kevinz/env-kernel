#!/usr/bin/env bash
# Claude Code Stop hook: fast gate before the agent may stop.
#
# Runs go vet + go test (root module and dataset extension module) when the
# working tree changed since the last successful check. Failure output goes
# to stderr with exit 2, which blocks the stop and feeds the failure back.
# After 3 consecutive failures on the same tree state the hook lets the
# stop through (exit 0) so a stuck agent cannot loop forever; changing any
# file resets the counter.
#
# Change detection: this repository is currently entirely untracked in git,
# so `git diff` is meaningless. Instead the hook hashes a snapshot of the
# working tree (all files except .git/, .tools/, bin/, test artifacts and
# its own state) and compares it with the last successful snapshot. The
# same mechanism keeps working once files are committed.
set -uo pipefail

ROOT="${CLAUDE_PROJECT_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$ROOT" || exit 0
STATE_DIR="$ROOT/.claude"
STATE="$STATE_DIR/.stop-hook-state"
mkdir -p "$STATE_DIR"

# Consume hook stdin (JSON); not needed beyond draining it.
cat >/dev/null 2>&1 || true

tree_hash() {
  find . -type f \
    -not -path './.git/*' -not -path './.tools/*' -not -path './bin/*' \
    -not -name '*.test' -not -name '*.out' \
    -not -path './.claude/.stop-hook-state' \
    -print0 | sort -z | xargs -0 sha256sum 2>/dev/null | sha256sum | awk '{print $1}'
}

HASH="$(tree_hash)"
SUCCESS_HASH="" FAIL_HASH="" FAIL_COUNT=0
if [ -f "$STATE" ]; then
  # shellcheck disable=SC1090
  . "$STATE" 2>/dev/null || true
fi

# No change since the last green check: nothing to do.
[ "$HASH" = "$SUCCESS_HASH" ] && exit 0

# Cap: 3 consecutive failures on the identical tree state lets stop through.
if [ "$HASH" = "$FAIL_HASH" ] && [ "${FAIL_COUNT:-0}" -ge 3 ]; then
  echo "stop-hook: fast checks failed 3 times on this tree state; allowing stop (fix the failures, then re-run make verify)" >&2
  exit 0
fi

GO="${GO:-go}"
command -v "$GO" >/dev/null 2>&1 || { [ -x "$HOME/.local/go/bin/go" ] && GO="$HOME/.local/go/bin/go" || GO=/usr/local/go/bin/go; }
if [ ! -x "$(command -v "$GO" 2>/dev/null || echo "$GO")" ]; then
  echo "stop-hook: go toolchain not found; skipping fast checks" >&2
  exit 0
fi

OUT="$(mktemp)"
trap 'rm -f "$OUT"' EXIT
# Fast checks only, hard-capped under a minute; make verify runs the rest.
if timeout 55 bash -c "\"$GO\" vet ./... && \"$GO\" test ./... && cd examples/env-kernel-dataset && \"$GO\" vet ./... && \"$GO\" test ./..." >"$OUT" 2>&1; then
  printf 'SUCCESS_HASH=%s\nFAIL_HASH=\nFAIL_COUNT=0\n' "$HASH" >"$STATE"
  exit 0
fi

if [ "$HASH" = "$FAIL_HASH" ]; then FAIL_COUNT=$((FAIL_COUNT + 1)); else FAIL_COUNT=1; fi
printf 'SUCCESS_HASH=%s\nFAIL_HASH=%s\nFAIL_COUNT=%s\n' "$SUCCESS_HASH" "$HASH" "$FAIL_COUNT" >"$STATE"
{
  echo "stop-hook: fast checks failed (attempt $FAIL_COUNT/3) — fix before stopping:"
  tail -n 100 "$OUT"
} >&2
exit 2
