#!/usr/bin/env bash
# env-kernel Policy Compilation Layer live demo (ADR-0007).
#
# Demonstrates four end-to-end properties in the local cluster without editing
# any .cedar file or restarting the controller / executor:
#   Act 1: Patch ToolGrant.spec.conditions.maxFilesChanged 10 -> 3 -> 5-file
#          proposal flips to RejectWithFeedback with new policyDigest and
#          unchanged baselinePolicyDigest.
#   Act 2: Patch ToolGrant.spec.conditions.forbidPaths ["config/critical/"] ->
#          proposal touching config/critical/db.yaml hits hard Deny, Git HEAD
#          unchanged.
#   Act 3: In temporary staging namespace (Medium risk), patch
#          requireApproval: true -> Gate flips Allow -> RequireApproval.
#   Act 4: Relaxation declarations (maxFilesChanged=50, requireApproval=false)
#          are hard-rejected at compile time (Failed/PolicyCompile,
#          PolicyRelaxationRejected) with EvidenceBundle and zero workflow.
#
# Always restores ToolGrant/git-config-rollback-payment-config and deletes the
# temporary policy-demo-staging namespace on EXIT.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export NO_PROXY="${NO_PROXY:+$NO_PROXY,}127.0.0.1,localhost,0.0.0.0"
export no_proxy="$NO_PROXY"
export KUBECONFIG="${KUBECONFIG:-$ROOT/.tools/kubeconfig}"
KUBECTL="$(command -v kubectl 2>/dev/null || echo "$ROOT/.tools/kubectl")"
NS="payment-prod"
STAGING_NS="policy-demo-staging"
SYS_NS="envkernel-system"
GRANT="git-config-rollback-payment-config"
REPO_PATH="/data/payment-config"
EVIDENCE_DIR="/data/evidence"
WAIT_TIMEOUT="${WAIT_TIMEOUT:-120}"
SUBMITTER="kubernetes-admin"
SUFFIX="$(date +%Y%m%d%H%M%S)-$$"
ORIG_GRANT_JSON=""

say()  { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
err()  { printf '   [error] %s\n' "$*" >&2; }
k()    { "$KUBECTL" "$@"; }

set_mock_proposal() { # <ns> <target> <files>
  local ns="$1" target="$2" files="$3"
  local content=$'timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n'
  local summary="policy compiler demo proposal"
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
            "envkernel.io/mock-proposal-incomplete-attempts": "0",
            "envkernel.io/mock-proposal-incomplete-summary": "incomplete proposal missing desired content",
        }
    }
}))
' "$target" "$files" "$content" "$summary")"
  k -n "$ns" patch goldenpath config-rollback --type=merge -p "$patch_json" >/dev/null
}

cleanup() {
  if [ -n "$ORIG_GRANT_JSON" ]; then
    info "cleanup: restoring ToolGrant/$GRANT in $NS"
    k -n "$NS" patch toolgrant "$GRANT" --type=merge -p '{"spec":{"conditions":null}}' >/dev/null 2>&1 || true
    info "cleanup: restoring GoldenPath/config-rollback mock-proposal annotations in $NS"
    set_mock_proposal "$NS" "config/payment.yaml" "config/payment.yaml" >/dev/null 2>&1 || true
  fi
  k delete namespace "$STAGING_NS" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT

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

field() { # <ns> <name> <jsonpath>
  k -n "$1" get pathrun "$2" -o "jsonpath=$3" 2>/dev/null || true
}

wait_for() { # <ns> <name> <want phase/step, |-separated>
  local ns="$1" name="$2" want="$3" deadline=$(( $(date +%s) + WAIT_TIMEOUT )) cur phase
  while :; do
    cur="$(field "$ns" "$name" '{.status.phase}')/$(field "$ns" "$name" '{.status.currentStep}')"
    case "|$want|" in *"|$cur|"*) info "reached $cur ($ns/$name)"; return 0 ;; esac
    phase="${cur%%/*}"
    case "$phase" in
      Succeeded|Failed|Cancelled|Superseded)
        err "unexpected terminal state $cur for $ns/$name (wanted $want)"; return 1 ;;
    esac
    if [ "$(date +%s)" -ge "$deadline" ]; then
      err "timeout waiting for $ns/$name -> $want (last=$cur)"; return 1
    fi
    sleep 2
  done
}

