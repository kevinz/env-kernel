#!/usr/bin/env bash
# env-kernel full verification: fast checks, then the in-cluster demos.
#
#   make verify        # or ./scripts/verify.sh
#
# Steps: go vet/test (root module + dataset + gate-prometheus + broker-fake extensions) ->
# make demo (five scenes) -> dataset run.sh -> gate-prometheus run.sh.
# Every step is reported in a summary; any failure exits non-zero.
# If a fast check fails, the cluster steps are skipped (they would only
# fail slower) and the exit code is still non-zero.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
GO="${GO:-go}"
command -v "$GO" >/dev/null 2>&1 || { [ -x "$HOME/.local/go/bin/go" ] && GO="$HOME/.local/go/bin/go" || GO=/usr/local/go/bin/go; }

declare -a NAMES=() RESULTS=()
run_step() { # <name> <command...>
  local name="$1"; shift
  printf '\n\033[1m== verify: %s ==\033[0m\n' "$name"
  printf '   $ %s\n' "$*"
  if "$@"; then
    NAMES+=("$name"); RESULTS+=("PASS")
  else
    NAMES+=("$name"); RESULTS+=("FAIL")
  fi
}
skip_step() { NAMES+=("$1"); RESULTS+=("SKIPPED"); }
any_fail() {
  local r
  for r in "${RESULTS[@]}"; do [ "$r" = FAIL ] && return 0; done
  return 1
}

run_step "go vet (root)"            "$GO" vet ./...
run_step "go test (root)"           "$GO" test ./...
run_step "go vet (dataset)"         bash -c "cd examples/env-kernel-dataset && \"$GO\" vet ./..."
run_step "go test (dataset)"        bash -c "cd examples/env-kernel-dataset && \"$GO\" test ./..."
run_step "go vet (gate-prometheus)" bash -c "cd examples/env-kernel-gate-prometheus && \"$GO\" vet ./..."
run_step "go test (gate-prometheus)" bash -c "cd examples/env-kernel-gate-prometheus && \"$GO\" test ./..."
run_step "go vet (broker-fake)"     bash -c "cd examples/env-kernel-broker-fake && \"$GO\" vet ./..."
run_step "go test (broker-fake)"    bash -c "cd examples/env-kernel-broker-fake && \"$GO\" test ./..."

if any_fail; then
  skip_step "make demo (five scenes)"
  skip_step "dataset run.sh"
  skip_step "gate-prometheus run.sh"
else
  run_step "make demo (five scenes)" make demo
  run_step "dataset run.sh"          ./examples/env-kernel-dataset/run.sh
  run_step "gate-prometheus run.sh"  ./examples/env-kernel-gate-prometheus/run.sh
fi

printf '\n\033[1m== verify summary ==\033[0m\n'
fail=0
for i in "${!NAMES[@]}"; do
  printf '   %-28s %s\n' "${NAMES[$i]}" "${RESULTS[$i]}"
  [ "${RESULTS[$i]}" = FAIL ] && fail=$((fail + 1))
done
if [ "$fail" -ne 0 ]; then
  printf 'verify: FAIL (%d step(s) failed)\n' "$fail" >&2
  exit 1
fi
printf 'verify: PASS (all steps)\n'
