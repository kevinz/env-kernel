#!/usr/bin/env bash
# Build release binaries into dist/ for a version tag (v*), and in GitHub
# Actions publish the GitHub Release with the preinstalled `gh` CLI (no
# third-party release action to break). Future release shapes — container
# images to GHCR (packages:write pre-granted), Helm OCI, cosign signing
# (id-token:write pre-granted), external registries (RELEASE_SECRETS_JSON
# slot) — all land in this file; the workflow never needs to change.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"
GO="${GO:-go}"
VERSION="${VERSION:-${GITHUB_REF_NAME:-dev}}"

# Unpack the release secret/var JSON slots (see ci.yaml), masking values.
for json in "${CI_VARS_JSON:-}" "${RELEASE_SECRETS_JSON:-}"; do
  if [ -z "$json" ] || [ "$json" = "{}" ]; then continue; fi
  while IFS='=' read -r k v; do
    [ -n "$k" ] || continue
    [ "${CI:-}" = "true" ] && echo "::add-mask::$v"
    export "$k=$v"
  done < <(printf '%s' "$json" | python3 -c '
import json,sys
for k,v in json.load(sys.stdin).items():
    print(f"{k}={v}")' 2>/dev/null || true)
done

rm -rf dist
mkdir -p dist

# linux/amd64 + linux/arm64: the platforms the demo is verified on.
# Add a platform here (not in YAML) when it becomes verified.
for platform in linux/amd64 linux/arm64; do
  os="${platform%/*}"; arch="${platform#*/}"
  for target in "envkernel-controller:./cmd/envkernel-controller" \
                "envkernel-worker:./cmd/envkernel-worker" \
                "sre-worker:./examples/env-kernel-sre/cmd/sre-worker" \
                "fake-model:./cmd/fake-model"; do
    name="${target%%:*}"; pkg="${target#*:}"
    echo "build $name $platform"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$GO" build \
      -trimpath -ldflags "-s -w" \
      -o "dist/${name}-${VERSION}-${os}-${arch}" "$pkg"
  done
done
(cd dist && sha256sum -- * > SHA256SUMS)
ls -l dist

# Publish only from a tag push in GitHub Actions; local `make release`
# just builds. A version containing '-' (v0.1.0-rc.1) is a prerelease.
if [ "${GITHUB_ACTIONS:-}" = "true" ] && [ "${GITHUB_REF_TYPE:-}" = "tag" ]; then
  args=(--generate-notes --verify-tag)
  case "$VERSION" in *-*) args+=(--prerelease) ;; esac
  gh release create "$VERSION" dist/* "${args[@]}"
fi
