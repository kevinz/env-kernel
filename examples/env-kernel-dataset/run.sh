#!/usr/bin/env bash
# env-kernel-dataset extension demo: a business-layer Golden Path
# (dataset correction) running on the unmodified kernel contracts.
#
#   ./examples/env-kernel-dataset/run.sh
#
# Prerequisite: the kernel cluster is up (./scripts/up.sh or make demo).
# This script builds/imports the extension worker image, applies the
# analytics-prod Project, then runs one PathRun end to end:
# proposal -> Cedar gate (RequireApproval) -> human approval -> extension
# tool apply -> verify -> sealed evidence.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
EX="$ROOT/examples/env-kernel-dataset"
export NO_PROXY="${NO_PROXY:+$NO_PROXY,}127.0.0.1,localhost,0.0.0.0"
export no_proxy="$NO_PROXY"
export KUBECONFIG="${KUBECONFIG:-$ROOT/.tools/kubeconfig}"
KUBECTL="$(command -v kubectl 2>/dev/null || echo "$ROOT/.tools/kubectl")"
NS=analytics-prod
SYS_NS=envkernel-system
SUFFIX="$(date +%Y%m%d%H%M%S)-$$"
NAME="dataset-correction-$SUFFIX"

say()  { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
die()  { printf '   [error] %s\n' "$*" >&2; exit 1; }
k()    { "$KUBECTL" "$@"; }

[ -x "$KUBECTL" ] || die "kubectl not found; run ./scripts/up.sh first"
k -n "$SYS_NS" rollout status deployment/envkernel-controller --timeout=60s >/dev/null 2>&1 \
  || die "kernel not up; run ./scripts/up.sh (or make demo) first"

say "build + import extension worker image"
BUILD_ARGS=()
for var in HTTP_PROXY HTTPS_PROXY http_proxy https_proxy; do
  val="${!var:-}"; [ -n "$val" ] || continue
  case "$val" in *127.0.0.1*|*localhost*) BUILD_ARGS+=(--network=host) ;; esac
  BUILD_ARGS+=(--build-arg "$var=$val")
done
docker build "${BUILD_ARGS[@]}" -f "$EX/Dockerfile" -t env-kernel-dataset/worker:dev "$ROOT" >/dev/null \
  || die "extension image build failed"
info "built env-kernel-dataset/worker:dev"
# Stream into the node containerd (same route as scripts/up.sh).
# Resolve the node container dynamically from the active cluster node name
# or ENVKERNEL_CLUSTER_NAME (works for both k3d and kind).
CLUSTER_NAME="${ENVKERNEL_CLUSTER_NAME:-env-kernel}"
ACTIVE_NODE="$(k get nodes -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
NODE=""
for candidate in "$ACTIVE_NODE" "k3d-${CLUSTER_NAME}-server-0" "${CLUSTER_NAME}-control-plane"; do
  [ -n "$candidate" ] || continue
  if docker ps --format '{{.Names}}' | grep -Fxq "$candidate"; then
    NODE="$candidate"
    break
  fi
done
[ -n "$NODE" ] || die "cluster node container not found (tried: ${ACTIVE_NODE:-<none>}, k3d-${CLUSTER_NAME}-server-0, ${CLUSTER_NAME}-control-plane)"
docker save env-kernel-dataset/worker:dev | docker exec -i "$NODE" ctr -n k8s.io images import - >/dev/null \
  || die "image import failed"
info "imported into $NODE"

say "apply analytics-prod Project + extension worker"
k apply -f "$EX/manifests/project.yaml" >/dev/null
rb_gen="$(k -n "$NS" get resourcebinding orders-daily -o jsonpath='{.metadata.generation}' 2>/dev/null || true)"
[ -n "$rb_gen" ] || rb_gen=1
k -n "$NS" patch resourcebinding orders-daily --subresource=status --type=merge \
  -p "{\"status\":{\"bound\":true,\"observedGeneration\":$rb_gen}}" >/dev/null
info "platform binder simulation (no external Dataset/catalog binder in demo): patched ResourceBinding/orders-daily status.bound=true observedGeneration=$rb_gen"
k apply -f "$EX/manifests/worker.yaml" >/dev/null
k -n "$NS" rollout restart deployment/env-kernel-dataset-worker >/dev/null
k -n "$NS" rollout status deployment/env-kernel-dataset-worker --timeout=180s >/dev/null \
  || die "extension worker did not roll out"
info "Project analytics-prod ready (AgentDefinition/data-agent, ResourceBinding/orders-daily, GoldenPath/dataset-correction, ToolAdapter/dataset-correction)"
DATA_AGENT_SA="system:serviceaccount:$NS:data-agent"
agent_approve="$(k auth can-i update approvals -n "$NS" --as="$DATA_AGENT_SA" 2>/dev/null || true)"
agent_secrets="$(k auth can-i get secrets -n "$NS" --as="$DATA_AGENT_SA" 2>/dev/null || true)"
info "identity check: data-agent update approvals = $agent_approve (want: no)"
info "identity check: data-agent get secrets      = $agent_secrets (want: no)"
agent_adapter_write="$(k auth can-i create tooladapters -n "$NS" --as="$DATA_AGENT_SA" 2>/dev/null || true)"
info "identity check: data-agent create tooladapters = $agent_adapter_write (want: no)"
if [ "$agent_approve" != "no" ] || [ "$agent_secrets" != "no" ] || [ "$agent_adapter_write" != "no" ]; then
  die "data-agent RBAC check failed (update_approvals=$agent_approve get_secrets=$agent_secrets create_tooladapters=$agent_adapter_write)"
fi

