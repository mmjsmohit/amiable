package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/mmjsmohit/amiable/internal/s3"
)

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
// port 3000 in the background, returning its Cmd reference.
func Bootstrap(ctx context.Context, projectID string, workspaceDir string, s3Client *s3.Client) (*exec.Cmd, error) {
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
			// A lookup error is not proof that the project has no remote workspace.
			// Falling through to a fresh scaffold can erase the PVC and eventually
			// sync a blank template over a valid S3 workspace. Fail closed and let
			// the caller's bounded bootstrap retry handle transient S3 failures.
			return nil, fmt.Errorf("failed to check S3 workspace existence: %w", err)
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
		// Check if the workspace is already scaffolded (e.g. non-empty and has package.json)
		if _, err := os.Stat(filepath.Join(workspaceDir, "package.json")); os.IsNotExist(err) {
			if err := scaffoldFreshWorkspace(ctx, workspaceDir); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, fmt.Errorf("failed to inspect workspace package.json: %w", err)
		} else {
			slog.Info("Workspace already has package.json, skipping scaffolding.")
		}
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

	// 5. Start Vite dev server in the background
	slog.Info("Starting Vite dev server...")
	cmdVite := exec.Command("npm", "run", "dev", "--", "--host", "0.0.0.0", "--port", "3000")
	cmdVite.Dir = workspaceDir
	cmdVite.Stdout = os.Stdout
	cmdVite.Stderr = os.Stderr

	if err := cmdVite.Start(); err != nil {
		return nil, fmt.Errorf("failed to start Vite dev server: %w", err)
	}

	// 6. Wait until Vite actually accepts connections on port 3000.
	//
	// Start() only proves the npm process was spawned; Vite needs a while longer
	// to bind the port. Returning before that publishes the workspace as ready
	// while preview traffic (which the Sandbox Router proxies straight to port
	// 3000, bypassing every guard on the agent API on port 5000) still gets a
	// 502. Waiting here is what makes the port-5000 readiness signal actually
	// mean "the preview works".
	if err := waitForVite(ctx, vitePort, viteReadyTimeout); err != nil {
		killVite(cmdVite)
		return nil, err
	}

	slog.Info("Vite dev server is accepting connections on port 3000")
	return cmdVite, nil
}

func scaffoldFreshWorkspace(ctx context.Context, workspaceDir string) error {
	// Warm-pool PVCs outlive individual sandbox pods. A failed or previous
	// bootstrap can therefore leave dotfiles such as .vite behind. create-vite
	// prompts before scaffolding into a non-empty directory and, because this
	// process has no interactive stdin, treats EOF as "cancel" while still
	// exiting successfully. Start from a genuinely empty directory instead.
	if err := emptyWorkspace(workspaceDir); err != nil {
		return fmt.Errorf("failed to clear stale workspace before scaffolding: %w", err)
	}

	slog.Info("Running npm create vite...")
	if err := npmCmd(ctx, workspaceDir, "create", "vite@latest", ".", "--", "--template", "react-ts").Run(); err != nil {
		return fmt.Errorf("failed to run npm create vite: %w", err)
	}

	// create-vite exits 0 when its non-empty-directory prompt is cancelled, so
	// the process status alone is not proof that scaffolding succeeded.
	if _, err := os.Stat(filepath.Join(workspaceDir, "package.json")); err != nil {
		return fmt.Errorf("npm create vite completed without package.json: %w", err)
	}
	return nil
}

// emptyWorkspace removes every entry from workspaceDir, including dotfiles.
// filepath.Glob("*") and shell-style `rm -rf *` both miss dotfiles, which is
// precisely how stale Vite state survived on warm-pool PVCs.
func emptyWorkspace(workspaceDir string) error {
	entries, err := os.ReadDir(workspaceDir)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(workspaceDir, entry.Name())); err != nil {
			return fmt.Errorf("remove %q: %w", entry.Name(), err)
		}
	}

	return nil
}

const (
	// vitePort is the port the Vite dev server binds, and the port the Sandbox
	// Router proxies preview traffic to.
	vitePort = "3000"

	// viteReadyTimeout bounds how long bootstrap waits for Vite to bind its
	// port. Vite serves a dev bundle lazily, so binding is quick once npm has
	// resolved the config; this is generous enough for a cold, loaded node.
	viteReadyTimeout = 90 * time.Second

	// viteProbeInterval is how often the port is probed while waiting.
	viteProbeInterval = 250 * time.Millisecond

	// viteDialTimeout bounds a single connection attempt.
	viteDialTimeout = 2 * time.Second
)

// waitForVite blocks until a TCP connection to port succeeds, the context is
// done, or viteReadyTimeout elapses.
//
// A TCP dial (rather than an HTTP GET) is deliberate: Vite's dev server rejects
// unexpected Host headers, so a probe could get a 403 from a server that is in
// fact up and correctly serving the router's hostnames. Accepting a connection
// is the property the router needs.
// timeout is a parameter rather than a bare use of viteReadyTimeout so tests can
// exercise both outcomes without waiting out the production budget.
func waitForVite(ctx context.Context, port string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := net.JoinHostPort("127.0.0.1", port)
	dialer := &net.Dialer{Timeout: viteDialTimeout}

	for {
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			conn.Close()
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("vite dev server did not start listening on port %s within %s: %w",
				port, timeout, ctx.Err())
		case <-time.After(viteProbeInterval):
		}
	}
}

// killVite terminates a Vite process that was started but never became usable,
// so a failed bootstrap does not leave an orphan holding port 3000 and blocking
// the retry.
func killVite(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = cmd.Process.Kill()
	}
	// Reap it so it does not linger as a zombie.
	go func() { _ = cmd.Wait() }()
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
