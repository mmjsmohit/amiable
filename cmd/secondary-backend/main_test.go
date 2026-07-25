package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mmjsmohit/amiable/internal/agent"
)

// TestWriteReadiness covers the readiness gate behind /healthz and /readyz.
// Before this existed, /healthz answered 200 unconditionally and the Sandbox
// Router happily forwarded preview traffic to a pod whose Vite dev server was
// not listening yet.
func TestWriteReadiness(t *testing.T) {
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
			writeReadiness(rec, tc.ready)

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

// TestReadinessFlagTransition asserts the endpoints observe the atomic flag, so
// a handler registered before bootstrap finishes still flips to 200 afterwards
// (the flag is read per request, not captured at registration time).
func TestReadinessFlagTransition(t *testing.T) {
	var ready atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeReadiness(w, ready.Load())
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		writeReadiness(w, ready.Load())
	})

	for _, path := range []string{"/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s before bootstrap: status = %d, want 503", path, rec.Code)
		}
	}

	ready.Store(true)

	for _, path := range []string{"/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s after bootstrap: status = %d, want 200", path, rec.Code)
		}
	}
}

// TestResourcesPointerNilUntilBootstrap documents the contract the conversation
// handler relies on: a nil resources pointer means "still bootstrapping", and
// the handler must not dereference it (previously it closed over a *sql.DB that
// was opened before the server started listening).
func TestResourcesPointerNilUntilBootstrap(t *testing.T) {
	var resources atomic.Pointer[bootstrapResult]

	if resources.Load() != nil {
		t.Fatal("resources should start nil")
	}

	resources.Store(&bootstrapResult{db: &sql.DB{}})

	res := resources.Load()
	if res == nil || res.db == nil {
		t.Fatal("resources should expose the bootstrapped database once stored")
	}
}

// TestFirstEnv covers the S3 variable-name fallback: sandbox-template.yaml
// injects the canonical S3_BUCKET-style names, but the primary backend's older
// S3_BUCKET_NAME-style names are accepted too so one env file serves both.
func TestFirstEnv(t *testing.T) {
	t.Run("prefers the first key", func(t *testing.T) {
		t.Setenv("S3_BUCKET", "canonical")
		t.Setenv("S3_BUCKET_NAME", "legacy")
		if got := firstEnv("S3_BUCKET", "S3_BUCKET_NAME"); got != "canonical" {
			t.Fatalf("firstEnv = %q, want %q", got, "canonical")
		}
	})

	t.Run("falls back to the legacy key", func(t *testing.T) {
		t.Setenv("S3_BUCKET", "")
		t.Setenv("S3_BUCKET_NAME", "legacy")
		if got := firstEnv("S3_BUCKET", "S3_BUCKET_NAME"); got != "legacy" {
			t.Fatalf("firstEnv = %q, want %q", got, "legacy")
		}
	})

	t.Run("empty when nothing is set", func(t *testing.T) {
		t.Setenv("S3_BUCKET", "")
		t.Setenv("S3_BUCKET_NAME", "")
		if got := firstEnv("S3_BUCKET", "S3_BUCKET_NAME"); got != "" {
			t.Fatalf("firstEnv = %q, want empty", got)
		}
	})
}

// TestRetryBootstrapSucceedsAfterTransientFailures is the regression test for a
// transient S3 or npm-registry error permanently wedging a sandbox: bootstrap
// used to run once and, on failure, leave readiness at 503 forever while
// liveness kept returning 200, so Kubernetes never replaced the pod.
func TestRetryBootstrapSucceedsAfterTransientFailures(t *testing.T) {
	shortenBackoff(t)

	calls := 0
	want := &bootstrapResult{}
	got, err := retryBootstrap(context.Background(), func(context.Context) (*bootstrapResult, error) {
		calls++
		if calls < bootstrapAttempts {
			return nil, errors.New("transient S3 failure")
		}
		return want, nil
	})
	if err != nil {
		t.Fatalf("retryBootstrap returned an error despite a later success: %v", err)
	}
	if got != want {
		t.Error("retryBootstrap did not return the successful result")
	}
	if calls != bootstrapAttempts {
		t.Errorf("attempts = %d, want %d", calls, bootstrapAttempts)
	}
}

