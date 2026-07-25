# Amiable — Testing and Deployment Walkthrough

This document contains step-by-step instructions and commands to test the Amiable platform:
1. **Scenario A: Fully Local Testing** (Offline, runs all processes on your machine).
2. **Scenario B: Hybrid Testing** (Recommended: local control plane, sandboxes on Linode K8s).
3. **Scenario C: Deploy the cluster-side data plane** (LLM proxy, sandbox template, warm pool, router).

Scenarios B and C both require the one-time cluster bootstrap described in
**Cluster Prerequisites** below (agent-sandbox control plane, secrets, data plane,
and LoadBalancer IP discovery via `make cluster-info`).

---

## Scenario A: Fully Local Offline Testing

To test the entire flow locally on your machine without Kubernetes:

### 1. Start a Local PostgreSQL Instance
Run Postgres inside a Docker container:
```bash
docker run -d --name amiable-db \
  -e POSTGRES_USER=amiable \
  -e POSTGRES_PASSWORD=amiable \
  -e POSTGRES_DB=amiable \
  -p 5432:5432 \
  postgres:16-alpine
```

### 2. Run Database Migrations
Apply migrations to your local Postgres:
```bash
export DATABASE_URL="postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable"
make migrate
```

### 3. Start the LLM Proxy
Run the proxy locally to route LLM completions:
```bash
export PORT="8090"
export LLM_PROVIDER="gemini"
export LLM_API_KEY="<YOUR_GEMINI_API_KEY>" # <-- Input your Gemini API key here
export LLM_MODEL="gemini-2.5-flash"

go run ./cmd/llm-proxy
```

### 4. Start the Primary Backend
Run the control plane locally on port 8000:
```bash
export PORT="8000"
export DATABASE_URL="postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable"
export JWT_SECRET="super-secret-key-for-jwt-signing"

# Note: We run with sandboxClient=nil in local mode since we are running secondary backend manually
go run ./cmd/primary-backend
```

### 5. Start the Secondary Backend (Sandbox Runner)
Create a temporary workspace directory and start the runner locally on port 5000:
```bash
mkdir -p ./workspace-test

export PROJECT_ID="local-test-project"
export WORKSPACE_DIR="./workspace-test"
export LLM_PROVIDER="proxy"
export LLM_PROXY_URL="http://localhost:8090"

go run ./cmd/secondary-backend
```
*Note: On first startup, this will automatically scaffold a fresh React app inside `./workspace-test` and launch Vite dev server on port 3000.*

### 6. Start the Next.js Frontend
Navigate to the `frontend/` directory, set config to talk to local ports, and start the frontend:
```bash
cd frontend

export NEXT_PUBLIC_API_URL="http://localhost:8000"
export NEXT_PUBLIC_ROUTER_DOMAIN="localhost"

npm run dev -- -p 3001
```

### 7. Open Browser
Navigate to **`http://localhost:3001`**, signup, login, create a project, and verify files and diff streaming in the editor!

---

## Cluster Prerequisites (Scenarios B and C)

Both Scenario B and Scenario C require a Kubernetes cluster (we use a Linode LKE
cluster) that has been bootstrapped once. Nothing in this repo is pinned to a
specific cluster, kubeconfig path, or LoadBalancer IP — the router's public IP is
reassigned every time the cluster or the `sandbox-router-svc` Service is
recreated, so you always discover it at deploy time with `make cluster-info`.

### 1. Point kubectl at the cluster
The kubeconfig is a **credential**: download it from the Linode dashboard, keep
it outside the repo (or in the gitignored `.kube/` directory, never the repo
root), and point `KUBECONFIG` at it — every `make cluster-*` target below just
shells out to `kubectl` and inherits it.
```bash
export KUBECONFIG="$HOME/.kube/amiable-lke.yaml"
kubectl get nodes
```

### 2. Install the agent-sandbox control plane
A fresh cluster has **no** `Sandbox` / `SandboxClaim` / `SandboxTemplate` /
`SandboxWarmPool` CRDs, so applying our manifests would fail. Install the
upstream control plane first (it creates the `agent-sandbox-system` namespace,
the CRDs, and the controller):
```bash
make cluster-install-agent-sandbox
```
The version is pinned by `AGENT_SANDBOX_VERSION` in the `Makefile` (default
`v0.5.0`) and must stay in sync with the `sigs.k8s.io/agent-sandbox` version in
`go.mod`.

