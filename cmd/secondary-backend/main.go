package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mmjsmohit/amiable/internal/agent"
	"github.com/mmjsmohit/amiable/internal/llm"
	"github.com/mmjsmohit/amiable/internal/s3"
	"github.com/mmjsmohit/amiable/internal/ws"
	_ "modernc.org/sqlite"
)

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS conversation_history (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    type TEXT NOT NULL CHECK(type IN ('TOOL_CALL', 'TEXT_MESSAGE')),
    "from" TEXT NOT NULL CHECK("from" IN ('USER', 'ASSISTANT')),
    contents TEXT NOT NULL DEFAULT '',
    hidden INTEGER NOT NULL DEFAULT 0,
    tool_call TEXT CHECK(tool_call IN ('READ_FILE', 'WRITE_FILE', 'DELETE_FILE', 'UPDATE_FILE')),
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
`

// bootstrapResult holds the resources that only come into existence once the
// workspace has been bootstrapped: the SQLite handle (the database file lives
// *inside* the workspace, so it cannot be opened before an S3 rehydrate has
// extracted the tarball over that directory) and the Vite dev-server process.
type bootstrapResult struct {
	db   *sql.DB
	vite *exec.Cmd
}

func main() {
	slog.Info("Starting Secondary Backend...")

	// 1. Read configuration.
	//
	// PROJECT_ID is optional. In production the sandbox starts as an unbound
	// warm-pool member and is told its project later via
	// POST /api/v1/project (see server.go). PROJECT_ID remains supported for
	// local/dev runs and docker-compose style flows, where it simply binds the
	// project immediately at startup.
	projectID := os.Getenv("PROJECT_ID")
	workspaceDir := os.Getenv("WORKSPACE_DIR")
	if workspaceDir == "" {
		workspaceDir = "/workspace"
	}

	// SANDBOX_BIND_SECRET is the shared secret the primary backend signs bind
	// requests with (injected from the amiable-secrets Secret by the
	// SandboxTemplate — deliberately NOT via SandboxClaim.Spec.Env, which would
	// make the controller bypass warm-pool adoption). Unset means every remote
	// bind is rejected: this endpoint sits behind the unauthenticated Sandbox
	// Router, so failing closed is the only safe default.
	bindSecret := os.Getenv("SANDBOX_BIND_SECRET")
	if bindSecret == "" {
		slog.Warn("SANDBOX_BIND_SECRET is not set; POST /api/v1/project will reject every request. " +
			"Set it (or use PROJECT_ID for local runs) to enable project binding.")
	}

	llmProviderName := os.Getenv("LLM_PROVIDER")
	if llmProviderName == "" {
		llmProviderName = "proxy" // default to central proxy
	}
	llmProxyURL := os.Getenv("LLM_PROXY_URL")
	if llmProxyURL == "" {
		llmProxyURL = "http://llm-proxy-svc.default.svc.cluster.local:8090"
	}
	llmAPIKey := os.Getenv("LLM_API_KEY")
	llmModel := os.Getenv("LLM_MODEL")
	if llmModel == "" {
		llmModel = "gemini-2.5-flash"
	}

	// S3_BUCKET / S3_REGION / S3_ENDPOINT / S3_ACCESS_KEY / S3_SECRET_KEY are the
	// canonical names (they are what sandbox-template.yaml injects). The primary
	// backend's older *_NAME / *_URL / *_ID / *_ACCESS_KEY spellings are accepted
	// as fallbacks so a single env file works for both services.
	s3Bucket := firstEnv("S3_BUCKET", "S3_BUCKET_NAME")
	s3Region := firstEnv("S3_REGION", "S3_REGION_NAME")
	s3Endpoint := firstEnv("S3_ENDPOINT", "S3_ENDPOINT_URL")
	s3AccessKey := firstEnv("S3_ACCESS_KEY", "S3_ACCESS_KEY_ID")
	s3SecretKey := firstEnv("S3_SECRET_KEY", "S3_SECRET_ACCESS_KEY")

	// 2. Initialize S3 client if config is provided
	var s3Client *s3.Client
	if s3Bucket != "" {
		var err error
		s3Client, err = s3.NewClient(context.Background(), s3.Config{
			Bucket:    s3Bucket,
			Region:    s3Region,
			Endpoint:  s3Endpoint,
			AccessKey: s3AccessKey,
			SecretKey: s3SecretKey,
		})
		if err != nil {
			slog.Error("failed to initialize S3 client", "error", err)
		} else {
			slog.Info("S3 client initialized successfully")
		}
	}

	// 3. Initialize WebSockets Server
	wsServer := ws.NewServer()
	wsCtx, wsCancel := context.WithCancel(context.Background())
	defer wsCancel()
	go wsServer.Start(wsCtx)

	// 4. Initialize Tool Registry
	registry := agent.NewRegistry(workspaceDir, wsServer)

	// 5. Build the agent server. It starts unbound: no project, no workspace,
	// no Vite dev server. Bootstrap is triggered by a bind, not by process
	// start, so a warm-pool sandbox can pass its readiness probe (and therefore
	// be adopted by a SandboxClaim) before it knows which project it serves.
	bootstrapCtx, bootstrapCancel := context.WithCancel(context.Background())
	defer bootstrapCancel()

	srv := newAgentServer(
		bootstrapCtx,
		bindSecret,
		wsServer,
		registry,
		func(pid string) (llm.Provider, error) {
			return llm.NewProvider(llmProviderName, llmAPIKey, llmModel, llmProxyURL, pid)
		},
		func(ctx context.Context, pid string) (*bootstrapResult, error) {
			return bootstrapWorkspace(ctx, pid, workspaceDir, s3Client)
		},
		func(pid string) func() {
			return startPeriodicSync(workspaceDir, pid, s3Client)
		},
	)

	// 6. Local/dev shortcut: bind immediately when PROJECT_ID is set, which
	// reproduces the pre-bind behaviour of running this binary standalone.
	if projectID != "" {
		if _, err := srv.Bind(projectID); err != nil {
			log.Fatalf("failed to bind PROJECT_ID %q: %v", projectID, err)
		}
		slog.Info("Bound project from PROJECT_ID environment variable", "projectId", projectID)
	} else {
		slog.Info("No PROJECT_ID set; waiting for POST /api/v1/project to bind a project")
	}

	// 7. Serve. The HTTP server must be listening immediately so /healthz and
	// /readyz answer 200 (the pod is up) and the workspace-backed endpoints
	// answer 503 rather than connection-refused while unbound or bootstrapping.
	server := &http.Server{
		Addr:    ":5000",
		Handler: srv.routes(),
	}

	shutdownSig := make(chan os.Signal, 1)
	signal.Notify(shutdownSig, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		slog.Info("Secondary Backend listening on :5000")
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Could not start listening on :5000: %v", err)
		}
	}()

	// Block until a signal is received
	sig := <-shutdownSig
	slog.Info("Received shutdown signal", "signal", sig)

	// Graceful teardown (default 30 seconds timeout)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		slog.Error("Server forced to shutdown", "error", err)
	}

	// Stop an in-flight bootstrap before tearing resources down, so it cannot
	// start Vite or write to the workspace during teardown.
	bootstrapCancel()
	boundProject, backup := srv.Shutdown()

	// Backup workspace to S3
	// NOTE: Conversation history (SQLite conversations.db) is preserved inside
	// the workspace tarball, so the agent retains full context across
	// suspend/resume cycles. Conversation data is NOT synced to Postgres yet.
	// TODO(phase-9): Add POST /api/v1/projects/{id}/conversations/sync endpoint
	// for production-grade conversation visibility from the Primary Backend.
	if s3Client != nil && backup {
		slog.Info("Uploading workspace backup to S3/R2...", "projectId", boundProject)
		syncWorkspace(s3Client, boundProject, workspaceDir)
	}

	slog.Info("Secondary Backend exited cleanly.")
}

// firstEnv returns the value of the first non-empty variable in keys, which are
// listed in order of preference, or "" if none is set.
func firstEnv(keys ...string) string {
	for _, key := range keys {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

// bootstrapWorkspace performs the slow, failure-prone workspace setup:
// rehydrating (or scaffolding) the project, starting the Vite dev server, and
// opening the conversation database that lives inside the workspace. It returns
// only once every one of those steps has succeeded, so a non-nil result means
// the sandbox is genuinely serviceable.
func bootstrapWorkspace(ctx context.Context, projectID, workspaceDir string, s3Client *s3.Client) (*bootstrapResult, error) {
	cmdVite, err := agent.Bootstrap(ctx, projectID, workspaceDir, s3Client)
	if err != nil {
		return nil, fmt.Errorf("bootstrap workspace: %w", err)
	}

	// The database lives under the workspace so that it is captured by the S3
	// workspace tarball; it can only be opened after Bootstrap has populated
	// that directory.
	// agent.Bootstrap has already started Vite by this point, and it is not tied
	// to ctx, so any failure below must tear it down rather than leak a dev
	// server into a sandbox whose workspace will never report ready.
	killVite := func() {
		if cmdVite == nil || cmdVite.Process == nil {
			return
		}
		if err := cmdVite.Process.Signal(syscall.SIGTERM); err != nil {
			cmdVite.Process.Kill()
		}
	}

	dbDir := filepath.Join(workspaceDir, ".amiable")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		killVite()
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	dbPath := filepath.Join(dbDir, "conversations.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		killVite()
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	if _, err := db.Exec(sqliteSchema); err != nil {
		db.Close()
		killVite()
		return nil, fmt.Errorf("initialize sqlite schema: %w", err)
	}
	slog.Info("SQLite database initialized successfully", "path", dbPath)

	return &bootstrapResult{db: db, vite: cmdVite}, nil
}

const (
	periodicSyncInterval = 5 * time.Minute
	s3UploadTimeout      = 20 * time.Second
)

// syncWorkspace uploads the workspace to S3 with a bounded timeout, logging
// the outcome. Shared by the periodic sync and the shutdown path.
func syncWorkspace(s3Client *s3.Client, projectID, workspaceDir string) {
	ctx, cancel := context.WithTimeout(context.Background(), s3UploadTimeout)
	defer cancel()

	if err := s3Client.UploadWorkspace(ctx, projectID, workspaceDir); err != nil {
		slog.Error("S3 workspace sync failed", "projectId", projectID, "error", err)
		return
	}
	slog.Info("S3 workspace sync completed", "projectId", projectID)
}

// startPeriodicSync launches a background goroutine that uploads the workspace
// to S3 periodically as a safety net against crashes (OOM kills, node
// evictions) that bypass graceful teardown. The returned stop function blocks
// until any in-flight upload completes, preventing a race with the shutdown
// upload.
func startPeriodicSync(workspaceDir, projectID string, s3Client *s3.Client) func() {
	if s3Client == nil {
		return func() {}
	}

	done := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)
		ticker := time.NewTicker(periodicSyncInterval)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				syncWorkspace(s3Client, projectID, workspaceDir)
			}
		}
	}()

	return func() {
		close(done)
		<-stopped
	}
}
