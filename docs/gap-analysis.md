# Amiable — Gap Analysis: From Current State to Working Lovable Clone

> **Date**: 2026-07-25
> **Repository**: `github.com/mmjsmohit/amiable`
> **Method**: Ground-truth audit of all source files on disk.

---

## 0. What's Already Done

Before listing gaps, here's what was verified as **fully implemented** (contrary to the stale `docs/plan.md` status table):

| Area | Files | Status |
|---|---|---|
| **Database** | `internal/database/database.go`, `transactions.go`, all 3 migrations, sqlc queries + generated code | ✅ |
| **Config** | `internal/config/config.go` (env-based, with tests) | ✅ |
| **Auth** | `internal/auth/jwt.go`, `password.go`, `context.go` (JWT with HS256, bcrypt, typed context key) | ✅ |
| **Middleware** | `internal/middleware/middleware.go` (Logging, CORS, Recover, Auth with X-Auth-Token fallback) | ✅ |
| **HTTP Handlers** | `internal/http/handlers.go` (SignUp, SignIn, CreateProject, ListProjects, GetProject, DeleteProject, CreateSession, SessionHeartbeat, ResumeSession, SandboxOperatingMode helper, HeartbeatMonitor) | ✅ |
| **HTTP Router** | `internal/http/router.go` (public vs. protected route groups) | ✅ |
| **Primary Backend** | `cmd/primary-backend/main.go` (config, DB, K8s, sandbox client, router, graceful shutdown) | ✅ |
| **Agent Bootstrap** | `internal/agent/bootstrap.go` (S3 download or Vite scaffold, dev server start) | ✅ |
| **Agent Tools** | 6 tools: read_file, write_file, update_file, delete_file, list_files, run_command — all with WebSocket diff broadcasting | ✅ |
| **Agent Loop** | `internal/agent/agent.go` (ReAct loop, system prompt, SQLite history, status broadcasting, 10-iteration max) | ✅ |
| **LLM Providers** | `internal/llm/provider.go`, `factory.go`, `gemini.go`, `proxy.go` | ✅ |
| **LLM Proxy** | `cmd/llm-proxy/main.go` (`/v1/chat/completions` pass-through) | ✅ |
| **Diff** | `internal/diff/diff.go` (via `sergi/go-diff`) | ✅ |
| **WebSocket** | `internal/ws/server.go` (hub/broadcast with 4 message types, upgrade handler) | ✅ |
| **S3 Client** | `internal/s3/client.go` (UploadWorkspace, DownloadWorkspace, WorkspaceExists, TarGz, UntarGz) | ✅ |
| **Secondary Backend** | `cmd/secondary-backend/main.go` (all 7 routes, SQLite init, S3 client, bootstrap, tool registry, LLM provider, graceful teardown with S3 upload + Vite kill) | ✅ |
| **SQLite Store** | `internal/agent/schema/`, `internal/agent/queries/`, `internal/agent/sqlc/` | ✅ |
| **Sandbox Router** | `cmd/sandbox-router/main.go` (header + subdomain routing, nip.io auto-detection) | ✅ |
| **K8s Manifests** | SandboxTemplate (PVC, secrets refs, 60s termination), SandboxWarmPool (2 replicas), SandboxRouter (LoadBalancer + Deployment) | ✅ |
| **Frontend** | Auth page, dashboard (list/create/delete), editor (chat + file tree + code viewer + iframe + WebSocket + heartbeat) | ✅ |
| **Next.js Config** | API rewrites for `/api/v1/*` and `/api/sessions/*`, `allowedDevOrigins` for tunnel support | ✅ |
| **Dockerfiles** | sandbox-router, secondary-backend, llm-proxy multi-stage builds | ✅ |
| **Makefile** | build, test, lint, generate, migrate, docker-build, cluster-* targets | ✅ |
| **Tests (existing)** | `internal/config/config_test.go`, `internal/http/handlers_test.go` (11 test functions) | ✅ |

---

## 1. Blocking Bugs (Category A)

### A1: Bootstrap Never Runs `npm install` After S3 Rehydration

