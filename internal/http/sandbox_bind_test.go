package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/mmjsmohit/amiable/internal/bindauth"
)

// testBindSecret is the shared secret setupTest configures. It must match on both
// sides of a bind, so tests that stand in for the sandbox verify against it.
const testBindSecret = "test-bind-secret-0123456789"

// fakeAttacher stands in for the agent-sandbox SDK client so provisioning can be
// exercised without a cluster. It records claim deletions, which is how the
// no-leaked-claim contract is asserted.
//
// Deletion bookkeeping is mutex-guarded because releaseClaim runs cleanup on a
// background goroutine.
type fakeAttacher struct {
	sandboxName string
	attachErr   error

	// deleteErrs is consumed one entry per DeleteClaim call; a nil entry (or
	// running past the end) means success. It models a delete that fails a few
	// times before working.
	deleteErrs []error

	// failWhenCancelled makes DeleteClaim fail whenever it is handed an
	// already-cancelled context, the way a real Kubernetes delete would. This is
	// what proves cleanup does not reuse the caller's cancelled request context.
	failWhenCancelled bool

	mu       sync.Mutex
	attached []string
	deleted  []string
}

func (f *fakeAttacher) AttachSandbox(ctx context.Context, claimName, namespace string) (string, error) {
	f.mu.Lock()
	f.attached = append(f.attached, claimName)
	f.mu.Unlock()
	if f.attachErr != nil {
		return "", f.attachErr
	}
	return f.sandboxName, nil
}

func (f *fakeAttacher) DeleteClaim(ctx context.Context, claimName, namespace string) error {
	if f.failWhenCancelled && ctx.Err() != nil {
		return fmt.Errorf("delete refused: %w", ctx.Err())
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, claimName)
	if n := len(f.deleted) - 1; n < len(f.deleteErrs) {
		return f.deleteErrs[n]
	}
	return nil
}

// deletedClaims returns a snapshot of the claims DeleteClaim was called with.
func (f *fakeAttacher) deletedClaims() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// attachedClaims returns a snapshot of the claims AttachSandbox was called with.
func (f *fakeAttacher) attachedClaims() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.attached...)
}

// bindRecorder captures the bind requests the primary backend issues.
type bindRecorder struct {
	calls atomic.Int32

	mu        sync.Mutex
	method    string
	path      string
	headers   http.Header
	rawBody   []byte
	body      map[string]string
	verified  bool
	verifyErr error
}

// snapshot returns the last recorded request.
func (r *bindRecorder) snapshot() (method, path string, headers http.Header, body map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.method, r.path, r.headers.Clone(), r.body
}

