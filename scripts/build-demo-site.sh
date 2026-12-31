#!/usr/bin/env bash
# Assemble the Stage 2 visitor demo site (zero-dependency static replay)
# into dist/demo-site/. No network, no npm. Fails if either bundle leaks
# a secret marker (same zero-tolerance rule as evidencebundle.Validate).
set -euo pipefail
cd "$(dirname "$0")/.."

SRC="examples/env-kernel-demo-site"
EVIDENCE="examples/env-kernel-service-binding/evidence"
OUT="dist/demo-site"

for f in "$SRC/index.html" "$SRC/app.js" "$SRC/style.css" \
         "$EVIDENCE/evidence-bundle.json" "$EVIDENCE/baseline-bundle.json"; do
  [ -f "$f" ] || { echo "[error] missing $f" >&2; exit 1; }
done

# Secret hygiene: fail on actual secret material — JWT header prefix,
# demo secret values, or OBO_SIGNING_KEY / SYNC_TOKEN appearing as a
# key=value assignment. A bare prose mention of the env-var name (the
# Stage 1 bundle itself says "不含原始 OBO token、SYNC_TOKEN 或…") is not
# a leak; Stage 1 evidencebundle.Validate likewise scans values, not names.
for f in "$EVIDENCE/evidence-bundle.json" "$EVIDENCE/baseline-bundle.json"; do
  if grep -Eq 'eyJhbGci|demo-only-(hs256-key|sync-token)-do-not-use-in-production|(OBO_SIGNING_KEY|SYNC_TOKEN)["'"'"']?[[:space:]]*[:=]' "$f"; then
    echo "[error] secret material found in $f; refusing to publish" >&2
    exit 1
  fi
  python3 -m json.tool "$f" >/dev/null || { echo "[error] invalid JSON: $f" >&2; exit 1; }
done

rm -rf "$OUT"
mkdir -p "$OUT/data"
cp "$SRC/index.html" "$SRC/app.js" "$SRC/style.css" "$OUT/"
cp "$EVIDENCE/evidence-bundle.json" "$OUT/data/evidence-bundle.json"
cp "$EVIDENCE/baseline-bundle.json" "$OUT/data/baseline-bundle.json"
printf 'dist/\n' > dist/.gitignore

echo "[ok] demo site assembled at $OUT"
find "$OUT" -type f -exec ls -l {} \;
