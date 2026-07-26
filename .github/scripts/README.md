# Deployment helper contracts

## Warm Sandbox rotation

`rotate-warm-sandboxes.sh` normally replaces stale runner images. With
`FORCE_ROTATE_ALL=true`, it replaces a snapshotted set of unclaimed,
warm-pool-owned Sandbox names one at a time. Deployment and rollback capture
that file before changing or restoring Secret data and pass it through
`FORCE_ROTATE_NAMES_FILE`. An
expected-image Sandbox that is still provisioning is awaited, not classified
as stale. This mode is mandatory when `amiable-secrets` changes or is restored,
because image equality does not prove a Pod consumed the current Secret data.

## OCI rollback child resolution

`resolve-platform-child.sh` accepts only immutable `sha256` references. OCI
indexes and Docker manifest lists must contain exactly one linux/amd64 child.
For an ordinary OCI or Docker image manifest, its config must report
linux/amd64 and the parent manifest digest is also the runtime child digest.

## Cloudflare DNS metadata

Forward reconciliation uses `PATCH` for existing records and changes only the
routing fields `type`, `name`, `content`, `ttl`, and `proxied`. It deliberately
omits `comment`, `tags`, and `settings`, preserving operator metadata.

Rollback captures the complete prior records, then restores the allowlisted
mutable shape: routing fields plus `comment`, `tags`, and `settings` when those
fields were returned by Cloudflare. Server-owned IDs and timestamps are never
submitted. A record absent before deployment is deleted on rollback; a prior
record is patched in place when possible to retain identity and metadata.

## Live warm adoption

`verify-live-sandbox.sh` creates a disposable claim without `spec.env`, proves
the assigned Sandbox existed in the warm pool before the claim, and verifies
ownership transferred from the `SandboxWarmPool` to that exact
`SandboxClaim`. HTTP, WebSocket, and preview routes are mandatory, and an EXIT
trap always deletes the claim. Cold-start tests requiring injected
`PROJECT_ID` are a separate concern and are not used as warm-adoption proof.

## Production image transformation

The renderer accepts either staged Docker Hub source names or canonical GHCR
`seed-required` base inputs from the Kubernetes workstream. Both map to the
same verified immutable GHCR parent digests; no mutable base tag may survive
the production render.
