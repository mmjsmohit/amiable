# Stage 1: Build the Go primary backend
FROM golang:1.26-bookworm AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 GOOS=linux go build -o primary-backend ./cmd/primary-backend

# Stage 2: Runtime. Needs a shell so we can decode the base64 kubeconfig.
FROM debian:bookworm-slim AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && adduser --disabled-password --gecos "" amiable
WORKDIR /
COPY --from=builder /app/primary-backend /primary-backend
COPY --from=builder /app/internal/database/migrations /migrations
COPY deployments/docker/primary-backend/entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh

# The primary backend uses controller-runtime's ctrlconfig.GetConfig() which
# checks KUBECONFIG → ~/.kube/config → in-cluster config. Railway has none, so
# the entrypoint decodes LKE_KUBECONFIG_B64 (same secret the GitHub Actions
# deploy workflow uses) to a temp file and points KUBECONFIG at it.

USER amiable
EXPOSE 8000
ENTRYPOINT ["/entrypoint.sh"]
