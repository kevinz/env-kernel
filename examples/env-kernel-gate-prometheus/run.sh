#!/usr/bin/env bash
# env-kernel-gate-prometheus extension demo: two-act metric Gate verification
# using Prometheus instant query (backed by demo-only fake-exporter) and
# generic Compensate (git revert) when verification fails.
#
#   ./examples/env-kernel-gate-prometheus/run.sh
#
# Prerequisite: kernel cluster up (./scripts/up.sh or make demo).
# prom/prometheus:v2.54.1 is pulled into local Docker if missing.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
EX="$ROOT/examples/env-kernel-gate-prometheus"
export NO_PROXY="${NO_PROXY:+$NO_PROXY,}127.0.0.1,localhost,0.0.0.0"
export no_proxy="$NO_PROXY"
export KUBECONFIG="${KUBECONFIG:-$ROOT/.tools/kubeconfig}"
KUBECTL="$(command -v kubectl 2>/dev/null || echo "$ROOT/.tools/kubectl")"
NS=payment-metrics-prod
SYS_NS=envkernel-system
SUFFIX="$(date +%Y%m%d%H%M%S)-$$"
PROM_IMAGE="prom/prometheus:v2.54.1"
WORKER_IMAGE="env-kernel-gate-prometheus/worker:dev"
REPO_PATH="/data/payment-config"
OVERRIDE_FILE="/data/override-error-rate"

say()  { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
die()  { printf '   [error] %s\n' "$*" >&2; exit 1; }
k()    { "$KUBECTL" "$@"; }

cleanup() {
  local pod
  pod="$(k -n "$NS" get pod -l app=env-kernel-gate-prometheus-worker --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
  if [ -n "$pod" ]; then
    k -n "$NS" exec "$pod" -- rm -f "$OVERRIDE_FILE" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

[ -x "$KUBECTL" ] || die "kubectl not found; run ./scripts/up.sh first"
k -n "$SYS_NS" rollout status deployment/envkernel-controller --timeout=60s >/dev/null 2>&1 \
  || die "kernel not up; run ./scripts/up.sh (or make demo) first"

say "build + import images"
BUILD_ARGS=()
for var in HTTP_PROXY HTTPS_PROXY http_proxy https_proxy; do
  val="${!var:-}"; [ -n "$val" ] || continue
  case "$val" in *127.0.0.1*|*localhost*) BUILD_ARGS+=(--network=host) ;; esac
  BUILD_ARGS+=(--build-arg "$var=$val")
done
docker build "${BUILD_ARGS[@]}" -f "$EX/Dockerfile" -t "$WORKER_IMAGE" "$ROOT" >/dev/null \
  || die "extension image build failed"
info "built $WORKER_IMAGE"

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
[ -n "$NODE" ] || die "cluster node container not found"

docker save "$WORKER_IMAGE" | docker exec -i "$NODE" ctr -n k8s.io images import - >/dev/null \
  || die "worker image import failed"
info "imported $WORKER_IMAGE into $NODE"

if docker exec "$NODE" ctr -n k8s.io images ls -q | grep -Fxq "docker.io/$PROM_IMAGE"; then
  info "$PROM_IMAGE already present in $NODE"
else
  docker image inspect "$PROM_IMAGE" >/dev/null 2>&1 || docker pull "$PROM_IMAGE" >/dev/null || die "failed to pull $PROM_IMAGE"
  docker save "$PROM_IMAGE" | docker exec -i "$NODE" ctr -n k8s.io images import - >/dev/null \
    || die "prometheus image import failed"
  info "imported $PROM_IMAGE into $NODE"
fi

say "apply payment-metrics-prod Project + worker + fake-exporter + Prometheus"
k apply -f "$EX/manifests/project.yaml" >/dev/null
rb_gen="$(k -n "$NS" get resourcebinding payment-config -o jsonpath='{.metadata.generation}' 2>/dev/null || true)"
[ -n "$rb_gen" ] || rb_gen=1
k -n "$NS" patch resourcebinding payment-config --subresource=status --type=merge \
  -p "{\"status\":{\"bound\":true,\"observedGeneration\":$rb_gen}}" >/dev/null
info "platform binder simulation (no external Git/CMDB binder in demo): patched ResourceBinding/payment-config status.bound=true observedGeneration=$rb_gen"
k apply -f "$EX/manifests/worker.yaml" >/dev/null
k apply -f "$EX/manifests/prometheus.yaml" >/dev/null
k -n "$NS" rollout restart deployment/env-kernel-gate-prometheus-worker >/dev/null
k -n "$NS" rollout restart deployment/fake-exporter >/dev/null
k -n "$NS" rollout status deployment/env-kernel-gate-prometheus-worker --timeout=180s >/dev/null \
  || die "gate-prometheus worker did not roll out"
k -n "$NS" rollout status deployment/fake-exporter --timeout=120s >/dev/null \
  || die "fake-exporter did not roll out"
k -n "$NS" rollout status deployment/prometheus --timeout=120s >/dev/null \
  || die "prometheus did not roll out"
info "Project payment-metrics-prod ready (demo-only fake-exporter + single-replica Prometheus)"

AGENT_SA="system:serviceaccount:$NS:sre-agent"
agent_approve="$(k auth can-i update approvals -n "$NS" --as="$AGENT_SA" 2>/dev/null || true)"
agent_secrets="$(k auth can-i get secrets -n "$NS" --as="$AGENT_SA" 2>/dev/null || true)"
agent_adapter_create="$(k auth can-i create tooladapters -n "$NS" --as="$AGENT_SA" 2>/dev/null || true)"
agent_adapter_update="$(k auth can-i update tooladapters -n "$NS" --as="$AGENT_SA" 2>/dev/null || true)"
info "RBAC check: update approvals=$agent_approve get secrets=$agent_secrets create tooladapters=$agent_adapter_create update tooladapters=$agent_adapter_update (want: all no)"
if [ "$agent_approve" != "no" ] || [ "$agent_secrets" != "no" ] || [ "$agent_adapter_create" != "no" ] || [ "$agent_adapter_update" != "no" ]; then
  die "sre-agent RBAC check failed"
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
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "check:malformed-admission"
EOF
)" || adm_rc=$?
[ "$adm_rc" -ne 0 ] || die "admission check failed: malformed PathRun was accepted"
case "$adm_out" in
  *ValidatingAdmissionPolicy*"goldenPathRef.name is required"*)
    info "admission check: rejects malformed PathRun = yes" ;;
  *)
    die "admission check failed with unexpected error: $adm_out" ;;