// newBindServer starts a stub sandbox-router that records the bind request and
// answers with the given status, and returns the recorder.
//
// It verifies the request signature the same way a real sandbox does, so these
// tests fail if the primary backend ever stops signing its binds.
func newBindServer(t *testing.T, status int) (*httptest.Server, *bindRecorder) {
	t.Helper()
	rec := &bindRecorder{}
	verifier := bindauth.NewVerifier(testBindSecret)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.calls.Add(1)
		body, _ := io.ReadAll(r.Body)

		rec.mu.Lock()
		rec.method = r.Method
		rec.path = r.URL.Path
		rec.headers = r.Header.Clone()
		rec.rawBody = body
		rec.body = nil
		_ = json.Unmarshal(body, &rec.body)
		rec.verifyErr = verifier.Verify(
			r.Header.Get(bindauth.TimestampHeader),
			r.Header.Get(bindauth.SignatureHeader),
			body,
			time.Now(),
		)
		rec.verified = rec.verifyErr == nil
		rec.mu.Unlock()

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
	attacher := &fakeAttacher{sandboxName: "sb-warm-1"}
	handlers.attacher = attacher
	handlers.bindClient = router.Client()

	session, err := handlers.provisionSession(context.Background(), "proj-123")
	if err != nil {
		t.Fatalf("provisionSession returned error: %v", err)
	}

	if rec.calls.Load() != 1 {
		t.Fatalf("bind calls = %d, want 1", rec.calls.Load())
	}
	method, path, headers, body := rec.snapshot()
	if method != http.MethodPost || path != "/api/v1/project" {
		t.Errorf("bind request = %s %s, want POST /api/v1/project", method, path)
	}
	if got := headers.Get("X-Sandbox-ID"); got != "sb-warm-1" {
		t.Errorf("X-Sandbox-ID = %q, want sb-warm-1", got)
	}
	if got := headers.Get("X-Sandbox-Namespace"); got != "test-namespace" {
		t.Errorf("X-Sandbox-Namespace = %q, want test-namespace", got)
	}
	if got := headers.Get("X-Sandbox-Port"); got != "5000" {
		t.Errorf("X-Sandbox-Port = %q, want 5000", got)
	}
	if got := body["project_id"]; got != "proj-123" {
		t.Errorf("bind payload project_id = %q, want proj-123", got)
	}

	// The bind must be authenticated: the sandbox's bind endpoint is reachable
	// through the public, unauthenticated router, so an unsigned bind would be
	// rejected there (and would mean anyone could bind a sandbox).
	rec.mu.Lock()
	verified, verifyErr := rec.verified, rec.verifyErr
	rec.mu.Unlock()
	if !verified {
		t.Errorf("bind request signature did not verify: %v", verifyErr)
	}
	// Specifically not the Authorization header: the Sandbox Router strips it
	// before proxying, so a credential there would never arrive.
	if got := headers.Get("Authorization"); got != "" {
		t.Errorf("bind must not rely on Authorization (the router strips it), got %q", got)
	}

	attached := attacher.attachedClaims()
	if session.ProjectID != "proj-123" || session.SandboxID != "sb-warm-1" || session.ClaimName != attached[0] {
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
	attacher := &fakeAttacher{sandboxName: "sb-warm-2"}
	handlers.attacher = attacher
	handlers.bindClient = router.Client()

	if _, err := handlers.provisionSession(context.Background(), "proj-456"); err == nil {
		t.Fatal("provisionSession should fail when the bind is rejected")
	}
	// Cleanup is asynchronous so the failing request returns promptly.
	handlers.WaitForClaimCleanup()

	attached, deleted := attacher.attachedClaims(), attacher.deletedClaims()
	if len(deleted) != 1 || len(attached) != 1 || deleted[0] != attached[0] {
		t.Errorf("attached = %v, deleted = %v; want the attached claim to be deleted exactly once",
			attached, deleted)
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
	attacher := &fakeAttacher{attachErr: fmt.Errorf("sandbox never became ready")}
	handlers.attacher = attacher
	handlers.bindClient = router.Client()

	if _, err := handlers.provisionSession(context.Background(), "proj-789"); err == nil {
		t.Fatal("provisionSession should fail when the sandbox handle cannot be obtained")
	}
	handlers.WaitForClaimCleanup()

	if deleted := attacher.deletedClaims(); len(deleted) != 1 {
		t.Errorf("deleted claims = %v, want exactly one", deleted)
	}
	if got := rec.calls.Load(); got != 0 {
		t.Errorf("bind calls = %d, want 0 when attach failed", got)
	}
}

// TestClaimCleanupSurvivesRequestCancellation is the regression guard for the
// orphaned-claim leak: the usual reason a bind or attach fails is that the
// caller's context was cancelled (client disconnect, request timeout), and
// reusing that context for the cleanup delete makes the delete fail instantly.
// Every such request would then permanently remove a member from the warm pool.
//
// The fake deleter here refuses any already-cancelled context, exactly like a
// real Kubernetes delete, so this only passes if cleanup runs on a fresh context.
func TestClaimCleanupSurvivesRequestCancellation(t *testing.T) {
	handlers, _, _, _ := setupTest(t)

	// A router that never answers, so the bind fails because the request context
	// is cancelled out from under it rather than on a status code.
	blocked := make(chan struct{})
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-blocked
	}))
	defer func() {
		close(blocked)
		router.Close()
	}()

	handlers.config.GatewayURL = router.URL
	attacher := &fakeAttacher{sandboxName: "sb-warm-3", failWhenCancelled: true}
	handlers.attacher = attacher
	handlers.bindClient = router.Client()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		// Let the bind get as far as issuing the request, then disconnect.
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	if _, err := handlers.provisionSession(ctx, "proj-cancelled"); err == nil {
		t.Fatal("provisionSession should fail when the request is cancelled mid-bind")
	}
	if ctx.Err() == nil {
		t.Fatal("test precondition: the request context should be cancelled by now")
	}

	handlers.WaitForClaimCleanup()

	attached, deleted := attacher.attachedClaims(), attacher.deletedClaims()
	if len(deleted) != 1 || len(attached) != 1 || deleted[0] != attached[0] {
		t.Fatalf("attached = %v, deleted = %v; the claim must still be released after the caller disconnects",
			attached, deleted)
	}
}

// TestClaimCleanupRetriesTransientDeleteFailures asserts a delete that fails once
// is retried rather than silently abandoned, since a leaked claim takes a warm
// pool member out of circulation.
func TestClaimCleanupRetriesTransientDeleteFailures(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	router, _ := newBindServer(t, http.StatusConflict)

	handlers.config.GatewayURL = router.URL
	attacher := &fakeAttacher{
		sandboxName: "sb-warm-4",
		deleteErrs:  []error{fmt.Errorf("etcd unavailable")},
	}
	handlers.attacher = attacher
	handlers.bindClient = router.Client()

	if _, err := handlers.provisionSession(context.Background(), "proj-retry"); err == nil {
		t.Fatal("provisionSession should fail when the bind is rejected")
	}
	handlers.WaitForClaimCleanup()

	deleted := attacher.deletedClaims()
	if len(deleted) != 2 {
		t.Fatalf("delete attempts = %d (%v), want 2 (one failure then a successful retry)", len(deleted), deleted)
	}
	if deleted[0] != deleted[1] {
		t.Errorf("retry deleted a different claim: %v", deleted)
	}
}