**File**: `internal/agent/bootstrap.go`

**What actually happens**: The code structure is:

```
if workspace exists in S3:
    download + extract              // line 36
else:
    if package.json doesn't exist:   // line 42
        npm create vite → npm install // lines 45-61
    else:
        skip everything              // line 63
// Always: npm run dev              // line 69
```

The S3 rehydration path (lines 36-38) downloads and extracts the tarball, then falls through directly to `npm run dev` on line 69 — **`npm install` is never called**. Since the TarGz function (`s3/client.go` line 150) excludes `node_modules/`, the restored workspace has no dependencies. `npm run dev` fails because Vite's dependencies are missing.

Additionally, in the fresh-scaffold path, if `package.json` already exists (line 63), both scaffolding AND `npm install` are skipped entirely.

**Fix**: After S3 rehydration, always run `npm install` to restore `node_modules`. Move the `npm install` call outside the `if/else` block so it's always executed before starting Vite.

### A2: Vite Dev Server Rejects nip.io Hostnames → 502 in Preview

**File**: Generated Vite project's `vite.config.ts` (inside sandbox, scaffolded during bootstrap)

**Problem**: The Sandbox Router routes preview traffic via subdomains like `<sandbox-id>.3000.<router-ip>.nip.io:8080`. Vite's dev server, by default, only allows `localhost` as a host. When the browser loads this URL through the router, Vite sees a non-localhost `Host` header and returns 403, which the router surfaces as a 502 Bad Gateway.

The `--host 0.0.0.0` flag in `bootstrap.go` line 69 controls interface binding, not the Host header check. In Vite 5+, this flag's effect on host validation is version-dependent and not reliable.

**Fix**: During bootstrap, after scaffolding but before starting the dev server, patch the generated `vite.config.ts` to add `server: { allowedHosts: true }` (or a more restrictive pattern like `'.nip.io'`).

**Note**: A1 and A2 both touch the bootstrap function and should be implemented together in a single change.

### A3: Frontend Project Field Name Casing Mismatch

**File**: `frontend/src/app/project/[id]/page.tsx` lines 7-10, line 368

**Problem**: The Go backend serializes projects with lowercase JSON keys (`title`, `initial_prompt`, `id`). The editor page declares:

```typescript
interface Project {
  ID: string;          // should be id
  Title: string;       // should be title
  InitialPrompt: string; // should be initial_prompt
}
```

Line 368 accesses `project?.Title` which resolves to `undefined`. The dashboard page uses the correct lowercase fields — only the editor page is affected.

**Fix**: Change the editor's `Project` interface to use lowercase field names: `id`, `title`, `initial_prompt`. Update all access sites in the editor page.

### A4: PROJECT_ID Never Injected into Sandbox Pods

**Files**: `internal/http/handlers.go` (`CreateProject` at line 175, `CreateSession` at line 262), `cmd/secondary-backend/main.go` line 40-43

**Problem**: The Secondary Backend reads `PROJECT_ID` from the environment to scope conversation history and S3 backup keys. When the Primary Backend claims a sandbox via `sandboxClient.CreateSandbox`, it never passes `PROJECT_ID`. The Secondary Backend falls back to `"default-project"` (line 42).

**Critical consequence**: Since S3 workspace backups are keyed by project ID (`s3://bucket/projects/<project-id>/workspace.tar.gz`), **all projects share the same backup key** `projects/default-project/workspace.tar.gz`. The last sandbox to shut down overwrites the workspace backup for all projects.

**Fix (superseded)**: The original fix injected `PROJECT_ID` via `SandboxClaim.Spec.Env`. That worked, but in agent-sandbox v0.5.0 a claim carrying `spec.env` (or `spec.volumeClaimTemplates`) makes the SandboxClaim controller *bypass warm-pool adoption* and cold-create a Sandbox, which also provisions a brand new PVC per project. The warm pool became dead code and every project creation depended on a new block-storage volume being available (it eventually exhausted the Linode active-services quota and turned `POST /api/v1/projects` into a 500).

