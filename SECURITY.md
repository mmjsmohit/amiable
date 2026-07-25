# Security

## Action required: rotate the leaked Cloudflare R2 credentials

**Live Cloudflare R2 (S3-compatible) credentials were committed to this
repository's git history.** They were hardcoded as *default values* in
`internal/config/config.go` — an R2 access key ID, its secret access key, and the
bucket endpoint hostname — so the running service used them even with no
environment configured.

They were removed from the working tree in commit `1dfe0d3`
("feat(k8s): make cluster deployment IP-agnostic and remove committed secrets"),
which introduced them in `11f8eb2` ("feat: add sandbox k8s manifest and
initialize project crud").

**Removing a secret from `HEAD` does not invalidate it.** The values are still
readable in every clone, fork, fetched pack and CI cache of this repository, and
they remain valid until they are rotated at the provider. Anyone who ever cloned
this repo can read them with a single command.

### What to do

1. **Rotate the R2 API token in the Cloudflare dashboard.**
   - Cloudflare dashboard → **R2** → **Manage R2 API Tokens**.
   - Find the token whose Access Key ID matches the one in the history (see
     "Locating the leaked values" below) and **Delete / Roll** it. Deleting is
     preferable — it revokes the old credential immediately, whereas simply
     creating a new token leaves the leaked one live.
   - Create a replacement token scoped as narrowly as possible: **Object
     Read & Write** on the single Amiable bucket only, not account-wide admin.
2. **Audit for misuse before rotating away the evidence.** Check the bucket for
   unexpected objects, deletions, or egress:
   Cloudflare dashboard → **R2** → the bucket → **Metrics**, plus account
   **Audit Logs**. Note the leak window: the credentials were exposed from
   `11f8eb2` until they are rotated, not until `1dfe0d3`.
3. **Supply the new credentials via environment variables / Kubernetes
   Secrets only** — see [Supplying credentials](#supplying-credentials).
4. **Do not attempt to erase the history.** Rewriting it (`git filter-repo`,
   force-push) invalidates every existing clone and PR while doing nothing to
   invalidate an already-copied credential. Rotation is the fix; history rewrite
   is at best cosmetic cleanup afterwards.

Also rotate, on the same basis:

- **`JWT_SECRET`** — a hardcoded default (`"8000"`) shipped in the same commits.
  Any token signed with it is forgeable by anyone reading the history. It is now
  required at startup with no default, so a deployment cannot accidentally fall
  back to it, but a previously deployed instance may still be using it. Generate
  a fresh one (`openssl rand -base64 48`); this invalidates existing sessions,
  which is the intended effect.

### Locating the leaked values

To identify exactly which credential to revoke without copying it anywhere:

```bash
# Show the commits that added/removed the hardcoded defaults.
git log --all --oneline -S 'S3_ACCESS_KEY_ID' -- internal/config/config.go

# Read the access key ID as it appeared, to match it in the Cloudflare dashboard.
git show 11f8eb2:internal/config/config.go | grep S3_ACCESS_KEY_ID
```

Match the Access Key ID against the token list in the R2 dashboard. Never paste
the secret access key into a ticket, chat message, or CI log.

## Supplying credentials

No credential belongs in the repository — not in source defaults, not in a
committed manifest, not in `.env`. `.gitignore` excludes `.env` and any
`*kubeconfig*` file; [`.env.example`](.env.example) is the template and holds
only placeholders.

### Local development

Copy the template and fill it in. `.env` is gitignored.

```bash
cp .env.example .env
$EDITOR .env
```

Relevant variables:

| Variable | Purpose |
|---|---|
| `S3_ACCESS_KEY`, `S3_SECRET_KEY` | R2/S3 credentials |
| `S3_BUCKET`, `S3_REGION`, `S3_ENDPOINT` | R2/S3 target |
| `JWT_SECRET` | Session token signing key (required, no default) |
| `LLM_API_KEY` | Upstream LLM provider key — only `llm-proxy` needs it |
| `FRONTEND_URL` | Allowed browser origin(s) for CORS |

The primary backend also accepts the older `S3_BUCKET_NAME`, `S3_REGION_NAME`,
`S3_ENDPOINT_URL`, `S3_ACCESS_KEY_ID` and `S3_SECRET_ACCESS_KEY` spellings as
deprecated fallbacks; prefer the canonical names above.

### Kubernetes

Credentials live in the `amiable-secrets` Secret and are injected with
`secretKeyRef`, never as literal values in a manifest. Build the Secret from your
environment:

```bash
export LLM_API_KEY="..." R2_BUCKET="..." R2_REGION="auto" \
       R2_ENDPOINT="https://<account-id>.r2.cloudflarestorage.com" \
       R2_ACCESS_KEY="..." R2_SECRET_KEY="..."

make cluster-secrets
```

`make cluster-secrets` builds the Secret manifest on stdin and pipes it to
`kubectl apply -f -`, so values never appear in any process's argv — unlike
`kubectl create secret --from-literal=...`, which is visible to `ps` and to audit
tooling. It is idempotent, so **re-running it is how you rotate**: update the
exported values and run it again, then restart the consumers so they pick up the
new values:

```bash
kubectl rollout restart deployment/llm-proxy-deployment
kubectl rollout restart deployment/sandbox-router-deployment
```

Sandboxes read the Secret through `deployments/k8s/sandbox-template.yaml`, so
existing sandbox pods must be recycled to pick up rotated keys.

Note that a Kubernetes Secret is only base64-encoded, not encrypted, unless
encryption at rest is enabled on the cluster. Anyone with `get secret` in the
namespace can read it, so keep RBAC tight.

### CI and other automation

Use the platform's secret store (GitHub Actions encrypted secrets, or your
provider's equivalent) and expose values as environment variables to the job.
Never `echo` a secret, and never write one into a build artifact or log.

## Other security notes

- **The Sandbox Router is an unauthenticated public LoadBalancer proxy.** It
  accepts a caller-controlled sandbox ID, namespace and port and proxies to
  `<name>.<namespace>.svc.<cluster-domain>`. There is no authentication on it
  today. Do not expose it to the internet with anything sensitive reachable in
  the cluster; the `networkPolicyManagement: Managed` setting on the
  SandboxTemplate restricts sandbox *ingress* to the router but does not
  authenticate the router's own callers.
- **CORS defaults to `*` when `FRONTEND_URL` is unset.** That is a development
  convenience: with a wildcard, any site a user visits can issue cross-origin
  calls to the API from their browser. Always set `FRONTEND_URL` in production.
- **Sandboxes hold no LLM provider key.** They run with `LLM_PROVIDER=proxy` and
  route through `llm-proxy`, which is the only process holding `LLM_API_KEY`.
  Keep it that way — a sandbox runs model-authored code.

## Reporting a vulnerability

Report suspected vulnerabilities privately to the repository owner rather than
opening a public issue.
