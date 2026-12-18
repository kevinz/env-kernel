#!/usr/bin/env bash
# Create the simulated payment-config git repository used by the M2 demo.
# The "bad" production config is committed; the Golden Path rolls it back.
set -euo pipefail
REPO="${1:-$HOME/envkernel-demo/payment-config}"
mkdir -p "$REPO/config" "$REPO/secrets"
cd "$REPO"
if [ ! -d .git ]; then
  git init -b main >/dev/null
fi
cat > config/payment.yaml <<'EOF'
timeout_ms: 30000
retries: 10
feature_flag: experimental
EOF
cat > secrets/README.md <<'EOF'
Placeholder only. Real secrets never live in this demo repo, and the
Cedar policy forbids agent proposals that touch secrets/**.
EOF
git add -A
if ! git diff --cached --quiet; then
  git -c user.name=demo -c user.email=demo@envkernel.io commit -q -m "demo: bad prod config (timeout 30s, retries 10)"
fi
echo "repo=$REPO"
git log --oneline -3
cat config/payment.yaml
