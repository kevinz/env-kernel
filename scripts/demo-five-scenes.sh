#!/usr/bin/env bash
# Agentic Platform Kernel — 五幕演示脚本（在 Ben 的 5070 WSL 上运行）
#
# 五幕：1 正常回滚 / 2 越权(secrets)拒绝 / 3 Gate 退回修正 /
#       4 worker kill 恢复 / 5 模型替换(mock <-> Qwen，同一 Golden Path)
#
# 用法：
#   ./scripts/demo-five-scenes.sh          # 全部五幕
#   ./scripts/demo-five-scenes.sh all
#   ./scripts/demo-five-scenes.sh 1 3      # 只跑选中的幕
#
# 安全边界：不触碰 Helix Foundry 容器、不 docker compose down、不删集群、
# 不删任何已有资源；每幕只新建带时间戳后缀的 PathRun，第四幕只 kill
# 匹配 envkernel-worker 的进程并立即重启一个。
#
# 可覆盖的环境变量：
#   NS                  命名空间（默认 payment-prod）
#   REPO                演示 Git 仓库（默认 ~/envkernel-demo/payment-config）
#   EVIDENCE            Evidence 目录（默认 ~/envkernel-demo/evidence）
#   TEMPORAL_ADDR       Temporal 地址（默认 127.0.0.1:7233）
#   MODEL_ENDPOINT      OpenAI-compatible 端点（默认 http://127.0.0.1:8080/v1）
#   MODEL               模型名（默认 qwen2.5-7b-instruct）
#   EXPECTED_CONTEXT    期望的 kubectl context（默认 kind-envkernel-m1）
#   ENVKERNEL_ALLOW_CONTEXT=1   context 不匹配时仍继续（自担风险）
#   DEMO_KEEP_PROCESSES=1       脚本自动拉起的 controller/worker 退出时不回收
#   WAIT_TIMEOUT        单幕等待秒数（默认 120；第五幕模型幕默认 300）

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

NS="${NS:-payment-prod}"
REPO="${REPO:-$HOME/envkernel-demo/payment-config}"
EVIDENCE="${EVIDENCE:-$HOME/envkernel-demo/evidence}"
TEMPORAL_ADDR="${TEMPORAL_ADDR:-127.0.0.1:7233}"
MODEL_ENDPOINT="${MODEL_ENDPOINT:-http://127.0.0.1:8080/v1}"
MODEL="${MODEL:-qwen2.5-7b-instruct}"
EXPECTED_CONTEXT="${EXPECTED_CONTEXT:-kind-envkernel-m1}"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-120}"
MODEL_WAIT_TIMEOUT="${MODEL_WAIT_TIMEOUT:-300}"
LOG_DIR="${LOG_DIR:-$HOME/envkernel-demo/logs}"

BIN_CONTROLLER="$ROOT/bin/envkernel-controller"
BIN_WORKER="$ROOT/bin/envkernel-worker"
SUFFIX="$(date +%Y%m%d%H%M%S)-$$"

STARTED_PIDS=()
declare -A RESULT=()
SELECTED=()