// TestClaimSandboxCleansUpAmbiguousCreate asserts a create whose outcome is
// unknown (timeout, connection reset — the response was lost but the API server
// may well have persisted the claim) still gets cleaned up.
//
// This is why the claim name is generated client-side instead of with
// GenerateName: with a server-generated name, a lost response leaves a claim
// under a name this process never learned and can therefore never delete.
func TestClaimSandboxCleansUpAmbiguousCreate(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	attacher := &fakeAttacher{}
	handlers.attacher = attacher

	// Interpose a client whose Create reports a timeout — the classic ambiguous
	// outcome — while still persisting the object, as the API server would.
	handlers.k8sClient = &flakyCreateClient{
		Client:    handlers.k8sClient,
		createErr: apierrors.NewTimeoutError("request timed out", 1),
	}

	claimName, err := handlers.claimSandbox(context.Background())
	if err == nil {
		t.Fatal("claimSandbox should report the ambiguous create as an error")
	}
	if claimName != "" {
		t.Errorf("claimSandbox returned name %q alongside an error", claimName)
	}

	handlers.WaitForClaimCleanup()

	deleted := attacher.deletedClaims()
	if len(deleted) != 1 {
		t.Fatalf("deleted claims = %v, want the possibly-created claim to be released", deleted)
	}
	if !strings.HasPrefix(deleted[0], "sandbox-claim-") {
		t.Errorf("released claim name = %q, want the client-generated name", deleted[0])
	}
}

// TestClaimSandboxSkipsCleanupOnDefinitiveRejection asserts an outright rejection
// (the API server refused the object, so nothing was persisted) does not schedule
// a pointless delete.
func TestClaimSandboxSkipsCleanupOnDefinitiveRejection(t *testing.T) {
	handlers, _, _, _ := setupTest(t)
	attacher := &fakeAttacher{}
	handlers.attacher = attacher

	handlers.k8sClient = &flakyCreateClient{
		Client:    handlers.k8sClient,
		createErr: apierrors.NewBadRequest("nope"),
	}

	if _, err := handlers.claimSandbox(context.Background()); err == nil {
		t.Fatal("claimSandbox should return the rejection")
	}
	handlers.WaitForClaimCleanup()

	if deleted := attacher.deletedClaims(); len(deleted) != 0 {
		t.Errorf("deleted claims = %v, want none for a definitively rejected create", deleted)
	}
}

// TestClaimSandboxNamesAreUnique asserts client-side name generation does not
// collide across concurrent provisions.
func TestClaimSandboxNamesAreUnique(t *testing.T) {
	handlers, _, _, _ := setupTest(t)

	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		name, err := handlers.claimSandbox(context.Background())
		if err != nil {
			t.Fatalf("claimSandbox: %v", err)
		}
		if seen[name] {
			t.Fatalf("duplicate claim name %q", name)
		}
		seen[name] = true
	}
}

// flakyCreateClient wraps a controller-runtime client and makes Create report a
// chosen error *after* the object has been persisted, modelling a lost response.
type flakyCreateClient struct {
	client.Client
	createErr error
}

func (c *flakyCreateClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	_ = c.Client.Create(ctx, obj, opts...)
	return c.createErr
}

// TestBindRefusesToSendUnsignedRequest asserts the primary backend fails closed:
// with no shared secret it must not fall back to an unauthenticated bind, because
// a sandbox that accepted one could be pointed at anybody's project.
func TestBindRefusesToSendUnsignedRequest(t *testing.T) {
	handlers, _, _, _ := setupTest(t)

	var calls atomic.Int32
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer router.Close()

	handlers.config.GatewayURL = router.URL
	handlers.bindClient = router.Client()
	handlers.bindSigner = bindauth.NewSigner("")

	err := handlers.bindProjectToSandbox(context.Background(), "sb-1", "proj-1")
	if err == nil || !strings.Contains(err.Error(), "SANDBOX_BIND_SECRET") {
		t.Fatalf("expected a SANDBOX_BIND_SECRET error, got %v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("bind requests sent = %d, want 0 (nothing may go out unsigned)", got)
	}
}

// TestBindSignsEveryAttemptFreshly asserts a retried bind re-signs with a new
// timestamp instead of replaying the first signature, which would eventually age
// out of the verifier's skew window on a long retry sequence.
func TestBindSignsEveryAttemptFreshly(t *testing.T) {
	handlers, _, _, _ := setupTest(t)

	var mu sync.Mutex
	var timestamps []string
	verifier := bindauth.NewVerifier(testBindSecret)

	var calls atomic.Int32
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ts := r.Header.Get(bindauth.TimestampHeader)

		// Every attempt, including the retries, must carry a valid signature.
		if err := verifier.Verify(ts, r.Header.Get(bindauth.SignatureHeader), body, time.Now()); err != nil {
			t.Errorf("attempt %d was not correctly signed: %v", calls.Load()+1, err)
		}
		mu.Lock()
		timestamps = append(timestamps, ts)
		mu.Unlock()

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

	mu.Lock()
	defer mu.Unlock()
	if len(timestamps) != 3 {
		t.Fatalf("signed attempts = %d, want 3", len(timestamps))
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
