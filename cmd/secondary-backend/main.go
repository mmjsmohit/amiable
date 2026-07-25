package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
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
	vite *agent.ViteServer
}

func main() {
	slog.Info("Starting Secondary Backend...")

	// ready gates /healthz and /readyz. It stays false until bootstrap has
	// fully succeeded, so the Sandbox Router (and the kubelet readiness probe)
	// will not send preview or agent traffic to a sandbox whose Vite dev server
	// and workspace are not up yet. Only ever set to true, and only by the
	// bootstrap goroutine below.
	var ready atomic.Bool

	// bootstrapped latches true the moment the workspace has been successfully
	// rehydrated or scaffolded, and is never cleared. Every S3 upload is gated
	// on it: DownloadWorkspace extracts straight into the live workspace
	// directory, so a restore that fails midway leaves a partial tree behind,
	// and uploading that would overwrite the last good remote copy with it.
	// This is deliberately separate from `ready`, which drops back to false if
	// the dev server later dies -- by then the workspace holds real user work
	// that must still be backed up.
	var bootstrapped atomic.Bool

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
	bootCtx, bootCancel := context.WithCancel(context.Background())
	defer bootCancel()

	// bootFailed asks main to shut the process down once the sandbox can no
	// longer be made serviceable: bootstrap exhausted its retries, or the dev
	// server died afterwards. Liveness deliberately stays 200 during bootstrap
	// so a slow rehydrate cannot crash-loop the pod, which means nothing else
	// would ever replace a permanently wedged sandbox.
	bootFailed := make(chan struct{})

	bootDone := make(chan struct{})

	// Hard deadline for the whole bootstrap phase; see bootstrapWatchdog.
	watchdog := time.AfterFunc(bootstrapWatchdog, func() {
		if bootstrapped.Load() {
			return // bootstrap finished, nothing to police
		}
		slog.Error("Bootstrap exceeded its hard deadline and is presumed stuck; exiting so Kubernetes replaces the pod",
			"deadline", bootstrapWatchdog)
		// Exit directly rather than via bootFailed: the point of the watchdog
		// is that bootstrap is wedged in uninterruptible work, so the orderly
		// teardown path may never make progress either. Nothing is uploaded,
		// which is correct -- the workspace was never fully restored.
		os.Exit(1)
	})

	go func() {
		defer close(bootDone)
		defer watchdog.Stop()

		res, err := retryBootstrap(bootCtx, func(attemptCtx context.Context) (*bootstrapResult, error) {
			return bootstrapWorkspace(attemptCtx, projectID, workspaceDir, s3Client)
		})
		if err != nil {
			if bootCtx.Err() != nil {
				// Cancelled by teardown, not a real failure.
				return
			}
			slog.Error("Bootstrap failed after all retries; exiting so Kubernetes replaces the pod", "error", err)
			close(bootFailed)
			return
		}

		resources.Store(res)
		bootstrapped.Store(true)
		ready.Store(true)
		slog.Info("Bootstrap complete, sandbox is ready to serve traffic", "projectId", projectID)

		// Keep watching the dev server. Without it the sandbox can no longer
		// serve previews, so drop out of readiness immediately (rather than
		// reporting 200 indefinitely) and then exit so Kubernetes replaces the
		// pod: staying alive but permanently unready is the same wedged state
		// that bounded bootstrap retries exist to avoid.
		select {
		case err := <-res.vite.Exited():
			ready.Store(false)
			slog.Error("Vite dev server exited; sandbox is no longer ready", "error", err)
			close(bootFailed)
		case <-bootCtx.Done():
		}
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
	syncStop := startPeriodicSync(workspaceDir, projectID, s3Client, bootstrapped.Load)

	// Block until a signal is received, or the sandbox declares itself
	// unserviceable. Teardown runs either way, but the final upload is gated on
	// bootstrap having succeeded (see `bootstrapped`).
	exitNonZero := false
	select {
	case sig := <-shutdownSig:
		slog.Info("Received shutdown signal", "signal", sig)
	case <-bootFailed:
		slog.Error("Shutting down: the sandbox can no longer be made serviceable")
		exitNonZero = true
	}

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
		slog.Info("Terminating Vite dev server process...")
		res.vite.Stop()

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
	switch {
	case s3Client == nil:
	case !bootstrapped.Load():
		// The workspace was never fully restored, so it may be a partial
		// extraction. Uploading it would replace the last valid remote copy
		// with a broken one and lose the user's project.
		slog.Error("Skipping workspace backup: bootstrap never completed, so the local workspace is not trustworthy",
			"projectId", projectID)
	default:
		slog.Info("Uploading workspace backup to S3/R2...", "projectId", projectID)
		syncWorkspace(s3Client, projectID, workspaceDir)
	}

	if exitNonZero {
		// Exit non-zero so the kubelet restarts the container and the sandbox
		// gets a fresh attempt, rather than lingering permanently NOT READY.
		slog.Error("Secondary Backend exiting non-zero after an unrecoverable failure.")
		os.Exit(1)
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

// bootstrapWatchdog is the hard ceiling on the whole bootstrap phase. The
// per-attempt context deadline is cooperative -- it only stops work that
// observes the context -- so a filesystem operation that blocks (a stuck mount,
// an enormous node_modules tree) could otherwise sit past every deadline with
// liveness still answering 200 and readiness stuck at 503, which is exactly the
// permanently-unready state bounded retries exist to prevent. The watchdog is
// set above the cooperative worst case (570s) so it only fires when that bound
// has genuinely been breached.
const bootstrapWatchdog = 12 * time.Minute

// Worst-case bootstrap is bootstrapAttempts * bootstrapAttemptTimeout plus the
// accumulated backoff: 3*180s + 10s + 20s = 570s. The readiness probe in
// deployments/k8s/sandbox-template.yaml is sized to cover that window
// (periodSeconds 5 * failureThreshold 120 = 600s) so the two budgets tell the
// same story; shortening either one means revisiting the other.
const (
	// bootstrapAttempts bounds how many times a failing bootstrap is retried
	// before the process gives up and exits.
	bootstrapAttempts = 3
	// bootstrapAttemptTimeout bounds a single attempt; an S3 rehydrate plus a
	// cold npm install is the slow case.
	bootstrapAttemptTimeout = 3 * time.Minute
)

// bootstrapRetryBackoff is the delay before the first retry; it doubles after
// each further failure. A variable so tests can shorten it.
var bootstrapRetryBackoff = 10 * time.Second

// retryBootstrap runs attempt with bounded retries and exponential backoff.
// Bootstrap depends on S3 and the npm registry, so a transient failure is
// common and must not permanently wedge the sandbox; a failure that survives
// every attempt is treated as terminal by the caller. attempt is a parameter
// rather than a direct bootstrapWorkspace call so the retry policy can be
// exercised without S3 or npm.
func retryBootstrap(ctx context.Context, attempt func(context.Context) (*bootstrapResult, error)) (*bootstrapResult, error) {
	backoff := bootstrapRetryBackoff

	var err error
	for i := 1; i <= bootstrapAttempts; i++ {
		var res *bootstrapResult
		res, err = func() (*bootstrapResult, error) {
			attemptCtx, cancel := context.WithTimeout(ctx, bootstrapAttemptTimeout)
			defer cancel()
			return attempt(attemptCtx)
		}()
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// A deterministic failure (unusable workspace, broken dev script) will
		// fail identically on every attempt. Give up now so the pod is replaced
		// promptly instead of sitting NOT READY through the whole retry budget.
		if errors.Is(err, agent.ErrTerminal) {
			return nil, fmt.Errorf("bootstrap failed with an unrecoverable error: %w", err)
		}

		if i == bootstrapAttempts {
			break
		}

		slog.Error("Bootstrap attempt failed, retrying",
			"attempt", i, "of", bootstrapAttempts, "retryIn", backoff, "error", err)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		backoff *= 2
	}

	return nil, fmt.Errorf("bootstrap failed after %d attempts: %w", bootstrapAttempts, err)
}

// bootstrapWorkspace performs the slow, failure-prone workspace setup:
// rehydrating (or scaffolding) the project, starting the Vite dev server, and
// opening the conversation database that lives inside the workspace. It returns
// only once every one of those steps has succeeded, so a non-nil result means
// the sandbox is genuinely serviceable.
func bootstrapWorkspace(ctx context.Context, projectID, workspaceDir string, s3Client *s3.Client) (*bootstrapResult, error) {
	vite, err := agent.Bootstrap(ctx, projectID, workspaceDir, s3Client)
	if err != nil {
		return nil, fmt.Errorf("bootstrap workspace: %w", err)
	}

	// The database lives under the workspace so that it is captured by the S3
	// workspace tarball; it can only be opened after Bootstrap has populated
	// that directory.
	// agent.Bootstrap has already started Vite by this point, and it is not tied
	// to ctx, so any failure below must tear it down rather than leak a dev
	// server into a sandbox that will never report ready.
	db, err := openConversationDB(workspaceDir)
	if err != nil {
		vite.Stop()
		return nil, err
	}

	return &bootstrapResult{db: db, vite: vite}, nil
}

// openConversationDB creates the workspace-local database directory and opens
// the conversation database with its schema applied.
func openConversationDB(workspaceDir string) (*sql.DB, error) {
	dbDir := filepath.Join(workspaceDir, ".amiable")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	dbPath := filepath.Join(dbDir, "conversations.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	if _, err := db.Exec(sqliteSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize sqlite schema: %w", err)
	}
	slog.Info("SQLite database initialized successfully", "path", dbPath)

	return db, nil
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

const s3UploadTimeout = 20 * time.Second

// periodicSyncInterval is how often the workspace is opportunistically backed
// up. A variable so tests can shorten it.
var periodicSyncInterval = 5 * time.Minute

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
// startPeriodicSync uploads the workspace on a timer to protect against pod
// crashes that bypass graceful teardown. bootstrapped reports whether the
// workspace is a complete, trustworthy tree; the sync skips its upload while it
// is not, since the timer can otherwise fire during a slow or failing bootstrap
// and publish a half-extracted workspace.
func startPeriodicSync(workspaceDir, projectID string, s3Client *s3.Client, bootstrapped func() bool) func() {
	if s3Client == nil {
		return func() {}
	}
	return runPeriodicSync(bootstrapped, func() {
		syncWorkspace(s3Client, projectID, workspaceDir)
	})
}

// runPeriodicSync ticks until stopped, invoking sync only while bootstrapped
// reports true. Split out from startPeriodicSync so the gating can be tested
// without a live S3 client. The returned stop function waits for an in-flight
// sync to finish, so the shutdown upload cannot race a periodic one against the
// same S3 key.
func runPeriodicSync(bootstrapped func() bool, sync func()) func() {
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
				if !bootstrapped() {
					slog.Info("Skipping periodic S3 sync: workspace bootstrap has not completed")
					continue
				}
				sync()
			}
		}
	}()

	return func() {
		close(done)
		<-stopped
	}
}