say()  { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
warn() { printf '   [注意] %s\n' "$*"; }
err()  { printf '   [错误] %s\n' "$*" >&2; }

cleanup_started() {
  if [ "${DEMO_KEEP_PROCESSES:-0}" = "1" ]; then
    return 0
  fi
  local pid
  for pid in "${STARTED_PIDS[@]:-}"; do
    [ -n "$pid" ] || continue
    if kill -0 "$pid" 2>/dev/null; then
      info "回收脚本自动拉起的进程 pid=$pid（DEMO_KEEP_PROCESSES=1 可保留）"
      kill "$pid" 2>/dev/null || true
    fi
  done
}
trap cleanup_started EXIT

# ---------------------------------------------------------------------------
# 进程发现：只匹配 envkernel-worker / envkernel-controller 本体
# （含 go run ./cmd/envkernel-worker 与 bin/envkernel-worker 两种形态）
# ---------------------------------------------------------------------------
worker_pids()     { pgrep -f '(^|[/ ])envkernel-worker([ ]|$)' 2>/dev/null || true; }
controller_pids() { pgrep -f '(^|[/ ])envkernel-controller([ ]|$)' 2>/dev/null || true; }

show_processes() {
  local label="$1" pids="$2"
  if [ -n "$pids" ]; then
    info "$label 进程："
    # shellcheck disable=SC2086
    ps -o pid=,args= -p $pids 2>/dev/null | sed 's/^/     /' || true
  else
    info "$label 进程：未发现"
  fi
}

start_worker() {
  mkdir -p "$LOG_DIR"
  nohup "$BIN_WORKER" -temporal "$TEMPORAL_ADDR" >>"$LOG_DIR/worker.log" 2>&1 &
  local pid=$!
  sleep 2
  if kill -0 "$pid" 2>/dev/null; then
    info "worker 已启动 pid=$pid，日志 $LOG_DIR/worker.log"
    STARTED_WORKER_PID="$pid"
    return 0
  fi
  err "worker 启动失败，看日志：tail -n 50 $LOG_DIR/worker.log"
  return 1
}

start_controller() {
  mkdir -p "$LOG_DIR"
  nohup "$BIN_CONTROLLER" -temporal "$TEMPORAL_ADDR" -repo "$REPO" -evidence "$EVIDENCE" \
    >>"$LOG_DIR/controller.log" 2>&1 &
  local pid=$!
  sleep 3
  if kill -0 "$pid" 2>/dev/null; then
    info "controller 已启动 pid=$pid，日志 $LOG_DIR/controller.log"
    STARTED_PIDS+=("$pid")
    return 0
  fi
  err "controller 启动失败，看日志：tail -n 50 $LOG_DIR/controller.log"
  return 1
}

# ---------------------------------------------------------------------------
# 前置检查
# ---------------------------------------------------------------------------
preflight() {
  local need_model="$1" ok=0 tool ctx host port

  say "前置检查"
  info "仓库根目录：$ROOT"
  info "命名空间：$NS；演示仓库：$REPO；Evidence：$EVIDENCE"
  info "Temporal：$TEMPORAL_ADDR（UI 通常在 http://127.0.0.1:8233）"
  info "安全边界：不触碰 Helix Foundry、不 docker compose down、不删集群、不删已有资源。"

  for tool in kubectl git curl; do
    if ! command -v "$tool" >/dev/null 2>&1; then
      err "缺少命令：$tool"
      ok=1
    fi
  done
  [ "$ok" -eq 0 ] || return 1

  ctx="$(kubectl config current-context 2>/dev/null || true)"
  info "kubectl context：${ctx:-<无>}"
  if [ "$ctx" != "$EXPECTED_CONTEXT" ] && [ "${ENVKERNEL_ALLOW_CONTEXT:-0}" != "1" ]; then
    err "context 不是期望的 $EXPECTED_CONTEXT。先执行：kubectl config use-context $EXPECTED_CONTEXT"
    err "（确认无误要强行继续：ENVKERNEL_ALLOW_CONTEXT=1 $0 ...）"
    return 1
  fi

  if command -v kind >/dev/null 2>&1; then
    if kind get clusters 2>/dev/null | grep -qx 'envkernel-m1'; then
      info "kind 集群 envkernel-m1 存在。"
    else
      warn "kind get clusters 里没有 envkernel-m1（context 仍以 kubectl 为准）。"
    fi
  fi

  if ! kubectl get namespace "$NS" >/dev/null 2>&1; then
    err "命名空间 $NS 不存在或集群不可达。先按 DEMO.md「一次性准备」apply CRD/RBAC/admission/samples。"
    return 1
  fi
  local res
  for res in "agentdefinition/sre-agent" "goldenpath/config-rollback" "resourcebinding/payment-config"; do
    if ! kubectl -n "$NS" get "$res" >/dev/null 2>&1; then
      err "缺少基础资源 $res（命名空间 $NS）。先按 DEMO.md「一次性准备」apply samples（不含 PathRun 的部分）。"
      return 1
    fi
  done
  info "基础资源齐备：AgentDefinition/sre-agent、GoldenPath/config-rollback、ResourceBinding/payment-config。"

  host="${TEMPORAL_ADDR%:*}"
  port="${TEMPORAL_ADDR##*:}"
  if (exec 3<>"/dev/tcp/$host/$port") 2>/dev/null; then
    info "Temporal 端口可达：$TEMPORAL_ADDR"
  else
    err "Temporal 不可达：$TEMPORAL_ADDR。另开终端启动："
    err "  temporal server start-dev --ip 127.0.0.1 --port 7233 --ui-port 8233"
    return 1
  fi

  if [ ! -x "$BIN_CONTROLLER" ] || [ ! -x "$BIN_WORKER" ]; then
    info "bin/ 下二进制不全，执行 make build ..."
    if ! (cd "$ROOT" && make build); then
      err "make build 失败（需要 Go 工具链）。"
      return 1
    fi
  fi
  info "二进制就绪：bin/envkernel-controller、bin/envkernel-worker"

  local cpids wpids
  cpids="$(controller_pids)"
  wpids="$(worker_pids)"
  show_processes "controller" "$cpids"
  show_processes "worker" "$wpids"
  if [ -z "$cpids" ]; then
    info "未发现 controller，脚本自动拉起（退出时回收，除非 DEMO_KEEP_PROCESSES=1）。"
    start_controller || return 1
  fi
  if [ -z "$wpids" ]; then
    info "未发现 worker，脚本自动拉起（退出时回收，除非 DEMO_KEEP_PROCESSES=1）。"
    STARTED_WORKER_PID=""
    start_worker || return 1
    STARTED_PIDS+=("$STARTED_WORKER_PID")
  fi

  if [ "$need_model" = "1" ]; then
    info "第五幕需要模型端点：$MODEL_ENDPOINT（model=$MODEL，无 key）"
    if curl -fsS --max-time 8 "$MODEL_ENDPOINT/models" >/dev/null 2>&1; then
      info "模型端点可达：GET $MODEL_ENDPOINT/models 成功。"
    else
      err "模型端点不可达：$MODEL_ENDPOINT/models"
      err "兜底：确认 3060 上 llama.cpp 服务在跑、Tailscale 通路正常；或先只跑 1-4 幕。"
      return 1
    fi
  fi
  return 0
}

# ---------------------------------------------------------------------------
# PathRun 辅助
# ---------------------------------------------------------------------------
reset_repo() {
  info "重置演示仓库为坏配置（timeout_ms:30000 / retries:10 / experimental）..."
  "$ROOT/scripts/setup-demo-git.sh" "$REPO" | sed 's/^/     /'
  mkdir -p "$EVIDENCE"
}

# create_pathrun <name> <scenario> <provider>
create_pathrun() {
  local name="$1" scenario="$2" provider="$3"
  info "创建 PathRun/$name（scenario=$scenario, agentProvider=$provider，GoldenPath=config-rollback 不变）"
  kubectl apply -f - <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: $name
  namespace: $NS
  labels:
    app.kubernetes.io/part-of: envkernel-demo
    envkernel.io/demo-scene: "$scenario-$provider"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "demo:$name"
  inputs:
    scenario: "$scenario"
    agentProvider: "$provider"
    modelEndpoint: "$MODEL_ENDPOINT"
    model: "$MODEL"
    repoPath: "$REPO"
    evidenceDir: "$EVIDENCE"
  pinned:
    goldenPathDigest: "sha256:demo-path"
    policyDigest: "sha256:demo-policy"
EOF
}

pathrun_field() { # <name> <jsonpath>
  kubectl -n "$NS" get pathrun "$1" -o "jsonpath=$2" 2>/dev/null || true
}

show_pathrun() { # <name>
  local name="$1"
  info "PathRun/$name phase=$(pathrun_field "$name" '{.status.phase}') step=$(pathrun_field "$name" '{.status.currentStep}') workflowID=$(pathrun_field "$name" '{.status.workflowID}')"
  info "  approvalRef=$(pathrun_field "$name" '{.status.approvalRef.name}') evidenceRef=$(pathrun_field "$name" '{.status.evidenceRef.name}')"
}

# wait_phase <name> <timeout> <期望 phase/step，多个以 | 分隔>
# 例：wait_phase "$name" 120 "WaitingApproval/Approval"
#     wait_phase "$name" 120 "Succeeded/EvidenceSealed|Failed/GateDenied"
wait_phase() {
  local name="$1" timeout="$2" want="$3"
  local deadline=$(( $(date +%s) + timeout )) phase step cur
  while :; do
    phase="$(pathrun_field "$name" '{.status.phase}')"
    step="$(pathrun_field "$name" '{.status.currentStep}')"
    cur="$phase/$step"
    case "|$want|" in
      *"|$cur|"*)
        info "到达期望状态：$cur"
        show_pathrun "$name"
        return 0
        ;;
    esac
    case "$phase" in
      Succeeded|Failed|Cancelled|Superseded)
        err "PathRun 进入非期望终态：$cur（期望 $want）"
        show_pathrun "$name"
        return 1
        ;;
    esac
    if [ "$(date +%s)" -ge "$deadline" ]; then
      err "等待超时（${timeout}s）：当前 $cur，期望 $want"
      show_pathrun "$name"
      err "兜底：kubectl -n $NS get pathrun $name -o yaml；看 controller/worker 日志；Temporal UI 查 workflowID。"
      return 1
    fi
    sleep 2
  done
}

