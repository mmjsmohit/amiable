package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/mmjsmohit/amiable/internal/s3"
)

// Bootstrap initializes the workspace by downloading the S3 tarball if it exists.
// Otherwise, it scaffolds a fresh Vite React+TS app and installs dependencies.
// It starts the Vite dev server on port 3000 in the background and returns its Cmd reference.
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

			// Run npm install
			slog.Info("Running npm install...")
			cmdInstall := exec.CommandContext(ctx, "npm", "install")
			cmdInstall.Dir = workspaceDir
			cmdInstall.Stdout = os.Stdout
			cmdInstall.Stderr = os.Stderr
			if err := cmdInstall.Run(); err != nil {
				return nil, fmt.Errorf("failed to run npm install: %w", err)
			}
		} else {
			slog.Info("Workspace already has package.json, skipping scaffolding.")
		}
	}

	// Start Vite dev server in the background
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
