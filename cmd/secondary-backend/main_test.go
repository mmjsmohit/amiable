package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
