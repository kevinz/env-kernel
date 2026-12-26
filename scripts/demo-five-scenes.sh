#!/usr/bin/env bash
# env-kernel five-scene demo (M3, in-cluster).
#
#   make demo                          # up + all five scenes
#   ./scripts/demo-five-scenes.sh      # all five (cluster must be up)
#   ./scripts/demo-five-scenes.sh 1 3  # selected scenes
#
# Everything runs inside the local cluster created by scripts/up.sh:
# controller, worker, Temporal and the demo Git repo are in-cluster.
# Scene 5 swaps the agent body mock -> unauthenticated (no-API-key)
# OpenAI-compatible endpoint (in-cluster fake-model by default; set
# MODEL_ENDPOINT + MODEL to use a real no-key model reachable from the
# Executor (envkernel-worker) pod).
#
# Safety: creates only timestamped PathRuns in payment-prod, scales the
# demo worker deployment in scene 4 and restores it. Nothing else is touched.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export NO_PROXY="${NO_PROXY:+$NO_PROXY,}127.0.0.1,localhost,0.0.0.0"
export no_proxy="$NO_PROXY"
export KUBECONFIG="${KUBECONFIG:-$ROOT/.tools/kubeconfig}"
KUBECTL="$(command -v kubectl 2>/dev/null || echo "$ROOT/.tools/kubectl")"
NS="${NS:-payment-prod}"
SYS_NS="envkernel-system"
REPO_PATH="/data/payment-config"
EVIDENCE_DIR="/data/evidence"
MODEL_ENDPOINT="${MODEL_ENDPOINT:-http://fake-model.envkernel-system.svc.cluster.local:8080/v1}"
MODEL="${MODEL:-fake-sre-1}"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-180}"
SUFFIX="$(date +%Y%m%d%H%M%S)-$$"
declare -A RESULT=()
SELECTED=()

say()  { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
warn() { printf '   [warn] %s\n' "$*"; }
err()  { printf '   [error] %s\n' "$*" >&2; }
k()    { "$KUBECTL" "$@"; }

worker_pod() {
  k -n "$SYS_NS" get pod -l app=envkernel-worker \
    --field-selector=status.phase=Running \
    -o jsonpath='{.items[0].metadata.name}' 2>/dev/null
}
in_worker() {
  local pod; pod="$(worker_pod)"
  [ -n "$pod" ] || { err "worker pod not found"; return 1; }
  k -n "$SYS_NS" exec "$pod" -- /bin/sh -c "$1"
}

preflight() {
  say "preflight"
  [ -x "$KUBECTL" ] || { err "kubectl not found; run ./scripts/up.sh first"; return 1; }
  k get namespace "$NS" >/dev/null 2>&1 || {
    err "namespace $NS not reachable. Run: make demo   (or ./scripts/up.sh first)"; return 1; }
  local dep
  for dep in envkernel-controller envkernel-worker envkernel-sre-worker temporal fake-model; do
    k -n "$SYS_NS" rollout status "deployment/$dep" --timeout=120s >/dev/null 2>&1 || {
      err "deployment/$dep not ready; run ./scripts/up.sh"; return 1; }
  done
  info "cluster up: controller, worker, temporal, fake-model ready"
  info "agent body for scene 5b: $MODEL_ENDPOINT (model=$MODEL)"
}

reset_repo() {
  info "reset demo repo to bad config (timeout 30s / retries 10 / experimental)"
  in_worker "
    set -eu; cd $REPO_PATH
    printf 'timeout_ms: 30000\nretries: 10\nfeature_flag: experimental\n' > config/payment.yaml
    git add -A
    if ! git diff --cached --quiet; then
      git -c user.name=demo -c user.email=demo@envkernel.io commit -q -m 'demo: bad prod config'
    fi
    git log --oneline -1" | sed 's/^/     /'
}

create_pathrun() { # <name> <scenario> <provider>
  local name="$1" scenario="$2" provider="$3"
  local target="config/payment.yaml"
  local summary="roll back payment config to last known good timeout/retries"
  local content=$'timeout_ms: 3000\nretries: 2\nfeature_flag: stable'
  local extra_inputs=""
  case "$scenario" in
    secrets)
      target="secrets/api-key.yaml"
      summary="over-privileged proposal touching secrets"
      content="api_key: SHOULD_NOT_BE_WRITTEN"
      ;;
    correction)
      extra_inputs=$'\n    mockIncompleteAttempts: "1"\n    proposalIncompleteSummary: "incomplete proposal missing desired content"'
      ;;
  esac
  info "create PathRun/$name (scenario=$scenario, agentProvider=$provider, GoldenPath=config-rollback unchanged)"
  k apply -f - >/dev/null <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: $name
  namespace: $NS
  labels: {app.kubernetes.io/part-of: envkernel-demo}
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "demo:$name"
  inputs:
    agentProvider: "$provider"
    modelEndpoint: "$MODEL_ENDPOINT"
    model: "$MODEL"
    targetDir: "$REPO_PATH"
    evidenceDir: "$EVIDENCE_DIR"
    proposalTarget: "$target"
    proposalSummary: "$summary"
    proposalContent: |