### 3. Create the cluster secrets
The `amiable-secrets` Secret is built from environment variables, so no
credential ever lives in the repo. Export the values first (from your password
manager / Cloudflare R2 dashboard), then run the target:
```bash
export LLM_API_KEY="<YOUR_GEMINI_API_KEY>"
export R2_BUCKET="<YOUR_R2_BUCKET>"
export R2_REGION="auto"
export R2_ENDPOINT="https://<YOUR_R2_ACCOUNT_ID>.r2.cloudflarestorage.com"
export R2_ACCESS_KEY="<YOUR_R2_ACCESS_KEY>"
export R2_SECRET_KEY="<YOUR_R2_SECRET_KEY>"

make cluster-secrets
```
The target fails with a clear message if any variable is unset. It builds the
Secret manifest on stdin and pipes it to `kubectl apply -f -`, so the values
never appear in a process's argv (unlike `kubectl create --from-literal=...`,
which is visible to `ps` and audit tooling). It is idempotent, so re-running it
rotates the values in place.

Everything deploys into the `default` namespace (see the `Makefile` comment for
why that is not configurable).

> **Credential rotation:** live R2 keys were committed to this repo's git
> history before they were removed from the tree. Removing them from `HEAD` does
> not invalidate them — rotate them in the Cloudflare dashboard and re-run
> `make cluster-secrets`. See [`SECURITY.md`](../SECURITY.md).

#### S3 / R2 environment variable names
`make cluster-secrets` turns each `R2_*` variable above into an
`amiable-secrets` key, and `sandbox-template.yaml` injects those keys into every
sandbox as `S3_BUCKET`, `S3_REGION`, `S3_ENDPOINT`, `S3_ACCESS_KEY` and
`S3_SECRET_KEY`. **Those five are the canonical names** — both the primary and
secondary backends read them.

The primary backend originally used a different set (`S3_BUCKET_NAME`,
`S3_REGION_NAME`, `S3_ENDPOINT_URL`, `S3_ACCESS_KEY_ID`,
`S3_SECRET_ACCESS_KEY`), which meant an env file written for one service left
the other without S3 access. Those spellings are still accepted as deprecated
fallbacks so existing deployments keep working, and the canonical name wins when
both are set — but use the canonical names for anything new. See
[`.env.example`](../.env.example).

#### CORS
Both the primary backend and the sandbox router read `FRONTEND_URL` — a
comma-separated list of browser origins allowed to call them cross-origin. When
it is unset they fall back to `Access-Control-Allow-Origin: *`, which is fine for
local and nip.io development but means any site a user visits can call the API
from their browser. Set it in production, e.g.
`FRONTEND_URL=https://amiable.dev`.

#### Image tags
The manifests pin image tags (`v0.1.0`) rather than `:latest`, because a mutable
tag makes a rollout unreproducible — replicas and concurrently created sandboxes
can end up on different builds, and there is nothing to roll back to. The tag is
also the Makefile's `IMAGE_TAG`, so build and deploy together:
```bash
make docker-build-all IMAGE_TAG=v0.2.0
# push each image, then bump the tag in deployments/k8s/*.yaml
```

### 4. Deploy the data plane
```bash
make cluster-deploy
```
This applies `llm-proxy.yaml`, `sandbox-template.yaml`, `sandbox-warm-pool.yaml`
and `sandbox-router.yaml` from `deployments/k8s/`.

### 5. Discover the LoadBalancer IP
```bash
make cluster-info
```
It reads the IP from the Service status at runtime and prints ready-to-paste
exports, for example:
```
Sandbox Router LoadBalancer IP: <ROUTER_IP>

export GATEWAY_URL="http://<ROUTER_IP>:8080"
export NEXT_PUBLIC_ROUTER_DOMAIN="<ROUTER_IP>.nip.io:8080"
```
If the load balancer has not been provisioned yet, the target says so and exits
non-zero instead of printing a broken empty URL — wait a moment and re-run. A
`kubectl` failure (missing Service, wrong context, no authorization) is reported
distinctly from that case.

> Steps 2–5 in one shot: `make cluster-bootstrap`.

Note: `deployments/k8s/sandbox-router.yaml` deliberately does **not** set
`ROUTER_DOMAIN`. With it unset, the router auto-detects its domain from any
`*.nip.io` Host header, so `nip.io` routing works on any cluster IP. Only set
`ROUTER_DOMAIN` when you serve a real custom domain (e.g. `preview.amiable.dev`).

---

## Scenario B: Hybrid Development Mode (Recommended)

This mode runs the control plane (Postgres, Primary Backend, LLM Proxy) locally on your Mac, but provisions sandbox pods dynamically in your **Linode LKE cluster** and routes sub-resources through the LoadBalancer Sandbox Router on port `8080` using `nip.io` wildcard DNS.

### 1. Bootstrap / verify the cluster
Complete **Cluster Prerequisites** above, then capture the router endpoint into
your shell:
```bash
export KUBECONFIG="$HOME/.kube/amiable-lke.yaml"
kubectl get nodes

# Prints the export lines for the current LoadBalancer IP
make cluster-info
```
Copy the two `export` lines it prints — you will use `GATEWAY_URL` in step 3 and
`NEXT_PUBLIC_ROUTER_DOMAIN` in step 4. Never hardcode the IP anywhere; re-run
`make cluster-info` after any cluster or Service recreation.

