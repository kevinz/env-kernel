#!/usr/bin/env python3
"""Static RBAC and ServiceAccount token checks across kernel & extension manifests.

Parses:
  - config/deploy/deploy.yaml
  - config/rbac/rbac.yaml
  - examples/env-kernel-dataset/manifests/project.yaml
  - examples/env-kernel-dataset/manifests/worker.yaml
  - examples/env-kernel-gate-prometheus/manifests/project.yaml
  - examples/env-kernel-gate-prometheus/manifests/worker.yaml

Asserts:
  1. Every worker/executor Deployment sets automountServiceAccountToken: false.
  2. Controller ClusterRole grants no access to secrets (or '*'), references only
     the 8 active envkernel.io resources (no removed CRDs), retains get/list/watch
     on pathruns (for dedupe checks) with no write access to pathruns main resource
     (status writes go via pathruns/status), and grants no write access to
     resourcebindings / resourcebindings/status (anti-self-binding).
  3. Agent Roles grant no access to secrets, no update/patch/'*' on approvals,
     no update/patch/delete/'*' on pathruns or pathruns/status (agents cannot
     trigger cross-run emergency stops), and no write access to
     resourcebindings or resourcebindings/status (anti-self-binding).
  4. Approver Roles grant patch on pathruns (for emergency stop), no create/update/
     delete/'*' on pathruns, no write access to resourcebindings or
     resourcebindings/status (anti-self-binding), and no access to secrets.
  5. Approver RoleBindings bind ONLY the three demo User subjects:
     demo-human, demo-data-owner, demo-sre-lead.
"""

from __future__ import annotations

import sys
from pathlib import Path

try:
    import yaml
except ImportError as exc:
    print(f"ERROR: PyYAML is required ({exc})", file=sys.stderr)
    sys.exit(2)

ROOT = Path(__file__).resolve().parents[2]
MANIFEST_FILES = [
    ROOT / "config/deploy/deploy.yaml",
    ROOT / "config/rbac/rbac.yaml",
    ROOT / "examples/env-kernel-dataset/manifests/project.yaml",
    ROOT / "examples/env-kernel-dataset/manifests/worker.yaml",
    ROOT / "examples/env-kernel-gate-prometheus/manifests/project.yaml",
    ROOT / "examples/env-kernel-gate-prometheus/manifests/worker.yaml",
]

EXPECTED_WORKERS = {
    "envkernel-worker",
    "envkernel-sre-worker",
    "env-kernel-dataset-worker",
    "env-kernel-gate-prometheus-worker",
}
EXPECTED_APPROVER_SUBJECTS = {
    ("User", "demo-human"),
    ("User", "demo-data-owner"),
    ("User", "demo-sre-lead"),
}
EXPECTED_PROJECT_NAMESPACES = {
    "payment-prod",
    "analytics-prod",
    "payment-metrics-prod",
}
WRITE_VERBS = {"create", "update", "patch", "delete", "deletecollection", "*"}
ALLOWED_KERNEL_RESOURCES = {
    "agentdefinitions",
    "goldenpaths",
    "pathruns",
    "toolgrants",
    "tooladapters",
    "approvals",
    "evidencebundles",
    "resourcebindings",
}


def is_secret_resource(res: str) -> bool:
    return res == "secrets" or res.startswith("secrets/") or res == "*"


def is_approval_resource(res: str) -> bool:
    return res == "approvals" or res.startswith("approvals/") or res == "*"


def is_resourcebinding_resource(res: str) -> bool:
    return res == "resourcebindings" or res.startswith("resourcebindings/") or res == "*"


def is_pathrun_resource(res: str) -> bool:
    return res == "pathruns" or res.startswith("pathruns/") or res == "*"


