#!/usr/bin/env bash
# Delete the local env-kernel demo cluster created by scripts/up.sh.
# Only touches the cluster named $ENVKERNEL_CLUSTER_NAME (default env-kernel).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TOOLS="$ROOT/.tools"
CLUSTER_NAME="${ENVKERNEL_CLUSTER_NAME:-env-kernel}"
PROVIDER="${ENVKERNEL_CLUSTER:-}"
if [ -z "$PROVIDER" ] || [ "$PROVIDER" = auto ]; then
  PROVIDER="$(cat "$TOOLS/provider" 2>/dev/null || echo k3d)"
fi
find_tool() { command -v "$1" 2>/dev/null || echo "$TOOLS/$1"; }
case "$PROVIDER" in
  k3d)  "$(find_tool k3d)" cluster delete "$CLUSTER_NAME" ;;
  kind) "$(find_tool kind)" delete cluster --name "$CLUSTER_NAME" ;;
  *) echo "unknown provider: $PROVIDER" >&2; exit 1 ;;
esac
echo "cluster $CLUSTER_NAME ($PROVIDER) deleted"
