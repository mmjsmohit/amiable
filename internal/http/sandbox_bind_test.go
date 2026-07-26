package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// fakeSandbox is a minimal claimedSandbox handle.
type fakeSandbox struct {
	sandboxName string
	claimName   string
}

func (f fakeSandbox) SandboxName() string { return f.sandboxName }
func (f fakeSandbox) ClaimName() string   { return f.claimName }

// fakeAttacher stands in for the agent-sandbox SDK client so provisioning can be
// exercised without a cluster. It records claim deletions, which is how the
// no-leaked-claim contract is asserted.
type fakeAttacher struct {
	sandbox   claimedSandbox
	getErr    error
	deleteErr error

	attached []string
	deleted  []string
}

func (f *fakeAttacher) GetSandbox(ctx context.Context, claimName, namespace string) (claimedSandbox, error) {
	f.attached = append(f.attached, claimName)
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.sandbox != nil {
		return f.sandbox, nil
	}
	return fakeSandbox{sandboxName: "sb-" + claimName, claimName: claimName}, nil
}

func (f *fakeAttacher) DeleteSandbox(ctx context.Context, claimName, namespace string) error {
	f.deleted = append(f.deleted, claimName)
	return f.deleteErr
}

// bindRecorder captures the bind requests the primary backend issues.
type bindRecorder struct {
	calls   atomic.Int32
	method  string
	path    string
	headers http.Header
	body    map[string]string
}

