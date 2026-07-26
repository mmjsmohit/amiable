#!/usr/bin/env bash
# Live smoke test: prove a bare SandboxClaim adopts a pre-existing warm Sandbox,
# that the adopted sandbox is bound over HTTP (authenticated), and that the
# workspace and its preview actually come up.
#
# The claim deliberately carries no env and no volumeClaimTemplates: in
# agent-sandbox v0.5.0 either of those makes the SandboxClaim controller bypass
# warm-pool adoption and cold-create a Sandbox plus a fresh PVC. The project is
# therefore delivered afterwards by POST /api/v1/project, which is also why the
# preview cannot be asserted until that bind has completed — Vite does not start
# until a project is bound.
set -Eeuo pipefail
: "${ROUTER_DOMAIN:?}"

# A single reserved project ID, reused by every deployment, so the smoke test
# overwrites one S3 object instead of leaving a new workspace archive behind on
# every deploy.
smoke_project="deploy-smoke"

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
jq -e --arg uid "$claim_uid" --arg name "$claim" --arg pool_uid "$pool_uid" 'any(.metadata.ownerReferences[]?;.kind=="SandboxClaim" and .uid==$uid and .name==$name) and all(.metadata.ownerReferences[]?;(.kind!="SandboxWarmPool" or .uid!=$pool_uid))' <<<"$adopted" >/dev/null || { printf 'Warm Sandbox ownership did not transfer to the SandboxClaim.\n' >&2; exit 1; }
kubectl wait sandbox "$sandbox" -n default --for=condition=Ready --timeout=10m
adopted=$(kubectl get sandbox "$sandbox" -n default -o json)
pod=$(jq -r '.status.podName//.status.podRef.name//empty' <<<"$adopted")
if [[ -z "$pod" ]]; then
  pod=$(kubectl get pods -n default -o json | jq -r --arg sandbox "$sandbox" '.items[]|select(any(.metadata.ownerReferences[]?;.kind=="Sandbox" and .name==$sandbox))|.metadata.name' | head -1)
fi
[[ -n "$pod" ]] || { printf 'Adopted Sandbox did not report an owned Pod.\n' >&2; exit 1; }
[[ $(kubectl get pod "$pod" -n default -o jsonpath='{.spec.dnsPolicy}') == ClusterFirst ]] || { printf 'Adopted Sandbox Pod is not using dnsPolicy ClusterFirst.\n' >&2; exit 1; }

