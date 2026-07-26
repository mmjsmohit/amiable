package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/mmjsmohit/amiable/internal/s3"
)

// ErrTerminal marks a bootstrap failure that cannot succeed on a retry —
// a malformed workspace, an unusable vite config, a broken dev script. Callers
// match it with errors.Is to skip the retry budget and fail fast, since
// retrying a deterministic failure only delays the pod replacement that will
// actually fix it.
var ErrTerminal = errors.New("unrecoverable bootstrap failure")

// terminal builds an error marked with ErrTerminal so retries are skipped.
func terminal(format string, args ...any) error {
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), ErrTerminal)
}

// npmCmd builds an npm command rooted at dir with stdout/stderr wired through.
func npmCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "npm", args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd
}

// restoreNodeModulesCache attempts to restore node_modules from the S3 cache
// keyed by the package-lock.json hash. It returns the lockfile hash (empty if
// unavailable) and whether the cache was successfully restored.
func restoreNodeModulesCache(ctx context.Context, projectID, workspaceDir string, s3Client *s3.Client) (string, bool) {
	if s3Client == nil {
		return "", false
	}

	lockHash, err := s3.PackageLockHash(workspaceDir)
	if err != nil {
		slog.Debug("package-lock.json unavailable, node_modules caching disabled", "error", err)
		return "", false
	}

	restored, err := s3Client.RestoreNodeModules(ctx, projectID, workspaceDir, lockHash)
	if err != nil {
		slog.Warn("failed to restore node_modules from cache, falling back to npm install", "error", err)
		return lockHash, false
	}

	return lockHash, restored
}

// Bootstrap initializes the workspace by downloading the S3 tarball if it exists.
// Otherwise, it scaffolds a fresh Vite React+TS app. Dependencies are restored
// from the S3 node_modules cache when the package-lock.json hash matches,
// otherwise npm install runs and the result is cached. It then patches the Vite
// config for hostname support (nip.io routing) and starts the Vite dev server on
// port 3000, returning only once that server actually serves a request.
func Bootstrap(ctx context.Context, projectID string, workspaceDir string, s3Client *s3.Client) (*ViteServer, error) {
	// 1. Ensure workspace directory exists
	if err := os.MkdirAll(workspaceDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create workspace dir: %w", err)
	}

	// 2. Check S3 if workspace tarball exists
	exists := false
	if s3Client != nil {
		var err error
		exists, err = s3Client.WorkspaceExists(ctx, projectID)
		if err != nil {
			slog.Error("failed to check S3 workspace existence, defaulting to fresh scaffold", "error", err)
		}
	}

	if exists {
		// Download and extract S3 tarball
		slog.Info("Found existing workspace in S3, rehydrating...", "projectId", projectID)
		if err := s3Client.DownloadWorkspace(ctx, projectID, workspaceDir); err != nil {
			return nil, fmt.Errorf("failed to download workspace from S3: %w", err)
		}
	} else {
		slog.Info("No existing workspace found in S3, bootstrapping fresh React+TypeScript project", "projectId", projectID)
	}

	// Scaffold whichever path we took: a rehydrated tarball is not guaranteed to
	// be a usable project either — a workspace holding only package-lock.json
	// used to be treated as "already scaffolded", and npm run dev then failed
	// with ENOENT.
	if err := scaffoldIfNeeded(ctx, workspaceDir); err != nil {
		return nil, err
	}

	// 3. Restore node_modules from the S3 cache when the package-lock.json hash
	// matches a previously uploaded tarball; otherwise run npm install and cache
	// the result for the next bootstrap.
	lockHash, restored := restoreNodeModulesCache(ctx, projectID, workspaceDir, s3Client)
	if restored {
		slog.Info("Restored node_modules from S3 cache, skipping npm install", "projectId", projectID)
	} else {
		slog.Info("Running npm install...")
		if err := npmCmd(ctx, workspaceDir, "install").Run(); err != nil {
			return nil, fmt.Errorf("failed to run npm install: %w", err)
		}

		// Cache node_modules for faster resume next time.
		if s3Client != nil && lockHash != "" {
			if err := s3Client.CacheNodeModules(ctx, projectID, workspaceDir, lockHash); err != nil {
				slog.Warn("failed to cache node_modules", "error", err)
			}
		}
	}

	// 4. Patch vite.config.ts to allow nip.io hostnames.
	// The Sandbox Router routes preview traffic via subdomains like
	// <sandbox-id>.3000.<router-ip>.nip.io:8080. Vite's dev server rejects
	// non-localhost Host headers by default, causing 502 errors.
	if err := patchViteConfig(workspaceDir); err != nil {
		slog.Warn("failed to patch vite.config.ts for hostname support, preview may not work through router", "error", err)
	}

	// 5. Start Vite dev server in the background and wait for it to serve.
	slog.Info("Starting Vite dev server...")
	cmdVite := exec.Command("npm", viteDevArgs()...)
	cmdVite.Dir = workspaceDir
	cmdVite.Stdout = os.Stdout
	cmdVite.Stderr = os.Stderr

	if err := cmdVite.Start(); err != nil {
		return nil, fmt.Errorf("failed to start Vite dev server: %w", err)
	}

	// Start only proves the process was spawned. A restored vite.config.ts that
	// fails to parse, a broken dev script, or a port conflict all let the
	// process exit moments later. Wait until the dev server actually serves a
	// request before reporting success, so readiness is never set while
	// previews would still 502.
	vite := newViteServer(cmdVite)
	if err := vite.waitReady(ctx, viteProbeURL, viteReadyTimeout); err != nil {
		vite.Stop()
		return nil, err
	}

	slog.Info("Vite dev server started and serving requests", "port", vitePort)
	return vite, nil
}

