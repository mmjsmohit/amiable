package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mmjsmohit/amiable/internal/agent"
	"github.com/mmjsmohit/amiable/internal/llm"
	"github.com/mmjsmohit/amiable/internal/ws"
)

// stubProvider is a no-op llm.Provider; bind only needs one to be constructible.
type stubProvider struct{}

func (stubProvider) ChatCompletion(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	return &llm.ChatResponse{}, nil
}

// testServer builds an unbound agentServer whose bootstrap is a stub, and
// returns it alongside the projects it was asked to bootstrap.
func testServer(t *testing.T, bootstrap func(ctx context.Context, projectID string) (*bootstrapResult, error)) (*agentServer, *bootstrapRecorder) {
	t.Helper()

	rec := &bootstrapRecorder{done: make(chan string, 4)}
	if bootstrap == nil {
		bootstrap = rec.succeed
	}

	wsServer := ws.NewServer()
	dir := t.TempDir()
	srv := newAgentServer(
		context.Background(),
		wsServer,
		agent.NewRegistry(dir, wsServer),
		func(projectID string) (llm.Provider, error) { return stubProvider{}, nil },
		func(ctx context.Context, projectID string) (*bootstrapResult, error) {
			rec.calls.Add(1)
			res, err := bootstrap(ctx, projectID)
			rec.done <- projectID
			return res, err
		},
		func(projectID string) func() {
			rec.syncStarted.Add(1)
			return func() { rec.syncStopped.Add(1) }
		},
	)
	return srv, rec
}

type bootstrapRecorder struct {
	calls       atomic.Int32
	syncStarted atomic.Int32
	syncStopped atomic.Int32
	done        chan string
}

func (r *bootstrapRecorder) succeed(ctx context.Context, projectID string) (*bootstrapResult, error) {
	return &bootstrapResult{}, nil
}

// wait blocks until the bootstrap goroutine for one bind has finished.
func (r *bootstrapRecorder) wait(t *testing.T) string {
	t.Helper()
	select {
	case pid := <-r.done:
		return pid
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bootstrap to run")
		return ""
	}
}

