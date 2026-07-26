# Amiable — Lovable Clone: Detailed Go Implementation Plan

> **Last Updated**: 2026-06-29
> **Module**: `github.com/mmjsmohit/amiable`
> **Go Version**: 1.26.2
> **Cluster**: Linode LKE (4× 2GB nodes, `ap-west` region)
> **Sandbox Controller**: `sigs.k8s.io/agent-sandbox v0.5.0` (`v1beta1` APIs)

This document is the **single source of truth** for building the Amiable platform — an AI-powered React app builder (Lovable clone) written entirely in Go. It is retrofitted to leverage the `agent-sandbox` Kubernetes controller's native capabilities, eliminating the need for a custom Orchestrator service and Redis allocation queues.

---

## Table of Contents

1. [Architecture Overview](#1-architecture-overview)
2. [Current Status & Inventory](#2-current-status--inventory)
3. [Step 1: Wire the Database Layer into the Primary Backend](#step-1-wire-the-database-layer-into-the-primary-backend)
4. [Step 2: Authentication System (JWT)](#step-2-authentication-system-jwt)
5. [Step 3: HTTP Router, Middleware, & Project CRUD](#step-3-http-router-middleware--project-crud)
6. [Step 4: Expand the Secondary Backend — Agent Loop & Tools](#step-4-expand-the-secondary-backend--agent-loop--tools)
7. [Step 5: LLM Integration](#step-5-llm-integration)
8. [Step 6: Real-Time Diff Streaming (WebSockets)](#step-6-real-time-diff-streaming-websockets)
9. [Step 7: State Preservation & Graceful Teardown (S3 + SQLite)](#step-7-state-preservation--graceful-teardown-s3--sqlite)
10. [Step 8: Frontend Integration (Next.js)](#step-8-frontend-integration-nextjs)
11. [Step 9: Production Hardening & Observability](#step-9-production-hardening--observability)
12. [Milestone Timeline](#milestone-timeline)
13. [Open Questions](#open-questions)

---

## 1. Architecture Overview

```mermaid
graph TB
    subgraph "Frontend (Browser)"
        FE["Next.js App"]
    end

    subgraph "Control Plane"
        PB["Primary Backend<br/>(Go, :8000)"]
        PG[(PostgreSQL<br/>Users / Projects / Conversations)]
    end

    subgraph "Data Plane (Linode LKE)"
        SR["Sandbox Router<br/>(Go, LoadBalancer :8080)<br/>IP via make cluster-info"]

        subgraph "Sandbox Pod (from Warm Pool)"
            SB["Secondary Backend<br/>(Go Agent Loop, :5000)"]
            WS["WebSocket Server<br/>(:5000/api/v1/ws)"]
            DEV["Vite Dev Server<br/>(:3000)"]
            SQLITE[("SQLite<br/>/workspace/.amiable/conversations.db")]
            PV[("/workspace PVC<br/>10Gi Linode Block Storage")]
        end
    end

    subgraph "External Services"
        S3[("S3 / R2<br/>Project Tarballs")]
        LLM["LLM API<br/>(Gemini / Anthropic / OpenAI)"]
    end

    FE -->|"Auth, Project CRUD<br/>POST /api/v1/signup, /projects"| PB
    PB -->|"sqlc queries"| PG
    PB -->|"sandbox.NewClient → SandboxClaim"| SR

    FE -->|"Agent API + Preview<br/>Headers: X-Sandbox-ID, X-Sandbox-Port"| SR
    SR -->|"Reverse Proxy → Pod DNS<br/>&lt;sandbox-id&gt;.default.svc.cluster.local"| SB
    SR -->|"X-Sandbox-Port=3000"| DEV

    SB -->|"ReadFile/WriteFile/RunCommand"| PV
    SB -->|"LLM Chat Completions"| LLM
    SB -->|"Conversation History"| SQLITE
    WS -->|"Real-time file diffs"| FE
    PV -.->|"Teardown: tar.gz upload"| S3
    S3 -.->|"Rehydrate: download + extract"| PV
```

### Key Design Decisions (vs. Original Plan)

| Original Plan | Retrofitted Design | Why |
|---|---|---|
| Custom Orchestrator service (`cmd/orchestrator/`) consuming Redis queues | **Eliminated.** Primary Backend calls `sandbox.NewClient()` directly. | The `agent-sandbox` Go SDK + `SandboxClaim` + `SandboxWarmPool` controller handle queueing, adoption, and lifecycle natively in < 1 second. |
| Redis Request/Response queues (`LPUSH`/`BRPOP`) for allocation | **Eliminated.** No Redis needed at all. | Sandbox claiming is synchronous via the Go SDK. No async queue-based allocation required. |
| Redis Hash mapping `projectId → podEndpoint` | **Eliminated.** Sandbox Router uses K8s DNS: `<sandbox-id>.default.svc.cluster.local:<port>`. | Naming is deterministic. The `SandboxClaim` status contains the adopted `sandbox-id`. |
| Separate Gateway service (`cmd/gateway/`) for auth + header injection | **Merged into Primary Backend.** Primary Backend returns `sandbox_id` + `gateway_url` to the frontend, which sets headers directly. | Simpler. Auth is enforced at the Primary Backend level before returning connection info. |
| LLM Proxy service (`cmd/llm-proxy/`) | **Deferred to Step 9.** Start with direct LLM API calls from the Secondary Backend. Add the proxy later for multi-tenant rate limiting and key rotation. | Reduces initial complexity. Single-user prototype doesn't need centralized key management yet. |

---

## 2. Current Status & Inventory

### ✅ Implemented & Deployed on Linode LKE

| Component | Location | Status |
|---|---|---|
| **Primary Backend** | [`cmd/primary-backend/main.go`](file:///Users/mohittiwari/Dev/amiable/cmd/primary-backend/main.go) | Working. Claims sandboxes, heartbeat monitor, suspend/resume. **In-memory sessions only** — no DB, no auth, no project CRUD. |
| **Sandbox Router** | [`cmd/sandbox-router/main.go`](file:///Users/mohittiwari/Dev/amiable/cmd/sandbox-router/main.go) | Fully functional. Deployed as a LoadBalancer Service (`sandbox-router-svc`) on port `8080`; its external IP is discovered via `make cluster-info` (never hardcoded). Routes via `X-Sandbox-ID` and `X-Sandbox-Port` headers. |
| **Secondary Backend** | [`cmd/secondary-backend/main.go`](file:///Users/mohittiwari/Dev/amiable/cmd/secondary-backend/main.go) | Minimal stub. Only has `/healthz` returning `"OK"`. No agent logic. |
| **Database Schema** | [`internal/database/migrations/`](file:///Users/mohittiwari/Dev/amiable/internal/database/migrations) | 3 migration files (users, projects, conversation_history) — complete. |
| **sqlc Queries** | [`internal/database/queries/`](file:///Users/mohittiwari/Dev/amiable/internal/database/queries) | 3 query files with 10 total queries — complete. |
| **sqlc Generated Code** | [`internal/database/sqlc/`](file:///Users/mohittiwari/Dev/amiable/internal/database/sqlc) | 7 generated files (models, querier interface, query implementations, copyfrom) — complete. |
| **sqlc Config** | [`sqlc.yaml`](file:///Users/mohittiwari/Dev/amiable/sqlc.yaml) | Configured for PostgreSQL + pgx/v5 — complete. |
| **K8s Manifests** | [`deployments/k8s/`](file:///Users/mohittiwari/Dev/amiable/deployments/k8s) | SandboxTemplate, SandboxWarmPool, Router Deployment/Service — all deployed. |
| **Dockerfiles** | [`deployments/docker/`](file:///Users/mohittiwari/Dev/amiable/deployments/docker) | Multi-stage builds for both sandbox-router and secondary-backend — complete. |

### ⚠️ Broken / Needs Fixing

| File | Problem |
|---|---|
| [`internal/http/handlers.go`](file:///Users/mohittiwari/Dev/amiable/internal/http/handlers.go) | Imports `goose/v3/database` and `ydb-go-sdk/v3/config` — **wrong packages**. Will not compile. Needs to be rewritten to use `sqlcgen` and a proper config struct. |
| [`internal/http/router.go`](file:///Users/mohittiwari/Dev/amiable/internal/http/router.go) | Declares 5 routes but references handler methods (`h.SignUp`, `h.SignIn`, etc.) that don't exist. Also has a naming bug: `GET /projects/{projectId}` routes to `h.CreateProject`. |
| [`internal/config/config.go`](file:///Users/mohittiwari/Dev/amiable/internal/config/config.go) | File exists but is **0 bytes**. |
| [`Makefile`](file:///Users/mohittiwari/Dev/amiable/Makefile) | The `migrate` target has no command body. |

### ❌ Not Started (Empty Directories)

| Package | Purpose |
|---|---|
| `internal/agent/` | LLM agent loop, tool definitions, tool execution |
| `internal/auth/` | JWT token generation, validation, middleware |
| `internal/diff/` | Unified diff computation for file changes |
| `internal/k8s/` | K8s client helpers (if needed beyond what's in `cmd/primary-backend/`) |
| `internal/llm/` | LLM provider abstraction (Gemini, Anthropic, OpenAI) |
| `internal/middleware/` | HTTP middleware (logging, CORS, panic recovery, auth) |
| `internal/s3/` | S3/R2 client for workspace tarball upload/download |
| `internal/ws/` | WebSocket server for real-time file diff streaming |
| `internal/redis/` | **Can be deleted** — Redis is no longer part of the architecture. |
| `cmd/orchestrator/` | **Can be deleted** — replaced by `agent-sandbox` controller. |
| `cmd/worker/` | **Can be deleted** — merged into `cmd/secondary-backend/`. |
| `api/openapi/` | OpenAPI spec (optional, low priority). |
| `scripts/` | Dev scripts (DB seed, local setup). |

---

## Step 1: Wire the Database Layer into the Primary Backend

> **Goal**: Connect the already-generated sqlc code to a live PostgreSQL instance, run migrations, and make queries available to the Primary Backend.

### 1.1 Provision a PostgreSQL Instance

You need a running PostgreSQL database accessible from your Primary Backend. Options:

**Option A: Managed Postgres (Recommended for Linode)**
- Use [Linode Managed Database](https://www.linode.com/products/postgresql/) or a free-tier service like [Neon](https://neon.tech) / [Supabase](https://supabase.com).
- Get the connection string in the format: `postgres://user:password@host:5432/amiable?sslmode=require`

**Option B: Local Postgres (for development)**
- Run Postgres in Docker on your Mac:
  ```bash
  docker run -d --name amiable-db \
    -e POSTGRES_USER=amiable \
    -e POSTGRES_PASSWORD=amiable \
    -e POSTGRES_DB=amiable \
    -p 5432:5432 \
    postgres:16-alpine
  ```
- Connection string: `postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable`

### 1.2 Run Database Migrations

The migration files already exist at [`internal/database/migrations/`](file:///Users/mohittiwari/Dev/amiable/internal/database/migrations). You need to apply them to your Postgres instance.

**Sub-step 1.2.1**: Install `golang-migrate` CLI (if not already installed):
```bash
brew install golang-migrate
```

**Sub-step 1.2.2**: Run the migrations:
```bash
migrate -database "postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable" \
        -path internal/database/migrations up
```

**Sub-step 1.2.3**: Update the `Makefile` `migrate` target so it actually does something:
```makefile
migrate:
	migrate -database "$(DATABASE_URL)" -path internal/database/migrations up
```

**Sub-step 1.2.4**: Verify the tables were created:
```bash
psql "postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable" -c "\dt"
```
Expected output: `users`, `projects`, `conversation_history` tables.

### 1.3 Create the Database Connection Package

**Sub-step 1.3.1**: Create [`internal/database/database.go`](file:///Users/mohittiwari/Dev/amiable/internal/database/database.go) — a thin wrapper that initializes the pgx connection pool and provides the sqlc `Queries` instance:

```go
// internal/database/database.go
package database

import (
    "context"
    "fmt"

    "github.com/jackc/pgx/v5/pgxpool"
    "github.com/mmjsmohit/amiable/internal/database/sqlc"
)

// Store embeds the sqlc-generated Queries and holds the connection pool.
// Single-query operations use the embedded Queries directly.
// Multi-statement transactions use the pool to begin a tx, then call WithTx().
type Store struct {
    *sqlcgen.Queries
    pool *pgxpool.Pool
}

// Connect creates a connection pool to PostgreSQL and returns a Store.
func Connect(ctx context.Context, databaseURL string) (*Store, error) {
    config, err := pgxpool.ParseConfig(databaseURL)
    if err != nil {
        return nil, fmt.Errorf("failed to parse database URL: %w", err)
    }

    // Connection pool defaults — tune for production in Step 9.
    config.MaxConns = 10
    config.MinConns = 2

    pool, err := pgxpool.NewWithConfig(ctx, config)
    if err != nil {
        return nil, fmt.Errorf("failed to connect to database: %w", err)
    }

    // Verify connectivity
    if err := pool.Ping(ctx); err != nil {
        pool.Close()
        return nil, fmt.Errorf("failed to ping database: %w", err)
    }

    return &Store{
        Queries: sqlcgen.New(pool),
        pool:    pool,
    }, nil
}

// Close closes the underlying connection pool.
func (s *Store) Close() {
    s.pool.Close()
}

// Pool returns the raw pgxpool for advanced use cases (e.g., transactions).
func (s *Store) Pool() *pgxpool.Pool {
    return s.pool
}
```

**Sub-step 1.3.2**: Add a transaction helper for operations that span multiple queries (e.g., creating a project with its initial conversation entry):

```go
// internal/database/transactions.go
package database

import (
    "context"
    "fmt"

    sqlcgen "github.com/mmjsmohit/amiable/internal/database/sqlc"
)

// CreateProjectWithInitialMessage atomically creates a project and its first
// conversation entry (the user's initial prompt). Both succeed or both fail.
func (s *Store) CreateProjectWithInitialMessage(
    ctx context.Context,
    projectParams sqlcgen.CreateProjectParams,
    msgParams sqlcgen.CreateConversationEntryParams,
) (sqlcgen.Project, error) {
    tx, err := s.pool.Begin(ctx)
    if err != nil {
        return sqlcgen.Project{}, fmt.Errorf("begin transaction: %w", err)
    }
    defer tx.Rollback(ctx)

    qtx := s.Queries.WithTx(tx)

    project, err := qtx.CreateProject(ctx, projectParams)
    if err != nil {
        return sqlcgen.Project{}, fmt.Errorf("create project: %w", err)
    }

    msgParams.ProjectID = project.ID
    if _, err := qtx.CreateConversationEntry(ctx, msgParams); err != nil {
        return sqlcgen.Project{}, fmt.Errorf("create initial message: %w", err)
    }

    if err := tx.Commit(ctx); err != nil {
        return sqlcgen.Project{}, fmt.Errorf("commit transaction: %w", err)
    }
    return project, nil
}
```

### 1.4 Create the Configuration Package

**Sub-step 1.4.1**: Replace the empty [`internal/config/config.go`](file:///Users/mohittiwari/Dev/amiable/internal/config/config.go) with a struct that reads environment variables:

```go
// internal/config/config.go
package config

import (
    "fmt"
    "os"
    "time"
)

type Config struct {
    // Server
    Port string // Primary Backend listen port (default "8000")

    // Database
    DatabaseURL string // postgres://user:pass@host:5432/db?sslmode=...

    // Auth
    JWTSecret       []byte        // HMAC-SHA256 signing key
    JWTExpiry       time.Duration // Token lifetime (default 24h)

    // Sandbox
    GatewayURL   string // Public URL of the Sandbox Router (from `make cluster-info`, e.g. "http://<ROUTER_IP>:8080")
    WarmPoolName string // Name of the SandboxWarmPool CR (e.g. "react-agent-warm-pool")
    Namespace    string // K8s namespace for sandboxes (default "default")

    // S3 / R2
    S3Bucket    string
    S3Region    string
    S3Endpoint  string // For R2 or MinIO compatibility

    // LLM
    LLMProvider string // "gemini" | "anthropic" | "openai"
    LLMAPIKey   string
    LLMModel    string // e.g. "gemini-2.5-pro", "claude-sonnet-4-20250514"
}

func Load() (*Config, error) {
    cfg := &Config{
        Port:         envOrDefault("PORT", "8000"),
        DatabaseURL:  os.Getenv("DATABASE_URL"),
        JWTSecret:    []byte(os.Getenv("JWT_SECRET")),
        JWTExpiry:    24 * time.Hour,
        GatewayURL:   envOrDefault("GATEWAY_URL", "http://sandbox-router-svc.default.svc.cluster.local:8080"),
        WarmPoolName: envOrDefault("WARM_POOL_NAME", "react-agent-warm-pool"),
        Namespace:    envOrDefault("NAMESPACE", "default"),
        S3Bucket:     os.Getenv("S3_BUCKET"),
        S3Region:     envOrDefault("S3_REGION", "us-east-1"),
        S3Endpoint:   os.Getenv("S3_ENDPOINT"),
        LLMProvider:  envOrDefault("LLM_PROVIDER", "gemini"),
        LLMAPIKey:    os.Getenv("LLM_API_KEY"),
        LLMModel:     os.Getenv("LLM_MODEL"),
    }

    if cfg.DatabaseURL == "" {
        return nil, fmt.Errorf("DATABASE_URL environment variable is required")
    }
    if len(cfg.JWTSecret) == 0 {
        return nil, fmt.Errorf("JWT_SECRET environment variable is required")
    }
    return cfg, nil
}

func envOrDefault(key, fallback string) string {
    if v := os.Getenv(key); v != "" {
        return v
    }
    return fallback
}
```

### 1.5 Tasks Checklist

- [ ] Provision a PostgreSQL instance (managed or Docker).
- [ ] Run migrations using `golang-migrate`.
- [ ] Fix the `migrate` Makefile target.
- [ ] Create `internal/database/database.go` (connection pool + `Store` struct).
- [ ] Create `internal/database/transactions.go` (multi-query transaction helpers).
- [ ] Replace `internal/config/config.go` with the environment-based config loader.
- [ ] Verify: `go build ./...` compiles cleanly.
- [ ] Write a smoke test that connects to the database and runs `CreateUser` → `FindUserByUsername`.

---

## Step 2: Authentication System (JWT)

> **Goal**: Implement user signup, signin, and JWT-based authentication so that all downstream endpoints can identify the calling user.

### 2.1 Password Hashing Utilities

**Sub-step 2.1.1**: Create [`internal/auth/password.go`](file:///Users/mohittiwari/Dev/amiable/internal/auth/password.go):

```go
// internal/auth/password.go
package auth

import (
    "fmt"

    "golang.org/x/crypto/bcrypt"
)

const bcryptCost = 12 // ~250ms on modern hardware; balances security vs. latency

// HashPassword generates a bcrypt hash of the plaintext password.
func HashPassword(password string) (string, error) {
    hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
    if err != nil {
        return "", fmt.Errorf("hash password: %w", err)
    }
    return string(hash), nil
}

// CheckPassword compares a plaintext password against a bcrypt hash.
// Returns nil on match, error on mismatch or failure.
func CheckPassword(hashedPassword, plainPassword string) error {
    return bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(plainPassword))
}
```

### 2.2 JWT Token Generation & Validation

**Sub-step 2.2.1**: Create [`internal/auth/jwt.go`](file:///Users/mohittiwari/Dev/amiable/internal/auth/jwt.go):

```go
// internal/auth/jwt.go
package auth

import (
    "fmt"
    "time"

    "github.com/golang-jwt/jwt/v5"
)

// Claims represents the JWT payload. Embeds jwt.RegisteredClaims for standard
// fields (exp, iat, sub) and adds custom fields for user identity.
type Claims struct {
    UserID   string `json:"userId"`
    Username string `json:"username"`
    jwt.RegisteredClaims
}

// GenerateToken creates a signed JWT for the given user.
// The token is signed with HMAC-SHA256 and expires after `expiry` duration.
func GenerateToken(userID, username string, secret []byte, expiry time.Duration) (string, error) {
    now := time.Now()
    claims := &Claims{
        UserID:   userID,
        Username: username,
        RegisteredClaims: jwt.RegisteredClaims{
            ExpiresAt: jwt.NewNumericDate(now.Add(expiry)),
            IssuedAt:  jwt.NewNumericDate(now),
            Subject:   userID,
        },
    }

    token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
    signed, err := token.SignedString(secret)
    if err != nil {
        return "", fmt.Errorf("sign token: %w", err)
    }
    return signed, nil
}

// ValidateToken parses and validates a JWT string. Returns the claims if valid,
// or an error if the token is expired, malformed, or has an invalid signature.
func ValidateToken(tokenString string, secret []byte) (*Claims, error) {
    claims := &Claims{}
    token, err := jwt.ParseWithClaims(tokenString, claims, func(t *jwt.Token) (interface{}, error) {
        if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
            return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
        }
        return secret, nil
    })
    if err != nil {
        return nil, fmt.Errorf("parse token: %w", err)
    }
    if !token.Valid {
        return nil, fmt.Errorf("invalid token")
    }
    return claims, nil
}
```

### 2.3 Auth Context Key

**Sub-step 2.3.1**: Create [`internal/auth/context.go`](file:///Users/mohittiwari/Dev/amiable/internal/auth/context.go):

```go
// internal/auth/context.go
package auth

import (
    "context"
    "fmt"
)

// contextKey is an unexported type to prevent collisions with context keys
// defined in other packages.
type contextKey int

const userIDKey contextKey = iota

// WithUserID returns a new context carrying the authenticated user's ID.
func WithUserID(ctx context.Context, userID string) context.Context {
    return context.WithValue(ctx, userIDKey, userID)
}

// UserIDFromContext extracts the authenticated user's ID from the context.
// Returns an error if the context does not contain a user ID (i.e., the
// request was not authenticated).
func UserIDFromContext(ctx context.Context) (string, error) {
    userID, ok := ctx.Value(userIDKey).(string)
    if !ok || userID == "" {
        return "", fmt.Errorf("no authenticated user in context")
    }
    return userID, nil
}
```

### 2.4 Tasks Checklist

- [ ] Add `golang.org/x/crypto` dependency: `go get golang.org/x/crypto`
- [ ] Create `internal/auth/password.go` (bcrypt hash + compare)
- [ ] Create `internal/auth/jwt.go` (generate + validate JWT with HS256)
- [ ] Create `internal/auth/context.go` (typed context key for user ID)
- [ ] Write unit tests: hash/verify password round-trip, generate/validate token round-trip, expired token rejection, tampered token rejection.

---

## Step 3: HTTP Router, Middleware, & Project CRUD

> **Goal**: Replace the broken stubs in `internal/http/` with a working router, implement middleware, and wire up all the control-plane API endpoints. Uses **only the Go standard library's `net/http`** (Go 1.22+ enhanced `ServeMux`).

### 3.1 Delete Broken Stubs

**Sub-step 3.1.1**: Delete the existing broken files that will not compile:
- Delete [`internal/http/handlers.go`](file:///Users/mohittiwari/Dev/amiable/internal/http/handlers.go) (imports goose/ydb incorrectly)
- Delete [`internal/http/router.go`](file:///Users/mohittiwari/Dev/amiable/internal/http/router.go) (references non-existent handler methods)

### 3.2 Implement Middleware

**Sub-step 3.2.1**: Create [`internal/middleware/middleware.go`](file:///Users/mohittiwari/Dev/amiable/internal/middleware/middleware.go):

```go
// internal/middleware/middleware.go
package middleware

import (
    "log/slog"
    "net/http"
    "strings"
    "time"

    "github.com/mmjsmohit/amiable/internal/auth"
)

// Chain composes middleware in order. The first middleware in the slice
// is the outermost (executes first on request, last on response).
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
    for i := len(mws) - 1; i >= 0; i-- {
        h = mws[i](h)
    }
    return h
}

// Logging logs every request with method, path, status, and duration.
func Logging(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        start := time.Now()
        // Wrap ResponseWriter to capture status code
        wrapped := &statusWriter{ResponseWriter: w, status: http.StatusOK}
        next.ServeHTTP(wrapped, r)
        slog.Info("request",
            "method", r.Method,
            "path", r.URL.Path,
            "status", wrapped.status,
            "duration", time.Since(start).String(),
        )
    })
}

type statusWriter struct {
    http.ResponseWriter
    status int
}

func (w *statusWriter) WriteHeader(code int) {
    w.status = code
    w.ResponseWriter.WriteHeader(code)
}

// CORS adds permissive CORS headers. Tighten AllowOrigin for production.
func CORS(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Access-Control-Allow-Origin", "*")
        w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
        w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Sandbox-ID, X-Sandbox-Port")
        if r.Method == http.MethodOptions {
            w.WriteHeader(http.StatusNoContent)
            return
        }
        next.ServeHTTP(w, r)
    })
}

// Recover catches panics and returns a 500 instead of crashing the server.
func Recover(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        defer func() {
            if err := recover(); err != nil {
                slog.Error("panic recovered", "error", err, "path", r.URL.Path)
                http.Error(w, "Internal Server Error", http.StatusInternalServerError)
            }
        }()
        next.ServeHTTP(w, r)
    })
}

// Auth validates the JWT from the Authorization header and injects the
// user ID into the request context. Returns 401 if the token is missing,
// malformed, or invalid.
func Auth(jwtSecret []byte) func(http.Handler) http.Handler {
    return func(next http.Handler) http.Handler {
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            header := r.Header.Get("Authorization")
            if header == "" {
                http.Error(w, `{"error":"missing Authorization header"}`, http.StatusUnauthorized)
                return
            }

            // Expect "Bearer <token>"
            parts := strings.SplitN(header, " ", 2)
            if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
                http.Error(w, `{"error":"invalid Authorization format"}`, http.StatusUnauthorized)
                return
            }

            claims, err := auth.ValidateToken(parts[1], jwtSecret)
            if err != nil {
                http.Error(w, `{"error":"invalid or expired token"}`, http.StatusUnauthorized)
                return
            }

            ctx := auth.WithUserID(r.Context(), claims.UserID)
            next.ServeHTTP(w, r.WithContext(ctx))
        })
    }
}
```

### 3.3 Implement the Handlers

**Sub-step 3.3.1**: Create [`internal/http/handlers.go`](file:///Users/mohittiwari/Dev/amiable/internal/http/handlers.go) with all handler methods:

```go
// internal/http/handlers.go
package http

import (
    "encoding/json"
    "log/slog"
    "net/http"

    "github.com/mmjsmohit/amiable/internal/auth"
    "github.com/mmjsmohit/amiable/internal/config"
    "github.com/mmjsmohit/amiable/internal/database"
    sqlcgen "github.com/mmjsmohit/amiable/internal/database/sqlc"
)

type Handlers struct {
    store  *database.Store
    config *config.Config
}

func NewHandlers(store *database.Store, cfg *config.Config) *Handlers {
    return &Handlers{store: store, config: cfg}
}

// ---------- Auth Handlers ----------

// POST /api/v1/signup
// Body: {"username": "...", "password": "..."}
// Returns: {"id": "...", "username": "...", "created_at": "..."}
func (h *Handlers) SignUp(w http.ResponseWriter, r *http.Request) {
    var req struct {
        Username string `json:"username"`
        Password string `json:"password"`
    }
    if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
        http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
        return
    }
    if req.Username == "" || req.Password == "" {
        http.Error(w, `{"error":"username and password are required"}`, http.StatusBadRequest)
        return
    }

    hashedPassword, err := auth.HashPassword(req.Password)
    if err != nil {
        slog.Error("failed to hash password", "error", err)
        http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
        return
    }

    user, err := h.store.CreateUser(r.Context(), sqlcgen.CreateUserParams{
        Username: req.Username,
        Password: hashedPassword,
    })
    if err != nil {
        // Unique constraint violation → username taken
        slog.Error("failed to create user", "error", err)
        http.Error(w, `{"error":"username already taken"}`, http.StatusConflict)
        return
    }

    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(http.StatusCreated)
    json.NewEncoder(w).Encode(map[string]interface{}{
        "id":         user.ID,
        "username":   user.Username,
        "created_at": user.CreatedAt,
    })
}

// POST /api/v1/signin
// Body: {"username": "...", "password": "..."}
// Returns: {"token": "...", "user": {"id": "...", "username": "..."}}
func (h *Handlers) SignIn(w http.ResponseWriter, r *http.Request) {
    var req struct {
        Username string `json:"username"`
        Password string `json:"password"`
    }
    if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
        http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
        return
    }

    user, err := h.store.FindUserByUsername(r.Context(), req.Username)
    if err != nil {
        http.Error(w, `{"error":"invalid credentials"}`, http.StatusUnauthorized)
        return
    }

    if err := auth.CheckPassword(user.Password, req.Password); err != nil {
        http.Error(w, `{"error":"invalid credentials"}`, http.StatusUnauthorized)
        return
    }

    token, err := auth.GenerateToken(user.ID, user.Username, h.config.JWTSecret, h.config.JWTExpiry)
    if err != nil {
        slog.Error("failed to generate token", "error", err)
        http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
        return
    }

    w.Header().Set("Content-Type", "application/json")
    json.NewEncoder(w).Encode(map[string]interface{}{
        "token": token,
        "user": map[string]interface{}{
            "id":       user.ID,
            "username": user.Username,
        },
    })
}

// ---------- Project Handlers ----------

// POST /api/v1/projects
// Body: {"title": "...", "initial_prompt": "..."}
// Returns: {"project": {...}, "sandbox_id": "...", "gateway_url": "..."}
func (h *Handlers) CreateProject(w http.ResponseWriter, r *http.Request) {
    userID, err := auth.UserIDFromContext(r.Context())
    if err != nil {
        http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
        return
    }

    var req struct {
        Title         string `json:"title"`
        InitialPrompt string `json:"initial_prompt"`
    }
    if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
        http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
        return
    }
    if req.Title == "" {
        http.Error(w, `{"error":"title is required"}`, http.StatusBadRequest)
        return
    }

    // 1. Create project in Postgres
    project, err := h.store.CreateProject(r.Context(), sqlcgen.CreateProjectParams{
        Title:         req.Title,
        InitialPrompt: req.InitialPrompt,
        UserID:        userID,
    })
    if err != nil {
        slog.Error("failed to create project", "error", err)
        http.Error(w, `{"error":"failed to create project"}`, http.StatusInternalServerError)
        return
    }

    // 2. Claim a sandbox from the warm pool
    //    (This is handled separately by the sandbox management layer —
    //     see the refactored Primary Backend in the next sub-step)

    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(http.StatusCreated)
    json.NewEncoder(w).Encode(map[string]interface{}{
        "project": project,
    })
}

// GET /api/v1/projects
// Returns: [{"id": "...", "title": "...", ...}, ...]
func (h *Handlers) ListProjects(w http.ResponseWriter, r *http.Request) {
    userID, err := auth.UserIDFromContext(r.Context())
    if err != nil {
        http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
        return
    }

    projects, err := h.store.ListProjectsByUserID(r.Context(), userID)
    if err != nil {
        slog.Error("failed to list projects", "error", err)
        http.Error(w, `{"error":"failed to list projects"}`, http.StatusInternalServerError)
        return
    }

    w.Header().Set("Content-Type", "application/json")
    json.NewEncoder(w).Encode(projects)
}

// GET /api/v1/projects/{projectId}
// Returns: {"id": "...", "title": "...", ...}
func (h *Handlers) GetProject(w http.ResponseWriter, r *http.Request) {
    projectID := r.PathValue("projectId")

    project, err := h.store.FindProjectByID(r.Context(), projectID)
    if err != nil {
        http.Error(w, `{"error":"project not found"}`, http.StatusNotFound)
        return
    }

    // Verify ownership
    userID, err := auth.UserIDFromContext(r.Context())
    if err != nil || project.UserID != userID {
        http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
        return
    }

    w.Header().Set("Content-Type", "application/json")
    json.NewEncoder(w).Encode(project)
}
```

### 3.4 Wire Up the Router

**Sub-step 3.4.1**: Rewrite [`internal/http/router.go`](file:///Users/mohittiwari/Dev/amiable/internal/http/router.go):

```go
// internal/http/router.go
package http

import (
    "net/http"

    "github.com/mmjsmohit/amiable/internal/middleware"
)

// NewRouter creates the top-level HTTP mux with all routes registered.
// Public routes (signup, signin) have no auth middleware.
// Protected routes (projects, sessions) require a valid JWT.
func NewRouter(h *Handlers, jwtSecret []byte) http.Handler {
    mux := http.NewServeMux()

    // ----- Public routes (no auth) -----
    mux.HandleFunc("POST /api/v1/signup", h.SignUp)
    mux.HandleFunc("POST /api/v1/signin", h.SignIn)

    // ----- Protected routes (require JWT) -----
    protected := http.NewServeMux()
    protected.HandleFunc("POST /api/v1/projects", h.CreateProject)
    protected.HandleFunc("GET /api/v1/projects", h.ListProjects)
    protected.HandleFunc("GET /api/v1/projects/{projectId}", h.GetProject)

    // Wrap protected routes with auth middleware
    mux.Handle("/api/v1/projects", middleware.Auth(jwtSecret)(protected))
    mux.Handle("/api/v1/projects/", middleware.Auth(jwtSecret)(protected))

    // Health check (no auth)
    mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
        w.Write([]byte("OK"))
    })

    return mux
}
```

### 3.5 Refactor `cmd/primary-backend/main.go`

**Sub-step 3.5.1**: Refactor the existing [`cmd/primary-backend/main.go`](file:///Users/mohittiwari/Dev/amiable/cmd/primary-backend/main.go) to:
1. Load config from environment variables (via `config.Load()`).
2. Connect to PostgreSQL (via `database.Connect()`).
3. Initialize the HTTP handlers with the `Store` and `Config`.
4. Use the new router with middleware chain.
5. Keep the existing sandbox claiming, heartbeat, and suspend/resume logic.
6. Add graceful shutdown with `SIGTERM`/`SIGINT` handling.

The existing sandbox session management (in-memory `sessions` map, heartbeat monitor goroutine, `setSandboxOperatingMode` helper) should remain, but be augmented with the DB-backed project layer on top.

### 3.6 Tasks Checklist

- [ ] Delete the broken `internal/http/handlers.go` and `internal/http/router.go` stubs.
- [ ] Create `internal/middleware/middleware.go` (Logging, CORS, Recover, Auth).
- [ ] Create new `internal/http/handlers.go` (SignUp, SignIn, CreateProject, ListProjects, GetProject).
- [ ] Create new `internal/http/router.go` (public vs. protected route groups).
- [ ] Refactor `cmd/primary-backend/main.go` to use config, DB, and the new router.
- [ ] Write tests using `net/http/httptest` for each handler.
- [ ] Test end-to-end: signup → signin → create project → list projects.

---

## Step 4: Expand the Secondary Backend — Agent Loop & Tools

> **Goal**: Transform the minimal `/healthz` stub in [`cmd/secondary-backend/main.go`](file:///Users/mohittiwari/Dev/amiable/cmd/secondary-backend/main.go) into a fully functional agent loop that receives user prompts, calls an LLM, executes filesystem tool calls, and streams results.

### 4.1 Workspace Bootstrap (Startup Sequence)

When a sandbox pod starts, the Secondary Backend must initialize the workspace before accepting requests.

**Sub-step 4.1.1**: Create [`internal/agent/bootstrap.go`](file:///Users/mohittiwari/Dev/amiable/internal/agent/bootstrap.go):

The startup sequence:
1. Learn the project ID. In production the sandbox starts as an *unbound* warm-pool member and is told its project by `POST /api/v1/project` (the Primary Backend calls it through the Sandbox Router right after its claim adopts the sandbox); that bind call is what triggers the rest of this sequence. `PROJECT_ID` in the environment is still honoured for local/dev runs and binds at startup. It is deliberately *not* injected via `SandboxClaim` env vars — a claim with `spec.env` makes agent-sandbox v0.5.0 bypass warm-pool adoption and cold-create a Sandbox plus a new PVC.
2. Check if a project tarball exists in S3/R2 at `s3://<bucket>/projects/<project-id>/workspace.tar.gz`.
3. **If tarball exists** (returning user): Download and extract it to `/workspace`. This restores all source code, `node_modules` cache, and the local SQLite conversation database.
4. **If no tarball** (new project): Run `npm create vite@latest . -- --template react-ts` to scaffold a fresh React+TypeScript project, then run `npm install`.
5. Start the Vite dev server in the background: `npm run dev -- --host 0.0.0.0 --port 3000`.

The HTTP API server on port 5000 starts *before* all of the above, and `/healthz` + `/readyz` report 200 as soon as it is listening. Pod readiness must not wait for a bootstrapped workspace: a warm-pool Sandbox has to be Ready before a `SandboxClaim` can adopt it. Workspace serviceability is a separate signal (`/workspacez`, plus a 503 with `Retry-After` from every workspace-backed endpoint) so the router still cannot serve a half-bootstrapped workspace.

### 4.2 Agent Tool System

The LLM interacts with the workspace through a set of **tools** (function calls). Each tool maps to a filesystem or shell operation.

**Sub-step 4.2.1**: Create [`internal/agent/tools.go`](file:///Users/mohittiwari/Dev/amiable/internal/agent/tools.go) defining the tool interface:

```go
// internal/agent/tools.go
package agent

import (
    "context"
    "encoding/json"
)

// Tool represents a capability the LLM can invoke during the agent loop.
type Tool struct {
    Name        string          `json:"name"`
    Description string          `json:"description"`
    Parameters  json.RawMessage `json:"parameters"` // JSON Schema
    Execute     func(ctx context.Context, args json.RawMessage) (string, error)
}
```

**Sub-step 4.2.2**: Implement each tool in separate files:

| Tool | File | What it Does |
|---|---|---|
| `read_file` | `internal/agent/tool_read_file.go` | Reads a file from `/workspace` and returns its contents as a string. |
| `write_file` | `internal/agent/tool_write_file.go` | Writes content to a file at the given path. Creates parent directories if needed. Computes a unified diff against the previous version (if the file existed) and sends it to the WebSocket diff channel. |
| `update_file` | `internal/agent/tool_update_file.go` | Applies a targeted edit to an existing file (search-and-replace). Computes the diff and broadcasts via WebSocket. |
| `delete_file` | `internal/agent/tool_delete_file.go` | Deletes a file and broadcasts the deletion event via WebSocket. |
| `list_files` | `internal/agent/tool_list_files.go` | Returns a recursive tree listing of the `/workspace` directory (excluding `node_modules`, `.git`, etc.). |
| `run_command` | `internal/agent/tool_run_command.go` | Executes a shell command (e.g., `npm install`, `npm run build`) in the `/workspace` directory and returns stdout+stderr. Has a configurable timeout (default 60s). |

Each `write_file` and `update_file` tool takes an optional `diffChan chan<- FileDiff` parameter so that diffs are streamed to the WebSocket server in real-time.

### 4.3 The Agent Loop

**Sub-step 4.3.1**: Create [`internal/agent/agent.go`](file:///Users/mohittiwari/Dev/amiable/internal/agent/agent.go):

The conversation handler implements the ReAct (Reason + Act) loop:

```
User sends prompt
  → Build messages array (system prompt + conversation history + user message)
  → Call LLM with tools
  → WHILE LLM response contains tool_calls:
      → Execute each tool call
      → Append tool results to messages
      → Call LLM again with updated messages
  → Return final text response to user
```

**Sub-step 4.3.2**: The **system prompt** for the agent should instruct it to:
- Act as a senior React/TypeScript developer.
- Use the provided tools to read, write, and modify files.
- Always use `write_file` for new files and `update_file` for modifications.
- Run `npm install <package>` when adding new dependencies.
- Verify changes compile by running `npm run build` after significant edits.
- Write clean, production-quality TypeScript/React code.

### 4.4 Secondary Backend API Endpoints

**Sub-step 4.4.1**: Expand [`cmd/secondary-backend/main.go`](file:///Users/mohittiwari/Dev/amiable/cmd/secondary-backend/main.go) to add these routes:

| Method | Route | Handler | Description |
|---|---|---|---|
| `POST` | `/api/v1/conversation` | `HandleConversation` | Receives a user message, runs the agent loop, returns the final response. |
| `GET` | `/api/v1/files` | `HandleListFiles` | Returns the file tree of `/workspace`. |
| `GET` | `/api/v1/files/{path...}` | `HandleReadFile` | Reads a specific file. `{path...}` is a Go 1.22+ remainder wildcard matching nested paths like `src/components/Navbar.tsx`. |
| `GET` | `/api/v1/ws` | `HandleWebSocket` | WebSocket endpoint for real-time diff streaming (see Step 6). |
| `GET` | `/healthz` | `HandleHealthz` | Health check (already implemented). |
| `POST` | `/api/v1/heartbeat` | `HandleHeartbeat` | Frontend sends periodic keepalives. |
| `GET` | `/api/v1/status` | `HandleStatus` | Returns project status, uptime, dev server state. |

### 4.5 Tasks Checklist

- [ ] Create `internal/agent/bootstrap.go` (workspace initialization: S3 download or Vite scaffold).
- [ ] Create `internal/agent/tools.go` (tool interface definition).
- [ ] Implement `tool_read_file.go`, `tool_write_file.go`, `tool_update_file.go`, `tool_delete_file.go`, `tool_list_files.go`, `tool_run_command.go`.
- [ ] Create `internal/agent/agent.go` (ReAct loop: prompt → LLM → tool calls → loop → final response).
- [ ] Define the system prompt for the React coding agent.
- [ ] Expand `cmd/secondary-backend/main.go` with all 7 API routes.
- [ ] Update the Secondary Backend `Dockerfile` if new system dependencies are needed.
- [ ] Rebuild and push the runner image: `make docker-build-be-secondary && docker push mmjsmohit/react-agent-runner:latest`
- [ ] Test: send a conversation prompt via curl through the Sandbox Router and verify file creation.

---

## Step 5: LLM Integration

> **Goal**: Create a clean provider abstraction so the agent loop can call any LLM (Gemini, Anthropic, OpenAI) through a unified interface.

### 5.1 Provider Interface

**Sub-step 5.1.1**: Create [`internal/llm/provider.go`](file:///Users/mohittiwari/Dev/amiable/internal/llm/provider.go):

```go
// internal/llm/provider.go
package llm

import "context"

// Provider is the interface that all LLM backends implement.
type Provider interface {
    // ChatCompletion sends a conversation to the LLM and returns the full response.
    // The response may contain tool calls that the agent loop must execute.
    ChatCompletion(ctx context.Context, req ChatRequest) (*ChatResponse, error)
}

type ChatRequest struct {
    Model       string    `json:"model"`
    Messages    []Message `json:"messages"`
    Tools       []Tool    `json:"tools,omitempty"`
    Temperature float64   `json:"temperature,omitempty"`
    MaxTokens   int       `json:"max_tokens,omitempty"`
}

type Message struct {
    Role       string     `json:"role"` // "system", "user", "assistant", "tool"
    Content    string     `json:"content"`
    ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
    ToolCallID string     `json:"tool_call_id,omitempty"`
}

type Tool struct {
    Type     string       `json:"type"` // "function"
    Function ToolFunction `json:"function"`
}

type ToolFunction struct {
    Name        string          `json:"name"`
    Description string          `json:"description"`
    Parameters  json.RawMessage `json:"parameters"` // JSON Schema
}

type ToolCall struct {
    ID       string `json:"id"`
    Type     string `json:"type"` // "function"
    Function struct {
        Name      string `json:"name"`
        Arguments string `json:"arguments"` // JSON-encoded arguments
    } `json:"function"`
}

type ChatResponse struct {
    Content   string     `json:"content"`   // Text response (may be empty if tool_calls present)
    ToolCalls []ToolCall `json:"tool_calls"` // Tool calls to execute (may be empty)
}
```

### 5.2 Implement LLM Providers

**Sub-step 5.2.1**: Implement at least one of:

| File | Provider | API Endpoint |
|---|---|---|
| `internal/llm/gemini.go` | Google Gemini | `https://generativelanguage.googleapis.com/v1beta/` |
| `internal/llm/anthropic.go` | Anthropic Claude | `https://api.anthropic.com/v1/messages` |
| `internal/llm/openai.go` | OpenAI | `https://api.openai.com/v1/chat/completions` |

Each provider implements the `Provider` interface by:
1. Translating the generic `ChatRequest` into the provider-specific API format.
2. Making the HTTP request to the provider's API.
3. Translating the provider-specific response back into the generic `ChatResponse`.

**Sub-step 5.2.2**: Create a factory function in [`internal/llm/factory.go`](file:///Users/mohittiwari/Dev/amiable/internal/llm/factory.go):

```go
func NewProvider(providerName, apiKey, model string) (Provider, error) {
    switch providerName {
    case "gemini":
        return NewGeminiProvider(apiKey, model), nil
    case "anthropic":
        return NewAnthropicProvider(apiKey, model), nil
    case "openai":
        return NewOpenAIProvider(apiKey, model), nil
    default:
        return nil, fmt.Errorf("unknown LLM provider: %s", providerName)
    }
}
```

### 5.3 LLM API Key Delivery to Sandbox Pods

For the initial prototype, the LLM API key is passed to the sandbox pod as an environment variable via the `SandboxTemplate`. This is acceptable for a single-user prototype but should be moved to a centralized LLM Proxy service for multi-tenant production (see Step 9).

**Sub-step 5.3.1**: Update the [`deployments/k8s/sandbox-template.yaml`](file:///Users/mohittiwari/Dev/amiable/deployments/k8s/sandbox-template.yaml) to include the LLM API key as a Kubernetes Secret reference:

```yaml
env:
  - name: LLM_API_KEY
    valueFrom:
      secretKeyRef:
        name: amiable-secrets
        key: llm-api-key
  - name: LLM_PROVIDER
    value: "gemini"
  - name: LLM_MODEL
    value: "gemini-2.5-pro"
```

### 5.4 Tasks Checklist

- [ ] Create `internal/llm/provider.go` (interface + request/response types).
- [ ] Implement at least one provider (recommend starting with Gemini or Anthropic).
- [ ] Create `internal/llm/factory.go` (provider selection by name).
- [ ] Create a K8s Secret for the LLM API key: `kubectl create secret generic amiable-secrets --from-literal=llm-api-key=<YOUR_KEY>`
- [ ] Update the SandboxTemplate to inject the secret as an env var.
- [ ] Write a test: send a simple prompt and verify a text response is returned.

---

## Step 6: Real-Time Diff Streaming (WebSockets)

> **Goal**: When the agent writes or modifies a file inside the sandbox, the change is immediately streamed to the frontend as a unified diff over a WebSocket connection.

### 6.1 Diff Computation

**Sub-step 6.1.1**: Create [`internal/diff/diff.go`](file:///Users/mohittiwari/Dev/amiable/internal/diff/diff.go):

Use Go's `github.com/sergi/go-diff/diffmatchpatch` or a simpler line-based diff implementation to compute unified diffs between the old and new file contents.

### 6.2 WebSocket Protocol

**Sub-step 6.2.1**: Create [`internal/ws/server.go`](file:///Users/mohittiwari/Dev/amiable/internal/ws/server.go):

The WebSocket server:
1. Accepts a single WebSocket connection per sandbox (from the frontend, routed through the Sandbox Router with `X-Sandbox-Port: 5000`).
2. Reads from a `diffChan` (a Go channel populated by the agent tools whenever a file is created, modified, or deleted).
3. Serializes and sends `FileDiff` messages to the frontend in real-time.
4. On reconnect, sends the full file tree state so the frontend can resync.

**Message format**:
```json
{
    "type": "file_diff",
    "data": {
        "path": "src/App.tsx",
        "operation": "modify",
        "diff": "@@ -5,4 +5,9 @@\n-  return <h1>Hello</h1>\n+  return (\n+    <div>\n+      <Navbar />\n+      <h1>Hello</h1>\n+    </div>\n+  )",
        "content": "...full file contents...",
        "timestamp": 1782671222,
        "sequence": 42
    }
}
```

**Message types**:
- `file_diff` — A file was created or modified. Contains both the unified diff and the full new content.
- `file_delete` — A file was deleted. Contains only the path.
- `command_output` — Output from a `run_command` tool call (stdout/stderr streaming).
- `agent_status` — Agent state changes: `"thinking"`, `"executing_tool"`, `"complete"`, `"error"`.

### 6.3 Tasks Checklist

- [ ] Add `github.com/gorilla/websocket` dependency (already in `go.mod`).
- [ ] Create `internal/diff/diff.go` (unified diff computation).
- [ ] Create `internal/ws/server.go` (WebSocket server with `diffChan` consumer).
- [ ] Wire the `diffChan` into the agent tools (`write_file`, `update_file`, `delete_file`).
- [ ] Add the `GET /api/v1/ws` route to the Secondary Backend.
- [ ] Test: connect via `wscat` through the Sandbox Router and verify diffs are received when files change.

---

## Step 7: State Preservation & Graceful Teardown (S3 + SQLite)

> **Goal**: Ensure no user code or conversation history is lost when a sandbox is suspended (pod terminated) due to inactivity, and that everything is restored when the user returns.

### 7.1 S3/R2 Client

**Sub-step 7.1.1**: Create [`internal/s3/client.go`](file:///Users/mohittiwari/Dev/amiable/internal/s3/client.go):

A thin wrapper around the AWS SDK v2 S3 client that provides two operations:
- `UploadWorkspace(ctx, projectID, workspacePath)` — Compresses `/workspace` into a `.tar.gz` (excluding `node_modules/`, `.git/`) and uploads it to `s3://<bucket>/projects/<project-id>/workspace.tar.gz`.
- `DownloadWorkspace(ctx, projectID, workspacePath)` — Downloads the tarball from S3 and extracts it to `/workspace`.
- `WorkspaceExists(ctx, projectID)` — Checks if a tarball exists for this project (used during bootstrap).

### 7.2 Local SQLite Conversation Store

**Sub-step 7.2.1**: Create a local SQLite database inside the sandbox at `/workspace/.amiable/conversations.db`. This stores conversation history during the active session so that:
- The sandbox pod does **not** need direct network access to the primary Postgres database.
- Conversation history survives across agent tool call loops within a session.
- On teardown, the SQLite data is flushed to Postgres.

**Sub-step 7.2.2**: Create a separate sqlc config entry for SQLite (in `sqlc.yaml`):
```yaml
- engine: "sqlite"
  queries: "internal/agent/queries"
  schema: "internal/agent/schema"
  gen:
    go:
      package: "agentdb"
      out: "internal/agent/sqlc"
```

### 7.3 Graceful Teardown on SIGTERM

When the Primary Backend patches the Sandbox to `Suspended`, the Kubernetes kubelet sends `SIGTERM` to the Secondary Backend process. The existing signal handler in [`cmd/secondary-backend/main.go`](file:///Users/mohittiwari/Dev/amiable/cmd/secondary-backend/main.go#L28-L29) already captures this signal. We need to extend the shutdown sequence.

**Sub-step 7.3.1**: The teardown sequence (executed within the `terminationGracePeriodSeconds` window, default 30s):

1. **Stop accepting new requests** — call `server.Shutdown(ctx)`.
2. **Kill the Vite dev server** — send `SIGTERM` to the child process.
3. **Flush workspace to S3** — compress `/workspace` and upload the tarball.
4. **Sync SQLite → Postgres** — read all conversation entries from the local SQLite, send them to the Primary Backend via an internal API call (or write them to a known S3 location for the Primary Backend to pick up later).
5. **Exit cleanly** — `os.Exit(0)`.

**Sub-step 7.3.2**: Ensure the `SandboxTemplate` has a sufficient `terminationGracePeriodSeconds` (e.g., 60s) to allow the S3 upload to complete:
```yaml
spec:
  podTemplate:
    spec:
      terminationGracePeriodSeconds: 60
```

### 7.4 Rehydration on Resume

When the user returns and the Primary Backend patches the Sandbox back to `Running`:
1. The `agent-sandbox` controller creates a new Pod and mounts the existing PVC.
2. The Secondary Backend starts and runs the bootstrap sequence (Step 4.1).
3. Bootstrap detects the tarball in S3, downloads it, and extracts it to `/workspace`.
4. The Vite dev server starts with the restored source code.
5. The local SQLite conversation database is restored from the tarball, so the agent has full context.

### 7.5 Periodic Safety Sync (Optional)

To protect against unexpected pod crashes (OOM kill, node eviction), optionally run a background goroutine that compresses and uploads the workspace to S3 every N minutes:

```go
go func() {
    ticker := time.NewTicker(5 * time.Minute)
    for range ticker.C {
        if err := s3Client.UploadWorkspace(ctx, projectID, "/workspace"); err != nil {
            slog.Error("periodic S3 sync failed", "error", err)
        }
    }
}()
```

### 7.6 Tasks Checklist

- [ ] Add `github.com/aws/aws-sdk-go-v2` dependencies: `go get github.com/aws/aws-sdk-go-v2/...`
- [ ] Create `internal/s3/client.go` (upload/download/exists for workspace tarballs).
- [ ] Create `internal/agent/schema/` with SQLite migration for local conversation store.
- [ ] Create `internal/agent/queries/` with SQLite queries for local conversation CRUD.
- [ ] Run `sqlc generate` for the SQLite engine.
- [ ] Extend the `SIGTERM` handler in `cmd/secondary-backend/main.go` to run the full teardown sequence.
- [ ] Update `SandboxTemplate` with `terminationGracePeriodSeconds: 60`.
- [ ] Test: create a project → write files → suspend → resume → verify files are restored.

---

## Step 8: Frontend Integration (Next.js)

> **Goal**: Build the user-facing web application that ties all the backend pieces together.

### 8.1 Core Pages

| Page | Route | Description |
|---|---|---|
| **Landing / Auth** | `/` | Signup / Signin forms. Stores JWT in `localStorage`. |
| **Dashboard** | `/dashboard` | Lists user's projects. "New Project" button. |
| **Editor** | `/project/{id}` | The main workspace: chat panel (left), code viewer (center), live preview (right). |

### 8.2 Editor Page Architecture

The editor page has three panels:

1. **Chat Panel (Left)**: Text input for sending prompts. Displays conversation history (user messages, agent responses, tool call summaries). Shows real-time "thinking" / "writing file" status indicators.

2. **Code Viewer (Center)**: File tree sidebar. Monaco Editor (or CodeMirror) showing the currently selected file. Updated in real-time via WebSocket diffs. Highlights changed lines with green/red gutters.

3. **Live Preview (Right)**: An `<iframe>` that loads the Vite dev server output. The iframe URL points to the Sandbox Router with the appropriate headers.

### 8.3 WebSocket Connection

The frontend opens a WebSocket to the Sandbox Router, where `<ROUTER_IP>` is the
LoadBalancer IP reported by `make cluster-info`:
```javascript
const ws = new WebSocket("ws://<ROUTER_IP>:8080/api/v1/ws", [], {
    headers: {
        "X-Sandbox-ID": sandboxId,
        "X-Sandbox-Port": "5000"
    }
});

ws.onmessage = (event) => {
    const msg = JSON.parse(event.data);
    switch (msg.type) {
        case "file_diff":
            applyDiffToEditor(msg.data);
            break;
        case "file_delete":
            removeFileFromTree(msg.data.path);
            break;
        case "agent_status":
            updateStatusIndicator(msg.data.status);
            break;
    }
};
```

> **Note on iframe headers**: Standard `<iframe>` elements cannot set custom HTTP headers on sub-resource requests (JS, CSS, images loaded by the page inside the iframe). For the live preview to work through the Sandbox Router, you have two options:
> - **Option A (simple)**: Use `kubectl port-forward` to the sandbox pod directly during development.
> - **Option B (production)**: Add query-parameter-based or cookie-based routing to the Sandbox Router (e.g., `?sandbox_id=xyz`) as an alternative to header-based routing for iframe sub-resources.

### 8.4 Tasks Checklist

- [ ] Initialize Next.js app: `npx create-next-app@latest frontend --typescript --app`
- [ ] Implement auth pages (signup/signin) with JWT storage.
- [ ] Implement dashboard page (project list, create project).
- [ ] Implement editor page with three-panel layout.
- [ ] Integrate WebSocket client for real-time diffs.
- [ ] Integrate Monaco Editor for code viewing.
- [ ] Integrate iframe for live preview.
- [ ] Implement heartbeat: `setInterval(() => fetch('/api/v1/heartbeat'), 30000)`

---

## Step 9: Production Hardening & Observability

> **Goal**: Prepare the system for multi-user production use.

### 9.1 LLM Proxy Service (Centralized Key Management)

Once you have multiple users, each sandbox pod should **not** have direct LLM API keys. Create a centralized `cmd/llm-proxy/main.go` service that:
- Holds the LLM API keys (the only service with direct credentials).
- Rate-limits per project/user.
- Tracks cost per project for billing.
- Supports key rotation without restarting sandbox pods.

Workers call the proxy at `http://llm-proxy.default.svc.cluster.local:8080/v1/chat/completions` with an `X-Project-ID` header.

### 9.2 Observability

- [ ] Add structured logging (`log/slog`) to all services.
- [ ] Add Prometheus metrics: sandbox allocation latency, active sessions, LLM call latency/cost, S3 upload/download duration.
- [ ] Add `/healthz` and `/readyz` endpoints to all services.
- [ ] Set up alerting for pod failures, allocation timeouts, and LLM errors.

### 9.3 Security Hardening

- [ ] TLS termination at the Linode NodeBalancer (LoadBalancer service).
- [ ] Rate limiting on the Primary Backend API.
- [ ] Input validation and sanitization on all endpoints.
- [ ] Network policies: sandbox pods can only reach S3, LLM Proxy, and the Sandbox Router.
- [ ] CORS: restrict `Access-Control-Allow-Origin` to your frontend domain.
- [ ] Tighten `imagePullPolicy` and pin image tags (no `:latest` in production).

### 9.4 Performance

- [ ] Tune PostgreSQL connection pool (`MaxConns`, `MinConns`, `MaxConnIdleTime`).
- [ ] Implement dependency caching: after `npm install`, hash `package-lock.json`, upload `node_modules` tarball to S3. On rehydration, check hash match → download cached tarball instead of running `npm install`.
- [ ] Tune warm pool size based on traffic patterns.
- [ ] Pod disruption budgets for the Primary Backend and Sandbox Router.

---

## Milestone Timeline

| Milestone | Duration | Steps Covered | Key Deliverables |
|---|---|---|---|
| **M1: Database + Auth** | 3 days | Steps 1–2 | Postgres connected, migrations run, signup/signin with JWT working. |
| **M2: Project CRUD + Router** | 2 days | Step 3 | Full HTTP API with middleware, project creation persisted in DB, sandbox claiming integrated. |
| **M3: Agent Core** | 5 days | Steps 4–5 | Secondary Backend agent loop, LLM integration, filesystem tools, conversation handling end-to-end via curl. |
| **M4: Real-Time Streaming** | 3 days | Step 6 | WebSocket server, unified diff computation, real-time file change broadcasting. |
| **M5: State Preservation** | 3 days | Step 7 | S3 workspace backup/restore, graceful teardown, rehydration on resume. |
| **M6: Frontend** | 4 days | Step 8 | Next.js app with auth, dashboard, and editor with live preview. |
| **M7: Polish** | 3 days | Step 9 | Observability, security hardening, performance tuning. |
| **Total** | **~23 days** | | Full end-to-end Lovable clone. |

---

## Open Questions

> **1. Mid-Session Crash Data Loss**
> The current design flushes workspace → S3 on graceful teardown (`SIGTERM`). If a pod crashes (OOM, node eviction), in-flight changes since the last S3 sync are lost. Options:
> - **A.** Accept the risk (simpler).
> - **B.** Add periodic S3 sync every 5 minutes (adds S3 write cost).
> - **C.** Use Linode's Volume snapshot feature as a safety net.

> **2. Live Preview iframe Routing**
> Standard `<iframe>` tags cannot set custom headers for sub-resource requests. How should we handle the preview?
> - **A.** Add query-parameter routing to the Sandbox Router (`?sandbox_id=xyz&port=3000`).
> - **B.** Use `kubectl port-forward` during development, and a subdomain-based routing scheme for production (`<sandbox-id>.preview.amiable.dev`).

> **3. Dev Server for Live Preview**
> - **A.** Run `npm run dev` inside the pod and proxy port 3000 (current approach — fast HMR, higher resource usage).
> - **B.** Build static files and serve via Go's `http.FileServer` (slower iteration, lower resources).
> - **C.** Sidecar container running Vite separately (more complex pod spec).

> **4. Frontend Scope**
> This roadmap covers the Go backend and a basic Next.js frontend. A separate, detailed frontend roadmap may be needed for features like collaborative editing, version history, deployment pipelines, and custom domain management.