**Current fix**: Claims are bare (no `Env`, no `VolumeClaimTemplates`), so an already-warm Sandbox with an already-bound volume is adopted. The Primary Backend then hands the adopted sandbox its project over HTTP through the Sandbox Router (`POST /api/v1/project` with `X-Sandbox-ID` / `X-Sandbox-Namespace` / `X-Sandbox-Port` headers), and that bind call is what triggers the workspace bootstrap. `PROJECT_ID` in the environment is still honoured as a local/dev shortcut that binds at startup.

---

## 2. Missing Integration Wires (Category B)

### B1: No SQLite → Postgres Conversation Sync on Teardown

**Files**: `cmd/secondary-backend/main.go` (SIGTERM handler lines 224-256)

**Problem**: The teardown sequence does: HTTP shutdown → Vite kill → S3 upload. Conversation data from SQLite is never synced to Postgres. However, since the S3 backup includes the entire workspace (including `conversations.db`), data is preserved across suspend/resume cycles — it's just not visible to the Primary Backend.

**Decision**: **Accept S3 backup as sufficient for the prototype.** The SQLite DB is restored from S3 on resume, so the agent retains full conversation context. Add a TODO comment documenting this as known tech debt. A future Postgres sync endpoint (`POST /api/v1/projects/{id}/conversations/sync`) can be added in Step 9 production hardening.

### B2: No S3 Workspace Cleanup on Project Deletion

**File**: `internal/http/handlers.go` (`DeleteProject` at line 439)

**Problem**: `DeleteProject` deletes the DB entry and K8s sandbox claim, but **never deletes the S3 workspace backup**. Orphaned S3 objects accumulate indefinitely. The S3 client has upload, download, and exists methods, but no delete method.

**Fix**: 
1. Add a `DeleteWorkspace(ctx, projectID)` method to `internal/s3/client.go`.
2. Call it during project deletion in `DeleteProject` handler.

---

## 3. Polish & Hardening (Category C)

### C1: Missing Test Coverage

No test files exist for these packages. Tests should cover:

| Package | What to test |
|---|---|
| `internal/auth/` | HashPassword/CheckPassword round-trip, GenerateToken/ValidateToken round-trip, expired token rejection, tampered token rejection |
| `internal/agent/` | Bootstrap fresh scaffold, bootstrap S3 rehydration, each tool's execution path |
| `internal/llm/` | Gemini request/response mapping, proxy pass-through format |
| `internal/ws/` | Connect/disconnect lifecycle, broadcast delivery, message serialization |
| `internal/s3/` | TarGz/UntarGz round-trip including symlinks and edge cases |
| `internal/diff/` | Diff computation for additions, deletions, modifications |
| `internal/middleware/` | Each middleware function in isolation |

### C2: No Periodic S3 Safety Sync

**Plan reference**: Step 7.5

If a pod crashes (OOM, node eviction) before graceful teardown, all changes since the last flush are lost. A background goroutine that compresses and uploads the workspace every 5 minutes would provide a safety net. The `UploadWorkspace` method already exists in the S3 client.

### C3: No npm Dependency Caching

**Plan reference**: Step 9.4

After the A1 fix, rehydration always runs `npm install`. For faster resume, hash `package-lock.json` after install, upload `node_modules.tar.gz` to a separate S3 key (`projects/<id>/node_modules.tar.gz`), and on rehydration check hash match → download pre-built tarball instead of running `npm install`.

### C4: Production Hardening Missing

| Item | Current State | Target |
|---|---|---|
| CORS origin | `*` | Frontend domain only |
| Rate limiting | None | Per-user/IP on Primary Backend |
| `/readyz` endpoints | None | Add to all services |
| Prometheus metrics | None | Sandbox allocation latency, active sessions, LLM latency/cost |
| Image tags | `:latest` in deployments | Pin specific digests |

### C5: Code Quality Issues