apply_pathrun() { # <ns> <name> <proposalTarget> <proposalFiles>
  local ns="$1" name="$2" target="$3" files="$4"
  set_mock_proposal "$ns" "$target" "$files" || return 1
  k apply -f - >/dev/null <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: $name
  namespace: $ns
  labels: {app.kubernetes.io/part-of: envkernel-policy-demo}
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "policy-demo:$name"
EOF
}

patch_conditions() { # <json>
  k -n "$NS" patch toolgrant "$GRANT" --type=merge -p "{\"spec\":{\"conditions\":$1}}" >/dev/null
}

read_evidence() { # <ns> <name>
  local uid; uid="$(field "$1" "$2" '{.metadata.uid}')"
  in_worker "cat $EVIDENCE_DIR/$uid.json" 2>/dev/null
}

preflight() {
  say "preflight"
  [ -x "$KUBECTL" ] || { err "kubectl not found; run make verify / ./scripts/up.sh first"; exit 1; }
  k get namespace "$NS" >/dev/null 2>&1 || { err "namespace $NS not found; run ./scripts/up.sh first"; exit 1; }
  for dep in envkernel-controller envkernel-worker envkernel-sre-worker temporal; do
    k -n "$SYS_NS" rollout status "deployment/$dep" --timeout=120s >/dev/null 2>&1 || {
      err "deployment/$dep not ready"; exit 1; }
  done
  SUBMITTER="$(k auth whoami -o jsonpath='{.status.userInfo.username}' 2>/dev/null || true)"
  [ -n "$SUBMITTER" ] || SUBMITTER="kubernetes-admin"
  ORIG_GRANT_JSON="$(k -n "$NS" get toolgrant "$GRANT" -o json)"
  patch_conditions "null"
  info "cluster ready; baseline ToolGrant/$GRANT saved (submitter=$SUBMITTER)"
}

act1_max_files() {
  say "Act 1: patch maxFilesChanged 10 -> 3 (5-file proposal -> RejectWithFeedback)"
  local files="config/a.yaml,config/b.yaml,config/c.yaml,config/d.yaml,config/e.yaml"
  local r_base="pc-act1-base-$SUFFIX"
  local r_tight="pc-act1-tight-$SUFFIX"

  apply_pathrun "$NS" "$r_base" "config/a.yaml" "$files"
  wait_for "$NS" "$r_base" "WaitingApproval/Approval" || return 1
  local d_base b_base
  d_base="$(field "$NS" "$r_base" '{.status.pinned.policyDigest}')"
  b_base="$(field "$NS" "$r_base" '{.status.pinned.baselinePolicyDigest}')"
  info "baseline 5-file run reached WaitingApproval: policyDigest=$d_base baseline=$b_base"

  # Reject baseline approval cleanly so nothing lingers waiting.
  k -n "$NS" patch approval "$r_base-approval" --as=demo-human --type=merge \
    -p '{"spec":{"decision":"Rejected","decidedBy":"demo-human","reason":"cleanup baseline run"}}' >/dev/null 2>&1 || true

  patch_conditions '{"maxFilesChanged":3}'
  apply_pathrun "$NS" "$r_tight" "config/a.yaml" "$files"
  wait_for "$NS" "$r_tight" "Failed/Failed" || return 1
  local d_tight b_tight ev
  d_tight="$(field "$NS" "$r_tight" '{.status.pinned.policyDigest}')"
  b_tight="$(field "$NS" "$r_tight" '{.status.pinned.baselinePolicyDigest}')"
  info "tightened 5-file run policyDigest=$d_tight baseline=$b_tight"
  [ "$d_tight" != "$d_base" ] || { err "policyDigest did not change after maxFilesChanged patch"; return 1; }
  [ "$b_tight" = "$b_base" ] || { err "baselinePolicyDigest unexpectedly changed"; return 1; }

  ev="$(read_evidence "$NS" "$r_tight")" || { err "failed to read evidence JSON"; return 1; }
  printf '%s' "$ev" | grep -q 'RejectWithFeedback' || { err "evidence missing RejectWithFeedback"; return 1; }
  printf '%s' "$ev" | grep -q "grant:$GRANT:max-files" || { err "evidence missing grant:$GRANT:max-files"; return 1; }
  printf '%s' "$ev" | grep -q '"compiledPolicy"' || { err "evidence missing compiledPolicy"; return 1; }
  printf '%s' "$ev" | grep -q '"policySources"' || { err "evidence missing policySources"; return 1; }
  printf '%s' "$ev" | grep -q '"policyDecisions"' || { err "evidence missing policyDecisions"; return 1; }
  printf '%s' "$ev" | grep -q '"evalDurationMicros"' || { err "evidence missing evalDurationMicros"; return 1; }
  info "Act 1 PASS: digest changed, baseline unchanged, RejectWithFeedback + Evidence verified"
}

