# Builds every service binary into bin/. The former target cross-compiled the
# root hello-world main.go, which has been removed — the real entrypoints all
# live under cmd/.
build:
	go build -o bin/primary-backend   ./cmd/primary-backend
	go build -o bin/secondary-backend ./cmd/secondary-backend
	go build -o bin/sandbox-router    ./cmd/sandbox-router
	go build -o bin/llm-proxy         ./cmd/llm-proxy
test:
	go test ./...
lint:
	golangci-lint run
generate:
	sqlc generate
migrate:
	migrate -database "$(DATABASE_URL)" -path internal/database/migrations up
# Image tag applied to every service image. This MUST match the tags pinned in
# deployments/k8s/*.yaml — the manifests no longer reference :latest, because a
# mutable tag makes a rollout unreproducible (nodes can end up running different
# builds) and defeats rollback. Bump this and the manifests together:
#   make docker-build-all IMAGE_TAG=v0.2.0
# Each target also tags :latest so `docker push ...:latest` keeps working for
# anyone following the older walkthrough.
IMAGE_TAG ?= v0.1.0

docker-build-be-secondary:
	docker build --no-cache --platform linux/amd64 \
		-t mmjsmohit/react-agent-runner:$(IMAGE_TAG) \
		-t mmjsmohit/react-agent-runner:latest \
		-f deployments/docker/secondary-backend/Dockerfile .

docker-build-router:
	docker build --no-cache --platform linux/amd64 \
		-t mmjsmohit/sandbox-router:$(IMAGE_TAG) \
		-t mmjsmohit/sandbox-router:latest \
		-f deployments/docker/sandbox-router/Dockerfile .

docker-build-llm-proxy:
	docker build --no-cache --platform linux/amd64 \
		-t mmjsmohit/llm-proxy:$(IMAGE_TAG) \
		-t mmjsmohit/llm-proxy:latest \
		-f deployments/docker/llm-proxy/Dockerfile .

docker-build-all: docker-build-be-secondary docker-build-router docker-build-llm-proxy

# ---------------------------------------------------------------------------
# Cluster bootstrap (IP agnostic — nothing here is pinned to a specific
# cluster, kubeconfig path or LoadBalancer IP). Set KUBECONFIG in your shell
# to select the target cluster; kubectl picks it up automatically.
#
# The deployment namespace is "default", hardcoded on purpose: every manifest
# in deployments/k8s/ sets `namespace: default`, and sandbox-template.yaml
# resolves the proxy via llm-proxy-svc.default.svc.cluster.local. A namespace
# override would only move the Secret and leave the workloads behind, so there
# is no knob for it.
# ---------------------------------------------------------------------------

# Keep AGENT_SANDBOX_VERSION in sync with sigs.k8s.io/agent-sandbox in go.mod.
AGENT_SANDBOX_VERSION ?= v0.5.0
AGENT_SANDBOX_RELEASE_URL = https://github.com/kubernetes-sigs/agent-sandbox/releases/download/$(AGENT_SANDBOX_VERSION)
# Namespace created by the upstream agent-sandbox manifest.
AGENT_SANDBOX_NAMESPACE = agent-sandbox-system
# Must match deployments/k8s/sandbox-router.yaml (Service name and port).
ROUTER_SVC = sandbox-router-svc
ROUTER_PORT = 8080

# Environment variables read by cluster-secrets. Each name maps to a Secret key
# by lowercasing and turning "_" into "-" (LLM_API_KEY -> llm-api-key), so this
# list is the single source of truth for both the guard and the manifest.
SECRET_ENV = LLM_API_KEY R2_BUCKET R2_REGION R2_ENDPOINT R2_ACCESS_KEY R2_SECRET_KEY

