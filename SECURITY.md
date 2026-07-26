# Security

## Action required: rotate leaked Cloudflare R2 credentials

Live Cloudflare R2 credentials were committed to this repository's history as
defaults in `internal/config/config.go`. They were introduced in `11f8eb2` and
removed from the working tree in `1dfe0d3`, but removal from `HEAD` does not
revoke them. Every clone, fork, fetched pack, and CI cache may retain them.

1. In Cloudflare **R2 → Manage R2 API Tokens**, identify the exposed access key,
   audit R2 metrics and account audit logs, and revoke the old token.
2. Create a replacement with Object Read & Write access only to the Amiable
   bucket, not account-wide administration.
3. Store replacements only in a local ignored `.env` or the GitHub `production`
   environment. Never paste values into a ticket, chat, log, manifest, or CLI
   argument.
4. Do not treat a history rewrite as remediation. Rotation is the fix.

To identify the key without copying its secret:

```bash
git log --all --oneline -S 'S3_ACCESS_KEY_ID' -- internal/config/config.go
git show 11f8eb2:internal/config/config.go | grep S3_ACCESS_KEY_ID
```

Also rotate any deployment still using the historical `JWT_SECRET` default.
Generate a fresh signing key (`openssl rand -base64 48`); invalidating old
sessions is expected.

## Credential handling

No credential belongs in source defaults, committed manifests, `.env.example`,
or build layers. `.env` and kubeconfig files must remain ignored.

For local development, copy `.env.example` to `.env`. Canonical R2 variables
are `S3_BUCKET`, `S3_REGION`, `S3_ENDPOINT`, `S3_ACCESS_KEY`, and
`S3_SECRET_KEY`. The primary backend accepts older names only as deprecated
fallbacks. `LLM_API_KEY` belongs only in `llm-proxy`; model-authored sandbox code
must not receive an upstream provider key.

The production GitHub environment contains:

- Secrets: `LKE_KUBECONFIG_B64`, `LLM_API_KEY`, `R2_BUCKET`, `R2_REGION`,
  `R2_ENDPOINT`, `R2_ACCESS_KEY`, `R2_SECRET_KEY`, and
  `CLOUDFLARE_API_TOKEN`.
- Non-secret variables: `ROUTER_DOMAIN`, `CLOUDFLARE_ZONE_ID`,
  `CLOUDFLARE_ZONE_NAME`, `ACME_EMAIL`, `EXPECTED_KUBE_CONTEXT`, `GHCR_OWNER`,
  `INGRESS_CHART_VERSION`, `INGRESS_CONTROLLER_VERSION`,
  `CERT_MANAGER_VERSION`, `AGENT_SANDBOX_VERSION`, and `DNS_TTL`.

The workflow creates `default/amiable-secrets` with exactly `llm-api-key`,
`r2-bucket`, `r2-region`, `r2-endpoint`, `r2-access-key`, and `r2-secret-key`.
It creates `cert-manager/cloudflare-api-token` with exactly `api-token`.
Kubeconfig is decoded only to a mode-0600 runner-temporary file and is never a
cluster Secret. Kubernetes Secrets are merely base64-encoded unless cluster
encryption at rest is enabled; restrict RBAC accordingly.

Secret application and comparison run without shell tracing. Desired/live data
is canonically hashed, and only changed/unchanged state is logged. Protected
rollback files containing prior Secret data stay mode 0600 in the runner temp
directory, are never uploaded, and are deleted in an `always()` cleanup.

## CI/CD trust boundary

- Protect `main`, protect `v*` tags, and restrict the required-reviewer
  `production` environment to protected `main`. Production is manual only and
  rejects dispatch from any other ref.
- Exact-commit CI has `contents: read` only. Publication alone receives
  `packages: write`, `id-token: write`, and `attestations: write`. Deployment
  preflight receives only `contents: read`, `packages: read`, and
  `attestations: read`; cluster mutation does not receive registry credentials.
- Public GHCR packages are intentional. Before publication, ensure no image
  layer/config contains runtime credentials. SHA tags are append-only; existing
  tags must verify or fail and are never overwritten. Protected release tags
  alias an existing attested SHA digest and never rebuild.
- Every deployed image is an immutable parent OCI index digest with GitHub build
  provenance. Deployment verifies all three attestations, the linux/amd64 child
  descriptor, and child source/revision labels before any cluster mutation.

There are no long-lived GHCR credentials. The runner may authenticate to GHCR
with the ephemeral repository `GITHUB_TOKEN` for publication or
`gh attestation verify`; it then logs out and removes Docker auth. A separate
clean, logged-out pull proves anonymous access. Do not create a PAT,
`ghcr-pull`/Docker config Secret, or `imagePullSecrets`. Kubernetes pulls the
three public packages anonymously.

