# Amiable testing and data-plane deployment

This repository has two separate operating modes:

- **Local/hybrid development** runs PostgreSQL, the primary backend, and the
  Next.js frontend outside Kubernetes. The base Kubernetes manifests expose the
  router directly through a `LoadBalancer` and use dynamic `nip.io` routing.
- **Production data plane** deploys only `llm-proxy`, `sandbox-router`, and
  `react-agent-runner` through the agent-sandbox `SandboxTemplate` and
  `SandboxWarmPool`, plus F5 NGINX OSS and cert-manager. Production is deployed
  manually from protected `main` using immutable, attested public GHCR images.

The production URL is an **unauthenticated router endpoint**, not the Amiable
web application. This deployment does not include the Next.js frontend, primary
backend, PostgreSQL, database migrations, or router authentication. Choosing a
managed PostgreSQL provider is therefore outside this deployment.

## Local and hybrid smoke testing

For a fully local control plane, start PostgreSQL and run migrations, then run
the three application processes in separate terminals:

```bash
docker run -d --name amiable-db \
  -e POSTGRES_USER=amiable -e POSTGRES_PASSWORD=amiable \
  -e POSTGRES_DB=amiable -p 5432:5432 postgres:16-alpine
export DATABASE_URL='postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable'
make migrate

PORT=8090 LLM_PROVIDER=gemini LLM_API_KEY='<gemini-key>' \
  LLM_MODEL=gemini-flash-latest go run ./cmd/llm-proxy
PORT=8000 DATABASE_URL="$DATABASE_URL" JWT_SECRET='<local-random-value>' \
  go run ./cmd/primary-backend
PROJECT_ID=local-test-project WORKSPACE_DIR=./workspace-test \
  LLM_PROVIDER=proxy LLM_PROXY_URL=http://localhost:8090 \
  go run ./cmd/secondary-backend

cd frontend
NEXT_PUBLIC_API_URL=http://localhost:8000 \
NEXT_PUBLIC_ROUTER_DOMAIN=localhost npm run dev -- -p 3001
```

Open `http://localhost:3001`.

`PROJECT_ID` above is the local/dev shortcut: it binds the secondary backend to a
project at startup and bootstraps its workspace immediately. In Kubernetes the
sandbox instead starts *unbound* as a warm-pool member and is told its project by
the primary backend after its claim adopts it:

```bash
curl -X POST http://localhost:5000/api/v1/project \
  -H 'Content-Type: application/json' \
  -d '{"project_id":"local-test-project"}'   # 202, bootstrap runs in background
curl http://localhost:5000/readyz            # 200 as soon as the server listens
curl http://localhost:5000/workspacez        # 503 until the workspace is serviceable
```

For hybrid development, install agent-sandbox v0.5.0, create
`default/amiable-secrets`, and deploy the base manifests:

```bash
export KUBECONFIG="$HOME/.kube/amiable-lke.yaml"
export LLM_API_KEY='<gemini-key>'
export R2_BUCKET='<bucket>' R2_REGION='auto'
export R2_ENDPOINT='https://<account-id>.r2.cloudflarestorage.com'
export R2_ACCESS_KEY='<access-key>' R2_SECRET_KEY='<secret-key>'

# Obtain these parent-index digests from one successful Stage B SHA publication
# as described below. Tags and child digests are not accepted.
export LLM_PROXY_IMAGE='ghcr.io/mmjsmohit/llm-proxy@sha256:<64-lowercase-hex>'
export SANDBOX_ROUTER_IMAGE='ghcr.io/mmjsmohit/sandbox-router@sha256:<64-lowercase-hex>'
export REACT_AGENT_RUNNER_IMAGE='ghcr.io/mmjsmohit/react-agent-runner@sha256:<64-lowercase-hex>'
make cluster-bootstrap
```

`make cluster-info` discovers the current router address and prints
`GATEWAY_URL` and `NEXT_PUBLIC_ROUTER_DOMAIN`; never hard-code a load-balancer
address. The base render intentionally keeps `sandbox-router-svc` as
`LoadBalancer` and leaves `ROUTER_DOMAIN` unset so the router recognizes the
dynamic `*.nip.io` host. Typical base URLs are:

```text
http://<ROUTER_IP>:8080/healthz
ws://<sandbox-id>.5000.<ROUTER_IP>.nip.io:8080/api/v1/ws
http://<sandbox-id>.3000.<ROUTER_IP>.nip.io:8080/
```

When scripting discovery, parse stdout only. Do not use `2>&1`: a harmless
kubectl version-skew warning on stderr can corrupt an IP or hostname value.

