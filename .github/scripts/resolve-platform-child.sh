#!/usr/bin/env bash
set -Eeuo pipefail
die() { printf 'resolve-platform-child: %s\n' "$*" >&2; exit 1; }
ref=${1:?usage: resolve-platform-child.sh <immutable-image-reference>}
[[ "$ref" =~ @sha256:[0-9a-f]{64}$ ]] || die "reference must contain a strict sha256 parent digest"
parent=${ref##*@}; manifest=$(crane manifest "$ref")
media=$(jq -r '.mediaType//empty' <<<"$manifest")
case "$media" in
  application/vnd.oci.image.index.v1+json|application/vnd.docker.distribution.manifest.list.v2+json)
    count=$(jq '[.manifests[]|select(.platform.os=="linux" and .platform.architecture=="amd64")]|length' <<<"$manifest")
    [[ "$count" == 1 ]] || die "index must contain exactly one linux/amd64 descriptor"
    child=$(jq -r '.manifests[]|select(.platform.os=="linux" and .platform.architecture=="amd64")|.digest' <<<"$manifest")
    ;;
  application/vnd.oci.image.manifest.v1+json|application/vnd.docker.distribution.manifest.v2+json)
    config=$(crane config "$ref")
    [[ $(jq -r '.os//empty' <<<"$config") == linux && $(jq -r '.architecture//empty' <<<"$config") == amd64 ]] || die "single manifest config is not linux/amd64"
    child=$parent
    ;;
  *) die "unsupported parent mediaType: $media" ;;
esac
[[ "$child" =~ ^sha256:[0-9a-f]{64}$ ]] || die "resolved child is not a strict sha256 digest"
printf '%s\n' "$child"
