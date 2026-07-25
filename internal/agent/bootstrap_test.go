package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeViteConfig writes the given content to vite.config.ts in a fresh temp
// workspace directory and returns the workspace dir and config path.
func writeViteConfig(t *testing.T, content string) (workspaceDir, configPath string) {
	t.Helper()
	workspaceDir = t.TempDir()
	configPath = filepath.Join(workspaceDir, "vite.config.ts")
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write vite.config.ts fixture: %v", err)
	}
	return workspaceDir, configPath
}

func TestPatchViteConfigExistingServer(t *testing.T) {
	original := `import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
  },
})
`
	workspaceDir, configPath := writeViteConfig(t, original)

	if err := patchViteConfig(workspaceDir); err != nil {
		t.Fatalf("patchViteConfig returned error: %v", err)
	}

	patched, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("failed to read patched config: %v", err)
	}
	content := string(patched)

	if !strings.Contains(content, "allowedHosts: true") {
		t.Fatalf("expected allowedHosts to be inserted, got:\n%s", content)
	}
	if !strings.Contains(content, "port: 5173") {
		t.Fatalf("expected existing server block contents to be preserved, got:\n%s", content)
	}
	// allowedHosts should be injected inside the existing server block, not
	// as a brand new second server block.
	if strings.Count(content, "server:") != 1 {
		t.Fatalf("expected exactly one server block, got:\n%s", content)
	}
}

func TestPatchViteConfigNoServer(t *testing.T) {
	original := `import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

export default defineConfig({
  plugins: [react()],
})
`
	workspaceDir, configPath := writeViteConfig(t, original)

	if err := patchViteConfig(workspaceDir); err != nil {
		t.Fatalf("patchViteConfig returned error: %v", err)
	}

	patched, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("failed to read patched config: %v", err)
	}
	content := string(patched)

	if !strings.Contains(content, "allowedHosts: true") {
		t.Fatalf("expected allowedHosts to be inserted, got:\n%s", content)
	}
	if !strings.Contains(content, "server: {") {
		t.Fatalf("expected a new server block to be inserted, got:\n%s", content)
	}
	if !strings.Contains(content, "plugins: [react()]") {
		t.Fatalf("expected existing plugins entry to be preserved, got:\n%s", content)
	}
}

func TestPatchViteConfigAlreadyPatched(t *testing.T) {
	original := `import { defineConfig } from 'vite'

export default defineConfig({
  server: {
    allowedHosts: true,
  },
})
`
	workspaceDir, configPath := writeViteConfig(t, original)

	if err := patchViteConfig(workspaceDir); err != nil {
		t.Fatalf("patchViteConfig returned error: %v", err)
	}

	patched, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("failed to read patched config: %v", err)
	}
	content := string(patched)

	if content != original {
		t.Fatalf("expected no-op when allowedHosts already present, got:\n%s", content)
	}
	if strings.Count(content, "allowedHosts") != 1 {
		t.Fatalf("expected allowedHosts to appear exactly once, got:\n%s", content)
	}
}

func TestPatchViteConfigMissingFile(t *testing.T) {
	workspaceDir := t.TempDir() // no vite.config.ts written

	if err := patchViteConfig(workspaceDir); err == nil {
		t.Fatal("expected an error when vite.config.ts does not exist, got nil")
	}
}
