// internal/http/handlers.go
package http

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/mmjsmohit/amiable/internal/auth"
	"github.com/mmjsmohit/amiable/internal/config"
	"github.com/mmjsmohit/amiable/internal/database"
	sqlcgen "github.com/mmjsmohit/amiable/internal/database/sqlc"
)

type Handlers struct {
	store  *database.Store
	config *config.Config
}

func NewHandlers(store *database.Store, cfg *config.Config) *Handlers {
	return &Handlers{store: store, config: cfg}
}

func (h *Handlers) SignUp(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	if req.Username == "" || req.Password == "" {
		http.Error(w, `{"error":"username and password are required"}`, http.StatusBadRequest)
		return
	}

	hashedPassword, err := auth.HashPassword(req.Password)
	if err != nil {
		slog.Error("failed to hash password", "error", err)
		http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
		return
	}

	user, err := h.store.Queries.CreateUser(r.Context(), sqlcgen.CreateUserParams{
		Username: req.Username,
		Password: hashedPassword,
	})
	if err != nil {
		// Unique constraint violation → username taken
		slog.Error("failed to create user", "error", err)
		http.Error(w, `{"error":"username already taken"}`, http.StatusConflict)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"id":         user.ID,
		"username":   user.Username,
		"created_at": user.CreatedAt,
	})
}

func (h *Handlers) SignIn(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}

	user, err := h.store.Queries.FindUserByUsername(r.Context(), req.Username)
	if err != nil {
		http.Error(w, `{"error":"invalid credentials"}`, http.StatusUnauthorized)
		return
	}

	if err := auth.CheckPassword(user.Password, req.Password); err != nil {
		http.Error(w, `{"error":"invalid credentials"}`, http.StatusUnauthorized)
		return
	}

	token, err := auth.GenerateToken(user.ID, user.Username, h.config.JWTSecret, time.Until(time.Now().Add(time.Hour*24)))
	if err != nil {
		slog.Error("failed to generate token", "error", err)
		http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"token": token,
		"user": map[string]interface{}{
			"id":       user.ID,
			"username": user.Username,
		},
	})
}

func (h *Handlers) CreateProject(w http.ResponseWriter, r *http.Request) {
	userID, err := auth.GetUserIDFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Title         string `json:"title"`
		InitialPrompt string `json:"initial_prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	if req.Title == "" {
		http.Error(w, `{"error":"title is required"}`, http.StatusBadRequest)
		return
	}

	// 1. Create project in db
	project, err := h.store.Queries.CreateProject(r.Context(), sqlcgen.CreateProjectParams{
		Title:         req.Title,
		InitialPrompt: req.InitialPrompt,
		UserID:        userID,
	})
	if err != nil {
		slog.Error("failed to create project", "error", err)
		http.Error(w, `{"error":"failed to create project"}`, http.StatusInternalServerError)
		return
	}

	// 2. Claim a sandbox from the warm pool
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{
		"project": project,
	})
}

func (h *Handlers) ListProjects(w http.ResponseWriter, r *http.Request) {
	userID, err := auth.GetUserIDFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}

	projects, err := h.store.Queries.ListProjectsByUserID(r.Context(), userID)
	if err != nil {
		slog.Error("failed to list projects", "error", err)
		http.Error(w, `{"error":"failed to list projects"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(projects)
}

func (h *Handlers) GetProject(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectId")

	project, err := h.store.Queries.FindProjectByID(r.Context(), projectID)
	if err != nil {
		http.Error(w, `{"error":"project not found"}`, http.StatusNotFound)
		return
	}

	userID, err := auth.GetUserIDFromContext(r.Context())
	if err != nil || project.UserID != userID {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(project)
}
