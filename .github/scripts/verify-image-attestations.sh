#!/usr/bin/env bash
set -Eeuo pipefail

die() { printf 'verify-image-attestations: %s\n' "$*" >&2; exit 1; }

repository=${ATTESTATION_REPOSITORY:-mmjsmohit/amiable}
workflow=${ATTESTATION_WORKFLOW:-mmjsmohit/amiable/.github/workflows/publish-images.yml}
source_sha=${RESOLVED_COMMIT:?RESOLVED_COMMIT is required}
(( $# > 0 )) || die "pass one or more immutable ghcr.io image@sha256 references"

for ref in "$@"; do
  [[ "$ref" =~ ^ghcr\.io/[a-z0-9_.-]+/[a-z0-9_.-]+@sha256:[0-9a-f]{64}$ ]] || die "invalid immutable OCI reference: $ref"
  gh attestation verify "oci://$ref" \
    --repo "$repository" \
    --signer-workflow "$workflow" \
    --source-digest "$source_sha" >/dev/null
  printf 'Verified trusted build provenance for %s\n' "${ref%@*}"
done
