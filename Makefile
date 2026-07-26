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
# Image tag applied to every public GHCR build. Publication automation uses
# sha-<full commit>. Checked-in Kubernetes images are replacement anchors, not
# deployable defaults; cluster deployment requires verified immutable digests.
# No target creates or pushes a mutable latest tag.
GHCR_REGISTRY ?= ghcr.io
GHCR_OWNER ?= mmjsmohit
IMAGE_TAG ?= v0.1.0
IMAGE_PLATFORM ?= linux/amd64
OCI_SOURCE ?= https://github.com/mmjsmohit/amiable
OCI_REVISION ?= $(shell git rev-parse HEAD)
OCI_VERSION ?= $(IMAGE_TAG)
OCI_CREATED ?= $(shell git show -s --format=%cI HEAD)
OCI_LABELS = \
	--label org.opencontainers.image.source=$(OCI_SOURCE) \
	--label org.opencontainers.image.revision=$(OCI_REVISION) \
	--label org.opencontainers.image.version=$(OCI_VERSION) \
	--label org.opencontainers.image.created=$(OCI_CREATED)

docker-build-be-secondary:
	docker buildx build --no-cache --load --platform $(IMAGE_PLATFORM) \
		$(OCI_LABELS) \
		-t $(GHCR_REGISTRY)/$(GHCR_OWNER)/react-agent-runner:$(IMAGE_TAG) \
		-f deployments/docker/secondary-backend/Dockerfile .

docker-build-router:
	docker buildx build --no-cache --load --platform $(IMAGE_PLATFORM) \
		$(OCI_LABELS) \
		-t $(GHCR_REGISTRY)/$(GHCR_OWNER)/sandbox-router:$(IMAGE_TAG) \
		-f deployments/docker/sandbox-router/Dockerfile .

docker-build-llm-proxy:
	docker buildx build --no-cache --load --platform $(IMAGE_PLATFORM) \
		$(OCI_LABELS) \
		-t $(GHCR_REGISTRY)/$(GHCR_OWNER)/llm-proxy:$(IMAGE_TAG) \
		-f deployments/docker/llm-proxy/Dockerfile .

docker-build-all: docker-build-be-secondary docker-build-router docker-build-llm-proxy

KUSTOMIZE ?= kubectl kustomize
IMAGE_INSPECT ?= docker buildx imagetools inspect

# Required by cluster-render/cluster-deploy after public SHA images are seeded.
# Each value must be the named public GHCR package at an immutable sha256 digest.
LLM_PROXY_IMAGE ?=
SANDBOX_ROUTER_IMAGE ?=
REACT_AGENT_RUNNER_IMAGE ?=
CLUSTER_RENDER_OUTPUT ?=
export LLM_PROXY_IMAGE SANDBOX_ROUTER_IMAGE REACT_AGENT_RUNNER_IMAGE CLUSTER_RENDER_OUTPUT

help:
	@printf '%s\n' \
	  'Build targets:' \
	  '  docker-build-all       Build all three GHCR images for linux/amd64.' \
	  'Kubernetes targets:' \
	  '  kustomize-render-base  Render anchors for inspection only; do not apply directly.' \
	  '  kustomize-validate     Validate base, production, and immutable-image rendering.' \
	  '  cluster-render         Validate public digests and render the nip.io base.' \
	  '  cluster-deploy         Validate public digests, render, then apply the nip.io base.' \
	  '  cluster-bootstrap      Install dependencies/secrets, deploy, and print cluster info.' \
	  '' \
	  'cluster-render/deploy/bootstrap require:' \
	  '  LLM_PROXY_IMAGE=ghcr.io/mmjsmohit/llm-proxy@sha256:<64 lowercase hex>' \
	  '  SANDBOX_ROUTER_IMAGE=ghcr.io/mmjsmohit/sandbox-router@sha256:<64 lowercase hex>' \
	  '  REACT_AGENT_RUNNER_IMAGE=ghcr.io/mmjsmohit/react-agent-runner@sha256:<64 lowercase hex>'

kustomize-render-base:
	@$(KUSTOMIZE) deployments/k8s

kustomize-render-production:
	@$(KUSTOMIZE) deployments/k8s/production