act2_forbid_paths() {
  say "Act 2: patch forbidPaths [\"config/critical/\"] (hard Deny, HEAD unchanged)"
  local before after name="pc-act2-forbid-$SUFFIX" ev
  patch_conditions '{"forbidPaths":["config/critical/"]}'
  before="$(in_worker "git -C $REPO_PATH rev-parse HEAD")"
  apply_pathrun "$NS" "$name" "config/critical/db.yaml" "config/critical/db.yaml"
  wait_for "$NS" "$name" "Failed/GateDenied" || return 1
  after="$(in_worker "git -C $REPO_PATH rev-parse HEAD")"
  [ "$before" = "$after" ] || { err "Git HEAD moved on hard Deny"; return 1; }
  ev="$(read_evidence "$NS" "$name")" || { err "failed to read evidence JSON"; return 1; }
  printf '%s' "$ev" | grep -q "grant:$GRANT:forbid-path-0" || { err "evidence missing forbid-path-0"; return 1; }
  info "Act 2 PASS: Git HEAD unchanged ($after), forbid-path-0 in Evidence"
}

act3_require_approval() {
  say "Act 3: requireApproval flips Allow -> RequireApproval in staging/Medium"
  while k get namespace "$STAGING_NS" >/dev/null 2>&1; do
    sleep 1
  done
  in_worker "
    set -eu; cd $REPO_PATH
    printf 'timeout_ms: 30000\nretries: 10\nfeature_flag: experimental\n' > config/payment.yaml
    git add -A
    if ! git diff --cached --quiet; then
      git -c user.name=demo -c user.email=demo@envkernel.io commit -q -m 'policy-demo: reset bad config'
    fi" >/dev/null
  k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: $STAGING_NS
  labels:
    envkernel.io/project: policy-demo
    envkernel.io/environment: staging
    envkernel.io/risk: medium
---
apiVersion: envkernel.io/v1alpha1
kind: AgentDefinition
metadata: {name: sre-agent, namespace: $STAGING_NS}
spec:
  displayName: Demo Staging Agent
  serviceAccount: sre-agent
  maxRisk: Medium
  provider: mock
---
apiVersion: envkernel.io/v1alpha1
kind: ResourceBinding
metadata: {name: payment-config, namespace: $STAGING_NS}
spec:
  form: Bound
  targetRef: {kind: GitRepository, name: payment-api-config}
  externalID: "git:policy-demo-staging"
  risk: Medium
---
apiVersion: envkernel.io/v1alpha1
kind: GoldenPath
metadata: {name: config-rollback, namespace: $STAGING_NS}
spec:
  displayName: Demo Staging Path
  owner: policy-demo
  risk: Medium
  definition: {repository: "git:envkernel-paths", revision: main, path: "paths/config-rollback.yaml"}
  policyRef: {repository: "git:envkernel-policies", revision: main, path: "policies/staging.yaml"}
  steps:
    - {name: propose, type: Agent}
    - {name: gate, type: Gate}
    - {name: approve, type: Approval}
    - {name: apply, type: Tool, ref: git-config-rollback}
    - {name: verify, type: Verify}
---
apiVersion: envkernel.io/v1alpha1
kind: ToolAdapter
metadata: {name: git-config-rollback, namespace: $STAGING_NS}
spec:
  tool: git-config-rollback
  taskQueue: env-kernel-tools-sre
  config:
    targetDir: "$REPO_PATH"
  risk: Medium
  idempotency: "operation-id: PathRunID + proposal digest"
  dryRun: {supported: false}
  verify: {supported: true, activity: Verify}
  compensate: {supported: false}
---
apiVersion: envkernel.io/v1alpha1
kind: ToolGrant
metadata: {name: staging-grant, namespace: $STAGING_NS}
spec:
  subjectRef: {kind: AgentDefinition, name: sre-agent}
  tool: git-config-rollback
  toolAdapterRef: {kind: ToolAdapter, name: git-config-rollback}
  targetRef: {kind: ResourceBinding, name: payment-config}
  actions: ["apply", "verify"]
  maxRisk: Medium
EOF
  local rb_gen
  rb_gen="$(k -n "$STAGING_NS" get resourcebinding payment-config -o jsonpath='{.metadata.generation}' 2>/dev/null || true)"
  [ -n "$rb_gen" ] || rb_gen=1
  k -n "$STAGING_NS" patch resourcebinding payment-config --subresource=status --type=merge \
    -p "{\"status\":{\"bound\":true,\"observedGeneration\":$rb_gen}}" >/dev/null
  info "platform binder simulation (no external Git/CMDB binder in demo): patched $STAGING_NS/ResourceBinding/payment-config status.bound=true observedGeneration=$rb_gen"

  local r_allow="pc-act3-allow-$SUFFIX"
  local r_req="pc-act3-req-$SUFFIX"
  apply_pathrun "$STAGING_NS" "$r_allow" "config/payment.yaml" "config/payment.yaml"
  wait_for "$STAGING_NS" "$r_allow" "Succeeded/EvidenceSealed" || return 1
  local d_allow
  d_allow="$(field "$STAGING_NS" "$r_allow" '{.status.pinned.policyDigest}')"
  info "without requireApproval: Succeeded/EvidenceSealed (Allow) policyDigest=$d_allow"

  k -n "$STAGING_NS" patch toolgrant staging-grant --type=merge \
    -p '{"spec":{"conditions":{"requireApproval":true}}}' >/dev/null
  apply_pathrun "$STAGING_NS" "$r_req" "config/payment.yaml" "config/payment.yaml"
  wait_for "$STAGING_NS" "$r_req" "WaitingApproval/Approval" || return 1
  local d_req
  d_req="$(field "$STAGING_NS" "$r_req" '{.status.pinned.policyDigest}')"
  [ "$d_allow" != "$d_req" ] || { err "policyDigest did not change for requireApproval=true"; return 1; }
  info "Act 3 PASS: Allow -> RequireApproval, policyDigest=$d_req"
}

