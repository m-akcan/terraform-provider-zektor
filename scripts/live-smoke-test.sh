#!/usr/bin/env bash
# Live smoke test against the real API: builds this provider, creates a throwaway
# database with a role and an IP rule, changes its plan, checks nothing drifts,
# then destroys all of it and checks the database is gone.
#
# Costs a few cents (an AKPG-5, moved to AKPG-10, for a few minutes).
# Needs ZEKTOR_TOKEN with instances:read, instances:write, instances:delete, roles:write.
#
#   ZEKTOR_TOKEN=zk_... scripts/live-smoke-test.sh
set -euo pipefail

: "${ZEKTOR_TOKEN:?Set ZEKTOR_TOKEN to an access token from Settings → Access tokens}"
API=${ZEKTOR_API_URL:-https://api.zektor.io}
repo=$(cd "$(dirname "$0")/.." && pwd)
work="$repo/.smoke"
rm -rf "$work" && mkdir -p "$work/bin" "$work/tf"
exec > >(tee "$work/smoke.log") 2>&1

step() { printf '\n=== %s ===\n' "$*"; }
fail() { printf '\nFAILED: %s\n' "$*"; exit 1; }

step "Building the provider"
(cd "$repo" && GOBIN="$work/bin" go install .)
cat > "$work/terraformrc" <<EOF
provider_installation {
  dev_overrides {
    "m-akcan/zektor" = "$work/bin"
  }
  direct {}
}
EOF
export TF_CLI_CONFIG_FILE="$work/terraformrc" TF_IN_AUTOMATION=1
cd "$work/tf"

name="tf-smoke-$(date +%H%M%S)"
write_config() { # $1 plan, $2 with the IP rule (yes/no)
  cat > main.tf <<EOF
terraform {
  required_providers {
    zektor = { source = "m-akcan/zektor" }
  }
}

provider "zektor" {}

data "zektor_plans" "all" {}
data "zektor_regions" "all" {}

resource "zektor_database" "smoke" {
  name               = "$name"
  plan               = "$1"
  region             = "fsn1"
  version            = "18"
  storage_gb         = 6
  auto_grow          = true
  auto_grow_limit_gb = 20
}

resource "zektor_role" "app" {
  database_id = zektor_database.smoke.id
  name        = "app"
  attributes  = ["pg_read_all_data", "pg_write_all_data"]
}

output "database" {
  value = {
    id      = zektor_database.smoke.id
    status  = zektor_database.smoke.status
    version = zektor_database.smoke.engine_version
    size    = zektor_database.smoke.storage_size_gb
    host    = zektor_database.smoke.host
    port    = zektor_database.smoke.port
    pooled  = zektor_database.smoke.pooled_port
  }
}
output "plans"   { value = [for p in data.zektor_plans.all.plans : p.name] }
output "regions" { value = [for r in data.zektor_regions.all.regions : r.name] }
output "url" {
  value     = zektor_role.app.connection_string
  sensitive = true
}
EOF
  if [[ $2 == yes ]]; then
    cat >> main.tf <<'EOF'

resource "zektor_ip_rule" "doc" {
  database_id = zektor_database.smoke.id
  role_id     = zektor_role.app.id
  cidr        = "203.0.113.7"
  description = "smoke test"
}
EOF
  fi
}

no_drift() {
  set +e
  terraform plan -detailed-exitcode -input=false >"$work/plan.txt" 2>&1
  local code=$?
  set -e
  [[ $code == 0 ]] || { cat "$work/plan.txt"; fail "$1: the plan isn't empty (exit $code)"; }
  echo "no changes after $1"
}

destroyed=false
cleanup() {
  if ! $destroyed && [[ -f terraform.tfstate ]]; then
    step "Cleaning up after a failure"
    terraform destroy -auto-approve -input=false || echo "Destroy failed: delete $name in the dashboard."
  fi
}
trap cleanup EXIT

step "1. Create: database $name (AKPG-5, 6 GB, auto-grow), role app"
write_config AKPG-5 no
terraform apply -auto-approve -input=false
terraform output
id=$(terraform output -json database | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
no_drift "create"

if command -v psql >/dev/null; then
  step "2. Connecting as the role"
  psql "$(terraform output -raw url)" -tAc "select current_user, version()" || fail "couldn't connect with the role's connection string"
else
  step "2. psql not installed: connection test skipped"
fi

step "3. Add an IP rule for the role (203.0.113.7, a documentation address)"
write_config AKPG-5 yes
terraform apply -auto-approve -input=false
grep -q '"cidr": "203.0.113.7"' terraform.tfstate || fail "the rule's address isn't kept as written"
no_drift "the IP rule"

step "4. Change the plan to AKPG-10"
write_config AKPG-10 yes
terraform apply -auto-approve -input=false
terraform output database
no_drift "the plan change"

step "5. Refuse to change the region (must stop the plan, not replace the database)"
sed -i.bak 's/"fsn1"/"hel1"/' main.tf
set +e
terraform plan -input=false >"$work/region.txt" 2>&1
code=$?
set -e
grep -q "Can't change region" "$work/region.txt" && [[ $code != 0 ]] || { cat "$work/region.txt"; fail "a region change wasn't refused"; }
echo "refused, as it should be"
mv main.tf.bak main.tf

step "6. Destroy"
terraform destroy -auto-approve -input=false
destroyed=true
status=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $ZEKTOR_TOKEN" "$API/api/instances/$id")
[[ $status == 404 ]] || fail "database $id still answers ($status) after destroy"
echo "database $id is gone (404)"

step "PASSED"