# python-sandbox-template.yaml is deliberately excluded: it still contains
# unresolved ${SANDBOX_NAMESPACE} / ${SANDBOX_TEMPLATE_NAME} placeholders and
# would be rejected by the API server as-is.
K8S_MANIFESTS = \
	deployments/k8s/llm-proxy.yaml \
	deployments/k8s/sandbox-template.yaml \
	deployments/k8s/sandbox-warm-pool.yaml \
	deployments/k8s/sandbox-router.yaml

cluster-install-agent-sandbox:
	kubectl apply --server-side -f $(AGENT_SANDBOX_RELEASE_URL)/manifest.yaml
	kubectl apply --server-side -f $(AGENT_SANDBOX_RELEASE_URL)/extensions.yaml
	kubectl wait --for=condition=Available --timeout=300s -n $(AGENT_SANDBOX_NAMESPACE) deployment --all

# Builds the amiable-secrets manifest on stdin and pipes it to
# `kubectl apply -f -`, so credential values never appear in any process's
# argv (they would be visible to `ps` / audit tooling with --from-literal).
# Idempotent: re-running rotates the values in place.
cluster-secrets:
	@missing=""; \
	for v in $(SECRET_ENV); do \
		[ -n "$$(printenv $$v)" ] || missing="$$missing $$v"; \
	done; \
	if [ -n "$$missing" ]; then \
		printf '%s\n' \
			"ERROR: required environment variable(s) not set:$$missing" \
			"cluster-secrets needs all of: $(SECRET_ENV)" \
			"Export them (never commit them) and re-run 'make cluster-secrets'." >&2; \
		exit 1; \
	fi
	@{ \
		printf '%s\n' \
			"apiVersion: v1" \
			"kind: Secret" \
			"metadata:" \
			"  name: amiable-secrets" \
			"  namespace: default" \
			"type: Opaque" \
			"data:"; \
		for v in $(SECRET_ENV); do \
			val=$$(printenv $$v); \
			printf '  %s: %s\n' \
				"$$(printf '%s' "$$v" | tr 'A-Z_' 'a-z-')" \
				"$$(printf '%s' "$$val" | base64 | tr -d '\n')"; \
		done; \
	} | kubectl apply -f -

cluster-deploy:
	kubectl apply $(foreach m,$(K8S_MANIFESTS),-f $(m))

# Only .ingress[0].ip is read: nip.io encodes an IPv4 address, so a
# hostname-only LoadBalancer (.ingress[0].hostname, as some clouds return)
# is not usable for NEXT_PUBLIC_ROUTER_DOMAIN. Linode LKE returns an IP.
# kubectl's stderr is left alone (not captured) so warnings such as a
# client/server version skew cannot end up inside the IP.
cluster-info:
	@ip=$$(kubectl get svc $(ROUTER_SVC) --namespace default \
		-o jsonpath='{.status.loadBalancer.ingress[0].ip}') || { \
		echo "Check KUBECONFIG / current context, and that 'make cluster-deploy' has run." >&2; \
		exit 1; \
	}; \
	if [ -z "$$ip" ]; then \
		printf '%s\n' \
			"The $(ROUTER_SVC) LoadBalancer has no external IP yet." \
			"Wait for the cloud load balancer, then re-run 'make cluster-info'." \
			"Watch it: kubectl get svc $(ROUTER_SVC) --namespace default -w" >&2; \
		exit 1; \
	fi; \
	printf 'Sandbox Router LoadBalancer IP: %s\n\nexport GATEWAY_URL="http://%s:%s"\nexport NEXT_PUBLIC_ROUTER_DOMAIN="%s.nip.io:%s"\n' \
		"$$ip" "$$ip" "$(ROUTER_PORT)" "$$ip" "$(ROUTER_PORT)"

cluster-bootstrap: cluster-install-agent-sandbox cluster-secrets cluster-deploy cluster-info

.PHONY: docker-build-be-secondary docker-build-router docker-build-llm-proxy docker-build-all
.PHONY: cluster-install-agent-sandbox cluster-secrets cluster-deploy cluster-info cluster-bootstrap