// newBindServer starts a stub sandbox-router that records the bind request and
// answers with the given status, and returns the recorder.
func newBindServer(t *testing.T, status int) (*httptest.Server, *bindRecorder) {
	t.Helper()
	rec := &bindRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.calls.Add(1)
		rec.method = r.Method
		rec.path = r.URL.Path
		rec.headers = r.Header.Clone()
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &rec.body)
		w.WriteHeader(status)
		if status >= 400 {
			w.Write([]byte(`{"error":"nope"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// TestClaimSandboxCarriesNoEnv is the regression guard for the production 500:
// a SandboxClaim with spec.env makes the agent-sandbox v0.5.0 controller bypass
// warm-pool adoption and cold-create a Sandbox plus a brand new PVC.
func TestClaimSandboxCarriesNoEnv(t *testing.T) {
	handlers, _, _, _ := setupTest(t)

	claimName, err := handlers.claimSandbox(context.Background())
	if err != nil {
		t.Fatalf("claimSandbox returned error: %v", err)
	}

	claim := &extensionsv1beta1.SandboxClaim{}
	if err := handlers.k8sClient.Get(context.Background(), types.NamespacedName{
		Name:      claimName,
		Namespace: "test-namespace",
	}, claim); err != nil {
		t.Fatalf("failed to read back claim: %v", err)
	}

	if len(claim.Spec.Env) != 0 {
		t.Errorf("claim must carry no Env (it bypasses warm pool adoption), got %v", claim.Spec.Env)
	}
	if len(claim.Spec.VolumeClaimTemplates) != 0 {
		t.Errorf("claim must carry no VolumeClaimTemplates, got %v", claim.Spec.VolumeClaimTemplates)
	}
	if claim.Spec.WarmPoolRef.Name != "test-warmpool" {
		t.Errorf("claim warmPoolRef = %q, want test-warmpool", claim.Spec.WarmPoolRef.Name)
	}
}

// TestProvisionSessionBindsProject asserts the project ID reaches the claimed
// sandbox over HTTP with the router's header-based addressing, and that the
// session is registered.
func TestProvisionSessionBindsProject(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	router, rec := newBindServer(t, http.StatusAccepted)

	handlers.config.GatewayURL = router.URL
	handlers.attacher = &fakeAttacher{sandbox: fakeSandbox{sandboxName: "sb-warm-1", claimName: "claim-1"}}
	handlers.bindClient = router.Client()

	session, err := handlers.provisionSession(context.Background(), "proj-123")
	if err != nil {
		t.Fatalf("provisionSession returned error: %v", err)
	}

	if rec.calls.Load() != 1 {
		t.Fatalf("bind calls = %d, want 1", rec.calls.Load())
	}
	if rec.method != http.MethodPost || rec.path != "/api/v1/project" {
		t.Errorf("bind request = %s %s, want POST /api/v1/project", rec.method, rec.path)
	}
	if got := rec.headers.Get("X-Sandbox-ID"); got != "sb-warm-1" {
		t.Errorf("X-Sandbox-ID = %q, want sb-warm-1", got)
	}
	if got := rec.headers.Get("X-Sandbox-Namespace"); got != "test-namespace" {
		t.Errorf("X-Sandbox-Namespace = %q, want test-namespace", got)
	}
	if got := rec.headers.Get("X-Sandbox-Port"); got != "5000" {
		t.Errorf("X-Sandbox-Port = %q, want 5000", got)
	}
	if got := rec.body["project_id"]; got != "proj-123" {
		t.Errorf("bind payload project_id = %q, want proj-123", got)
	}

	if session.ProjectID != "proj-123" || session.SandboxID != "sb-warm-1" || session.ClaimName != "claim-1" {
		t.Errorf("unexpected session: %+v", session)
	}
	handlers.sessionsMu.RLock()
	defer handlers.sessionsMu.RUnlock()
	if handlers.sessions[session.ID] == nil {
		t.Error("session was not registered")
	}
}

// TestProvisionSessionDeletesClaimWhenBindFails asserts a failed bind does not
// leak the claim (which would hold a warm pool member hostage forever), and that
// no session is registered.
func TestProvisionSessionDeletesClaimWhenBindFails(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	router, rec := newBindServer(t, http.StatusConflict)

	handlers.config.GatewayURL = router.URL
	attacher := &fakeAttacher{sandbox: fakeSandbox{sandboxName: "sb-warm-2", claimName: "claim-2"}}
	handlers.attacher = attacher
	handlers.bindClient = router.Client()

	if _, err := handlers.provisionSession(context.Background(), "proj-456"); err == nil {
		t.Fatal("provisionSession should fail when the bind is rejected")
	}

	// The claim name is generated by the API server, so assert the claim that
	// was attached to is the one that gets released.
	if len(attacher.deleted) != 1 || len(attacher.attached) != 1 || attacher.deleted[0] != attacher.attached[0] {
		t.Errorf("attached = %v, deleted = %v; want the attached claim to be deleted exactly once",
			attacher.attached, attacher.deleted)
	}
	// A 4xx is definitive, so the bind must not be retried.
	if got := rec.calls.Load(); got != 1 {
		t.Errorf("bind calls = %d, want 1 (4xx must not be retried)", got)
	}

	handlers.sessionsMu.RLock()
	defer handlers.sessionsMu.RUnlock()
	if len(handlers.sessions) != 0 {
		t.Errorf("no session should be registered after a failed bind, got %d", len(handlers.sessions))
	}
}

// TestProvisionSessionDeletesClaimWhenAttachFails preserves the pre-existing
// orphaned-claim cleanup on GetSandbox failure.
func TestProvisionSessionDeletesClaimWhenAttachFails(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	router, rec := newBindServer(t, http.StatusAccepted)

	handlers.config.GatewayURL = router.URL
	attacher := &fakeAttacher{getErr: fmt.Errorf("sandbox never became ready")}
	handlers.attacher = attacher
	handlers.bindClient = router.Client()

	if _, err := handlers.provisionSession(context.Background(), "proj-789"); err == nil {
		t.Fatal("provisionSession should fail when the sandbox handle cannot be obtained")
	}
	if len(attacher.deleted) != 1 {
		t.Errorf("deleted claims = %v, want exactly one", attacher.deleted)
	}
	if got := rec.calls.Load(); got != 0 {
		t.Errorf("bind calls = %d, want 0 when attach failed", got)
	}
}

// TestBindRetriesTransientFailures asserts a 5xx from the router (a sandbox
// Service endpoint still settling right after adoption) is retried.
func TestBindRetriesTransientFailures(t *testing.T) {
	handlers, _, _, _ := setupTest(t)

	var calls atomic.Int32
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer router.Close()

	handlers.config.GatewayURL = router.URL
	handlers.bindClient = router.Client()

	if err := handlers.bindProjectToSandbox(context.Background(), "sb-1", "proj-1"); err != nil {
		t.Fatalf("bind should succeed after retries: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("bind attempts = %d, want 3", got)
	}
}

// TestBindRequiresGatewayURL asserts provisioning fails loudly rather than
// silently handing out a sandbox that will never learn its project.
func TestBindRequiresGatewayURL(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	handlers.config.GatewayURL = ""

	err := handlers.bindProjectToSandbox(context.Background(), "sb-1", "proj-1")
	if err == nil || !strings.Contains(err.Error(), "GATEWAY_URL") {
		t.Fatalf("expected a GATEWAY_URL error, got %v", err)
	}
}

// TestBindValidatesArguments covers the local guards before any network I/O.
func TestBindValidatesArguments(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	handlers.config.GatewayURL = "http://router.invalid"

	if err := handlers.bindProjectToSandbox(context.Background(), "", "proj-1"); err == nil {
		t.Error("expected an error for an empty sandbox name")
	}
	if err := handlers.bindProjectToSandbox(context.Background(), "sb-1", ""); err == nil {
		t.Error("expected an error for an empty project id")
	}
}

// TestNormalizeGatewayURL covers the scheme-less GATEWAY_URL case: a bare
// host:port would otherwise be parsed as a relative path.
func TestNormalizeGatewayURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"  ", ""},
		{"http://10.0.0.1:8080", "http://10.0.0.1:8080"},
		{"http://10.0.0.1:8080/", "http://10.0.0.1:8080"},
		{"https://router.example.com//", "https://router.example.com"},
		{"10.0.0.1:8080", "http://10.0.0.1:8080"},
		{" router.example.com ", "http://router.example.com"},
	}
	for _, tc := range tests {
		if got := normalizeGatewayURL(tc.in); got != tc.want {
			t.Errorf("normalizeGatewayURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