// TestBindProjectStartsBootstrap covers the core of the warm-pool fix: a warm
// sandbox starts with no project, and POST /api/v1/project both assigns the
// project and triggers the workspace bootstrap that used to run unconditionally
// from PROJECT_ID at process start.
func TestBindProjectStartsBootstrap(t *testing.T) {
	srv, rec := testServer(t, nil)
	mux := srv.routes()

	if pid, _ := srv.boundProject(); pid != "" {
		t.Fatalf("sandbox should start unbound, got projectId %q", pid)
	}
	if srv.workspaceReady() {
		t.Fatal("workspace should not be ready before a bind")
	}

	w := postJSON(t, mux, "/api/v1/project", `{"project_id":"proj-123"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("bind status = %d, want 202. Body: %s", w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode bind response: %v", err)
	}
	if resp["project_id"] != "proj-123" {
		t.Errorf("bind response project_id = %v, want proj-123", resp["project_id"])
	}

	if pid, provider := srv.boundProject(); pid != "proj-123" || provider == nil {
		t.Fatalf("after bind: projectId = %q, provider nil = %v", pid, provider == nil)
	}

	if got := rec.wait(t); got != "proj-123" {
		t.Fatalf("bootstrap ran for %q, want proj-123", got)
	}
	waitFor(t, srv.workspaceReady, "workspace ready after bootstrap")

	if got := rec.calls.Load(); got != 1 {
		t.Errorf("bootstrap calls = %d, want 1", got)
	}
	if got := rec.syncStarted.Load(); got != 1 {
		t.Errorf("periodic sync starts = %d, want 1", got)
	}
}

// TestBindProjectRejectsBadInput asserts the bind endpoint validates its input
// instead of scaffolding a workspace under a bogus S3 key.
func TestBindProjectRejectsBadInput(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{"invalid json", `{invalid`, http.StatusBadRequest},
		{"missing project id", `{}`, http.StatusBadRequest},
		{"empty project id", `{"project_id":""}`, http.StatusBadRequest},
		{"path traversal", `{"project_id":"../../etc"}`, http.StatusBadRequest},
		{"whitespace", `{"project_id":"proj 123"}`, http.StatusBadRequest},
		{"too long", fmt.Sprintf(`{"project_id":%q}`, strings.Repeat("a", 129)), http.StatusBadRequest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := testServer(t, nil)
			w := postJSON(t, srv.routes(), "/api/v1/project", tc.body)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d. Body: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if pid, _ := srv.boundProject(); pid != "" {
				t.Errorf("rejected bind should leave the sandbox unbound, got %q", pid)
			}
			if got := rec.calls.Load(); got != 0 {
				t.Errorf("bootstrap calls = %d, want 0 for a rejected bind", got)
			}
		})
	}
}

// TestBindProjectIdempotentAndExclusive asserts re-binding the same project is a
// no-op success (the primary backend may retry), while binding a *different*
// project is rejected — one sandbox serves one workspace on one volume.
func TestBindProjectIdempotentAndExclusive(t *testing.T) {
	srv, rec := testServer(t, nil)
	mux := srv.routes()

	if w := postJSON(t, mux, "/api/v1/project", `{"project_id":"proj-a"}`); w.Code != http.StatusAccepted {
		t.Fatalf("first bind status = %d, want 202", w.Code)
	}
	rec.wait(t)

	if w := postJSON(t, mux, "/api/v1/project", `{"project_id":"proj-a"}`); w.Code != http.StatusOK {
		t.Fatalf("repeat bind status = %d, want 200", w.Code)
	}
	if got := rec.calls.Load(); got != 1 {
		t.Errorf("bootstrap calls = %d, want 1 (repeat bind must not re-bootstrap)", got)
	}

	w := postJSON(t, mux, "/api/v1/project", `{"project_id":"proj-b"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("conflicting bind status = %d, want 409", w.Code)
	}
	if pid, _ := srv.boundProject(); pid != "proj-a" {
		t.Errorf("binding changed to %q after a rejected bind", pid)
	}
}

// TestBindReleasesBindingOnBootstrapFailure asserts a failed bootstrap does not
// leave the sandbox permanently holding a project it never set up, so the bind
// can be retried.
func TestBindReleasesBindingOnBootstrapFailure(t *testing.T) {
	srv, rec := testServer(t, func(ctx context.Context, projectID string) (*bootstrapResult, error) {
		return nil, fmt.Errorf("npm install exploded")
	})

	if w := postJSON(t, srv.routes(), "/api/v1/project", `{"project_id":"proj-x"}`); w.Code != http.StatusAccepted {
		t.Fatalf("bind status = %d, want 202", w.Code)
	}
	rec.wait(t)

	waitFor(t, func() bool {
		pid, _ := srv.boundProject()
		return pid == ""
	}, "binding released after bootstrap failure")

	if srv.workspaceReady() {
		t.Error("workspace must not report ready after a failed bootstrap")
	}
	if got := rec.syncStarted.Load(); got != 0 {
		t.Errorf("periodic sync starts = %d, want 0 after a failed bootstrap", got)
	}
}

// TestProcessHealthIgnoresBinding is the guard against reintroducing the
// original bug: pod readiness must not depend on a bound project, or a warm
// pool Sandbox never becomes Ready and can never be adopted by a claim.
func TestProcessHealthIgnoresBinding(t *testing.T) {
	srv, rec := testServer(t, nil)
	mux := srv.routes()

	for _, path := range []string{"/healthz", "/readyz"} {
		w := get(t, mux, path)
		if w.Code != http.StatusOK {
			t.Fatalf("%s while unbound: status = %d, want 200", path, w.Code)
		}
	}

	// The workspace signal, by contrast, must be 503 until bootstrap completes.
	if w := get(t, mux, "/workspacez"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/workspacez while unbound: status = %d, want 503", w.Code)
	}

	postJSON(t, mux, "/api/v1/project", `{"project_id":"proj-1"}`)
	rec.wait(t)
	waitFor(t, srv.workspaceReady, "workspace ready")

	if w := get(t, mux, "/workspacez"); w.Code != http.StatusOK {
		t.Fatalf("/workspacez after bootstrap: status = %d, want 200", w.Code)
	}
}

// TestWorkspaceEndpointsUnavailableUntilBootstrapped asserts the router/preview
// path cannot serve a half-bootstrapped workspace even though the pod is Ready.
func TestWorkspaceEndpointsUnavailableUntilBootstrapped(t *testing.T) {
	release := make(chan struct{})
	srv, rec := testServer(t, func(ctx context.Context, projectID string) (*bootstrapResult, error) {
		<-release
		return &bootstrapResult{}, nil
	})
	mux := srv.routes()

	cases := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/v1/files", ""},
		{http.MethodGet, "/api/v1/files/src/App.tsx", ""},
		{http.MethodPost, "/api/v1/conversation", `{"prompt":"hello"}`},
	}

	for _, tc := range cases {
		var w *httptest.ResponseRecorder
		if tc.method == http.MethodPost {
			w = postJSON(t, mux, tc.path, tc.body)
		} else {
			w = get(t, mux, tc.path)
		}
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s while unbound: status = %d, want 503", tc.method, tc.path, w.Code)
		}
		if got := w.Header().Get("Retry-After"); got != "5" {
			t.Errorf("%s %s: Retry-After = %q, want 5", tc.method, tc.path, got)
		}
	}

	postJSON(t, mux, "/api/v1/project", `{"project_id":"proj-1"}`)

	// Bound but still bootstrapping: still 503.
	if w := get(t, mux, "/api/v1/files"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("/api/v1/files while bootstrapping: status = %d, want 503", w.Code)
	}

	close(release)
	rec.wait(t)
	waitFor(t, srv.workspaceReady, "workspace ready")
}

