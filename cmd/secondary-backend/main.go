package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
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

func main() {
	slog.Info("Starting Secondary Backend...")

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

	s3Bucket := os.Getenv("S3_BUCKET")
	s3Region := os.Getenv("S3_REGION")
	s3Endpoint := os.Getenv("S3_ENDPOINT")
	s3AccessKey := os.Getenv("S3_ACCESS_KEY")
	s3SecretKey := os.Getenv("S3_SECRET_KEY")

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

	// 3. Bootstrap workspace (download S3 backup or scaffold fresh React app)
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	cmdVite, err := agent.Bootstrap(bootCtx, projectID, workspaceDir, s3Client)
	bootCancel()
	if err != nil {
		slog.Error("Failed to bootstrap workspace", "error", err)
	}

	// 4. Initialize local SQLite Database inside workspace
	dbDir := filepath.Join(workspaceDir, ".amiable")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		log.Fatalf("failed to create database directory: %v", err)
	}

	dbPath := filepath.Join(dbDir, "conversations.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		log.Fatalf("failed to open sqlite database: %v", err)
	}
	defer db.Close()

	if _, err := db.Exec(sqliteSchema); err != nil {
		log.Fatalf("failed to initialize sqlite schema: %v", err)
	}
	slog.Info("SQLite database initialized successfully", "path", dbPath)

	// 5. Initialize WebSockets Server
	wsServer := ws.NewServer()
	wsCtx, wsCancel := context.WithCancel(context.Background())
	defer wsCancel()
	go wsServer.Start(wsCtx)

	// 6. Initialize Tool Registry
	registry := agent.NewRegistry(workspaceDir, wsServer)

	// 7. Initialize LLM Provider Client
	provider, err := llm.NewProvider(llmProviderName, llmAPIKey, llmModel, llmProxyURL, projectID)
	if err != nil {
		log.Fatalf("failed to create LLM provider: %v", err)
	}

	// 8. Register Routes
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

		slog.Info("Running agent loop", "prompt", req.Prompt)
		response, err := agent.RunAgent(r.Context(), projectID, req.Prompt, db, provider, registry, wsServer)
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

	// GET /healthz -> Health Check
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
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

	// 9. Start periodic S3 safety sync (every 5 minutes) to protect against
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

	// Kill Vite dev server if running
	if cmdVite != nil && cmdVite.Process != nil {
		slog.Info("Terminating Vite dev server process...")
		if err := cmdVite.Process.Signal(syscall.SIGTERM); err != nil {
			cmdVite.Process.Kill()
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
		uploadCtx, uploadCancel := context.WithTimeout(context.Background(), 20*time.Second)
		if err := s3Client.UploadWorkspace(uploadCtx, projectID, workspaceDir); err != nil {
			slog.Error("Failed to upload workspace backup to S3/R2 during shutdown", "error", err)
		} else {
			slog.Info("Workspace backup completed successfully")
		}
		uploadCancel()
	}

	slog.Info("Secondary Backend exited cleanly.")
}

// startPeriodicSync launches a background goroutine that uploads the workspace
// to S3 every 5 minutes as a safety net against crashes (OOM kills, node
// evictions) that bypass graceful teardown. Returns a stop function that blocks
// until any in-flight upload completes, preventing a race with the shutdown
// upload.
func startPeriodicSync(workspaceDir, projectID string, s3Client *s3.Client) func() {
	if s3Client == nil {
		return func() {}
	}

	var wg sync.WaitGroup
	ticker := time.NewTicker(5 * time.Minute)
	done := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				ticker.Stop()
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				if err := s3Client.UploadWorkspace(ctx, projectID, workspaceDir); err != nil {
					slog.Error("periodic S3 sync failed", "error", err)
				} else {
					slog.Debug("periodic S3 sync completed", "projectId", projectID)
				}
				cancel()
			}
		}
	}()

	return func() {
		close(done)
		wg.Wait()
	}
}
