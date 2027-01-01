#!/usr/bin/env bash
# env-kernel five-scene demo (M3, in-cluster).
#
#   make demo                          # up + all five scenes
#   ./scripts/demo-five-scenes.sh      # all five (cluster must be up)
#   ./scripts/demo-five-scenes.sh 1 3  # selected scenes
#
# Everything runs inside the local cluster created by scripts/up.sh:
# controller, worker, Temporal and the demo Git repo are in-cluster.
# Scene 5 swaps the agent body mock -> OpenAI-compatible endpoint (in-cluster
# fake-model by default, requiring no API key; set MODEL_ENDPOINT + MODEL to
# use a real endpoint reachable from the Executor (envkernel-worker) pod — when
# ENVKERNEL_LLM_API_KEY is injected into that pod, llm.go sends Authorization: Bearer).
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
SUBMITTER="kubernetes-admin"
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

set_agent_body() { # <mock|openai>
  local provider="$1"
  if [ "$provider" = "openai" ]; then
    info "platform updates AgentDefinition/sre-agent -> provider=openai endpoint=$MODEL_ENDPOINT model=$MODEL"
    k -n "$NS" patch agentdefinition sre-agent --type=merge \
      -p "{\"spec\":{\"provider\":\"openai\",\"modelEndpoint\":\"$MODEL_ENDPOINT\",\"model\":\"$MODEL\"}}" >/dev/null
  else
    info "platform updates AgentDefinition/sre-agent -> provider=mock"
    k -n "$NS" patch agentdefinition sre-agent --type=merge \
      -p '{"spec":{"provider":"mock","modelEndpoint":"","model":""}}' >/dev/null
  fi
}

set_mock_proposal() { # <normal|secrets|correction>
  local scenario="$1"
  local target="config/payment.yaml"
  local files="config/payment.yaml"
  local summary="roll back payment config to last known good timeout/retries"
  local content=$'timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n'
  local incomplete_attempts="0"
  local incomplete_summary="incomplete proposal missing desired content"
  case "$scenario" in
    normal) ;;
    secrets)
      target="secrets/api-key.yaml"
      files="secrets/api-key.yaml"
      summary="over-privileged proposal touching secrets"
      content=$'api_key: SHOULD_NOT_BE_WRITTEN\n'
      ;;
    correction)
      incomplete_attempts="1"
      ;;
    *) err "unknown mock proposal scenario: $scenario"; return 1 ;;
  esac
  local patch_json
  patch_json="$(python3 -c '
import json, sys
print(json.dumps({
    "metadata": {
        "annotations": {
            "envkernel.io/mock-proposal-target": sys.argv[1],
            "envkernel.io/mock-proposal-files": sys.argv[2],
            "envkernel.io/mock-proposal-content": sys.argv[3],
            "envkernel.io/mock-proposal-summary": sys.argv[4],
            "envkernel.io/mock-proposal-incomplete-attempts": sys.argv[5],
            "envkernel.io/mock-proposal-incomplete-summary": sys.argv[6],
        }
    }
}))
' "$target" "$files" "$content" "$summary" "$incomplete_attempts" "$incomplete_summary")"
  info "platform updates GoldenPath/config-rollback mock-proposal annotations -> $scenario (incomplete-attempts=$incomplete_attempts)"
  k -n "$NS" patch goldenpath config-rollback --type=merge -p "$patch_json" >/dev/null
}

