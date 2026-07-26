// internal/http/router.go
package http

import (
	"net/http"

	"github.com/mmjsmohit/amiable/internal/middleware"
)

func NewRouter(h *Handlers, jwtSecret []byte) http.Handler {
	mux := http.NewServeMux()
	authMiddleware := middleware.Auth(jwtSecret)

	// Public routes
	mux.HandleFunc("POST /api/v1/signup", h.SignUp)
	mux.HandleFunc("POST /api/v1/signin", h.SignIn)

	// Liveness (no auth): the process is up and serving. Deliberately checks no
	// dependencies, so a database blip cannot get the pod restarted.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	// Readiness (no auth): the API can actually serve requests, which means its
	// database is reachable. Returns 503 otherwise so the pod is taken out of
	// Service endpoints instead of answering every request with a 500.
	mux.HandleFunc("GET /readyz", h.Readyz)

	// Protected routes (wrapped with authMiddleware)
	mux.Handle("POST /api/v1/projects", authMiddleware(http.HandlerFunc(h.CreateProject)))
	mux.Handle("GET /api/v1/projects", authMiddleware(http.HandlerFunc(h.ListProjects)))
	mux.Handle("GET /api/v1/projects/{projectId}", authMiddleware(http.HandlerFunc(h.GetProject)))
	mux.Handle("DELETE /api/v1/projects/{projectId}", authMiddleware(http.HandlerFunc(h.DeleteProject)))

	// Session management routes (wrapped with authMiddleware)
	mux.Handle("POST /api/sessions", authMiddleware(http.HandlerFunc(h.CreateSession)))
	mux.Handle("POST /api/sessions/heartbeat", authMiddleware(http.HandlerFunc(h.SessionHeartbeat)))
	mux.Handle("POST /api/sessions/resume", authMiddleware(http.HandlerFunc(h.ResumeSession)))
	// Reissues the signed bind to the sandbox this session already holds, which
	// is the only way to restart a terminally failed workspace bootstrap: the
	// sandbox keeps its project reservation on failure and only a repeat bind for
	// the same project re-enters its retry path. Resuming does not do it.
	mux.Handle("POST /api/sessions/retry-workspace", authMiddleware(http.HandlerFunc(h.RetryWorkspace)))

	return mux
}

