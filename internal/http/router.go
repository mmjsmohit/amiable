package http

import "net/http"

func NewRouter(h *Handlers) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /api/v1/signup", h.SignUp)
	mux.HandleFunc("POST /api/v1/signin", h.SignIn)

	mux.HandleFunc("POST /api/v1/projects", h.CreateProjects)
	mux.HandleFunc("GET /api/v1/projects", h.ListProjects)

	mux.HandleFunc("GET /api/v1/projects/{projectId}", h.CreateProject)

	return mux
}