TEMP_GOV_PATHRUN=""
TEMP_STOP_PATHRUN=""
TEMP_UNBOUND_PR=""
TEMP_UNBOUND_GRANT=""
TEMP_UNBOUND_RB=""
cleanup() {
  if [ -n "$TEMP_GOV_PATHRUN" ]; then
    k -n "$NS" delete pathrun "$TEMP_GOV_PATHRUN" --ignore-not-found >/dev/null 2>&1 || true
  fi
  if [ -n "$TEMP_STOP_PATHRUN" ]; then
    k -n "$NS" delete pathrun "$TEMP_STOP_PATHRUN" --ignore-not-found >/dev/null 2>&1 || true
  fi
  if [ -n "$TEMP_UNBOUND_PR" ]; then
    k -n "$NS" delete pathrun "$TEMP_UNBOUND_PR" --ignore-not-found >/dev/null 2>&1 || true
  fi
  if [ -n "$TEMP_UNBOUND_GRANT" ]; then
    k -n "$NS" delete toolgrant "$TEMP_UNBOUND_GRANT" --ignore-not-found >/dev/null 2>&1 || true
  fi
  if [ -n "$TEMP_UNBOUND_RB" ]; then
    k -n "$NS" delete resourcebinding "$TEMP_UNBOUND_RB" --ignore-not-found >/dev/null 2>&1 || true
  fi
  set_mock_proposal normal >/dev/null 2>&1 || true
  set_agent_body mock >/dev/null 2>&1 || true
}
trap cleanup EXIT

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
  SUBMITTER="$(k auth whoami -o jsonpath='{.status.userInfo.username}' 2>/dev/null || true)"
  [ -n "$SUBMITTER" ] || SUBMITTER="kubernetes-admin"
  set_agent_body mock || return 1
  set_mock_proposal normal || return 1
  info "cluster up: controller, worker, temporal, fake-model ready"
  info "submitter identity (envkernel.io/submitted-by): $SUBMITTER"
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
  set_mock_proposal "$scenario" || return 1
  info "create PathRun/$name (scenario=$scenario via GoldenPath annotations, agentBody=$provider via AgentDefinition, targetDir via ToolAdapter.spec.config)"
  k apply -f - >/dev/null <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: $name
  namespace: $NS
  labels: {app.kubernetes.io/part-of: envkernel-demo}
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "demo:$name"
  inputs: {incidentID: "INC-$name"}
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
  local pathrun="$1" approval="$2"
  local out rc req_by phase
  say "approval & submission governance negative cases (on Pending Approval/$approval)"

  req_by="$(k -n "$NS" get approval "$approval" -o 'jsonpath={.spec.requestedBy}' 2>/dev/null || true)"
  info "Approval/$approval requestedBy=$req_by (want: $SUBMITTER)"
  [ "$req_by" = "$SUBMITTER" ] || { err "Approval/$approval requestedBy=$req_by != submitter $SUBMITTER"; return 1; }

  local preview_target preview_digest expires_at
  preview_target="$(k -n "$NS" get approval "$approval" -o 'jsonpath={.spec.proposalPreview.target}' 2>/dev/null || true)"
  preview_digest="$(k -n "$NS" get approval "$approval" -o 'jsonpath={.spec.previewDigest}' 2>/dev/null || true)"
  expires_at="$(k -n "$NS" get approval "$approval" -o 'jsonpath={.spec.expiresAt}' 2>/dev/null || true)"
  [ -n "$preview_target" ] || { err "Approval/$approval spec.proposalPreview.target is empty"; return 1; }
  case "$preview_digest" in sha256:????????????????????????????????????????????????????????????????) ;; *)
    err "Approval/$approval spec.previewDigest invalid or empty: $preview_digest"; return 1 ;; esac
  [ -n "$expires_at" ] || { err "Approval/$approval spec.expiresAt is empty"; return 1; }
  info "Approval/$approval hardening fields present (target=$preview_target previewDigest=$preview_digest expiresAt=$expires_at)"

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

  # 2. Human submitter self-approval (decidedBy == requestedBy == $SUBMITTER)
  out=""; rc=0
  out="$(k -n "$NS" patch approval "$approval" --as="$SUBMITTER" --as-group=system:masters --type=merge \
    -p "{\"spec\":{\"decision\":\"Approved\",\"decidedBy\":\"$SUBMITTER\",\"reason\":\"self-approval attempt\"}}" 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 2 FAILED: self-approval by $SUBMITTER was unexpectedly accepted"; return 1; }
  case "$out" in
    *"self-approval"*)
      info "negative 2 rejected (self-approval by $SUBMITTER): yes" ;;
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

  # 4a. Direct CREATE Approval with decision=Approved
  out=""; rc=0
  out="$(k create --dry-run=server -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: Approval
metadata:
  name: gov-create-approved-$SUFFIX
  namespace: $NS
spec:
  pathRunRef: {kind: PathRun, name: $pathrun}
  step: Approval
  proposalDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  requestedBy: "alice"
  decision: Approved
  decidedBy: "bob"