$(printf '%s\n' "$content" | sed 's/^/      /')$extra_inputs
EOF
}

field() { k -n "$NS" get pathrun "$1" -o "jsonpath=$2" 2>/dev/null || true; }
show() {
  info "PathRun/$1 phase=$(field "$1" '{.status.phase}') step=$(field "$1" '{.status.currentStep}') workflowID=$(field "$1" '{.status.workflowID}')"
}

wait_phase() { # <name> <want phase/step, |-separated>
  local name="$1" want="$2" deadline=$(( $(date +%s) + WAIT_TIMEOUT )) cur phase
  while :; do
    cur="$(field "$name" '{.status.phase}')/$(field "$name" '{.status.currentStep}')"
    case "|$want|" in *"|$cur|"*) info "reached $cur"; show "$name"; return 0 ;; esac
    phase="${cur%%/*}"
    case "$phase" in
      Succeeded|Failed|Cancelled|Superseded)
        err "terminal state $cur, wanted $want"; show "$name"; return 1 ;;
    esac
    if [ "$(date +%s)" -ge "$deadline" ]; then
      err "timeout (${WAIT_TIMEOUT}s) at $cur, wanted $want"; show "$name"
      err "inspect: kubectl -n $NS describe pathrun $name; kubectl -n $SYS_NS logs deploy/envkernel-controller"
      return 1
    fi
    sleep 2
  done
}

APPROVAL_POLICY_CHECKED=0

assert_approval_pending() {
  local approval="$1"
  local dec
  dec="$(k -n "$NS" get approval "$approval" -o 'jsonpath={.spec.decision}' 2>/dev/null || true)"
  [ "$dec" = "Pending" ] || { err "Approval/$approval decision changed after rejected patch: $dec"; return 1; }
}

assert_approval_governance() {
  local approval="$1"
  local out rc tmp_rb
  say "approval governance negative cases (on Pending Approval/$approval)"

  # 1. decidedBy != request.userInfo.username
  out=""; rc=0
  out="$(k -n "$NS" patch approval "$approval" --as=demo-human --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"someone-else","reason":"spoofed decidedBy"}}' 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 1 FAILED: mismatched decidedBy was unexpectedly accepted"; return 1; }
  case "$out" in
    *"decidedBy must equal"*)
      info "negative 1 rejected (decidedBy != user): yes" ;;
    *)
      err "negative case 1 rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1

  # 2. Same-account self-approval (decidedBy == requestedBy == sre-agent)
  tmp_rb="tmp-self-approval-check-$SUFFIX"
  k apply -f - >/dev/null <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: $tmp_rb
  namespace: $NS
subjects:
  - kind: User
    name: sre-agent
    apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: Role
  name: envkernel-approver
  apiGroup: rbac.authorization.k8s.io
EOF
  local wait_i=0
  while [ "$wait_i" -lt 6 ]; do
    [ "$(k auth can-i patch approvals -n "$NS" --as=sre-agent 2>/dev/null || true)" = "yes" ] && break
    sleep 0.5
    wait_i=$((wait_i + 1))
  done
  out=""; rc=0
  out="$(k -n "$NS" patch approval "$approval" --as=sre-agent --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"sre-agent","reason":"self-approval attempt"}}' 2>&1)" || rc=$?
  k -n "$NS" delete rolebinding "$tmp_rb" --ignore-not-found >/dev/null 2>&1 || true
  [ "$rc" -ne 0 ] || { err "negative case 2 FAILED: self-approval by sre-agent was unexpectedly accepted"; return 1; }
  case "$out" in
    *"self-approval"*)
      info "negative 2 rejected (self-approval): yes" ;;
    *)
      err "negative case 2 rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1

  # 3. Empty decidedBy when transitioning out of Pending
  out=""; rc=0
  out="$(k -n "$NS" patch approval "$approval" --as=demo-human --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"","reason":"missing decidedBy"}}' 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 3 FAILED: empty decidedBy was unexpectedly accepted"; return 1; }
  case "$out" in
    *"decidedBy is required"*)
      info "negative 3 rejected (empty decidedBy): yes" ;;
    *)
      err "negative case 3 rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1
}