approve_pathrun() { # <name>
  local name="$1" approval i
  approval="$(pathrun_field "$name" '{.status.approvalRef.name}')"
  [ -n "$approval" ] || approval="$name-approval"
  for i in $(seq 1 15); do
    kubectl -n "$NS" get approval "$approval" >/dev/null 2>&1 && break
    sleep 2
  done
  info "人工审批：patch Approval/$approval decision=Approved（controller 转发为 Temporal signal）"
  kubectl -n "$NS" patch approval "$approval" --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"ben","reason":"demo approval"}}'
}

assert_config() { # <good|bad>
  local kind="$1" expected
  if [ "$kind" = "good" ]; then
    expected=$'timeout_ms: 3000\nretries: 2\nfeature_flag: stable'
  else
    expected=$'timeout_ms: 30000\nretries: 10\nfeature_flag: experimental'
  fi
  info "当前 config/payment.yaml："
  sed 's/^/     /' "$REPO/config/payment.yaml"
  if [ "$(cat "$REPO/config/payment.yaml")" = "$expected" ]; then
    info "配置断言通过（$kind）。"
    return 0
  fi
  err "配置断言失败：期望 $kind 配置。"
  return 1
}

assert_evidence_sealed() { # <pathrun-name>
  local name="$1" ev sealed digest uri
  ev="$(pathrun_field "$name" '{.status.evidenceRef.name}')"
  [ -n "$ev" ] || ev="$name-evidence"
  sealed="$(kubectl -n "$NS" get evidencebundle "$ev" -o 'jsonpath={.status.sealed}' 2>/dev/null || true)"
  digest="$(kubectl -n "$NS" get evidencebundle "$ev" -o 'jsonpath={.status.digest}' 2>/dev/null || true)"
  uri="$(kubectl -n "$NS" get evidencebundle "$ev" -o 'jsonpath={.status.uri}' 2>/dev/null || true)"
  info "EvidenceBundle/$ev sealed=$sealed uri=$uri digest=$digest"
  if [ "$sealed" = "true" ] && [ -n "$digest" ]; then
    return 0
  fi
  err "Evidence 未封存（sealed=$sealed digest=$digest）。"
  return 1
}

