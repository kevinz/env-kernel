#!/usr/bin/env bash
# env-kernel-service-binding extension acceptance runner (Acts 1-4 + Act 5 quota).
#
#   ./examples/env-kernel-service-binding/run.sh --local     # real loopback HTTP + Cedar + dual-sided audit JSON (no Docker needed)
#   ./examples/env-kernel-service-binding/run.sh --cluster   # full in-cluster acceptance (requires Docker + running kernel cluster)
#   ./examples/env-kernel-service-binding/run.sh             # auto-selects --cluster if Docker + kernel cluster are reachable
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
EX="$ROOT/examples/env-kernel-service-binding"
export NO_PROXY="${NO_PROXY:+$NO_PROXY,}127.0.0.1,localhost,0.0.0.0"
export no_proxy="$NO_PROXY"
export KUBECONFIG="${KUBECONFIG:-$ROOT/.tools/kubeconfig}"
KUBECTL="$(command -v kubectl 2>/dev/null || echo "$ROOT/.tools/kubectl")"
GO="${GO:-go}"
if ! command -v "$GO" >/dev/null 2>&1; then
  if [ -x "$ROOT/.tools/go/bin/go" ]; then
    GO="$ROOT/.tools/go/bin/go"
  elif [ -x "$HOME/.local/go/bin/go" ]; then
    GO="$HOME/.local/go/bin/go"
  else
    GO=/usr/local/go/bin/go
  fi
fi

MODE="${ENVKERNEL_MODE:-auto}"
for arg in "$@"; do
  case "$arg" in
    --local) MODE="local" ;;
    --cluster) MODE="cluster" ;;
    -h|--help)
      sed -n '2,6p' "$0"
      exit 0
      ;;
    *)
      printf '[error] unknown argument: %s\n' "$arg" >&2
      exit 2
      ;;
  esac
done