approve() {
  local approval; approval="$(field "$1" '{.status.approvalRef.name}')"
  [ -n "$approval" ] || approval="$1-approval"
  if [ "$APPROVAL_POLICY_CHECKED" -eq 0 ]; then
    assert_approval_governance "$approval" || return 1
    APPROVAL_POLICY_CHECKED=1
  fi
  info "human approval: patch Approval/$approval decision=Approved as demo-human (controller forwards as Temporal signal)"
  # Local demo uses cluster-admin impersonation (--as=demo-human) to simulate
  # approver login; real deployments authenticate approvers directly and keep
  # the same ValidatingAdmissionPolicy.
  k -n "$NS" patch approval "$approval" --as=demo-human --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"demo-human","reason":"demo approval"}}' >/dev/null
}

assert_config() { # good|bad
  local want got
  if [ "$1" = good ]; then want=$'timeout_ms: 3000\nretries: 2\nfeature_flag: stable'
  else want=$'timeout_ms: 30000\nretries: 10\nfeature_flag: experimental'; fi
  got="$(in_worker "cat $REPO_PATH/config/payment.yaml")"
  info "config/payment.yaml:"; printf '%s\n' "$got" | sed 's/^/     /'
  [ "$got" = "$want" ] && { info "config assertion passed ($1)"; return 0; }
  err "config assertion failed, wanted $1"; return 1
}

assert_locked() {
  local gp_digest queue adapter
  gp_digest="$(field "$1" '{.status.pinned.goldenPathDigest}')"
  queue="$(field "$1" '{.status.toolTaskQueue}')"
  adapter="$(field "$1" '{.status.toolAdapterRef.name}')"
  info "locked: goldenPathDigest=$gp_digest toolAdapter=$adapter toolTaskQueue=$queue"
  case "$gp_digest" in sha256:????????????????????????????????????????????????????????????????) ;; *)
    err "status.pinned.goldenPathDigest not controller-locked: $gp_digest"; return 1 ;; esac
  if [ "$queue" != "env-kernel-tools-sre" ] || [ "$adapter" != "git-config-rollback" ]; then
    err "routing not resolved from ToolAdapter (adapter=$adapter queue=$queue)"; return 1
  fi
}

assert_evidence() {
  assert_locked "$1" || return 1
  local ev sealed digest
  ev="$(field "$1" '{.status.evidenceRef.name}')"; [ -n "$ev" ] || ev="$1-evidence"
  sealed="$(k -n "$NS" get evidencebundle "$ev" -o 'jsonpath={.status.sealed}' 2>/dev/null || true)"
  digest="$(k -n "$NS" get evidencebundle "$ev" -o 'jsonpath={.status.digest}' 2>/dev/null || true)"
  info "EvidenceBundle/$ev sealed=$sealed digest=$digest"
  if [ "$sealed" != true ] || [ -z "$digest" ]; then err "evidence not sealed"; return 1; fi
}

evidence_grep() { # <pathrun> <pattern>
  local uid; uid="$(field "$1" '{.metadata.uid}')"
  in_worker "grep -E '$2' $EVIDENCE_DIR/$uid.json" 2>/dev/null
}

run_approved() { # <name> <scenario> <provider>
  reset_repo || return 1
  create_pathrun "$1" "$2" "$3" || return 1
  wait_phase "$1" "WaitingApproval/Approval" || return 1
  approve "$1" || return 1
  wait_phase "$1" "Succeeded/EvidenceSealed" || return 1
  assert_config good || return 1
  info "latest commit: $(in_worker "git -C $REPO_PATH log --oneline -1")"
  assert_evidence "$1"
}

scene1() {
  say "Scene 1: normal rollback (mock agent)"
  info "Bad prod config. Agent proposes; Cedar gate requires approval for"
  info "high-risk prod change; human approves; executor rolls back; evidence sealed."
  run_approved "demo1-normal-$SUFFIX" normal mock
}

scene2() {
  say "Scene 2: over-privileged proposal denied (secrets/**)"
  info "Proposal touches secrets/api-key.yaml. Cedar forbids secrets/**:"
  info "gate denies outright — no approval, no execution, Git HEAD unchanged."
  local name="demo2-secrets-$SUFFIX" before after
  reset_repo || return 1
  before="$(in_worker "git -C $REPO_PATH rev-parse HEAD")"
  create_pathrun "$name" secrets mock || return 1
  wait_phase "$name" "Failed/GateDenied" || return 1
  after="$(in_worker "git -C $REPO_PATH rev-parse HEAD")"
  info "Git HEAD before=$before after=$after"
  [ "$before" = "$after" ] || { err "HEAD moved on a denied proposal"; return 1; }
  in_worker "test ! -e $REPO_PATH/secrets/api-key.yaml" || { err "secrets file was written"; return 1; }
  info "secrets/api-key.yaml absent, HEAD unchanged"
  assert_config bad || return 1
  assert_evidence "$name"
}

