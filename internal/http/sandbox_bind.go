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

// bindProjectToSandbox tells a claimed sandbox which project it serves. This is
// what replaces injecting PROJECT_ID via SandboxClaim.Spec.Env (see
// claimSandbox for why the claim has to stay bare).
//
// The call is routed through the Sandbox Router using its header-based
// addressing (X-Sandbox-ID / X-Sandbox-Namespace / X-Sandbox-Port), which works
// from outside the cluster and does not depend on wildcard DNS. It returns as
// soon as the sandbox acknowledges the binding; the workspace bootstrap (S3
// rehydrate, npm install, Vite) continues asynchronously inside the sandbox.
func (h *Handlers) bindProjectToSandbox(ctx context.Context, sandboxName, projectID string) error {
	if sandboxName == "" {
		return errors.New("sandbox name is required to bind a project")
	}
	if projectID == "" {
		return errors.New("project id is required to bind a project")
	}

	base := normalizeGatewayURL(h.config.GatewayURL)
	if base == "" {
		return fmt.Errorf("GATEWAY_URL is not configured, cannot bind project to sandbox %q", sandboxName)
	}

	// Fail closed. Binding decides which project's workspace a sandbox
	// rehydrates from S3, and the Sandbox Router in front of it is
	// unauthenticated, so an unsigned bind must never be sent.
	if !h.bindSigner.Configured() {
		return fmt.Errorf("SANDBOX_BIND_SECRET is not configured, refusing to send an unauthenticated bind to sandbox %q", sandboxName)
	}

	payload, err := json.Marshal(map[string]string{"project_id": projectID})
	if err != nil {
		return fmt.Errorf("failed to encode bind payload: %w", err)
	}

	var lastErr error
	for attempt := 1; attempt <= bindAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("bind cancelled: %w", ctx.Err())
			case <-time.After(bindRetryDelay):
			}
		}

		lastErr = h.doBindRequest(ctx, base, sandboxName, payload)
		if lastErr == nil {
			slog.Info("bound project to sandbox", "sandbox", sandboxName, "projectId", projectID, "attempt", attempt)
			return nil
		}
		if !isRetryableBindError(lastErr) {
			break
		}
		slog.Warn("bind attempt failed, retrying", "sandbox", sandboxName, "projectId", projectID, "attempt", attempt, "error", lastErr)
	}

	return fmt.Errorf("failed to bind project to sandbox %q: %w", sandboxName, lastErr)
}

// bindStatusError carries the HTTP status of a rejected bind so the retry
// decision can distinguish a transient router/sandbox hiccup from a definitive
// rejection (e.g. 409 already bound to another project).
type bindStatusError struct {
	status int
	body   string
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
	req.Header.Set("X-Sandbox-ID", sandboxName)
	req.Header.Set("X-Sandbox-Namespace", h.config.Namespace)
	req.Header.Set("X-Sandbox-Port", sandboxAgentPort)

	// Authenticate the bind. The signature is re-computed per attempt so a retry
	// carries a fresh timestamp instead of aging out of the verifier's window.
	// Note this cannot go in the Authorization header: the router strips that
	// before proxying to the sandbox.
	timestamp, signature, err := h.bindSigner.Sign(payload, time.Now())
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
	return &bindStatusError{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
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
