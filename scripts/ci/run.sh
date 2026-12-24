#!/usr/bin/env bash
# env-kernel fast CI checks — the single place CI logic lives.
#
#   make ci            # or ./scripts/ci/run.sh
#
# The GitHub workflow (.github/workflows/ci.yaml) is a thin shell that only
# checks out, installs Go/shellcheck, and calls this script. To add or change
# a check, edit THIS file (or drop a check-*.sh / check-*.py into scripts/ci/)
# and push — the workflow file never needs to change, so nobody has to paste
# YAML into GitHub again (the GitHub App lacks `workflows` permission).
#
# Auto-discovery, so growth needs no edits anywhere:
#   - every go.mod in the repo (any depth) gets gofmt + vet + test
#   - every scripts/ci/check-*.sh and check-*.py runs as a static check
#     (including check-secrets.sh, the gitleaks scan)
#   - every *.sh in the repo gets exec-bit + shellcheck
#
# Knobs (env): RACE=0 disables -race (default on); GO overrides the go binary.
# Secrets/vars: the workflow passes CI_SECRETS_JSON / CI_VARS_JSON (single
# JSON objects from repo Settings); they are unpacked and masked below, so
# adding a secret or toggle never requires a workflow edit.
# In GitHub Actions (CI=true) missing tools are installed here (apt, with
# retry) rather than in YAML; locally a missing shellcheck is a warning.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT" || exit 1
GO="${GO:-go}"
if ! command -v "$GO" >/dev/null 2>&1; then
  if [ -x "$HOME/.local/go/bin/go" ]; then
    GO="$HOME/.local/go/bin/go"
  else
    GO=/usr/local/go/bin/go
  fi
fi
RACE="${RACE:-1}"
race_flag=()
[ "$RACE" = "1" ] && race_flag=(-race)

# --- unpack secret/var JSON slots (workflow pre-buried; see ci.yaml) --------
unpack_json_env() { # <json> — export each key, masking values in CI logs
  if [ -z "${1:-}" ] || [ "$1" = "{}" ]; then return 0; fi
  while IFS='=' read -r k v; do
    [ -n "$k" ] || continue
    [ "${CI:-}" = "true" ] && echo "::add-mask::$v"
    export "$k=$v"
  done < <(printf '%s' "$1" | python3 -c '
import json,sys
for k,v in json.load(sys.stdin).items():
    print(f"{k}={v}")' 2>/dev/null || true)
}
unpack_json_env "${CI_VARS_JSON:-}"
unpack_json_env "${CI_SECRETS_JSON:-}"

# --- ensure CI tools (apt lives here, not in YAML, so it can retry) ---------
ensure_tools() {
  [ "${CI:-}" = "true" ] || return 0
  local need=()
  command -v shellcheck >/dev/null 2>&1 || need+=(shellcheck)
  python3 -c 'import yaml' >/dev/null 2>&1 || need+=(python3-yaml)
  [ "${#need[@]}" -eq 0 ] && return 0
  echo "installing: ${need[*]}"
  local i
  for i in 1 2 3; do
    if sudo apt-get update -qq && sudo apt-get install -y -qq --no-install-recommends "${need[@]}"; then
      return 0
    fi
    echo "apt attempt $i failed; retrying" >&2
    sleep 5
  done
  return 1
}

declare -a NAMES=() RESULTS=()
run_step() { # <name> <command...>
  local name="$1"; shift
  printf '\n\033[1m== ci: %s ==\033[0m\n' "$name"
  printf '   $ %s\n' "$*"
  if "$@"; then
    NAMES+=("$name"); RESULTS+=("PASS")
  else
    NAMES+=("$name"); RESULTS+=("FAIL")
  fi
}

run_step "ensure CI tools" ensure_tools

# --- script hygiene: exec bit on every shell script -------------------------
all_scripts() {
  find . -name '*.sh' -type f \
    -not -path './.git/*' -not -path './.tools/*' -not -path '*/vendor/*' | sort
}
check_exec_bits() {
  local bad=0 s
  while IFS= read -r s; do
    if [ ! -x "$s" ]; then
      echo "script is not executable: $s" >&2
      bad=1
    fi
  done < <(all_scripts)
  [ "$bad" -eq 0 ]
}
run_step "script exec bits" check_exec_bits

# --- Go modules: every go.mod in the repo (auto-discovered, any depth) ------
modules=()
while IFS= read -r m; do
  modules+=("$(dirname "$m")")
done < <(find . -name go.mod -type f \
  -not -path './.git/*' -not -path './.tools/*' -not -path '*/vendor/*' | sort)

check_gofmt() { # <module-dir> — pure check, never rewrites
  local out
  out="$(cd "$1" && gofmt -l .)"
  out="$(printf '%s\n' "$out" | grep -v '^vendor/' || true)"
  if [ -n "$out" ]; then
    echo "gofmt needed on:"
    printf '%s\n' "$out"
    return 1
  fi
}
go_in_module() { # <module-dir> <go-args...>
  local mod="$1"; shift
  (cd "$mod" && "$GO" "$@")
}
for mod in "${modules[@]}"; do
  label="$mod"; [ "$mod" = "." ] && label="root"
  run_step "gofmt ($label)" check_gofmt "$mod"
  run_step "go vet ($label)" go_in_module "$mod" vet ./...
  run_step "go test ($label)" go_in_module "$mod" test "${race_flag[@]}" ./...
done

# --- static checks: scripts/ci/check-*.{sh,py} (auto-discovered) -----------
shopt -s nullglob
for chk in scripts/ci/check-*.sh; do
  run_step "static: $(basename "$chk")" "./$chk"
done
for chk in scripts/ci/check-*.py; do
  run_step "static: $(basename "$chk")" python3 "$chk"
done
shopt -u nullglob

# --- shellcheck --------------------------------------------------------------
run_shellcheck() {
  if ! command -v shellcheck >/dev/null 2>&1; then
    if [ "${CI:-}" = "true" ]; then
      echo "shellcheck missing in CI" >&2
      return 1
    fi
    echo "shellcheck not installed locally; skipping (CI enforces it)"
    return 0
  fi
  # shellcheck disable=SC2046
  shellcheck $(all_scripts)
}
run_step "shellcheck" run_shellcheck

# --- summary -----------------------------------------------------------------
printf '\n\033[1m== ci summary ==\033[0m\n'
fail=0
for i in "${!NAMES[@]}"; do
  printf '   %-32s %s\n' "${NAMES[$i]}" "${RESULTS[$i]}"
  [ "${RESULTS[$i]}" = FAIL ] && fail=$((fail + 1))
done
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  {
    echo "## ci summary"
    echo "| step | result |"
    echo "|---|---|"
    for i in "${!NAMES[@]}"; do
      echo "| ${NAMES[$i]} | ${RESULTS[$i]} |"
    done
  } >> "$GITHUB_STEP_SUMMARY"
fi
if [ "$fail" -ne 0 ]; then
  printf 'ci: FAIL (%d step(s) failed)\n' "$fail" >&2
  exit 1
fi
printf 'ci: PASS (%d steps)\n' "${#NAMES[@]}"