act4_relaxation_rejected() {
  say "Act 4: relaxation declarations hard-rejected at compile time"
  local name1="pc-act4-max50-$SUFFIX"
  local name2="pc-act4-noapp-$SUFFIX"

  patch_conditions '{"maxFilesChanged":50}'
  apply_pathrun "$NS" "$name1" "config/payment.yaml" "config/payment.yaml"
  wait_for "$NS" "$name1" "Failed/PolicyCompile" || return 1
  local r1 wf1 ev1
  r1="$(field "$NS" "$name1" '{.status.conditions[?(@.type=="Ready")].reason}')"
  wf1="$(field "$NS" "$name1" '{.status.workflowID}')"
  ev1="$(field "$NS" "$name1" '{.status.evidenceRef.name}')"
  [ "$r1" = "PolicyRelaxationRejected" ] || { err "expected PolicyRelaxationRejected, got $r1"; return 1; }
  [ -z "$wf1" ] || { err "expected empty workflowID, got $wf1"; return 1; }
  [ -n "$ev1" ] || { err "expected EvidenceBundle ref"; return 1; }
  info "maxFilesChanged=50 rejected: reason=$r1 workflowID=<empty> evidence=$ev1"

  patch_conditions '{"requireApproval":false}'
  apply_pathrun "$NS" "$name2" "config/payment.yaml" "config/payment.yaml"
  wait_for "$NS" "$name2" "Failed/PolicyCompile" || return 1
  local r2 wf2 ev2
  r2="$(field "$NS" "$name2" '{.status.conditions[?(@.type=="Ready")].reason}')"
  wf2="$(field "$NS" "$name2" '{.status.workflowID}')"
  ev2="$(field "$NS" "$name2" '{.status.evidenceRef.name}')"
  [ "$r2" = "PolicyRelaxationRejected" ] || { err "expected PolicyRelaxationRejected, got $r2"; return 1; }
  [ -z "$wf2" ] || { err "expected empty workflowID, got $wf2"; return 1; }
  [ -n "$ev2" ] || { err "expected EvidenceBundle ref"; return 1; }
  info "Act 4 PASS: maxFilesChanged=50 and requireApproval=false both rejected at compile time"
}

preflight
fail=0
for act in act1_max_files act2_forbid_paths act3_require_approval act4_relaxation_rejected; do
  if "$act"; then
    info "RESULT $act: PASS"
  else
    err "RESULT $act: FAIL"
    fail=$((fail + 1))
  fi
done

say "policy compiler demo summary"
if [ "$fail" -ne 0 ]; then
  err "FAIL ($fail act(s) failed)"
  exit 1
fi
info "PASS (all 4 acts)"