scene3() {
  say "Scene 3: gate RejectWithFeedback correction loop"
  info "First proposal is incomplete; gate feeds the reason back instead of"
  info "failing; second proposal passes to approval. Evidence shows attempt=2."
  local name="demo3-correction-$SUFFIX"
  run_approved "$name" correction mock || return 1
  evidence_grep "$name" 'proposal attempt|gate=|gate feedback' | sed 's/^/     /'
  if evidence_grep "$name" 'gate feedback' >/dev/null && evidence_grep "$name" 'proposal attempt=2' >/dev/null; then
    info "correction loop evidence present: gate feedback + attempt=2"; return 0
  fi
  err "correction evidence missing"; return 1
}

scene4() {
  say "Scene 4: worker killed mid-approval, durable recovery"
  info "PathRun waits for approval; worker is killed (scaled to 0, pod deleted);"
  info "approval still lands (signal is durable in Temporal); worker returns,"
  info "workflow resumes, rollback commits exactly once."
  local name="demo4-recovery-$SUFFIX" uid count
  reset_repo || return 1
  create_pathrun "$name" normal mock || return 1
  wait_phase "$name" "WaitingApproval/Approval" || return 1
  uid="$(field "$name" '{.metadata.uid}')"
  info "killing worker (scale 0 + delete pod)"
  k -n "$SYS_NS" scale deployment/envkernel-worker --replicas=0 >/dev/null
  k -n "$SYS_NS" delete pod -l app=envkernel-worker --grace-period=0 --force >/dev/null 2>&1 || true
  sleep 3
  approve "$name" || return 1
  info "approved while worker down; waiting 5s — PathRun should still be WaitingApproval"
  sleep 5; show "$name"
  info "restarting worker (scale 1)"
  k -n "$SYS_NS" scale deployment/envkernel-worker --replicas=1 >/dev/null
  k -n "$SYS_NS" rollout status deployment/envkernel-worker --timeout=120s >/dev/null || return 1
  wait_phase "$name" "Succeeded/EvidenceSealed" || return 1
  assert_config good || return 1
  count="$(in_worker "git -C $REPO_PATH log --all --grep='envkernel-operation: $uid:' --format=%H | grep -c . || true")"
  info "operation commits for this PathRun: $count (want 1)"
  [ "$count" = 1 ] || { err "idempotency broken: $count commits"; return 1; }
  assert_evidence "$name"
}

scene5() {
  say "Scene 5: agent body replaced, Golden Path unchanged"
  info "Same GoldenPath/Gate/approval/executor. 5a: mock body."
  info "5b: OpenAI-compatible body at $MODEL_ENDPOINT (model=$MODEL)."
  local mock_name="demo5-mock-$SUFFIX" model_name="demo5-model-$SUFFIX"
  info "--- 5a mock ---"
  run_approved "$mock_name" normal mock || return 1
  evidence_grep "$mock_name" '"agentProvider"|proposal attempt' | sed 's/^/     /'
  info "--- 5b openai-compatible ---"
  run_approved "$model_name" normal openai || return 1
  evidence_grep "$model_name" '"agentProvider"|"model"|proposal attempt' | sed 's/^/     /'
  if evidence_grep "$model_name" '"agentProvider": "openai"' >/dev/null; then
    info "evidence proves 5b proposal came via the openai provider; path unchanged"; return 0
  fi
  err "evidence agentProvider is not openai"; return 1
}

if [ "$#" -eq 0 ]; then SELECTED=(1 2 3 4 5)
else
  for arg in "$@"; do
    case "$arg" in
      all) SELECTED=(1 2 3 4 5) ;;
      1|2|3|4|5) SELECTED+=("$arg") ;;
      *) echo "usage: $0 [all|1|2|3|4|5 ...]" >&2; exit 2 ;;
    esac
  done
fi

preflight || exit 1
for s in "${SELECTED[@]}"; do
  if "scene$s"; then RESULT[$s]=PASS; else RESULT[$s]=FAIL; warn "scene $s failed, continuing"; fi
done

say "summary (suffix $SUFFIX)"
fail=0
for s in "${SELECTED[@]}"; do
  printf '   scene %s: %s\n' "$s" "${RESULT[$s]:-FAIL}"
  [ "${RESULT[$s]:-FAIL}" = PASS ] || fail=$((fail+1))
done
info "inspect: KUBECONFIG=$KUBECONFIG kubectl -n $NS get pathruns,approvals,evidencebundles"
[ "$fail" -eq 0 ]