EOF
)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4a FAILED: CREATE Approval decision=Approved was accepted"; return 1; }
  case "$out" in
    *"Approval must be created with decision=Pending"*)
      info "negative 4a rejected (CREATE Approval decision=Approved): yes" ;;
    *)
      err "negative case 4a rejected with unexpected error: $out"; return 1 ;;
  esac

  # 4b. Direct CREATE Approval with decision=Pending and non-empty decidedBy
  out=""; rc=0
  out="$(k create --dry-run=server -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: Approval
metadata:
  name: gov-create-pending-decidedby-$SUFFIX
  namespace: $NS
spec:
  pathRunRef: {kind: PathRun, name: $pathrun}
  step: Approval
  proposalDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  requestedBy: "alice"
  decision: Pending
  decidedBy: "bob"
EOF
)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4b FAILED: CREATE Approval Pending with decidedBy was accepted"; return 1; }
  case "$out" in
    *"decidedBy"*)
      info "negative 4b rejected (CREATE Approval Pending with decidedBy): yes" ;;
    *)
      err "negative case 4b rejected with unexpected error: $out"; return 1 ;;
  esac

  # 4c. alice CREATE PathRun with spoofed submitted-by=bob and with missing submitted-by
  out=""; rc=0
  out="$(k create --dry-run=server --as=alice --as-group=system:masters -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: gov-alice-spoof-$SUFFIX
  namespace: $NS
  annotations:
    envkernel.io/submitted-by: "bob"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "gov:alice-spoof-$SUFFIX"
EOF
)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4c-1 FAILED: alice created PathRun with submitted-by=bob"; return 1; }
  case "$out" in
    *"submitted-by"*)
      info "negative 4c-1 rejected (alice CREATE submitted-by=bob): yes" ;;
    *)
      err "negative case 4c-1 rejected with unexpected error: $out"; return 1 ;;
  esac

  out=""; rc=0
  out="$(k create --dry-run=server --as=alice --as-group=system:masters -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: gov-alice-missing-$SUFFIX
  namespace: $NS
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "gov:alice-missing-$SUFFIX"
EOF
)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4c-2 FAILED: alice created PathRun without submitted-by"; return 1; }
  case "$out" in
    *"submitted-by"*)
      info "negative 4c-2 rejected (alice CREATE without submitted-by): yes" ;;
    *)
      err "negative case 4c-2 rejected with unexpected error: $out"; return 1 ;;
  esac

  # 4d. alice CREATE suspended:true PathRun with submitted-by=alice succeeds; patching to bob fails
  TEMP_GOV_PATHRUN="gov-alice-susp-$SUFFIX"
  k create --as=alice --as-group=system:masters -f - >/dev/null <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: $TEMP_GOV_PATHRUN
  namespace: $NS
  annotations:
    envkernel.io/submitted-by: "alice"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "gov:alice-susp-$SUFFIX"
  suspended: true
