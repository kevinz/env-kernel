#!/usr/bin/env bash
# env-kernel-service-binding extension acceptance runner (4 governance scripts + quota & boundary probes).
#
#   ./examples/env-kernel-service-binding/run.sh --local [--bundle-out <path>]
#   ./examples/env-kernel-service-binding/run.sh --cluster [--bundle-out <path>]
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
  elif [ -x "$ROOT/../go-toolchain/go/bin/go" ]; then
    GO="$ROOT/../go-toolchain/go/bin/go"
  elif [ -x "$HOME/.local/go/bin/go" ]; then
    GO="$HOME/.local/go/bin/go"
  else
    GO=/usr/local/go/bin/go
  fi
fi

MODE="${ENVKERNEL_MODE:-auto}"
BUNDLE_OUT=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --local) MODE="local"; shift ;;
    --cluster) MODE="cluster"; shift ;;
    --bundle-out)
      [ "$#" -ge 2 ] || { printf '[error] --bundle-out requires a path\n' >&2; exit 2; }
      BUNDLE_OUT="$2"
      shift 2
      ;;
    --bundle-out=*)
      BUNDLE_OUT="${1#--bundle-out=}"
      shift
      ;;
    -h|--help)
      sed -n '2,6p' "$0"
      exit 0
      ;;
    *)
      printf '[error] unknown argument: %s\n' "$1" >&2
      exit 2
      ;;
  esac
done

