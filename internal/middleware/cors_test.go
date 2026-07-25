package middleware

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestAllowedOrigins(t *testing.T) {
	tests := []struct {
		name        string
		frontendURL string
		want        []string
	}{
		{
			name:        "unset falls back to permissive dev mode",
			frontendURL: "",
			want:        nil,
		},
		{
			name:        "whitespace only is treated as unset",
			frontendURL: "   ",
			want:        nil,
		},
		{
			name:        "single origin",
			frontendURL: "https://amiable.dev",
			want:        []string{"https://amiable.dev"},
		},
		{
			name:        "comma separated origins are trimmed",
			frontendURL: "https://amiable.dev, https://preview.amiable.dev ",
			want:        []string{"https://amiable.dev", "https://preview.amiable.dev"},
		},
		{
			name:        "empty entries are skipped",
			frontendURL: "https://amiable.dev,,",
			want:        []string{"https://amiable.dev"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FRONTEND_URL", tc.frontendURL)
			if got := AllowedOrigins(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("AllowedOrigins() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestCORSWithOriginsAllowList(t *testing.T) {
	allowed := []string{"https://amiable.dev", "https://preview.amiable.dev"}

	tests := []struct {
		name            string
		requestOrigin   string
		wantAllowOrigin string
	}{
		{
			name:            "allow-listed origin is echoed back",
			requestOrigin:   "https://amiable.dev",
			wantAllowOrigin: "https://amiable.dev",
		},
		{
			name:            "second allow-listed origin is echoed back",
			requestOrigin:   "https://preview.amiable.dev",
			wantAllowOrigin: "https://preview.amiable.dev",
		},
		{
			// The evil origin must never be echoed back, otherwise the browser
			// would treat the response as authorized for it.
			name:            "unlisted origin is not echoed back",
			requestOrigin:   "https://evil.example",
			wantAllowOrigin: "https://amiable.dev",
		},
		{
			// curl / server-side fetch / the Next.js rewrite proxy send no
			// Origin and are not subject to CORS at all.
			name:            "no origin header falls back to primary origin",
			requestOrigin:   "",
			wantAllowOrigin: "https://amiable.dev",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := CORSWithOrigins(allowed, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.requestOrigin != "" {
				req.Header.Set("Origin", tc.requestOrigin)
			}
			handler.ServeHTTP(rr, req)

			if got := rr.Header().Get("Access-Control-Allow-Origin"); got != tc.wantAllowOrigin {
				t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, tc.wantAllowOrigin)
			}
			if got := rr.Header().Get("Access-Control-Allow-Origin"); got == "*" {
				t.Fatal("wildcard origin must not be used when an allow-list is configured")
			}
			// Responses differ per Origin, so caches must key on it.
			if got := rr.Header().Get("Vary"); got != "Origin" {
				t.Fatalf("Vary = %q, want %q", got, "Origin")
			}
		})
	}
}

func TestCORSWithOriginsEmptyAllowsWildcard(t *testing.T) {
	handler := CORSWithOrigins(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	handler.ServeHTTP(rr, req)

	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want %q for the dev default", got, "*")
	}
}

// TestCORSReadsFrontendURL asserts the exported CORS wrapper picks the policy up
// from the environment, which is how cmd/primary-backend and cmd/sandbox-router
// configure it.
func TestCORSReadsFrontendURL(t *testing.T) {
	t.Setenv("FRONTEND_URL", "https://amiable.dev")

	handler := CORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://amiable.dev")
	handler.ServeHTTP(rr, req)

	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "https://amiable.dev" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want the configured FRONTEND_URL", got)
	}
}

// TestCORSWithOriginsPreflightShortCircuits guards that OPTIONS still returns
// 204 without invoking the wrapped handler, for both policy modes.
func TestCORSWithOriginsPreflightShortCircuits(t *testing.T) {
	for _, allowed := range [][]string{nil, {"https://amiable.dev"}} {
		called := false
		handler := CORSWithOrigins(allowed, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
		}))

		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "/", nil)
		req.Header.Set("Origin", "https://amiable.dev")
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusNoContent {
			t.Fatalf("allowed=%v: status = %d, want %d", allowed, rr.Code, http.StatusNoContent)
		}
		if called {
			t.Fatalf("allowed=%v: preflight must not reach the wrapped handler", allowed)
		}
		if rr.Header().Get("Access-Control-Allow-Headers") == "" {
			t.Fatalf("allowed=%v: preflight response is missing Access-Control-Allow-Headers", allowed)
		}
	}
}
