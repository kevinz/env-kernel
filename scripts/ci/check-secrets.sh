#!/usr/bin/env bash
# Secret scan with the MIT-licensed gitleaks CLI (not gitleaks-action,
# whose org-license check would break CI if the repo ever moves to an
# organization). Pinned version + checksum; bump both here, never in YAML.
# Locally: skips with a warning if the binary is absent and CI!=true.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

VERSION="8.30.1"
# sha256 of gitleaks_8.30.1_linux_x64.tar.gz (verified at pin time).
SHA256="551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb"
BIN=".tools/gitleaks"

if command -v gitleaks >/dev/null 2>&1; then
  BIN="$(command -v gitleaks)"
elif [ ! -x "$BIN" ]; then
  if [ "${CI:-}" != "true" ] && [ "${GITLEAKS:-}" != "1" ]; then
    echo "gitleaks not installed locally; skipping (CI enforces it; GITLEAKS=1 to force)"
    exit 0
  fi
  mkdir -p .tools
  tarball=".tools/gitleaks_${VERSION}_linux_x64.tar.gz"
  url="https://github.com/gitleaks/gitleaks/releases/download/v${VERSION}/gitleaks_${VERSION}_linux_x64.tar.gz"
  echo "downloading gitleaks v${VERSION}"
  curl -fsSL --retry 3 -o "$tarball" "$url"
  echo "${SHA256}  ${tarball}" | sha256sum -c -
  tar -xzf "$tarball" -C .tools gitleaks
  rm -f "$tarball"
fi

# Scan full git history; --redact keeps any finding out of the logs.
"$BIN" git --redact --no-banner .
echo "secret scan PASS (gitleaks v${VERSION})"
