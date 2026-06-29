// internal/http/router.go
package http

import (
	"net/http"

	"github.com/mmjsmohit/amiable/internal/middleware"
)

func NewRouter(h *Handlers, jwtSecret []byte) http.Handler {
	mux := http.NewServeMux()

	// Public routes
	mux.HandleFunc("POST /api/v1/signup", h.SignUp)
	mux.HandleFunc("POST /api/v1/signin", h.SignIn)

	// auth routes
	protected := http.NewServeMux()
	protected.HandleFunc("POST /api/v1/projects", h.CreateProject)
	protected.HandleFunc("GET /api/v1/projects", h.ListProjects)
	protected.HandleFunc("GET /api/v1/projects/{projectId}", h.GetProject)

	// Session management routes
	protected.HandleFunc("POST /api/sessions", h.CreateSession)
	protected.HandleFunc("POST /api/sessions/heartbeat", h.SessionHeartbeat)
	protected.HandleFunc("POST /api/sessions/resume", h.ResumeSession)

	// Add auth middleware
	mux.Handle("/api/v1/projects", middleware.Auth(jwtSecret)(protected))
	mux.Handle("/api/v1/projects/", middleware.Auth(jwtSecret)(protected))
	mux.Handle("/api/sessions", middleware.Auth(jwtSecret)(protected))
	mux.Handle("/api/sessions/", middleware.Auth(jwtSecret)(protected))

	// Health check (no auth)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	return mux
}