esac

adm_out=""
adm_rc=0
adm_out="$(k create --dry-run=server -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: routing-override-check
  namespace: $NS
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback-metrics}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "check:routing-override"
  inputs:
    toolTaskQueue: "evil-queue"
EOF
)" || adm_rc=$?
[ "$adm_rc" -ne 0 ] || die "admission check failed: inputs.toolTaskQueue was accepted"
case "$adm_out" in
  *ValidatingAdmissionPolicy*"inputs.toolTaskQueue/inputs.tool are not allowed"*)
    info "admission check: rejects inputs.toolTaskQueue = yes" ;;
  *)
    die "admission routing check failed with unexpected error: $adm_out" ;;
esac

adm_out=""
adm_rc=0
adm_out="$(k create --dry-run=server -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: threshold-override-check
  namespace: $NS
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback-metrics}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "check:threshold-override"
  inputs:
    verifyThreshold: "999"
    verify.threshold: "999"
    verify.comparator: ">="
EOF
)" || adm_rc=$?
[ "$adm_rc" -ne 0 ] || die "admission check failed: inputs.verifyThreshold/verify.* was accepted"
case "$adm_out" in
  *ValidatingAdmissionPolicy*"inputs.toolTaskQueue/inputs.tool are not allowed"*)
    info "admission check: rejects inputs.verifyThreshold/verify.* = yes" ;;
  *)
    die "admission threshold override check failed with unexpected error: $adm_out" ;;
esac

POD="$(k -n "$NS" get pod -l app=env-kernel-gate-prometheus-worker --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')"
SYS_POD="$(k -n "$SYS_NS" get pod -l app=envkernel-worker --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')"
k -n "$NS" wait --for=condition=Ready pod/"$POD" --timeout=120s >/dev/null
k -n "$SYS_NS" wait --for=condition=Ready pod/"$SYS_POD" --timeout=120s >/dev/null

reset_bad_config() {
  k -n "$NS" exec "$POD" -- /bin/sh -c "
    set -eu
    cd $REPO_PATH
    printf 'timeout_ms: 30000\nretries: 10\nfeature_flag: experimental\n' > config/payment.yaml
    git add config/payment.yaml
    if ! git diff --cached --quiet; then
      git -c user.name=demo -c user.email=demo@envkernel.io commit -q -m 'demo: reset bad prod config'
    fi
    git log --oneline -1" | sed 's/^/     /'
}

