#!/usr/bin/env python3
"""Check drift between Go API types (api/v1alpha1/types.go) and CRD schemas (config/crd/*.yaml).

Validates:
- All 9 CRD root types match config/crd/*.yaml 1-to-1.
- No x-kubernetes-preserve-unknown-fields: true anywhere.
- No additionalProperties: false anywhere (incompatible with structural schemas + properties).
- Spec and status properties recursively match Go struct json tags, types, and enum values.
- Spec required fields match non-omitempty Go fields (except GitRef.digest, intentionally optional).
- Status has no required fields except Condition items (type, status).
- Top-level openAPIV3Schema has no required fields.
- Every additionalPrinterColumns jsonPath points to a field present in the schema.
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
TYPES_GO = ROOT / "api" / "v1alpha1" / "types.go"
CRD_DIR = ROOT / "config" / "crd"

PRIMITIVE_TYPES = {"string", "bool", "int64"}
# GitRef.digest is intentionally optional in CRD schemas (control-plane locking in
# PathRun.status.pinned is authoritative, ADR-0005).
OPTIONAL_SPEC_EXCEPTIONS = {("GitRef", "digest")}
STATUS_REQUIRED_OVERRIDES = {"Condition": {"type", "status"}}


def parse_types_go(text: str):
    """Parse string enum types, const values, and structs with json tags."""
    enums: dict[str, list[str]] = {}
    enum_types: set[str] = set()
    for m in re.finditer(r"^type\s+(\w+)\s+string\s*$", text, re.MULTILINE):
        enum_types.add(m.group(1))
        enums[m.group(1)] = []

    for m in re.finditer(r"^\s*\w+\s+(\w+)\s*=\s*\"([^\"]+)\"", text, re.MULTILINE):
        tname, val = m.group(1), m.group(2)
        if tname in enum_types:
            enums[tname].append(val)

    structs: dict[str, list[dict]] = {}
    struct_re = re.compile(r"^type\s+(\w+)\s+struct\s*\{(.*?)^\}", re.MULTILINE | re.DOTALL)
    field_re = re.compile(r"^\s*(\w+)\s+([^\s`]+)\s+`([^`]+)`")
    json_tag_re = re.compile(r'json:"([^"]+)"')

    for m in struct_re.finditer(text):
        sname, body = m.group(1), m.group(2)
        fields = []
        for raw_line in body.splitlines():
            line = raw_line.split("//", 1)[0].strip()
            if not line:
                continue
            fm = field_re.match(line)
            if not fm:
                continue
            go_name, go_type, tag = fm.group(1), fm.group(2), fm.group(3)
            jm = json_tag_re.search(tag)
            if not jm:
                continue
            parts = jm.group(1).split(",")
            jname = parts[0]
            if jname == "" or jname == "-":
                continue
            omitempty = "omitempty" in parts[1:]
            fields.append({
                "go_name": go_name,
                "json_name": jname,
                "go_type": go_type,
                "omitempty": omitempty,
            })
        structs[sname] = fields

    roots = {}
    for sname, fields in structs.items():
        by_name = {f["json_name"]: f["go_type"] for f in fields}
        if "spec" in by_name and "status" in by_name:
            roots[sname] = (by_name["spec"], by_name["status"])

    return enums, structs, roots


def check_forbidden_directives(node, path: str, errors: list[str]):
    if isinstance(node, dict):
        if node.get("x-kubernetes-preserve-unknown-fields") is True:
            errors.append(f"{path}: forbidden x-kubernetes-preserve-unknown-fields: true")
        if node.get("additionalProperties") is False:
            errors.append(f"{path}: forbidden additionalProperties: false")
        for k, v in node.items():
            check_forbidden_directives(v, f"{path}.{k}", errors)
    elif isinstance(node, list):
        for i, item in enumerate(node):
            check_forbidden_directives(item, f"{path}[{i}]", errors)


def compare_type(
    go_type: str,
    schema: dict,
    path: str,
    in_status: bool,
    enums: dict[str, list[str]],
    structs: dict[str, list[dict]],
    errors: list[str],
):
    if go_type.startswith("*"):
        compare_type(go_type[1:], schema, path, in_status, enums, structs, errors)
        return

    if go_type.startswith("[]"):
        if schema.get("type") != "array":
            errors.append(f"{path}: expected type=array for {go_type}, got {schema.get('type')!r}")
            return
        items = schema.get("items")
        if not isinstance(items, dict):
            errors.append(f"{path}: array missing items schema for {go_type}")
            return
        compare_type(go_type[2:], items, f"{path}[]", in_status, enums, structs, errors)
        return

    if go_type == "map[string]string":
        if schema.get("type") != "object":
            errors.append(f"{path}: expected type=object for map[string]string, got {schema.get('type')!r}")
        ap = schema.get("additionalProperties")
        if not isinstance(ap, dict) or ap.get("type") != "string":
            errors.append(f"{path}: expected additionalProperties={{type: string}}, got {ap!r}")
        return

    if go_type == "string":
        if schema.get("type") != "string":
            errors.append(f"{path}: expected type=string, got {schema.get('type')!r}")
        if "enum" in schema:
            errors.append(f"{path}: unexpected enum on plain string field")
        return

    if go_type == "bool":
        if schema.get("type") != "boolean":
            errors.append(f"{path}: expected type=boolean, got {schema.get('type')!r}")
        return

    if go_type == "int64":
        if schema.get("type") != "integer" or schema.get("format") != "int64":
            errors.append(
                f"{path}: expected type=integer format=int64, got type={schema.get('type')!r} format={schema.get('format')!r}"
            )
        return

    if go_type in enums:
        if schema.get("type") != "string":
            errors.append(f"{path}: expected type=string for enum {go_type}, got {schema.get('type')!r}")
        got_enum = schema.get("enum")
        want_enum = enums[go_type]
        if got_enum != want_enum:
            errors.append(f"{path}: enum {go_type} mismatch: schema={got_enum!r} vs go={want_enum!r}")
        return

    if go_type in structs:
        compare_struct(go_type, schema, path, in_status, enums, structs, errors)
        return

    errors.append(f"{path}: unsupported Go type {go_type!r}")


def compare_struct(
    struct_name: str,
    schema: dict,
    path: str,
    in_status: bool,
    enums: dict[str, list[str]],
    structs: dict[str, list[dict]],
    errors: list[str],
):
    if schema.get("type") != "object":
        errors.append(f"{path}: expected type=object for struct {struct_name}, got {schema.get('type')!r}")
        return

    props = schema.get("properties")
    if not isinstance(props, dict):
        errors.append(f"{path}: missing properties dict for struct {struct_name}")
        return

    go_fields = {f["json_name"]: f for f in structs[struct_name]}
    go_names = set(go_fields.keys())
    schema_names = set(props.keys())

    for missing in sorted(go_names - schema_names):
        errors.append(f"{path}: missing field {missing!r} (from Go struct {struct_name})")
    for extra in sorted(schema_names - go_names):
        errors.append(f"{path}: extra field {extra!r} not in Go struct {struct_name}")

    # Check required fields
    schema_req = set(schema.get("required", []))
    if in_status:
        want_req = STATUS_REQUIRED_OVERRIDES.get(struct_name, set())
    else:
        want_req = {
            f["json_name"]
            for f in go_fields.values()
            if not f["omitempty"] and (struct_name, f["json_name"]) not in OPTIONAL_SPEC_EXCEPTIONS
        }

    if schema_req != want_req:
        errors.append(
            f"{path}: required mismatch for {struct_name}: schema={sorted(schema_req)} vs expected={sorted(want_req)}"
        )

    for fname in sorted(go_names & schema_names):
        compare_type(
            go_fields[fname]["go_type"],
            props[fname],
            f"{path}.{fname}",
            in_status,
            enums,
            structs,
            errors,
        )


def check_printer_columns(crd_name: str, version: dict, root_schema: dict, errors: list[str]):
    cols = version.get("additionalPrinterColumns", [])
    if not cols:
        errors.append(f"{crd_name}: no additionalPrinterColumns defined")
        return

    for col in cols:
        cname = col.get("name", "<unnamed>")
        jpath = col.get("jsonPath", "")
        if not jpath.startswith("."):
            errors.append(f"{crd_name}: column {cname!r} jsonPath {jpath!r} must start with '.'")
            continue
        if jpath == ".metadata.creationTimestamp":
            continue
        parts = [p for p in jpath.lstrip(".").split(".") if p]
        if not parts:
            errors.append(f"{crd_name}: column {cname!r} has empty jsonPath")
            continue
        if "[" in jpath or "?" in jpath:
            errors.append(f"{crd_name}: column {cname!r} uses unsupported selector jsonPath {jpath!r}")
            continue
        cur = root_schema
        for seg in parts:
            props = cur.get("properties") if isinstance(cur, dict) else None
            if not isinstance(props, dict) or seg not in props:
                errors.append(f"{crd_name}: column {cname!r} jsonPath {jpath!r} does not exist in schema (missing {seg!r})")
                break
            cur = props[seg]


def main() -> int:
    text = TYPES_GO.read_text(encoding="utf-8")
    enums, structs, roots = parse_types_go(text)

    crd_files = sorted(CRD_DIR.glob("*.yaml"))
    if not crd_files:
        print(f"ERROR: no CRD files found in {CRD_DIR}", file=sys.stderr)
        return 1

    errors: list[str] = []
    seen_kinds: set[str] = set()

    for crd_file in crd_files:
        rel = crd_file.relative_to(ROOT)
        try:
            doc = json.loads(crd_file.read_text(encoding="utf-8"))
        except json.JSONDecodeError as exc:
            errors.append(f"{rel}: invalid JSON: {exc}")
            continue

        kind = doc.get("spec", {}).get("names", {}).get("kind")
        if kind not in roots:
            errors.append(f"{rel}: kind {kind!r} not found in Go root types {sorted(roots)}")
            continue
        seen_kinds.add(kind)

        versions = doc.get("spec", {}).get("versions", [])
        if len(versions) != 1:
            errors.append(f"{rel}: expected 1 version, got {len(versions)}")
            continue
        ver = versions[0]
        root_schema = ver.get("schema", {}).get("openAPIV3Schema", {})

        check_forbidden_directives(root_schema, f"{rel}", errors)

        if root_schema.get("required"):
            errors.append(f"{rel}: top-level openAPIV3Schema must not declare required fields (got {root_schema.get('required')})")

        spec_type, status_type = roots[kind]
        root_props = root_schema.get("properties", {})
        if "spec" not in root_props:
            errors.append(f"{rel}: missing properties.spec")
        else:
            compare_struct(spec_type, root_props["spec"], f"{rel}.spec", False, enums, structs, errors)
        if "status" not in root_props:
            errors.append(f"{rel}: missing properties.status")
        else:
            compare_struct(status_type, root_props["status"], f"{rel}.status", True, enums, structs, errors)

        check_printer_columns(str(rel), ver, root_schema, errors)

    for missing_kind in sorted(set(roots) - seen_kinds):
        errors.append(f"missing CRD file for Go root kind {missing_kind!r}")

    if errors:
        print("CRD schema drift check FAILED:", file=sys.stderr)
        for err in errors:
            print(f"  - {err}", file=sys.stderr)
        return 1

    print(f"CRD schema drift check PASS ({len(seen_kinds)} CRDs match api/v1alpha1/types.go)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
