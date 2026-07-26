#!/usr/bin/env bash
set -Eeuo pipefail
set +x
state=${1:?state required}; amiable=${2:?amiable secret state required}; cloudflare=${3:?cloudflare secret state required}; resources=${4:?resource state required}; dns=${5:?DNS state required}
amiable_changed=$(jq -r '.amiable_changed//false' "$state"); runner_changed=$(jq -r '.runner_changed//false' "$state"); template_changed=$(jq -r '.template_changed//false' "$state")
runner_ref=$(jq -r '.react_agent_runner_ref' "$state"); runner_child=$(jq -r '.react_agent_runner_child_digest' "$state")
rollback_targets=$(mktemp "${RUNNER_TEMP:-/tmp}/rollback-warm-targets.XXXXXX")
rollback_template=$(mktemp "${RUNNER_TEMP:-/tmp}/rollback-sandbox-template.XXXXXX")
rollback_policy=$(mktemp "${RUNNER_TEMP:-/tmp}/rollback-sandbox-networkpolicy.XXXXXX")
trap 'rm -f "$rollback_targets" "$rollback_template" "$rollback_policy"' EXIT
if [[ "$amiable_changed" == true || "$template_changed" == true ]]; then "${ROLLBACK_CAPTURE_COMMAND:-.github/scripts/capture-warm-sandbox-targets.sh}" "$rollback_targets"; fi
.github/scripts/restore-managed-resources.sh "$resources"
.github/scripts/restore-secrets.sh "$amiable" "$cloudflare"
kubectl get sandboxtemplate react-agent-template -n default -o json | jq -cS . >"$rollback_template"
if kubectl get networkpolicy amiable-react-agent-network-policy -n default -o json >"$rollback_policy.raw" 2>"$rollback_policy.stderr"; then
  jq -cS . "$rollback_policy.raw" >"$rollback_policy"
elif grep -qi 'not found' "$rollback_policy.stderr"; then
  jq -cn '{absent:true,kind:"networkpolicy",name:"amiable-react-agent-network-policy",namespace:"default"}' >"$rollback_policy"
else
  cat "$rollback_policy.stderr" >&2; exit 1
fi
rm -f "$rollback_policy.raw" "$rollback_policy.stderr"
if [[ -s "$dns" ]]; then .github/scripts/restore-cloudflare-dns.sh "$dns"; fi
if [[ "$amiable_changed" == true ]]; then
  kubectl rollout restart deployment/llm-proxy-deployment -n default >/dev/null
fi
kubectl rollout status deployment/llm-proxy-deployment -n default --timeout=5m
kubectl rollout status deployment/sandbox-router-deployment -n default --timeout=5m
if [[ "$runner_changed" == true || "$amiable_changed" == true || "$template_changed" == true ]]; then
  if [[ "$amiable_changed" == true || "$template_changed" == true ]]; then
    FORCE_ROTATE_ALL=true FORCE_ROTATE_NAMES_FILE="$rollback_targets" EXPECTED_SANDBOX_TEMPLATE_FILE="$rollback_template" EXPECTED_SANDBOX_NETWORK_POLICY_FILE="$rollback_policy" REACT_AGENT_RUNNER_REF="$runner_ref" REACT_AGENT_RUNNER_CHILD_DIGEST="$runner_child" "${ROLLBACK_ROTATE_COMMAND:-.github/scripts/rotate-warm-sandboxes.sh}"
  else
    EXPECTED_SANDBOX_TEMPLATE_FILE="$rollback_template" EXPECTED_SANDBOX_NETWORK_POLICY_FILE="$rollback_policy" REACT_AGENT_RUNNER_REF="$runner_ref" REACT_AGENT_RUNNER_CHILD_DIGEST="$runner_child" "${ROLLBACK_ROTATE_COMMAND:-.github/scripts/rotate-warm-sandboxes.sh}"
  fi
fi
printf 'Rollback restored resources, exact Secrets, DNS, and required rollouts.\n'