There are no checked-in deployable fallback images. The compatibility entry
point is `deployments/k8s/kustomization.yaml`, with canonical resources under
`deployments/k8s/base/`; all three contain `:seed-required` replacement anchors.
Do not apply either Kustomize tree directly. `make cluster-render`,
`cluster-deploy`, and `cluster-bootstrap` require the three exact variables
above. They reject a missing value, wrong package name, tag, non-lowercase or
non-64-character digest, or a reference that cannot be inspected with a clean
anonymous Docker config. They render in a temporary tree and fail if any
`seed-required` anchor remains, so invalid input never reaches `kubectl apply`.

Obtain the parent-index references only after Stage B succeeds for all three
packages at the same protected-main commit. Given that full commit SHA and
`crane`, independently resolve the public SHA tags without registry credentials:

```bash
export IMAGE_SHA='<full-40-character-successful-stage-b-commit>'
anon=$(mktemp -d)
printf '{"auths":{}}\n' >"$anon/config.json"

export LLM_PROXY_IMAGE="ghcr.io/mmjsmohit/llm-proxy@$(
  DOCKER_CONFIG="$anon" crane digest "ghcr.io/mmjsmohit/llm-proxy:sha-$IMAGE_SHA"
)"
export SANDBOX_ROUTER_IMAGE="ghcr.io/mmjsmohit/sandbox-router@$(
  DOCKER_CONFIG="$anon" crane digest "ghcr.io/mmjsmohit/sandbox-router:sha-$IMAGE_SHA"
)"
export REACT_AGENT_RUNNER_IMAGE="ghcr.io/mmjsmohit/react-agent-runner@$(
  DOCKER_CONFIG="$anon" crane digest "ghcr.io/mmjsmohit/react-agent-runner:sha-$IMAGE_SHA"
)"
rm -rf "$anon"

make cluster-render > /tmp/amiable-nipio.yaml  # inspect; no cluster mutation
make cluster-deploy                            # revalidates, renders, applies
```

Use the parent digests reported/resolved by Stage B, not the linux/amd64 child
digests. A successful Stage B run establishes attestations, labels, and public
anonymous pullability; the local base target deliberately checks shape/name and
anonymous resolution, not GitHub attestation provenance itself.

## One-time GitHub production configuration

### Ref and environment protections

Configure these repository settings before enabling publication or deployment:

1. Protect `main`; require pull requests and successful exact-commit CI before
   merge, and prevent direct pushes/force pushes.
2. Protect `v*` tags against unauthorized creation, update, and deletion.
3. Create a GitHub environment named `production`, add required reviewers, and
   restrict deployment branches/tags to **protected branches**, with only
   protected `main` allowed by repository policy.

Production deployment uses only `workflow_dispatch`, has a
`github.ref == 'refs/heads/main'` guard, and is serialized without cancelling an
in-progress run. It never deploys automatically after a push or release.

### Production environment secrets

Add these as **environment secrets**, not repository variables and never in an
`.env` file:

| GitHub secret | Runtime destination |
|---|---|
| `LKE_KUBECONFIG_B64` | Temporary mode-0600 runner kubeconfig; never a Kubernetes Secret |
| `LLM_API_KEY` | `default/amiable-secrets`: `llm-api-key` |
| `R2_BUCKET` | `default/amiable-secrets`: `r2-bucket` |
| `R2_REGION` | `default/amiable-secrets`: `r2-region` |
| `R2_ENDPOINT` | `default/amiable-secrets`: `r2-endpoint` |
| `R2_ACCESS_KEY` | `default/amiable-secrets`: `r2-access-key` |
| `R2_SECRET_KEY` | `default/amiable-secrets`: `r2-secret-key` |
| `CLOUDFLARE_API_TOKEN` | `cert-manager/cloudflare-api-token`: `api-token` |

The Cloudflare token needs only Zone Read and DNS Edit for the selected zone.
Encode the kubeconfig without line wrapping before storing it:

```bash
base64 < "$KUBECONFIG" | tr -d '\n' | gh secret set LKE_KUBECONFIG_B64 --env production
```

Set all other secrets from stdin, for example
`printf '%s' "$LLM_API_KEY" | gh secret set LLM_API_KEY --env production`.
Never put a value directly on a command line.

### Production environment variables

Configure these exact environment variables. The deploy job asserts every
reviewed pin and fails before cluster access when one is absent or different:

| Variable | Required value |
|---|---|
| `ROUTER_DOMAIN` | Bare router domain in the Cloudflare zone, without scheme/path |
| `CLOUDFLARE_ZONE_ID` | Exact target zone ID |
| `CLOUDFLARE_ZONE_NAME` | Exact target zone name |
| `ACME_EMAIL` | Let's Encrypt account contact |
| `EXPECTED_KUBE_CONTEXT` | Exact production kubectl context |
| `GHCR_OWNER` | `mmjsmohit` (lowercase) |
| `INGRESS_CHART_VERSION` | Must be `2.6.1`; Helm chart pin |
| `INGRESS_CONTROLLER_VERSION` | Must be `5.5.1`; live image is also checked |
| `CERT_MANAGER_VERSION` | Must be `v1.21.0`; Helm and live image pin |
| `AGENT_SANDBOX_VERSION` | Must be `v0.5.0` |
| `DNS_TTL` | Must be `300` (Cloudflare DNS-only) |

Example: `gh variable set ROUTER_DOMAIN --env production --body router.example.com`.

### Public GHCR packages and attestations

The only published packages are:

- `ghcr.io/mmjsmohit/llm-proxy`
- `ghcr.io/mmjsmohit/sandbox-router`
- `ghcr.io/mmjsmohit/react-agent-runner`

In each package's GitHub **Package settings**, link this repository, grant its
Actions workflow write access, and set visibility to **Public**. Anonymous pulls
are mandatory. Do not create a PAT, `ghcr-pull` Secret, Docker config Secret, or
`imagePullSecrets`.

Protected-main publishing is append-only and one per-commit concurrency group
serializes the complete image set. A single job reconciles images in this exact
order: `llm-proxy`, `sandbox-router`, then `react-agent-runner`. For each image,
it looks up `sha-<full-40-character-commit>` with authenticated registry access
before building. An absent tag is
built once for linux/amd64, secret-scanned, pushed, checked against the Buildx
digest, and given a GitHub build-provenance attestation whose subject is the
parent OCI index. An existing tag is never overwritten or rebuilt: its
attestation, index shape, and amd64 child source/revision labels must validate or
the job fails. A separate logged-out pull checks that image anonymously.

Treat first publication as a stop/go operation. New GHCR packages start private.
The first protected-main run can build and attest all three with authenticated
access, then intentionally fail its final logged-out visibility gate. Set every
new package to **Public** in GitHub Package settings and rerun that same workflow
run/SHA. The rerun verifies each existing attested SHA without rebuilding, then
proves all three resolve and pull anonymously. This is the supported resumable
first-publication order; do not delete or overwrite valid SHA tags merely to
change visibility.

All three packages must reach the **public + attested + anonymously pullable**
state for the same concrete SHA before any nip.io base deployment, production
dispatch, or release alias.
An absent tag is resumable by building it; an existing valid tag is a verified
no-op. An existing unattested, mismatched, or otherwise invalid tag fails closed
and is not repaired automatically. Package-name creation alone is never enough
to supply the nip.io digest inputs.

The workflow uses the ephemeral repository `GITHUB_TOKEN` for publishing and
attestation. Deployment preflight uses its own ephemeral `GITHUB_TOKEN` only to
run `gh attestation verify` against all three immutable parent digests, then
logs out and removes Docker auth before the anonymous-pull check. No registry
credential reaches the cluster.

Protected `v*` tags are aliases of already published SHA index digests. The
publisher dereferences annotated tags, proves the commit is reachable from
protected `origin/main`, verifies the existing SHA artifacts, and creates an
append-only registry alias without rebuilding or issuing a new build
attestation. After validating the commit, create an annotated protected tag with
`git tag -a v1.2.3 <main-commit> -m 'v1.2.3' && git push origin v1.2.3`.

## Staged migration

Perform each stage as a separate protected-main merge/run. Do not combine stages
and lose the known-good nip.io rollback point.

