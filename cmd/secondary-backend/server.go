package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mmjsmohit/amiable/internal/agent"
	"github.com/mmjsmohit/amiable/internal/bindauth"
	"github.com/mmjsmohit/amiable/internal/llm"
	"github.com/mmjsmohit/amiable/internal/ws"
)

const (
	// bootstrapTimeout bounds a single workspace bootstrap attempt (S3 rehydrate
	// or fresh scaffold plus npm install). It matches the readiness budget
	// documented in deployments/k8s/base/sandbox-template.yaml.
	bootstrapTimeout = 5 * time.Minute

	// bootstrapAttempts is how many times bootstrap is tried before the failure
	// is treated as terminal. Most bootstrap failures are transient (an S3 blip,
	// an npm registry hiccup), and retrying in place is far cheaper than
	// reprovisioning a whole sandbox.
	bootstrapAttempts = 3

	// bootstrapRetryDelay is the pause between bootstrap attempts.
	bootstrapRetryDelay = 10 * time.Second

	// maxBindBodyBytes caps the bind payload that is read and signature-checked.
	// The body is a single project ID, so this is generous.
	maxBindBodyBytes = 8 << 10
)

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
	// errNotBound is a 409 on the retry path: there is no reservation to retry.
	errNotBound = errors.New("sandbox is not bound to a project")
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
	wsServer *ws.Server
	registry *agent.Registry

	// bindVerifier authenticates POST /api/v1/project. The endpoint is reachable
	// through the public, unauthenticated Sandbox Router, so reachability alone
	// must not be enough to bind this sandbox to a project. An unconfigured
	// verifier rejects every bind (fail closed).
	bindVerifier *bindauth.Verifier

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

	// retryDelay is the pause between bootstrap attempts. It is a field rather
	// than a bare use of bootstrapRetryDelay so tests can exercise the terminal
	// failure path without waiting out the production backoff.
	retryDelay time.Duration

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
	bindSecret string,
	wsServer *ws.Server,
	registry *agent.Registry,
	newProvider func(projectID string) (llm.Provider, error),
	bootstrapFn func(ctx context.Context, projectID string) (*bootstrapResult, error),
	startSyncFn func(projectID string) func(),
) *agentServer {
	return &agentServer{
		wsServer:     wsServer,
		registry:     registry,
		bindVerifier: bindauth.NewVerifier(bindSecret),
		newProvider:  newProvider,
		bootstrapFn:  bootstrapFn,
		startSyncFn:  startSyncFn,
		retryDelay:   bootstrapRetryDelay,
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
// the background, reporting whether this call is the one that started it (false
// means the sandbox was already bound to the same project, i.e. an idempotent
// repeat). It returns as soon as the assignment is recorded: bootstrap can take
// minutes, so the caller (the primary backend, inside an HTTP request) must not
// wait for it.
func (s *agentServer) Bind(projectID string) (started bool, err error) {
	if !projectIDPattern.MatchString(projectID) {
		return false, fmt.Errorf("%w: %q", errInvalidProjectID, projectID)
	}

	s.mu.Lock()
	if s.projectID != "" {
		bound := s.projectID
		s.mu.Unlock()
		if bound != projectID {
			return false, fmt.Errorf("%w: bound to %q", errAlreadyBound, bound)
		}
		// Already reserved for this project. If its bootstrap failed
		// terminally, re-issuing the bind is the recovery path: retry it for
		// the same project (never a different one, so a half-built workspace
		// cannot leak across projects). Otherwise this is an idempotent repeat.
		return s.Rebind(projectID)
	}

	provider, err := s.newProvider(projectID)
	if err != nil {
		s.mu.Unlock()
		return false, fmt.Errorf("failed to create LLM provider: %w", err)
	}

	s.projectID = projectID
	s.provider = provider
	s.bootstrapErr = ""
	s.mu.Unlock()

	s.startBootstrap(projectID)
	return true, nil
}

// startBootstrap runs the workspace bootstrap for projectID in the background,
// retrying a bounded number of times before declaring the attempt terminal.
//
// On success the workspace becomes serviceable and the periodic S3 sync starts.
//
// On failure the project reservation is KEPT rather than released. Releasing it
// looked tidier but was worse on both counts: nothing re-issued the bind, so the
// session stayed unusable anyway, and an unbound sandbox with a half-populated
// volume could then be bound to a *different* project, which would hand that
// project the remains of another one's workspace. Holding the reservation means
// the volume can only ever be finished for the project it already belongs to,
// and the claim stays attributable so the primary backend can reclaim it.
//
// Transient causes (S3 blip, npm registry flake) are handled here by retrying
// with a backoff. When the retries are exhausted the failure is recorded as
// terminal and published on /api/v1/status as bootstrap_error, which is the
// signal the frontend and the primary backend act on. The process deliberately
// stays up and keeps answering 503 from workspace endpoints rather than
// crash-looping, so the pod remains inspectable.
func (s *agentServer) startBootstrap(projectID string) {
	s.bootstrapWG.Add(1)
	go func() {
		defer s.bootstrapWG.Done()

		var lastErr error
		for attempt := 1; attempt <= bootstrapAttempts; attempt++ {
			if attempt > 1 {
				// Give up early if the process is shutting down.
				select {
				case <-s.bootstrapCtx.Done():
					slog.Info("Abandoning bootstrap retry, shutting down", "projectId", projectID)
					return
				case <-time.After(s.retryDelay):
				}
			}

			res, err := s.runBootstrapAttempt(projectID)
			if err == nil {
				s.resources.Store(res)

				stop := s.startSyncFn(projectID)
				s.mu.Lock()
				s.stopSync = stop
				s.bootstrapErr = ""
				s.mu.Unlock()

				slog.Info("Bootstrap complete, workspace is ready to serve traffic",
					"projectId", projectID, "attempt", attempt)
				return
			}

			lastErr = err
			if s.bootstrapCtx.Err() != nil {
				slog.Info("Bootstrap cancelled by shutdown", "projectId", projectID, "error", err)
				return
			}
			slog.Error("Workspace bootstrap attempt failed",
				"projectId", projectID, "attempt", attempt, "of", bootstrapAttempts, "error", err)
		}

		// Terminal. Keep the binding (see above) and publish the error so the
		// frontend stops polling and the primary backend can reprovision.
		slog.Error("Workspace bootstrap failed permanently; project reservation retained for reclaim",
			"projectId", projectID, "attempts", bootstrapAttempts, "error", lastErr)
		s.mu.Lock()
		if s.projectID == projectID {
			s.bootstrapErr = lastErr.Error()
		}
		s.mu.Unlock()
	}()
}

// runBootstrapAttempt performs one bootstrap attempt under its own timeout.
func (s *agentServer) runBootstrapAttempt(projectID string) (*bootstrapResult, error) {
	ctx, cancel := context.WithTimeout(s.bootstrapCtx, bootstrapTimeout)
	defer cancel()
	return s.bootstrapFn(ctx, projectID)
}

// Rebind retries a terminally failed bootstrap for the project this sandbox is
// already reserved for. It is the recovery entry point: the reservation was kept
// on failure, so a retry can only ever re-run bootstrap for the same project and
// can never expose a half-built workspace to a different one.
//
// It reports whether a retry was started. A sandbox that is already serviceable,
// still bootstrapping, or unbound has nothing to retry.
func (s *agentServer) Rebind(projectID string) (started bool, err error) {
	if !projectIDPattern.MatchString(projectID) {
		return false, fmt.Errorf("%w: %q", errInvalidProjectID, projectID)
	}
	if s.workspaceReady() {
		return false, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.projectID == "" {
		return false, fmt.Errorf("%w: sandbox is not bound", errNotBound)
	}
	if s.projectID != projectID {
		return false, fmt.Errorf("%w: bound to %q", errAlreadyBound, s.projectID)
	}
	if s.bootstrapErr == "" {
		// Still in progress; a second bootstrap would race the first over the
		// same workspace directory.
		return false, nil
	}

	s.bootstrapErr = ""
	s.startBootstrap(projectID)
	return true, nil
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
	//
	// It reports the full binding state, not just a boolean, because a terminal
	// bootstrap failure must not be advertised as "come back in 5 seconds": a
	// client following this endpoint would otherwise poll forever with no way to
	// tell that nothing will ever change.
	mux.HandleFunc("GET /workspacez", func(w http.ResponseWriter, r *http.Request) {
		_, state, bootstrapErr := s.bindingState()
		writeWorkspaceReadiness(w, state, bootstrapErr)
	})

	return mux
}

// handleBindProject implements POST /api/v1/project.
func (s *agentServer) handleBindProject(w http.ResponseWriter, r *http.Request) {
	// Read the body ourselves: the signature covers the exact bytes, so it has
	// to be verified before the payload is trusted enough to decode.
	//
	// Read one byte past the cap so an oversized body is *rejected* rather than
	// silently truncated. io.LimitReader alone does not report that more bytes
	// followed, which would mean the signature only ever covered the prefix that
	// happened to fit — the unsigned tail would be discarded rather than
	// refused, and "the signature covers the exact HTTP entity" would not be
	// true.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBindBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(body) > maxBindBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body is too large")
		return
	}

	// A bind must be routed by the X-Sandbox-* headers, not by subdomain.
	//
	// This is what makes signing the routing triple meaningful. The Sandbox
	// Router picks its target from exactly these headers, so a request that
	// arrives carrying X-Sandbox-ID: N was necessarily delivered to N — signing
	// the header therefore binds the signature to the sandbox that receives it,
	// and replaying it with a different ID fails the signature check below.
	// Subdomain-routed requests arrive with no such header, so their signature
	// would cover an empty ID and could be re-aimed at any sandbox by changing
	// the hostname. Refuse them rather than verify something re-aimable.
	//
	// (This relies on the router being the only ingress to port 5000, which the
	// template's managed NetworkPolicies enforce.)
	routed := bindauth.RequestFromHTTP(r)
	if routed.SandboxID == "" {
		slog.Warn("rejected bind request that was not routed by X-Sandbox-ID", "remoteAddr", r.RemoteAddr)
		writeJSONError(w, http.StatusBadRequest, "bind requests must be routed with the X-Sandbox-ID header")
		return
	}

	// Authenticate. This endpoint is reachable through the public,
	// unauthenticated Sandbox Router, and binding is what decides whose
	// workspace this sandbox downloads from S3 and then serves over its equally
	// unauthenticated file API. A missing secret rejects everything.
	if err := s.bindVerifier.Verify(
		routed,
		r.Header.Get(bindauth.TimestampHeader),
		r.Header.Get(bindauth.SignatureHeader),
		body,
		time.Now(),
	); err != nil {
		// Deliberately vague to the caller; the detail goes to the log.
		slog.Warn("rejected unauthenticated bind request", "remoteAddr", r.RemoteAddr, "error", err)
		if errors.Is(err, bindauth.ErrNoSecret) {
			writeJSONError(w, http.StatusServiceUnavailable, "bind authentication is not configured")
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "bind request authentication failed")
		return
	}

	var req struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	started, err := s.Bind(req.ProjectID)
	switch {
	case errors.Is(err, errInvalidProjectID):
		writeJSONError(w, http.StatusBadRequest, "project_id is required and must match [A-Za-z0-9._-]{1,128}")
		return
	case errors.Is(err, errAlreadyBound), errors.Is(err, errNotBound):
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		slog.Error("failed to bind project", "projectId", req.ProjectID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if started {
		slog.Info("Sandbox bound to project, bootstrapping workspace", "projectId", req.ProjectID)
		// 202: the binding is recorded, bootstrap continues in the background.
		s.writeBindingState(w, http.StatusAccepted)
		return
	}

	s.writeBindingState(w, http.StatusOK)
}

// handleConversation implements POST /api/v1/conversation.
func (s *agentServer) handleConversation(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var req struct {
		Prompt    string `json:"prompt"`
		Stateless bool   `json:"stateless,omitempty"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Prompt == "" {
		writeJSONError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	if req.Stateless {
		if err := s.bindVerifier.Verify(bindauth.RequestFromHTTP(r), r.Header.Get(bindauth.TimestampHeader), r.Header.Get(bindauth.SignatureHeader), body, time.Now()); err != nil {
			writeJSONError(w, http.StatusUnauthorized, "stateless conversation authentication failed")
			return
		}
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
	response, err := agent.RunAgentWithOptions(r.Context(), projectID, req.Prompt, res.db, provider, s.registry, s.wsServer, agent.RunOptions{Stateless: req.Stateless})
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
	projectID, state, bootstrapErr := s.bindingState()

	body := map[string]any{
		"project_id":      projectID,
		"bound":           projectID != "",
		"status":          state,
		"workspace_ready": state == "ready",
		"uptime":          time.Now().Unix(),
	}
	if bootstrapErr != "" {
		// Terminal: bootstrap exhausted its retries. Callers polling for the
		// workspace must stop and surface this instead of waiting forever.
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
	_, state, bootstrapErr := s.bindingState()

	// A terminal bootstrap failure is not a "come back later" condition: no
	// amount of polling will fix it. Report it without Retry-After so clients
	// stop retrying and surface the error.
	if state == "failed" {
		writeJSONError(w, http.StatusServiceUnavailable, "workspace bootstrap failed: "+bootstrapErr)
		return
	}

	msg := "sandbox is not bound to a project yet"
	if state == "bootstrapping" {
		msg = "sandbox is still bootstrapping"
	}
	w.Header().Set("Retry-After", "5")
	writeJSONError(w, http.StatusServiceUnavailable, msg)
}

// bindingState summarises what this sandbox is doing, in the vocabulary callers
// poll on: "unbound", "bootstrapping", "ready", or "failed" (bootstrap gave up
// after its retries, so polling will never succeed and the caller should
// reprovision or retry explicitly).
func (s *agentServer) bindingState() (projectID, state, bootstrapErr string) {
	s.mu.RLock()
	projectID = s.projectID
	bootstrapErr = s.bootstrapErr
	s.mu.RUnlock()

	switch {
	case s.workspaceReady():
		state = "ready"
	case projectID == "":
		state = "unbound"
	case bootstrapErr != "":
		state = "failed"
	default:
		state = "bootstrapping"
	}
	return projectID, state, bootstrapErr
}

// writeBindingState renders the shared bind response body.
func (s *agentServer) writeBindingState(w http.ResponseWriter, status int) {
	projectID, state, bootstrapErr := s.bindingState()

	body := map[string]any{
		"project_id":      projectID,
		"status":          state,
		"workspace_ready": state == "ready",
	}
	if bootstrapErr != "" {
		body["bootstrap_error"] = bootstrapErr
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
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

// writeWorkspaceReadiness renders the body used by /workspacez, given the
// binding state from bindingState:
//
//	ready         -> 200 OK
//	failed        -> 503 FAILED, deliberately WITHOUT Retry-After
//	otherwise     -> 503 BOOTSTRAPPING with Retry-After: 5
//
// The "failed" case is the point of taking a state rather than a boolean.
// Bootstrap has exhausted its retries, so no amount of further polling will
// change the answer; telling the client to retry every 5 seconds would leave it
// spinning forever with no way to distinguish "not yet" from "never". The body
// names the failure so an operator (or the deploy smoke test) can see why
// without a second request.
func writeWorkspaceReadiness(w http.ResponseWriter, state, bootstrapErr string) {
	switch state {
	case "ready":
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	case "failed":
		w.Header().Set("X-Workspace-State", "failed")
		w.WriteHeader(http.StatusServiceUnavailable)
		if bootstrapErr != "" {
			w.Write([]byte("FAILED: " + bootstrapErr))
			return
		}
		w.Write([]byte("FAILED"))
	default:
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("BOOTSTRAPPING"))
	}
}