const (
	// viteHost and vitePort are passed to the dev server in Bootstrap.
	// viteProbeURL must stay in step with them: it is what waitReady polls to
	// decide the server is serviceable. Note that --host 0.0.0.0 binds IPv4
	// only, hence the explicit 127.0.0.1 (not localhost, which may resolve to
	// ::1 first) in the probe URL.
	viteHost     = "0.0.0.0"
	vitePort     = "3000"
	viteProbeURL = "http://127.0.0.1:" + vitePort + "/"

	// viteReadyTimeout bounds how long we wait for the dev server to serve.
	viteReadyTimeout = 90 * time.Second
	// vitePollInterval is how often the dev server is probed while waiting.
	vitePollInterval = 250 * time.Millisecond
)

// viteDevArgs builds the npm arguments that launch the dev server.
//
// --strictPort makes Vite fail instead of silently moving to the next free
// port. Without it, a port-3000 squatter would leave Vite alive on 3001 while
// the readiness probe succeeded against the unrelated process, so the sandbox
// would report ready while serving somebody else's content. Everything after
// the bare "--" is forwarded by npm to Vite itself.
func viteDevArgs() []string {
	return []string{"run", "dev", "--", "--host", viteHost, "--port", vitePort, "--strictPort"}
}

// ViteServer is a running Vite dev server. It owns the single permitted
// exec.Cmd.Wait call, exposing the result over Exited so callers can both wait
// for startup and keep monitoring the process afterwards: a dev server that
// crashes later must drop the sandbox back out of readiness rather than leave
// /readyz reporting 200 forever.
type ViteServer struct {
	cmd    *exec.Cmd
	exited chan error
}

// newViteServer takes ownership of an already-started command.
func newViteServer(cmd *exec.Cmd) *ViteServer {
	v := &ViteServer{cmd: cmd, exited: make(chan error, 1)}
	go func() { v.exited <- cmd.Wait() }()
	return v
}

// Exited yields the process's exit error exactly once, when it terminates.
func (v *ViteServer) Exited() <-chan error { return v.exited }

// Stop terminates the dev server if it is still running, preferring SIGTERM.
func (v *ViteServer) Stop() {
	if v.cmd.Process == nil {
		return
	}
	if err := v.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		v.cmd.Process.Kill()
	}
}

