#!/usr/bin/env bash
set -Eeuo pipefail
set +x
die() { printf 'restore-secrets: %s\n' "$*" >&2; exit 1; }
restore_one() {
  local file=$1 ns=$2 name=$3 expected=$4 clean live
  [[ -f "$file" ]] || die "rollback file missing for $ns/$name"
  if [[ $(jq -r '.absent//false' "$file") == true ]]; then kubectl delete secret "$name" -n "$ns" --ignore-not-found >/dev/null; return; fi
  clean=$(mktemp "${RUNNER_TEMP:-/tmp}/restore-secret.XXXXXX.json")
  if live=$(kubectl get secret "$name" -n "$ns" -o json 2>/dev/null); then
    jq --arg rv "$(jq -r '.metadata.resourceVersion' <<<"$live")" 'del(.metadata.uid,.metadata.creationTimestamp,.metadata.managedFields,.metadata.generation)|.metadata.resourceVersion=$rv' "$file" >"$clean"
    kubectl replace -f "$clean" >/dev/null
  else
    jq 'del(.metadata.resourceVersion,.metadata.uid,.metadata.creationTimestamp,.metadata.managedFields,.metadata.generation)' "$file" >"$clean"
    kubectl create -f "$clean" >/dev/null
  fi
  live=$(kubectl get secret "$name" -n "$ns" -o json)
  [[ $(jq -r '.data|keys|sort|join(",")' <<<"$live") == "$expected" ]] || die "restored key set mismatch for $ns/$name"
  [[ $(jq -cS '.data' <<<"$live" | sha256sum | cut -d' ' -f1) == $(jq -cS '.data' "$file" | sha256sum | cut -d' ' -f1) ]] || die "restored data mismatch for $ns/$name"
  rm -f "$clean"
}
restore_one "${1:?amiable rollback file required}" default amiable-secrets 'llm-api-key,r2-access-key,r2-bucket,r2-endpoint,r2-region,r2-secret-key,sandbox-bind-secret'
restore_one "${2:?cloudflare rollback file required}" cert-manager cloudflare-api-token 'api-token'
