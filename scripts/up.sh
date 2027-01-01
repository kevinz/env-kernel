#!/usr/bin/env bash
# env-kernel one-command bootstrap (M3 out-of-the-box).
#
#   ./scripts/up.sh        # cluster + CRDs + Temporal + controller/worker
#   make demo              # up + the five-scene demo
#   ./scripts/down.sh      # delete the local cluster
#
# Requirements: Docker (running), bash, and curl or wget (when downloading
# missing tools). Host kubectl/k3d/kind on PATH are reused if present;
# otherwise pinned versions are downloaded into .tools/. Your own
# kubeconfig is not touched (a repo-local .tools/kubeconfig is used).
#
# Cluster provider: ENVKERNEL_CLUSTER=auto|k3d|kind (default auto:
# k3d first — smaller image, faster start — kind as fallback).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TOOLS="$ROOT/.tools"
mkdir -p "$TOOLS"
export NO_PROXY="${NO_PROXY:+$NO_PROXY,}127.0.0.1,localhost,0.0.0.0"
export no_proxy="$NO_PROXY"
export KUBECONFIG="$TOOLS/kubeconfig"

CLUSTER_NAME="${ENVKERNEL_CLUSTER_NAME:-env-kernel}"
PROVIDER="${ENVKERNEL_CLUSTER:-auto}"
K3D_VERSION="v5.9.0"
K3S_IMAGE="rancher/k3s:v1.35.5-k3s1"
KIND_VERSION="v0.31.0"
KIND_IMAGE="kindest/node:v1.35.0"
KUBECTL_VERSION="v1.35.5"
IMAGE_TAG="${ENVKERNEL_IMAGE_TAG:-dev}"

say()  { printf '\n\033[1m== %s ==\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
die()  { printf '   [error] %s\n' "$*" >&2; exit 1; }

os_arch() {
  local os arch
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"
  case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    arm64|aarch64) arch=arm64 ;;
    *) die "unsupported architecture: $(uname -m)" ;;
  esac
  case "$os" in linux|darwin) ;; *) die "unsupported OS: $os (use Linux/macOS/WSL2)" ;; esac
  printf '%s %s' "$os" "$arch"
}

download() { # <url> <dest>  (returns non-zero on failure; caller decides)
  info "downloading $1"
  if command -v curl >/dev/null 2>&1; then
    # Resume + generous timeout: pinned-tool downloads are the cold-start
    # long pole on slow/proxied networks (measured 2026-12-18: the k3d
    # binary from GitHub timed out at 180s and killed the whole demo).
    curl -fsSL --retry 5 --retry-all-errors --connect-timeout 15 \
      --max-time 600 -C - -o "$2" "$1" || {
        info "download failed: $1 (check network/proxy, or install the tool yourself and re-run)"
        return 1
      }
  elif command -v wget >/dev/null 2>&1; then
    wget -q -c -O "$2" "$1" || { info "download failed: $1"; return 1; }
  else
    info "need curl or wget to download pinned tools"
    return 1
  fi
  chmod +x "$2"
}

ensure_kubectl() {
  if command -v kubectl >/dev/null 2>&1; then KUBECTL="$(command -v kubectl)"; return; fi
  if [ ! -x "$TOOLS/kubectl" ]; then
    read -r os arch <<<"$(os_arch)"
    download "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/$os/$arch/kubectl" "$TOOLS/kubectl" || die "kubectl download failed"
  fi
  KUBECTL="$TOOLS/kubectl"
}

ensure_k3d() {
  if command -v k3d >/dev/null 2>&1; then K3D="$(command -v k3d)"; return 0; fi
  if [ ! -x "$TOOLS/k3d" ]; then
    read -r os arch <<<"$(os_arch)"
    download "https://github.com/k3d-io/k3d/releases/download/$K3D_VERSION/k3d-$os-$arch" "$TOOLS/k3d" || return 1
  fi
  K3D="$TOOLS/k3d"
}

ensure_kind() {
  if command -v kind >/dev/null 2>&1; then KIND="$(command -v kind)"; return 0; fi
  if [ ! -x "$TOOLS/kind" ]; then
    read -r os arch <<<"$(os_arch)"
    download "https://kind.sigs.k8s.io/dl/$KIND_VERSION/kind-$os-$arch" "$TOOLS/kind" || return 1
  fi
  KIND="$TOOLS/kind"
}

