package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mmjsmohit/amiable/internal/agent"
	"github.com/mmjsmohit/amiable/internal/bindauth"
	"github.com/mmjsmohit/amiable/internal/llm"
	"github.com/mmjsmohit/amiable/internal/ws"
)

// testBindSecret is the shared secret both sides of the bind use in tests. The
// bind endpoint fails closed without one, so every test that posts a bind has to
// sign it.
const testBindSecret = "test-bind-secret-0123456789"

// testSandboxID is the sandbox the bind requests in these tests are routed to.
// The signature covers the router's routing triple, so the headers that select
// the target and the fields that are signed have to agree or the bind is a
// forgery by construction.
const testSandboxID = "sb-test-1"

// stubProvider is a no-op llm.Provider; bind only needs one to be constructible.
type stubProvider struct{}

func (stubProvider) ChatCompletion(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	return &llm.ChatResponse{}, nil
}

type conversationProvider struct {
	req llm.ChatRequest
}

func (p *conversationProvider) ChatCompletion(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	p.req = req
	return &llm.ChatResponse{Content: "AMIABLE_DEPLOY_SMOKE_OK"}, nil
}

// testServer builds an unbound agentServer whose bootstrap is a stub, and
// returns it alongside the projects it was asked to bootstrap.
func testServer(t *testing.T, bootstrap func(ctx context.Context, projectID string) (*bootstrapResult, error)) (*agentServer, *bootstrapRecorder) {
	t.Helper()
	return testServerWithSecret(t, testBindSecret, bootstrap)
}