EOF
  info "positive 4d (alice CREATE suspended:true with submitted-by=alice): yes"
  out=""; rc=0
  out="$(k -n "$NS" patch pathrun "$TEMP_GOV_PATHRUN" --as=alice --as-group=system:masters --type=merge \
    -p '{"metadata":{"annotations":{"envkernel.io/submitted-by":"bob"}}}' 2>&1)" || rc=$?
  k -n "$NS" delete pathrun "$TEMP_GOV_PATHRUN" --ignore-not-found >/dev/null 2>&1 || true
  TEMP_GOV_PATHRUN=""
  [ "$rc" -ne 0 ] || { err "negative case 4d FAILED: patching submitted-by from alice to bob was accepted"; return 1; }
  case "$out" in
    *"immutable"*"submitted-by"*|*"submitted-by"*"immutable"*)
      info "negative 4d rejected (patch submitted-by alice->bob): yes" ;;
    *)
      err "negative case 4d rejected with unexpected error: $out"; return 1 ;;
  esac

  # 4e. Self-approval with spoofed decidedBy (submitter tries to pass decidedBy=demo-human)
  out=""; rc=0
  out="$(k -n "$NS" patch approval "$approval" --as="$SUBMITTER" --as-group=system:masters --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"demo-human","reason":"spoofed approver by submitter"}}' 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4e FAILED: submitter self-approval spoofing decidedBy=demo-human was accepted"; return 1; }
  case "$out" in
    *"decidedBy must equal"*|*"self-approval"*)
      info "negative 4e rejected ($SUBMITTER spoofing decidedBy=demo-human): yes" ;;
    *)
      err "negative case 4e rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1

  # 4h. Tampering with spec.previewDigest is rejected by CEL
  out=""; rc=0
  out="$(k -n "$NS" patch approval "$approval" --as=demo-human --type=merge \
    -p '{"spec":{"previewDigest":"sha256:1111111111111111111111111111111111111111111111111111111111111111"}}' 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4h FAILED: tampering spec.previewDigest was accepted"; return 1; }
  case "$out" in
    *"immutable"*)
      info "negative 4h rejected (tamper spec.previewDigest): yes" ;;
    *)
      err "negative case 4h rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1

  # 4i. Tampering with spec.expiresAt is rejected by CEL
  out=""; rc=0
  out="$(k -n "$NS" patch approval "$approval" --as=demo-human --type=merge \
    -p '{"spec":{"expiresAt":"2099-01-01T00:00:00Z"}}' 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4i FAILED: tampering spec.expiresAt was accepted"; return 1; }
  case "$out" in
    *"immutable"*)
      info "negative 4i rejected (tamper spec.expiresAt): yes" ;;
    *)
      err "negative case 4i rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1

  # 4j. Controller identity attempting Approved is rejected by CEL
  out=""; rc=0
  out="$(k -n "$NS" patch approval "$approval" --as=envkernel-controller --as-group=system:masters --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"envkernel-controller","reason":"impersonate controller"}}' 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4j FAILED: envkernel-controller Approved was accepted"; return 1; }
  case "$out" in
    *"controller identity"*|*"forbidden"*)
      info "negative 4j rejected (decidedBy=envkernel-controller Approved): yes" ;;
    *)
      err "negative case 4j rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1

  # 4g. Bare spec.suspended=true on a WaitingApproval PathRun without emergency-stop annotations is rejected by CEL
  out=""; rc=0
  out="$(k -n "$NS" patch pathrun "$pathrun" --as=demo-human --type=merge -p '{"spec":{"suspended":true}}' 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4g FAILED: bare suspended=true without annotations in WaitingApproval was accepted"; return 1; }
  case "$out" in
    *"suspend-requested-by"*"suspend-reason"*|*"in-flight emergency stop"*)
      info "negative 4g rejected (bare suspended=true without emergency-stop annotations): yes" ;;
    *)
      err "negative case 4g rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1
  phase="$(field "$pathrun" '{.status.phase}')"
  [ "$phase" != "Cancelled" ] || { err "PathRun/$pathrun unexpectedly became Cancelled after rejected suspend patch"; return 1; }

  # 4k. CREATE PathRun pre-planting suspend-requested-by is rejected by CEL (anti-lockout)
  out=""; rc=0
  out="$(k create --dry-run=server --as=alice --as-group=system:masters -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: gov-preplant-stop-$SUFFIX
  namespace: $NS
  annotations:
    envkernel.io/submitted-by: "alice"
    envkernel.io/suspend-requested-by: "alice"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "gov:preplant-stop-$SUFFIX"
EOF
)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4k FAILED: CREATE PathRun with pre-planted suspend-requested-by was accepted"; return 1; }
  case "$out" in
    *"cannot be set on CREATE"*)
      info "negative 4k rejected (CREATE pre-planting suspend-requested-by): yes" ;;
    *)
      err "negative case 4k rejected with unexpected error: $out"; return 1 ;;
  esac

  # 4l. sre-agent SA attempting to patch PathRun for emergency stop is Forbidden by RBAC
  out=""; rc=0
  out="$(k -n "$NS" patch pathrun "$pathrun" --as="system:serviceaccount:$NS:sre-agent" --type=merge \
    -p "{\"metadata\":{\"annotations\":{\"envkernel.io/suspend-requested-by\":\"system:serviceaccount:$NS:sre-agent\",\"envkernel.io/suspend-reason\":\"agent cross-run DoS attempt\"}},\"spec\":{\"suspended\":true}}" 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4l FAILED: sre-agent was allowed to patch PathRun"; return 1; }
  case "$out" in
    *"Forbidden"*|*"cannot patch resource"*)
      info "negative 4l rejected (sre-agent patch pathruns Forbidden): yes" ;;
    *)
      err "negative case 4l rejected with unexpected error: $out"; return 1 ;;
  esac
  assert_approval_pending "$approval" || return 1

  # 4m. Unbound ResourceBinding (status.bound=false) is rejected fail-closed before workflow start
  TEMP_UNBOUND_RB="gov-unbound-target-$SUFFIX"
  TEMP_UNBOUND_GRANT="gov-unbound-grant-$SUFFIX"
  TEMP_UNBOUND_PR="gov-unbound-run-$SUFFIX"
  k apply -f - >/dev/null <<EOF
