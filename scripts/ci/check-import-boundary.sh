#!/usr/bin/env bash
# Check unidirectional Go import boundaries between kernel and extensions:
#   1. Kernel packages (api/, internal/, pkg/, cmd/) must never import
#      envkernel.io/kernel/examples or envkernel.io/examples.
#   2. Independent extension modules (examples/env-kernel-dataset and
#      examples/env-kernel-gate-prometheus) may import ONLY
#      envkernel.io/kernel/pkg/contract from the kernel (not internal/*,
#      api/*, cmd/*, or other extension modules).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
GO="${GO:-go}"
if ! command -v "$GO" >/dev/null 2>&1; then
  if [ -x "$HOME/.local/go/bin/go" ]; then
    GO="$HOME/.local/go/bin/go"
  else
    GO=/usr/local/go/bin/go
  fi
fi

errors=0

check_kernel() {
  local out line pkg imp
  # Inspect Imports, TestImports, XTestImports and any load Error (-e).
  # shellcheck disable=SC2016 # Go text/template variable syntax, not shell expansion.
  out="$(cd "$ROOT" && "$GO" list -e -f '{{$p := .ImportPath}}{{if .Error}}ERR|{{$p}}|{{.Error.Err}}{{end}}{{range .Imports}}{{"\n"}}IMP|{{$p}}|{{.}}{{end}}{{range .TestImports}}{{"\n"}}TIMP|{{$p}}|{{.}}{{end}}{{range .XTestImports}}{{"\n"}}XTIMP|{{$p}}|{{.}}{{end}}' ./api/... ./internal/... ./pkg/... ./cmd/...)"
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    IFS='|' read -r kind pkg imp <<<"$line"
    case "$kind" in
      ERR)
        case "$imp" in
          *envkernel.io/kernel/examples*|*envkernel.io/examples*)
            echo "import-boundary FAIL: kernel package $pkg has forbidden example reference: $imp" >&2
            errors=$((errors + 1))
            ;;
        esac
        ;;
      IMP|TIMP|XTIMP)
        case "$imp" in
          envkernel.io/kernel/examples|envkernel.io/kernel/examples/*|envkernel.io/examples|envkernel.io/examples/*)
            echo "import-boundary FAIL: kernel package $pkg imports example package $imp ($kind)" >&2
            errors=$((errors + 1))
            ;;
        esac
        ;;
    esac
  done <<<"$out"
}

check_extension() {
  local mod_dir="$1"
  local mod_path="$2"
  local out line pkg imp
  # shellcheck disable=SC2016 # Go text/template variable syntax, not shell expansion.
  out="$(cd "$ROOT/$mod_dir" && "$GO" list -e -f '{{$p := .ImportPath}}{{if .Error}}ERR|{{$p}}|{{.Error.Err}}{{end}}{{range .Imports}}{{"\n"}}IMP|{{$p}}|{{.}}{{end}}{{range .TestImports}}{{"\n"}}TIMP|{{$p}}|{{.}}{{end}}{{range .XTestImports}}{{"\n"}}XTIMP|{{$p}}|{{.}}{{end}}' ./...)"
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    IFS='|' read -r kind pkg imp <<<"$line"
    case "$kind" in
      ERR)
        case "$imp" in
          *envkernel.io/kernel*|*envkernel.io/examples*)
            echo "import-boundary FAIL: extension $mod_dir package $pkg has disallowed kernel/example import error: $imp" >&2
            errors=$((errors + 1))
            ;;
        esac
        ;;
      IMP|TIMP|XTIMP)
        case "$imp" in
          envkernel.io/kernel/pkg/contract)
            # Allowed contract import.
            ;;
          envkernel.io/kernel|envkernel.io/kernel/*)
            echo "import-boundary FAIL: extension $mod_dir package $pkg imports disallowed kernel package $imp ($kind); only envkernel.io/kernel/pkg/contract is allowed" >&2
            errors=$((errors + 1))
            ;;
          envkernel.io/examples|envkernel.io/examples/*)
            case "$imp" in
              "$mod_path"|"$mod_path"/*) ;;
              *)
                echo "import-boundary FAIL: extension $mod_dir package $pkg imports another extension $imp ($kind)" >&2
                errors=$((errors + 1))
                ;;
            esac
            ;;
        esac
        ;;
    esac
  done <<<"$out"
}

check_kernel
check_extension "examples/env-kernel-dataset" "envkernel.io/examples/env-kernel-dataset"
check_extension "examples/env-kernel-gate-prometheus" "envkernel.io/examples/env-kernel-gate-prometheus"

if [ "$errors" -ne 0 ]; then
  echo "import-boundary check FAILED ($errors violation(s))" >&2
  exit 1
fi

echo "import-boundary check PASS (kernel + dataset + gate-prometheus)"