// TestStatusReportsBindingState asserts /api/v1/status (the liveness target)
// answers while unbound and exposes the binding state for debugging.
func TestStatusReportsBindingState(t *testing.T) {
	srv, rec := testServer(t, nil)
	mux := srv.routes()

	w := get(t, mux, "/api/v1/status")
	if w.Code != http.StatusOK {
		t.Fatalf("status while unbound = %d, want 200", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to decode status: %v", err)
	}
	if body["bound"] != false || body["project_id"] != "" {
		t.Errorf("unbound status body = %v", body)
	}

	postJSON(t, mux, "/api/v1/project", `{"project_id":"proj-9"}`)
	rec.wait(t)
	waitFor(t, srv.workspaceReady, "workspace ready")

	w = get(t, mux, "/api/v1/status")
	body = map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to decode status: %v", err)
	}
	if body["bound"] != true || body["project_id"] != "proj-9" || body["workspace_ready"] != true {
		t.Errorf("bound status body = %v", body)
	}
}

// TestShutdownStopsSyncAndReportsBackup asserts teardown stops the periodic S3
// sync and only asks for a final backup when a project was actually bound.
func TestShutdownStopsSyncAndReportsBackup(t *testing.T) {
	t.Run("bound sandbox is backed up", func(t *testing.T) {
		srv, rec := testServer(t, nil)
		postJSON(t, srv.routes(), "/api/v1/project", `{"project_id":"proj-7"}`)
		rec.wait(t)
		waitFor(t, srv.workspaceReady, "workspace ready")

		projectID, backup := srv.Shutdown()
		if projectID != "proj-7" || !backup {
			t.Fatalf("Shutdown = (%q, %v), want (proj-7, true)", projectID, backup)
		}
		if got := rec.syncStopped.Load(); got != 1 {
			t.Errorf("periodic sync stops = %d, want 1", got)
		}
	})

	t.Run("unbound sandbox is not backed up", func(t *testing.T) {
		srv, rec := testServer(t, nil)
		projectID, backup := srv.Shutdown()
		if projectID != "" || backup {
			t.Fatalf("Shutdown = (%q, %v), want (\"\", false)", projectID, backup)
		}
		if got := rec.syncStopped.Load(); got != 0 {
			t.Errorf("periodic sync stops = %d, want 0", got)
		}
	})
}

// TestBindFromProjectIDEnv covers the preserved local/dev fallback: binding
// directly (as main does when PROJECT_ID is set) behaves like the HTTP bind.
func TestBindFromProjectIDEnv(t *testing.T) {
	srv, rec := testServer(t, nil)

	started, err := srv.Bind("local-test-project")
	if err != nil {
		t.Fatalf("Bind returned error: %v", err)
	}
	if !started {
		t.Fatal("Bind on an unbound sandbox should report that it started bootstrap")
	}
	if got := rec.wait(t); got != "local-test-project" {
		t.Fatalf("bootstrap ran for %q", got)
	}
	waitFor(t, srv.workspaceReady, "workspace ready")
}

// TestWriteWorkspaceReadiness covers the workspace-readiness gate behind /workspacez.
// Pod-level readiness (/healthz, /readyz) deliberately ignores this signal so a
// warm, unbound sandbox can still become Ready and be adopted by a claim; this
// gate is what keeps the Sandbox Router from forwarding preview traffic to a
// workspace whose Vite dev server is not listening yet.
func TestWriteWorkspaceReadiness(t *testing.T) {
	tests := []struct {
		name           string
		ready          bool
		wantStatus     int
		wantBody       string
		wantRetryAfter string
	}{
		{
			name:           "not ready during bootstrap",
			ready:          false,
			wantStatus:     http.StatusServiceUnavailable,
			wantBody:       "BOOTSTRAPPING",
			wantRetryAfter: "5",
		},
		{
			name:       "ready after bootstrap",
			ready:      true,
			wantStatus: http.StatusOK,
			wantBody:   "OK",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeWorkspaceReadiness(rec, tc.ready)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := rec.Body.String(); got != tc.wantBody {
				t.Fatalf("body = %q, want %q", got, tc.wantBody)
			}
			if got := rec.Header().Get("Retry-After"); got != tc.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
			}
		})
	}
}

func postJSON(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// waitFor polls cond until it is true, failing the test on timeout. Bootstrap
// completion and the readiness flip happen on a background goroutine.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
