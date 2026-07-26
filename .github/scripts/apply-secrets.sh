#!/usr/bin/env bash
set -Eeuo pipefail
set +x

die() { printf 'apply-secrets: %s\n' "$*" >&2; exit 1; }
emit() { [[ -n "${GITHUB_OUTPUT:-}" ]] && printf '%s=%s\n' "$1" "$2" >>"$GITHUB_OUTPUT"; }

: "${LLM_API_KEY:?LLM_API_KEY is required}"
: "${R2_BUCKET:?R2_BUCKET is required}"
: "${R2_REGION:?R2_REGION is required}"
: "${R2_ENDPOINT:?R2_ENDPOINT is required}"
: "${R2_ACCESS_KEY:?R2_ACCESS_KEY is required}"
: "${R2_SECRET_KEY:?R2_SECRET_KEY is required}"
: "${CLOUDFLARE_API_TOKEN:?CLOUDFLARE_API_TOKEN is required}"
# Shared secret the primary backend signs project-bind requests with and each
# sandbox verifies. Required: without it every bind is rejected (fail closed),
# so no project could ever be provisioned.
: "${SANDBOX_BIND_SECRET:?SANDBOX_BIND_SECRET is required}"

tmp=${RUNNER_TEMP:-/tmp}
umask 077
desired_amiable=$(mktemp "$tmp/amiable-secret.desired.XXXXXX.json")
desired_cf=$(mktemp "$tmp/cloudflare-secret.desired.XXXXXX.json")
live_amiable=${AMI_SECRET_ROLLBACK_FILE:-$tmp/amiable-secret.previous.json}
live_cf=${CF_SECRET_ROLLBACK_FILE:-$tmp/cloudflare-secret.previous.json}
trap 'rm -f "$desired_amiable" "$desired_cf"' EXIT

python3 - "$desired_amiable" "$desired_cf" <<'PY'
import base64, json, os, sys
def b(name): return base64.b64encode(os.environ[name].encode()).decode()
amiable = {"apiVersion":"v1","kind":"Secret","metadata":{"name":"amiable-secrets","namespace":"default"},"type":"Opaque","data":{
 "llm-api-key":b("LLM_API_KEY"), "r2-bucket":b("R2_BUCKET"), "r2-region":b("R2_REGION"),
 "r2-endpoint":b("R2_ENDPOINT"), "r2-access-key":b("R2_ACCESS_KEY"), "r2-secret-key":b("R2_SECRET_KEY"),
 "sandbox-bind-secret":b("SANDBOX_BIND_SECRET")}}
cf = {"apiVersion":"v1","kind":"Secret","metadata":{"name":"cloudflare-api-token","namespace":"cert-manager"},"type":"Opaque","data":{"api-token":b("CLOUDFLARE_API_TOKEN")}}
for path, value in ((sys.argv[1], amiable), (sys.argv[2], cf)):
    with open(path, "w") as f: json.dump(value, f, sort_keys=True, separators=(",", ":"))
PY

capture_live() {
  local ns=$1 name=$2 path=$3
  if kubectl get secret "$name" -n "$ns" -o json >"$path" 2>"$path.stderr"; then
    rm -f "$path.stderr"
  else
    if grep -qi 'not found' "$path.stderr"; then printf '{"absent":true}\n' >"$path"; rm -f "$path.stderr"; else cat "$path.stderr" >&2; rm -f "$path.stderr"; die "failed to read $ns/$name"; fi
  fi
  chmod 600 "$path"
}
hash_data() { jq -cS '.data // {}' "$1" | sha256sum | cut -d' ' -f1; }
changed() {
  local live=$1 desired=$2
  [[ $(jq -r '.absent // false' "$live") == true ]] && return 0
  [[ $(hash_data "$live") != $(hash_data "$desired") ]]
}

capture_live default amiable-secrets "$live_amiable"
capture_live cert-manager cloudflare-api-token "$live_cf"
amiable_changed=false; cf_changed=false
if changed "$live_amiable" "$desired_amiable"; then amiable_changed=true; fi
if changed "$live_cf" "$desired_cf"; then cf_changed=true; fi
reconcile_exact() {
  local live=$1 desired=$2 ns=$3 name=$4 expected_keys=$5 write readback
  write=$(mktemp "$tmp/secret-write.XXXXXX.json")
  if [[ $(jq -r '.absent // false' "$live") == true ]]; then
    cp "$desired" "$write"; kubectl create -f "$write" >/dev/null
  else
    jq --arg rv "$(jq -r '.metadata.resourceVersion' "$live")" '.metadata.resourceVersion=$rv' "$desired" >"$write"
    kubectl replace -f "$write" >/dev/null
  fi
  readback=$(mktemp "$tmp/secret-readback.XXXXXX.json")
  kubectl get secret "$name" -n "$ns" -o json >"$readback"
  [[ $(jq -r '.data|keys|sort|join(",")' "$readback") == "$expected_keys" ]] || die "$ns/$name key set differs after write"
  [[ $(hash_data "$readback") == $(hash_data "$desired") ]] || die "$ns/$name data differs after write"
  rm -f "$write" "$readback"
}
reconcile_exact "$live_amiable" "$desired_amiable" default amiable-secrets 'llm-api-key,r2-access-key,r2-bucket,r2-endpoint,r2-region,r2-secret-key,sandbox-bind-secret'
reconcile_exact "$live_cf" "$desired_cf" cert-manager cloudflare-api-token 'api-token'
emit amiable_changed "$amiable_changed"
emit cloudflare_changed "$cf_changed"
printf 'amiable-secrets changed: %s\ncloudflare-api-token changed: %s\n' "$amiable_changed" "$cf_changed"
