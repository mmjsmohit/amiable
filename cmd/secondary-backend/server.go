package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mmjsmohit/amiable/internal/agent"
	"github.com/mmjsmohit/amiable/internal/llm"
	"github.com/mmjsmohit/amiable/internal/ws"
)

// bootstrapTimeout bounds a single workspace bootstrap (S3 rehydrate or fresh
// scaffold plus npm install). It matches the readiness budget documented in
// deployments/k8s/base/sandbox-template.yaml.
const bootstrapTimeout = 5 * time.Minute

// projectIDPattern is what a bound project ID is allowed to look like. The
// value ends up in S3 object keys and in log lines, so path separators and
// whitespace are rejected rather than sanitized.
var projectIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

var (
	// errInvalidProjectID is a 400: the caller sent no or an unusable project ID.
	errInvalidProjectID = errors.New("invalid project id")
	// errAlreadyBound is a 409: this sandbox already serves a different project.
	// Sandboxes are single-tenant, so re-pointing one at another project would
	// mix two workspaces on the same volume.
	errAlreadyBound = errors.New("sandbox already bound to another project")
)

// bindOutcome distinguishes the first bind (which starts bootstrap) from an
// idempotent repeat of the same bind.
type bindOutcome int

const (
	// bindStarted means this call assigned the project and kicked off bootstrap.
	bindStarted bindOutcome = iota
	// bindAlreadyBound means the sandbox was already bound to the same project;
	// bootstrap is either in flight or already finished.
	bindAlreadyBound
)

// agentServer holds the per-sandbox state that used to be derived from
// PROJECT_ID at process start.
//
// A warm-pool sandbox boots *unbound*: it has no project, no workspace and no
// Vite dev server, and it must still pass its readiness probe so the warm pool
// reports ready replicas (a SandboxClaim can only adopt a Ready pool member).
// The project arrives later via POST /api/v1/project, which is what triggers
// bootstrap. PROJECT_ID is still honoured at startup as a local/dev shortcut
// that binds immediately.
type agentServer struct {
	workspaceDir string
	wsServer     *ws.Server
	registry     *agent.Registry

	// newProvider builds the LLM provider for a project. It is only called once
	// a project is known, because the proxy provider stamps every request with
	// X-Project-ID.
	newProvider func(projectID string) (llm.Provider, error)

	// bootstrapFn performs the slow, failure-prone workspace setup. Injected so
	// tests can bind a project without npm.
	bootstrapFn func(ctx context.Context, projectID string) (*bootstrapResult, error)

	// startSyncFn starts the periodic S3 safety sync for a bound project and
	// returns its stop function. Injected for the same reason.
	startSyncFn func(projectID string) func()

	// bootstrapCtx is cancelled on shutdown so an in-flight bootstrap cannot
	// keep writing to the workspace while it is being tarred up.
	bootstrapCtx context.Context
	bootstrapWG  sync.WaitGroup

	// resources is written once per successful bootstrap and read by request
	// handlers, so it must be accessed atomically. nil means the workspace is
	// not serviceable yet (unbound, bootstrapping, or bootstrap failed).
	resources atomic.Pointer[bootstrapResult]

	mu           sync.RWMutex
	projectID    string       // "" until a project is bound
	provider     llm.Provider // nil until a project is bound
	stopSync     func()       // nil until bootstrap succeeded
	bootstrapErr string       // last bootstrap failure, surfaced by /api/v1/status
}

// newAgentServer wires an unbound sandbox agent. bootstrapCtx must outlive
// every bind and is cancelled by the caller during shutdown.
func newAgentServer(
	bootstrapCtx context.Context,
	workspaceDir string,
	wsServer *ws.Server,
	registry *agent.Registry,
	newProvider func(projectID string) (llm.Provider, error),
	bootstrapFn func(ctx context.Context, projectID string) (*bootstrapResult, error),
	startSyncFn func(projectID string) func(),
) *agentServer {
	return &agentServer{
		workspaceDir: workspaceDir,
		wsServer:     wsServer,
		registry:     registry,
		newProvider:  newProvider,
		bootstrapFn:  bootstrapFn,
		startSyncFn:  startSyncFn,
		bootstrapCtx: bootstrapCtx,
	}
}

// boundProject returns the currently bound project ID ("" when unbound) and the
// provider built for it.
func (s *agentServer) boundProject() (string, llm.Provider) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.projectID, s.provider
}

// workspaceReady reports whether bootstrap has completed for the bound project,
// which is the only state in which the workspace, its conversation database and
// the Vite dev server can be served.
func (s *agentServer) workspaceReady() bool {
	return s.resources.Load() != nil
}

