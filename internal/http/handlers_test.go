package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/mmjsmohit/amiable/internal/auth"
	"github.com/mmjsmohit/amiable/internal/config"
	"github.com/mmjsmohit/amiable/internal/database"
	sqlcgen "github.com/mmjsmohit/amiable/internal/database/sqlc"
	"github.com/mmjsmohit/amiable/internal/middleware"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Mock DB structures
type mockRow struct {
	scanFunc func(dest ...any) error
}

func (r *mockRow) Scan(dest ...any) error {
	if r.scanFunc != nil {
		return r.scanFunc(dest...)
	}
	return pgx.ErrNoRows
}

type mockRows struct {
	nextFunc  func() bool
	scanFunc  func(dest ...any) error
	errFunc   func() error
	closeFunc func()
}

func (r *mockRows) Next() bool {
	if r.nextFunc != nil {
		return r.nextFunc()
	}
	return false
}

func (r *mockRows) Scan(dest ...any) error {
	if r.scanFunc != nil {
		return r.scanFunc(dest...)
	}
	return nil
}

func (r *mockRows) Err() error {
	if r.errFunc != nil {
		return r.errFunc()
	}
	return nil
}

func (r *mockRows) Close() {
	if r.closeFunc != nil {
		r.closeFunc()
	}
}

func (r *mockRows) CommandTag() pgconn.CommandTag             { return pgconn.CommandTag{} }
func (r *mockRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *mockRows) Values() ([]any, error)                    { return nil, nil }
func (r *mockRows) RawValues() [][]byte                       { return nil }
func (r *mockRows) Conn() *pgx.Conn                           { return nil }

type mockDBTX struct {
	queryRowFunc func(ctx context.Context, sql string, args ...any) pgx.Row
	queryFunc    func(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	execFunc     func(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	copyFromFunc func(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error)
}

func (m *mockDBTX) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if m.queryRowFunc != nil {
		return m.queryRowFunc(ctx, sql, args...)
	}
	return &mockRow{}
}

func (m *mockDBTX) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if m.queryFunc != nil {
		return m.queryFunc(ctx, sql, args...)
	}
	return &mockRows{}, nil
}

func (m *mockDBTX) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if m.execFunc != nil {
		return m.execFunc(ctx, sql, args...)
	}
	return pgconn.CommandTag{}, nil
}

func (m *mockDBTX) CopyFrom(ctx context.Context, tableName pgx.Identifier, columnNames []string, rowSrc pgx.CopyFromSource) (int64, error) {
	if m.copyFromFunc != nil {
		return m.copyFromFunc(ctx, tableName, columnNames, rowSrc)
	}
	return 0, nil
}

func mockFindProjectRow(p sqlcgen.Project, err error) pgx.Row {
	return &mockRow{
		scanFunc: func(dest ...any) error {
			if err != nil {
				return err
			}
			*(dest[0].(*string)) = p.ID
			*(dest[1].(*string)) = p.Title
			*(dest[2].(*string)) = p.InitialPrompt
			*(dest[3].(*string)) = p.UserID
			*(dest[4].(*pgtype.Timestamptz)) = p.CreatedAt
			*(dest[5].(*pgtype.Timestamptz)) = p.UpdatedAt
			return nil
		},
	}
}

func mockListProjectsRows(projects []sqlcgen.Project, err error) (pgx.Rows, error) {
	if err != nil {
		return nil, err
	}
	index := -1
	return &mockRows{
		nextFunc: func() bool {
			index++
			return index < len(projects)
		},
		scanFunc: func(dest ...any) error {
			p := projects[index]
			*(dest[0].(*string)) = p.ID
			*(dest[1].(*string)) = p.Title
			*(dest[2].(*string)) = p.InitialPrompt
			*(dest[3].(*string)) = p.UserID
			*(dest[4].(*pgtype.Timestamptz)) = p.CreatedAt
			*(dest[5].(*pgtype.Timestamptz)) = p.UpdatedAt
			return nil
		},
		errFunc: func() error {
			return nil
		},
	}, nil
}

