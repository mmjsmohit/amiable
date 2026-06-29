# Stage 1: Build the Go Sandbox Router
FROM golang:1.26-bookworm AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o sandbox-router ./cmd/sandbox-router

# Stage 2: Create the final minimal router image
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /
COPY --from=builder /app/sandbox-router /sandbox-router
EXPOSE 8080
ENTRYPOINT ["/sandbox-router"]