func TestRetryBootstrapGivesUpAfterAllAttempts(t *testing.T) {
	shortenBackoff(t)

	sentinel := errors.New("npm registry unreachable")
	calls := 0
	_, err := retryBootstrap(context.Background(), func(context.Context) (*bootstrapResult, error) {
		calls++
		return nil, sentinel
	})
	if err == nil {
		t.Fatal("retryBootstrap succeeded despite every attempt failing")
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("error = %v, want it to wrap the underlying failure", err)
	}
	if calls != bootstrapAttempts {
		t.Errorf("attempts = %d, want exactly %d (bounded retries)", calls, bootstrapAttempts)
	}
}

func TestRetryBootstrapStopsOnContextCancellation(t *testing.T) {
	shortenBackoff(t)

	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := retryBootstrap(ctx, func(context.Context) (*bootstrapResult, error) {
		calls++
		cancel()
		return nil, errors.New("failure during teardown")
	})
	if err == nil {
		t.Fatal("retryBootstrap succeeded despite cancellation")
	}
	if calls != 1 {
		t.Errorf("attempts = %d, want 1 (cancellation must stop retrying)", calls)
	}
}

// shortenBackoff removes the real retry delay for the duration of a test.
func shortenBackoff(t *testing.T) {
	t.Helper()
	original := bootstrapRetryBackoff
	bootstrapRetryBackoff = time.Millisecond
	t.Cleanup(func() { bootstrapRetryBackoff = original })
}

// TestRetryBootstrapStopsOnTerminalError covers the fast-fail path: a
// deterministic failure (unusable workspace, broken dev script) fails
// identically on every attempt, so retrying only delays the pod replacement
// that would actually fix it.
func TestRetryBootstrapStopsOnTerminalError(t *testing.T) {
	shortenBackoff(t)

	calls := 0
	_, err := retryBootstrap(context.Background(), func(context.Context) (*bootstrapResult, error) {
		calls++
		return nil, fmt.Errorf("workspace has no package.json: %w", agent.ErrTerminal)
	})
	if err == nil {
		t.Fatal("retryBootstrap succeeded despite a terminal error")
	}
	if calls != 1 {
		t.Errorf("attempts = %d, want 1 (a terminal error must not be retried)", calls)
	}
	if !strings.Contains(err.Error(), "unrecoverable") {
		t.Errorf("error = %v, want it to be reported as unrecoverable", err)
	}
}

// TestPeriodicSyncSkipsUntilBootstrapped covers the data-loss guard on the
// periodic safety sync. DownloadWorkspace extracts straight into the live
// workspace directory, so a restore that fails midway leaves a partial tree;
// uploading that would overwrite the last valid remote copy of the user's
// project. The sync must therefore stay silent until bootstrap has latched, and
// resume once it has.
func TestPeriodicSyncSkipsUntilBootstrapped(t *testing.T) {
	original := periodicSyncInterval
	periodicSyncInterval = time.Millisecond
	t.Cleanup(func() { periodicSyncInterval = original })

	var bootstrapped, uploads atomic.Bool
	synced := make(chan struct{}, 1)
	stop := runPeriodicSync(bootstrapped.Load, func() {
		uploads.Store(true)
		select {
		case synced <- struct{}{}:
		default:
		}
	})
	t.Cleanup(stop)

	// Give the ticker many chances to fire while bootstrap is incomplete.
	time.Sleep(50 * time.Millisecond)
	if uploads.Load() {
		t.Fatal("periodic sync uploaded a workspace before bootstrap completed")
	}

	bootstrapped.Store(true)
	select {
	case <-synced:
	case <-time.After(5 * time.Second):
		t.Fatal("periodic sync never uploaded after bootstrap completed")
	}
}

// TestPeriodicSyncStopWaitsForInflightSync pins the teardown contract: stop must
// return only after the goroutine has finished, so the shutdown upload cannot
// race a periodic one against the same S3 key.
func TestPeriodicSyncStopWaitsForInflightSync(t *testing.T) {
	original := periodicSyncInterval
	periodicSyncInterval = time.Millisecond
	t.Cleanup(func() { periodicSyncInterval = original })

	var running, overlapped atomic.Bool
	stop := runPeriodicSync(func() bool { return true }, func() {
		if running.Swap(true) {
			overlapped.Store(true)
		}
		time.Sleep(10 * time.Millisecond)
		running.Store(false)
	})

	time.Sleep(30 * time.Millisecond)
	stop()

	if running.Load() {
		t.Error("stop returned while a sync was still in flight")
	}
	if overlapped.Load() {
		t.Error("two syncs ran concurrently against the same S3 key")
	}
}