The checked-in nip.io base has no deployable image defaults: its three
`:seed-required` values are replacement anchors. `make cluster-render`,
`cluster-deploy`, and `cluster-bootstrap` require exact `LLM_PROXY_IMAGE`,
`SANDBOX_ROUTER_IMAGE`, and
`REACT_AGENT_RUNNER_IMAGE` public GHCR parent-index references at immutable
`@sha256` digests. It rejects missing/malformed/wrong-package/tagged values,
proves anonymous resolution with a clean Docker config, and fails if an anchor
survives rendering. Obtain all three refs from one successful Stage B SHA; never
substitute child digests or private/mutable references.

The publisher reconciles `llm-proxy`, `sandbox-router`, then
`react-agent-runner` sequentially in one serialized job. On first publication it
may create and attest private packages, then fail the logged-out visibility
gate. Make all three packages public and rerun the same SHA: valid existing tags
are verified no-ops and the run must finish with anonymous pulls for all three.
An absent tag can be built on rerun, but an existing unattested or mismatched tag
fails closed and is not repaired automatically.

## Router and workload boundary

The Sandbox Router is deliberately **public and unauthenticated** in both the
base LoadBalancer and production HTTPS configuration. It accepts a
caller-controlled sandbox ID/namespace/port and proxies into sandbox Services.
TLS protects transport; it does not add identity, authentication, authorization,
or tenant isolation. CORS is also not an authentication boundary. The managed
SandboxTemplate network policy restricts sandbox ingress to the router but does
not authenticate router callers.

Do not expose sensitive cluster Services through this router. Treat
model-authored code as untrusted; in particular, the agent's unrestricted shell
tool means workspace file containment is not a complete sandbox boundary.

When `FRONTEND_URL` is unset, the primary backend and router allow CORS from
`*`. Set the intended comma-separated browser origins wherever those services
are exposed beyond development. CORS limits browser behavior only; it does not
authenticate direct clients or make the public router private.

This Kubernetes production path is **data-plane only**: `llm-proxy`,
`sandbox-router`, and `react-agent-runner` via SandboxTemplate/WarmPool, plus
agent-sandbox, ingress, and TLS infrastructure. It does not deploy the Next.js
frontend, primary backend, PostgreSQL, migrations, or router authentication.
The environment URL (`https://<ROUTER_DOMAIN>/healthz`) is not the Amiable app,
and managed PostgreSQL selection is not part of this security/deployment model.

## Rotation and rollback safety

Changing `amiable-secrets` restarts the proxy and rotates eligible warm
Sandboxes even when image digests are unchanged. The deploy sets
`FORCE_ROTATE_ALL=true` and snapshots every initially eligible unclaimed
pool-owned Sandbox; rollback does the same when restoring changed Secret data.
Rotation deletes only one
unclaimed, warm-pool-owned **Sandbox CR** at a time after rechecking its
ownership/claim state, then waits for a ready replacement before continuing.
Claimed Sandboxes are never changed. Never delete sandbox Pods directly or
bulk-delete Sandbox CRs; applying a SandboxTemplate does not refresh existing
warm Sandboxes.

On an error after mutation begins, the deploy script passes captured state, both
exact Secret snapshots, the managed-Kubernetes snapshot directory, and the DNS
snapshot to rollback. Its scope is the managed proxy/router Deployments and
Services, runner SandboxTemplate/WarmPool, router Ingress/Certificate/issuer,
both exact Secrets, and the three managed Cloudflare DNS names. Required
proxy/router rollouts and eligible unclaimed warm-Sandbox rotation follow.

This does not undo agent-sandbox, F5, or cert-manager installation/upgrade,
which precede rollback capture, and it does not mandate full post-rollback
HTTPS/WSS/preview verification. The original deployment remains failed and
records rollback success/failure. Require a controlled forced-failure test
before treating that result as evidence of end-to-end safe recovery.

Normal production verification mandates workload/runtime digest checks, TLS
certificate state, HTTP redirect, HTTPS health, and a disposable live
SandboxClaim tested over routed HTTP, WSS, and preview. The workflow installs a
checksum-pinned `websocat` and deletes the claim through normal lifecycle
cleanup. Diagnostics and summaries must remain redacted. Scan workflow
logs/artifacts for kubeconfig, LLM, R2, Cloudflare, registry auth, and base64
Secret disclosure before accepting a release.

The mandatory live claim contains `warmPoolRef` only—no `spec.env`. Validation
records pre-existing pool-owned Sandbox names, requires the claim to adopt one
of them, then proves its ownerReference transferred from the WarmPool to the
new SandboxClaim UID/name before testing routes. This prevents a cold-starting
claim from being reported as warm-pool adoption.

Cloudflare reconciliation `PATCH`es existing records using routing fields only,
preserving comments, tags, settings, and server metadata. Rollback restores only
the allowlisted mutable routing fields plus captured optional `comment`, `tags`,
and `settings`; it never replays IDs/timestamps and fails on ambiguous multiple
record sets.

## Reporting a vulnerability

Report suspected vulnerabilities privately to the repository owner rather than
opening a public issue.