func setupTest(t *testing.T) (*Handlers, *mockDBTX, string, http.Handler) {
	mockDB := &mockDBTX{}
	store := &database.Store{
		Queries: sqlcgen.New(mockDB),
	}

	cfg := &config.Config{
		JWTSecret:    []byte("test-jwt-secret-12345678901234567890"),
		WarmpoolName: "test-warmpool",
		Namespace:    "test-namespace",
		GatewayURL:   "http://localhost:8080",
		// Binding fails closed without a shared secret, so the tests that
		// exercise the bind path need one configured. TestBindFailsClosedWithoutSecret
		// covers the unconfigured case explicitly.
		SandboxBindSecret: testBindSecret,
	}

	scheme := runtime.NewScheme()
	_ = sandboxv1beta1.AddToScheme(scheme)
	// SandboxClaim lives in the extensions group; without it the fake client
	// cannot create the claims provisioning relies on.
	_ = extensionsv1beta1.AddToScheme(scheme)
	k8sClient := clientfake.NewClientBuilder().WithScheme(scheme).Build()

	handlers := NewHandlers(store, cfg, k8sClient, nil, nil)

	token, err := auth.GenerateToken("user-123", "testuser", cfg.JWTSecret, 1*time.Hour)
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}

	router := NewRouter(handlers, cfg.JWTSecret)
	handler := middleware.Recover(middleware.Logging(middleware.CORS(router)))

	return handlers, mockDB, token, handler
}

func TestSignUp(t *testing.T) {
	_, mockDB, _, router := setupTest(t)

	// 1. Success case
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		now := time.Now()
		return &mockRow{
			scanFunc: func(dest ...any) error {
				*(dest[0].(*string)) = "user-123"
				*(dest[1].(*string)) = args[0].(string)
				*(dest[2].(*string)) = args[1].(string)
				*(dest[3].(*pgtype.Timestamptz)) = pgtype.Timestamptz{Time: now, Valid: true}
				*(dest[4].(*pgtype.Timestamptz)) = pgtype.Timestamptz{Time: now, Valid: true}
				return nil
			},
		}
	}

	body := []byte(`{"username":"testuser","password":"password123"}`)
	req := httptest.NewRequest("POST", "/api/v1/signup", bytes.NewBuffer(body))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Errorf("expected status %d, got %d. Body: %s", http.StatusCreated, w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp["username"] != "testuser" || resp["id"] != "user-123" {
		t.Errorf("unexpected response body: %v", resp)
	}

	// 2. Conflict case (username taken)
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		return &mockRow{
			scanFunc: func(dest ...any) error {
				return fmt.Errorf("duplicate key value violates unique constraint")
			},
		}
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/signup", bytes.NewBuffer(body))
	router.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Errorf("expected status %d, got %d", http.StatusConflict, w.Code)
	}

	// 3. Bad request cases
	badBodies := [][]byte{
		[]byte(`{"username":"","password":"password123"}`),
		[]byte(`{"username":"testuser","password":""}`),
		[]byte(`{invalid-json`),
	}
	for _, bb := range badBodies {
		w = httptest.NewRecorder()
		req = httptest.NewRequest("POST", "/api/v1/signup", bytes.NewBuffer(bb))
		router.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("expected status %d, got %d for body %s", http.StatusBadRequest, w.Code, string(bb))
		}
	}
}

