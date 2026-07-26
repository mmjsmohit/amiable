#!/usr/bin/env bash
set -Eeuo pipefail

die() { printf 'publish-immutable: %s\n' "$*" >&2; exit 1; }
emit() { [[ -n "${GITHUB_OUTPUT:-}" ]] && printf '%s=%s\n' "$1" "$2" >>"$GITHUB_OUTPUT"; }
mode=${1:?usage: publish-immutable.sh <sha|release> <image> <commit> [release-tag]}
image=${2:?image is required}; commit=${3:?commit is required}; release_tag=${4:-}
owner=${GHCR_OWNER:-mmjsmohit}; owner=${owner,,}
[[ "$owner" == mmjsmohit ]] || die "GHCR_OWNER must be exactly mmjsmohit"
[[ "$mode" == sha || "$mode" == release ]] || die "invalid mode"
[[ "$image" =~ ^(llm-proxy|sandbox-router|react-agent-runner)$ ]] || die "image is not allowlisted"
[[ "$commit" =~ ^[0-9a-f]{40}$ ]] || die "commit must be a full lowercase SHA"
registry="ghcr.io/$owner/$image"; sha_ref="$registry:sha-$commit"
lookup() { .github/scripts/registry-ref-state.sh "$1"; }
verify_existing() {
  local digest=$1
  RESOLVED_COMMIT="$commit" "${PUBLISH_VERIFY_COMMAND:-.github/scripts/verify-image-attestations.sh}" "$registry@$digest"
  GHCR_OWNER="$owner" REGISTRY_ACCESS=authenticated RESOLVE_IMAGES="$image" "${PUBLISH_RESOLVE_COMMAND:-.github/scripts/resolve-image-digests.sh}" "$commit" "sha-$commit" >/dev/null
}
read -r sha_state sha_digest < <(lookup "$sha_ref")
if [[ "$mode" == release ]]; then
  [[ "$release_tag" =~ ^v[0-9A-Za-z._-]+$ ]] || die "invalid release tag"
  [[ "$sha_state" == present ]] || die "source SHA image is absent; releases never rebuild"
  verify_existing "$sha_digest"
  release_ref="$registry:$release_tag"
  read -r destination_state destination_digest < <(lookup "$release_ref")
  if [[ "$destination_state" == present ]]; then
    [[ "$destination_digest" == "$sha_digest" ]] || die "release tag reassignment detected"
    emit pushed false; emit digest "$destination_digest"; exit 0
  fi
  crane cp "$registry@$sha_digest" "$release_ref"
  read -r post_state post_digest < <(lookup "$release_ref")
  [[ "$post_state" == present && "$post_digest" == "$sha_digest" ]] || die "release destination post-copy digest mismatch"
  emit pushed true; emit digest "$post_digest"; exit 0
fi
if [[ "$sha_state" == present ]]; then
  verify_existing "$sha_digest"; emit pushed false; emit digest "$sha_digest"; exit 0
fi
case "$image" in
  llm-proxy) dockerfile=deployments/docker/llm-proxy/Dockerfile ;;
  sandbox-router) dockerfile=deployments/docker/sandbox-router/Dockerfile ;;
  react-agent-runner) dockerfile=deployments/docker/secondary-backend/Dockerfile ;;
esac
metadata=$(mktemp "${RUNNER_TEMP:-/tmp}/build-metadata.XXXXXX.json")
archive=$(mktemp "${RUNNER_TEMP:-/tmp}/image.XXXXXX.oci.tar")
archive_dir=$(mktemp -d "${RUNNER_TEMP:-/tmp}/image.XXXXXX.oci")
trap 'rm -f "$metadata" "$archive"; rm -rf "$archive_dir"' EXIT
docker buildx build --platform linux/amd64 --provenance=mode=min --sbom=false \
  --label 'org.opencontainers.image.source=https://github.com/mmjsmohit/amiable' \
  --label "org.opencontainers.image.revision=$commit" \
  --label "org.opencontainers.image.version=sha-$commit" \
  --label "org.opencontainers.image.created=${BUILD_CREATED:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}" \
  --metadata-file "$metadata" --output "type=oci,dest=$archive" -t "$sha_ref" -f "$dockerfile" .
built=$(jq -r '.["containerimage.digest"] // empty' "$metadata")
[[ "$built" =~ ^sha256:[0-9a-f]{64}$ ]] || die "Buildx did not return a parent digest"
# Trivy accepts an OCI image layout directory, not a Buildx OCI archive tarball.
tar -xf "$archive" -C "$archive_dir"
[[ -f "$archive_dir/oci-layout" && -f "$archive_dir/index.json" ]] || die "Buildx output is not a valid OCI image layout"
trivy image --input "$archive_dir" --scanners secret --exit-code 1 --quiet
read -r race_state race_digest < <(lookup "$sha_ref")
if [[ "$race_state" == present ]]; then verify_existing "$race_digest"; emit pushed false; emit digest "$race_digest"; exit 0; fi
skopeo copy --all --preserve-digests "oci-archive:$archive" "docker://$sha_ref" >/dev/null
read -r post_state post_digest < <(lookup "$sha_ref")
[[ "$post_state" == present && "$post_digest" == "$built" ]] || die "authenticated post-push digest mismatch"
emit pushed true; emit digest "$post_digest"
