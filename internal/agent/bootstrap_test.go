package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// startFakeVite runs a shell command as a stand-in for the Vite dev server so
// the readiness gate can be tested without npm or a real Vite install.
func startFakeVite(t *testing.T, script string) *ViteServer {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start fake vite: %v", err)
	}
	v := newViteServer(cmd)
	t.Cleanup(v.Stop)
	return v
}

// freeAddr reserves and releases a loopback port, returning its address.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve a port: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func urlFor(addr string) string { return "http://" + addr + "/" }

func TestViteWaitReadySucceedsOnceServerServes(t *testing.T) {
	addr := freeAddr(t)
	v := startFakeVite(t, "sleep 30")

	// Start serving only after a short delay, so waitReady must actually poll
	// rather than succeeding on its first probe.
	ready := make(chan *http.Server, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			close(ready)
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})}
		ready <- srv
		srv.Serve(ln)
	}()
	t.Cleanup(func() {
		if srv := <-ready; srv != nil {
			srv.Close()
		}
	})

	if err := v.waitReady(context.Background(), urlFor(addr), 10*time.Second); err != nil {
		t.Fatalf("waitReady returned an error for a server that did serve: %v", err)
	}
}

// TestViteWaitReadyIgnoresBoundButBrokenServer covers the gap a bare TCP dial
// leaves: Vite binds the port before its config is fully evaluated in some
// failure modes, so an accepting socket that only ever 500s must not be
// mistaken for a serviceable preview.
func TestViteWaitReadyIgnoresBoundButBrokenServer(t *testing.T) {
	addr := freeAddr(t)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	v := startFakeVite(t, "sleep 30")
	if err := v.waitReady(context.Background(), urlFor(addr), 500*time.Millisecond); err == nil {
		t.Fatal("waitReady succeeded even though the server only returned 500s")
	}
}

// TestViteWaitReadyDetectsEarlyExit is the regression test for readiness being
// set from cmd.Start alone: a dev server that dies right after spawning (bad
// vite.config.ts, broken dev script, port conflict) used to leave /readyz
// reporting 200 while previews returned 502.
func TestViteWaitReadyDetectsEarlyExit(t *testing.T) {
	addr := freeAddr(t)
	v := startFakeVite(t, "exit 1")

	err := v.waitReady(context.Background(), urlFor(addr), 10*time.Second)
	if err == nil {
		t.Fatal("waitReady succeeded even though the dev server exited without serving")
	}
	if !strings.Contains(err.Error(), "exited during startup") {
		t.Errorf("error = %v, want it to report the process exit", err)
	}
	// A dev server that dies on startup fails identically on every retry, so
	// it must be reported as terminal rather than burning the retry budget.
	var termErr *TerminalError
	if !errors.As(err, &termErr) {
		t.Errorf("error = %v, want a *TerminalError", err)
	}
}

func TestViteWaitReadyTimesOut(t *testing.T) {
	addr := freeAddr(t)
	// Runs forever but never binds the port.
	v := startFakeVite(t, "sleep 30")

	err := v.waitReady(context.Background(), urlFor(addr), 300*time.Millisecond)
	if err == nil {
		t.Fatal("waitReady succeeded even though nothing ever served")
	}
	if !strings.Contains(err.Error(), "did not serve") {
		t.Errorf("error = %v, want a timeout error", err)
	}
	// A timeout may just be a slow machine, so it stays retryable.
	var termErr *TerminalError
	if errors.As(err, &termErr) {
		t.Error("a startup timeout was marked terminal; it should remain retryable")
	}
}

func TestViteWaitReadyHonoursContextCancellation(t *testing.T) {
	addr := freeAddr(t)
	v := startFakeVite(t, "sleep 30")

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	if err := v.waitReady(ctx, urlFor(addr), time.Minute); err == nil {
		t.Fatal("waitReady succeeded despite context cancellation")
	}
}

// TestViteExitedReportsLaterCrash covers post-startup monitoring: once the
// server is up, a later crash must still be observable so the sandbox can drop
// out of readiness instead of reporting 200 forever.
func TestViteExitedReportsLaterCrash(t *testing.T) {
	v := startFakeVite(t, "exit 3")

	select {
	case err := <-v.Exited():
		if err == nil {
			t.Fatal("Exited reported a nil error for a process that exited non-zero")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Exited never reported the process exit")
	}
}

func TestViteStopIsSafeOnNilServer(t *testing.T) {
	var v *ViteServer
	v.Stop() // must not panic
}

// TestScaffoldIfNeededSkipsWhenManifestPresent confirms a workspace that
// already holds a manifest is left untouched (no npm invocation).
func TestScaffoldIfNeededSkipsWhenManifestPresent(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"app"}`), 0644); err != nil {
		t.Fatalf("failed to write package.json: %v", err)
	}

	if err := scaffoldIfNeeded(context.Background(), dir); err != nil {
		t.Fatalf("scaffoldIfNeeded returned an error for a scaffolded workspace: %v", err)
	}
}

// TestScaffoldIfNeededRejectsWorkspaceWithoutManifest is the regression test
// for a known bootstrap bug: an S3-rehydrated workspace holding only
// package-lock.json was treated as "already scaffolded", so bootstrap reported
// success and `npm run dev` then failed with ENOENT. Such a workspace can
// neither be scaffolded (npm create vite refuses a non-empty directory) nor
// started, so it must fail fast and terminally rather than be retried.
func TestScaffoldIfNeededRejectsWorkspaceWithoutManifest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}"), 0644); err != nil {
		t.Fatalf("failed to write package-lock.json: %v", err)
	}

	err := scaffoldIfNeeded(context.Background(), dir)
	if err == nil {
		t.Fatal("scaffoldIfNeeded accepted a workspace with a lockfile but no package.json")
	}
	var termErr *TerminalError
	if !errors.As(err, &termErr) {
		t.Errorf("error = %v, want a *TerminalError so the retry budget is not wasted", err)
	}
	if !strings.Contains(err.Error(), "package-lock.json") {
		t.Errorf("error = %v, want it to name the unexpected workspace contents", err)
	}
}
