#!/usr/bin/env bash
# shellcheck disable=SC2016
set -Eeuo pipefail

die() { printf 'render-production: %s\n' "$*" >&2; exit 1; }

domain=${ROUTER_DOMAIN:?ROUTER_DOMAIN is required}
acme_email=${ACME_EMAIL:?ACME_EMAIL is required}
output=${1:-${RUNNER_TEMP:-/tmp}/production-rendered.yaml}
owner=${GHCR_OWNER:-mmjsmohit}; owner=${owner,,}
overlay=deployments/k8s/production
[[ "$domain" =~ ^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$ ]] || die "ROUTER_DOMAIN is not a bare lowercase DNS name"
[[ "$acme_email" =~ ^[A-Za-z0-9.!#$%\&\'*+/=?^_\`{|}~-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,63}$ ]] || die "ACME_EMAIL is not a valid allowlisted email value"
[[ -f "$overlay/kustomization.yaml" ]] || die "production Kustomize overlay is missing"

declare -A refs=(
  [llm-proxy]="${LLM_PROXY_REF:?LLM_PROXY_REF is required}"
  [sandbox-router]="${SANDBOX_ROUTER_REF:?SANDBOX_ROUTER_REF is required}"
  [react-agent-runner]="${REACT_AGENT_RUNNER_REF:?REACT_AGENT_RUNNER_REF is required}"
)
for image in "${!refs[@]}"; do
  [[ "${refs[$image]}" =~ ^ghcr\.io/${owner}/${image}@sha256:[0-9a-f]{64}$ ]] || die "invalid immutable reference for $image"
done

work=$(mktemp -d "${RUNNER_TEMP:-/tmp}/amiable-render.XXXXXX")
trap 'rm -rf "$work"' EXIT
cp -a deployments/k8s "$work/k8s"
(
  cd "$work/k8s/production"
  kustomize edit set image \
    "mmjsmohit/llm-proxy=${refs[llm-proxy]}" \
    "mmjsmohit/sandbox-router=${refs[sandbox-router]}" \
    "mmjsmohit/react-agent-runner=${refs[react-agent-runner]}" \
    "ghcr.io/$owner/llm-proxy=${refs[llm-proxy]}" \
    "ghcr.io/$owner/sandbox-router=${refs[sandbox-router]}" \
    "ghcr.io/$owner/react-agent-runner=${refs[react-agent-runner]}"
  kustomize build .
) | ROUTER_DOMAIN_VALUE="$domain" ACME_EMAIL_VALUE="$acme_email" python3 -c '
import os, sys
rendered = sys.stdin.read()
tokens = ("${ROUTER_DOMAIN}", "${ACME_EMAIL}")
remainder = rendered
for token in tokens:
    remainder = remainder.replace(token, "")
if "${" in remainder:
    raise SystemExit("render-production: unresolved substitution outside allowlist")
rendered = rendered.replace(tokens[0], os.environ["ROUTER_DOMAIN_VALUE"])
rendered = rendered.replace(tokens[1], os.environ["ACME_EMAIL_VALUE"])
sys.stdout.write(rendered)
' >"$output"

[[ -s "$output" ]] || die "render produced no resources"
grep -q "image: ghcr.io/$owner/llm-proxy@sha256:" "$output" || die "proxy digest missing from render"
grep -q "image: ghcr.io/$owner/sandbox-router@sha256:" "$output" || die "router digest missing from render"
grep -q "image: ghcr.io/$owner/react-agent-runner@sha256:" "$output" || die "runner digest missing from render"
[[ $(grep -c 'name: ROUTER_DOMAIN' "$output") == 1 ]] || die "production must contain exactly one ROUTER_DOMAIN variable"
grep -Fq "value: $domain" "$output" || die "ROUTER_DOMAIN value was not rendered"
grep -Fq "email: $acme_email" "$output" || die "ACME_EMAIL value was not rendered"
if grep -Eq 'imagePullSecrets:|:latest(["[:space:]]|$)|mmjsmohit/[^@[:space:]]+:' "$output"; then
  die "render contains pull secrets or mutable/private image references"
fi
printf '%s\n' "$output"
