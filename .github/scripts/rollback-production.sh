#!/usr/bin/env bash
set -Eeuo pipefail
set +x
state=${1:?state required}; amiable=${2:?amiable secret state required}; cloudflare=${3:?cloudflare secret state required}; resources=${4:?resource state required}; dns=${5:?DNS state required}
amiable_changed=$(jq -r '.amiable_changed//false' "$state"); runner_changed=$(jq -r '.runner_changed//false' "$state")
runner_ref=$(jq -r '.react_agent_runner_ref' "$state"); runner_child=$(jq -r '.react_agent_runner_child_digest' "$state")
rollback_targets=$(mktemp "${RUNNER_TEMP:-/tmp}/rollback-warm-targets.XXXXXX")
trap 'rm -f "$rollback_targets"' EXIT
if [[ "$amiable_changed" == true ]]; then "${ROLLBACK_CAPTURE_COMMAND:-.github/scripts/capture-warm-sandbox-targets.sh}" "$rollback_targets"; fi
.github/scripts/restore-managed-resources.sh "$resources"
.github/scripts/restore-secrets.sh "$amiable" "$cloudflare"
if [[ -s "$dns" ]]; then .github/scripts/restore-cloudflare-dns.sh "$dns"; fi
if [[ "$amiable_changed" == true ]]; then
  kubectl rollout restart deployment/llm-proxy-deployment -n default >/dev/null
fi
kubectl rollout status deployment/llm-proxy-deployment -n default --timeout=5m
kubectl rollout status deployment/sandbox-router-deployment -n default --timeout=5m
if [[ "$runner_changed" == true || "$amiable_changed" == true ]]; then
  if [[ "$amiable_changed" == true ]]; then
    FORCE_ROTATE_ALL=true FORCE_ROTATE_NAMES_FILE="$rollback_targets" REACT_AGENT_RUNNER_REF="$runner_ref" REACT_AGENT_RUNNER_CHILD_DIGEST="$runner_child" "${ROLLBACK_ROTATE_COMMAND:-.github/scripts/rotate-warm-sandboxes.sh}"
  else
    REACT_AGENT_RUNNER_REF="$runner_ref" REACT_AGENT_RUNNER_CHILD_DIGEST="$runner_child" "${ROLLBACK_ROTATE_COMMAND:-.github/scripts/rotate-warm-sandboxes.sh}"
  fi
fi
printf 'Rollback restored resources, exact Secrets, DNS, and required rollouts.\n'
