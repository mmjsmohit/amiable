package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	sqlcgen "github.com/mmjsmohit/amiable/internal/database/sqlc"
)

// seedSession registers a session directly, standing in for a successful
// provision.
func seedSession(h *Handlers, id, projectID, sandboxID string) {
	h.sessionsMu.Lock()
	h.sessions[id] = &Session{
		ID:            id,
		ProjectID:     projectID,
		SandboxID:     sandboxID,
		ClaimName:     "claim-" + id,
		Namespace:     "test-namespace",
		LastHeartbeat: time.Now().Add(-5 * time.Minute),
		Status:        "failed",
	}
	h.sessionsMu.Unlock()
}

// TestRetryWorkspaceReissuesTheBind is the regression guard for the unreachable
// recovery path: a terminal bootstrap failure used to leave the UI with nothing
// but a page reload, which only resumes the sandbox's operating mode and never
// reissues the signed bind that a Rebind needs. A warm pool member could be held
// indefinitely with no usable recovery action.
//
// The bind cannot be reissued from the browser: it is HMAC-signed with a secret
// the frontend must never see. So it has to be this endpoint.
func TestRetryWorkspaceReissuesTheBind(t *testing.T) {
	handlers, mockDB, token, router := setupTest(t)
	bindSrv, bindRec := newBindServer(t, http.StatusAccepted)

	handlers.config.GatewayURL = bindSrv.URL
	handlers.bindClient = bindSrv.Client()
	handlers.attacher = &fakeAttacher{sandboxName: "sb-warm-retry"}

	// setupTest mints a token for user-123.
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		return mockFindProjectRow(sqlcgen.Project{ID: "proj-retry", UserID: "user-123"}, nil)
	}
	seedSession(handlers, "sess-retry", "proj-retry", "sb-warm-retry")

	req := httptest.NewRequest("POST", "/api/sessions/retry-workspace", strings.NewReader(`{"session_id":"sess-retry"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202. Body: %s", w.Code, w.Body.String())
	}

	// The retry has to be a real, signed bind aimed at the SAME sandbox. Moving
	// the project elsewhere would abandon the existing claim (leaking a pool
	// member) and land it on a volume that does not hold its partial workspace.
	method, path, _, body := bindRec.snapshot()
	if method != http.MethodPost || path != "/api/v1/project" {
		t.Errorf("retry sent %s %s, want POST /api/v1/project", method, path)
	}
	if got := body["project_id"]; got != "proj-retry" {
		t.Errorf("rebound project_id = %q, want proj-retry", got)
	}
	bindRec.mu.Lock()
	verified, verifyErr := bindRec.verified, bindRec.verifyErr
	sandbox := bindRec.headers.Get("X-Sandbox-ID")
	bindRec.mu.Unlock()
	if !verified {
		t.Errorf("retry bind was not correctly signed: %v", verifyErr)
	}
	if sandbox != "sb-warm-retry" {
		t.Errorf("retry was routed to %q, want the session's existing sandbox sb-warm-retry", sandbox)
	}

	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if resp["status"] != "retrying" || resp["session_id"] != "sess-retry" ||
		resp["sandbox_id"] != "sb-warm-retry" || resp["project_id"] != "proj-retry" {
		t.Errorf("unexpected response body: %v", resp)
	}

	// The heartbeat is restarted so the retried sandbox is not suspended out
	// from under the poll the frontend resumes.
	handlers.sessionsMu.RLock()
	s := handlers.sessions["sess-retry"]
	handlers.sessionsMu.RUnlock()
	if s.Status != "running" {
		t.Errorf("session status = %q, want running", s.Status)
	}
	if time.Since(s.LastHeartbeat) > time.Minute {
		t.Errorf("LastHeartbeat = %v, want it refreshed", s.LastHeartbeat)
	}
}

// TestRetryWorkspaceRejectsBadRequests covers everything that must not reach the
// bind. The ownership check matters most: this endpoint reissues the bind that
// decides which project's workspace a sandbox rehydrates from S3.
func TestRetryWorkspaceRejectsBadRequests(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		authorized bool
		seed       bool
		ownerID    string
		lookupErr  error
		wantStatus int
	}{
		{
			name:       "unauthenticated",
			body:       `{"session_id":"sess-retry"}`,
			seed:       true,
			ownerID:    "user-123",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "malformed body",
			body:       `{invalid`,
			authorized: true,
			seed:       true,
			ownerID:    "user-123",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "missing session_id",
			body:       `{}`,
			authorized: true,
			seed:       true,
			ownerID:    "user-123",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unknown session",
			body:       `{"session_id":"sess-nonexistent"}`,
			authorized: true,
			seed:       true,
			ownerID:    "user-123",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "project lookup fails",
			body:       `{"session_id":"sess-retry"}`,
			authorized: true,
			seed:       true,
			lookupErr:  errors.New("no rows"),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "project belongs to another user",
			body:       `{"session_id":"sess-retry"}`,
			authorized: true,
			seed:       true,
			ownerID:    "someone-else",
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handlers, mockDB, token, router := setupTest(t)
			bindSrv, bindRec := newBindServer(t, http.StatusAccepted)
			handlers.config.GatewayURL = bindSrv.URL
			handlers.bindClient = bindSrv.Client()
			handlers.attacher = &fakeAttacher{sandboxName: "sb-warm-retry"}

			mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
				return mockFindProjectRow(sqlcgen.Project{ID: "proj-retry", UserID: tc.ownerID}, tc.lookupErr)
			}
			if tc.seed {
				seedSession(handlers, "sess-retry", "proj-retry", "sb-warm-retry")
			}

			req := httptest.NewRequest("POST", "/api/sessions/retry-workspace", strings.NewReader(tc.body))
			if tc.authorized {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d. Body: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if got := bindRec.calls.Load(); got != 0 {
				t.Errorf("bind calls = %d, want 0 for a rejected retry", got)
			}
		})
	}
}

// TestRetryWorkspaceReportsBindFailure asserts a retry that cannot reach the
// sandbox surfaces as an error rather than a false "retrying", so the UI keeps
// showing the failure instead of spinning on a poll that will never flip.
func TestRetryWorkspaceReportsBindFailure(t *testing.T) {
	handlers, mockDB, token, router := setupTest(t)
	// Plain-text 502, i.e. what the Sandbox Router answers when it cannot reach
	// the sandbox at all.
	bindSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
	}))
	defer bindSrv.Close()

	handlers.config.GatewayURL = bindSrv.URL
	handlers.bindClient = bindSrv.Client()
	attacher := &fakeAttacher{sandboxName: "sb-warm-retry"}
	handlers.attacher = attacher

	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		return mockFindProjectRow(sqlcgen.Project{ID: "proj-retry", UserID: "user-123"}, nil)
	}
	seedSession(handlers, "sess-retry", "proj-retry", "sb-warm-retry")

	req := httptest.NewRequest("POST", "/api/sessions/retry-workspace", strings.NewReader(`{"session_id":"sess-retry"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502. Body: %s", w.Code, w.Body.String())
	}
	handlers.WaitForClaimCleanup()

	// A failed retry must never release the claim: the session still owns this
	// sandbox and its volume still holds the partial workspace.
	if deleted := attacher.deletedClaims(); len(deleted) != 0 {
		t.Errorf("deleted claims = %v; a failed retry must not release the session's claim", deleted)
	}
	handlers.sessionsMu.RLock()
	s := handlers.sessions["sess-retry"]
	handlers.sessionsMu.RUnlock()
	if s == nil {
		t.Fatal("the session must survive a failed retry")
	}
	if s.Status == "running" {
		t.Error("a failed retry must not report the session as running")
	}
}

// TestShutdownClaimCleanupWaitsForDetachedDeletes is the regression guard for the
// abandoned-cleanup case: claim cleanup is deliberately detached from the request
// that triggered it, so without an explicit join a SIGTERM arriving during a
// delete attempt (or one of its retry sleeps) exits the process and leaks exactly
// the orphaned claim releaseClaim exists to prevent.
func TestShutdownClaimCleanupWaitsForDetachedDeletes(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	release := make(chan struct{})
	attacher := &blockingAttacher{fakeAttacher: fakeAttacher{sandboxName: "sb-1"}, release: release}
	handlers.attacher = attacher

	handlers.releaseClaim("claim-slow", "test")

	// Wait until the delete is genuinely in flight, so this asserts the join and
	// not a race that happened to finish first.
	waitForCondition(t, func() bool { return attacher.inFlight() }, "the delete to start")

	finished := make(chan bool, 1)
	go func() {
		finished <- handlers.ShutdownClaimCleanup(context.Background())
	}()

	select {
	case <-finished:
		t.Fatal("ShutdownClaimCleanup returned while a delete was still running")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case ok := <-finished:
		if !ok {
			t.Error("ShutdownClaimCleanup = false, want true once cleanup completed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ShutdownClaimCleanup never returned after the delete finished")
	}

	if deleted := attacher.deletedClaims(); len(deleted) != 1 || deleted[0] != "claim-slow" {
		t.Errorf("deleted claims = %v, want [claim-slow]", deleted)
	}
}

// TestShutdownClaimCleanupGivesUpOnDeadline asserts the shutdown join is bounded:
// a wedged delete must not hold the process open forever. The false return (plus
// the per-claim error log) is how an operator learns which claims to check.
func TestShutdownClaimCleanupGivesUpOnDeadline(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	release := make(chan struct{})
	defer close(release)
	attacher := &blockingAttacher{fakeAttacher: fakeAttacher{sandboxName: "sb-1"}, release: release}
	handlers.attacher = attacher

	handlers.releaseClaim("claim-wedged", "test")
	waitForCondition(t, func() bool { return attacher.inFlight() }, "the delete to start")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if handlers.ShutdownClaimCleanup(ctx) {
		t.Error("ShutdownClaimCleanup = true, want false when the budget expires first")
	}
}

// TestReleaseClaimAfterShutdownDoesNotRegister asserts a handler that finishes
// after the shutdown join has begun does not register more cleanup. A
// WaitGroup.Add concurrent with its Wait is a data race, and the goroutine would
// not be waited for anyway; the claim is logged for manual deletion instead.
func TestReleaseClaimAfterShutdownDoesNotRegister(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	attacher := &fakeAttacher{sandboxName: "sb-1"}
	handlers.attacher = attacher

	if !handlers.ShutdownClaimCleanup(context.Background()) {
		t.Fatal("ShutdownClaimCleanup should succeed with no cleanup in flight")
	}

	handlers.releaseClaim("claim-too-late", "test")
	// Nothing to wait for, but this would deadlock or race if the claim had been
	// registered after Wait.
	if !handlers.ShutdownClaimCleanup(context.Background()) {
		t.Fatal("ShutdownClaimCleanup should still succeed")
	}
	if deleted := attacher.deletedClaims(); len(deleted) != 0 {
		t.Errorf("deleted claims = %v, want none after shutdown closed registration", deleted)
	}
}

// blockingAttacher holds DeleteClaim open until release is closed, so the
// shutdown join can be observed rather than raced.
type blockingAttacher struct {
	fakeAttacher
	release chan struct{}

	mu    sync.Mutex
	begun bool
}

func (b *blockingAttacher) DeleteClaim(ctx context.Context, claimName, namespace string) error {
	b.mu.Lock()
	b.begun = true
	b.mu.Unlock()

	select {
	case <-b.release:
	case <-ctx.Done():
		return fmt.Errorf("delete abandoned: %w", ctx.Err())
	}
	return b.fakeAttacher.DeleteClaim(context.Background(), claimName, namespace)
}

// inFlight reports whether DeleteClaim has been entered.
func (b *blockingAttacher) inFlight() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.begun
}

// waitForCondition polls cond until it holds, failing the test on timeout.
func waitForCondition(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