# --- preflight -------------------------------------------------------------
say "env-kernel up: preflight"
command -v docker >/dev/null 2>&1 || die "Docker not found. Install Docker Desktop / Docker Engine, start it, re-run."
docker info >/dev/null 2>&1 || die "Docker daemon not reachable. Start Docker, then re-run ./scripts/up.sh"
info "docker: $(docker version --format '{{.Server.Version}}' 2>/dev/null || echo ok)"
ensure_kubectl
info "kubectl: $("$KUBECTL" version --client -o yaml 2>/dev/null | grep gitVersion | head -1 || echo "$KUBECTL")"

# --- cluster ---------------------------------------------------------------
case "$PROVIDER" in
  auto)
    if ensure_k3d; then PROVIDER=k3d
    elif ensure_kind; then PROVIDER=kind
    else die "could not obtain k3d or kind"; fi
    ;;
  k3d) ensure_k3d || die "k3d unavailable" ;;
  kind) ensure_kind || die "kind unavailable" ;;
  *) die "ENVKERNEL_CLUSTER must be auto|k3d|kind (got: $PROVIDER)" ;;
esac
info "cluster provider: $PROVIDER (cluster: $CLUSTER_NAME)"

say "cluster"
if [ "$PROVIDER" = k3d ]; then
  if "$K3D" cluster list 2>/dev/null | awk 'NR>1{print $1}' | grep -qx "$CLUSTER_NAME"; then
    info "k3d cluster $CLUSTER_NAME already exists, reusing"
    "$K3D" cluster start "$CLUSTER_NAME" >/dev/null 2>&1 || true
  else
    info "creating k3d cluster (image $K3S_IMAGE; first run pulls ~200MB)..."
    "$K3D" cluster create "$CLUSTER_NAME" --image "$K3S_IMAGE" --servers 1 --agents 0 \
      --api-port "127.0.0.1:${ENVKERNEL_API_PORT:-44225}" \
      --k3s-arg "--disable=traefik@server:0" \
      --k3s-arg "--disable=metrics-server@server:0" \
      --k3s-arg "--disable=servicelb@server:0" \
      --wait --timeout 180s \
      || die "k3d cluster create failed (see output above; try ENVKERNEL_CLUSTER=kind ./scripts/up.sh)"
  fi
  "$K3D" kubeconfig merge "$CLUSTER_NAME" --kubeconfig-merge-default=false --output "$KUBECONFIG" >/dev/null
  CONTEXT="k3d-$CLUSTER_NAME"
  k3d_server="$("$KUBECTL" config view -o jsonpath="{.clusters[?(@.name==\"$CONTEXT\")].cluster.server}" 2>/dev/null || true)"
  case "$k3d_server" in
    https://0.0.0.0:*)
      "$KUBECTL" config set-cluster "$CONTEXT" --server="https://127.0.0.1:${k3d_server#https://0.0.0.0:}" >/dev/null
      ;;
  esac
else
  if "$KIND" get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
    info "kind cluster $CLUSTER_NAME already exists, reusing"
  else
    info "creating kind cluster (image $KIND_IMAGE; first run pulls ~1GB)..."
    "$KIND" create cluster --name "$CLUSTER_NAME" --image "$KIND_IMAGE" --wait 180s \
      || die "kind cluster create failed (see output above; try ENVKERNEL_CLUSTER=k3d ./scripts/up.sh)"
  fi
  "$KIND" export kubeconfig --name "$CLUSTER_NAME" --kubeconfig "$KUBECONFIG" >/dev/null
  CONTEXT="kind-$CLUSTER_NAME"
fi
"$KUBECTL" config use-context "$CONTEXT" >/dev/null
"$KUBECTL" wait --for=condition=Ready node --all --timeout=120s >/dev/null \
  || die "cluster node did not become Ready"
info "node Ready, context $CONTEXT (kubeconfig: $KUBECONFIG)"

# --- images ----------------------------------------------------------------
say "build images"
# Forward a host proxy into the build (module downloads) when one is set;
# a localhost proxy is rewritten to the host gateway for build containers.
BUILD_ARGS=()
for var in HTTP_PROXY HTTPS_PROXY http_proxy https_proxy; do
  val="${!var:-}"
  [ -n "$val" ] || continue
  case "$val" in
    *127.0.0.1*|*localhost*)
      # Localhost proxy (e.g. Clash on WSL): only reachable with host net.
      BUILD_ARGS+=(--network=host) ;;
  esac
  BUILD_ARGS+=(--build-arg "$var=$val")
done
for target in controller worker sre-worker fake-model; do
  info "docker build --target $target -> env-kernel/$target:$IMAGE_TAG"
  docker build "${BUILD_ARGS[@]}" --target "$target" -t "env-kernel/$target:$IMAGE_TAG" "$ROOT" \
    || die "image build failed for $target"
done
# Pre-pull third-party images on the host and import everything, so the
# cluster itself never needs registry access (proxies, air-gapped LANs).
THIRD_PARTY=(temporalio/auto-setup:1.29.7 postgres:16-alpine)
# k3s system pods (DNS, local-path PVC, metrics) pull from docker.io by
# default; import them too so the cluster needs no registry access.
[ "$PROVIDER" = k3d ] && THIRD_PARTY+=(rancher/mirrored-pause:3.6 \
  rancher/mirrored-coredns-coredns:1.14.3 \
  rancher/local-path-provisioner:v0.0.36 \
  rancher/mirrored-library-busybox:1.37.0)
for img in "${THIRD_PARTY[@]}"; do
  docker image inspect "$img" >/dev/null 2>&1 || {
    info "docker pull $img"
    docker pull -q "$img" >/dev/null || die "pull failed: $img (check network/proxy)"
  }
done
info "importing images into the cluster..."
if [ "$PROVIDER" = k3d ]; then
  # k3d image import silently drops multi-arch manifest images; stream
  # each image straight into the node's containerd instead.
  for img in "env-kernel/controller:$IMAGE_TAG" "env-kernel/worker:$IMAGE_TAG" \
             "env-kernel/sre-worker:$IMAGE_TAG" "env-kernel/fake-model:$IMAGE_TAG" "${THIRD_PARTY[@]}"; do
    docker save "$img" | docker exec -i "k3d-$CLUSTER_NAME-server-0" \
      ctr -n k8s.io images import - >/dev/null 2>&1 \
      || die "image import failed for $img"
  done
else
  # Same multi-arch manifest issue as k3d: stream into containerd directly.
  for img in "env-kernel/controller:$IMAGE_TAG" "env-kernel/worker:$IMAGE_TAG" \
             "env-kernel/sre-worker:$IMAGE_TAG" "env-kernel/fake-model:$IMAGE_TAG" "${THIRD_PARTY[@]}"; do
    docker save "$img" | docker exec -i "$CLUSTER_NAME-control-plane" \
      ctr -n k8s.io images import - >/dev/null 2>&1 \
      || die "image import failed for $img"
  done
fi
info "images imported"

# --- apply -----------------------------------------------------------------
say "apply kernel"
"$KUBECTL" apply -f "$ROOT/config/crd/" >/dev/null
"$KUBECTL" wait --for=condition=Established --timeout=90s \
  crd/agentdefinitions.envkernel.io crd/goldenpaths.envkernel.io \
  crd/pathruns.envkernel.io crd/triggers.envkernel.io \
  crd/toolgrants.envkernel.io crd/approvals.envkernel.io \
  crd/evidencebundles.envkernel.io crd/resourcebindings.envkernel.io \
  crd/tooladapters.envkernel.io >/dev/null \
  || die "CRDs did not become Established"
info "9 CRDs Established"
"$KUBECTL" apply -f "$ROOT/config/rbac/rbac.yaml" >/dev/null
"$KUBECTL" apply -f "$ROOT/config/admission/pathrun-policy.yaml" >/dev/null
"$KUBECTL" apply -f "$ROOT/config/admission/approval-policy.yaml" >/dev/null
# Samples: all non-PathRun resources (AgentDefinition, ResourceBinding,
# GoldenPath x2, ToolAdapter, ToolGrant x2 — skipping sample PathRuns).
awk 'BEGIN{RS="\n---\n"; first=1} $0 !~ /"kind"[[:space:]]*:[[:space:]]*"PathRun"/{if(!first) printf "\n---\n"; printf "%s", $0; first=0}' \
  "$ROOT/config/samples/payment-prod.yaml" | "$KUBECTL" apply -f - >/dev/null
info "Project payment-prod + AgentDefinition/GoldenPath(x2)/ResourceBinding/ToolAdapter/ToolGrant(x2) applied"
# Built-in Bound target has no external Git/CMDB binder controller in the local
# demo; patch status.bound=true + observedGeneration via platform identity while
# controller/agent/approver remain strictly read-only on ResourceBinding.status.
rb_gen="$("$KUBECTL" -n payment-prod get resourcebinding payment-config -o jsonpath='{.metadata.generation}' 2>/dev/null || true)"
[ -n "$rb_gen" ] || rb_gen=1
"$KUBECTL" -n payment-prod patch resourcebinding payment-config --subresource=status --type=merge \
  -p "{\"status\":{\"bound\":true,\"observedGeneration\":$rb_gen}}" >/dev/null
info "platform binder simulation (no external Git/CMDB binder in demo): patched ResourceBinding/payment-config status.bound=true observedGeneration=$rb_gen"
# Idempotently create platform channel HMAC Secret BEFORE deploy.yaml (ADR-0009).
# Never overwrite an existing key and never print the secret value.
"$KUBECTL" create namespace envkernel-system --dry-run=client -o yaml | "$KUBECTL" apply -f - >/dev/null
if ! "$KUBECTL" -n envkernel-system get secret envkernel-approval-hmac >/dev/null 2>&1; then
  if command -v openssl >/dev/null 2>&1; then
    hmac_key="$(openssl rand -hex 32)"
  else
    hmac_key="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
  fi
  [ "${#hmac_key}" -eq 64 ] || die "failed to generate 32-byte hex approval HMAC key"
  "$KUBECTL" -n envkernel-system create secret generic envkernel-approval-hmac \
    --from-literal=key="$hmac_key" >/dev/null
  unset hmac_key
  info "Secret/envkernel-approval-hmac created (value not logged)"
else
  info "Secret/envkernel-approval-hmac already exists, preserving"
fi
# Deploy manifests pin :dev; rewrite when a different tag is requested.
if [ "$IMAGE_TAG" = dev ]; then
  "$KUBECTL" apply -f "$ROOT/config/deploy/deploy.yaml" >/dev/null
else
  sed "s|env-kernel/\(controller\|worker\|sre-worker\|fake-model\):dev|env-kernel/\1:$IMAGE_TAG|g" \
    "$ROOT/config/deploy/deploy.yaml" | "$KUBECTL" apply -f - >/dev/null
fi
info "in-cluster deployment applied (temporal, controller, worker, fake-model)"

# Images are imported under a fixed tag, so an unchanged Deployment spec
# would keep old pods running stale code. Restart our own deployments so
# the freshly built/imported images actually take effect.
"$KUBECTL" -n envkernel-system rollout restart \
  deployment/envkernel-controller deployment/envkernel-worker \
  deployment/envkernel-sre-worker deployment/fake-model >/dev/null 2>&1 || true

say "wait for rollout"
for dep in temporal-postgres temporal envkernel-controller envkernel-worker envkernel-sre-worker fake-model; do
  "$KUBECTL" -n envkernel-system rollout status "deployment/$dep" --timeout=300s >/dev/null \
    || die "deployment/$dep did not roll out; inspect: KUBECONFIG=$KUBECONFIG kubectl -n envkernel-system describe deployment/$dep"
  info "$dep ready"
done

# --- identity & admission check ---------------------------------------------
say "identity & admission check"
SA="system:serviceaccount:envkernel-system:envkernel-controller"
can_secrets="$("$KUBECTL" auth can-i get secrets -n payment-prod --as="$SA" 2>/dev/null || true)"
can_status="$("$KUBECTL" auth can-i update pathruns --subresource=status -n payment-prod --as="$SA" 2>/dev/null || true)"
can_rb_status="$("$KUBECTL" auth can-i update resourcebindings --subresource=status -n payment-prod --as="$SA" 2>/dev/null || true)"
info "controller SA get secrets:                    $can_secrets (want: no)"
info "controller SA update pathruns/status:         $can_status (want: yes)"
info "controller SA update resourcebindings/status: $can_rb_status (want: no)"
can_adapters="$("$KUBECTL" auth can-i get tooladapters -n payment-prod --as="$SA" 2>/dev/null || true)"
info "controller SA get tooladapters:               $can_adapters (want: yes)"
if [ "$can_secrets" != "no" ] || [ "$can_status" != "yes" ] || [ "$can_rb_status" != "no" ] || [ "$can_adapters" != "yes" ]; then
  die "controller RBAC check failed (secrets=$can_secrets status=$can_status rb_status=$can_rb_status tooladapters=$can_adapters)"
fi

AGENT_SA="system:serviceaccount:payment-prod:sre-agent"
agent_approve="$("$KUBECTL" auth can-i update approvals -n payment-prod --as="$AGENT_SA" 2>/dev/null || true)"
agent_secrets="$("$KUBECTL" auth can-i get secrets -n payment-prod --as="$AGENT_SA" 2>/dev/null || true)"
agent_adapter_write="$("$KUBECTL" auth can-i create tooladapters -n payment-prod --as="$AGENT_SA" 2>/dev/null || true)"
agent_rb_status="$("$KUBECTL" auth can-i update resourcebindings --subresource=status -n payment-prod --as="$AGENT_SA" 2>/dev/null || true)"
agent_patch_pr="$("$KUBECTL" auth can-i patch pathruns -n payment-prod --as="$AGENT_SA" 2>/dev/null || true)"
info "sre-agent SA update approvals:                $agent_approve (want: no)"
info "sre-agent SA get secrets:                     $agent_secrets (want: no)"
info "sre-agent SA create tooladapters:             $agent_adapter_write (want: no)"
info "sre-agent SA update resourcebindings/status:  $agent_rb_status (want: no)"
info "sre-agent SA patch pathruns:                  $agent_patch_pr (want: no)"
if [ "$agent_approve" != "no" ] || [ "$agent_secrets" != "no" ] || [ "$agent_adapter_write" != "no" ] || [ "$agent_rb_status" != "no" ] || [ "$agent_patch_pr" != "no" ]; then
  die "sre-agent RBAC check failed (update_approvals=$agent_approve get_secrets=$agent_secrets create_tooladapters=$agent_adapter_write rb_status=$agent_rb_status patch_pathruns=$agent_patch_pr)"
fi

human_rb_status="$("$KUBECTL" auth can-i update resourcebindings --subresource=status -n payment-prod --as=demo-human 2>/dev/null || true)"
human_patch_pr="$("$KUBECTL" auth can-i patch pathruns -n payment-prod --as=demo-human 2>/dev/null || true)"
info "demo-human update resourcebindings/status:    $human_rb_status (want: no)"
info "demo-human patch pathruns (emergency stop):   $human_patch_pr (want: yes)"
if [ "$human_rb_status" != "no" ] || [ "$human_patch_pr" != "yes" ]; then
  die "demo-human RBAC check failed (rb_status=$human_rb_status patch_pathruns=$human_patch_pr)"
fi

SUBMITTER="$("$KUBECTL" auth whoami -o jsonpath='{.status.userInfo.username}' 2>/dev/null || true)"
[ -n "$SUBMITTER" ] || SUBMITTER="kubernetes-admin"
info "submitter identity (envkernel.io/submitted-by): $SUBMITTER"

adm_out=""
adm_rc=0
adm_out="$("$KUBECTL" create --dry-run=server -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: malformed-admission-check
  namespace: payment-prod
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: ""}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "check:malformed-admission"
EOF
)" || adm_rc=$?
[ "$adm_rc" -ne 0 ] || die "admission check failed: malformed PathRun was unexpectedly accepted"
case "$adm_out" in
  *ValidatingAdmissionPolicy*"goldenPathRef.name is required"*)
    info "admission rejects malformed PathRun:    yes" ;;
  *)
    die "admission check failed with unexpected error: $adm_out" ;;
