#!/usr/bin/env bash
set -Eeuo pipefail

die() { printf 'resolve-image-digests: %s\n' "$*" >&2; exit 1; }
emit() { if [[ -n "${GITHUB_OUTPUT:-}" ]]; then printf '%s=%s\n' "$1" "$2" >>"$GITHUB_OUTPUT"; else printf '%s=%s\n' "$1" "$2"; fi; }

commit=${1:?usage: resolve-image-digests.sh <commit> [tag]}
tag=${2:-sha-$commit}
owner=${GHCR_OWNER:-mmjsmohit}; owner=${owner,,}
source_url=${OCI_SOURCE_URL:-https://github.com/mmjsmohit/amiable}
[[ "$commit" =~ ^[0-9a-f]{40}$ ]] || die "commit must be a full lowercase SHA"
[[ "$tag" =~ ^(sha-[0-9a-f]{40}|v[0-9A-Za-z._-]+)$ ]] || die "tag is not allowlisted"
[[ "$owner" =~ ^[a-z0-9][a-z0-9_.-]*$ ]] || die "invalid GHCR owner"
command -v crane >/dev/null || die "crane is required"
command -v jq >/dev/null || die "jq is required"

registry_access=${REGISTRY_ACCESS:-anonymous}
[[ "$registry_access" == anonymous || "$registry_access" == authenticated ]] || die "REGISTRY_ACCESS must be anonymous or authenticated"
if [[ "$registry_access" == anonymous ]]; then
  client_config=$(mktemp -d "${RUNNER_TEMP:-/tmp}/amiable-anon.XXXXXX")
  trap 'rm -rf "$client_config"' EXIT
  printf '{"auths":{}}\n' >"$client_config/config.json"
else
  client_config=${DOCKER_CONFIG:-$HOME/.docker}
fi

images=${RESOLVE_IMAGES:-"llm-proxy sandbox-router react-agent-runner"}
for image in $images; do
  [[ "$image" =~ ^(llm-proxy|sandbox-router|react-agent-runner)$ ]] || die "image is not allowlisted"
  key=${image//-/_}
  tagged="ghcr.io/$owner/$image:$tag"
  parent=$(DOCKER_CONFIG="$client_config" crane digest "$tagged") || die "$tagged is not resolvable with $registry_access access"
  [[ "$parent" =~ ^sha256:[0-9a-f]{64}$ ]] || die "invalid parent digest for $image"
  manifest=$(DOCKER_CONFIG="$client_config" crane manifest "ghcr.io/$owner/$image@$parent") || die "cannot inspect index for $image"
  media=$(jq -r '.mediaType // ""' <<<"$manifest")
  [[ "$media" == 'application/vnd.oci.image.index.v1+json' || "$media" == 'application/vnd.docker.distribution.manifest.list.v2+json' ]] || die "$image parent is not an OCI index/manifest list"
  runnable=$(jq '[.manifests[] | select((.platform.os // "") != "unknown" and (.platform.architecture // "") != "unknown")] | length' <<<"$manifest")
  [[ "$runnable" == 1 ]] || die "$image must contain exactly one runnable platform descriptor"
  child=$(jq -r '.manifests[] | select(.platform.os == "linux" and .platform.architecture == "amd64") | .digest' <<<"$manifest")
  [[ "$child" =~ ^sha256:[0-9a-f]{64}$ ]] || die "$image has no linux/amd64 child descriptor"
  child_ref="ghcr.io/$owner/$image@$child"
  config=$(DOCKER_CONFIG="$client_config" crane config "$child_ref") || die "cannot fetch child config for $image"
  actual_source=$(jq -r '.config.Labels["org.opencontainers.image.source"] // ""' <<<"$config")
  actual_revision=$(jq -r '.config.Labels["org.opencontainers.image.revision"] // ""' <<<"$config")
  [[ "$actual_source" == "$source_url" || "$actual_source" == "${source_url%.git}.git" ]] || die "$image has an unexpected OCI source label"
  [[ "$actual_revision" == "$commit" ]] || die "$image has an unexpected OCI revision label"
  emit "${key}_ref" "ghcr.io/$owner/$image@$parent"
  emit "${key}_parent_digest" "$parent"
  emit "${key}_child_digest" "$child"
done