# Check the resolver as configured inside the newly adopted sandbox, then prove
# both Service discovery and the narrowly allowed proxy flow work from that Pod.
resolver=$(kubectl exec "$pod" -n default -- cat /etc/resolv.conf)
grep -Eq '^search .*default\.svc\.cluster\.local' <<<"$resolver" || { printf 'Sandbox resolver lacks the default Service search domain.\n' >&2; exit 1; }
kube_dns_ip=$(kubectl get service kube-dns -n kube-system -o jsonpath='{.spec.clusterIP}')
mapfile -t nameservers < <(awk '$1=="nameserver"{print $2}' <<<"$resolver")
if (( ${#nameservers[@]} != 1 )) || [[ "${nameservers[0]:-}" != "$kube_dns_ip" ]]; then
  printf 'Sandbox resolver nameservers are %s, want only kube-dns %s.\n' "${nameservers[*]:-none}" "$kube_dns_ip" >&2
  exit 1
fi
kubectl exec "$pod" -n default -- node -e 'require("dns").promises.lookup("llm-proxy-svc.default.svc.cluster.local").then(r=>{if(!r.address)process.exit(1)}).catch(e=>{console.error(e);process.exit(1)})'
# JavaScript template interpolation must remain literal for node.
# shellcheck disable=SC2016
kubectl exec "$pod" -n default -- node -e 'fetch("http://llm-proxy-svc.default.svc.cluster.local:8090/readyz",{signal:AbortSignal.timeout(30000)}).then(r=>{if(!r.ok)throw Error(`status ${r.status}`)}).catch(e=>{console.error(e);process.exit(1)})'
# Service DNAT ordering relative to Standard NetworkPolicy is CNI-specific.
# Assert the production security outcome with a raw TCP connection, avoiding a
# false negative from Kubernetes API TLS certificate verification.
if kubectl exec "$pod" -n default -- node -e 'const net=require("net");const s=net.connect({host:"kubernetes.default.svc",port:443});s.setTimeout(5000);s.once("connect",()=>process.exit(0));s.once("error",()=>process.exit(1));s.once("timeout",()=>process.exit(1))'; then
  printf 'Sandbox unexpectedly reached the Kubernetes API Service.\n' >&2
  exit 1
fi

agent="https://$sandbox.5000.$ROUTER_DOMAIN"

# Pod readiness must mean "the process answers", nothing more: a warm Sandbox has
# to reach Ready while still unbound or a claim could never adopt it.
curl --fail --silent --show-error "$agent/api/v1/status" >/dev/null
curl --fail --silent --show-error "$agent/readyz" >/dev/null

# Workspace serviceability is the separate signal, and it must still be negative:
# nothing has bound a project yet, so there is no workspace and no Vite.
workspacez=$(curl --silent --output /dev/null --write-out '%{http_code}' "$agent/workspacez")
[[ "$workspacez" == 503 ]] || { printf 'Unbound sandbox reported /workspacez %s, want 503.\n' "$workspacez" >&2; exit 1; }

# The bind endpoint is reachable through the public, unauthenticated Sandbox
# Router, and binding decides whose workspace this sandbox downloads from S3.
# An unsigned bind must be refused. Route it by header, the way the primary
# backend does, so this exercises the same path a real bind takes.
unsigned=$(curl --silent --output /dev/null --write-out '%{http_code}' \
  -X POST -H 'Content-Type: application/json' \
  -H "X-Sandbox-ID: $sandbox" -H 'X-Sandbox-Namespace: default' -H 'X-Sandbox-Port: 5000' \
  --data "{\"project_id\":\"$smoke_project\"}" "https://$ROUTER_DOMAIN/api/v1/project")
[[ "$unsigned" == 401 ]] || { printf 'Unsigned bind returned %s, want 401.\n' "$unsigned" >&2; exit 1; }

# Now bind for real, signed exactly the way internal/bindauth signs it: HMAC-SHA256
# over a versioned, length-prefixed canonical string covering the scheme version,
# method, path, the router's sandbox/namespace/port routing triple, the timestamp
# and the body hash. Signing the routing triple is what stops a captured bind from
# being replayed against a different sandbox, so it has to be reproduced here
# field-for-field; a mismatch fails closed with a 401 rather than binding anything.
#
# The secret is read out of the cluster Secret the sandbox itself is injected
# from, so the two sides cannot drift, and it is passed to python3 through the
# environment rather than argv so it never appears in the process table.
SANDBOX_BIND_SECRET=$(kubectl get secret amiable-secrets -n default -o jsonpath='{.data.sandbox-bind-secret}' | base64 -d)
[[ -n "$SANDBOX_BIND_SECRET" ]] || { printf 'amiable-secrets has no sandbox-bind-secret; binds cannot be authenticated.\n' >&2; exit 1; }
export SANDBOX_BIND_SECRET

bind_body="{\"project_id\":\"$smoke_project\"}"
read -r bind_ts bind_sig < <(BIND_BODY="$bind_body" BIND_SANDBOX="$sandbox" python3 - <<'PY'
import hashlib, hmac, os, time
secret = os.environ["SANDBOX_BIND_SECRET"].encode()
body = os.environ["BIND_BODY"].encode()
ts = str(int(time.time()))
fields = [
    "amiable-bind-v1",
    "POST",
    "/api/v1/project",
    os.environ["BIND_SANDBOX"],
    "default",
    "5000",
    ts,
    hashlib.sha256(body).hexdigest(),
]
canonical = "".join(f"{len(f)}:{f}\n" for f in fields).encode()
print(ts, hmac.new(secret, canonical, hashlib.sha256).hexdigest())
PY
)

# Routed by header, not subdomain: the signature covers X-Sandbox-ID, and the
# agent refuses a bind that arrives without it precisely because a
# subdomain-routed request's signature would cover an empty ID and stay re-aimable.
bind_status=$(curl --silent --output /dev/null --write-out '%{http_code}' \
  -X POST -H 'Content-Type: application/json' \
  -H "X-Sandbox-ID: $sandbox" -H 'X-Sandbox-Namespace: default' -H 'X-Sandbox-Port: 5000' \
  -H "X-Amiable-Bind-Timestamp: $bind_ts" \
  -H "X-Amiable-Bind-Signature: $bind_sig" \
  --data "$bind_body" "https://$ROUTER_DOMAIN/api/v1/project")
# 202 = binding accepted and bootstrap started, 200 = already bound to this
# project (a retried smoke run against a sandbox that is still around).
[[ "$bind_status" == 202 || "$bind_status" == 200 ]] || { printf 'Signed bind returned %s, want 202 or 200.\n' "$bind_status" >&2; exit 1; }

# A signature is issued for ONE sandbox. Replaying this exact request against
# another pool member must fail, or a captured bind could burn pool members and
# hand out extra copies of a project's workspace. Only assert it when the pool has
# a second, still-unclaimed member to aim at.
for other in "${warm_names[@]}"; do
  [[ "$other" == "$sandbox" ]] && continue
  replayed=$(curl --silent --output /dev/null --write-out '%{http_code}' \
    -X POST -H 'Content-Type: application/json' \
    -H "X-Sandbox-ID: $other" -H 'X-Sandbox-Namespace: default' -H 'X-Sandbox-Port: 5000' \
    -H "X-Amiable-Bind-Timestamp: $bind_ts" \
    -H "X-Amiable-Bind-Signature: $bind_sig" \
    --data "$bind_body" "https://$ROUTER_DOMAIN/api/v1/project")
  [[ "$replayed" == 401 ]] || { printf 'Bind signature replayed against sandbox %s returned %s, want 401.\n' "$other" "$replayed" >&2; exit 1; }
  break
done

# Bootstrap (S3 rehydrate or scaffold, npm install, Vite) runs in the background
# and retries, so poll rather than assume. The deadline must cover the WHOLE
# server-side budget or a sandbox that is still behaving exactly as configured
# gets failed here and triggers a rollback:
#
#   bootstrapAttempts (3) x bootstrapTimeout (5m) + 2 x bootstrapRetryDelay (10s)
#
# which is 15m20s, plus margin for routing and the poll interval. Keep this in
# step with cmd/secondary-backend/server.go; test-automation.sh asserts it covers
# the configured attempts.
bootstrap_attempts=3
bootstrap_timeout_s=300
bootstrap_retry_delay_s=10
bootstrap_budget_s=$(( bootstrap_attempts * bootstrap_timeout_s + (bootstrap_attempts - 1) * bootstrap_retry_delay_s ))
# A terminal failure publishes bootstrap_error and answers without Retry-After,
# so the loop below stops immediately instead of polling out the whole window;
# the margin is only ever spent on a bootstrap that is genuinely still working.
deadline=$(( $(date +%s) + bootstrap_budget_s + 120 ))
until [[ "$(curl --silent --output /dev/null --write-out '%{http_code}' "$agent/workspacez")" == 200 ]]; do
  status=$(curl --fail --silent --show-error "$agent/api/v1/status" || echo '{}')
  if bootstrap_error=$(jq -er '.bootstrap_error' <<<"$status" 2>/dev/null); then
    printf 'Workspace bootstrap failed terminally: %s\n' "$bootstrap_error" >&2
    exit 1
  fi
  (( $(date +%s) < deadline )) || { printf 'Workspace never became ready; last status: %s\n' "$status" >&2; exit 1; }
  sleep 10
done

jq -e --arg pid "$smoke_project" '.bound == true and .project_id == $pid and .workspace_ready == true and (has("bootstrap_error") | not)' \
  < <(curl --fail --silent --show-error "$agent/api/v1/status") >/dev/null \
  || { printf 'Bound sandbox did not report a ready workspace for %s.\n' "$smoke_project" >&2; exit 1; }

# This traverses agent -> ClusterFirst DNS -> llm-proxy -> provider and back,
# proving the production conversation path rather than only proxy readiness.
smoke_nonce="AMIABLE_DEPLOY_SMOKE_${GITHUB_RUN_ID:-local}_${GITHUB_RUN_ATTEMPT:-1}_${RANDOM}_$(date +%s%N)"
conversation_body=$(jq -cn --arg nonce "$smoke_nonce" '{prompt:("Include this exact nonce in your response: "+$nonce),stateless:true}')
read -r conversation_ts conversation_sig < <(BIND_BODY="$conversation_body" BIND_SANDBOX="$sandbox" BIND_PATH=/api/v1/conversation python3 - <<'PY'
import hashlib, hmac, os, time
body=os.environ["BIND_BODY"].encode(); ts=str(int(time.time()))
fields=["amiable-bind-v1","POST",os.environ["BIND_PATH"],os.environ["BIND_SANDBOX"],"default","5000",ts,hashlib.sha256(body).hexdigest()]
canonical="".join(f"{len(f)}:{f}\n" for f in fields).encode()
print(ts,hmac.new(os.environ["SANDBOX_BIND_SECRET"].encode(),canonical,hashlib.sha256).hexdigest())
PY
)
conversation_file=$(mktemp "${RUNNER_TEMP:-/tmp}/conversation-smoke.XXXXXX")
conversation_status=$(curl --silent --show-error --max-time 300 --output "$conversation_file" --write-out '%{http_code}' \
  -X POST -H 'Content-Type: application/json' \
  -H "X-Sandbox-ID: $sandbox" -H 'X-Sandbox-Namespace: default' -H 'X-Sandbox-Port: 5000' \
  -H "X-Amiable-Bind-Timestamp: $conversation_ts" -H "X-Amiable-Bind-Signature: $conversation_sig" \
  --data "$conversation_body" "https://$ROUTER_DOMAIN/api/v1/conversation")
conversation=$(cat "$conversation_file"); rm -f "$conversation_file"
[[ "$conversation_status" == 200 ]] || { printf 'Conversation smoke returned HTTP %s: %s\n' "$conversation_status" "$conversation" >&2; exit 1; }
jq -e --arg nonce "$smoke_nonce" '.response | contains($nonce)' <<<"$conversation" >/dev/null || { printf 'Conversation smoke response omitted its nonce.\n' >&2; exit 1; }

# This endpoint is a broadcast stream and intentionally does not echo client
# frames. A clean close after sending a text frame proves upgrade + bidirectional
# frame handling without waiting for unrelated agent activity.
printf '{"type":"deployment_smoke"}\n' | timeout 30 websocat -E "wss://$sandbox.5000.$ROUTER_DOMAIN/api/v1/ws" >/dev/null

# Vite is listening by the time /workspacez is 200, but the router's route to
# port 3000 can still take a moment to settle, so retry rather than assert once.
preview=""
deadline=$(( $(date +%s) + 120 ))
until preview=$(curl --fail --silent --show-error "https://$sandbox.3000.$ROUTER_DOMAIN/") && [[ -n "$preview" ]]; do
  (( $(date +%s) < deadline )) || { printf 'Preview never responded with a body.\n' >&2; exit 1; }
  sleep 5
done

printf 'Disposable claim %s validated Sandbox %s: warm adoption, ClusterFirst DNS, LLM proxy, conversation, authenticated bind, workspace, HTTP, WSS, and preview.\n' "$claim" "$sandbox"
