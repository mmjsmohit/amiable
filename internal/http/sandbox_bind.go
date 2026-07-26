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
)

// bindProjectToSandbox tells a claimed sandbox which project it serves.
//
// This replaces injecting PROJECT_ID via SandboxClaim.Spec.Env: in
// agent-sandbox v0.5.0 a claim carrying Env (or volumeClaimTemplates) makes the
// controller bypass warm-pool adoption and cold-create a Sandbox, which also
// provisions a brand new PVC per project. Claims are now bare, so an
// already-warm Sandbox (with an already-bound volume) is adopted, and the
// project ID is delivered over HTTP afterwards.
//
// The call is routed through the Sandbox Router using its header-based
// addressing (X-Sandbox-ID / X-Sandbox-Namespace / X-Sandbox-Port), which works
// from outside the cluster and does not depend on wildcard DNS. It returns as
// soon as the sandbox acknowledges the binding; the workspace bootstrap (S3
// rehydrate, npm install, Vite) continues asynchronously inside the sandbox.
func (h *Handlers) bindProjectToSandbox(ctx context.Context, sandboxName, projectID string) error {
	if sandboxName == "" {
		return fmt.Errorf("sandbox name is required to bind a project")
	}
	if projectID == "" {
		return fmt.Errorf("project id is required to bind a project")
	}

	base := normalizeGatewayURL(h.config.GatewayURL)
	if base == "" {
		return fmt.Errorf("GATEWAY_URL is not configured, cannot bind project to sandbox %q", sandboxName)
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

		lastErr = h.doBindRequest(ctx, base, sandboxName, projectID, payload)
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
func (h *Handlers) doBindRequest(ctx context.Context, base, sandboxName, projectID string, payload []byte) error {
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

	resp, err := h.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("bind request failed: %w", err)
	}
	defer resp.Body.Close()

	// 200 (already bound to this project) and 202 (binding accepted, bootstrap
	// started) are both success.
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return &bindStatusError{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
}

// httpClient returns the client used for sandbox bind calls, defaulting to a
// bounded-timeout client. Tests inject their own.
func (h *Handlers) httpClient() *http.Client {
	if h.bindClient != nil {
		return h.bindClient
	}
	return &http.Client{Timeout: bindTimeout}
}

// normalizeGatewayURL makes GATEWAY_URL usable as a request base: it trims
// trailing slashes and prepends http:// when no scheme is present (a bare
// host:port would otherwise be parsed as a relative path).
func normalizeGatewayURL(raw string) string {
	url := strings.TrimSpace(raw)
	if url == "" {
		return ""
	}
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		url = "http://" + url
	}
	return strings.TrimRight(url, "/")
}