func TestSignIn(t *testing.T) {
	_, mockDB, _, router := setupTest(t)

	hashedPassword, err := auth.HashPassword("password123")
	if err != nil {
		t.Fatalf("failed to hash password: %v", err)
	}

	// 1. Success case
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		now := time.Now()
		return &mockRow{
			scanFunc: func(dest ...any) error {
				*(dest[0].(*string)) = "user-123"
				*(dest[1].(*string)) = args[0].(string)
				*(dest[2].(*string)) = hashedPassword
				*(dest[3].(*pgtype.Timestamptz)) = pgtype.Timestamptz{Time: now, Valid: true}
				*(dest[4].(*pgtype.Timestamptz)) = pgtype.Timestamptz{Time: now, Valid: true}
				return nil
			},
		}
	}

	body := []byte(`{"username":"testuser","password":"password123"}`)
	req := httptest.NewRequest("POST", "/api/v1/signin", bytes.NewBuffer(body))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d. Body: %s", http.StatusOK, w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp["token"] == "" {
		t.Errorf("expected non-empty token")
	}

	// 2. Unauthorized (invalid password)
	w = httptest.NewRecorder()
	bodyWrongPass := []byte(`{"username":"testuser","password":"wrongpassword"}`)
	req = httptest.NewRequest("POST", "/api/v1/signin", bytes.NewBuffer(bodyWrongPass))
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected status %d, got %d", http.StatusUnauthorized, w.Code)
	}

	// 3. Unauthorized (user not found)
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		return &mockRow{
			scanFunc: func(dest ...any) error {
				return pgx.ErrNoRows
			},
		}
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/signin", bytes.NewBuffer(body))
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected status %d, got %d", http.StatusUnauthorized, w.Code)
	}

	// 4. Bad request (invalid JSON)
	w = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/signin", bytes.NewBuffer([]byte(`{invalid`)))
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestAuthMiddleware(t *testing.T) {
	_, _, _, router := setupTest(t)

	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for missing auth header, got %d", w.Code)
	}

	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "invalidtoken")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for invalid auth header format, got %d", w.Code)
	}

	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer invalidjwt")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for invalid jwt token, got %d", w.Code)
	}
}

func TestCreateProject(t *testing.T) {
	_, mockDB, token, router := setupTest(t)

	// 1. Success case
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		now := time.Now()
		return &mockRow{
			scanFunc: func(dest ...any) error {
				*(dest[0].(*string)) = "proj-123"
				*(dest[1].(*string)) = args[0].(string)
				*(dest[2].(*string)) = args[1].(string)
				*(dest[3].(*string)) = args[2].(string)
				*(dest[4].(*pgtype.Timestamptz)) = pgtype.Timestamptz{Time: now, Valid: true}
				*(dest[5].(*pgtype.Timestamptz)) = pgtype.Timestamptz{Time: now, Valid: true}
				return nil
			},
		}
	}

	body := []byte(`{"title":"My Project","initial_prompt":"hello world"}`)
	req := httptest.NewRequest("POST", "/api/v1/projects", bytes.NewBuffer(body))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Errorf("expected status %d, got %d. Body: %s", http.StatusCreated, w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	projMap := resp["project"].(map[string]any)
	if projMap["title"] != "My Project" || projMap["id"] != "proj-123" || projMap["user_id"] != "user-123" {
		t.Errorf("unexpected response project: %v", projMap)
	}

	// 2. Bad requests (missing title)
	bodyBad := []byte(`{"title":"","initial_prompt":"hello world"}`)
	req = httptest.NewRequest("POST", "/api/v1/projects", bytes.NewBuffer(bodyBad))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	// 3. Bad request (invalid JSON)
	req = httptest.NewRequest("POST", "/api/v1/projects", bytes.NewBuffer([]byte(`{invalid`)))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestListProjects(t *testing.T) {
	_, mockDB, token, router := setupTest(t)

	now := time.Now()
	projects := []sqlcgen.Project{
		{
			ID:            "proj-1",
			Title:         "Title 1",
			InitialPrompt: "Prompt 1",
			UserID:        "user-123",
			CreatedAt:     pgtype.Timestamptz{Time: now, Valid: true},
			UpdatedAt:     pgtype.Timestamptz{Time: now, Valid: true},
		},
		{
			ID:            "proj-2",
			Title:         "Title 2",
			InitialPrompt: "Prompt 2",
			UserID:        "user-123",
			CreatedAt:     pgtype.Timestamptz{Time: now, Valid: true},
			UpdatedAt:     pgtype.Timestamptz{Time: now, Valid: true},
		},
	}

	mockDB.queryFunc = func(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
		return mockListProjectsRows(projects, nil)
	}

	req := httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d. Body: %s", http.StatusOK, w.Code, w.Body.String())
	}

	var resp []map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(resp) != 2 {
		t.Errorf("expected 2 projects, got %d", len(resp))
	}
	if resp[0]["id"] != "proj-1" || resp[1]["id"] != "proj-2" {
		t.Errorf("unexpected project contents: %v", resp)
	}

	// 2. Database query failure
	mockDB.queryFunc = func(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
		return nil, fmt.Errorf("database down")
	}

	req = httptest.NewRequest("GET", "/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

func TestGetProject(t *testing.T) {
	_, mockDB, token, router := setupTest(t)

	now := time.Now()
	project := sqlcgen.Project{
		ID:            "proj-123",
		Title:         "Title 123",
		InitialPrompt: "Prompt 123",
		UserID:        "user-123",
		CreatedAt:     pgtype.Timestamptz{Time: now, Valid: true},
		UpdatedAt:     pgtype.Timestamptz{Time: now, Valid: true},
	}

	// 1. Success case
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		return mockFindProjectRow(project, nil)
	}

	req := httptest.NewRequest("GET", "/api/v1/projects/proj-123", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d. Body: %s", http.StatusOK, w.Code, w.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp["id"] != "proj-123" || resp["user_id"] != "user-123" {
		t.Errorf("unexpected project response: %v", resp)
	}

	// 2. Forbidden case (belongs to another user)
	forbiddenProject := project
	forbiddenProject.UserID = "user-other"
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		return mockFindProjectRow(forbiddenProject, nil)
	}

	req = httptest.NewRequest("GET", "/api/v1/projects/proj-123", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected status %d for forbidden project, got %d", http.StatusForbidden, w.Code)
	}

	// 3. Not found case (pgx.ErrNoRows)
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		return mockFindProjectRow(sqlcgen.Project{}, pgx.ErrNoRows)
	}

	req = httptest.NewRequest("GET", "/api/v1/projects/proj-not-found", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected status %d for not found project, got %d", http.StatusNotFound, w.Code)
	}
}

