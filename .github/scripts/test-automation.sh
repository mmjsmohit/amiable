#!/usr/bin/env bash
set -Eeuo pipefail

root=$(git rev-parse --show-toplevel); cd "$root"
scripts=(.github/scripts/*.sh)
for file in "${scripts[@]}"; do bash -n "$file"; done

python3 - <<'PY'
import pathlib, yaml
for pattern in ('*.yml', '*.yaml'):
    for path in pathlib.Path('.github').rglob(pattern):
        yaml.safe_load(path.read_text())
PY
if command -v actionlint >/dev/null; then actionlint .github/workflows/*.yml; fi

if command -v kustomize >/dev/null && [[ -f deployments/k8s/base/kustomization.yaml && -f deployments/k8s/production/kustomization.yaml ]]; then
  base=$(mktemp); prod=$(mktemp)
  kustomize build deployments/k8s/base >"$base"
  [[ $(grep -A20 'name: sandbox-router-svc' "$base" | grep -m1 'type:' | awk '{print $2}') == LoadBalancer ]]
  if grep -q 'name: ROUTER_DOMAIN' "$base"; then printf 'base unexpectedly contains ROUTER_DOMAIN\n' >&2; exit 1; fi
  ROUTER_DOMAIN=router.example.com ACME_EMAIL=platform@example.com \
    LLM_PROXY_REF=ghcr.io/mmjsmohit/llm-proxy@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
    SANDBOX_ROUTER_REF=ghcr.io/mmjsmohit/sandbox-router@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb \
    REACT_AGENT_RUNNER_REF=ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc \
    .github/scripts/render-production.sh "$prod" >/dev/null
  grep -A20 'name: sandbox-router-svc' "$prod" | grep -q 'type: ClusterIP'
  [[ $(grep -c 'name: ROUTER_DOMAIN' "$prod") == 1 ]]
  grep -q 'email: platform@example.com' "$prod"
  python3 - "$prod" <<'PY'
import sys, yaml
all_docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
docs = [d for d in all_docs if d.get("kind") == "SandboxTemplate"]
assert len(docs) == 1
spec = docs[0]["spec"]
assert spec["podTemplate"]["spec"]["dnsPolicy"] == "ClusterFirst"
assert spec["podTemplate"]["metadata"]["labels"] == {"app.kubernetes.io/name": "amiable-react-agent"}
assert spec["networkPolicyManagement"] == "Unmanaged"
assert "networkPolicy" not in spec
owned = [d for d in all_docs if d.get("kind") == "NetworkPolicy" and d["metadata"]["name"] == "amiable-react-agent-network-policy"]
assert len(owned) == 1
policy = owned[0]["spec"]
assert len(policy["ingress"]) == 1
router = policy["ingress"][0]["from"]
assert len(router) == 1
assert router[0]["namespaceSelector"]["matchLabels"] == {"kubernetes.io/metadata.name": "default"}
assert router[0]["podSelector"]["matchLabels"] == {"app": "sandbox-router"}
egress = policy["egress"]
assert len(egress) == 3
dns = next(rule for rule in egress if any(p.get("podSelector", {}).get("matchLabels") == {"k8s-app": "kube-dns"} for p in rule.get("to", [])))
assert len(dns["to"]) == 1 and dns["to"][0]["namespaceSelector"]["matchLabels"] == {"kubernetes.io/metadata.name": "kube-system"}
assert {p["protocol"] for p in dns["ports"]} == {"TCP", "UDP"} and {p["port"] for p in dns["ports"]} == {53}
proxy = next(rule for rule in egress if any(p.get("podSelector", {}).get("matchLabels") == {"app": "llm-proxy"} for p in rule.get("to", [])))
assert len(proxy["to"]) == 1 and proxy["to"][0]["namespaceSelector"]["matchLabels"] == {"kubernetes.io/metadata.name": "default"}
assert proxy["ports"] == [{"port": 8090, "protocol": "TCP"}]
internet = next(rule for rule in egress if any(p.get("ipBlock", {}).get("cidr") == "0.0.0.0/0" for p in rule.get("to", [])))
v4 = next(p["ipBlock"] for p in internet["to"] if p["ipBlock"]["cidr"] == "0.0.0.0/0")
v6 = next(p["ipBlock"] for p in internet["to"] if p["ipBlock"]["cidr"] == "::/0")
assert set(v4["except"]) == {"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"}
assert set(v6["except"]) == {"fc00::/7", "fe80::/10"}
assert internet["ports"] == [{"port": 80, "protocol": "TCP"}, {"port": 443, "protocol": "TCP"}]
owned_spec = owned[0]["spec"]
assert owned_spec["podSelector"]["matchLabels"] == {"app.kubernetes.io/name": "amiable-react-agent"}
assert owned_spec["policyTypes"] == ["Ingress", "Egress"]
assert "172.105.57.145/32" not in open(sys.argv[1]).read()
PY
  # shellcheck disable=SC2016
  if grep -Fq '${' "$prod"; then printf 'production render contains an unresolved substitution\n' >&2; exit 1; fi
  if grep -Eq 'imagePullSecrets:|:latest(["[:space:]]|$)' "$base" "$prod"; then printf 'render contains a forbidden mutable/pull-secret field\n' >&2; exit 1; fi
  grep -Eq 'image: (mmjsmohit|ghcr.io/mmjsmohit)/llm-proxy:' "$base"
  if grep -Eq 'image: mmjsmohit/(llm-proxy|sandbox-router|react-agent-runner):' "$prod"; then printf 'production did not transform staged Docker Hub refs\n' >&2; exit 1; fi
  rm -f "$base" "$prod"
fi

if command -v shellcheck >/dev/null; then shellcheck -x "${scripts[@]}"; fi

# Exercise exact-key Secret reconciliation with a local kubectl double. Values
# are deliberately recognizable so the captured output can be checked for leaks.
mock=$(mktemp -d); trap 'rm -rf "$mock"' EXIT
cat >"$mock/kubectl" <<'MOCK'
#!/usr/bin/env bash
set -Eeuo pipefail
store=${MOCK_KUBE_STORE:?}
if [[ "$1 $2" == 'get secret' ]]; then
  name=$3; ns=default
  for ((i=4; i<=$#; i++)); do if [[ "${!i}" == -n ]]; then ((i+=1)); ns=${!i}; fi; done
  file="$store/${ns}_${name}.json"
  [[ -f "$file" ]] && { cat "$file"; exit 0; }
  printf 'Error from server (NotFound): secrets "%s" not found\n' "$name" >&2; exit 1
fi
if [[ ("$1" == create || "$1" == replace) && "$2" == -f ]]; then
  file=$3; ns=$(jq -r '.metadata.namespace' "$file"); name=$(jq -r '.metadata.name' "$file")
  jq '.metadata.resourceVersion="rv-next"' "$file" >"$store/${ns}_${name}.json"; exit 0
fi
exit 2
MOCK
chmod +x "$mock/kubectl"; mkdir "$mock/store"
secret_env=(
  LLM_API_KEY=unit-llm-secret R2_BUCKET=unit-bucket R2_REGION=unit-region
  R2_ENDPOINT=https://unit.invalid R2_ACCESS_KEY=unit-access-secret
  R2_SECRET_KEY=unit-r2-secret CLOUDFLARE_API_TOKEN=unit-cf-secret
  SANDBOX_BIND_SECRET=unit-bind-secret
)
first="$mock/first.out"; first_outputs="$mock/first.outputs"
env PATH="$mock:$PATH" MOCK_KUBE_STORE="$mock/store" RUNNER_TEMP="$mock" GITHUB_OUTPUT="$first_outputs" "${secret_env[@]}" .github/scripts/apply-secrets.sh >"$first"
grep -q '^amiable_changed=true$' "$first_outputs"; grep -q '^cloudflare_changed=true$' "$first_outputs"
[[ $(jq -r '.data | keys | sort | join(",")' "$mock/store/default_amiable-secrets.json") == 'llm-api-key,r2-access-key,r2-bucket,r2-endpoint,r2-region,r2-secret-key,sandbox-bind-secret' ]]
[[ $(jq -r '.data | keys | join(",")' "$mock/store/cert-manager_cloudflare-api-token.json") == api-token ]]
if grep -Eq 'unit-(llm|access|r2|cf|bind)-secret' "$first"; then printf 'Secret reconciliation leaked a test value\n' >&2; exit 1; fi
second_outputs="$mock/second.outputs"
env PATH="$mock:$PATH" MOCK_KUBE_STORE="$mock/store" RUNNER_TEMP="$mock" GITHUB_OUTPUT="$second_outputs" "${secret_env[@]}" .github/scripts/apply-secrets.sh >/dev/null
grep -q '^amiable_changed=false$' "$second_outputs"; grep -q '^cloudflare_changed=false$' "$second_outputs"
.github/scripts/test-review-behavior.sh

# The live smoke test polls for the workspace to come up, and a smoke failure
# triggers rollback-production.sh. If its deadline is shorter than the sandbox's
# own bootstrap retry budget, a sandbox that is behaving exactly as configured
# gets failed and rolled back: the first attempts consume their timeouts and the
# deploy is torn down before the last one, which would have succeeded, is even
# tried. Derive both numbers from their real sources so the two cannot drift.
smoke=.github/scripts/verify-live-sandbox.sh
srv=cmd/secondary-backend/server.go
go_const() { # go_const <name> <unit-seconds>
  local n v
  n=$(grep -Eo "^\s*$1 = [0-9]+( \* time\.(Minute|Second))?" "$srv" | grep -Eo '[0-9]+' | head -1)
  [[ -n "$n" ]] || { printf 'Could not read %s from %s.\n' "$1" "$srv" >&2; exit 1; }
  v=$2; printf '%s' $(( n * v ))
}
sh_var() {
  local n
  n=$(grep -Eo "^$1=[0-9]+" "$smoke" | grep -Eo '[0-9]+' | head -1)
  [[ -n "$n" ]] || { printf 'Could not read %s from %s.\n' "$1" "$smoke" >&2; exit 1; }
  printf '%s' "$n"
}
srv_attempts=$(go_const bootstrapAttempts 1)
srv_timeout_s=$(go_const bootstrapTimeout 60)
srv_delay_s=$(go_const bootstrapRetryDelay 1)
srv_budget_s=$(( srv_attempts * srv_timeout_s + (srv_attempts - 1) * srv_delay_s ))

# The smoke script must model the same policy...
for pair in "bootstrap_attempts:$srv_attempts" "bootstrap_timeout_s:$srv_timeout_s" "bootstrap_retry_delay_s:$srv_delay_s"; do
  name=${pair%%:*}; want=${pair##*:}; got=$(sh_var "$name")
  [[ "$got" == "$want" ]] || {
    printf '%s has %s=%s but %s says %s. The smoke deadline must track the sandbox retry policy.\n' \
      "$smoke" "$name" "$got" "$srv" "$want" >&2
    exit 1
  }
done
# ...and its deadline must cover the whole of it.
smoke_budget_s=$(bash -c 'bootstrap_attempts='"$srv_attempts"'; bootstrap_timeout_s='"$srv_timeout_s"'; bootstrap_retry_delay_s='"$srv_delay_s"'
  '"$(grep -E '^bootstrap_budget_s=' "$smoke")"'
  printf "%s" "$bootstrap_budget_s"')
[[ "$smoke_budget_s" == "$srv_budget_s" ]] || {
  printf '%s computes a bootstrap budget of %ss, but %s permits %ss.\n' \
    "$smoke" "$smoke_budget_s" "$srv" "$srv_budget_s" >&2
  exit 1
}
grep -qE '^deadline=\$\(\( \$\(date \+%s\) \+ bootstrap_budget_s \+ [0-9]+ \)\)$' "$smoke" || {
  printf '%s must derive its workspace deadline from bootstrap_budget_s plus a margin.\n' "$smoke" >&2
  exit 1
}

printf 'GitHub automation syntax and local contracts passed.\n'
