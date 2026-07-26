#!/usr/bin/env bash
set -Eeuo pipefail
dir=${1:?usage: restore-managed-resources.sh <state-directory>}
shopt -s nullglob
for file in "$dir"/*.json; do
  if [[ $(jq -r '.absent//false' "$file") == true ]]; then
    kind=$(jq -r '.kind' "$file"); name=$(jq -r '.name' "$file"); ns=$(jq -r '.namespace' "$file")
    args=(delete "$kind" "$name" --ignore-not-found); [[ "$ns" != _cluster ]] && args+=(-n "$ns")
    kubectl "${args[@]}" >/dev/null
  else
    clean=$(mktemp "${RUNNER_TEMP:-/tmp}/restore-resource.XXXXXX.json")
    jq 'del(.metadata.resourceVersion,.metadata.uid,.metadata.creationTimestamp,.metadata.managedFields,.metadata.generation,.status)' "$file" >"$clean"
    kubectl apply -f "$clean" >/dev/null; rm -f "$clean"
  fi
done
