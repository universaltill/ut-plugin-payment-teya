#!/usr/bin/env bash
# Teya sandbox smoke run through the cloud provider engine (ut-cloud, build tag
# providersmoke). Partner client pair from the ENVIRONMENT only:
#   TEYA_SANDBOX_CLIENT_ID, TEYA_SANDBOX_CLIENT_SECRET
# (never an argument, never a file). Prints pass/fail per step and masked refs.
# To read them from Key Vault instead, use unitill/temp/teya-sandbox-run.sh.
set -euo pipefail
set +x
here="$(cd "$(dirname "$0")/.." && pwd)"
cloud="${SMOKE_CLOUD_DIR:-$here/../wt-cloud-stripeapp}"
: "${TEYA_SANDBOX_CLIENT_ID:?set in the environment}" "${TEYA_SANDBOX_CLIENT_SECRET:?set in the environment}"
export SMOKE_PARTNER_CLIENT_ID="$TEYA_SANDBOX_CLIENT_ID" SMOKE_PARTNER_CLIENT_SECRET="$TEYA_SANDBOX_CLIENT_SECRET"
export SMOKE_MANIFEST="$here/manifest.json" SMOKE_PLAN="$here/scripts/sandbox-smoke.plan.json" SMOKE_ENV=test
cd "$cloud"
exec go test -tags providersmoke -run '^TestLiveSandboxSmoke$' -count=1 -timeout 30m -v ./internal/providerconnect/