esac

# Routing must come from the ToolAdapter registration, never submitter
# inputs (ADR-0005 C1): admission rejects inputs.toolTaskQueue.
adm_route_out=""
adm_route_rc=0
adm_route_out="$("$KUBECTL" create --dry-run=server -f - 2>&1 <<EOF
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: routing-input-admission-check
  namespace: payment-prod
  annotations:
    envkernel.io/submitted-by: "$SUBMITTER"
spec:
  goldenPathRef: {kind: GoldenPath, name: config-rollback}
  agentRef: {kind: AgentDefinition, name: sre-agent}
  targetRef: {kind: ResourceBinding, name: payment-config}
  dedupeKey: "check:routing-input"
  inputs: {toolTaskQueue: "attacker-chosen-queue"}
EOF
)" || adm_route_rc=$?
[ "$adm_route_rc" -ne 0 ] || die "admission check failed: PathRun with inputs.toolTaskQueue was unexpectedly accepted"
case "$adm_route_out" in
  *ValidatingAdmissionPolicy*"tool routing is resolved from the ToolAdapter registration"*)
    info "admission rejects inputs.toolTaskQueue: yes" ;;
  *)
    die "admission routing check failed with unexpected error: $adm_route_out" ;;
esac

say "env-kernel is up"
info "Project:    payment-prod (AgentDefinition/sre-agent, GoldenPath/config-rollback)"
info "System:     envkernel-system (temporal, controller, worker, fake-model)"
info "Next:       make demo        # five scenes, narrated"
info "Inspect:    KUBECONFIG=$KUBECONFIG kubectl -n payment-prod get pathruns,approvals,evidencebundles"
info "Teardown:   ./scripts/down.sh"
printf '%s\n' "$PROVIDER" > "$TOOLS/provider"