# Render both trees and verify the standard and custom SandboxTemplate image
# anchors can be rewritten to immutable public GHCR digests.
# Production domain/ACME placeholders are allowlist-rendered at deployment.
kustomize-validate:
	@set -eu; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	$(KUSTOMIZE) deployments/k8s > "$$tmp/base.yaml"; \
	$(KUSTOMIZE) deployments/k8s/base > "$$tmp/base-direct.yaml"; \
	cmp -s "$$tmp/base.yaml" "$$tmp/base-direct.yaml"; \
	$(KUSTOMIZE) deployments/k8s/production > "$$tmp/production.yaml"; \
	grep -q 'type: LoadBalancer' "$$tmp/base.yaml"; \
	! grep -q 'name: ROUTER_DOMAIN' "$$tmp/base.yaml"; \
	grep -q 'image: mmjsmohit/llm-proxy:seed-required' "$$tmp/base.yaml"; \
	grep -q 'image: mmjsmohit/sandbox-router:seed-required' "$$tmp/base.yaml"; \
	grep -q 'image: mmjsmohit/react-agent-runner:seed-required' "$$tmp/base.yaml"; \
	grep -q 'type: ClusterIP' "$$tmp/production.yaml"; \
	grep -q 'name: ROUTER_DOMAIN' "$$tmp/production.yaml"; \
	! grep -Eq 'imagePullSecrets:|:latest(["[:space:]]|$$)' "$$tmp/base.yaml" "$$tmp/production.yaml"; \
	cp -R deployments/k8s "$$tmp/transform"; \
	printf '%s\n' \
	  'images:' \
	  '  - name: mmjsmohit/llm-proxy' \
	  '    newName: ghcr.io/mmjsmohit/llm-proxy' \
	  '    digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' \
	  '  - name: mmjsmohit/sandbox-router' \
	  '    newName: ghcr.io/mmjsmohit/sandbox-router' \
	  '    digest: sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' \
	  '  - name: mmjsmohit/react-agent-runner' \
	  '    newName: ghcr.io/mmjsmohit/react-agent-runner' \
	  '    digest: sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc' \
	  >> "$$tmp/transform/production/kustomization.yaml"; \
	$(KUSTOMIZE) "$$tmp/transform/production" > "$$tmp/transformed.yaml"; \
	grep -q 'ghcr.io/mmjsmohit/llm-proxy@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' "$$tmp/transformed.yaml"; \
	grep -q 'ghcr.io/mmjsmohit/sandbox-router@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' "$$tmp/transformed.yaml"; \
	grep -q 'ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc' "$$tmp/transformed.yaml"; \
	! grep -q 'seed-required' "$$tmp/transformed.yaml"; \
	printf '%s\n' '#!/bin/sh' 'printf "%s\n" "$$1" >> "$$MOCK_INSPECT_LOG"' > "$$tmp/mock-inspect"; \
	chmod +x "$$tmp/mock-inspect"; \
	if $(MAKE) --no-print-directory cluster-render \
	    IMAGE_INSPECT="$$tmp/mock-inspect" CLUSTER_RENDER_OUTPUT="$$tmp/missing.yaml" \
	    >"$$tmp/missing.log" 2>&1; then \
		printf 'ERROR: cluster-render accepted missing image inputs.\n' >&2; exit 1; \
	fi; \
	grep -q 'LLM_PROXY_IMAGE is required' "$$tmp/missing.log"; \
	MOCK_INSPECT_LOG="$$tmp/inspect.log" $(MAKE) --no-print-directory cluster-render \
	  IMAGE_INSPECT="$$tmp/mock-inspect" CLUSTER_RENDER_OUTPUT="$$tmp/cluster.yaml" \
	  LLM_PROXY_IMAGE=ghcr.io/mmjsmohit/llm-proxy@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
	  SANDBOX_ROUTER_IMAGE=ghcr.io/mmjsmohit/sandbox-router@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb \
	  REACT_AGENT_RUNNER_IMAGE=ghcr.io/mmjsmohit/react-agent-runner@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc; \
	test "$$(wc -l < "$$tmp/inspect.log")" -eq 3; \
	test "$$(grep -c '^ *image: ghcr.io/mmjsmohit/.*@sha256:' "$$tmp/cluster.yaml")" -eq 3; \
	! grep -q 'seed-required' "$$tmp/cluster.yaml"

# ---------------------------------------------------------------------------
# Cluster bootstrap (IP agnostic — nothing here is pinned to a specific
# cluster, kubeconfig path or LoadBalancer IP). Set KUBECONFIG in your shell
# to select the target cluster; kubectl picks it up automatically.
#
# The deployment namespace is "default", hardcoded on purpose: every manifest
# in deployments/k8s/base sets `namespace: default`, and sandbox-template.yaml
# resolves the proxy via llm-proxy-svc.default.svc.cluster.local. A namespace
# override would only move the Secret and leave the workloads behind, so there
# is no knob for it.
# ---------------------------------------------------------------------------

# Keep AGENT_SANDBOX_VERSION in sync with sigs.k8s.io/agent-sandbox in go.mod.
AGENT_SANDBOX_VERSION ?= v0.5.0
AGENT_SANDBOX_RELEASE_URL = https://github.com/kubernetes-sigs/agent-sandbox/releases/download/$(AGENT_SANDBOX_VERSION)
# Namespace created by the upstream agent-sandbox manifest.
AGENT_SANDBOX_NAMESPACE = agent-sandbox-system
# Must match deployments/k8s/base/sandbox-router.yaml (Service name and port).
ROUTER_SVC = sandbox-router-svc
ROUTER_PORT = 8080