say()  { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
die()  { printf '   [error] %s\n' "$*" >&2; exit 1; }

LOCAL_OUT=""
cleanup() {
  if [ -n "$LOCAL_OUT" ] && [ -d "$LOCAL_OUT" ]; then
    rm -rf "$LOCAL_OUT"
  fi
}
trap cleanup EXIT

run_local() {
  say "env-kernel-service-binding acceptance (mode=local, loopback HTTP + Cedar + dual-sided audit JSON)"
  [ -x "$GO" ] || command -v "$GO" >/dev/null 2>&1 || die "go binary not found (checked PATH and .tools/go/bin/go)"
  LOCAL_OUT="$(mktemp -d)"
  (cd "$EX" && "$GO" run ./cmd/service-binding-demo -out-dir "$LOCAL_OUT" -keep)
  info "consumer evidence files: $(find "$LOCAL_OUT/consumer-evidence" -name '*.json' | wc -l)"
  info "provider audit files:    $(find "$LOCAL_OUT/provider-audit" -name '*.json' | wc -l)"
}

run_cluster() {
  say "env-kernel-service-binding acceptance (mode=cluster)"
  docker info >/dev/null 2>&1 || die "Docker daemon not reachable; use --local or run in a Docker-enabled environment"
  [ -x "$KUBECTL" ] || die "kubectl not found; run ./scripts/up.sh first"
  "$KUBECTL" -n envkernel-system rollout status deployment/envkernel-controller --timeout=60s >/dev/null 2>&1 \
    || die "kernel cluster not up; run ./scripts/up.sh first"

  IMAGE="env-kernel-service-binding/runtime:dev"
  BUILD_ARGS=()
  for var in HTTP_PROXY HTTPS_PROXY http_proxy https_proxy; do
    val="${!var:-}"; [ -n "$val" ] || continue
    case "$val" in *127.0.0.1*|*localhost*) BUILD_ARGS+=(--network=host) ;; esac
    BUILD_ARGS+=(--build-arg "$var=$val")
  done
  docker build "${BUILD_ARGS[@]}" -f "$EX/Dockerfile" -t "$IMAGE" "$ROOT" >/dev/null || die "image build failed"

  CLUSTER_NAME="${ENVKERNEL_CLUSTER_NAME:-env-kernel}"
  ACTIVE_NODE="$("$KUBECTL" get nodes -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
  NODE=""
  for candidate in "$ACTIVE_NODE" "k3d-${CLUSTER_NAME}-server-0" "${CLUSTER_NAME}-control-plane"; do
    [ -n "$candidate" ] || continue
    if docker ps --format '{{.Names}}' | grep -Fxq "$candidate"; then
      NODE="$candidate"
      break
    fi
  done
  [ -n "$NODE" ] || die "cluster node container not found"
  docker save "$IMAGE" | docker exec -i "$NODE" ctr -n k8s.io images import - >/dev/null || die "image import failed"

  "$KUBECTL" apply -f "$EX/manifests/crds.yaml" >/dev/null
  "$KUBECTL" wait --for=condition=Established --timeout=60s \
    crd/serviceexports.collab.envkernel.io \
    crd/servicebindings.collab.envkernel.io \
    crd/servicebindingapprovals.collab.envkernel.io >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/admission-policy.yaml" >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/provider-risk-prod.yaml" >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/controller.yaml" >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/consumer-payment-collab-prod.yaml" >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/consumer-rogue-prod.yaml" >/dev/null

  "$KUBECTL" -n risk-prod rollout status deployment/risk-service --timeout=120s >/dev/null
  "$KUBECTL" -n envkernel-system rollout status deployment/env-kernel-service-binding-controller --timeout=120s >/dev/null
  "$KUBECTL" -n payment-collab-prod rollout status deployment/env-kernel-service-binding-worker --timeout=120s >/dev/null

  # Reset binding state to Pending for repeatability.
  "$KUBECTL" -n risk-prod patch serviceexport risk-check --type=merge \
    -p '{"spec":{"policyBaseline":{"forbidOperations":[],"maxItemsPerRequest":10}}}' >/dev/null
  "$KUBECTL" -n risk-prod delete servicebindingapproval binding-payment-collab-prod-payment-to-risk-check --ignore-not-found >/dev/null
  "$KUBECTL" apply -f - >/dev/null <<'EOF'
apiVersion: collab.envkernel.io/v1alpha1
kind: ServiceBindingApproval
metadata:
  name: binding-payment-collab-prod-payment-to-risk-check
  namespace: risk-prod
spec:
  bindingRef:
    namespace: payment-collab-prod
    name: payment-to-risk-check
  exportName: risk-check
  requestedBy: sre-agent
  requestedByNamespace: payment-collab-prod
  requestedOperations: ["ops/evaluate-change", "ops/freeze-override"]
  requestedQuota: { requestsPerMinute: 30, maxConcurrent: 2 }
  decision: Pending
EOF

  # Verify anti-self-approval Admission CEL denies sre-agent.
  if "$KUBECTL" -n risk-prod patch servicebindingapproval binding-payment-collab-prod-payment-to-risk-check \
      --as=system:serviceaccount:payment-collab-prod:sre-agent --type=merge \
      -p '{"spec":{"decision":"Approved","decidedBy":"sre-agent"}}' >/dev/null 2>&1; then
    die "Admission CEL failed to block self-approval"
  fi
  info "[PASS] Admission CEL blocked self-approval"

  # Act 1: approve binding and verify ServiceBinding Active + ResourceBinding bound=true.
  "$KUBECTL" -n risk-prod patch servicebindingapproval binding-payment-collab-prod-payment-to-risk-check \
    --as=demo-risk-owner --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"demo-risk-owner","reason":"cluster acceptance"}}' >/dev/null
  sleep 4
  phase="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.status.phase}')"
  bound="$("$KUBECTL" -n payment-collab-prod get resourcebinding risk-check-shared -o jsonpath='{.status.bound}')"
  [ "$phase" = "Active" ] && [ "$bound" = "true" ] || die "Act 1 failed: phase=$phase bound=$bound"
  info "[PASS] Act 1 (cluster control plane): ServiceBinding phase=$phase ResourceBinding bound=$bound"

  # Act 3: tighten provider policy and confirm export policy digest updates.
  old_digest="$("$KUBECTL" -n risk-prod get serviceexport risk-check -o jsonpath='{.status.providerPolicyDigest}')"
  "$KUBECTL" -n risk-prod patch serviceexport risk-check --type=merge \
    -p '{"spec":{"policyBaseline":{"forbidOperations":["ops/freeze-override"],"maxItemsPerRequest":10}}}' >/dev/null
  sleep 4
  new_digest="$("$KUBECTL" -n risk-prod get serviceexport risk-check -o jsonpath='{.status.providerPolicyDigest}')"
  [ "$old_digest" != "$new_digest" ] || die "Act 3 failed: providerPolicyDigest unchanged"
  info "[PASS] Act 3 (cluster control plane): providerPolicyDigest changed ($old_digest -> $new_digest)"

  # Act 4: revoke approval and confirm fail-closed status projection.
  "$KUBECTL" -n risk-prod patch servicebindingapproval binding-payment-collab-prod-payment-to-risk-check \
    --as=demo-risk-owner --type=merge \
    -p '{"spec":{"decision":"Revoked","decidedBy":"demo-risk-owner","reason":"revocation drill"}}' >/dev/null
  sleep 4
  phase_rev="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.status.phase}')"
  bound_rev="$("$KUBECTL" -n payment-collab-prod get resourcebinding risk-check-shared -o jsonpath='{.status.bound}')"
  [ "$phase_rev" = "Revoked" ] && [ "$bound_rev" = "false" ] || die "Act 4 failed: phase=$phase_rev bound=$bound_rev"
  info "[PASS] Act 4 (cluster control plane): ServiceBinding phase=$phase_rev ResourceBinding bound=$bound_rev"
  info "cluster control-plane assertions PASS (data-plane 4+1 acts also runnable via --local)"
}

case "$MODE" in
  local) run_local ;;
  cluster) run_cluster ;;
  auto)
    if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 && [ -x "$KUBECTL" ] && \
       "$KUBECTL" -n envkernel-system rollout status deployment/envkernel-controller --timeout=10s >/dev/null 2>&1; then
      run_cluster
    else
      die "Docker/cluster not reachable. Start the cluster (./scripts/up.sh) or pass --local to run the loopback HTTP 4+1 acts suite."
    fi
    ;;
esac