| Stage | Change and stop/go evidence | Rollback point |
|---|---|---|
| A — verification | Merge reusable exact-commit CI and render checks. Proceed only when the merge SHA passes Go, YAML/Kustomize, and no-push image builds. | Previous protected-main commit; nip.io deployment is untouched. |
| B — GHCR seed | Enable sequential SHA publication. The first run may create private packages and fail the visibility gate after authenticated build/attestation. Make all three public, rerun the same SHA, and require three attestations, valid child labels, and anonymous pulls. Record the three parent-index digest refs; rerun again to confirm verified no-build no-ops. | Checked-in `seed-required` anchors remain undeployable. Stop on any private, unattested, invalid, or missing SHA. |
| C — digest-required base/overlay | Move canonical resources under `deployments/k8s/base/` with three `seed-required` anchors. Require explicit Stage B parent-digest inputs for nip.io rendering/deployment; confirm missing, malformed, tagged, or non-public refs fail before apply. Preserve base `LoadBalancer` and absent `ROUTER_DOMAIN`; production uses its independently resolved verified GHCR digests and patches only production to `ClusterIP`/custom domain. | Reapply the last known-good three immutable parent refs; there is no checked-in public fallback tag. No production deploy runs automatically. |
| D — production | Merge F5/cert-manager and the deploy workflow, approve and dispatch from `main`, then validate Kubernetes runtime digests, DNS/TLS, HTTP redirect/HTTPS health, and a disposable live Sandbox over HTTP, WSS, and preview. | The failure trap restores the captured managed Kubernetes resources, exact Secrets, and three DNS names, then performs required rollouts/eligible warm rotation. Dependency installs/upgrades remain outside rollback scope. |
| E — later release aliases | For subsequent releases, create a protected tag for a validated main commit and confirm release digests equal existing SHA digests with no build. Deploy by release ref; repeat deployment should no-op where state is unchanged. | Continue deploying the validated SHA ref; do not move or reuse a release tag. |

## Manual production deployment

Run the workflow from `main` and select either a published SHA tag or protected
release alias:

```bash
gh workflow run deploy-production.yml --ref main \
  -f image_ref=sha-<full-40-character-main-commit>

# After Stage E:
gh workflow run deploy-production.yml --ref main -f image_ref=v1.2.3
```

Before cluster or DNS mutation, preflight proves ref ancestry, all three parent
attestations, linux/amd64 child descriptors, OCI source/revision labels, and
anonymous pullability. The cluster applies immutable `@sha256:...` parent index
references—never `latest` or another mutable deployment tag.

Production patches only `sandbox-router-svc` to `ClusterIP` and sets
`ROUTER_DOMAIN`. F5 NGINX OSS chart 2.6.1 runs two replicas and the workflow
requires controller image 5.5.1.
The deployment fails rather than adopting a conflicting `IngressClass/nginx`.
The Helm settings are
`controller.ingressClass.name=nginx`, `controller.ingressClass.create=true`,
`controller.service.type=LoadBalancer`, and `controller.replicaCount=2`.

The router Ingress uses class `nginx`, backend `sandbox-router-svc:8080`, `/`
with `Prefix` matching, SSL redirect, WebSocket service routing, and 3600-second
read/send timeouts. cert-manager chart/live images v1.21.0 obtain `router-tls`
by Cloudflare DNS-01 for these three hosts:

```text
<ROUTER_DOMAIN>
*.5000.<ROUTER_DOMAIN>
*.3000.<ROUTER_DOMAIN>
```

Cloudflare records are DNS-only. The exact public URLs are:

```text
https://<ROUTER_DOMAIN>/healthz
wss://<sandbox-id>.5000.<ROUTER_DOMAIN>/api/v1/ws
https://<sandbox-id>.5000.<ROUTER_DOMAIN>/
https://<sandbox-id>.3000.<ROUTER_DOMAIN>/
```

HTTPS protects transport only. It does **not** authenticate or authorize router
callers. The workflow mandates HTTP-to-HTTPS redirect and
`https://<ROUTER_DOMAIN>/healthz` returning 200. It also installs checksum-pinned
`websocat` 1.14.1, creates a disposable `SandboxClaim`, and requires routed
port-5000 HTTP, WSS ping, and non-empty preview responses before success. The
claim is deleted through normal claim lifecycle cleanup.

The workflow reads the F5 Service's load-balancer IP and hostname separately,
with kubectl stderr kept out of parsed values. It creates DNS-only `A` records
when an IP is present or `CNAME` records when a hostname is present for the base
and both wildcard names. A conflicting existing record type fails the deploy;
the workflow does not delete unrelated DNS records. Existing records are
updated with `PATCH` using only routing fields (`type`, `name`, `content`, `ttl`,
and `proxied:false`), preserving Cloudflare/operator metadata such as comments,
tags, settings, identifiers, and timestamps.

## Secret rotation and warm-pool safety

Update a GitHub `production` environment secret through stdin, then dispatch the
same known-good image reference. The workflow compares canonical Secret data
without printing values and reports only changed/unchanged flags.

- An `amiable-secrets` change restarts `llm-proxy-deployment`, even when its
  image digest is unchanged.
- A runner digest change refreshes stale eligible Sandboxes. Any
  `amiable-secrets` change sets `FORCE_ROTATE_ALL=true`, snapshots every
  initially eligible unclaimed pool-owned Sandbox, and replaces that set even
  when the runner parent/child digests are unchanged. This forces new Pods to
  consume the new Secret data.