# Environment variables read by cluster-secrets. Each name maps to a Secret key
# by lowercasing and turning "_" into "-" (LLM_API_KEY -> llm-api-key), so this
# list is the single source of truth for both the guard and the manifest.
SECRET_ENV = LLM_API_KEY R2_BUCKET R2_REGION R2_ENDPOINT R2_ACCESS_KEY R2_SECRET_KEY SANDBOX_BIND_SECRET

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

# Validate exact package names/digests, prove each reference resolves with a
# clean anonymous Docker config, then render replacements into a temporary
# Kustomize tree. Checked-in seed-required anchors are never applied.
cluster-render:
	@set -eu; \
	tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	check_ref() { \
		label=$$1; ref=$$2; expected=$$3; \
		if [ -z "$$ref" ]; then \
			printf 'ERROR: %s is required; see `make help`.\n' "$$label" >&2; exit 1; \
		fi; \
		case "$$ref" in "$$expected"@sha256:*) ;; \
			*) printf 'ERROR: %s must be %s@sha256:<64 lowercase hex>.\n' "$$label" "$$expected" >&2; exit 1 ;; \
		esac; \
		digest=$${ref#"$$expected"@sha256:}; \
		if [ $${#digest} -ne 64 ]; then \
			printf 'ERROR: %s digest must contain exactly 64 hex characters.\n' "$$label" >&2; exit 1; \
		fi; \
		case "$$digest" in *[!0-9a-f]*) \
			printf 'ERROR: %s digest must use lowercase hexadecimal.\n' "$$label" >&2; exit 1 ;; \
		esac; \
		if ! DOCKER_CONFIG="$$tmp/docker-anonymous" $(IMAGE_INSPECT) "$$ref" >/dev/null; then \
			printf 'ERROR: %s does not resolve anonymously; publish it publicly before deployment.\n' "$$label" >&2; exit 1; \
		fi; \
	}; \
	mkdir -p "$$tmp/docker-anonymous"; \
	check_ref LLM_PROXY_IMAGE "$$LLM_PROXY_IMAGE" ghcr.io/mmjsmohit/llm-proxy; \
	check_ref SANDBOX_ROUTER_IMAGE "$$SANDBOX_ROUTER_IMAGE" ghcr.io/mmjsmohit/sandbox-router; \
	check_ref REACT_AGENT_RUNNER_IMAGE "$$REACT_AGENT_RUNNER_IMAGE" ghcr.io/mmjsmohit/react-agent-runner; \
	cp -R deployments/k8s "$$tmp/k8s"; \
	printf '%s\n' \
	  'images:' \
	  '  - name: mmjsmohit/llm-proxy' \
	  "    newName: $${LLM_PROXY_IMAGE%@sha256:*}" \
	  "    digest: sha256:$${LLM_PROXY_IMAGE##*@sha256:}" \
	  '  - name: mmjsmohit/sandbox-router' \
	  "    newName: $${SANDBOX_ROUTER_IMAGE%@sha256:*}" \
	  "    digest: sha256:$${SANDBOX_ROUTER_IMAGE##*@sha256:}" \
	  '  - name: mmjsmohit/react-agent-runner' \
	  "    newName: $${REACT_AGENT_RUNNER_IMAGE%@sha256:*}" \
	  "    digest: sha256:$${REACT_AGENT_RUNNER_IMAGE##*@sha256:}" \
	  >> "$$tmp/k8s/kustomization.yaml"; \
	$(KUSTOMIZE) "$$tmp/k8s" > "$$tmp/rendered.yaml"; \
	if grep -q 'seed-required' "$$tmp/rendered.yaml"; then \
		printf 'ERROR: image replacement anchors remain in cluster render.\n' >&2; exit 1; \
	fi; \
	if [ -n "$$CLUSTER_RENDER_OUTPUT" ]; then \
		cp "$$tmp/rendered.yaml" "$$CLUSTER_RENDER_OUTPUT"; \
	else \
		cat "$$tmp/rendered.yaml"; \
	fi

cluster-deploy:
	@set -eu; tmp=$$(mktemp); trap 'rm -f "$$tmp"' EXIT; \
	$(MAKE) --no-print-directory cluster-render CLUSTER_RENDER_OUTPUT="$$tmp"; \
	kubectl apply -f "$$tmp"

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

# Render and verify images before any cluster or Secret mutation, then execute
# bootstrap stages sequentially with the already validated manifest.
cluster-bootstrap:
	@set -eu; tmp=$$(mktemp); trap 'rm -f "$$tmp"' EXIT; \
	$(MAKE) --no-print-directory cluster-render CLUSTER_RENDER_OUTPUT="$$tmp"; \
	$(MAKE) --no-print-directory cluster-install-agent-sandbox; \
	$(MAKE) --no-print-directory cluster-secrets; \
	kubectl apply -f "$$tmp"; \
	$(MAKE) --no-print-directory cluster-info

.PHONY: help docker-build-be-secondary docker-build-router docker-build-llm-proxy docker-build-all
.PHONY: kustomize-render-base kustomize-render-production kustomize-validate
.PHONY: cluster-install-agent-sandbox cluster-secrets cluster-render cluster-deploy cluster-info cluster-bootstrap