func TestCreateSession(t *testing.T) {
	_, _, token, router := setupTest(t)

	// 1. Method Not Allowed
	req := httptest.NewRequest("GET", "/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected status 405, got %d", w.Code)
	}

	// 2. Internal Server Error (sandboxClient not initialized)
	req = httptest.NewRequest("POST", "/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status 500 when sandbox client is nil, got %d", w.Code)
	}
}

// TestCreateSessionRequiresAProjectID is the regression guard for the
// "default-project" fallback: a malformed or project-less body used to be
// silently rewritten to a single shared project ID, so every such session
// rehydrated from and backed up to the *same* S3 key and the last sandbox to shut
// down clobbered the others' workspaces.
func TestCreateSessionRequiresAProjectID(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"malformed json", `{invalid`},
		{"empty body", `{}`},
		{"empty project id", `{"project_id":""}`},
		{"null project id", `{"project_id":null}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handlers, mockDB, token, router := setupTest(t)
			attacher := &fakeAttacher{sandboxName: "sb-1"}
			handlers.attacher = attacher

			var lookups atomic.Int32
			mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
				lookups.Add(1)
				return mockFindProjectRow(sqlcgen.Project{}, errors.New("should not be reached"))
			}

			req := httptest.NewRequest("POST", "/api/sessions", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400. Body: %s", w.Code, w.Body.String())
			}
			if body := w.Body.String(); strings.Contains(body, "default-project") {
				t.Errorf("response mentions default-project: %s", body)
			}
			if got := lookups.Load(); got != 0 {
				t.Errorf("project lookups = %d, want 0 for a rejected request", got)
			}
			if attached := attacher.attachedClaims(); len(attached) != 0 {
				t.Errorf("a rejected request claimed sandboxes: %v", attached)
			}
		})
	}
}

// TestCreateSessionEnforcesProjectOwnership asserts the project ID a caller
// submits has to be one they own. The ID decides which workspace the sandbox
// downloads from S3 and then serves over the sandbox's unauthenticated file API,
// so accepting an arbitrary ID from an authenticated user would hand them
// somebody else's files.
func TestCreateSessionEnforcesProjectOwnership(t *testing.T) {
	tests := []struct {
		name       string
		ownerID    string
		lookupErr  error
		wantStatus int
	}{
		{"project belongs to another user", "someone-else", nil, http.StatusForbidden},
		{"project does not exist", "", errors.New("no rows"), http.StatusNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handlers, mockDB, token, router := setupTest(t)
			attacher := &fakeAttacher{sandboxName: "sb-1"}
			handlers.attacher = attacher

			mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
				return mockFindProjectRow(sqlcgen.Project{
					ID:     "victim-project",
					UserID: tc.ownerID,
				}, tc.lookupErr)
			}

			req := httptest.NewRequest("POST", "/api/sessions", strings.NewReader(`{"project_id":"victim-project"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d. Body: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if attached := attacher.attachedClaims(); len(attached) != 0 {
				t.Errorf("a rejected request claimed a sandbox: %v", attached)
			}
			handlers.sessionsMu.RLock()
			n := len(handlers.sessions)
			handlers.sessionsMu.RUnlock()
			if n != 0 {
				t.Errorf("sessions registered = %d, want 0", n)
			}
		})
	}
}