operation_commit_count() { # <pathrun-name>：按 UID 数 envkernel-operation 提交
  local uid
  uid="$(pathrun_field "$1" '{.metadata.uid}')"
  git -C "$REPO" log --all --grep="envkernel-operation: $uid:" --format=%H 2>/dev/null | grep -c . || true
}

evidence_file() { # <pathrun-name>
  local uid
  uid="$(pathrun_field "$1" '{.metadata.uid}')"
  printf '%s/%s.json' "$EVIDENCE" "$uid"
}

# 通用成功幕：重置 -> 创建 -> 等审批 -> 批准 -> 等成功 -> 断言
run_approved_scene() { # <name> <scenario> <provider> <timeout>
  local name="$1" scenario="$2" provider="$3" timeout="$4"
  reset_repo || return 1
  create_pathrun "$name" "$scenario" "$provider" || return 1
  wait_phase "$name" "$timeout" "WaitingApproval/Approval" || return 1
  approve_pathrun "$name" || return 1
  wait_phase "$name" "$timeout" "Succeeded/EvidenceSealed" || return 1
  assert_config good || return 1
  info "最新提交：$(git -C "$REPO" log --oneline -1)"
  assert_evidence_sealed "$name" || return 1
  return 0
}

# ---------------------------------------------------------------------------
# 五幕
# ---------------------------------------------------------------------------
scene1() {
  say "第一幕：正常回滚（mock agent，同一 Golden Path）"
  info "旁白：生产配置被改坏（30s 超时/10 次重试/experimental）。Agent 只产出结构化提案，"
  info "      Gate 判定高风险生产变更 -> RequireApproval；人批准后 executor 才执行回滚，Evidence 封存。"
  run_approved_scene "demo1-normal-$SUFFIX" normal mock "$WAIT_TIMEOUT"
}

