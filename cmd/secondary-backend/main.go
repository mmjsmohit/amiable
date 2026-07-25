package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync/atomic"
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

	// ready gates /healthz and /readyz. It stays false until bootstrap has
	// fully succeeded, so the Sandbox Router (and the kubelet readiness probe)
	// will not send preview or agent traffic to a sandbox whose Vite dev server
	// and workspace are not up yet. Only ever set to true, and only by the
	// bootstrap goroutine below.
	var ready atomic.Bool

	// resources is written once by the bootstrap goroutine and read by request
	// handlers and the teardown path, so it must be accessed atomically. A nil
	// value means bootstrap has not completed.
	var resources atomic.Pointer[bootstrapResult]

	// 1. Read configuration
	projectID := os.Getenv("PROJECT_ID")
	if projectID == "" {
		projectID = "default-project"
	}
	workspaceDir := os.Getenv("WORKSPACE_DIR")
	if workspaceDir == "" {
		workspaceDir = "/workspace"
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

	// 3. Bootstrap the workspace and open its SQLite database in the background.
	// This is deliberately asynchronous: an S3 rehydrate plus npm install can
	// take minutes, and the HTTP server must already be listening so that
	// /healthz can answer 503 (not connection-refused) for the whole window.
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer bootCancel()

	bootDone := make(chan struct{})
	go func() {
		defer close(bootDone)

		res, err := bootstrapWorkspace(bootCtx, projectID, workspaceDir, s3Client)
		if err != nil {
			// Deliberately not fatal: the pod stays up and keeps reporting
			// NOT READY so the router routes around it and an operator can
			// inspect the logs, rather than crash-looping.
			slog.Error("Failed to bootstrap workspace; sandbox will stay NOT READY", "error", err)
			return
		}

		resources.Store(res)
		ready.Store(true)
		slog.Info("Bootstrap complete, sandbox is ready to serve traffic", "projectId", projectID)
	}()

	// 4. Initialize WebSockets Server
	wsServer := ws.NewServer()
	wsCtx, wsCancel := context.WithCancel(context.Background())
	defer wsCancel()
	go wsServer.Start(wsCtx)

	// 5. Initialize Tool Registry
	registry := agent.NewRegistry(workspaceDir, wsServer)

	// 6. Initialize LLM Provider Client
	provider, err := llm.NewProvider(llmProviderName, llmAPIKey, llmModel, llmProxyURL, projectID)
	if err != nil {
		log.Fatalf("failed to create LLM provider: %v", err)
	}

	// 7. Register Routes
	mux := http.NewServeMux()

	// POST /api/v1/conversation -> Execute Agent Loop
	mux.HandleFunc("POST /api/v1/conversation", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Prompt string `json:"prompt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
			return
		}
		if req.Prompt == "" {
			http.Error(w, `{"error":"prompt is required"}`, http.StatusBadRequest)
			return
		}

		res := resources.Load()
		if res == nil {
			// Bootstrap has not finished, so the workspace and its conversation
			// database do not exist yet.
			w.Header().Set("Retry-After", "5")
			http.Error(w, `{"error":"sandbox is still bootstrapping"}`, http.StatusServiceUnavailable)
			return
		}

		slog.Info("Running agent loop", "prompt", req.Prompt)
		response, err := agent.RunAgent(r.Context(), projectID, req.Prompt, res.db, provider, registry, wsServer)
		if err != nil {
			slog.Error("Agent execution failed", "error", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"response": response,
		})
	})

	// GET /api/v1/files -> List file tree
	mux.HandleFunc("GET /api/v1/files", func(w http.ResponseWriter, r *http.Request) {
		tool, err := registry.Execute(r.Context(), "list_files", json.RawMessage("{}"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(tool))
	})

	// GET /api/v1/files/{path...} -> Read file
	mux.HandleFunc("GET /api/v1/files/{path...}", func(w http.ResponseWriter, r *http.Request) {
		filePath := r.PathValue("path")
		args, _ := json.Marshal(map[string]string{"path": filePath})
		content, err := registry.Execute(r.Context(), "read_file", args)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte(content))
	})

	// GET /api/v1/ws -> Upgrade WebSockets
	mux.HandleFunc("GET /api/v1/ws", wsServer.HandleConnection)

	// POST /api/v1/heartbeat -> Local heartbeat placeholder
	mux.HandleFunc("POST /api/v1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})

	// GET /api/v1/status -> Uptime and status
	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"project_id": projectID,
			"uptime":     time.Now().Unix(),
		})
	})

	// GET /healthz -> readiness-gated health check.
	//
	// This intentionally reports 503 until bootstrap succeeds. The Sandbox
	// Router and the kubelet readiness probe both use it to decide whether the
	// sandbox can take traffic, and a bare 200 here caused requests to be
	// routed to a pod whose Vite dev server was not listening yet (surfacing as
	// a 502 through the router).
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeReadiness(w, ready.Load())
	})

	// GET /readyz -> same signal as /healthz, under the conventional name.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		writeReadiness(w, ready.Load())
	})

	server := &http.Server{
		Addr:    ":5000",
		Handler: mux,
	}

	shutdownSig := make(chan os.Signal, 1)
	signal.Notify(shutdownSig, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		slog.Info("Secondary Backend listening on :5000")
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Could not start listening on :5000: %v", err)
		}
	}()

	// 8. Start periodic S3 safety sync (every 5 minutes) to protect against
	// pod crashes / OOM kills / node evictions that bypass graceful teardown.
	syncStop := startPeriodicSync(workspaceDir, projectID, s3Client)

	// Block until a signal is received
	sig := <-shutdownSig
	slog.Info("Received shutdown signal", "signal", sig)

	// Stop the periodic sync goroutine before final S3 upload.
	syncStop()

	// Graceful teardown (default 30 seconds timeout)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		slog.Error("Server forced to shutdown", "error", err)
	}

	// Stop an in-flight bootstrap and wait for the goroutine to return, so it
	// cannot start Vite or write to the workspace during teardown.
	bootCancel()
	<-bootDone

	if res := resources.Load(); res != nil {
		// Kill Vite dev server if running
		if res.vite != nil && res.vite.Process != nil {
			slog.Info("Terminating Vite dev server process...")
			if err := res.vite.Process.Signal(syscall.SIGTERM); err != nil {
				res.vite.Process.Kill()
			}
		}

		// Close the SQLite handle before the workspace is tarred up, so the
		// backup captures a fully flushed database file.
		if err := res.db.Close(); err != nil {
			slog.Error("failed to close conversation database", "error", err)
		}
	}

	// Backup workspace to S3
	// NOTE: Conversation history (SQLite conversations.db) is preserved inside
	// the workspace tarball, so the agent retains full context across
	// suspend/resume cycles. Conversation data is NOT synced to Postgres yet.
	// TODO(phase-9): Add POST /api/v1/projects/{id}/conversations/sync endpoint
	// for production-grade conversation visibility from the Primary Backend.
	if s3Client != nil {
		slog.Info("Uploading workspace backup to S3/R2...", "projectId", projectID)
		syncWorkspace(s3Client, projectID, workspaceDir)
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
	// server into a sandbox that will never report ready.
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

// writeReadiness renders the shared response body used by /healthz and /readyz:
// 200 once bootstrap has completed, 503 with a Retry-After hint while it is
// still in progress (or has failed).
func writeReadiness(w http.ResponseWriter, ready bool) {
	if !ready {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("BOOTSTRAPPING"))
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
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
