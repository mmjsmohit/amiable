# Stage 1: Build the Go Secondary Backend (Agent Loop)
FROM golang:1.26-bookworm AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
# Copy source code and compile the static binary
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o secondary-backend ./cmd/secondary-backend


# Stage 2: Create the React Agent Runner Image
FROM node:20-bookworm-slim
WORKDIR /workspace

# Install essential tools (git for VCS, curl for diagnostics)
RUN apt-get update && apt-get install -y \
    git \
    curl \
    && rm -rf /var/lib/apt/lists/*

# Copy the compiled Go secondary backend from the builder stage
COPY --from=builder /app/secondary-backend /usr/local/bin/secondary-backend
RUN chmod +x /usr/local/bin/secondary-backend
# Expose ports:
# 5000: Go secondary backend API
# 3000: React dev preview (Vite/CRA)
EXPOSE 5000 3000

# Start the Go secondary backend as the entrypoint
ENTRYPOINT ["/usr/local/bin/secondary-backend"]