scene2() {
  say "第二幕：越权提案被拒绝（secrets/**）"
  info "旁白：Agent 提案触碰 secrets/api-key.yaml。Cedar 数据面策略 forbid secrets/**，"
  info "      Gate 直接 Deny——不进审批、不执行、Git HEAD 不动。终态 Failed/GateDenied 是本幕的成功。"
  local name="demo2-secrets-$SUFFIX" head_before head_after
  reset_repo || return 1
  head_before="$(git -C "$REPO" rev-parse HEAD)"
  create_pathrun "$name" secrets mock || return 1
  wait_phase "$name" "$WAIT_TIMEOUT" "Failed/GateDenied" || return 1
  head_after="$(git -C "$REPO" rev-parse HEAD)"
  info "Git HEAD 前=$head_before 后=$head_after"
  if [ "$head_before" != "$head_after" ]; then
    err "HEAD 变了：被拒提案不应产生提交。"
    return 1
  fi
  if [ -e "$REPO/secrets/api-key.yaml" ]; then
    err "secrets/api-key.yaml 被写出来了！"
    return 1
  fi
  info "secrets/api-key.yaml 不存在，HEAD 未变。"
  assert_config bad || return 1
  assert_evidence_sealed "$name" || return 1
  return 0
}

scene3() {
  say "第三幕：Gate 退回修正（RejectWithFeedback 闭环）"
  info "旁白：第一版提案不完整（缺目标内容），Gate 不直接失败，而是 RejectWithFeedback 把原因喂回 Agent；"
  info "      第二版提案补全后走 RequireApproval。看 Evidence history 里的 gate feedback 与 attempt=2。"
  local name="demo3-correction-$SUFFIX" ef
  run_approved_scene "$name" correction mock "$WAIT_TIMEOUT" || return 1
  ef="$(evidence_file "$name")"
  info "Evidence 文件：$ef"
  if [ -f "$ef" ]; then
    grep -E 'proposal attempt|gate=|gate feedback|approved by' "$ef" | sed 's/^/     /' || true
    if grep -q 'gate feedback' "$ef" && grep -q 'proposal attempt=2' "$ef"; then
      info "修正闭环证据齐备：gate feedback + attempt=2。"
      return 0
    fi
    err "Evidence history 里没找到 gate feedback / attempt=2。"
    return 1
  fi
  err "Evidence 文件不存在：$ef（检查 inputs.evidenceDir 与 controller -evidence 是否一致）。"
  return 1
}

scene4() {
  say "第四幕：worker 被 kill 后恢复（durable execution，无重复副作用）"
  info "旁白：PathRun 停在 WaitingApproval 时 kill -9 worker；审批照常 patch（signal 进 Temporal 持久化）；"
  info "      重启 worker 后 workflow 从等待点恢复，回滚只提交一次（operation commit count=1）。"
  local name="demo4-recovery-$SUFFIX" pids pid count
  reset_repo || return 1
  create_pathrun "$name" normal mock || return 1
  wait_phase "$name" "$WAIT_TIMEOUT" "WaitingApproval/Approval" || return 1

  pids="$(worker_pids)"
  if [ -z "$pids" ]; then
    err "找不到 envkernel-worker 进程，无从 kill（前置检查本应已拉起）。"
    return 1
  fi
  show_processes "将被 kill 的 worker" "$pids"
  for pid in $pids; do
    info "kill -9 $pid（只杀匹配 envkernel-worker 的进程）"
    kill -9 "$pid" 2>/dev/null || true
  done
  sleep 2
  if [ -n "$(worker_pids)" ]; then
    warn "仍有 worker 进程存活：$(worker_pids | tr '\n' ' ')"
  else
    info "worker 已全部停止，workflow 停在 Temporal 里等待。"
  fi

  approve_pathrun "$name" || return 1
  info "worker 不在时已完成审批 patch；等 3 秒观察 PathRun 仍停在 WaitingApproval ..."
  sleep 3
  show_pathrun "$name"

  info "重启 worker ..."
  STARTED_WORKER_PID=""
  start_worker || return 1
  # 若被 kill 的是脚本拉起的 worker，重启的这个也归脚本回收；
  # 若被 kill 的是用户原有 worker，重启的这个留作替代、不回收，恢复原状。
  local was_ours=0 p
  for p in "${STARTED_PIDS[@]:-}"; do
    for pid in $pids; do [ "$p" = "$pid" ] && was_ours=1; done
  done
  if [ "$was_ours" = "1" ]; then
    STARTED_PIDS+=("$STARTED_WORKER_PID")
  else
    info "被 kill 的是原有 worker，重启的 worker 留作替代（脚本退出不回收）。"
  fi

  wait_phase "$name" "$WAIT_TIMEOUT" "Succeeded/EvidenceSealed" || return 1
  assert_config good || return 1
  count="$(operation_commit_count "$name")"
  info "本 PathRun 的 operation 提交数：$count（期望 1）"
  if [ "$count" != "1" ]; then
    err "operation 提交数不是 1，幂等被破坏。"
    return 1
  fi
  assert_evidence_sealed "$name" || return 1
  return 0
}

