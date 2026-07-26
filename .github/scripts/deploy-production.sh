#!/usr/bin/env bash
set -Eeuo pipefail
set +x
tmp=${RUNNER_TEMP:-/tmp}; umask 077
state="$tmp/rollback-state.json"; resources="$tmp/managed-resources"; amiable="$tmp/amiable-secret.previous.json"; cf="$tmp/cloudflare-secret.previous.json"; dns="$tmp/cloudflare-dns.previous.json"; rendered="$tmp/production-rendered.yaml"; desired_template="$tmp/production-sandbox-template.json"; desired_policy="$tmp/production-sandbox-networkpolicy.json"; forward_targets="$tmp/forward-warm-targets.txt"
.github/scripts/capture-managed-resources.sh "$resources"
proxy_old=$(kubectl get deployment llm-proxy-deployment -n default -o jsonpath='{.spec.template.spec.containers[0].image}' 2>"$tmp/proxy.stderr")
router_old=$(kubectl get deployment sandbox-router-deployment -n default -o jsonpath='{.spec.template.spec.containers[0].image}' 2>"$tmp/router.stderr")
runner_old=$(kubectl get sandboxtemplate react-agent-template -n default -o jsonpath='{.spec.podTemplate.spec.containers[0].image}' 2>"$tmp/runner.stderr")
cat "$tmp/proxy.stderr" "$tmp/router.stderr" "$tmp/runner.stderr" >&2; rm -f "$tmp"/*.stderr
immutable() { local ref=$1 base digest tail; tail=${ref##*/}; [[ "$ref" == *@sha256:* ]] && { echo "$ref"; return; }; digest=$(crane digest "$ref"); if [[ "$tail" == *:* ]]; then base=${ref%:*}; else base=$ref; fi; echo "$base@$digest"; }
proxy_rollback=$(immutable "$proxy_old"); router_rollback=$(immutable "$router_old"); runner_rollback=$(immutable "$runner_old")
runner_parent=${runner_rollback##*@}; runner_child=$(.github/scripts/resolve-platform-child.sh "$runner_rollback")
[[ "$runner_parent" =~ ^sha256:[0-9a-f]{64}$ && "$runner_child" =~ ^sha256:[0-9a-f]{64}$ ]] || { printf 'Could not resolve rollback runner parent/child.\n' >&2; exit 1; }
jq -cn --arg p "$proxy_rollback" --arg r "$router_rollback" --arg a "$runner_rollback" --arg c "$runner_child" '{llm_proxy_ref:$p,sandbox_router_ref:$r,react_agent_runner_ref:$a,react_agent_runner_child_digest:$c,amiable_changed:false,runner_changed:false,template_changed:false,dns_changed:false}' >"$state"
rollback_started=false
on_error() {
  original=$?; trap - ERR
  if [[ "$rollback_started" == true ]]; then
    .github/scripts/preserve-original-status.sh "$original" .github/scripts/rollback-production.sh "$state" "$amiable" "$cf" "$resources" "$dns"
  fi
  exit "$original"
}
trap on_error ERR
.github/scripts/render-production.sh "$rendered" >/dev/null
kubectl apply --server-side --dry-run=server -f "$rendered" >/dev/null
# Compare API-defaulted specs so an omitted/defaulted field does not cause a
# needless pool recycle. The label selector makes kubectl emit one JSON object
# from the multi-resource render, avoiding a runtime YAML parser dependency.
live_template_spec=$(kubectl get sandboxtemplate react-agent-template -n default -o json | jq -cS '.spec')
kubectl apply --server-side --dry-run=server -f "$rendered" -l app.kubernetes.io/name=react-agent-template -o json | jq -cS '
  if .kind=="List" then [.items[]|select(.kind=="SandboxTemplate" and .metadata.name=="react-agent-template")] else [.] end
  | if length==1 and .[0].kind=="SandboxTemplate" and .[0].metadata.name=="react-agent-template" then .[0] else error("render did not select exactly one react-agent-template") end
  # Server-side dry-run apply can merge a legacy controller-managed policy from
  # the live object even though the rendered Unmanaged template intentionally
  # omits it. Normalize that stale field out of the desired revision snapshot.
  | if .spec.networkPolicyManagement=="Unmanaged" then del(.spec.networkPolicy) else . end
' >"$desired_template"
kubectl apply --server-side --dry-run=server -f "$rendered" -l app.kubernetes.io/name=amiable-react-agent-network-policy -o json | jq -cS '
  if .kind=="List" then [.items[]|select(.kind=="NetworkPolicy" and .metadata.name=="amiable-react-agent-network-policy")] else [.] end
  | if length==1 and .[0].kind=="NetworkPolicy" and .[0].metadata.name=="amiable-react-agent-network-policy" then .[0] else error("render did not select exactly one amiable-react-agent-network-policy") end
' >"$desired_policy"
template_differs=false; [[ "$live_template_spec" != "$(jq -cS '.spec' "$desired_template")" ]] && template_differs=true
rollback_started=true
.github/scripts/capture-warm-sandbox-targets.sh "$forward_targets"
export AMI_SECRET_ROLLBACK_FILE="$amiable" CF_SECRET_ROLLBACK_FILE="$cf"
secret_outputs=$(mktemp "$tmp/secret-outputs.XXXXXX"); old_output=${GITHUB_OUTPUT:-}; export GITHUB_OUTPUT="$secret_outputs"
.github/scripts/apply-secrets.sh
amiable_changed=$(awk -F= '$1=="amiable_changed"{v=$2}END{print v}' "$secret_outputs")
cloudflare_changed=$(awk -F= '$1=="cloudflare_changed"{v=$2}END{print v}' "$secret_outputs")
export GITHUB_OUTPUT=$old_output
runner_changed=false; [[ "$runner_old" != "$REACT_AGENT_RUNNER_REF" ]] && runner_changed=true
jq --argjson a "$amiable_changed" --argjson r "$runner_changed" '.amiable_changed=$a|.runner_changed=$r' "$state" >"$state.tmp" && mv "$state.tmp" "$state"
# From this point a failed multi-object apply may already have changed the
# template, so rollback must restore and rotate even if kubectl exits non-zero.
jq --argjson t "$template_differs" '.template_changed=$t' "$state" >"$state.tmp" && mv "$state.tmp" "$state"
kubectl apply -f "$rendered" >/dev/null
if [[ "$proxy_old" != "$LLM_PROXY_REF" || "$amiable_changed" == true ]]; then kubectl rollout restart deployment/llm-proxy-deployment -n default >/dev/null; fi
kubectl rollout status deployment/llm-proxy-deployment -n default --timeout=5m
kubectl rollout status deployment/sandbox-router-deployment -n default --timeout=5m
rotation_out=$(mktemp "$tmp/rotation.XXXXXX")
if [[ "$amiable_changed" == true || "$template_differs" == true ]]; then FORCE_ROTATE_ALL=true FORCE_ROTATE_NAMES_FILE="$forward_targets" EXPECTED_SANDBOX_TEMPLATE_FILE="$desired_template" EXPECTED_SANDBOX_NETWORK_POLICY_FILE="$desired_policy" GITHUB_OUTPUT="$rotation_out" .github/scripts/rotate-warm-sandboxes.sh
else EXPECTED_SANDBOX_TEMPLATE_FILE="$desired_template" EXPECTED_SANDBOX_NETWORK_POLICY_FILE="$desired_policy" GITHUB_OUTPUT="$rotation_out" .github/scripts/rotate-warm-sandboxes.sh
fi
ip=$(kubectl get service nginx-ingress-controller -n nginx-ingress -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>"$tmp/lb-ip.stderr")
hostname=$(kubectl get service nginx-ingress-controller -n nginx-ingress -o jsonpath='{.status.loadBalancer.ingress[0].hostname}' 2>"$tmp/lb-host.stderr")
cat "$tmp/lb-ip.stderr" "$tmp/lb-host.stderr" >&2; rm -f "$tmp"/lb-*.stderr
export DNS_ROLLBACK_FILE="$dns"
if [[ -n "$ip" ]]; then .github/scripts/upsert-cloudflare-dns.sh A "$ip"
elif [[ -n "$hostname" ]]; then .github/scripts/upsert-cloudflare-dns.sh CNAME "$hostname"
else printf 'Ingress LoadBalancer has no address.\n' >&2; exit 1
fi
jq '.dns_changed=true' "$state" >"$state.tmp" && mv "$state.tmp" "$state"
.github/scripts/verify-production.sh
.github/scripts/verify-live-sandbox.sh
rollback_started=false; trap - ERR
removed=$(awk -F= '$1=="removed"{print $2}' "$rotation_out"); replacements=$(awk -F= '$1=="replacements"{print $2}' "$rotation_out")
summary=${DEPLOY_SUMMARY_FILE:-$tmp/deploy-summary.json}
jq -n --arg commit "$RESOLVED_COMMIT" --arg proxy "$LLM_PROXY_REF" --arg proxy_child "$LLM_PROXY_CHILD_DIGEST" --arg router "$SANDBOX_ROUTER_REF" --arg router_child "$SANDBOX_ROUTER_CHILD_DIGEST" --arg runner "$REACT_AGENT_RUNNER_REF" --arg runner_child "$REACT_AGENT_RUNNER_CHILD_DIGEST" --argjson secret "$amiable_changed" --argjson cf_secret "$cloudflare_changed" --arg removed "$removed" --arg replacements "$replacements" --arg url "https://$ROUTER_DOMAIN/healthz" '{commit:$commit,images:{llm_proxy:{parent:$proxy,amd64_child:$proxy_child},sandbox_router:{parent:$router,amd64_child:$router_child},runner:{parent:$runner,amd64_child:$runner_child}},dependencies:{nginx_chart:"2.6.1",nginx_controller:"5.5.1",cert_manager:"v1.21.0",agent_sandbox:"v0.5.0"},secrets:{amiable_changed:$secret,cloudflare_changed:$cf_secret},warm_sandboxes:{removed:$removed,replacements:$replacements},checks:{anonymous_pull:true,kubernetes:true,dns:true,tls:true,disposable_claim_http_wss_preview:true},url:$url,rollback:"not-required"}' >"$summary"
[[ -n "$old_output" ]] && printf 'summary_file=%s\n' "$summary" >>"$old_output"