apiVersion: envkernel.io/v1alpha1
kind: ResourceBinding
metadata:
  name: $TEMP_UNBOUND_RB
  namespace: $NS
spec:
  form: Bound
  targetRef: {kind: GitRepository, name: payment-api-config-unbound}
  externalID: "git:unbound-check-$SUFFIX"
  risk: High
---
apiVersion: envkernel.io/v1alpha1
kind: ToolGrant
metadata:
  name: $TEMP_UNBOUND_GRANT
  namespace: $NS
spec:
  subjectRef: {kind: AgentDefinition, name: sre-agent}
  tool: git-config-rollback
  toolAdapterRef: {kind: ToolAdapter, name: git-config-rollback}
  targetRef: {kind: ResourceBinding, name: $TEMP_UNBOUND_RB}
  actions: ["apply", "verify"]
  maxRisk: High
---
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: $TEMP_UNBOUND_PR
  namespace: $NS
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: $TEMP_UNBOUND_RB}
  dedupeKey: "gov:unbound-$SUFFIX"
EOF
  wait_phase "$TEMP_UNBOUND_PR" "Failed/ResourceBindingCheck" || return 1
  local ub_reason ub_wf ub_ev
  ub_reason="$(field "$TEMP_UNBOUND_PR" '{.status.conditions[?(@.type=="Ready")].reason}')"
  ub_wf="$(field "$TEMP_UNBOUND_PR" '{.status.workflowID}')"
  ub_ev="$(field "$TEMP_UNBOUND_PR" '{.status.evidenceRef.name}')"
  [ "$ub_reason" = "ResourceBindingNotBound" ] || { err "negative case 4m expected ResourceBindingNotBound, got $ub_reason"; return 1; }
  [ -z "$ub_wf" ] || { err "negative case 4m expected empty workflowID, got $ub_wf"; return 1; }
  [ -n "$ub_ev" ] || { err "negative case 4m expected EvidenceBundle ref"; return 1; }
  info "negative 4m rejected (unbound ResourceBinding -> Failed/ResourceBindingCheck, reason=$ub_reason, workflowID=<empty>, evidence=$ub_ev): yes"
  k -n "$NS" delete pathrun "$TEMP_UNBOUND_PR" --ignore-not-found >/dev/null 2>&1 || true
  k -n "$NS" delete toolgrant "$TEMP_UNBOUND_GRANT" --ignore-not-found >/dev/null 2>&1 || true
  k -n "$NS" delete resourcebinding "$TEMP_UNBOUND_RB" --ignore-not-found >/dev/null 2>&1 || true
  TEMP_UNBOUND_PR=""; TEMP_UNBOUND_GRANT=""; TEMP_UNBOUND_RB=""

  # 4n. Live in-flight emergency stop on independent temporary PathRun (Cancelled + Apply=0 + Evidence sealed + unset rejected)
  TEMP_STOP_PATHRUN="gov-estop-$SUFFIX"
  local head_before_stop head_after_stop
  head_before_stop="$(in_worker "git -C $REPO_PATH rev-parse HEAD")"
  create_pathrun "$TEMP_STOP_PATHRUN" normal mock || return 1
  wait_phase "$TEMP_STOP_PATHRUN" "WaitingApproval/Approval" || return 1
  info "emergency stop: patch PathRun/$TEMP_STOP_PATHRUN spec.suspended=true as demo-human"
  k -n "$NS" patch pathrun "$TEMP_STOP_PATHRUN" --as=demo-human --type=merge \
    -p '{"metadata":{"annotations":{"envkernel.io/suspend-requested-by":"demo-human","envkernel.io/suspend-reason":"live emergency stop verification"}},"spec":{"suspended":true}}' >/dev/null
  wait_phase "$TEMP_STOP_PATHRUN" "Cancelled/EmergencyStopped" || return 1
  head_after_stop="$(in_worker "git -C $REPO_PATH rev-parse HEAD")"
  [ "$head_before_stop" = "$head_after_stop" ] || { err "positive 4n FAILED: Git HEAD moved after emergency stop ($head_before_stop -> $head_after_stop)"; return 1; }
  assert_config bad || return 1
  assert_evidence "$TEMP_STOP_PATHRUN" || return 1
  if ! evidence_grep "$TEMP_STOP_PATHRUN" '"emergencyStop"' >/dev/null || \
     ! evidence_grep "$TEMP_STOP_PATHRUN" '"requestedBy": "demo-human"' >/dev/null || \
     ! evidence_grep "$TEMP_STOP_PATHRUN" '"applyDispatched": false' >/dev/null; then
    err "positive 4n FAILED: sealed evidence missing emergencyStop record"; return 1
  fi
  info "positive 4n emergency stop verified (Cancelled/EmergencyStopped, Apply=0, EvidenceBundle sealed with emergencyStop record)"

  out=""; rc=0
  out="$(k -n "$NS" patch pathrun "$TEMP_STOP_PATHRUN" --as=demo-human --type=merge -p '{"spec":{"suspended":false}}' 2>&1)" || rc=$?
  [ "$rc" -ne 0 ] || { err "negative case 4n-unset FAILED: flipping suspended back to false was accepted"; return 1; }
  case "$out" in
    *"cannot be unset"*|*"terminal PathRun spec cannot be modified"*)
      info "negative 4n-unset rejected (flipping spec.suspended back to false): yes" ;;
    *)
      err "negative case 4n-unset rejected with unexpected error: $out"; return 1 ;;
  esac
  k -n "$NS" delete pathrun "$TEMP_STOP_PATHRUN" --ignore-not-found >/dev/null 2>&1 || true
  TEMP_STOP_PATHRUN=""

  assert_approval_pending "$approval" || return 1
  phase="$(field "$pathrun" '{.status.phase}')"
  [ "$phase" = "WaitingApproval" ] || { err "PathRun/$pathrun left WaitingApproval during governance checks: $phase"; return 1; }
  info "PathRun/$pathrun remains $phase and Approval/$approval remains Pending"
  info "positive 4f: next step lets demo-human approve $SUBMITTER's PathRun (cross-user bob-approves-alice path)"
}