if [ -n "$BUNDLE_OUT" ]; then
  case "$BUNDLE_OUT" in
    /*) ;;
    *) BUNDLE_OUT="$(pwd)/$BUNDLE_OUT" ;;
  esac
fi

COMMIT_SHA="${ENVKERNEL_COMMIT:-${GIT_COMMIT:-}}"
if [ -z "$COMMIT_SHA" ] && command -v git >/dev/null 2>&1; then
  COMMIT_SHA="$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || true)"
fi
COMMIT_SHA="${COMMIT_SHA:-unknown}"

say()  { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
die()  { printf '   [error] %s\n' "$*" >&2; exit 1; }

LOCAL_OUT=""
CLUSTER_CLEANUP_ACTIVE=0
cleanup() {
  if [ "$CLUSTER_CLEANUP_ACTIVE" = "1" ] && [ -x "$KUBECTL" ]; then
    "$KUBECTL" -n envkernel-system scale deployment/env-kernel-service-binding-controller --replicas=1 >/dev/null 2>&1 || true
    "$KUBECTL" -n payment-collab-prod delete pod dataplane-probe --ignore-not-found --wait=false >/dev/null 2>&1 || true
    "$KUBECTL" -n rogue-prod delete pod rogue-dataplane-probe --ignore-not-found --wait=false >/dev/null 2>&1 || true
  fi
  if [ -n "$LOCAL_OUT" ] && [ -d "$LOCAL_OUT" ]; then
    rm -rf "$LOCAL_OUT"
  fi
}
trap cleanup EXIT

json_field() { # <json-string> <field-name>
  python3 -c '
import json, sys
doc = json.loads(sys.argv[1])
val = doc.get(sys.argv[2], "")
if isinstance(val, bool):
    print("true" if val else "false")
elif val is None:
    print("")
else:
    print(val)
' "$1" "$2"
}

run_local() {
  say "env-kernel-service-binding acceptance (mode=local, loopback HTTP + sync auth + freshness + Cedar + dual-sided audit JSON)"
  [ -x "$GO" ] || command -v "$GO" >/dev/null 2>&1 || die "go binary not found (checked PATH and .tools/go/bin/go)"
  LOCAL_OUT="$(mktemp -d)"
  demo_args=(-out-dir "$LOCAL_OUT" -keep -commit "$COMMIT_SHA")
  if [ -n "$BUNDLE_OUT" ]; then
    demo_args+=(-bundle-out "$BUNDLE_OUT")
  fi
  (cd "$EX" && "$GO" run ./cmd/service-binding-demo "${demo_args[@]}")
  info "consumer evidence files: $(find "$LOCAL_OUT/consumer-evidence" -name '*.json' | wc -l)"
  info "provider audit files:    $(find "$LOCAL_OUT/provider-audit" -name '*.json' | wc -l)"
}

run_cluster() {
  say "env-kernel-service-binding acceptance (mode=cluster, control plane + real in-cluster data plane)"
  docker info >/dev/null 2>&1 || die "Docker daemon not reachable; use --local or run in a Docker-enabled environment"
  [ -x "$KUBECTL" ] || die "kubectl not found; run ./scripts/up.sh first"
  "$KUBECTL" -n envkernel-system rollout status deployment/envkernel-controller --timeout=60s >/dev/null 2>&1 \
    || die "kernel cluster not up; run ./scripts/up.sh first"

  IMAGE="env-kernel-service-binding/runtime:dev"
  BUILD_ARGS=()
  for var in HTTP_PROXY HTTPS_PROXY http_proxy https_proxy GOPROXY; do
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

  CLUSTER_CLEANUP_ACTIVE=1

  # Remove any pre-existing ServiceBindingApproval (e.g. terminal Revoked/Rejected
  # from a prior run) before applying manifests; otherwise ValidatingAdmissionPolicy
  # rejects consumer-payment-collab-prod.yaml (decision: Pending) as an illegal UPDATE.
  if "$KUBECTL" get crd servicebindingapprovals.collab.envkernel.io >/dev/null 2>&1; then
    "$KUBECTL" -n risk-prod delete servicebindingapproval binding-payment-collab-prod-payment-to-risk-check \
      --ignore-not-found --wait=true --timeout=30s >/dev/null 2>&1 || true
    "$KUBECTL" -n risk-prod wait --for=delete \
      servicebindingapproval/binding-payment-collab-prod-payment-to-risk-check --timeout=30s >/dev/null 2>&1 || true
    if "$KUBECTL" -n risk-prod get servicebindingapproval binding-payment-collab-prod-payment-to-risk-check >/dev/null 2>&1; then
      die "failed to delete pre-existing ServiceBindingApproval before manifest apply"
    fi
  fi

  "$KUBECTL" apply -f "$EX/manifests/crds.yaml" >/dev/null
  "$KUBECTL" wait --for=condition=Established --timeout=60s \
    crd/serviceexports.collab.envkernel.io \
    crd/servicebindings.collab.envkernel.io \
    crd/servicebindingapprovals.collab.envkernel.io >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/admission-policy.yaml" >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/provider-risk-prod.yaml" >/dev/null
  "$KUBECTL" -n risk-prod patch serviceexport risk-check --type=merge \
    -p '{"spec":{"policyBaseline":{"forbidOperations":[],"maxItemsPerRequest":10}}}' >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/controller.yaml" >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/consumer-payment-collab-prod.yaml" >/dev/null
  "$KUBECTL" apply -f "$EX/manifests/consumer-rogue-prod.yaml" >/dev/null

  # Ensure controller replicas=1 and restart deployments so freshly imported :dev image is active.
  "$KUBECTL" -n envkernel-system scale deployment/env-kernel-service-binding-controller --replicas=1 >/dev/null
  "$KUBECTL" -n risk-prod rollout restart deployment/risk-service >/dev/null
  "$KUBECTL" -n envkernel-system rollout restart deployment/env-kernel-service-binding-controller >/dev/null
  "$KUBECTL" -n payment-collab-prod rollout restart deployment/env-kernel-service-binding-worker >/dev/null

  "$KUBECTL" -n risk-prod rollout status deployment/risk-service --timeout=120s >/dev/null
  "$KUBECTL" -n envkernel-system rollout status deployment/env-kernel-service-binding-controller --timeout=120s >/dev/null
  "$KUBECTL" -n payment-collab-prod rollout status deployment/env-kernel-service-binding-worker --timeout=120s >/dev/null

  # Launch tokenless in-cluster probe Pods (payment-collab-prod + rogue-prod for netpol verification).
  "$KUBECTL" -n payment-collab-prod delete pod dataplane-probe --ignore-not-found --wait=true >/dev/null
  "$KUBECTL" -n rogue-prod delete pod rogue-dataplane-probe --ignore-not-found --wait=true >/dev/null

  "$KUBECTL" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: dataplane-probe
  namespace: payment-collab-prod
  labels:
    app: dataplane-probe
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: probe
      image: ${IMAGE}
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh", "-c", "trap 'exit 0' TERM INT; sleep 1800 & wait"]
      env:
        - name: OBO_SIGNING_KEY
          valueFrom:
            secretKeyRef:
              name: obo-signing-key
              key: key
---
apiVersion: v1
kind: Pod
metadata:
  name: rogue-dataplane-probe
  namespace: rogue-prod
  labels:
    app: rogue-dataplane-probe
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: probe
      image: ${IMAGE}
      imagePullPolicy: IfNotPresent
      command: ["/bin/sh", "-c", "trap 'exit 0' TERM INT; sleep 1800 & wait"]
EOF

  "$KUBECTL" -n payment-collab-prod wait --for=condition=Ready --timeout=60s pod/dataplane-probe >/dev/null
  "$KUBECTL" -n rogue-prod wait --for=condition=Ready --timeout=60s pod/rogue-dataplane-probe >/dev/null

  # Reset binding & export policy state to Pending baseline for repeatability.
  "$KUBECTL" -n risk-prod patch serviceexport risk-check --type=merge \
    -p '{"spec":{"policyBaseline":{"forbidOperations":[],"maxItemsPerRequest":10}}}' >/dev/null
  "$KUBECTL" -n risk-prod delete servicebindingapproval binding-payment-collab-prod-payment-to-risk-check \
    --ignore-not-found --wait=true --timeout=30s >/dev/null
  "$KUBECTL" -n risk-prod wait --for=delete \
    servicebindingapproval/binding-payment-collab-prod-payment-to-risk-check --timeout=30s >/dev/null 2>&1 || true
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

  # Wait until controller reconciles ServiceBinding back to PendingApproval / bound=false.
  for _ in $(seq 1 15); do
    p_init="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.status.phase}' 2>/dev/null || true)"
    b_init="$("$KUBECTL" -n payment-collab-prod get resourcebinding risk-check-shared -o jsonpath='{.status.bound}' 2>/dev/null || true)"
    if [ "$p_init" = "PendingApproval" ] && [ "$b_init" = "false" ]; then
      break
    fi
    sleep 1
  done

  # 0a. Anti-self-approval Admission CEL check.
  if "$KUBECTL" -n risk-prod patch servicebindingapproval binding-payment-collab-prod-payment-to-risk-check \
      --as=system:serviceaccount:payment-collab-prod:sre-agent --type=merge \
      -p '{"spec":{"decision":"Approved","decidedBy":"sre-agent"}}' >/dev/null 2>&1; then
    die "Admission CEL failed to block self-approval"
  fi
  info "[PASS] Admission CEL blocked self-approval"

  # 0b. /internal/sync authentication check (missing token -> 401, wrong token -> 401).
  sync_probe_json="$("$KUBECTL" -n payment-collab-prod exec dataplane-probe -- /usr/local/bin/dataplane-probe sync-probe)"
  sync_no_tok="$(json_field "$sync_probe_json" noTokenHttpStatus)"
  sync_bad_tok="$(json_field "$sync_probe_json" wrongTokenHttpStatus)"
  [ "$sync_no_tok" = "401" ] && [ "$sync_bad_tok" = "401" ] \
    || die "sync-probe expected 401/401, got: $sync_probe_json"
  info "[PASS] Sync auth probe: noTokenHttpStatus=$sync_no_tok wrongTokenHttpStatus=$sync_bad_tok"

  # 0c. NetworkPolicy verification: payment-collab-prod allowed (200), rogue-prod blocked (<=5s timeout).
  pay_np_json="$("$KUBECTL" -n payment-collab-prod exec dataplane-probe -- /usr/local/bin/dataplane-probe netpol-probe -timeout 4s)"
  pay_reach="$(json_field "$pay_np_json" reachable)"
  pay_np_code="$(json_field "$pay_np_json" httpStatus)"
  [ "$pay_reach" = "true" ] && [ "$pay_np_code" = "200" ] \
    || die "payment-collab-prod netpol-probe failed: $pay_np_json"

  rogue_np_json="$("$KUBECTL" -n rogue-prod exec rogue-dataplane-probe -- /usr/local/bin/dataplane-probe netpol-probe -timeout 4s)"
  rogue_dns="$(json_field "$rogue_np_json" dnsResolved)"
  rogue_reach="$(json_field "$rogue_np_json" reachable)"
  [ "$rogue_dns" = "true" ] && [ "$rogue_reach" = "false" ] \
    || die "rogue-prod NetworkPolicy check failed (expected dnsResolved=true reachable=false): $rogue_np_json"
  info "[PASS] NetworkPolicy (risk-service-ingress): payment-collab-prod httpStatus=$pay_np_code; rogue-prod blocked (dnsResolved=$rogue_dns reachable=$rogue_reach)"

  # =========================================================================
  # Act 1: Approve binding -> control plane Active + data plane 200 OK
  # =========================================================================
  act1_ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  app_rv_1_before="$("$KUBECTL" -n risk-prod get servicebindingapproval binding-payment-collab-prod-payment-to-risk-check -o jsonpath='{.metadata.resourceVersion}')"
  sb_rv_1_before="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.metadata.resourceVersion}')"

  "$KUBECTL" -n risk-prod patch servicebindingapproval binding-payment-collab-prod-payment-to-risk-check \
    --as=demo-risk-owner --type=merge \
    -p '{"spec":{"decision":"Approved","decidedBy":"demo-risk-owner","reason":"cluster acceptance"}}' >/dev/null

  phase=""
  bound=""
  for _ in $(seq 1 15); do
    phase="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.status.phase}')"
    bound="$("$KUBECTL" -n payment-collab-prod get resourcebinding risk-check-shared -o jsonpath='{.status.bound}')"
    if [ "$phase" = "Active" ] && [ "$bound" = "true" ]; then
      break
    fi
    sleep 1
  done
  [ "$phase" = "Active" ] && [ "$bound" = "true" ] || die "Act 1 control-plane failed: phase=$phase bound=$bound"

  app_rv_1_after="$("$KUBECTL" -n risk-prod get servicebindingapproval binding-payment-collab-prod-payment-to-risk-check -o jsonpath='{.metadata.resourceVersion}')"
  sb_rv_1_after="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.metadata.resourceVersion}')"
  rb_rv_1_after="$("$KUBECTL" -n payment-collab-prod get resourcebinding risk-check-shared -o jsonpath='{.metadata.resourceVersion}')"
  binding_digest_1="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.status.bindingDigest}')"

  act1_json=""
  act1_code=""
  for _ in $(seq 1 5); do
    act1_json="$("$KUBECTL" -n payment-collab-prod exec dataplane-probe -- \
      /usr/local/bin/dataplane-probe call -op ops/evaluate-change -save-token /tmp/act1.tok)"
    act1_code="$(json_field "$act1_json" httpStatus)"
    [ "$act1_code" = "200" ] && break
    sleep 1
  done
  act1_reason="$(json_field "$act1_json" reasonCode)"
  [ "$act1_code" = "200" ] && [ "$act1_reason" = "OK" ] || die "Act 1 data-plane failed: $act1_json"
  info "[PASS] Act 1 (normal binding & invocation): phase=$phase bound=$bound httpStatus=$act1_code reasonCode=$act1_reason"

  # =========================================================================
  # Act 3: Tighten provider policy -> freeze-override 403, evaluate-change 200
  # =========================================================================
  act3_ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  exp_rv_before="$("$KUBECTL" -n risk-prod get serviceexport risk-check -o jsonpath='{.metadata.resourceVersion}')"
  old_digest="$("$KUBECTL" -n risk-prod get serviceexport risk-check -o jsonpath='{.status.providerPolicyDigest}')"

  "$KUBECTL" -n risk-prod patch serviceexport risk-check --type=merge \
    -p '{"spec":{"policyBaseline":{"forbidOperations":["ops/freeze-override"],"maxItemsPerRequest":10}}}' >/dev/null

  new_digest="$old_digest"
  for _ in $(seq 1 15); do
    new_digest="$("$KUBECTL" -n risk-prod get serviceexport risk-check -o jsonpath='{.status.providerPolicyDigest}')"
    if [ -n "$new_digest" ] && [ "$new_digest" != "$old_digest" ]; then
      break
    fi
    sleep 1
  done
  [ "$old_digest" != "$new_digest" ] || die "Act 3 control-plane failed: providerPolicyDigest unchanged ($old_digest)"
  exp_rv_after="$("$KUBECTL" -n risk-prod get serviceexport risk-check -o jsonpath='{.metadata.resourceVersion}')"

  act3_deny_json=""
  act3_deny_code=""
  for _ in $(seq 1 5); do
    act3_deny_json="$("$KUBECTL" -n payment-collab-prod exec dataplane-probe -- \
      /usr/local/bin/dataplane-probe call -op ops/freeze-override)"
    act3_deny_code="$(json_field "$act3_deny_json" httpStatus)"
    [ "$act3_deny_code" = "403" ] && break
    sleep 1
  done
  act3_deny_reason="$(json_field "$act3_deny_json" reasonCode)"
  [ "$act3_deny_code" = "403" ] && [ "$act3_deny_reason" = "ProviderPolicyDenied" ] \
    || die "Act 3 freeze-override expected 403 ProviderPolicyDenied, got: $act3_deny_json"

  act3_allow_json="$("$KUBECTL" -n payment-collab-prod exec dataplane-probe -- \
    /usr/local/bin/dataplane-probe call -op ops/evaluate-change)"
  act3_allow_code="$(json_field "$act3_allow_json" httpStatus)"
  act3_allow_reason="$(json_field "$act3_allow_json" reasonCode)"
  [ "$act3_allow_code" = "200" ] && [ "$act3_allow_reason" = "OK" ] \
    || die "Act 3 evaluate-change expected 200 OK, got: $act3_allow_json"
  info "[PASS] Act 3 (policy tightening): policyDigestChanged=true freeze-override httpStatus=$act3_deny_code reasonCode=$act3_deny_reason; evaluate-change httpStatus=$act3_allow_code reasonCode=$act3_allow_reason"

  # =========================================================================
  # Act 6: Controller outage (>10s MaxSyncStaleness) -> 503 SnapshotStale -> restore 200
  # (Executed while binding is Active so staleness 503 is isolated from revocation 403
  #  and recovery does not require recreating a terminal Revoked approval.)
  # =========================================================================
  act6_ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  "$KUBECTL" -n envkernel-system scale deployment/env-kernel-service-binding-controller --replicas=0 >/dev/null
  "$KUBECTL" -n envkernel-system wait --for=delete pod -l app=env-kernel-service-binding-controller --timeout=30s >/dev/null 2>&1 || true
  ctrl_rv_0="$("$KUBECTL" -n envkernel-system get deployment env-kernel-service-binding-controller -o jsonpath='{.metadata.resourceVersion}')"

  act6_stale_json=""
  act6_stale_code=""
  act6_stale_reason=""
  sleep 11
  for _ in $(seq 1 10); do
    act6_stale_json="$("$KUBECTL" -n payment-collab-prod exec dataplane-probe -- \
      /usr/local/bin/dataplane-probe call -op ops/evaluate-change -token-file /tmp/act1.tok)"
    act6_stale_code="$(json_field "$act6_stale_json" httpStatus)"
    act6_stale_reason="$(json_field "$act6_stale_json" reasonCode)"
    if [ "$act6_stale_code" = "503" ] && [ "$act6_stale_reason" = "SnapshotStale" ]; then
      break
    fi
    sleep 2
  done
  [ "$act6_stale_code" = "503" ] && [ "$act6_stale_reason" = "SnapshotStale" ] \
    || die "Act 6 outage expected 503 SnapshotStale, got: $act6_stale_json"

  "$KUBECTL" -n envkernel-system scale deployment/env-kernel-service-binding-controller --replicas=1 >/dev/null
  "$KUBECTL" -n envkernel-system rollout status deployment/env-kernel-service-binding-controller --timeout=60s >/dev/null
  ctrl_rv_1="$("$KUBECTL" -n envkernel-system get deployment env-kernel-service-binding-controller -o jsonpath='{.metadata.resourceVersion}')"

  act6_rec_json=""
  act6_rec_code=""
  act6_rec_reason=""
  for _ in $(seq 1 10); do
    act6_rec_json="$("$KUBECTL" -n payment-collab-prod exec dataplane-probe -- \
      /usr/local/bin/dataplane-probe call -op ops/evaluate-change -token-file /tmp/act1.tok)"
    act6_rec_code="$(json_field "$act6_rec_json" httpStatus)"
    act6_rec_reason="$(json_field "$act6_rec_json" reasonCode)"
    if [ "$act6_rec_code" = "200" ] && [ "$act6_rec_reason" = "OK" ]; then
      break
    fi
    sleep 2
  done
  [ "$act6_rec_code" = "200" ] && [ "$act6_rec_reason" = "OK" ] \
    || die "Act 6 recovery expected 200 OK after controller restore, got: $act6_rec_json"
  info "[PASS] Act 6 (controller outage & recovery): outage httpStatus=$act6_stale_code reasonCode=$act6_stale_reason -> recovered httpStatus=$act6_rec_code reasonCode=$act6_rec_reason"

  # =========================================================================
  # Act 4: Revoke approval -> replay unexpired saved OBO token -> 403 BindingRevoked
  # =========================================================================
  act4_ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  app_rv_4_before="$("$KUBECTL" -n risk-prod get servicebindingapproval binding-payment-collab-prod-payment-to-risk-check -o jsonpath='{.metadata.resourceVersion}')"
  sb_rv_4_before="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.metadata.resourceVersion}')"

  "$KUBECTL" -n risk-prod patch servicebindingapproval binding-payment-collab-prod-payment-to-risk-check \
    --as=demo-risk-owner --type=merge \
    -p '{"spec":{"decision":"Revoked","decidedBy":"demo-risk-owner","reason":"revocation drill"}}' >/dev/null

  phase_rev=""
  bound_rev=""
  for _ in $(seq 1 15); do
    phase_rev="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.status.phase}')"
    bound_rev="$("$KUBECTL" -n payment-collab-prod get resourcebinding risk-check-shared -o jsonpath='{.status.bound}')"
    if [ "$phase_rev" = "Revoked" ] && [ "$bound_rev" = "false" ]; then
      break
    fi
    sleep 1
  done
  [ "$phase_rev" = "Revoked" ] && [ "$bound_rev" = "false" ] || die "Act 4 control-plane failed: phase=$phase_rev bound=$bound_rev"

  app_rv_4_after="$("$KUBECTL" -n risk-prod get servicebindingapproval binding-payment-collab-prod-payment-to-risk-check -o jsonpath='{.metadata.resourceVersion}')"
  sb_rv_4_after="$("$KUBECTL" -n payment-collab-prod get servicebinding payment-to-risk-check -o jsonpath='{.metadata.resourceVersion}')"
  rb_rv_4_after="$("$KUBECTL" -n payment-collab-prod get resourcebinding risk-check-shared -o jsonpath='{.metadata.resourceVersion}')"

  act4_json=""
  act4_code=""
  for _ in $(seq 1 5); do
    act4_json="$("$KUBECTL" -n payment-collab-prod exec dataplane-probe -- \
      /usr/local/bin/dataplane-probe call -op ops/evaluate-change -token-file /tmp/act1.tok)"
    act4_code="$(json_field "$act4_json" httpStatus)"
    [ "$act4_code" = "403" ] && break
    sleep 1
  done
  act4_reason="$(json_field "$act4_json" reasonCode)"
  [ "$act4_code" = "403" ] && [ "$act4_reason" = "BindingRevoked" ] \
    || die "Act 4 data-plane replay expected 403 BindingRevoked, got: $act4_json"
  info "[PASS] Act 4 (revocation replay with unexpired token): phase=$phase_rev bound=$bound_rev httpStatus=$act4_code reasonCode=$act4_reason"

  # Optional Stage 1 evidence-bundle.json rendering & validation.
  if [ -n "$BUNDLE_OUT" ]; then
    mkdir -p "$(dirname "$BUNDLE_OUT")"
    obs_json="$(python3 - \
      "$CLUSTER_NAME" "$COMMIT_SHA" \
      "$sync_no_tok" "$sync_bad_tok" \
      "$act1_ts" "$app_rv_1_before" "$app_rv_1_after" "$sb_rv_1_before" "$sb_rv_1_after" "$rb_rv_1_after" "$binding_digest_1" "$old_digest" "$act1_json" \
      "$act3_ts" "$exp_rv_before" "$exp_rv_after" "$old_digest" "$new_digest" "$act3_deny_json" "$act3_allow_json" \
      "$act6_ts" "$ctrl_rv_0" "$ctrl_rv_1" "$act6_stale_json" "$act6_rec_json" \
      "$act4_ts" "$app_rv_4_before" "$app_rv_4_after" "$sb_rv_4_before" "$sb_rv_4_after" "$rb_rv_4_after" "$act4_json" <<'PY'
import datetime, json, sys

(
    cluster_name, commit_sha,
    sync_no, sync_bad,
    a1_ts, app_rv1_b, app_rv1_a, sb_rv1_b, sb_rv1_a, rb_rv1_a, bind_digest, pol1, a1_raw,
    a3_ts, exp_rv_b, exp_rv_a, pol_old, pol_new, a3_deny_raw, a3_allow_raw,
    a6_ts, ctrl_rv0, ctrl_rv1, a6_stale_raw, a6_rec_raw,
    a4_ts, app_rv4_b, app_rv4_a, sb_rv4_b, sb_rv4_a, rb_rv4_a, a4_raw,
) = sys.argv[1:]

def adapt_call(raw):
    c = json.loads(raw)
    c["consumerEvidence"] = "dataplane-probe:" + c.get("correlationId", "")
    return c

doc = {
    "mode": "cluster",
    "clusterName": cluster_name,
    "commit": commit_sha,
    "generatedAt": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "snapshotFreshnessSeconds": 10,
    "networkPolicyStatus": "enforced-ingress-allowlist(payment-collab-prod,envkernel-system->risk-service:8080)",
    "antiSelfApprovalBlocked": True,
    "syncNoTokenHttpStatus": int(sync_no),
    "syncWrongTokenHttpStatus": int(sync_bad),
    "networkPolicyRogueBlocked": True,
    "networkPolicyRogueDnsResolved": True,
    "act1": {
        "timestamp": a1_ts,
        "approvalRvBefore": app_rv1_b,
        "approvalRvAfter": app_rv1_a,
        "bindingRvBefore": sb_rv1_b,
        "bindingRvAfter": sb_rv1_a,
        "resourceBindingRv": rb_rv1_a,
        "phaseBefore": "PendingApproval",
        "phaseAfter": "Active",
        "boundBefore": False,
        "boundAfter": True,
        "bindingDigest": bind_digest,
        "policyDigest": pol1,
        "evalCall": adapt_call(a1_raw),
        "passed": True,
    },
    "act3": {
        "timestamp": a3_ts,
        "exportRvBefore": exp_rv_b,
        "exportRvAfter": exp_rv_a,
        "policyDigestBefore": pol_old,
        "policyDigestAfter": pol_new,
        "overrideCall": adapt_call(a3_deny_raw),
        "evalCall": adapt_call(a3_allow_raw),
        "passed": True,
    },
    "act6": {
        "timestamp": a6_ts,
        "controllerRv0": ctrl_rv0,
        "controllerRv1": ctrl_rv1,
        "maxStalenessSeconds": 10,
        "staleCall": adapt_call(a6_stale_raw),
        "recoveredCall": adapt_call(a6_rec_raw),
        "passed": True,
    },
    "act4": {
        "timestamp": a4_ts,
        "approvalRvBefore": app_rv4_b,
        "approvalRvAfter": app_rv4_a,
        "bindingRvBefore": sb_rv4_b,
        "bindingRvAfter": sb_rv4_a,
        "resourceBindingRv": rb_rv4_a,
        "phaseBefore": "Active",
        "phaseAfter": "Revoked",
        "boundBefore": True,
        "boundAfter": False,
        "brokerDeniedReason": "replayed pre-revocation unexpired OBO token (/tmp/act1.tok) rejected at Provider Gate",
        "replayCall": adapt_call(a4_raw),
        "passed": True,
    },
}
print(json.dumps(doc))
PY
)"
    printf '%s' "$obs_json" | "$KUBECTL" -n payment-collab-prod exec -i dataplane-probe -- \
      /usr/local/bin/dataplane-probe render-bundle > "$BUNDLE_OUT"
    info "[PASS] Evidence bundle written & validated: $BUNDLE_OUT"
  fi

  info "cluster control-plane + data-plane assertions PASS"
}

case "$MODE" in
  local) run_local ;;
  cluster) run_cluster ;;
  auto)
    if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 && [ -x "$KUBECTL" ] && \
       "$KUBECTL" -n envkernel-system rollout status deployment/envkernel-controller --timeout=10s >/dev/null 2>&1; then
      run_cluster
    else
      die "Docker/cluster not reachable. Start the cluster (./scripts/up.sh) or pass --local to run the loopback HTTP suite."
    fi
    ;;
esac