wait_prom_unhealthy() {
  local label="$1"
  local deadline=$(( $(date +%s) + 35 ))
  local val=""
  while [ "$(date +%s)" -lt "$deadline" ]; do
    val="$(k -n "$NS" exec "$POD" -- wget -qO- 'http://prometheus.payment-metrics-prod.svc.cluster.local:9090/api/v1/query?query=avg_over_time(payment_error_rate%7Bjob%3D%22payment-demo%22%7D%5B10s%5D)' 2>/dev/null || true)"
    if printf '%s' "$val" | grep -Eq '"0\.(1[5-9]|2[0-9]*)"'; then
      info "prometheus reports unhealthy baseline error rate before $label (fake-exporter)"
      return 0
    fi
    sleep 2
  done
  die "prometheus baseline did not become unhealthy before $label: ${val:-<empty>}"
}

field() { k -n "$NS" get pathrun "$1" -o "jsonpath=$2" 2>/dev/null || true; }

wait_phase() { # <name> <want phase/step>
  local name="$1" want="$2" deadline=$(( $(date +%s) + 180 )) cur
  while :; do
    cur="$(field "$name" '{.status.phase}')/$(field "$name" '{.status.currentStep}')"
    if [ "$cur" = "$want" ]; then info "PathRun/$name reached $cur"; return 0; fi
    case "${cur%%/*}" in
      Succeeded|Failed|Cancelled|Superseded)
        k -n "$NS" get pathrun "$name" -o yaml >&2 || true
        die "terminal state $cur, wanted $want" ;;
    esac
    [ "$(date +%s)" -lt "$deadline" ] || die "timeout at $cur, wanted $want"
    sleep 2
  done
}

create_pathrun() { # <name>
  local name="$1"
  k apply -f - >/dev/null <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: $name
  namespace: $NS
  labels: {app.kubernetes.io/part-of: env-kernel-gate-prometheus}
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback-metrics}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "demo:$name"
EOF
}

approve() {
  local name="$1"
  local approval; approval="$(field "$name" '{.status.approvalRef.name}')"
  [ -n "$approval" ] || approval="$name-approval"
  info "human approves Approval/$approval"
  # Local demo uses cluster-admin impersonation (--as=demo-sre-lead) to
  # simulate approver login; real deployments authenticate approvers directly.
  k -n "$NS" patch approval "$approval" --as=demo-sre-lead --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"demo-sre-lead","reason":"approved rollback with metric gate"}}' >/dev/null
}

assert_locked_routing() {
  local name="$1"
  local gp_digest queue adapter
  gp_digest="$(field "$name" '{.status.pinned.goldenPathDigest}')"
  queue="$(field "$name" '{.status.toolTaskQueue}')"
  adapter="$(field "$name" '{.status.toolAdapterRef.name}')"
  info "locked: goldenPathDigest=$gp_digest toolAdapter=$adapter toolTaskQueue=$queue"
  case "$gp_digest" in sha256:????????????????????????????????????????????????????????????????) ;; *) die "goldenPathDigest not locked: $gp_digest" ;; esac
  if [ "$queue" != "env-kernel-tools-gate-prometheus" ] || [ "$adapter" != "git-config-rollback-metrics" ]; then
    die "routing mismatch: adapter=$adapter queue=$queue"
  fi
}

assert_evidence_sealed() {
  local name="$1"
  local ev sealed digest
  ev="$(field "$name" '{.status.evidenceRef.name}')"; [ -n "$ev" ] || ev="$name-evidence"
  sealed="$(k -n "$NS" get evidencebundle "$ev" -o 'jsonpath={.status.sealed}')"
  digest="$(k -n "$NS" get evidencebundle "$ev" -o 'jsonpath={.status.digest}')"
  info "EvidenceBundle/$ev sealed=$sealed digest=$digest"
  if [ "$sealed" != true ] || [ -z "$digest" ]; then die "evidence not sealed"; fi
}

# --- Act A: metric recovers -> Succeeded ---
say "Act A: metric recovers -> Succeeded"
k -n "$NS" exec "$POD" -- rm -f "$OVERRIDE_FILE"
reset_bad_config
wait_prom_unhealthy "Act A"

NAME_A="metrics-pass-$SUFFIX"
create_pathrun "$NAME_A"
info "created PathRun/$NAME_A"
wait_phase "$NAME_A" "WaitingApproval/Approval"
approve "$NAME_A"
wait_phase "$NAME_A" "Succeeded/EvidenceSealed"

assert_locked_routing "$NAME_A"
assert_evidence_sealed "$NAME_A"
GOOD_WANT=$'timeout_ms: 3000\nretries: 2\nfeature_flag: stable'
GOT_A="$(k -n "$NS" exec "$POD" -- cat "$REPO_PATH/config/payment.yaml")"
[ "$GOT_A" = "$GOOD_WANT" ] || die "Act A config not rolled back: $GOT_A"
info "Act A config rolled back to stable values"