SUBMITTER="$(k auth whoami -o jsonpath='{.status.userInfo.username}' 2>/dev/null || true)"
[ -n "$SUBMITTER" ] || SUBMITTER="kubernetes-admin"
info "submitter identity (envkernel.io/submitted-by): $SUBMITTER"

adm_out=""
adm_rc=0
adm_out="$(k create --dry-run=server -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: malformed-admission-check
  namespace: $NS
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: ""}
  agentRef: {kind: AgentDefinition, name: data-agent}
  targetRef: {kind: ResourceBinding, name: orders-daily}
  dedupeKey: "check:malformed-admission"
EOF
)" || adm_rc=$?
[ "$adm_rc" -ne 0 ] || die "admission check failed: malformed PathRun in $NS was unexpectedly accepted"
case "$adm_out" in
  *ValidatingAdmissionPolicy*"goldenPathRef.name is required"*)
    info "admission check: $NS rejects malformed PathRun = yes" ;;
  *)
    die "admission check in $NS failed with unexpected error: $adm_out" ;;
esac

field() { k -n "$NS" get pathrun "$NAME" -o "jsonpath=$1" 2>/dev/null || true; }
wait_phase() { # <want phase/step>
  local want="$1" deadline=$(( $(date +%s) + 180 )) cur
  while :; do
    cur="$(field '{.status.phase}')/$(field '{.status.currentStep}')"
    if [ "$cur" = "$want" ]; then info "PathRun/$NAME reached $cur"; return 0; fi
    case "${cur%%/*}" in
      Succeeded|Failed|Cancelled|Superseded)
        k -n "$NS" get pathrun "$NAME" -o yaml >&2 || true
        die "terminal state $cur, wanted $want" ;;
    esac
    [ "$(date +%s)" -lt "$deadline" ] || die "timeout at $cur, wanted $want"
    sleep 2
  done
}

say "PathRun: dataset correction (2026-12-17 row double-counted)"
k apply -f - >/dev/null <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: $NAME
  namespace: $NS
  labels: {app.kubernetes.io/part-of: env-kernel-dataset}
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: dataset-correction}
  agentRef: {kind: AgentDefinition, name: data-agent}
  targetRef: {kind: ResourceBinding, name: orders-daily}
  dedupeKey: "demo:$NAME"
EOF
info "created PathRun/$NAME (proposal -> gate -> approval -> extension tool -> verify -> evidence)"
wait_phase "WaitingApproval/Approval"
APPROVAL="$(field '{.status.approvalRef.name}')"; [ -n "$APPROVAL" ] || APPROVAL="$NAME-approval"
info "Cedar gate required approval for high-risk prod dataset change; human approves Approval/$APPROVAL"
# Local demo uses cluster-admin impersonation (--as=demo-data-owner) to
# simulate approver login; real deployments authenticate approvers directly.
k -n "$NS" patch approval "$APPROVAL" --as=demo-data-owner --type=merge \
  -p '{"spec":{"decision":"Approved","decidedBy":"demo-data-owner","reason":"verified against source orders"}}' >/dev/null
wait_phase "Succeeded/EvidenceSealed"

say "assertions"
POD="$(k -n "$NS" get pod -l app=env-kernel-dataset-worker --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')"
info "dataset after correction:"
k -n "$NS" exec "$POD" -- cat /data/orders-dataset/data/orders_daily.csv | sed 's/^/     /'
GOT="$(k -n "$NS" exec "$POD" -- cat /data/orders-dataset/data/orders_daily.csv)"
WANT=$'date,orders,revenue\n2026-12-16,1180,96410.25\n2026-12-17,1204,98231.50'
[ "$GOT" = "$WANT" ] || die "dataset content assertion failed"
info "dataset content assertion passed (single 2026-12-17 row, 1204 orders)"
info "latest dataset commit: $(k -n "$NS" exec "$POD" -- git -C /data/orders-dataset log --oneline -1)"
GP_DIGEST="$(field '{.status.pinned.goldenPathDigest}')"
QUEUE="$(field '{.status.toolTaskQueue}')"
ADAPTER="$(field '{.status.toolAdapterRef.name}')"
info "locked: goldenPathDigest=$GP_DIGEST toolAdapter=$ADAPTER toolTaskQueue=$QUEUE"
case "$GP_DIGEST" in sha256:????????????????????????????????????????????????????????????????) ;; *) die "status.pinned.goldenPathDigest not controller-locked: $GP_DIGEST" ;; esac
if [ "$QUEUE" != "env-kernel-tools-dataset" ] || [ "$ADAPTER" != "dataset-correction" ]; then
  die "routing not resolved from ToolAdapter (adapter=$ADAPTER queue=$QUEUE)"
fi
EV="$(field '{.status.evidenceRef.name}')"; [ -n "$EV" ] || EV="$NAME-evidence"
SEALED="$(k -n "$NS" get evidencebundle "$EV" -o 'jsonpath={.status.sealed}')"
DIGEST="$(k -n "$NS" get evidencebundle "$EV" -o 'jsonpath={.status.digest}')"
info "EvidenceBundle/$EV sealed=$SEALED digest=$DIGEST"
if [ "$SEALED" != true ] || [ -z "$DIGEST" ]; then die "evidence not sealed"; fi
UID_="$(field '{.metadata.uid}')"
SYS_POD="$(k -n "$SYS_NS" get pod -l app=envkernel-worker --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')"
info "evidence history:"
k -n "$SYS_NS" exec "$SYS_POD" -- grep -E '"principal"|"resource"|"resourceKind"|"tool"|proposal attempt|gate=|approved|tool apply|verify' \
  "/data/evidence/$UID_.json" | sed 's/^/     /' || true

say "env-kernel-dataset extension demo PASS"
info "inspect: KUBECONFIG=$KUBECONFIG kubectl -n $NS get pathruns,approvals,evidencebundles"