// waitReady blocks until url serves a non-5xx response, the process exits, ctx
// is cancelled, or timeout elapses. Watching the process concurrently means a
// dev server that dies during startup is reported immediately rather than after
// the full timeout.
//
// An HTTP request rather than a bare TCP dial is deliberate: Vite binds the
// port before it has finished evaluating the config in some failure modes, so a
// successful connection does not prove the server will actually serve the
// preview.
func (v *ViteServer) waitReady(ctx context.Context, url string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := &http.Client{Timeout: vitePollInterval * 4}

	ticker := time.NewTicker(vitePollInterval)
	defer ticker.Stop()

	for {
		if serving(ctx, client, url) {
			return nil
		}

		select {
		case waitErr := <-v.exited:
			// The process died rather than failing to come up in time: a
			// broken dev script or an unparseable vite.config.ts. Retrying
			// cannot help, unlike a timeout, which may just be a slow machine.
			return terminal("vite dev server exited during startup: %v", waitErr)
		case <-ctx.Done():
			return fmt.Errorf("vite dev server did not serve %s within %s: %w", url, timeout, ctx.Err())
		case <-ticker.C:
		}
	}
}

// scaffoldIfNeeded runs npm create vite when the workspace has no package.json.
//
// Detection keys on package.json specifically, not on the directory being
// non-empty: an S3 tarball can restore a workspace that holds a lockfile,
// node_modules or stray files but no manifest, and scaffolding is exactly what
// such a workspace needs. npm create vite refuses to run in a non-empty
// directory though, so that case is terminal rather than retried forever.
func scaffoldIfNeeded(ctx context.Context, workspaceDir string) error {
	_, err := os.Stat(filepath.Join(workspaceDir, "package.json"))
	if err == nil {
		slog.Info("Workspace already has package.json, skipping scaffolding.")
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to inspect workspace for package.json: %w", err)
	}

	entries, err := os.ReadDir(workspaceDir)
	if err != nil {
		return fmt.Errorf("failed to read workspace directory: %w", err)
	}
	if len(entries) > 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return terminal("workspace has no package.json but is not empty (%s), so it can neither be scaffolded nor started; it must be repaired or reset", strings.Join(names, ", "))
	}

	slog.Info("Running npm create vite...")
	if err := npmCmd(ctx, workspaceDir, "create", "vite@latest", ".", "--", "--template", "react-ts").Run(); err != nil {
		return fmt.Errorf("failed to run npm create vite: %w", err)
	}
	return nil
}

// serving reports whether url answers with a non-5xx status.
func serving(ctx context.Context, client *http.Client, url string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode < 500
}

var (
	serverBlockRe  = regexp.MustCompile(`(server:\s*\{)`)
	defineConfigRe = regexp.MustCompile(`(defineConfig\(\{)`)
)

// serverBlock is inserted into vite.config.ts when no server block exists.
// Indentation matches the Vite template's 2-space style.
const serverBlock = `  server: {
    allowedHosts: true,
  },`

// patchViteConfig modifies the generated vite.config.ts to accept traffic
// from nip.io subdomains when routed through the Sandbox Router.
func patchViteConfig(workspaceDir string) error {
	configPath := filepath.Join(workspaceDir, "vite.config.ts")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("failed to read vite.config.ts: %w", err)
	}

	content := string(data)

	// If allowedHosts is already configured, skip patching (idempotent).
	if strings.Contains(content, "allowedHosts") {
		return nil
	}

	switch {
	case serverBlockRe.MatchString(content):
		// A server block already exists — add the allowedHosts key to it.
		content = serverBlockRe.ReplaceAllString(content, "${1}\n    allowedHosts: true,")
	case defineConfigRe.MatchString(content):
		// No server block — insert a whole one at the top of defineConfig({...}).
		content = defineConfigRe.ReplaceAllString(content, "${1}\n"+serverBlock)
	default:
		return fmt.Errorf("could not locate a defineConfig or server block to patch")
	}

	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write patched vite.config.ts: %w", err)
	}

	slog.Info("Patched vite.config.ts with allowedHosts for nip.io routing")
	return nil
}
