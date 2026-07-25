package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mmjsmohit/amiable/internal/s3"
)

// Bootstrap initializes the workspace by downloading the S3 tarball if it exists.
// Otherwise, it scaffolds a fresh Vite React+TS app. It always runs npm install
// and patches the Vite config for hostname support (nip.io routing), then starts
// the Vite dev server on port 3000 in the background and returns its Cmd reference.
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
			slog.Error("failed to check S3 workspace existence, defaulting to fresh scaffold", "error", err)
		}
	}

	if exists && s3Client != nil {
		// Download and extract S3 tarball
		slog.Info("Found existing workspace in S3, rehydrating...", "projectId", projectID)
		if err := s3Client.DownloadWorkspace(ctx, projectID, workspaceDir); err != nil {
			return nil, fmt.Errorf("failed to download workspace from S3: %w", err)
		}
	} else {
		slog.Info("No existing workspace found in S3, bootstrapping fresh React+TypeScript project", "projectId", projectID)
		// Check if the workspace is already scaffolded (e.g. non-empty and has package.json)
		if _, err := os.Stat(filepath.Join(workspaceDir, "package.json")); os.IsNotExist(err) {
			// Run npm create vite@latest
			slog.Info("Running npm create vite...")
			cmd := exec.CommandContext(ctx, "npm", "create", "vite@latest", ".", "--", "--template", "react-ts")
			cmd.Dir = workspaceDir
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				return nil, fmt.Errorf("failed to run npm create vite: %w", err)
			}
		} else {
			slog.Info("Workspace already has package.json, skipping scaffolding.")
		}
	}

	// 3. Restore node_modules from S3 cache if the package-lock.json hash
	// matches a previously uploaded tarball. If not, run npm install and
	// cache the result for the next bootstrap.
	lockHash := ""
	restored := false
	if s3Client != nil {
		if h, err := s3.PackageLockHash(workspaceDir); err == nil {
			lockHash = h
			var restoreErr error
			restored, restoreErr = s3Client.RestoreNodeModules(ctx, projectID, workspaceDir, lockHash)
			if restoreErr != nil {
				slog.Warn("failed to restore node_modules from cache, falling back to npm install", "error", restoreErr)
			}
		}
	}

	if restored {
		slog.Info("Restored node_modules from S3 cache, skipping npm install", "projectId", projectID)
	} else {
		slog.Info("Running npm install...")
		cmdInstall := exec.CommandContext(ctx, "npm", "install")
		cmdInstall.Dir = workspaceDir
		cmdInstall.Stdout = os.Stdout
		cmdInstall.Stderr = os.Stderr
		if err := cmdInstall.Run(); err != nil {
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

	slog.Info("Vite dev server started on port 3000")
	return cmdVite, nil
}

// patchViteConfig modifies the generated vite.config.ts to accept traffic
// from nip.io subdomains when routed through the Sandbox Router.
func patchViteConfig(workspaceDir string) error {
	configPath := filepath.Join(workspaceDir, "vite.config.ts")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("failed to read vite.config.ts: %w", err)
	}

	content := string(data)

	// If allowedHosts is already configured, skip patching.
	if strings.Contains(content, "allowedHosts") {
		return nil
	}

	// Insert allowedHosts into the server config. Handle both existing
	// server blocks and define blocks without a server block.
	const allowedHostsSnippet = `    server: {
      allowedHosts: true,
    },
`

	if strings.Contains(content, "server:") {
		// There's already a server block — insert allowedHosts into it.
		// Insert after "server: {" (handling whitespace variance).
		re := regexp.MustCompile(`(server:\s*\{)`)
		content = re.ReplaceAllString(content, `${1}
      allowedHosts: true,`)
	} else if idx := strings.Index(content, "plugins:"); idx != -1 {
		// No server block — insert one before plugins.
		content = content[:idx] + allowedHostsSnippet + content[idx:]
	} else {
		// No plugins either — prepend to defineConfig object.
		re := regexp.MustCompile(`(defineConfig\(\{)`)
		content = re.ReplaceAllString(content, `${1}
    server: {
      allowedHosts: true,
    },`)
	}

	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write patched vite.config.ts: %w", err)
	}

	slog.Info("Patched vite.config.ts with allowedHosts for nip.io routing")
	return nil
}
