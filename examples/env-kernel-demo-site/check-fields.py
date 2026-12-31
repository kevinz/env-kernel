#!/usr/bin/env python3
"""Verify every bundle field path app.js references exists in both real
bundles, and that each path's leaf token actually appears in app.js.
Run from repo root: python3 examples/env-kernel-demo-site/check-fields.py"""
import json, pathlib, sys

ROOT = pathlib.Path(__file__).resolve().parents[2]
APP = (ROOT / "examples/env-kernel-demo-site/app.js").read_text()
PATHS = [
    "schemaVersion", "generatedAt", "commit",
    "source.mode", "source.clusterName",
    "honesty.hs256DemoSigning", "honesty.ed25519", "honesty.riskCheckSimulated",
    "honesty.syncAuth", "honesty.snapshotFreshnessSeconds", "honesty.networkPolicy",
    "verdict.passed", "verdict.passedScripts", "verdict.totalScripts",
    "verdict.totalEvents", "verdict.summary",
    "environmentEnvelope.agentHome.kind", "environmentEnvelope.agentHome.namespace",
    "environmentEnvelope.agentHome.name", "environmentEnvelope.agentPathContract.kind",
    "environmentEnvelope.agentPathContract.namespace",
    "environmentEnvelope.agentPathContract.name",
    "environmentEnvelope.boundaryOwners[].boundary",
    "environmentEnvelope.boundaryOwners[].owner",
    "environmentEnvelope.boundaryOwners[].entities",
    "environmentEnvelope.executionHandle", "environmentEnvelope.gateMechanisms",
    "environmentEnvelope.evidenceLocations", "securityProbes",
    "scripts[].id", "scripts[].title", "scripts[].executionOrder",
    "scripts[].passed", "scripts[].claim",
    "scripts[].entities[].kind", "scripts[].entities[].namespace",
    "scripts[].entities[].name", "scripts[].entities[].role",
    "scripts[].entities[].changeInScript",
    "scripts[].events[].index", "scripts[].events[].timestamp",
    "scripts[].events[].phase", "scripts[].events[].actor",
    "scripts[].events[].summary", "scripts[].events[].entity.kind",
    "scripts[].events[].entity.namespace", "scripts[].events[].entity.name",
    "scripts[].events[].resourceRef", "scripts[].events[].resourceVersion",
    "scripts[].events[].configChange.field", "scripts[].events[].configChange.before",
    "scripts[].events[].configChange.after", "scripts[].events[].configChange.note",
    "scripts[].events[].statusChange.field", "scripts[].events[].statusChange.before",
    "scripts[].events[].statusChange.after",
    "scripts[].events[].statusChange.resourceVersion",
    "scripts[].events[].statusChange.note",
    "scripts[].events[].httpStatus", "scripts[].events[].reasonCode",
    "scripts[].events[].gate.httpStatus", "scripts[].events[].gate.decision",
    "scripts[].events[].gate.reasonCode", "scripts[].events[].gate.ruleBasis",
    "scripts[].events[].gate.policyDigest",
    "scripts[].events[].gate.snapshotAgeSeconds",
    "scripts[].events[].correlationId", "scripts[].events[].agentBehavior",
    "scripts[].events[].evidenceRef.consumer",
    "scripts[].events[].evidenceRef.provider",
    "scripts[].events[].evidenceRef.providerEvidenceDigest",
    "scripts[].events[].evidenceRef.credentialRef",
    "scripts[].events[].evidenceRef.correlationId",
]

def exists(obj, path):
    parts = path.split(".")
    cur = [obj]
    for p in parts:
        nxt = []
        for o in cur:
            if p.endswith("[]"):
                v = o.get(p[:-2]) if isinstance(o, dict) else None
                if isinstance(v, list) and v:
                    nxt.extend(v)
            elif isinstance(o, dict) and p in o:
                nxt.append(o[p])
        if not nxt:
            return False
        cur = nxt
    return True

fail = 0
for name in ("evidence-bundle.json", "baseline-bundle.json"):
    b = json.loads((ROOT / "examples/env-kernel-service-binding/evidence" / name).read_text())
    for p in PATHS:
        leaf = p.split(".")[-1].replace("[]", "")
        if leaf not in APP:
            print(f"FAIL app.js does not reference {p}"); fail += 1
        if not exists(b, p):
            print(f"FAIL {name} missing {p}"); fail += 1
print(f"checked {len(PATHS)} field paths x 2 bundles; failures={fail}")
sys.exit(1 if fail else 0)
