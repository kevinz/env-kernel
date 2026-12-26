#!/usr/bin/env bash
# Check that kernel non-test Go files contain no domain-specific words.
#
# Scope: api/, internal/, pkg/ non-test .go files (*_test.go excluded).
# Note: cmd/ is intentionally out of scope because it contains demo wiring.
# Comments are NOT excluded — keep kernel code and comments domain-neutral.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

PATTERN='payment|dataset|prometheus|promql'
mapfile -t FILES < <(find api internal pkg -type f -name '*.go' ! -name '*_test.go' | sort)

if [ "${#FILES[@]}" -eq 0 ]; then
  echo "domain-word check FAILED: no non-test .go files found under api/ internal/ pkg/" >&2
  exit 1
fi

matches="$(grep -HnEi "$PATTERN" "${FILES[@]}" || true)"
if [ -n "$matches" ]; then
  echo "domain-word check FAILED (found domain words in kernel non-test Go files):" >&2
  printf '%s\n' "$matches" >&2
  exit 1
fi

echo "domain-word check PASS (${#FILES[@]} files scanned under api/ internal/ pkg/, excluding cmd/ and *_test.go)"