def main() -> int:
    errors: list[str] = []
    seen_workers: set[str] = set()
    seen_controllers: set[str] = set()
    seen_agent_namespaces: set[str] = set()
    seen_approver_patch_namespaces: set[str] = set()
    approver_bindings = 0
    approver_subjects: set[tuple[str, str]] = set()
    worker_count = 0
    agent_role_count = 0
    approver_role_count = 0

    for path in MANIFEST_FILES:
        rel = path.relative_to(ROOT)
        if not path.is_file():
            errors.append(f"{rel}: manifest file not found")
            continue
        try:
            docs = list(yaml.safe_load_all(path.read_text(encoding="utf-8")))
        except yaml.YAMLError as exc:
            errors.append(f"{rel}: YAML parse error: {exc}")
            continue

        for doc in docs:
            if not isinstance(doc, dict):
                continue
            kind = doc.get("kind", "")
            meta = doc.get("metadata") or {}
            name = str(meta.get("name", ""))
            ns = str(meta.get("namespace", ""))

            if kind == "Deployment":
                pod_spec = (
                    (doc.get("spec") or {})
                    .get("template", {})
                    .get("spec", {})
                )
                sa_name = str(pod_spec.get("serviceAccountName", ""))
                marker = f"{name} {sa_name}".lower()
                if "worker" in marker or "executor" in marker:
                    worker_count += 1
                    seen_workers.add(name)
                    automount = pod_spec.get("automountServiceAccountToken")
                    if automount is not False:
                        errors.append(
                            f"{rel}: Deployment/{name} must set "
                            f"spec.template.spec.automountServiceAccountToken: false (got {automount!r})"
                        )

            elif kind == "ClusterRole" and "controller" in name.lower():
                seen_controllers.add(name)
                controller_pathrun_read_verbs: set[str] = set()
                for idx, rule in enumerate(doc.get("rules") or []):
                    api_groups = [str(g) for g in (rule.get("apiGroups") or [])]
                    resources = [str(r) for r in (rule.get("resources") or [])]
                    verbs = [str(v) for v in (rule.get("verbs") or [])]
                    for res in resources:
                        if "envkernel.io" in api_groups and res.split("/", 1)[0] not in ALLOWED_KERNEL_RESOURCES:
                            errors.append(
                                f"{rel}: ClusterRole/{name} rule[{idx}] references non-existent or removed "
                                f"envkernel.io resource {res!r}"
                            )
                        if res == "pathruns" and "envkernel.io" in api_groups:
                            controller_pathrun_read_verbs.update(verbs)
                        if is_secret_resource(res):
                            errors.append(
                                f"{rel}: ClusterRole/{name} rule[{idx}] grants disallowed resource {res!r}"
                            )
                        if is_resourcebinding_resource(res):
                            bad_verbs = [v for v in verbs if v in WRITE_VERBS]
                            if bad_verbs:
                                errors.append(
                                    f"{rel}: ClusterRole/{name} rule[{idx}] grants write {bad_verbs} "
                                    f"on {res!r} (controller must be read-only on ResourceBinding)"
                                )
                        if res in ("pathruns", "*"):
                            bad_verbs = [v for v in verbs if v in WRITE_VERBS]
                            if bad_verbs:
                                errors.append(
                                    f"{rel}: ClusterRole/{name} rule[{idx}] grants write {bad_verbs} "
                                    f"on {res!r} (controller may write pathruns/status only)"
                                )
                missing_read = {"get", "list", "watch"} - controller_pathrun_read_verbs
                if missing_read:
                    errors.append(
                        f"{rel}: ClusterRole/{name} missing required read verbs {sorted(missing_read)} on 'pathruns'"
                    )

            elif kind in ("Role", "ClusterRole") and "agent" in name.lower():
                agent_role_count += 1
                if ns:
                    seen_agent_namespaces.add(ns)
                for idx, rule in enumerate(doc.get("rules") or []):
                    api_groups = [str(g) for g in (rule.get("apiGroups") or [])]
                    resources = [str(r) for r in (rule.get("resources") or [])]
                    verbs = [str(v) for v in (rule.get("verbs") or [])]
                    for res in resources:
                        if "envkernel.io" in api_groups and res.split("/", 1)[0] not in ALLOWED_KERNEL_RESOURCES:
                            errors.append(
                                f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] references non-existent or removed "
                                f"envkernel.io resource {res!r}"
                            )
                        if is_secret_resource(res):
                            errors.append(
                                f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] grants disallowed resource {res!r}"
                            )
                        if is_approval_resource(res):
                            bad_verbs = [v for v in verbs if v in ("update", "patch", "*")]
                            if bad_verbs:
                                errors.append(
                                    f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] grants "
                                    f"{bad_verbs} on {res!r}"
                                )
                        if is_resourcebinding_resource(res):
                            bad_verbs = [v for v in verbs if v in WRITE_VERBS]
                            if bad_verbs:
                                errors.append(
                                    f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] grants write "
                                    f"{bad_verbs} on {res!r} (self-binding forbidden)"
                                )
                        if is_pathrun_resource(res):
                            bad_verbs = [
                                v for v in verbs
                                if v in ("update", "patch", "delete", "deletecollection", "*")
                                or (res != "pathruns" and v in WRITE_VERBS)
                            ]
                            if bad_verbs:
                                errors.append(
                                    f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] grants "
                                    f"{bad_verbs} on {res!r} (agents must not patch/update/delete PathRuns)"
                                )

            elif kind in ("Role", "ClusterRole") and "approver" in name.lower():
                approver_role_count += 1
                has_pathrun_patch = False
                for idx, rule in enumerate(doc.get("rules") or []):
                    api_groups = [str(g) for g in (rule.get("apiGroups") or [])]
                    resources = [str(r) for r in (rule.get("resources") or [])]
                    verbs = [str(v) for v in (rule.get("verbs") or [])]
                    for res in resources:
                        if "envkernel.io" in api_groups and res.split("/", 1)[0] not in ALLOWED_KERNEL_RESOURCES:
                            errors.append(
                                f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] references non-existent or removed "
                                f"envkernel.io resource {res!r}"
                            )
                        if is_secret_resource(res):
                            errors.append(
                                f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] grants disallowed resource {res!r}"
                            )
                        if is_resourcebinding_resource(res):
                            bad_verbs = [v for v in verbs if v in WRITE_VERBS]
                            if bad_verbs:
                                errors.append(
                                    f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] grants write "
                                    f"{bad_verbs} on {res!r} (self-binding forbidden)"
                                )
                        if res == "pathruns":
                            if "patch" in verbs:
                                has_pathrun_patch = True
                            bad_verbs = [v for v in verbs if v in ("create", "update", "delete", "deletecollection", "*")]
                            if bad_verbs:
                                errors.append(
                                    f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] grants excessive verbs "
                                    f"{bad_verbs} on 'pathruns' (only get/list/watch/patch allowed)"
                                )
                        elif res.startswith("pathruns/") or res == "evidencebundles" or res.startswith("evidencebundles/"):
                            bad_verbs = [v for v in verbs if v in WRITE_VERBS]
                            if bad_verbs:
                                errors.append(
                                    f"{rel}: {kind}/{name} (ns={ns}) rule[{idx}] grants write "
                                    f"{bad_verbs} on {res!r}"
                                )
                if has_pathrun_patch and ns:
                    seen_approver_patch_namespaces.add(ns)

            elif kind in ("RoleBinding", "ClusterRoleBinding"):
                role_ref = doc.get("roleRef") or {}
                role_name = str(role_ref.get("name", ""))
                if "approver" in role_name.lower():
                    approver_bindings += 1
                    subjects = doc.get("subjects") or []
                    if not subjects:
                        errors.append(
                            f"{rel}: {kind}/{name} (ns={ns}) binds approver role with no subjects"
                        )
                    for subj in subjects:
                        skind = str((subj or {}).get("kind", ""))
                        sname = str((subj or {}).get("name", ""))
                        if skind != "User":
                            errors.append(
                                f"{rel}: {kind}/{name} (ns={ns}) approver subject must be kind=User "
                                f"(got {skind}:{sname})"
                            )
                        pair = (skind, sname)
                        if pair not in EXPECTED_APPROVER_SUBJECTS:
                            errors.append(
                                f"{rel}: {kind}/{name} (ns={ns}) unexpected approver subject {skind}:{sname}"
                            )
                        approver_subjects.add(pair)

    for missing in sorted(EXPECTED_WORKERS - seen_workers):
        errors.append(f"expected worker Deployment {missing!r} not found")
    if "envkernel-controller" not in seen_controllers:
        errors.append("expected ClusterRole 'envkernel-controller' not found")
    for missing_ns in sorted(EXPECTED_PROJECT_NAMESPACES - seen_agent_namespaces):
        errors.append(f"expected agent Role in namespace {missing_ns!r} not found")
    for missing_ns in sorted(EXPECTED_PROJECT_NAMESPACES - seen_approver_patch_namespaces):
        errors.append(f"expected approver Role with pathruns:patch in namespace {missing_ns!r} not found")
    if approver_bindings != 3:
        errors.append(f"expected exactly 3 approver bindings, found {approver_bindings}")
    if approver_subjects != EXPECTED_APPROVER_SUBJECTS:
        errors.append(
            f"approver subjects mismatch: got={sorted(approver_subjects)} "
            f"want={sorted(EXPECTED_APPROVER_SUBJECTS)}"
        )

    if errors:
        print("RBAC static check FAILED:", file=sys.stderr)
        for err in errors:
            print(f"  - {err}", file=sys.stderr)
        return 1

    print(
        f"RBAC static check PASS (workers={worker_count}, controllers={len(seen_controllers)}, "
        f"agentRoles={agent_role_count}, approverRoles={approver_role_count}, "
        f"approverBindings={approver_bindings})"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
