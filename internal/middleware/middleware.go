package middleware

import (
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mmjsmohit/amiable/internal/auth"
)

func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

func Logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// Wrap ResponseWriter to capture status code
		wrapped := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(wrapped, r)
		slog.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", wrapped.status,
			"duration", time.Since(start).String(),
		)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

const corsAllowHeaders = "Authorization, X-Auth-Token, Content-Type, X-Sandbox-ID, X-Sandbox-Port"
const corsAllowMethods = "GET, POST, PUT, DELETE, OPTIONS"

// AllowedOrigins returns the browser origins the API accepts cross-origin
// requests from, read from FRONTEND_URL (comma-separated for multiple, e.g. a
// production domain plus a preview domain). It returns nil when FRONTEND_URL is
// unset, which CORS treats as the permissive "*" development default.
//
// Production deployments should always set FRONTEND_URL: with "*" any website a
// user visits can call this API from their browser.
func AllowedOrigins() []string {
	return ParseOrigins(os.Getenv("FRONTEND_URL"))
}

// ParseOrigins splits a comma-separated origin list into a normalized slice,
// dropping blank entries. It returns nil for an empty or whitespace-only value,
// which CORSWithOrigins treats as the permissive development default. Callers
// that already hold the value (e.g. via internal/config) use this directly
// instead of re-reading the environment.
func ParseOrigins(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	var origins []string
	for _, o := range strings.Split(raw, ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins = append(origins, o)
		}
	}
	return origins
}

// CORS applies the cross-origin policy derived from FRONTEND_URL. The env var is
// read once, when the middleware is constructed at startup, not per request.
func CORS(next http.Handler) http.Handler {
	return CORSWithOrigins(AllowedOrigins(), next)
}

// CORSWithOrigins is CORS with an explicit allow-list, so callers (and tests)
// can supply origins without going through the environment. An empty allowed
// list falls back to "*" for local development.
func CORSWithOrigins(allowed []string, next http.Handler) http.Handler {
	if len(allowed) == 0 {
		slog.Warn("FRONTEND_URL is not set; allowing all CORS origins (development default). Set FRONTEND_URL in production.")
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(allowed) == 0 {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else {
			// Echo back the request's Origin only when it is allow-listed, so
			// the response is never valid for an origin we did not approve. The
			// response varies by Origin, so caches must key on it.
			w.Header().Add("Vary", "Origin")
			origin := r.Header.Get("Origin")
			for _, a := range allowed {
				if origin == a {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					break
				}
			}
			if w.Header().Get("Access-Control-Allow-Origin") == "" {
				// Non-browser clients (curl, server-side fetch, the Next.js
				// rewrite proxy) send no Origin and are unaffected by CORS;
				// advertising the primary origin keeps preflights informative
				// without authorizing the caller's origin.
				w.Header().Set("Access-Control-Allow-Origin", allowed[0])
			}
		}

		w.Header().Set("Access-Control-Allow-Methods", corsAllowMethods)
		w.Header().Set("Access-Control-Allow-Headers", corsAllowHeaders)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				slog.Error("panic recovered", "error", err, "path", r.URL.Path)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func Auth(jwtSecret []byte) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Prefer X-Auth-Token: some deployment proxies (e.g. this platform's
			// preview tunnel) intercept and rewrite the standard Authorization
			// header for their own purposes before forwarding the request, which
			// corrupts JWT bearer tokens in transit. X-Auth-Token is not a
			// standard/reserved header name, so it passes through untouched.
			// Authorization is kept as a fallback for direct/local clients.
			var tokenStr string
			if v := r.Header.Get("X-Auth-Token"); v != "" {
				tokenStr = v
			} else {
				header := r.Header.Get("Authorization")
				if header == "" {
					http.Error(w, `{"error":"missing Authorization header"}`, http.StatusUnauthorized)
					return
				}

				// Expect "Bearer <token>"
				parts := strings.SplitN(header, " ", 2)
				if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
					http.Error(w, `{"error":"invalid Authorization format"}`, http.StatusUnauthorized)
					return
				}
				tokenStr = parts[1]
			}

			claims, err := auth.ValidateToken(tokenStr, jwtSecret)
			if err != nil {
				http.Error(w, `{"error":"invalid or expired token"}`, http.StatusUnauthorized)
				return
			}

			ctx := auth.SetUserIDContext(r.Context(), claims.UserID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