// TestCreateSessionProvisionsOwnedProject is the happy path: the caller's own
// project is accepted, bound to the claimed sandbox and registered as a session.
func TestCreateSessionProvisionsOwnedProject(t *testing.T) {
	handlers, mockDB, token, router := setupTest(t)
	bindSrv, bindRec := newBindServer(t, http.StatusAccepted)

	handlers.config.GatewayURL = bindSrv.URL
	handlers.bindClient = bindSrv.Client()
	attacher := &fakeAttacher{sandboxName: "sb-warm-owned"}
	handlers.attacher = attacher

	// setupTest mints a token for user-123.
	mockDB.queryRowFunc = func(ctx context.Context, sql string, args ...any) pgx.Row {
		return mockFindProjectRow(sqlcgen.Project{ID: "proj-owned", UserID: "user-123"}, nil)
	}

	req := httptest.NewRequest("POST", "/api/sessions", strings.NewReader(`{"project_id":"proj-owned"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201. Body: %s", w.Code, w.Body.String())
	}

	_, _, _, body := bindRec.snapshot()
	if got := body["project_id"]; got != "proj-owned" {
		t.Errorf("bound project_id = %q, want proj-owned", got)
	}

	handlers.sessionsMu.RLock()
	defer handlers.sessionsMu.RUnlock()
	if len(handlers.sessions) != 1 {
		t.Fatalf("sessions registered = %d, want 1", len(handlers.sessions))
	}
	for _, s := range handlers.sessions {
		if s.ProjectID != "proj-owned" || s.SandboxID != "sb-warm-owned" {
			t.Errorf("unexpected session: %+v", s)
		}
	}
}

func TestSessionHeartbeat(t *testing.T) {
	handlers, _, token, router := setupTest(t)

	handlers.sessionsMu.Lock()
	handlers.sessions["sess-123"] = &Session{
		ID:            "sess-123",
		SandboxID:     "sb-123",
		ClaimName:     "claim-123",
		Namespace:     "test-namespace",
		LastHeartbeat: time.Now().Add(-5 * time.Minute),
		Status:        "running",
	}
	handlers.sessionsMu.Unlock()

	// 1. Success case
	body := []byte(`{"session_id":"sess-123"}`)
	req := httptest.NewRequest("POST", "/api/sessions/heartbeat", bytes.NewBuffer(body))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d. Body: %s", w.Code, w.Body.String())
	}

	handlers.sessionsMu.RLock()
	s := handlers.sessions["sess-123"]
	handlers.sessionsMu.RUnlock()
	if time.Since(s.LastHeartbeat) > 5*time.Second {
		t.Errorf("expected heartbeat to be updated to current time, got %v", s.LastHeartbeat)
	}

	// 2. Not found case
	bodyNotFound := []byte(`{"session_id":"sess-nonexistent"}`)
	req = httptest.NewRequest("POST", "/api/sessions/heartbeat", bytes.NewBuffer(bodyNotFound))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", w.Code)
	}

	// 3. Bad request (invalid JSON)
	req = httptest.NewRequest("POST", "/api/sessions/heartbeat", bytes.NewBuffer([]byte(`{invalid`)))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", w.Code)
	}
}

func TestResumeSession(t *testing.T) {
	handlers, _, token, router := setupTest(t)

	sbObj := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sb-123",
			Namespace: "test-namespace",
		},
		Spec: sandboxv1beta1.SandboxSpec{
			OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
		},
	}
	err := handlers.k8sClient.Create(context.Background(), sbObj)
	if err != nil {
		t.Fatalf("failed to create sandbox in fake client: %v", err)
	}

	handlers.sessionsMu.Lock()
	handlers.sessions["sess-123"] = &Session{
		ID:            "sess-123",
		SandboxID:     "sb-123",
		ClaimName:     "claim-123",
		Namespace:     "test-namespace",
		LastHeartbeat: time.Now().Add(-5 * time.Minute),
		Status:        "suspended",
	}
	handlers.sessionsMu.Unlock()

	// 1. Success case
	body := []byte(`{"session_id":"sess-123"}`)
	req := httptest.NewRequest("POST", "/api/sessions/resume", bytes.NewBuffer(body))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d. Body: %s", w.Code, w.Body.String())
	}

	handlers.sessionsMu.RLock()
	s := handlers.sessions["sess-123"]
	handlers.sessionsMu.RUnlock()
	if s.Status != "running" {
		t.Errorf("expected status to be running, got %s", s.Status)
	}

	updatedSb := &sandboxv1beta1.Sandbox{}
	err = handlers.k8sClient.Get(context.Background(), types.NamespacedName{Name: "sb-123", Namespace: "test-namespace"}, updatedSb)
	if err != nil {
		t.Fatalf("failed to get sandbox from fake client: %v", err)
	}
	if updatedSb.Spec.OperatingMode != sandboxv1beta1.SandboxOperatingModeRunning {
		t.Errorf("expected Sandbox operating mode to be Running, got %s", updatedSb.Spec.OperatingMode)
	}

	// 2. Session Not found case
	bodyNotFound := []byte(`{"session_id":"sess-nonexistent"}`)
	req = httptest.NewRequest("POST", "/api/sessions/resume", bytes.NewBuffer(bodyNotFound))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", w.Code)
	}

	// 3. Bad request case
	req = httptest.NewRequest("POST", "/api/sessions/resume", bytes.NewBuffer([]byte(`{invalid`)))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", w.Code)
	}
}

func TestHealthz(t *testing.T) {
	_, _, _, router := setupTest(t)

	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
	if w.Body.String() != "OK" {
		t.Errorf("expected body 'OK', got %s", w.Body.String())
	}
}

// TestReadyzWithoutDatabase asserts /readyz reports 503 when the Postgres pool
// is unreachable, so Kubernetes pulls the pod out of Service endpoints instead
// of letting it answer every request with a 500. setupTest builds a Store with
// no pool, which is exactly the unreachable case.
func TestReadyzWithoutDatabase(t *testing.T) {
	_, _, _, router := setupTest(t)

	req := httptest.NewRequest("GET", "/readyz", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected status 503 when the database is unreachable, got %d", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "5" {
		t.Errorf("expected Retry-After 5, got %q", got)
	}
}

// TestHealthzIndependentOfDatabase asserts liveness stays 200 even with an
// unreachable database, so a transient outage cannot restart every replica.
func TestHealthzIndependentOfDatabase(t *testing.T) {
	_, _, _, router := setupTest(t)

	req := httptest.NewRequest("GET", "/healthz", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected liveness to stay 200 regardless of the database, got %d", w.Code)
	}
}

func TestHeartbeatMonitorExit(t *testing.T) {
	handlers, _, _, _ := setupTest(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	handlers.StartHeartbeatMonitor(ctx)
}
