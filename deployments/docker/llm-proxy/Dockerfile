# Stage 1: Build the Go LLM Proxy
FROM golang:1.26-bookworm AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o llm-proxy ./cmd/llm-proxy

# Stage 2: Create final image
FROM alpine:latest
RUN apk --no-cache add ca-certificates
WORKDIR /root/
COPY --from=builder /app/llm-proxy .
EXPOSE 8090
ENTRYPOINT ["./llm-proxy"]
