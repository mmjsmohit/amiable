#!/usr/bin/env bash
set -Eeuo pipefail
output=${1:?usage: capture-warm-sandbox-targets.sh <output-file>}
namespace=${SANDBOX_NAMESPACE:-default}; pool=${WARM_POOL_NAME:-react-agent-warm-pool}
pool_uid=$(kubectl get sandboxwarmpool "$pool" -n "$namespace" -o jsonpath='{.metadata.uid}')
all=$(kubectl get sandboxes -n "$namespace" -o json)
: >"$output"
while read -r name; do
  fresh=$(kubectl get sandbox "$name" -n "$namespace" -o json 2>/dev/null) || continue
  jq -e --arg uid "$pool_uid" --arg pool "$pool" 'any(.metadata.ownerReferences[]?;.uid==$uid and .kind=="SandboxWarmPool" and .name==$pool) and all(.metadata.ownerReferences[]?;.kind!="SandboxClaim") and ([((.metadata.annotations//{})+(.metadata.labels//{}))|to_entries[]|select((.key|ascii_downcase|contains("claim")) and (.value|tostring|length>0))]|length==0)' <<<"$fresh" >/dev/null && printf '%s\n' "$name" >>"$output"
done < <(jq -r '.items[].metadata.name' <<<"$all")
sort -u -o "$output" "$output"