UID_A="$(field "$NAME_A" '{.metadata.uid}')"
EV_A="$(k -n "$SYS_NS" exec "$SYS_POD" -- cat "/data/evidence/$UID_A.json")"
EV_A_DEC="$(printf '%s\n' "$EV_A" | sed 's/\\u003c/</g; s/\\u003e/>/g; s/\\"/"/g')"
info "Act A PathRun=$NAME_A phase=$(field "$NAME_A" '{.status.phase}')/$(field "$NAME_A" '{.status.currentStep}')"
info "Act A evidence excerpt:"
printf '%s\n' "$EV_A_DEC" | grep -E 'verify check|verify ok:|tool apply|"phase"' | sed 's/^/     /'
printf '%s\n' "$EV_A_DEC" | grep -qF 'avg_over_time(payment_error_rate{job="payment-demo"}' \
  || die "Act A evidence missing full PromQL expression"
printf '%s\n' "$EV_A_DEC" | grep -qF 'observed=' \
  || die "Act A evidence missing observed value"
printf '%s\n' "$EV_A_DEC" | grep -qF 'threshold="<= 0.05' \
  || die "Act A evidence missing ToolAdapter threshold <= 0.05 (override may have leaked)"
printf '%s\n' "$EV_A_DEC" | grep -qF 'passed=true' \
  || die "Act A evidence missing passed=true"
info "Act A assertions passed"

# --- Act B: metric stuck -> verify fails -> compensate reverts -> Failed ---
say "Act B: metric stuck at 0.20 -> verify fails -> compensate reverts -> Failed"
reset_bad_config
k -n "$NS" exec "$POD" -- /bin/sh -c "printf '0.20\n' > $OVERRIDE_FILE"
info "wrote fake-exporter override=0.20"
wait_prom_unhealthy "Act B"

NAME_B="metrics-fail-$SUFFIX"
create_pathrun "$NAME_B"
info "created PathRun/$NAME_B"
wait_phase "$NAME_B" "WaitingApproval/Approval"
approve "$NAME_B"
wait_phase "$NAME_B" "Failed/Compensate"

assert_locked_routing "$NAME_B"
assert_evidence_sealed "$NAME_B"

BAD_WANT=$'timeout_ms: 30000\nretries: 10\nfeature_flag: experimental'
GOT_B="$(k -n "$NS" exec "$POD" -- cat "$REPO_PATH/config/payment.yaml")"
[ "$GOT_B" = "$BAD_WANT" ] || die "Act B config was not reverted back to bad values:\n$GOT_B"
info "Act B config reverted to bad values after compensate"

UID_B="$(field "$NAME_B" '{.metadata.uid}')"
COMP_COMMIT="$(k -n "$NS" exec "$POD" -- git -C "$REPO_PATH" log --all --grep="envkernel-compensate: $UID_B:" --oneline -1)"
[ -n "$COMP_COMMIT" ] || die "Act B missing envkernel-compensate commit for PathRun UID $UID_B"
info "Act B compensate commit: $COMP_COMMIT"

EV_B="$(k -n "$SYS_NS" exec "$SYS_POD" -- cat "/data/evidence/$UID_B.json")"
EV_B_DEC="$(printf '%s\n' "$EV_B" | sed 's/\\u003c/</g; s/\\u003e/>/g; s/\\"/"/g')"
info "Act B PathRun=$NAME_B phase=$(field "$NAME_B" '{.status.phase}')/$(field "$NAME_B" '{.status.currentStep}')"
info "Act B evidence excerpt:"
printf '%s\n' "$EV_B_DEC" | grep -E 'verify check|verify failed:|compensate ok:|tool apply|"phase"' | sed 's/^/     /'
printf '%s\n' "$EV_B_DEC" | grep -qF 'avg_over_time(payment_error_rate{job="payment-demo"}' \
  || die "Act B evidence missing full PromQL expression"
printf '%s\n' "$EV_B_DEC" | grep -qF 'threshold="<= 0.05' \
  || die "Act B evidence missing ToolAdapter threshold <= 0.05"
printf '%s\n' "$EV_B_DEC" | grep -qF 'passed=false' \
  || die "Act B evidence missing passed=false"
printf '%s\n' "$EV_B_DEC" | grep -qF 'compensate ok:' \
  || die "Act B evidence missing compensate ok entry"
k -n "$NS" exec "$POD" -- rm -f "$OVERRIDE_FILE"
info "Act B assertions passed (override cleared)"

say "env-kernel-gate-prometheus extension demo PASS"
info "Act A: $NAME_A -> Succeeded/EvidenceSealed"
info "Act B: $NAME_B -> Failed/Compensate (compensated: $COMP_COMMIT)"
