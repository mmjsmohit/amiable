package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/mmjsmohit/amiable/internal/bindauth"
)

const (
	// sandboxAgentPort is the port the Secondary Backend's agent API listens on.
	sandboxAgentPort = "5000"

	// bindPath is the Secondary Backend endpoint that assigns a project to a
	// claimed sandbox and kicks off its workspace bootstrap.
	bindPath = "/api/v1/project"

	// bindTimeout bounds a single bind attempt. The bind call itself returns as
	// soon as the sandbox has recorded the project (bootstrap continues in the
	// background there), so this only has to cover one round trip through the
	// Sandbox Router.
	bindTimeout = 10 * time.Second

	// bindAttempts is how many times a bind is attempted. A freshly adopted
	// warm sandbox is Ready, but the router can still momentarily fail to reach
	// it while its Service endpoints settle.
	bindAttempts = 3

	// bindRetryDelay is the pause between bind attempts.
	bindRetryDelay = 500 * time.Millisecond

	// maxBindResponseBytes caps how much of a bind response is read; the body is
	// only used for error messages.
	maxBindResponseBytes = 4 << 10
)

// bindOutcome classifies why a bind failed, which decides whether the claim may
// be released.
//
// This distinction is load-bearing. A transport error, a cancelled caller
// context, or an ambiguous 5xx does NOT prove the sandbox never processed the
// request: it can have recorded the project and started bootstrap and then had
// its response lost. Releasing the claim in that case deletes a sandbox that is
// actively bootstrapping somebody's workspace, and under an exhausted block
// storage quota the pool member it destroys may be unreplaceable. A leaked claim
// is recoverable by hand; a deleted live sandbox is not. So the claim is only
// released when the sandbox positively told us it did nothing.
type bindOutcome int

const (
	// bindOutcomeUnknown means the sandbox may or may not have bound. Keep the
	// claim.
	bindOutcomeUnknown bindOutcome = iota

	// bindOutcomeRejected means the sandbox answered and said it did not bind,
	// in a way that proves no state was touched. Safe to release the claim.
	bindOutcomeRejected

	// bindOutcomeBound means the bind succeeded; there is nothing to release.
	bindOutcomeBound
)

// releasable reports whether a claim may be deleted after this outcome.
func (o bindOutcome) releasable() bool { return o == bindOutcomeRejected }

