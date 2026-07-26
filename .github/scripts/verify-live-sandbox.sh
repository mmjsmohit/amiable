#!/usr/bin/env bash
set -Eeuo pipefail
: "${ROUTER_DOMAIN:?}"
claim="deploy-smoke-${GITHUB_RUN_ID:-local}-${GITHUB_RUN_ATTEMPT:-1}"
claim=${claim,,}; claim=${claim:0:63}; claim=${claim%-}
cleanup() { kubectl delete sandboxclaim "$claim" -n default --ignore-not-found --wait=false >/dev/null 2>&1 || true; }
trap cleanup EXIT
pool_uid=$(kubectl get sandboxwarmpool react-agent-warm-pool -n default -o jsonpath='{.metadata.uid}')
preclaim=$(kubectl get sandboxes -n default -o json)
mapfile -t warm_names < <(jq -r --arg uid "$pool_uid" '.items[]|select(any(.metadata.ownerReferences[]?;.kind=="SandboxWarmPool" and .uid==$uid))|.metadata.name' <<<"$preclaim")
(( ${#warm_names[@]} > 0 )) || { printf 'No pool-owned Sandbox available for adoption test.\n' >&2; exit 1; }
cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxClaim
metadata:
  name: $claim
  namespace: default
spec:
  warmPoolRef:
    name: react-agent-warm-pool
EOF
kubectl wait sandboxclaim "$claim" -n default --for=condition=Ready --timeout=10m
sandbox=$(kubectl get sandboxclaim "$claim" -n default -o jsonpath='{.status.sandbox.name}')
[[ -n "$sandbox" ]] || { printf 'Claim did not report its Sandbox.\n' >&2; exit 1; }
printf '%s\n' "${warm_names[@]}" | grep -Fxq "$sandbox" || { printf 'Claim cold-started instead of adopting a pre-existing warm Sandbox.\n' >&2; exit 1; }
claim_uid=$(kubectl get sandboxclaim "$claim" -n default -o jsonpath='{.metadata.uid}')
adopted=$(kubectl get sandbox "$sandbox" -n default -o json)
jq -e --arg uid "$claim_uid" --arg name "$claim" --arg pool_uid "$pool_uid" 'any(.metadata.ownerReferences[]?;.kind=="SandboxClaim" and .uid==$uid and .name==$name) and all(.metadata.ownerReferences[]?;not(.kind=="SandboxWarmPool" and .uid==$pool_uid))' <<<"$adopted" >/dev/null || { printf 'Warm Sandbox ownership did not transfer to the SandboxClaim.\n' >&2; exit 1; }
kubectl wait sandbox "$sandbox" -n default --for=condition=Ready --timeout=10m
curl --fail --silent --show-error "https://$sandbox.5000.$ROUTER_DOMAIN/api/v1/status" >/dev/null
# This endpoint is a broadcast stream and intentionally does not echo client
# frames. A clean close after sending a text frame proves upgrade + bidirectional
# frame handling without waiting for unrelated agent activity.
printf '{"type":"deployment_smoke"}\n' | timeout 30 websocat -E "wss://$sandbox.5000.$ROUTER_DOMAIN/api/v1/ws" >/dev/null
preview=$(curl --fail --silent --show-error "https://$sandbox.3000.$ROUTER_DOMAIN/")
[[ -n "$preview" ]] || { printf 'Preview response was empty.\n' >&2; exit 1; }
printf 'Disposable claim %s validated Sandbox %s over HTTP, WSS, and preview.\n' "$claim" "$sandbox"