- The workflow re-reads ownership immediately before deleting each **Sandbox
  CR**, skips claim races, waits for one ready replacement with expected
  digests/Secret references, and then continues. It never intentionally deletes
  more than one eligible Sandbox at a time.
- Claimed/active Sandboxes are never altered. They retain their running state
  until normal claim lifecycle cleanup.

Rollback uses the same forced mode when it restores a changed
`amiable-secrets`, so eligible warm Sandboxes return to the restored Secret state
even when the image digest remains the same.

Never delete sandbox Pods directly, never bulk-delete Sandbox CRs, and do not
assume applying `SandboxTemplate` automatically refreshes the warm pool.

For an R2 rotation, revoke the exposed/old provider credential, set both new
`R2_ACCESS_KEY` and `R2_SECRET_KEY`, and redeploy the same image ref. Preserve a
recoverable credential during the transition so active claims that intentionally
remain on old state are not broken before their normal cleanup.

## Validation and rollback

After a successful run, the current summary records the resolved commit, three
immutable image refs, `amiable-secrets` changed state, rotated/replacement warm
Sandbox names, anonymous-pull success, live-claim success, HTTPS health URL,
and that rollback was not required. Gather dependency-version, child-digest,
certificate, and route details directly from their steps without logging
credentials.

Useful independent checks are:

```bash
curl -fsS "https://$ROUTER_DOMAIN/healthz"
kubectl -n nginx-ingress get deploy,pods,svc
kubectl -n default get deploy,sandboxtemplate,sandboxwarmpool,sandbox
kubectl -n default get ingress
kubectl -n default get certificate router-tls
kubectl get clusterissuer letsencrypt-cloudflare
```

The normal deploy already performs the disposable live-claim HTTP/WSS/preview
test. The claim intentionally has only `spec.warmPoolRef`; it does **not** set
`spec.env`, because env injection can make the controller cold-start instead of
adopting a warm Sandbox. Before creating the claim, validation records the names
of Sandboxes owned by `SandboxWarmPool/react-agent-warm-pool`. It then requires
the claimed Sandbox to be one of those pre-existing names and verifies ownership
transferred to the new `SandboxClaim` UID/name with the warm-pool owner removed.
Only after proving adoption does it test HTTP, WSS, and preview.

A same-ref repeat deployment should additionally prove that publication
does not rebuild/tag images, unchanged Secrets remain unchanged, and current
warm Sandboxes do not require replacement.

### Automated rollback scope

Before rendered-resource mutation, the deployment captures managed Kubernetes
resources and exact Secret state. DNS reconciliation captures each managed
name's prior records. Any later error invokes rollback with all five required
inputs: state, two Secret snapshots, managed-resource snapshot directory, and
DNS snapshot. The deployment preserves the original failure and records whether
rollback itself succeeded or failed.

The automated scope is:

- Kubernetes: restore/delete the captured prior state of the two Deployments,
  two Services, `SandboxTemplate/react-agent-template`,
  `SandboxWarmPool/react-agent-warm-pool`, `Ingress/sandbox-router`,
  `Certificate/router-tls`, and `ClusterIssuer/letsencrypt-cloudflare`.
- Secrets: restore the exact prior `default/amiable-secrets` and
  `cert-manager/cloudflare-api-token`, including restoring absence.
- DNS: restore the prior records for `<ROUTER_DOMAIN>`,
  `*.5000.<ROUTER_DOMAIN>`, and `*.3000.<ROUTER_DOMAIN>`.
- Rollouts: restart the proxy when the Amiable Secret changed and rotate only
  eligible unclaimed warm Sandboxes when runner/Secret state requires it.

DNS rollback is intentionally allowlisted. For each managed name it rejects
ambiguous current or prior sets containing more than one record. It deletes a
record created by the failed deploy when the prior set was empty; otherwise it
`PATCH`es the current record or recreates a missing one with routing fields plus
captured optional `comment`, `tags`, and `settings`. Server-owned IDs,
timestamps, and other non-allowlisted response fields are never replayed.

This scope does not undo agent-sandbox, F5, or cert-manager installs/upgrades,
which occur before rollback capture. It waits for proxy/router rollouts and uses
eligible warm-Sandbox rotation, but it does not rerun full production HTTPS,
WSS, or preview validation after restoration. Therefore do not describe a
rollback success message as proof of transactional or end-to-end recovery until
a forced-failure run verifies restored Kubernetes, DNS, Secrets, and live routes.
If manual recovery is needed, dispatch `main` with the last known-good
main-reachable SHA/release ref. Never move an existing SHA or release tag.
