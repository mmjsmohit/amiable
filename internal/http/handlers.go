// internal/http/handlers.go
package http

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mmjsmohit/amiable/internal/auth"
	"github.com/mmjsmohit/amiable/internal/bindauth"
	"github.com/mmjsmohit/amiable/internal/config"
	"github.com/mmjsmohit/amiable/internal/database"
	sqlcgen "github.com/mmjsmohit/amiable/internal/database/sqlc"
	"github.com/mmjsmohit/amiable/internal/s3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Session struct {
	ID            string    `json:"session_id"`
	ProjectID     string    `json:"project_id"`
	SandboxID     string    `json:"sandbox_id"`
	ClaimName     string    `json:"claim_name"`
	Namespace     string    `json:"namespace"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
	Status        string    `json:"status"` // "running", "suspended"
}

// sandboxAttacher attaches to the Sandbox a claim adopted and releases claims
// again. It is an interface so the claim-cleanup contract of provisionSession
// can be unit tested without a cluster.
type sandboxAttacher interface {
	// AttachSandbox resolves a claim to the name of the Sandbox it adopted.
	AttachSandbox(ctx context.Context, claimName, namespace string) (string, error)
	DeleteClaim(ctx context.Context, claimName, namespace string) error
}

// sdkAttacher adapts *sandbox.Client to sandboxAttacher.
type sdkAttacher struct {
	client *sandbox.Client
}

func (a sdkAttacher) AttachSandbox(ctx context.Context, claimName, namespace string) (string, error) {
	sb, err := a.client.GetSandbox(ctx, claimName, namespace)
	if err != nil {
		return "", err
	}
	return sb.SandboxName(), nil
}

func (a sdkAttacher) DeleteClaim(ctx context.Context, claimName, namespace string) error {
	return a.client.DeleteSandbox(ctx, claimName, namespace)
}

type Handlers struct {
	store      *database.Store
	config     *config.Config
	k8sClient  client.Client
	attacher   sandboxAttacher
	s3Client   *s3.Client
	sessions   map[string]*Session
	sessionsMu sync.RWMutex

	// bindClient issues the project-bind call to a claimed sandbox through the
	// Sandbox Router. Tests override it.
	bindClient *http.Client

	// bindSigner signs project-bind requests so the sandbox can authenticate
	// them. The Sandbox Router is a public, unauthenticated proxy, so an
	// unsigned bind would let anyone who guesses a warm sandbox name point it at
	// another user's project.
	bindSigner *bindauth.Signer

	// now is the clock used for claim names and session timestamps. Tests
	// override it; nil means time.Now.
	now func() time.Time

	// cleanupWG tracks in-flight orphaned-claim deletions, which run detached
	// from the request that triggered them (see releaseClaim).
	//
	// cleanupMu guards cleanupClosed, which is set once WaitForClaimCleanup
	// starts waiting. After that no new cleanup may be registered: WaitGroup.Add
	// concurrent with Wait is a data race, and a forced HTTP shutdown can leave a
	// handler running long enough to try.
	cleanupMu     sync.Mutex
	cleanupClosed bool
	cleanupWG     sync.WaitGroup
}

func NewHandlers(
	store *database.Store,
	cfg *config.Config,
	k8sClient client.Client,
	sandboxClient *sandbox.Client,
	s3Client *s3.Client,
) *Handlers {
	h := &Handlers{
		store:      store,
		config:     cfg,
		k8sClient:  k8sClient,
		s3Client:   s3Client,
		sessions:   make(map[string]*Session),
		bindClient: &http.Client{Timeout: bindTimeout},
		bindSigner: bindauth.NewSigner(cfg.SandboxBindSecret),
	}
	// A nil SDK client means sandbox provisioning is disabled (local mode), so
	// leave the interface nil rather than wrapping a typed nil.
	if sandboxClient != nil {
		h.attacher = sdkAttacher{client: sandboxClient}
	}
	return h
}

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

	user, err := h.store.Queries.CreateUser(r.Context(), sqlcgen.CreateUserParams{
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

func (h *Handlers) SignIn(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}

	user, err := h.store.Queries.FindUserByUsername(r.Context(), req.Username)
	if err != nil {
		http.Error(w, `{"error":"invalid credentials"}`, http.StatusUnauthorized)
		return
	}

	if err := auth.CheckPassword(user.Password, req.Password); err != nil {
		http.Error(w, `{"error":"invalid credentials"}`, http.StatusUnauthorized)
		return
	}

	token, err := auth.GenerateToken(user.ID, user.Username, h.config.JWTSecret, time.Until(time.Now().Add(time.Hour*24)))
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

func (h *Handlers) CreateProject(w http.ResponseWriter, r *http.Request) {
	userID, err := auth.GetUserIDFromContext(r.Context())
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

	// 1. Create project in db
	project, err := h.store.Queries.CreateProject(r.Context(), sqlcgen.CreateProjectParams{
		Title:         req.Title,
		InitialPrompt: req.InitialPrompt,
		UserID:        userID,
	})
	if err != nil {
		slog.Error("failed to create project", "error", err)
		http.Error(w, `{"error":"failed to create project"}`, http.StatusInternalServerError)
		return
	}

	resp := map[string]any{
		"project": project,
	}

	// 2. Claim a sandbox from the warm pool and create session mapping if client exists
	if h.attacher != nil {
		session, err := h.provisionSession(r.Context(), project.ID)
		if err != nil {
			slog.Error("failed to provision sandbox", "projectId", project.ID, "error", err)
			http.Error(w, `{"error":"failed to provision sandbox"}`, http.StatusInternalServerError)
			return
		}

		resp["session_id"] = session.ID
		resp["sandbox_id"] = session.SandboxID
		resp["gateway_url"] = h.config.GatewayURL
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(resp)
}

func (h *Handlers) ListProjects(w http.ResponseWriter, r *http.Request) {
	userID, err := auth.GetUserIDFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}

	projects, err := h.store.Queries.ListProjectsByUserID(r.Context(), userID)
	if err != nil {
		slog.Error("failed to list projects", "error", err)
		http.Error(w, `{"error":"failed to list projects"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(projects)
}

