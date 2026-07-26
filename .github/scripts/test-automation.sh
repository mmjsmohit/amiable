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

printf 'GitHub automation syntax and local contracts passed.\n'