// Bind assigns projectID to this sandbox and starts the workspace bootstrap in
// the background. It returns as soon as the assignment is recorded: bootstrap
// can take minutes, so the caller (the primary backend, inside an HTTP request)
// must not wait for it.
func (s *agentServer) Bind(projectID string) (bindOutcome, error) {
	if !projectIDPattern.MatchString(projectID) {
		return 0, fmt.Errorf("%w: %q", errInvalidProjectID, projectID)
	}

	s.mu.Lock()
	if s.projectID != "" {
		bound := s.projectID
		s.mu.Unlock()
		if bound == projectID {
			// Idempotent retry (the primary backend may re-issue the bind).
			return bindAlreadyBound, nil
		}
		return 0, fmt.Errorf("%w: bound to %q", errAlreadyBound, bound)
	}

	provider, err := s.newProvider(projectID)
	if err != nil {
		s.mu.Unlock()
		return 0, fmt.Errorf("failed to create LLM provider: %w", err)
	}

	s.projectID = projectID
	s.provider = provider
	s.bootstrapErr = ""
	s.mu.Unlock()

	s.startBootstrap(projectID)
	return bindStarted, nil
}

// startBootstrap runs the workspace bootstrap for projectID in the background.
//
// On success the workspace becomes serviceable and the periodic S3 sync starts.
// On failure the binding is released so the project can be bound again (to this
// sandbox or, after the claim is recreated, to another one) instead of the
// sandbox being stuck holding a project it never bootstrapped. The process
// deliberately stays up and keeps reporting an unbootstrapped workspace rather
// than crash-looping.
func (s *agentServer) startBootstrap(projectID string) {
	s.bootstrapWG.Add(1)
	go func() {
		defer s.bootstrapWG.Done()

		ctx, cancel := context.WithTimeout(s.bootstrapCtx, bootstrapTimeout)
		defer cancel()

		res, err := s.bootstrapFn(ctx, projectID)
		if err != nil {
			slog.Error("Failed to bootstrap workspace; releasing project binding so it can be retried",
				"projectId", projectID, "error", err)
			s.mu.Lock()
			// Only release if nothing else re-bound in the meantime.
			if s.projectID == projectID {
				s.projectID = ""
				s.provider = nil
			}
			s.bootstrapErr = err.Error()
			s.mu.Unlock()
			return
		}

		s.resources.Store(res)

		stop := s.startSyncFn(projectID)
		s.mu.Lock()
		s.stopSync = stop
		s.mu.Unlock()

		slog.Info("Bootstrap complete, workspace is ready to serve traffic", "projectId", projectID)
	}()
}

// Shutdown stops the periodic sync, waits for any in-flight bootstrap, and
// tears down the Vite dev server and conversation database. It returns the
// bound project ID and whether a workspace exists worth backing up to S3.
func (s *agentServer) Shutdown() (projectID string, backup bool) {
	s.mu.Lock()
	stop := s.stopSync
	s.stopSync = nil
	projectID = s.projectID
	s.mu.Unlock()

	if stop != nil {
		stop()
	}

	// The caller cancels bootstrapCtx before calling Shutdown, so this only
	// waits for the goroutine to notice.
	s.bootstrapWG.Wait()

	res := s.resources.Load()
	if res == nil {
		return projectID, false
	}

	if res.vite != nil && res.vite.Process != nil {
		slog.Info("Terminating Vite dev server process...")
		if err := res.vite.Process.Signal(syscall.SIGTERM); err != nil {
			res.vite.Process.Kill()
		}
	}

	// Close the SQLite handle before the workspace is tarred up, so the backup
	// captures a fully flushed database file.
	if res.db != nil {
		if err := res.db.Close(); err != nil {
			slog.Error("failed to close conversation database", "error", err)
		}
	}

	return projectID, projectID != ""
}

// routes registers the agent API. The server starts listening immediately, even
// while unbound, so callers get an HTTP status instead of connection-refused.
func (s *agentServer) routes() *http.ServeMux {
	mux := http.NewServeMux()

	// POST /api/v1/project -> bind this sandbox to a project.
	//
	// This is how a warm-pool sandbox learns which project it serves. It
	// replaces injecting PROJECT_ID through SandboxClaim.Spec.Env, which made
	// the agent-sandbox controller bypass warm-pool adoption entirely and
	// cold-create a Sandbox (and a brand new PVC) for every project.
	mux.HandleFunc("POST /api/v1/project", s.handleBindProject)

	// GET /api/v1/project -> current binding, for debugging and for callers
	// that want to poll until the workspace is serviceable.
	mux.HandleFunc("GET /api/v1/project", func(w http.ResponseWriter, r *http.Request) {
		s.writeBindingState(w, http.StatusOK)
	})

	// POST /api/v1/conversation -> Execute Agent Loop
	mux.HandleFunc("POST /api/v1/conversation", s.handleConversation)

	// GET /api/v1/files -> List file tree
	mux.HandleFunc("GET /api/v1/files", func(w http.ResponseWriter, r *http.Request) {
		if !s.requireWorkspace(w) {
			return
		}
		tool, err := s.registry.Execute(r.Context(), "list_files", json.RawMessage("{}"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(tool))
	})

	// GET /api/v1/files/{path...} -> Read file
	mux.HandleFunc("GET /api/v1/files/{path...}", func(w http.ResponseWriter, r *http.Request) {
		if !s.requireWorkspace(w) {
			return
		}
		filePath := r.PathValue("path")
		args, _ := json.Marshal(map[string]string{"path": filePath})
		content, err := s.registry.Execute(r.Context(), "read_file", args)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte(content))
	})

	// GET /api/v1/ws -> Upgrade WebSockets
	mux.HandleFunc("GET /api/v1/ws", s.wsServer.HandleConnection)

	// POST /api/v1/heartbeat -> Local heartbeat placeholder
	mux.HandleFunc("POST /api/v1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})

	// GET /api/v1/status -> binding, workspace state and uptime. Also the
	// liveness probe target: it only proves the HTTP server answers, so a slow
	// or failed bootstrap never crash-loops the pod.
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)

	// GET /healthz and GET /readyz -> process-level health.
	//
	// These deliberately do NOT wait for a project or for bootstrap. /readyz is
	// the kubelet readiness probe, and a warm-pool Sandbox has to become Ready
	// *before* a SandboxClaim can adopt it — gating pod readiness on a bound
	// project would leave the pool with zero ready replicas forever and force a
	// cold start (plus a new block-storage volume) for every project.
	//
	// Workspace serviceability is a separate signal: /workspacez, plus a 503
	// from every workspace-backed endpoint until bootstrap completes.
	mux.HandleFunc("GET /healthz", writeProcessHealth)
	mux.HandleFunc("GET /readyz", writeProcessHealth)

	// GET /workspacez -> workspace readiness: 200 only once the bound project's
	// workspace has been rehydrated/scaffolded and Vite is up.
	mux.HandleFunc("GET /workspacez", func(w http.ResponseWriter, r *http.Request) {
		writeReadiness(w, s.workspaceReady())
	})

	return mux
}

