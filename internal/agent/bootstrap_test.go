package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	amis3 "github.com/mmjsmohit/amiable/internal/s3"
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

func TestEmptyWorkspaceRemovesVisibleAndHiddenEntries(t *testing.T) {
	workspaceDir := t.TempDir()

	fixtures := map[string]string{
		"package-lock.json": "{}",
		".vite/deps/cache":  "stale",
		"src/App.tsx":       "export default function App() {}",
		".env.local":        "SECRET=stale",
	}
	for name, content := range fixtures {
		path := filepath.Join(workspaceDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatalf("create fixture directory %q: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatalf("write fixture %q: %v", name, err)
		}
	}

	if err := emptyWorkspace(workspaceDir); err != nil {
		t.Fatalf("emptyWorkspace: %v", err)
	}

	entries, err := os.ReadDir(workspaceDir)
	if err != nil {
		t.Fatalf("read emptied workspace: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("workspace still contains %v", entries)
	}
}

func TestEmptyWorkspaceLeavesTheMountDirectoryInPlace(t *testing.T) {
	workspaceDir := t.TempDir()
	if err := emptyWorkspace(workspaceDir); err != nil {
		t.Fatalf("emptyWorkspace: %v", err)
	}

	info, err := os.Stat(workspaceDir)
	if err != nil {
		t.Fatalf("workspace directory was removed: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("workspace path is no longer a directory: %v", info.Mode())
	}
}

func TestScaffoldFreshWorkspaceRejectsCreateViteCancellation(t *testing.T) {
	workspaceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspaceDir, ".vite"), []byte("stale"), 0644); err != nil {
		t.Fatalf("write stale fixture: %v", err)
	}

	installFakeNPM(t, `#!/bin/sh
exit 0
`)

	err := scaffoldFreshWorkspace(context.Background(), workspaceDir)
	if err == nil || !strings.Contains(err.Error(), "without package.json") {
		t.Fatalf("expected successful-but-cancelled create-vite to be rejected, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspaceDir, ".vite")); !os.IsNotExist(err) {
		t.Fatalf("stale dotfile survived scaffold preparation: %v", err)
	}
}

func TestScaffoldFreshWorkspaceClearsStaleFilesBeforeNPM(t *testing.T) {
	workspaceDir := t.TempDir()
	for _, name := range []string{".vite", "package-lock.json"} {
		if err := os.WriteFile(filepath.Join(workspaceDir, name), []byte("stale"), 0644); err != nil {
			t.Fatalf("write stale fixture %q: %v", name, err)
		}
	}

	installFakeNPM(t, `#!/bin/sh
if [ "$(find . -mindepth 1 -maxdepth 1 | wc -l)" -ne 0 ]; then
  echo "workspace was not empty" >&2
  exit 23
fi
printf '{}\n' > package.json
`)

	if err := scaffoldFreshWorkspace(context.Background(), workspaceDir); err != nil {
		t.Fatalf("scaffoldFreshWorkspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspaceDir, "package.json")); err != nil {
		t.Fatalf("fake scaffold did not create package.json: %v", err)
	}
}

func TestBootstrapDoesNotClearWorkspaceWhenS3LookupFails(t *testing.T) {
	workspaceDir := t.TempDir()
	stalePath := filepath.Join(workspaceDir, ".vite", "deps", "cache")
	if err := os.MkdirAll(filepath.Dir(stalePath), 0755); err != nil {
		t.Fatalf("create stale fixture directory: %v", err)
	}
	if err := os.WriteFile(stalePath, []byte("must survive"), 0644); err != nil {
		t.Fatalf("write stale fixture: %v", err)
	}

	npmCalled := filepath.Join(t.TempDir(), "npm-called")
	installFakeNPM(t, "#!/bin/sh\ntouch "+npmCalled+"\nexit 0\n")

	failingS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporary S3 failure", http.StatusServiceUnavailable)
	}))
	defer failingS3.Close()

	s3Client, err := amis3.NewClient(context.Background(), amis3.Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  failingS3.URL,
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("create S3 client: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := Bootstrap(ctx, "existing-project", workspaceDir, s3Client); err == nil || !strings.Contains(err.Error(), "failed to check S3 workspace existence") {
		t.Fatalf("expected S3 lookup failure, got %v", err)
	}
	if got, err := os.ReadFile(stalePath); err != nil || string(got) != "must survive" {
		t.Fatalf("workspace was modified after uncertain S3 lookup: content=%q err=%v", got, err)
	}
	if _, err := os.Stat(npmCalled); !os.IsNotExist(err) {
		t.Fatalf("npm ran after uncertain S3 lookup: %v", err)
	}
}

func installFakeNPM(t *testing.T, script string) {
	t.Helper()
	binDir := t.TempDir()
	npmPath := filepath.Join(binDir, "npm")
	if err := os.WriteFile(npmPath, []byte(script), 0755); err != nil {
		t.Fatalf("write fake npm: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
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

// TestWaitForViteReturnsOnceThePortAccepts asserts bootstrap does not report
// success until something is actually listening on the preview port.
//
// This is the fix for a deterministic 502: cmdVite.Start() only proves npm was
// spawned, and the Sandbox Router proxies preview traffic straight to port 3000
// without consulting any of the guards on the agent API, so publishing readiness
// before Vite has bound its port hands the first preview request a 502 that the
// browser never retries.
func TestWaitForViteReturnsOnceThePortAccepts(t *testing.T) {
	// Bind first, then hand the port over: this is the "already listening" case.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to open a test listener: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("failed to split listener address: %v", err)
	}

	if err := waitForVite(context.Background(), port, 5*time.Second); err != nil {
		t.Fatalf("waitForVite on a listening port: %v", err)
	}
}

// TestWaitForViteWaitsForALateListener asserts the probe keeps retrying, since
// Vite binds its port some time after the process starts.
func TestWaitForViteWaitsForALateListener(t *testing.T) {
	// Grab a free port, release it, then rebind after a delay.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to open a probe listener: %v", err)
	}
	addr := probe.Addr().String()
	probe.Close()

	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("failed to split listener address: %v", err)
	}

	var ln net.Listener
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(300 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		ln = l
	}()
	t.Cleanup(func() {
		<-done
		if ln != nil {
			ln.Close()
		}
	})

	start := time.Now()
	if err := waitForVite(context.Background(), port, 10*time.Second); err != nil {
		t.Fatalf("waitForVite should wait for a late listener: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Errorf("waitForVite returned after %s; it cannot have observed the listener", elapsed)
	}
}

// TestWaitForViteTimesOutWhenNothingListens asserts a Vite that never binds is
// reported as a bootstrap failure rather than being silently treated as ready.
func TestWaitForViteTimesOutWhenNothingListens(t *testing.T) {
	// Take a port and immediately release it, so nothing is listening there.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to open a probe listener: %v", err)
	}
	_, port, err := net.SplitHostPort(probe.Addr().String())
	probe.Close()
	if err != nil {
		t.Fatalf("failed to split listener address: %v", err)
	}

	start := time.Now()
	err = waitForVite(context.Background(), port, 300*time.Millisecond)
	if err == nil {
		t.Fatal("waitForVite should fail when nothing ever listens")
	}
	if !strings.Contains(err.Error(), port) {
		t.Errorf("error should name the port it waited on, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("waitForVite took %s; it should honour its timeout", elapsed)
	}
}

// TestWaitForViteHonoursContextCancellation asserts shutdown does not have to
// wait out the full readiness budget.
func TestWaitForViteHonoursContextCancellation(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to open a probe listener: %v", err)
	}
	_, port, err := net.SplitHostPort(probe.Addr().String())
	probe.Close()
	if err != nil {
		t.Fatalf("failed to split listener address: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	if err := waitForVite(ctx, port, time.Minute); err == nil {
		t.Fatal("waitForVite should fail when its context is cancelled")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("waitForVite ignored cancellation for %s", elapsed)
	}
}

// TestKillViteTerminatesTheProcess asserts a Vite that was started but never
// became usable is reaped, so a failed bootstrap does not leave an orphan holding
// port 3000 and blocking the retry.
func TestKillViteTerminatesTheProcess(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start a test process: %v", err)
	}
	pid := cmd.Process.Pid

	killVite(cmd)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		// Signal 0 probes liveness; once reaped, the pid is gone.
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d was still alive after killVite", pid)
}

// TestKillViteToleratesNoProcess asserts the cleanup path is safe to call when
// Vite was never started, which is the case for most bootstrap failures.
func TestKillViteToleratesNoProcess(t *testing.T) {
	killVite(nil)
	killVite(&exec.Cmd{})
}