// testServerWithSecret is testServer with an explicit bind secret, so the
// fail-closed behaviour of an unconfigured sandbox can be exercised too.
func testServerWithSecret(t *testing.T, bindSecret string, bootstrap func(ctx context.Context, projectID string) (*bootstrapResult, error)) (*agentServer, *bootstrapRecorder) {
	t.Helper()

	rec := &bootstrapRecorder{done: make(chan string, 4)}
	if bootstrap == nil {
		bootstrap = rec.succeed
	}

	wsServer := ws.NewServer()
	dir := t.TempDir()
	srv := newAgentServer(
		context.Background(),
		bindSecret,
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

	w := postBind(t, mux, `{"project_id":"proj-123"}`)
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
			w := postBind(t, srv.routes(), tc.body)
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

	if w := postBind(t, mux, `{"project_id":"proj-a"}`); w.Code != http.StatusAccepted {
		t.Fatalf("first bind status = %d, want 202", w.Code)
	}
	rec.wait(t)

	if w := postBind(t, mux, `{"project_id":"proj-a"}`); w.Code != http.StatusOK {
		t.Fatalf("repeat bind status = %d, want 200", w.Code)
	}
	if got := rec.calls.Load(); got != 1 {
		t.Errorf("bootstrap calls = %d, want 1 (repeat bind must not re-bootstrap)", got)
	}

	w := postBind(t, mux, `{"project_id":"proj-b"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("conflicting bind status = %d, want 409", w.Code)
	}
	if pid, _ := srv.boundProject(); pid != "proj-a" {
		t.Errorf("binding changed to %q after a rejected bind", pid)
	}
}

// TestBootstrapRetriesThenFailsTerminally asserts a failing bootstrap is retried
// a bounded number of times and then gives up, keeping the project reservation.
//
// Keeping the reservation is deliberate. Releasing it would let a *different*
// project be bound to a volume that already holds the remains of this project's
// half-built workspace. Holding it means the volume can only ever be finished
// for the project it belongs to, and the claim stays attributable so the primary
// backend can reclaim it. The terminal failure is published instead, so callers
// stop polling rather than waiting forever for a workspace that will never come.
func TestBootstrapRetriesThenFailsTerminally(t *testing.T) {
	srv, rec := testServer(t, func(ctx context.Context, projectID string) (*bootstrapResult, error) {
		return nil, fmt.Errorf("npm install exploded")
	})
	srv.retryDelay = time.Millisecond
	mux := srv.routes()

	if w := postBind(t, mux, `{"project_id":"proj-x"}`); w.Code != http.StatusAccepted {
		t.Fatalf("bind status = %d, want 202", w.Code)
	}

	waitFor(t, func() bool {
		_, state, _ := srv.bindingState()
		return state == "failed"
	}, "bootstrap to fail terminally")

	if got := rec.calls.Load(); got != int32(bootstrapAttempts) {
		t.Errorf("bootstrap calls = %d, want %d (every attempt should be tried)", got, bootstrapAttempts)
	}
	if pid, _ := srv.boundProject(); pid != "proj-x" {
		t.Errorf("project reservation = %q, want it retained as proj-x", pid)
	}
	if srv.workspaceReady() {
		t.Error("workspace must not report ready after a failed bootstrap")
	}
	if got := rec.syncStarted.Load(); got != 0 {
		t.Errorf("periodic sync starts = %d, want 0 after a failed bootstrap", got)
	}

	// The failure is terminal and must be advertised as such: /api/v1/status
	// carries bootstrap_error, and workspace endpoints answer 503 *without*
	// Retry-After so clients surface the error instead of polling forever.
	var status map[string]any
	if err := json.Unmarshal(get(t, mux, "/api/v1/status").Body.Bytes(), &status); err != nil {
		t.Fatalf("failed to decode status: %v", err)
	}
	if status["status"] != "failed" {
		t.Errorf("status = %v, want failed", status["status"])
	}
	if msg, _ := status["bootstrap_error"].(string); !strings.Contains(msg, "npm install exploded") {
		t.Errorf("bootstrap_error = %q, want it to mention the failure", msg)
	}

	w := get(t, mux, "/api/v1/files")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("/api/v1/files after terminal failure: status = %d, want 503", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q, want it omitted so clients stop polling", got)
	}
}

// TestRebindRetriesAfterTerminalFailure asserts re-issuing the bind for the same
// project is the recovery path once bootstrap has failed terminally, and that a
// retry can succeed. This is what stops a failed bootstrap from holding a warm
// pool member hostage with no way back.
func TestRebindRetriesAfterTerminalFailure(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	srv, rec := testServer(t, func(ctx context.Context, projectID string) (*bootstrapResult, error) {
		if fail.Load() {
			return nil, fmt.Errorf("s3 download failed")
		}
		return &bootstrapResult{}, nil
	})
	srv.retryDelay = time.Millisecond
	mux := srv.routes()

	postBind(t, mux, `{"project_id":"proj-r"}`)
	waitFor(t, func() bool {
		_, state, _ := srv.bindingState()
		return state == "failed"
	}, "bootstrap to fail terminally")

	// A bind for a *different* project is still refused: the volume belongs to
	// proj-r and must not be handed over half-built.
	if w := postBind(t, mux, `{"project_id":"proj-other"}`); w.Code != http.StatusConflict {
		t.Fatalf("conflicting bind after failure: status = %d, want 409", w.Code)
	}

	fail.Store(false)
	if w := postBind(t, mux, `{"project_id":"proj-r"}`); w.Code != http.StatusAccepted {
		t.Fatalf("retry bind status = %d, want 202. Body: %s", w.Code, w.Body.String())
	}

	waitFor(t, srv.workspaceReady, "workspace ready after retried bootstrap")
	if _, state, bootstrapErr := srv.bindingState(); state != "ready" || bootstrapErr != "" {
		t.Errorf("after recovery: state = %q, bootstrapErr = %q", state, bootstrapErr)
	}
	if got := rec.syncStarted.Load(); got != 1 {
		t.Errorf("periodic sync starts = %d, want 1", got)
	}
}

// TestRebindWhileBootstrappingDoesNotRace asserts a repeat bind arriving while
// the first bootstrap is still running is an idempotent no-op, not a second
// bootstrap racing the first over the same workspace directory.
func TestRebindWhileBootstrappingDoesNotRace(t *testing.T) {
	release := make(chan struct{})
	srv, rec := testServer(t, func(ctx context.Context, projectID string) (*bootstrapResult, error) {
		<-release
		return &bootstrapResult{}, nil
	})
	mux := srv.routes()

	if w := postBind(t, mux, `{"project_id":"proj-slow"}`); w.Code != http.StatusAccepted {
		t.Fatalf("first bind status = %d, want 202", w.Code)
	}

	waitFor(t, func() bool { return rec.calls.Load() == 1 }, "the first bootstrap to start")

	// Hammer the endpoint while bootstrap is blocked.
	for i := 0; i < 5; i++ {
		if w := postBind(t, mux, `{"project_id":"proj-slow"}`); w.Code != http.StatusOK {
			t.Fatalf("repeat bind while bootstrapping: status = %d, want 200", w.Code)
		}
	}
	if got := rec.calls.Load(); got != 1 {
		t.Fatalf("bootstrap calls = %d, want 1 while the first is still in flight", got)
	}

	close(release)
	rec.wait(t)
	waitFor(t, srv.workspaceReady, "workspace ready")
	if got := rec.calls.Load(); got != 1 {
		t.Errorf("bootstrap calls = %d, want 1 in total", got)
	}
}

// TestConcurrentBindsElectOneWinner asserts that when several binds land at once
// exactly one is accepted. A sandbox serves one workspace on one volume, so a
// race must not end with two projects believing they own it.
func TestConcurrentBindsElectOneWinner(t *testing.T) {
	release := make(chan struct{})
	srv, rec := testServer(t, func(ctx context.Context, projectID string) (*bootstrapResult, error) {
		<-release
		return &bootstrapResult{}, nil
	})
	mux := srv.routes()

	const n = 8
	var accepted, conflicted atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			w := postBind(t, mux, fmt.Sprintf(`{"project_id":"proj-%d"}`, i))
			switch w.Code {
			case http.StatusAccepted:
				accepted.Add(1)
			case http.StatusConflict:
				conflicted.Add(1)
			default:
				t.Errorf("bind status = %d, want 202 or 409", w.Code)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := accepted.Load(); got != 1 {
		t.Errorf("accepted binds = %d, want exactly 1", got)
	}
	if got := conflicted.Load(); got != n-1 {
		t.Errorf("conflicting binds = %d, want %d", got, n-1)
	}
	// The accepted HTTP handler schedules bootstrap asynchronously. Winning the
	// bind does not guarantee that goroutine has reached the recorder before all
	// request goroutines return, especially under the race detector.
	waitFor(t, func() bool { return rec.calls.Load() == 1 }, "winning bootstrap to start")
	if got := rec.calls.Load(); got != 1 {
		t.Errorf("bootstrap calls = %d, want 1", got)
	}

	close(release)
	rec.wait(t)
	waitFor(t, srv.workspaceReady, "workspace ready")
}

// TestShutdownDuringBootstrapAbandonsRetries asserts cancelling the bootstrap
// context stops the retry loop instead of blocking shutdown for the full backoff.
func TestShutdownDuringBootstrapAbandonsRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	wsServer := ws.NewServer()
	rec := &bootstrapRecorder{done: make(chan string, 8)}
	entered := make(chan struct{}, 1)
	srv := newAgentServer(
		ctx,
		testBindSecret,
		wsServer,
		agent.NewRegistry(t.TempDir(), wsServer),
		func(projectID string) (llm.Provider, error) { return stubProvider{}, nil },
		func(ctx context.Context, projectID string) (*bootstrapResult, error) {
			rec.calls.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
		func(projectID string) func() { return func() {} },
	)
	// A long backoff: if shutdown did not short-circuit the retry loop, Shutdown
	// would block on it and the test would time out.
	srv.retryDelay = time.Hour

	if w := postBind(t, srv.routes(), `{"project_id":"proj-s"}`); w.Code != http.StatusAccepted {
		t.Fatalf("bind status = %d, want 202", w.Code)
	}
	<-entered

	cancel()
	done := make(chan struct{})
	go func() {
		srv.Shutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown blocked on an in-flight bootstrap retry")
	}

	if got := rec.calls.Load(); got != 1 {
		t.Errorf("bootstrap calls = %d, want 1 (shutdown must not start a retry)", got)
	}
	if srv.workspaceReady() {
		t.Error("workspace must not report ready after a cancelled bootstrap")
	}
}

// TestBindRequiresValidSignature is the regression guard for the impersonation
// hole: POST /api/v1/project is reachable through the public, unauthenticated
// Sandbox Router, and binding decides whose S3 workspace this sandbox downloads
// and then serves over its equally unauthenticated file API. Reachability alone
// must never be enough.
func TestBindRequiresValidSignature(t *testing.T) {
	body := `{"project_id":"victim-project"}`

	tests := []struct {
		name       string
		secret     string // the secret used to sign; "" means send no signature
		at         time.Time
		wantStatus int
	}{
		{"unsigned request", "", time.Now(), http.StatusUnauthorized},
		{"signed with the wrong secret", "attacker-secret", time.Now(), http.StatusUnauthorized},
		{"replayed after the signature aged out", testBindSecret, time.Now().Add(-bindauth.MaxAge - time.Minute), http.StatusUnauthorized},
		{"timestamp too far in the future", testBindSecret, time.Now().Add(2 * bindauth.MaxFutureSkew), http.StatusUnauthorized},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := testServer(t, nil)
			w := postSignedBind(t, srv.routes(), body, tc.secret, tc.at)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d. Body: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if pid, _ := srv.boundProject(); pid != "" {
				t.Errorf("unauthenticated bind bound the sandbox to %q", pid)
			}
			if got := rec.calls.Load(); got != 0 {
				t.Errorf("bootstrap calls = %d, want 0 for a rejected bind", got)
			}
		})
	}

	t.Run("signature must cover the body", func(t *testing.T) {
		srv, rec := testServer(t, nil)
		// Sign one project ID, then swap the payload for another: an attacker who
		// captured a legitimate bind must not be able to retarget it.
		signed := `{"project_id":"proj-legit"}`
		req := newBindRequest(body)
		ts, sig, err := bindauth.NewSigner(testBindSecret).Sign(bindauth.RequestFromHTTP(req), []byte(signed), time.Now())
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		req.Header.Set(bindauth.TimestampHeader, ts)
		req.Header.Set(bindauth.SignatureHeader, sig)
		w := httptest.NewRecorder()
		srv.routes().ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("tampered body: status = %d, want 401", w.Code)
		}
		if pid, _ := srv.boundProject(); pid != "" {
			t.Errorf("tampered bind bound the sandbox to %q", pid)
		}
		if got := rec.calls.Load(); got != 0 {
			t.Errorf("bootstrap calls = %d, want 0", got)
		}
	})

	// A signature is issued for ONE sandbox. Replaying a captured bind against a
	// different pool member would burn a second warm sandbox and hand out another
	// copy of that project's workspace, so the routing triple is signed too.
	t.Run("signature must cover the routing triple", func(t *testing.T) {
		for _, header := range []string{"X-Sandbox-ID", "X-Sandbox-Namespace", "X-Sandbox-Port"} {
			t.Run(header, func(t *testing.T) {
				srv, rec := testServer(t, nil)
				req := newBindRequest(body)
				ts, sig, err := bindauth.NewSigner(testBindSecret).Sign(bindauth.RequestFromHTTP(req), []byte(body), time.Now())
				if err != nil {
					t.Fatalf("Sign: %v", err)
				}
				// Re-aim the delivered request after signing it.
				req.Header.Set(header, "re-aimed")
				req.Header.Set(bindauth.TimestampHeader, ts)
				req.Header.Set(bindauth.SignatureHeader, sig)
				w := httptest.NewRecorder()
				srv.routes().ServeHTTP(w, req)

				if w.Code != http.StatusUnauthorized {
					t.Fatalf("re-aimed %s: status = %d, want 401. Body: %s", header, w.Code, w.Body.String())
				}
				if pid, _ := srv.boundProject(); pid != "" {
					t.Errorf("re-aimed bind bound the sandbox to %q", pid)
				}
				if got := rec.calls.Load(); got != 0 {
					t.Errorf("bootstrap calls = %d, want 0", got)
				}
			})
		}
	})

	// Signing the routing triple only means anything if the header is what
	// selected the target. A subdomain-routed bind arrives with no header, so its
	// signature would cover an empty ID and could be re-aimed by changing the
	// hostname; refuse it instead of verifying something re-aimable.
	t.Run("unrouted bind is refused before verification", func(t *testing.T) {
		srv, rec := testServer(t, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/project", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		ts, sig, err := bindauth.NewSigner(testBindSecret).Sign(bindauth.RequestFromHTTP(req), []byte(body), time.Now())
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		req.Header.Set(bindauth.TimestampHeader, ts)
		req.Header.Set(bindauth.SignatureHeader, sig)
		w := httptest.NewRecorder()
		srv.routes().ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("unrouted bind: status = %d, want 400. Body: %s", w.Code, w.Body.String())
		}
		if pid, _ := srv.boundProject(); pid != "" {
			t.Errorf("unrouted bind bound the sandbox to %q", pid)
		}
		if got := rec.calls.Load(); got != 0 {
			t.Errorf("bootstrap calls = %d, want 0", got)
		}
	})
}

// TestBindRejectsOversizedBody asserts an over-cap body is refused rather than
// truncated. io.LimitReader does not report that more bytes followed, so reading
// only the cap would accept a request on the strength of a signed prefix and
// silently discard an unsigned tail — "the signature covers the exact HTTP
// entity" has to stay literally true. The body here is validly signed, so the
// 413 can only come from the size check.
func TestBindRejectsOversizedBody(t *testing.T) {
	srv, rec := testServer(t, nil)

	// A complete, signed JSON object padded past the cap with an ignored field.
	body := `{"project_id":"proj-1","pad":"` + strings.Repeat("a", maxBindBodyBytes) + `"}`
	if len(body) <= maxBindBodyBytes {
		t.Fatalf("test body is %d bytes, want more than the %d-byte cap", len(body), maxBindBodyBytes)
	}
	w := postSignedBind(t, srv.routes(), body, testBindSecret, time.Now())

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413. Body: %s", w.Code, w.Body.String())
	}
	if pid, _ := srv.boundProject(); pid != "" {
		t.Errorf("oversized bind bound the sandbox to %q", pid)
	}
	if got := rec.calls.Load(); got != 0 {
		t.Errorf("bootstrap calls = %d, want 0", got)
	}
}

// TestBindFailsClosedWithoutSecret asserts a sandbox deployed without the shared
// secret rejects every bind rather than degrading to "no authentication". A
// missing SANDBOX_BIND_SECRET must not silently reopen the impersonation hole.
func TestBindFailsClosedWithoutSecret(t *testing.T) {
	srv, rec := testServerWithSecret(t, "", nil)
	mux := srv.routes()

	// Even a correctly-signed request cannot get in, because there is nothing to
	// verify it against.
	for _, secret := range []string{"", testBindSecret} {
		w := postSignedBind(t, mux, `{"project_id":"proj-1"}`, secret, time.Now())
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("bind with secret %q: status = %d, want 503. Body: %s", secret, w.Code, w.Body.String())
		}
	}
	if pid, _ := srv.boundProject(); pid != "" {
		t.Errorf("unconfigured sandbox bound to %q", pid)
	}
	if got := rec.calls.Load(); got != 0 {
		t.Errorf("bootstrap calls = %d, want 0", got)
	}

	// Process health is unaffected: the pod still becomes Ready and stays
	// adoptable, it just cannot be bound.
	if w := get(t, mux, "/readyz"); w.Code != http.StatusOK {
		t.Errorf("/readyz without a bind secret: status = %d, want 200", w.Code)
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

	postBind(t, mux, `{"project_id":"proj-1"}`)
	rec.wait(t)
	waitFor(t, srv.workspaceReady, "workspace ready")

	if w := get(t, mux, "/workspacez"); w.Code != http.StatusOK {
		t.Fatalf("/workspacez after bootstrap: status = %d, want 200", w.Code)
	}
}

// TestWorkspaceEndpointsUnavailableUntilBootstrapped asserts the agent API on
// port 5000 refuses to serve a half-bootstrapped workspace even though the pod is
// Ready. This covers only the endpoints this process handles; the preview on port
// 3000 is Vite's own listener and is not gated here.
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

	postBind(t, mux, `{"project_id":"proj-1"}`)

	// Bound but still bootstrapping: still 503.
	if w := get(t, mux, "/api/v1/files"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("/api/v1/files while bootstrapping: status = %d, want 503", w.Code)
	}

	close(release)
	rec.wait(t)
	waitFor(t, srv.workspaceReady, "workspace ready")
}

func TestStatelessConversationUsesEndpointWithoutToolsOrHistory(t *testing.T) {
	srv, rec := testServer(t, nil)
	mux := srv.routes()
	postBind(t, mux, `{"project_id":"deploy-smoke"}`)
	rec.wait(t)
	waitFor(t, srv.workspaceReady, "workspace ready")

	provider := &conversationProvider{}
	srv.mu.Lock()
	srv.provider = provider
	srv.mu.Unlock()

	body := `{"prompt":"Return exactly AMIABLE_DEPLOY_SMOKE_OK and nothing else.","stateless":true}`
	if w := postJSON(t, mux, "/api/v1/conversation", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned stateless conversation status = %d, want 401", w.Code)
	}
	w := postSignedConversation(t, mux, body, testBindSecret)
	if w.Code != http.StatusOK {
		t.Fatalf("conversation status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := strings.TrimSpace(w.Body.String()); got != `{"response":"AMIABLE_DEPLOY_SMOKE_OK"}` {
		t.Fatalf("conversation body = %s", got)
	}
	if len(provider.req.Tools) != 0 || len(provider.req.Messages) != 2 {
		t.Fatalf("stateless provider request exposed tools/history: %#v", provider.req)
	}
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

	postBind(t, mux, `{"project_id":"proj-9"}`)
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
		postBind(t, srv.routes(), `{"project_id":"proj-7"}`)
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
// warm, unbound sandbox can still become Ready and be adopted by a claim.
//
// /workspacez is advisory, not enforcing: preview traffic is proxied straight to
// port 3000 and never consults it, so this endpoint does not and cannot stop the
// Sandbox Router forwarding a request to a sandbox whose Vite dev server is not
// listening yet (that request gets a 502). It is the signal clients poll on
// before showing the preview.
func TestWriteWorkspaceReadiness(t *testing.T) {
	tests := []struct {
		name           string
		state          string
		bootstrapErr   string
		wantStatus     int
		wantBody       string
		wantRetryAfter string
		wantState      string
	}{
		{
			name:           "unbound",
			state:          "unbound",
			wantStatus:     http.StatusServiceUnavailable,
			wantBody:       "BOOTSTRAPPING",
			wantRetryAfter: "5",
		},
		{
			name:           "not ready during bootstrap",
			state:          "bootstrapping",
			wantStatus:     http.StatusServiceUnavailable,
			wantBody:       "BOOTSTRAPPING",
			wantRetryAfter: "5",
		},
		{
			name:       "ready after bootstrap",
			state:      "ready",
			wantStatus: http.StatusOK,
			wantBody:   "OK",
		},
		// A terminal failure must not be advertised as "come back in 5 seconds":
		// bootstrap has exhausted its retries, so a client following Retry-After
		// would poll forever with no way to tell "not yet" from "never".
		{
			name:         "terminal failure names the error and does not ask for a retry",
			state:        "failed",
			bootstrapErr: "npm install exited 1",
			wantStatus:   http.StatusServiceUnavailable,
			wantBody:     "FAILED: npm install exited 1",
			wantState:    "failed",
		},
		{
			name:       "terminal failure without a recorded error",
			state:      "failed",
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "FAILED",
			wantState:  "failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeWorkspaceReadiness(rec, tc.state, tc.bootstrapErr)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := rec.Body.String(); got != tc.wantBody {
				t.Fatalf("body = %q, want %q", got, tc.wantBody)
			}
			if got := rec.Header().Get("Retry-After"); got != tc.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
			}
			if got := rec.Header().Get("X-Workspace-State"); got != tc.wantState {
				t.Fatalf("X-Workspace-State = %q, want %q", got, tc.wantState)
			}
		})
	}
}

// TestWorkspacezReportsTerminalFailure is the end-to-end version of the case
// above: after bootstrap exhausts its retries, /workspacez must say so on the
// wire. A client that only ever sees 503 + Retry-After cannot distinguish a
// sandbox that is still working from one that never will be, and was previously
// told to poll forever.
func TestWorkspacezReportsTerminalFailure(t *testing.T) {
	srv, _ := testServer(t, func(ctx context.Context, projectID string) (*bootstrapResult, error) {
		return nil, errors.New("rehydrate refused")
	})
	// Retry instantly: the point is the terminal state, not the backoff.
	srv.retryDelay = time.Millisecond
	mux := srv.routes()

	if w := postBind(t, mux, `{"project_id":"proj-1"}`); w.Code != http.StatusAccepted {
		t.Fatalf("bind: status = %d, want 202. Body: %s", w.Code, w.Body.String())
	}
	waitFor(t, func() bool {
		_, state, _ := srv.bindingState()
		return state == "failed"
	}, "bootstrap to fail terminally")

	w := get(t, mux, "/workspacez")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	if got := w.Header().Get("X-Workspace-State"); got != "failed" {
		t.Errorf("X-Workspace-State = %q, want %q", got, "failed")
	}
	if got := w.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q, want it absent after a terminal failure", got)
	}
	if got := w.Body.String(); !strings.Contains(got, "rehydrate refused") {
		t.Errorf("body = %q, want it to name the bootstrap failure", got)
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

// postBind posts a bind request signed with testBindSecret, the way the primary
// backend does. Bind is the one endpoint that authenticates its caller, so the
// unsigned postJSON helper cannot be used for it.
func postBind(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	return postSignedBind(t, h, body, testBindSecret, time.Now())
}

// postSignedBind posts a bind signed with an arbitrary secret at an arbitrary
// time, so tests can forge, stale-date and omit signatures.
func postSignedBind(t *testing.T, h http.Handler, body, secret string, at time.Time) *httptest.ResponseRecorder {
	t.Helper()
	req := newBindRequest(body)
	if secret != "" {
		ts, sig, err := bindauth.NewSigner(secret).Sign(bindauth.RequestFromHTTP(req), []byte(body), at)
		if err != nil {
			t.Fatalf("failed to sign test bind request: %v", err)
		}
		req.Header.Set(bindauth.TimestampHeader, ts)
		req.Header.Set(bindauth.SignatureHeader, sig)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// newBindRequest builds an unsigned bind request routed the way the Sandbox
// Router routes one: by the X-Sandbox-* headers. The agent refuses a bind that
// arrives without X-Sandbox-ID, because a subdomain-routed request's signature
// would cover an empty ID and stay re-aimable at any other sandbox.
func newBindRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/project", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(bindauth.SandboxIDHeader, testSandboxID)
	req.Header.Set(bindauth.SandboxNamespaceHeader, "default")
	req.Header.Set(bindauth.SandboxPortHeader, "5000")
	return req
}

func postSignedConversation(t *testing.T, h http.Handler, body, secret string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/conversation", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(bindauth.SandboxIDHeader, testSandboxID)
	req.Header.Set(bindauth.SandboxNamespaceHeader, "default")
	req.Header.Set(bindauth.SandboxPortHeader, "5000")
	ts, sig, err := bindauth.NewSigner(secret).Sign(bindauth.RequestFromHTTP(req), []byte(body), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(bindauth.TimestampHeader, ts)
	req.Header.Set(bindauth.SignatureHeader, sig)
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
