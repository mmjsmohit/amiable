#!/usr/bin/env bash
set -Eeuo pipefail
dir=${1:?usage: capture-managed-resources.sh <state-directory>}
umask 077; mkdir -p "$dir"
resources=(
  'deployment default llm-proxy-deployment' 'service default llm-proxy-svc'
  'deployment default sandbox-router-deployment' 'service default sandbox-router-svc'
  'sandboxtemplate default react-agent-template' 'sandboxwarmpool default react-agent-warm-pool'
  'networkpolicy default amiable-react-agent-network-policy'
  'ingress default sandbox-router' 'certificate default router-tls'
  'secret default router-tls' 'clusterissuer _cluster letsencrypt-cloudflare'
  'secret cert-manager letsencrypt-cloudflare-account-key'
)
index=0
for item in "${resources[@]}"; do
  read -r kind ns name <<<"$item"; file=$(printf '%s/%02d-%s-%s.json' "$dir" "$index" "$kind" "$name"); ((index+=1))
  args=(get "$kind" "$name" -o json); [[ "$ns" != _cluster ]] && args+=(-n "$ns")
  if kubectl "${args[@]}" >"$file" 2>"$file.stderr"; then rm -f "$file.stderr"
  elif grep -qi 'not found' "$file.stderr"; then jq -cn --arg k "$kind" --arg n "$name" --arg ns "$ns" '{absent:true,kind:$k,name:$n,namespace:$ns}' >"$file"; rm -f "$file.stderr"
  else cat "$file.stderr" >&2; exit 1
  fi
done