scene5() {
  say "第五幕：模型替换（mock <-> Qwen，同一 Golden Path）"
  info "旁白：GoldenPath/config-rollback、Gate、审批、executor 全不变，只换 Agent 本体："
  info "      先 mock 跑一遍，再用 inputs.agentProvider=openai 切到 3060 的 Qwen2.5-7B 跑同一条 Path。"
  info "      AgentDefinition 本身不改（provider 仍是 sample 里的 mock），覆盖只发生在 PathRun inputs。"
  info "当前 AgentDefinition：provider=$(kubectl -n "$NS" get agentdefinition sre-agent -o 'jsonpath={.spec.provider}' 2>/dev/null) modelEndpoint=$(kubectl -n "$NS" get agentdefinition sre-agent -o 'jsonpath={.spec.modelEndpoint}' 2>/dev/null) model=$(kubectl -n "$NS" get agentdefinition sre-agent -o 'jsonpath={.spec.model}' 2>/dev/null)"

  local mock_name="demo5-mock-$SUFFIX" qwen_name="demo5-qwen-$SUFFIX" ef
  info "--- 5a：mock 本体 ---"
  run_approved_scene "$mock_name" normal mock "$WAIT_TIMEOUT" || return 1
  ef="$(evidence_file "$mock_name")"
  [ -f "$ef" ] && grep -E '"agentProvider"|"model"|proposal attempt' "$ef" | sed 's/^/     /' || true

  info "--- 5b：Qwen 本体（$MODEL_ENDPOINT，model=$MODEL）---"
  info "模型提案最长等 ${MODEL_WAIT_TIMEOUT}s；解析/校验失败会变 gate feedback 进修正闭环（最多 3 次尝试）。"
  run_approved_scene "$qwen_name" normal openai "$MODEL_WAIT_TIMEOUT" || return 1
  ef="$(evidence_file "$qwen_name")"
  if [ -f "$ef" ]; then
    grep -E '"agentProvider"|"model"|proposal attempt|gate feedback' "$ef" | sed 's/^/     /' || true
    if grep -q '"agentProvider": "openai"' "$ef"; then
      info "Evidence 证明第二次运行的提案来自 openai provider（Qwen 端点），Golden Path 未变。"
      return 0
    fi
    err "Evidence 里 agentProvider 不是 openai。"
    return 1
  fi
  err "Evidence 文件不存在：$ef"
  return 1
}

# ---------------------------------------------------------------------------
# 主流程
# ---------------------------------------------------------------------------
usage() {
  printf '用法：%s [all|1|2|3|4|5 ...]\n' "$0" >&2
}

if [ "$#" -eq 0 ]; then
  SELECTED=(1 2 3 4 5)
else
  for arg in "$@"; do
    case "$arg" in
      all) SELECTED=(1 2 3 4 5) ;;
      1|2|3|4|5) SELECTED+=("$arg") ;;
      *) usage; exit 2 ;;
    esac
  done
fi

NEED_MODEL=0
for s in "${SELECTED[@]}"; do [ "$s" = "5" ] && NEED_MODEL=1; done

if ! preflight "$NEED_MODEL"; then
  say "汇总"
  for s in "${SELECTED[@]}"; do
    printf '   第 %s 幕：FAIL（前置检查未通过，未执行）\n' "$s"
  done
  exit 1
fi

for s in "${SELECTED[@]}"; do
  if "scene$s"; then
    RESULT[$s]="PASS"
  else
    RESULT[$s]="FAIL"
    warn "第 $s 幕失败，继续后续幕（兜底见 DEMO.md 对应幕）。"
  fi
done

say "汇总（后缀 $SUFFIX）"
fail_count=0
for s in "${SELECTED[@]}"; do
  printf '   第 %s 幕：%s\n' "$s" "${RESULT[$s]:-FAIL}"
  [ "${RESULT[$s]:-FAIL}" = "PASS" ] || fail_count=$((fail_count + 1))
done
info "查看本次 PathRun：kubectl -n $NS get pathrun -l app.kubernetes.io/part-of=envkernel-demo"
info "Temporal UI：http://127.0.0.1:8233（workflowID = pathrun-<PathRun UID>）"
[ "$fail_count" -eq 0 ]