func (h *Handlers) GetProject(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectId")

	project, err := h.store.Queries.FindProjectByID(r.Context(), projectID)
	if err != nil {
		http.Error(w, `{"error":"project not found"}`, http.StatusNotFound)
		return
	}

	userID, err := auth.GetUserIDFromContext(r.Context())
	if err != nil || project.UserID != userID {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(project)
}

// POST /api/sessions - Claims a sandbox from the warm pool
func (h *Handlers) CreateSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	if h.attacher == nil {
		http.Error(w, `{"error":"sandbox client not initialized"}`, http.StatusInternalServerError)
		return
	}

	userID, err := auth.GetUserIDFromContext(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		ProjectID string `json:"project_id"`
	}
	// A malformed or project-less body used to fall back to "default-project".
	// That silently pointed every such session at one shared S3 key, so the last
	// sandbox to shut down clobbered the others' workspaces. Reject instead.
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ProjectID == "" {
		writeJSONError(w, http.StatusBadRequest, "project_id is required")
		return
	}

	ctx := r.Context()
	projectID := req.ProjectID

	// The project ID decides which workspace the sandbox rehydrates from S3, so
	// it has to be one this user owns — otherwise any authenticated user could
	// name somebody else's project and get a sandbox serving their files.
	project, err := h.store.Queries.FindProjectByID(ctx, projectID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if project.UserID != userID {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	session, err := h.provisionSession(ctx, projectID)
	if err != nil {
		slog.Error("failed to provision sandbox", "projectId", projectID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to provision sandbox: %s", err.Error()))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"session_id":  session.ID,
		"sandbox_id":  session.SandboxID,
		"gateway_url": h.config.GatewayURL,
	})
}

// POST /api/sessions/heartbeat - Updates the last active timestamp
func (h *Handlers) SessionHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}

	h.sessionsMu.Lock()
	session, exists := h.sessions[req.SessionID]
	if exists {
		session.LastHeartbeat = time.Now()
	}
	h.sessionsMu.Unlock()

	if !exists {
		http.Error(w, `{"error":"session not found"}`, http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

// POST /api/sessions/resume - Resumes a suspended sandbox
func (h *Handlers) ResumeSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}

	h.sessionsMu.RLock()
	session, exists := h.sessions[req.SessionID]
	h.sessionsMu.RUnlock()

	if !exists {
		http.Error(w, `{"error":"session not found"}`, http.StatusNotFound)
		return
	}

	ctx := r.Context()
	err := h.SetSandboxOperatingMode(ctx, session.SandboxID, session.Namespace, sandboxv1beta1.SandboxOperatingModeRunning)
	if err != nil {
		slog.Error("failed to resume sandbox", "sandbox_id", session.SandboxID, "error", err)
		http.Error(w, fmt.Sprintf(`{"error":"failed to resume sandbox: %s"}`, err.Error()), http.StatusInternalServerError)
		return
	}

	h.sessionsMu.Lock()
	session.Status = "running"
	session.LastHeartbeat = time.Now()
	h.sessionsMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"resumed"}`))
}

// RetryWorkspace implements POST /api/sessions/retry-workspace: reissue the
// signed bind to the sandbox a session already holds, so a terminally failed
// workspace bootstrap can be retried.
//
// This is the recovery action the sandbox's "failed" state advertises. Without
// it that state was a dead end: the sandbox keeps its project reservation on
// purpose (so a half-built workspace can only ever be finished for the project it
// already belongs to), and only a repeat bind for the SAME project re-enters
// Rebind and restarts bootstrap. Reloading the page does not do that — it resumes
// the cached session, which only flips the Sandbox operating mode — so a failed
// bootstrap used to hold a warm pool member with no way out.
//
// It deliberately does NOT allocate a different sandbox. Doing so would abandon
// the failed claim (leaking a pool member) and would move the project to a
// sandbox whose volume does not already hold its partial workspace, discarding
// the same-project volume-safety property the retained reservation buys.
func (h *Handlers) RetryWorkspace(w http.ResponseWriter, r *http.Request) {
	if h.attacher == nil {
		writeJSONError(w, http.StatusInternalServerError, "sandbox client not initialized")
		return
	}

	userID, err := auth.GetUserIDFromContext(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.SessionID == "" {
		writeJSONError(w, http.StatusBadRequest, "session_id is required")
		return
	}

	h.sessionsMu.RLock()
	session, exists := h.sessions[req.SessionID]
	var projectID, sandboxID string
	if exists {
		projectID = session.ProjectID
		sandboxID = session.SandboxID
	}
	h.sessionsMu.RUnlock()

	if !exists {
		writeJSONError(w, http.StatusNotFound, "session not found")
		return
	}

	// Same ownership rule as CreateSession: the bind decides which project's
	// workspace this sandbox rehydrates from S3, so the caller has to own it.
	// Checking the session's project (not a client-supplied one) means a retry
	// can never re-point a sandbox at a different project.
	project, err := h.store.Queries.FindProjectByID(r.Context(), projectID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "project not found")
		return
	}
	if project.UserID != userID {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	// Re-send the same signed bind. The sandbox routes a repeat bind for the
	// project it is already reserved for into Rebind, which restarts bootstrap
	// after a terminal failure and is a no-op while one is already running or
	// finished — so this is safe to call regardless of what the sandbox is doing.
	if _, err := h.bindProjectToSandbox(r.Context(), sandboxID, projectID); err != nil {
		slog.Error("failed to reissue bind for workspace retry",
			"session", req.SessionID, "sandbox", sandboxID, "projectId", projectID, "error", err)
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("failed to retry workspace bootstrap: %s", err.Error()))
		return
	}

	// The sandbox stays in this session; only its bootstrap was restarted.
	h.sessionsMu.Lock()
	if s, ok := h.sessions[req.SessionID]; ok {
		s.LastHeartbeat = h.clock()
		s.Status = "running"
	}
	h.sessionsMu.Unlock()

	slog.Info("reissued bind to retry workspace bootstrap",
		"session", req.SessionID, "sandbox", sandboxID, "projectId", projectID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":     "retrying",
		"session_id": req.SessionID,
		"sandbox_id": sandboxID,
		"project_id": projectID,
	})
}

// Helper to patch the Sandbox operatingMode
func (h *Handlers) SetSandboxOperatingMode(
	ctx context.Context,
	name, namespace string,
	mode sandboxv1beta1.SandboxOperatingMode,
) error {
	sb := &sandboxv1beta1.Sandbox{}
	err := h.k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, sb)
	if err != nil {
		return fmt.Errorf("failed to get sandbox: %w", err)
	}

	patch := client.MergeFrom(sb.DeepCopy())
	sb.Spec.OperatingMode = mode

	err = h.k8sClient.Patch(ctx, sb, patch)
	if err != nil {
		return fmt.Errorf("failed to patch sandbox operatingMode to %s: %w", mode, err)
	}

	return nil
}

// writeJSONError writes a JSON-encoded error response, ensuring the message
// is properly escaped (k8s admission errors often contain quotes/newlines).
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// provisionSession claims a sandbox from the warm pool, hands it the project ID
// over HTTP, registers the resulting session, and returns it. If either the
// sandbox handle cannot be obtained or the project cannot be bound, the
// orphaned claim is cleaned up best-effort so it does not leak.
//
// It deliberately does not wait for the sandbox's workspace bootstrap (S3
// rehydrate / npm install / Vite), which can take minutes: the bind call only
// starts it. Callers get a session immediately and the frontend polls the
// sandbox until it can serve files and previews.
func (h *Handlers) provisionSession(ctx context.Context, projectID string) (*Session, error) {
	if h.attacher == nil {
		return nil, fmt.Errorf("sandbox client is not initialized")
	}

	claimName, err := h.claimSandbox(ctx)
	if err != nil {
		return nil, err
	}

	sandboxName, err := h.attacher.AttachSandbox(ctx, claimName, h.config.Namespace)
	if err != nil {
		slog.Error("failed to get sandbox handle, cleaning up orphaned claim", "claim", claimName, "error", err)
		h.releaseClaim(claimName, "attach failed")
		return nil, fmt.Errorf("failed to get sandbox handle: %w", err)
	}

	if outcome, err := h.bindProjectToSandbox(ctx, sandboxName, projectID); err != nil {
		// Only release when the bind is PROVEN not to have happened. A transport
		// error, a cancelled caller, or an ambiguous 5xx does not prove that: the
		// sandbox can have recorded the project and started bootstrap before its
		// response was lost, and deleting the claim then destroys a live sandbox
		// that is busy building somebody's workspace. Under an exhausted block
		// storage quota the pool member that is destroyed may be unreplaceable,
		// whereas a retained claim is recoverable by hand. See bindOutcome.
		if outcome.releasable() {
			slog.Error("bind was rejected outright, cleaning up the claim",
				"claim", claimName, "sandbox", sandboxName, "projectId", projectID, "error", err)
			h.releaseClaim(claimName, "bind rejected")
		} else {
			slog.Error("bind outcome is unknown, retaining the claim rather than risk deleting a bound sandbox",
				"claim", claimName, "sandbox", sandboxName, "projectId", projectID, "error", err)
		}
		return nil, err
	}

	session := &Session{
		ID:            fmt.Sprintf("sess-%d", h.clock().UnixNano()),
		ProjectID:     projectID,
		SandboxID:     sandboxName,
		ClaimName:     claimName,
		Namespace:     h.config.Namespace,
		LastHeartbeat: h.clock(),
		Status:        "running",
	}

	h.sessionsMu.Lock()
	h.sessions[session.ID] = session
	h.sessionsMu.Unlock()

	return session, nil
}

// claimCleanupTimeout bounds one attempt at releasing an orphaned claim.
const claimCleanupTimeout = 20 * time.Second

const (
	// claimCleanupAttempts is how many times releasing a claim is attempted
	// before giving up and logging loudly. A leaked claim permanently removes a
	// member from the warm pool, so it is worth more than one try.
	claimCleanupAttempts = 3

	// claimCleanupRetryDelay is the pause between cleanup attempts.
	claimCleanupRetryDelay = 2 * time.Second
)

// clock returns the current time, honouring a test override.
func (h *Handlers) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// releaseClaim deletes a claim that could not be turned into a usable session.
//
// It deliberately does NOT use the request context. The common reason a bind or
// attach fails is that the caller's context was cancelled (client disconnect or
// request timeout), and reusing it would make the delete fail instantly —
// leaking the claim and taking a warm pool member out of circulation until
// somebody cleans it up by hand. Cleanup therefore runs on a detached context
// with its own budget, asynchronously so the failing request still returns
// promptly, and retries before giving up.
func (h *Handlers) releaseClaim(claimName, reason string) {
	if h.attacher == nil || claimName == "" {
		return
	}
	namespace := h.config.Namespace

	// Registering after shutdown has begun would race WaitForClaimCleanup's
	// Wait, and the goroutine would in any case not be waited for. Log loudly
	// instead: the operator needs to know this claim was never released.
	h.cleanupMu.Lock()
	if h.cleanupClosed {
		h.cleanupMu.Unlock()
		slog.Error("shutting down, cannot release orphaned SandboxClaim; it must be deleted manually",
			"claim", claimName, "namespace", namespace, "reason", reason)
		return
	}
	h.cleanupWG.Add(1)
	h.cleanupMu.Unlock()

	go func() {
		defer h.cleanupWG.Done()

		for attempt := 1; attempt <= claimCleanupAttempts; attempt++ {
			if attempt > 1 {
				time.Sleep(claimCleanupRetryDelay)
			}

			ctx, cancel := context.WithTimeout(context.Background(), claimCleanupTimeout)
			err := h.attacher.DeleteClaim(ctx, claimName, namespace)
			cancel()

			if err == nil {
				slog.Info("released orphaned SandboxClaim", "claim", claimName, "reason", reason, "attempt", attempt)
				return
			}
			slog.Error("failed to release orphaned SandboxClaim",
				"claim", claimName, "reason", reason, "attempt", attempt, "error", err)
		}

		// Out of attempts. Log at error level with everything an operator needs
		// to delete it manually; the claim is still holding a warm pool member.
		slog.Error("giving up on releasing orphaned SandboxClaim, warm pool member is held until it is deleted manually",
			"claim", claimName, "namespace", namespace, "reason", reason)
	}()
}

// WaitForClaimCleanup blocks until every in-flight orphaned-claim cleanup has
// finished, leaving further cleanup registrable afterwards. Tests use it to
// assert that cleanup happened; production shutdown uses ShutdownClaimCleanup.
func (h *Handlers) WaitForClaimCleanup() {
	h.cleanupWG.Wait()
}

// ShutdownClaimCleanup closes cleanup registration and waits for the in-flight
// deletions to finish, bounded by ctx.
//
// It exists because claim cleanup is deliberately detached from the request that
// triggered it: without this, a SIGTERM arriving during a delete attempt (or one
// of its retry sleeps) exits the process and abandons the delete, leaking
// exactly the orphaned claim releaseClaim is there to prevent. It must be called
// after the HTTP server has drained, so handlers have already registered
// whatever cleanup they need.
//
// It reports whether cleanup finished. A false return means ctx expired first and
// some claims may be orphaned; the per-claim error logs name them.
func (h *Handlers) ShutdownClaimCleanup(ctx context.Context) bool {
	h.cleanupMu.Lock()
	h.cleanupClosed = true
	h.cleanupMu.Unlock()

	done := make(chan struct{})
	go func() {
		h.cleanupWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-ctx.Done():
		slog.Error("shutdown budget expired before orphaned-claim cleanup finished; some SandboxClaims may be leaked",
			"namespace", h.config.Namespace, "error", ctx.Err())
		return false
	}
}

// claimSandbox creates a bare SandboxClaim against the warm pool.
//
// The claim carries NO Env and NO VolumeClaimTemplates on purpose. In
// agent-sandbox v0.5.0 the SandboxClaim controller treats either of those as
// "custom configuration" and bypasses warm-pool adoption entirely, cold-creating
// a fresh Sandbox — which also provisions a brand new PVC per project. That made
// the warm pool dead code and every project creation depend on a new block
// storage volume being available. The project ID is therefore delivered to the
// adopted sandbox afterwards, over HTTP (see bindProjectToSandbox).
//
// The name is generated client-side rather than with GenerateName. If the API
// server accepts the create but the response is lost (timeout, connection
// reset), GenerateName leaves the claim existing under a name this process never
// learned, so it can never be deleted — a permanently leaked warm pool member.
// Knowing the name up front means an ambiguous failure can still be cleaned up.
func (h *Handlers) claimSandbox(ctx context.Context) (string, error) {
	if h.k8sClient == nil {
		return "", fmt.Errorf("k8sClient is not initialized")
	}

	claimName := fmt.Sprintf("sandbox-claim-%s", uuid.NewString())
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      claimName,
			Namespace: h.config.Namespace,
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{
				Name: h.config.WarmpoolName,
			},
		},
	}

	if err := h.k8sClient.Create(ctx, claim); err != nil {
		// The create may still have been applied. AlreadyExists proves it was
		// (and is not our doing, since the name is a fresh UUID); anything else
		// is ambiguous. Either way the name is known, so release it rather than
		// let it linger.
		if apierrors.IsAlreadyExists(err) || !isDefinitelyNotCreated(err) {
			slog.Warn("SandboxClaim create failed ambiguously, scheduling cleanup for the known name",
				"claim", claimName, "error", err)
			h.releaseClaim(claimName, "ambiguous create")
		}
		return "", fmt.Errorf("failed to create SandboxClaim: %w", err)
	}

	slog.Info("SandboxClaim created for warm pool adoption", "claim", claim.Name)
	return claim.Name, nil
}

// isDefinitelyNotCreated reports whether an error proves the API server rejected
// the object outright, so nothing was persisted and no cleanup is needed.
// Anything else (timeouts, connection errors, 5xx) must be treated as "maybe
// created".
func isDefinitelyNotCreated(err error) bool {
	return apierrors.IsInvalid(err) ||
		apierrors.IsBadRequest(err) ||
		apierrors.IsForbidden(err) ||
		apierrors.IsUnauthorized(err) ||
		apierrors.IsNotFound(err) ||
		apierrors.IsMethodNotSupported(err) ||
		apierrors.IsRequestEntityTooLargeError(err)
}

// StartHeartbeatMonitor runs a background worker to monitor heartbeats and suspend idle sandboxes
func (h *Handlers) StartHeartbeatMonitor(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	idleTimeout := 10 * time.Minute

	type idleSessionInfo struct {
		ID        string
		SandboxID string
		Namespace string
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var idleSessions []idleSessionInfo

			h.sessionsMu.RLock()
			for _, session := range h.sessions {
				if session.Status == "running" && time.Since(session.LastHeartbeat) > idleTimeout {
					idleSessions = append(idleSessions, idleSessionInfo{
						ID:        session.ID,
						SandboxID: session.SandboxID,
						Namespace: session.Namespace,
					})
				}
			}
			h.sessionsMu.RUnlock()

			for _, is := range idleSessions {
				err := h.SetSandboxOperatingMode(ctx, is.SandboxID, is.Namespace, sandboxv1beta1.SandboxOperatingModeSuspended)
				if err != nil {
					slog.Error("failed to suspend sandbox", "sandbox_id", is.SandboxID, "error", err)
					continue
				}

				h.sessionsMu.Lock()
				if session, exists := h.sessions[is.ID]; exists {
					session.Status = "suspended"
				}
				h.sessionsMu.Unlock()
			}
		}
	}
}

func (h *Handlers) DeleteProject(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectId")

	userID, err := auth.GetUserIDFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}

	// 1. Find the project to make sure it exists and belongs to the user
	project, err := h.store.Queries.FindProjectByID(r.Context(), projectID)
	if err != nil {
		http.Error(w, `{"error":"project not found"}`, http.StatusNotFound)
		return
	}
	if project.UserID != userID {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}

	// 2. Find and terminate any active sandbox session associated with this project ID
	if h.attacher != nil {
		h.sessionsMu.Lock()
		var sessionToClean *Session
		var sessionKey string
		for k, s := range h.sessions {
			if s.ProjectID == projectID {
				sessionToClean = s
				sessionKey = k
				break
			}
		}
		if sessionToClean != nil {
			delete(h.sessions, sessionKey)
		}
		h.sessionsMu.Unlock()

		if sessionToClean != nil {
			slog.Info("cleaning up sandbox for deleted project", "project_id", projectID, "sandbox_id", sessionToClean.SandboxID)
			claim := &extensionsv1beta1.SandboxClaim{}
			err = h.k8sClient.Get(r.Context(), types.NamespacedName{
				Name:      sessionToClean.ClaimName,
				Namespace: sessionToClean.Namespace,
			}, claim)
			if err == nil {
				if deleteErr := h.k8sClient.Delete(r.Context(), claim); deleteErr != nil {
					slog.Error("failed to delete sandbox claim during project deletion", "error", deleteErr)
				}
			} else {
				slog.Warn("sandbox claim not found during project deletion cleanup", "claim", sessionToClean.ClaimName, "error", err)
			}
		}
	}

	// 2.5. Delete S3 workspace backup to prevent orphaned storage accumulation.
	if h.s3Client != nil {
		slog.Info("deleting S3 workspace backup for project", "project_id", projectID)
		if err := h.s3Client.DeleteWorkspace(r.Context(), projectID); err != nil {
			// Log but don't fail the request — the DB and sandbox cleanup
			// are more critical than the S3 cleanup.
			slog.Error("failed to delete S3 workspace backup during project deletion", "project_id", projectID, "error", err)
		}
	}

	// 3. Delete from database (cascading deletes will handle conversation_history)
	err = h.store.Queries.DeleteProject(r.Context(), sqlcgen.DeleteProjectParams{
		ID:     projectID,
		UserID: userID,
	})
	if err != nil {
		slog.Error("failed to delete project", "error", err)
		http.Error(w, `{"error":"failed to delete project"}`, http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// Readyz reports whether the API is able to serve requests, which means its
// Postgres pool is reachable. Kubernetes uses it as the readiness probe, so a
// pod with a broken database connection is removed from Service endpoints
// instead of answering every request with a 500.
//
// Liveness lives at /healthz and deliberately checks nothing, so a transient
// database outage cannot get every replica restarted at once.
func (h *Handlers) Readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := h.store.Ping(ctx); err != nil {
		slog.Warn("readiness check failed", "error", err)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("NOT READY"))
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("READY"))
}
