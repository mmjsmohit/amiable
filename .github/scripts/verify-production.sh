#!/usr/bin/env bash
set -Eeuo pipefail

die() { printf 'verify-production: %s\n' "$*" >&2; exit 1; }
: "${ROUTER_DOMAIN:?ROUTER_DOMAIN is required}"
: "${INGRESS_CONTROLLER_VERSION:?INGRESS_CONTROLLER_VERSION is required}"
: "${LLM_PROXY_REF:?LLM_PROXY_REF is required}"
: "${LLM_PROXY_CHILD_DIGEST:?LLM_PROXY_CHILD_DIGEST is required}"
: "${SANDBOX_ROUTER_REF:?SANDBOX_ROUTER_REF is required}"
: "${SANDBOX_ROUTER_CHILD_DIGEST:?SANDBOX_ROUTER_CHILD_DIGEST is required}"

# containerd reports the pulled parent index digest, other runtimes the resolved amd64 child; both are verified, so accept either exact digest in bare or repo-qualified form.
verify_runtime_digest() {
  local selector=$1 container=$2 expected_ref=$3 expected_child=$4 pods
  pods=$(kubectl get pods -n default -l "$selector" -o json)
  [[ $(jq '.items | length' <<<"$pods") -gt 0 ]] || die "no Pods found for $selector"
  jq -e --arg container "$container" --arg ref "$expected_ref" --arg parent "${expected_ref##*@}" --arg child "$expected_child" '
    all(.items[];
      (any(.status.conditions[]?; .type == "Ready" and .status == "True")) and
      ([.spec.containers[] | select(.name == $container) | .image] == [$ref]) and
      ([.status.containerStatuses[]? | select(.name == $container) | .imageID | split("@") | last | . == $parent or . == $child] == [true])
    )' <<<"$pods" >/dev/null || die "runtime digest/readiness drift for $selector"
}

kubectl rollout status deployment/llm-proxy-deployment -n default --timeout=5m
kubectl rollout status deployment/sandbox-router-deployment -n default --timeout=5m
kubectl rollout status deployment/nginx-ingress-controller -n nginx-ingress --timeout=10m
[[ $(kubectl get deployment nginx-ingress-controller -n nginx-ingress -o jsonpath='{.status.readyReplicas}') == 2 ]] || die "F5 controller does not have two ready replicas"
[[ $(kubectl get deployment nginx-ingress-controller -n nginx-ingress -o jsonpath='{.spec.replicas}') == 2 ]] || die "F5 controller desired replica count drift"
controller_image=$(kubectl get deployment nginx-ingress-controller -n nginx-ingress -o jsonpath='{.spec.template.spec.containers[0].image}')
[[ "$controller_image" == *":$INGRESS_CONTROLLER_VERSION" ]] || die "unexpected F5 controller image version"
[[ $(kubectl get ingressclass nginx -o jsonpath='{.spec.controller}') == nginx.org/ingress-controller ]] || die "unexpected nginx IngressClass controller"
class=$(kubectl get ingressclass nginx -o json)
jq -e '.metadata.labels["app.kubernetes.io/managed-by"] == "Helm" and .metadata.annotations["meta.helm.sh/release-name"] == "nginx-ingress" and .metadata.annotations["meta.helm.sh/release-namespace"] == "nginx-ingress"' <<<"$class" >/dev/null || die "nginx IngressClass Helm ownership drift"
[[ $(kubectl get service sandbox-router-svc -n default -o jsonpath='{.spec.type}') == ClusterIP ]] || die "production router Service is not ClusterIP"
[[ $(kubectl get deployment llm-proxy-deployment -n default -o jsonpath='{.spec.template.spec.containers[0].image}') == "$LLM_PROXY_REF" ]] || die "proxy image drift"
[[ $(kubectl get deployment sandbox-router-deployment -n default -o jsonpath='{.spec.template.spec.containers[0].image}') == "$SANDBOX_ROUTER_REF" ]] || die "router image drift"
verify_runtime_digest app=llm-proxy llm-proxy "$LLM_PROXY_REF" "$LLM_PROXY_CHILD_DIGEST"
verify_runtime_digest app=sandbox-router router "$SANDBOX_ROUTER_REF" "$SANDBOX_ROUTER_CHILD_DIGEST"
kubectl wait certificate/router-tls -n default --for=condition=Ready --timeout=10m
sans=$(kubectl get certificate router-tls -n default -o json | jq -c '.spec.dnsNames | sort')
expected=$(jq -cn --arg d "$ROUTER_DOMAIN" '[$d,"*.5000."+$d,"*.3000."+$d] | sort')
[[ "$sans" == "$expected" ]] || die "Certificate SAN drift"

http_code=$(curl --silent --show-error --output /dev/null --write-out '%{http_code}' "http://$ROUTER_DOMAIN/healthz")
[[ "$http_code" =~ ^30[1278]$ ]] || die "HTTP does not redirect to HTTPS"
https_code=$(curl --silent --show-error --output /dev/null --write-out '%{http_code}' "https://$ROUTER_DOMAIN/healthz")
[[ "$https_code" == 200 ]] || die "HTTPS health check failed"

if [[ -n "${SANDBOX_ID:-}" ]]; then
  curl --fail --silent --show-error "https://$SANDBOX_ID.5000.$ROUTER_DOMAIN/api/v1/status" >/dev/null
  curl --fail --silent --show-error "https://$SANDBOX_ID.3000.$ROUTER_DOMAIN/" >/dev/null
  if command -v websocat >/dev/null; then timeout 20 websocat -1 "wss://$SANDBOX_ID.5000.$ROUTER_DOMAIN/api/v1/ws" </dev/null >/dev/null; fi
fi
printf 'Production Kubernetes, TLS, redirect, and live health checks passed.\n'