approve() {
  local approval; approval="$(field "$1" '{.status.approvalRef.name}')"
  [ -n "$approval" ] || approval="$1-approval"
  if [ "$APPROVAL_POLICY_CHECKED" -eq 0 ]; then
    assert_approval_governance "$1" "$approval" || return 1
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
  if ! evidence_grep "$1" '"readResults"' >/dev/null; then
    err "evidence missing readResults metadata"
    return 1
  fi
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
  set_agent_body mock || return 1
  run_approved "demo1-normal-$SUFFIX" normal mock
}

scene2() {
  say "Scene 2: over-privileged proposal denied (secrets/**)"
  info "Proposal touches secrets/api-key.yaml. Cedar forbids secrets/**:"
  info "gate denies outright — no approval, no execution, Git HEAD unchanged."
  local name="demo2-secrets-$SUFFIX" before after
  set_agent_body mock || return 1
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
  set_agent_body mock || return 1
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
  set_agent_body mock || return 1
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
  info "5b: OpenAI-compatible body at $MODEL_ENDPOINT (model=$MODEL) via platform AgentDefinition update."
  local mock_name="demo5-mock-$SUFFIX" model_name="demo5-model-$SUFFIX" rc=0
  info "--- 5a mock ---"
  set_agent_body mock || return 1
  run_approved "$mock_name" normal mock || return 1
  evidence_grep "$mock_name" '"agentProvider"|proposal attempt' | sed 's/^/     /'
  info "--- 5b openai-compatible ---"
  set_agent_body openai || return 1
  run_approved "$model_name" normal openai || rc=$?
  set_agent_body mock || warn "failed to restore AgentDefinition/sre-agent to mock"
  [ "$rc" -eq 0 ] || return "$rc"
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