// bindProjectToSandbox tells a claimed sandbox which project it serves. This is
// what replaces injecting PROJECT_ID via SandboxClaim.Spec.Env (see
// claimSandbox for why the claim has to stay bare).
//
// The call is routed through the Sandbox Router using its header-based
// addressing (X-Sandbox-ID / X-Sandbox-Namespace / X-Sandbox-Port), which works
// from outside the cluster and does not depend on wildcard DNS. It returns as
// soon as the sandbox acknowledges the binding; the workspace bootstrap (S3
// rehydrate, npm install, Vite) continues asynchronously inside the sandbox.
// It returns a bindOutcome alongside the error so the caller can decide whether
// releasing the claim is safe; see bindOutcome.
func (h *Handlers) bindProjectToSandbox(ctx context.Context, sandboxName, projectID string) (bindOutcome, error) {
	if sandboxName == "" {
		return bindOutcomeRejected, errors.New("sandbox name is required to bind a project")
	}
	if projectID == "" {
		return bindOutcomeRejected, errors.New("project id is required to bind a project")
	}

	base := normalizeGatewayURL(h.config.GatewayURL)
	if base == "" {
		return bindOutcomeRejected, fmt.Errorf("GATEWAY_URL is not configured, cannot bind project to sandbox %q", sandboxName)
	}

	// Fail closed. Binding decides which project's workspace a sandbox
	// rehydrates from S3, and the Sandbox Router in front of it is
	// unauthenticated, so an unsigned bind must never be sent.
	//
	// Nothing was sent, so the claim is definitively unbound and safe to release.
	if !h.bindSigner.Configured() {
		return bindOutcomeRejected, fmt.Errorf("SANDBOX_BIND_SECRET is not configured, refusing to send an unauthenticated bind to sandbox %q", sandboxName)
	}

	payload, err := json.Marshal(map[string]string{"project_id": projectID})
	if err != nil {
		return bindOutcomeRejected, fmt.Errorf("failed to encode bind payload: %w", err)
	}

	var lastErr error
	var cancelled bool
	for attempt := 1; attempt <= bindAttempts && !cancelled; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				// The caller gave up mid-flight. Earlier attempts may already
				// have reached the sandbox, so this is an unknown outcome, not a
				// proven non-bind.
				lastErr = fmt.Errorf("bind cancelled: %w", ctx.Err())
				cancelled = true
				continue
			case <-time.After(bindRetryDelay):
			}
		}

		lastErr = h.doBindRequest(ctx, base, sandboxName, payload)
		if lastErr == nil {
			slog.Info("bound project to sandbox", "sandbox", sandboxName, "projectId", projectID, "attempt", attempt)
			return bindOutcomeBound, nil
		}
		if !isRetryableBindError(lastErr) {
			break
		}
		slog.Warn("bind attempt failed, retrying", "sandbox", sandboxName, "projectId", projectID, "attempt", attempt, "error", lastErr)
	}

	err = fmt.Errorf("failed to bind project to sandbox %q: %w", sandboxName, lastErr)
	if classifyBindFailure(lastErr) == bindOutcomeRejected {
		return bindOutcomeRejected, err
	}

	// The outcome is unknown: the sandbox may have recorded the binding and
	// started bootstrap before its response was lost. Ask it directly before
	// concluding anything, on a context of our own — the usual reason we get here
	// is that the caller's context was cancelled.
	boundTo, reconcileErr := h.reconcileBinding(sandboxName)
	switch {
	case reconcileErr != nil:
		slog.Error("bind outcome is unknown and could not be reconciled; keeping the claim so a possibly-bound sandbox is not destroyed",
			"sandbox", sandboxName, "projectId", projectID, "sendError", lastErr, "reconcileError", reconcileErr)
		return bindOutcomeUnknown, err

	case boundTo == projectID:
		// The bind did land; only the response was lost. Nothing to clean up.
		slog.Warn("bind response was lost but the sandbox reports it is bound to this project; treating the bind as successful",
			"sandbox", sandboxName, "projectId", projectID, "sendError", lastErr)
		return bindOutcomeBound, nil

	case boundTo == "":
		// Positive proof: the sandbox answered and is still unbound, so nothing
		// was applied and the claim is safe to release.
		slog.Warn("bind failed and the sandbox confirms it is still unbound; releasing the claim",
			"sandbox", sandboxName, "projectId", projectID, "sendError", lastErr)
		return bindOutcomeRejected, err

	default:
		// Bound to somebody else. Its claim belongs to that project now, so it
		// must not be deleted on our behalf.
		slog.Error("bind failed and the sandbox reports a different binding; keeping the claim",
			"sandbox", sandboxName, "projectId", projectID, "boundTo", boundTo, "sendError", lastErr)
		return bindOutcomeUnknown, err
	}
}

// classifyBindFailure decides whether a failed bind proves the sandbox did not
// bind. Only a definitive, recognisably-from-the-agent rejection counts;
// everything else (transport failure, cancellation, 5xx, an unrecognised body)
// is treated as unknown, because guessing wrong here deletes a live sandbox.
func classifyBindFailure(err error) bindOutcome {
	var statusErr *bindStatusError
	if !errors.As(err, &statusErr) {
		// No HTTP response at all: transport error, timeout, or cancellation.
		// The request may well have been processed.
		return bindOutcomeUnknown
	}

	switch statusErr.status {
	case http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusRequestEntityTooLarge,
		http.StatusServiceUnavailable:
		// The agent rejected the request before touching any state: a malformed
		// or oversized payload, a signature it would not accept, or no bind
		// secret configured at all.
		//
		// Deliberately NOT included: 409 (the sandbox is bound to a different
		// project, so its claim belongs to that project and must not be deleted)
		// and 5xx other than 503 (the bind may have partially applied).
		if statusErr.fromAgent {
			return bindOutcomeRejected
		}
		return bindOutcomeUnknown
	default:
		return bindOutcomeUnknown
	}
}

// reconcileBinding asks a sandbox what project it is bound to, returning "" for
// unbound. It is the recovery path for a lost bind response: it turns "we don't
// know" into either "it did bind", "it definitely did not", or a hard error.
//
// It deliberately runs on its own context rather than the caller's: the case it
// exists for is precisely a cancelled or timed-out request, where reusing that
// context would fail instantly.
//
// GET /api/v1/project is unauthenticated, but the answer is only ever used to
// decide whether to KEEP a claim, or to accept a bind we already sent a signed
// request for. It never grants access to anything and never widens what a
// sandbox may be bound to, so the worst a forged answer achieves is a session
// pointing at a sandbox that never becomes ready — which the frontend already
// surfaces as a terminal workspace failure.
func (h *Handlers) reconcileBinding(sandboxName string) (string, error) {
	base := normalizeGatewayURL(h.config.GatewayURL)
	if base == "" {
		return "", errors.New("GATEWAY_URL is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), bindTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+bindPath, nil)
	if err != nil {
		return "", err
	}
	h.routeToSandbox(req, sandboxName)

	resp, err := h.bindClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBindResponseBytes))
	if resp.StatusCode != http.StatusOK {
		return "", &bindStatusError{status: resp.StatusCode, body: strings.TrimSpace(string(body)), fromAgent: true}
	}

	var state struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(body, &state); err != nil {
		return "", fmt.Errorf("unreadable binding state: %w", err)
	}
	return state.ProjectID, nil
}