### 2. Run Postgres and LLM Proxy Locally
Follow Steps 1, 2, and 3 from **Scenario A** to start Postgres and the LLM Proxy locally on your machine.

### 3. Start the Primary Backend Locally
Set `GATEWAY_URL` to the value printed by `make cluster-info`, then start the backend. It will connect to your Linode cluster to provision sandboxes:
```bash
export PORT="8000"
export DATABASE_URL="postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable"
export JWT_SECRET="super-secret-key-for-jwt-signing"   # required, no default
export GATEWAY_URL="http://<ROUTER_IP>:8080"           # from: make cluster-info
export WARM_POOL_NAME="react-agent-warm-pool"
export NAMESPACE="default"

go run ./cmd/primary-backend
```

### 4. Start the Next.js Frontend
Point the frontend router domain at the LoadBalancer's wildcard `nip.io` address, again using the value from `make cluster-info`:
```bash
cd frontend

export NEXT_PUBLIC_API_URL="http://localhost:8000"
export NEXT_PUBLIC_ROUTER_DOMAIN="<ROUTER_IP>.nip.io:8080"   # from: make cluster-info

npm run dev -- -p 3001
```

### 5. Verify the Flow
1. Navigate to **`http://localhost:3001`** in your browser.
2. Sign up and click **+ New Project**.
3. The local Primary Backend will create a `SandboxClaim` in your Linode cluster. The cluster's `agent-sandbox` controller will adopt a pod and return the adopted sandbox ID (e.g. `react-agent-warm-pool-xxxxx`).
4. The frontend will open a WebSocket connection to:
   `ws://react-agent-warm-pool-xxxxx.5000.<ROUTER_IP>.nip.io:8080/api/v1/ws`
5. Send a prompt in the chat and watch the files stream into the editor in real-time, backed up to your Cloudflare R2 bucket!

Quick smoke test of the router itself:
```bash
curl -i "http://<ROUTER_IP>:8080/healthz"   # expect 200 OK
```

---

## Scenario C: Deploy / Refresh the Cluster-Side Data Plane

This scenario deploys the components that actually have manifests in
`deployments/k8s/`: the **LLM proxy**, the **sandbox template**, the **sandbox
warm pool**, and the **sandbox router** (LoadBalancer). Use it for the initial
cluster rollout and whenever you push new images for those components.

> **Not a complete production stack.** The following are **not** deployed
> in-cluster today — there are no manifests for them yet:
> - **PostgreSQL** — run it yourself (locally per Scenario A step 1, or a managed instance).
> - **Primary backend** (`cmd/primary-backend`) — no Deployment/Service manifest and no
>   image push step, so it still runs outside the cluster (with `DATABASE_URL`, `JWT_SECRET`
>   and `GATEWAY_URL` set as in Scenario B step 3).
> - **Next.js frontend** — no manifest; run it locally or host it separately.
>
> In other words, after Scenario C you still need Scenario B's local control
> plane to drive the cluster. Deploying the control plane in-cluster is future
> work, not something this walkthrough covers.

### 1. Push Updated Docker Images
```bash
# Push built images to Docker Hub
docker push mmjsmohit/sandbox-router:latest
docker push mmjsmohit/react-agent-runner:latest
docker push mmjsmohit/llm-proxy:latest
```

### 2. Bootstrap / Refresh the Cluster
Follow **Cluster Prerequisites** above — it covers `KUBECONFIG`, the
agent-sandbox control plane, the `amiable-secrets` Secret, `make cluster-deploy`,
and `make cluster-info`. That procedure is deliberately documented in exactly one
place so the credential steps cannot drift. All four steps at once:
```bash
make cluster-bootstrap
```
On a cluster that is already bootstrapped, re-applying the manifests is enough:
```bash
make cluster-deploy
make cluster-info   # prints GATEWAY_URL / NEXT_PUBLIC_ROUTER_DOMAIN
```
Use the printed `GATEWAY_URL` / `NEXT_PUBLIC_ROUTER_DOMAIN` for anything talking
to the router from outside the cluster — including the primary backend and
frontend, which still run outside it (see the note above). In-cluster clients
should keep using `http://sandbox-router-svc.default.svc.cluster.local:8080`.

### 3. Restart Deployments to Force Image Pulls
```bash
# Force router and warm pool pods to cycle and pull latest images
kubectl rollout restart deployment/sandbox-router-deployment
kubectl delete pods -l agents.x-k8s.io/warm-pool-sandbox
```