| Item | Details |
|---|---|
| `go.mod` unused deps | `github.com/pressly/goose/v3` and `github.com/ydb-platform/ydb-go-sdk/v3` are direct dependencies imported nowhere (remnants of original broken stubs) |
| Root `main.go` | Hello-world stub — should be removed or connected |
| Frontend metadata | `layout.tsx` title still says "Create Next App" |
| Agent history query | `ListConversationHistory` in `internal/agent/queries/queries.sql` fetches ALL rows without `WHERE project_id = ?` filter — carries risk of cross-project leakage if a sandbox pod is ever reused |

### C6: LLM Proxy Performance

**File**: `cmd/llm-proxy/main.go` line 53

`provider, err := llm.NewProvider(...)` is called on **every single** request to `/v1/chat/completions`. The Gemini provider creates a new HTTP client per request. The provider should be created once at startup and reused.

### C7: Secondary Backend Readiness Race

**Files**: `cmd/secondary-backend/main.go` lines 87-217

The HTTP server starts after bootstrap completes (5-minute timeout). The `/healthz` endpoint returns 200 immediately — but during bootstrap, the pod is running and the sandbox router could route traffic to it before it's ready, getting connection errors. A proper readiness pattern: `/healthz` should return 503 during bootstrap, 200 only after bootstrap succeeds.

### C8: R2 Keys in Git History

Live Cloudflare R2 credentials exist in git history. Removing them from HEAD doesn't invalidate them — they need to be rotated in Cloudflare's dashboard.

### C9: S3 Env Var Naming Inconsistency

**Not a runtime bug** (the K8s secretKeyRef indirection means the correct values reach the pod regardless of env var name), but the naming inconsistency between services is confusing:
- Primary Backend config reads `S3_BUCKET_NAME` / `S3_REGION_NAME`
- Secondary Backend reads `S3_BUCKET` / `S3_REGION`
- SandboxTemplate sets `S3_BUCKET` / `S3_REGION`

Standardize on one naming convention.

### C10: Frontend Dashboard localStorage Not Cleaned on Delete

**File**: `frontend/src/app/dashboard/page.tsx` line 136

`handleDeleteProject` calls `localStorage.removeItem(sandbox_session_${projectId})` on line 136 — this IS present. Review note: this was initially flagged as missing but a re-check of the code confirms it exists at line 136. **This gap is already resolved.**

---

## 4. Recommended Execution Order

### Phase 1: Unblock the Flow (A1, A2, A3, A4)
Fix all blocking bugs. A1 and A2 both touch `bootstrap.go` and should be implemented together. A3 is a standalone frontend fix. A4 is a primary-backend fix.
- **A1**: Always run `npm install` after S3 rehydration (modify `bootstrap.go`)
- **A2**: Patch Vite config for `allowedHosts` during bootstrap (modify `bootstrap.go`)
- **A3**: Fix frontend `Project` interface field casing (modify `project/[id]/page.tsx`)
- **A4**: Inject `PROJECT_ID` into sandbox claims (modify `handlers.go` CreateProject/CreateSession)

### Phase 2: Wire Integration Points (B1, B2)
- **B1**: Document S3-based conversation backup as sufficient; add TODO for Postgres sync
- **B2**: Add `DeleteWorkspace` to S3 client, call it from `DeleteProject` handler

### Phase 3: State Integrity (C2, C3)
- **C2**: Add periodic S3 safety sync goroutine
- **C3**: Add npm dependency caching

### Phase 4: Test Coverage (C1)
Add tests for all untested packages.

### Phase 5: Production Hardening (C4-C9)
- CORS restriction, rate limiting, `/readyz` endpoints, Prometheus metrics
- `go.mod` cleanup, root `main.go` removal/fix, frontend metadata
- LLM proxy provider reuse, secondary backend readiness probe, agent history query filter
- R2 key rotation, S3 env var name standardization

---

## 5. Estimated Effort

| Phase | Tasks | Estimate |
|---|---|---|
| Phase 1: Unblock | 4 bugs (2 code areas) | 1-2 days |
| Phase 2: Wire | 2 integration points | 1 day |
| Phase 3: State | 2 features | 1-2 days |
| Phase 4: Tests | 7 packages | 2-3 days |
| Phase 5: Harden | 8 items | 3-4 days |
| **Total** | | **~8-12 days** |
