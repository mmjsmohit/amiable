# Stage 1: Build the Go Sandbox Router
FROM golang:1.26-bookworm AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 GOOS=linux go build -o sandbox-router ./cmd/sandbox-router

# Stage 2: Create the final minimal router image
# Using distroless/base (not static) to get glibc + /etc/nsswitch.conf,
# which is required for Go's DNS resolver to properly resolve Kubernetes
# headless Service A records inside the cluster.
FROM gcr.io/distroless/base-debian12:nonroot
WORKDIR /
COPY --from=builder /app/sandbox-router /sandbox-router
EXPOSE 8080
ENTRYPOINT ["/sandbox-router"]
