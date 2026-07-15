# Amiable — Testing and Deployment Walkthrough

This document contains step-by-step instructions and commands to test the Amiable platform:
1. **Scenario A: Fully Local Testing** (Offline, runs all processes on your machine).
2. **Scenario B: Hybrid Testing** (Recommended: local control plane, sandboxes on Linode K8s).
3. **Scenario C: Full Kubernetes Production Deploy**.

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

## Scenario B: Hybrid Development Mode (Recommended)

This mode runs the control plane (Postgres, Primary Backend, LLM Proxy) locally on your Mac, but provisions sandbox pods dynamically in your **Linode LKE cluster** and routes sub-resources through the LoadBalancer Sandbox Router (`172.105.45.146:8080`) using `nip.io` wildcard DNS.

### 1. Ensure Local Kubeconfig is Active
Make sure your terminal is authenticated to your Linode K8s cluster:
```bash
kubectl get nodes
```

### 2. Run Postgres and LLM Proxy Locally
Follow Steps 1, 2, and 3 from **Scenario A** to start Postgres and the LLM Proxy locally on your machine.

### 3. Start the Primary Backend Locally
Set the `GATEWAY_URL` to point to the remote K8s Sandbox Router LoadBalancer, then start the backend. It will connect to your Linode cluster to provision sandboxes:
```bash
export PORT="8000"
export DATABASE_URL="postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable"
export JWT_SECRET="super-secret-key-for-jwt-signing"
export GATEWAY_URL="http://172.105.45.146:8080"
export WARM_POOL_NAME="react-agent-warm-pool"
export NAMESPACE="default"

go run ./cmd/primary-backend
```

### 4. Start the Next.js Frontend
Point the frontend router domain to the LoadBalancer's wildcard `nip.io` address:
```bash
cd frontend

export NEXT_PUBLIC_API_URL="http://localhost:8000"
export NEXT_PUBLIC_ROUTER_DOMAIN="172.105.45.146.nip.io:8080"

npm run dev -- -p 3001
```

### 5. Verify the Flow
1. Navigate to **`http://localhost:3001`** in your browser.
2. Sign up and click **+ New Project**.
3. The local Primary Backend will create a `SandboxClaim` in your Linode cluster. The cluster's `agent-sandbox` controller will adopt a pod and return the adopted sandbox ID (e.g. `react-agent-warm-pool-xxxxx`).
4. The frontend will open a WebSocket connection to:
   `ws://react-agent-warm-pool-xxxxx.5000.172.105.45.146.nip.io:8080/api/v1/ws`
5. Send a prompt in the chat and watch the files stream into the editor in real-time, backed up to your Cloudflare R2 bucket!

---

## Scenario C: Full Kubernetes Production Deploy

To run all components (including primary backend and database) inside your Kubernetes cluster:

### 1. Push Updated Docker Images
```bash
# Push built images to Docker Hub
docker push mmjsmohit/sandbox-router:latest
docker push mmjsmohit/react-agent-runner:latest
docker push mmjsmohit/llm-proxy:latest
```

### 2. Configure Cluster secrets
```bash
kubectl create secret generic amiable-secrets \
  --from-literal=llm-api-key="<YOUR_GEMINI_API_KEY>" \
  --from-literal=r2-bucket="amiable" \
  --from-literal=r2-region="auto" \
  --from-literal=r2-endpoint="https://21b709ad46ee3ace23ab68a6766ecf79.r2.cloudflarestorage.com" \
  --from-literal=r2-access-key="459a0b294e50668071f2dc80c2dacf54" \
  --from-literal=r2-secret-key="2b5884308e551a122e7e451532d53f5cf69551d1675d63df96abdf5c523500af" \
  --dry-run=client -o yaml | kubectl apply -f -
```

### 3. Deploy LLM Proxy and Apply Templates
```bash
# Deploy LLM Proxy deployment and service
kubectl apply -f deployments/k8s/llm-proxy.yaml

# Apply the updated Sandbox Template
kubectl apply -f deployments/k8s/sandbox-template.yaml

# Apply updated Sandbox Router
kubectl apply -f deployments/k8s/sandbox-router.yaml
```

### 4. Restart Deployments to Force Image Pulls
```bash
# Force router and warm pool pods to cycle and pull latest images
kubectl rollout restart deployment/sandbox-router-deployment
kubectl delete pods -l agents.x-k8s.io/warm-pool-sandbox
```