// bindStatusError carries the HTTP status of a rejected bind so the retry
// decision can distinguish a transient router/sandbox hiccup from a definitive
// rejection (e.g. 409 already bound to another project).
type bindStatusError struct {
	status int
	body   string

	// fromAgent reports whether the response came from the sandbox agent rather
	// than from the Sandbox Router in front of it. It matters because only the
	// agent can tell us anything about the binding: a 400 synthesised by the
	// router (it answers plain text, e.g. when it cannot resolve a sandbox ID)
	// says nothing about whether the agent ever saw the request, so it must not
	// be read as proof that no bind happened.
	fromAgent bool
}

func (e *bindStatusError) Error() string {
	return fmt.Sprintf("sandbox returned status %d: %s", e.status, e.body)
}

// isRetryableBindError reports whether another attempt could plausibly succeed:
// transport errors and 5xx responses (the router answers 502 while a sandbox
// Service endpoint is still settling) are retried, 4xx responses are not.
func isRetryableBindError(err error) bool {
	var statusErr *bindStatusError
	if errors.As(err, &statusErr) {
		return statusErr.status >= 500
	}
	return true
}

// doBindRequest performs a single POST to the sandbox's bind endpoint.
func (h *Handlers) doBindRequest(ctx context.Context, base, sandboxName string, payload []byte) error {
	reqCtx, cancel := context.WithTimeout(ctx, bindTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+bindPath, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("failed to build bind request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	h.routeToSandbox(req, sandboxName)

	// Authenticate the bind. The signature covers the routing triple above as
	// well as the method, path and body, so a captured request cannot be
	// re-aimed at a different sandbox (the router picks its target from exactly
	// those headers). It is re-computed per attempt so a retry carries a fresh
	// timestamp instead of aging out of the verifier's window. Note it cannot go
	// in the Authorization header: the router strips that before proxying.
	timestamp, signature, err := h.bindSigner.Sign(bindauth.RequestFromHTTP(req), payload, time.Now())
	if err != nil {
		return fmt.Errorf("failed to sign bind request: %w", err)
	}
	req.Header.Set(bindauth.TimestampHeader, timestamp)
	req.Header.Set(bindauth.SignatureHeader, signature)

	resp, err := h.bindClient.Do(req)
	if err != nil {
		return fmt.Errorf("bind request failed: %w", err)
	}
	defer resp.Body.Close()

	// Drain a bounded amount of the body so the connection can be reused, and
	// so a rejection can quote what the sandbox said.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBindResponseBytes))

	// 200 (already bound to this project) and 202 (binding accepted, bootstrap
	// started) are both success.
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted {
		return nil
	}
	return &bindStatusError{
		status:    resp.StatusCode,
		body:      strings.TrimSpace(string(body)),
		fromAgent: isAgentResponse(resp),
	}
}

// routeToSandbox sets the Sandbox Router's routing triple, which is how a
// request reaches one specific sandbox's agent API. The bind signature covers
// these headers, so they must be in place before the request is signed.
func (h *Handlers) routeToSandbox(req *http.Request, sandboxName string) {
	req.Header.Set(bindauth.SandboxIDHeader, sandboxName)
	req.Header.Set(bindauth.SandboxNamespaceHeader, h.config.Namespace)
	req.Header.Set(bindauth.SandboxPortHeader, sandboxAgentPort)
}

// isAgentResponse reports whether a response was produced by the sandbox agent
// rather than synthesised by the Sandbox Router in front of it. The agent answers
// every error as JSON (writeJSONError); the router answers plain text. Getting
// this wrong only ever costs a retained claim, never a deleted one.
func isAgentResponse(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json")
}

// normalizeGatewayURL makes GATEWAY_URL usable as a request base: it trims
// trailing slashes and prepends http:// when no scheme is present (a bare
// host:port would otherwise be parsed as a relative path).
func normalizeGatewayURL(raw string) string {
	base := strings.TrimSpace(raw)
	if base == "" {
		return ""
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	return strings.TrimRight(base, "/")
}