// handleBindProject implements POST /api/v1/project.
func (s *agentServer) handleBindProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	outcome, err := s.Bind(req.ProjectID)
	switch {
	case errors.Is(err, errInvalidProjectID):
		writeJSONError(w, http.StatusBadRequest, "project_id is required and must match [A-Za-z0-9._-]{1,128}")
		return
	case errors.Is(err, errAlreadyBound):
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		slog.Error("failed to bind project", "projectId", req.ProjectID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if outcome == bindStarted {
		slog.Info("Sandbox bound to project, bootstrapping workspace", "projectId", req.ProjectID)
		// 202: the binding is recorded, bootstrap continues in the background.
		s.writeBindingState(w, http.StatusAccepted)
		return
	}

	s.writeBindingState(w, http.StatusOK)
}

// handleConversation implements POST /api/v1/conversation.
func (s *agentServer) handleConversation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Prompt == "" {
		writeJSONError(w, http.StatusBadRequest, "prompt is required")
		return
	}

	res := s.resources.Load()
	projectID, provider := s.boundProject()
	if res == nil || projectID == "" || provider == nil {
		// Unbound or still bootstrapping, so the workspace and its conversation
		// database do not exist yet.
		s.writeWorkspaceUnavailable(w)
		return
	}

	slog.Info("Running agent loop", "projectId", projectID, "prompt", req.Prompt)
	response, err := agent.RunAgent(r.Context(), projectID, req.Prompt, res.db, provider, s.registry, s.wsServer)
	if err != nil {
		slog.Error("Agent execution failed", "error", err)
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"response": response})
}

// handleStatus implements GET /api/v1/status.
func (s *agentServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	projectID := s.projectID
	bootstrapErr := s.bootstrapErr
	s.mu.RUnlock()

	body := map[string]any{
		"project_id":      projectID,
		"bound":           projectID != "",
		"workspace_ready": s.workspaceReady(),
		"uptime":          time.Now().Unix(),
	}
	if bootstrapErr != "" {
		body["bootstrap_error"] = bootstrapErr
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

// requireWorkspace rejects requests that need a bootstrapped workspace with a
// 503, reporting true when the caller may proceed.
func (s *agentServer) requireWorkspace(w http.ResponseWriter) bool {
	if s.workspaceReady() {
		return true
	}
	s.writeWorkspaceUnavailable(w)
	return false
}

func (s *agentServer) writeWorkspaceUnavailable(w http.ResponseWriter) {
	projectID, _ := s.boundProject()
	msg := "sandbox is not bound to a project yet"
	if projectID != "" {
		msg = "sandbox is still bootstrapping"
	}
	w.Header().Set("Retry-After", "5")
	writeJSONError(w, http.StatusServiceUnavailable, msg)
}

// writeBindingState renders the shared bind response body.
func (s *agentServer) writeBindingState(w http.ResponseWriter, status int) {
	projectID, _ := s.boundProject()
	state := "unbound"
	switch {
	case projectID == "":
	case s.workspaceReady():
		state = "ready"
	default:
		state = "bootstrapping"
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"project_id":      projectID,
		"status":          state,
		"workspace_ready": s.workspaceReady(),
	})
}

// writeJSONError writes a JSON-encoded error response.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// writeProcessHealth answers /healthz and /readyz: reaching this handler means
// the HTTP server is up, which is all pod-level readiness may depend on.
func writeProcessHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

// writeReadiness renders the workspace-readiness body used by /workspacez: 200
// once bootstrap has completed for the bound project, 503 with a Retry-After
// hint while it is still in progress (or has failed, or no project is bound).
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
