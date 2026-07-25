package s3

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// ---------- Pure unit tests (no network) ----------

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("failed to create dir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

func TestTarGzRoundTrip(t *testing.T) {
	srcDir := t.TempDir()
	writeFile(t, filepath.Join(srcDir, "a.txt"), "hello a")
	writeFile(t, filepath.Join(srcDir, "sub", "b.txt"), "hello b")
	writeFile(t, filepath.Join(srcDir, "sub", "nested", "c.txt"), "hello c")

	var buf bytes.Buffer
	if err := TarGz(context.Background(), srcDir, &buf); err != nil {
		t.Fatalf("TarGz returned error: %v", err)
	}

	destDir := t.TempDir()
	if err := UntarGz(context.Background(), destDir, &buf); err != nil {
		t.Fatalf("UntarGz returned error: %v", err)
	}

	checkFile := func(rel, want string) {
		data, err := os.ReadFile(filepath.Join(destDir, rel))
		if err != nil {
			t.Fatalf("expected extracted file %s: %v", rel, err)
		}
		if string(data) != want {
			t.Errorf("content of %s = %q, want %q", rel, string(data), want)
		}
	}
	checkFile("a.txt", "hello a")
	checkFile("sub/b.txt", "hello b")
	checkFile("sub/nested/c.txt", "hello c")
}

func TestTarGzExcludesNodeModulesAndGit(t *testing.T) {
	srcDir := t.TempDir()
	writeFile(t, filepath.Join(srcDir, "keep.txt"), "keep me")
	writeFile(t, filepath.Join(srcDir, "node_modules", "some-pkg", "index.js"), "module.exports = {}")
	writeFile(t, filepath.Join(srcDir, ".git", "HEAD"), "ref: refs/heads/main")

	var buf bytes.Buffer
	if err := TarGz(context.Background(), srcDir, &buf); err != nil {
		t.Fatalf("TarGz returned error: %v", err)
	}

	destDir := t.TempDir()
	if err := UntarGz(context.Background(), destDir, &buf); err != nil {
		t.Fatalf("UntarGz returned error: %v", err)
	}

	if _, err := os.Stat(filepath.Join(destDir, "keep.txt")); err != nil {
		t.Errorf("expected keep.txt to be present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "node_modules")); !os.IsNotExist(err) {
		t.Errorf("expected node_modules to be excluded, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, ".git")); !os.IsNotExist(err) {
		t.Errorf("expected .git to be excluded, stat err = %v", err)
	}
}

// buildMaliciousTarGz constructs a gzip'd tar archive by hand containing
// zip-slip-style entries so we can verify UntarGz rejects them regardless of
// what TarGz itself would ever produce.
func buildMaliciousTarGz(t *testing.T, entries map[string]string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	for name, content := range entries {
		hdr := &tar.Header{
			Name: name,
			Mode: 0644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("failed to write tar header for %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("failed to write tar content for %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("failed to close tar writer: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("failed to close gzip writer: %v", err)
	}
	return &buf
}

func TestUntarGzZipSlip(t *testing.T) {
	safeContent := "totally safe"
	buf := buildMaliciousTarGz(t, map[string]string{
		"../evil.txt":        "escaped via relative path",
		"/absolute/evil.txt": "escaped via absolute path",
		"safe.txt":           safeContent,
	})

	destDir := t.TempDir()
	if err := UntarGz(context.Background(), destDir, buf); err != nil {
		t.Fatalf("UntarGz returned error: %v", err)
	}

	// The safe file should be extracted normally.
	data, err := os.ReadFile(filepath.Join(destDir, "safe.txt"))
	if err != nil {
		t.Fatalf("expected safe.txt to be extracted: %v", err)
	}
	if string(data) != safeContent {
		t.Errorf("safe.txt content = %q, want %q", string(data), safeContent)
	}

	// Neither malicious entry should have escaped destDir.
	parentDir := filepath.Dir(destDir)
	if _, err := os.Stat(filepath.Join(parentDir, "evil.txt")); !os.IsNotExist(err) {
		t.Errorf("zip-slip via relative path was not prevented, stat err = %v", err)
	}
	if _, err := os.Stat("/absolute/evil.txt"); !os.IsNotExist(err) {
		t.Errorf("zip-slip via absolute path was not prevented, stat err = %v", err)
		_ = os.Remove("/absolute/evil.txt")
	}
}

func TestPackageLockHash(t *testing.T) {
	dir := t.TempDir()
	content := `{"name":"test","lockfileVersion":3}`
	writeFile(t, filepath.Join(dir, "package-lock.json"), content)

	got, err := PackageLockHash(dir)
	if err != nil {
		t.Fatalf("PackageLockHash returned error: %v", err)
	}

	want := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	if got != want {
		t.Errorf("PackageLockHash = %q, want %q", got, want)
	}
}

func TestPackageLockHashMissingFile(t *testing.T) {
	dir := t.TempDir() // no package-lock.json written

	_, err := PackageLockHash(dir)
	if err == nil {
		t.Fatal("expected error for missing package-lock.json, got nil")
	}
}

// ---------- Mocked S3 tests (httptest fake S3 server) ----------

func TestUploadWorkspace(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	srcDir := t.TempDir()
	writeFile(t, filepath.Join(srcDir, "index.html"), "<html></html>")

	if err := client.UploadWorkspace(context.Background(), "proj-123", srcDir); err != nil {
		t.Fatalf("UploadWorkspace returned error: %v", err)
	}

	obj, ok := fake.GetObject("projects/proj-123/workspace.tar.gz")
	if !ok {
		t.Fatal("expected workspace.tar.gz to have been PUT under projects/proj-123/")
	}
	if len(obj) == 0 {
		t.Error("uploaded object body is empty")
	}
}

func TestDownloadWorkspace(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	// Prepare a tarball as if it were previously uploaded.
	srcDir := t.TempDir()
	writeFile(t, filepath.Join(srcDir, "app.js"), "console.log('hi')")
	var buf bytes.Buffer
	if err := TarGz(context.Background(), srcDir, &buf); err != nil {
		t.Fatalf("TarGz returned error: %v", err)
	}
	fake.PutObject("projects/proj-abc/workspace.tar.gz", buf.Bytes())

	destDir := t.TempDir()
	if err := client.DownloadWorkspace(context.Background(), "proj-abc", destDir); err != nil {
		t.Fatalf("DownloadWorkspace returned error: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(destDir, "app.js"))
	if err != nil {
		t.Fatalf("expected app.js to be extracted: %v", err)
	}
	if string(data) != "console.log('hi')" {
		t.Errorf("app.js content = %q, want %q", string(data), "console.log('hi')")
	}
}

func TestDeleteWorkspaceNotFound(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	// Nothing was ever uploaded for this project.
	err = client.DeleteWorkspace(context.Background(), "nonexistent-project")
	if err != nil {
		t.Fatalf("DeleteWorkspace on missing key should return nil, got: %v", err)
	}
}

func TestDeleteWorkspaceCleansUpNodeModules(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	fake.PutObject("projects/proj-nm/workspace.tar.gz", []byte("tarball-bytes"))
	fake.PutObject("projects/proj-nm/node_modules/hash1.tar.gz", []byte("cache-1"))
	fake.PutObject("projects/proj-nm/node_modules/hash2.tar.gz", []byte("cache-2"))
	// An unrelated project's cache must not be touched.
	fake.PutObject("projects/other-proj/node_modules/hash3.tar.gz", []byte("cache-3"))

	if err := client.DeleteWorkspace(context.Background(), "proj-nm"); err != nil {
		t.Fatalf("DeleteWorkspace returned error: %v", err)
	}

	if _, ok := fake.GetObject("projects/proj-nm/workspace.tar.gz"); ok {
		t.Error("expected workspace.tar.gz to be deleted")
	}
	if _, ok := fake.GetObject("projects/proj-nm/node_modules/hash1.tar.gz"); ok {
		t.Error("expected node_modules/hash1.tar.gz to be deleted")
	}
	if _, ok := fake.GetObject("projects/proj-nm/node_modules/hash2.tar.gz"); ok {
		t.Error("expected node_modules/hash2.tar.gz to be deleted")
	}
	if _, ok := fake.GetObject("projects/other-proj/node_modules/hash3.tar.gz"); !ok {
		t.Error("expected unrelated project's node_modules cache to remain untouched")
	}
}

func TestCacheNodeModules(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	workspaceDir := t.TempDir()
	writeFile(t, filepath.Join(workspaceDir, "node_modules", "left-pad", "index.js"), "module.exports = leftPad")
	writeFile(t, filepath.Join(workspaceDir, "node_modules", ".bin", "tsc"), "#!/bin/sh")

	lockHash := "abc123hash"
	if err := client.CacheNodeModules(context.Background(), "proj-cache", workspaceDir, lockHash); err != nil {
		t.Fatalf("CacheNodeModules returned error: %v", err)
	}

	obj, ok := fake.GetObject("projects/proj-cache/node_modules/abc123hash.tar.gz")
	if !ok {
		t.Fatal("expected node_modules cache tarball to be uploaded under the lock-hash key")
	}
	if len(obj) == 0 {
		t.Error("uploaded node_modules cache is empty")
	}

	// Verify the tarball actually contains node_modules content (unlike
	// TarGz, tarGzAll must NOT exclude node_modules).
	destDir := t.TempDir()
	if err := UntarGz(context.Background(), destDir, bytes.NewReader(obj)); err != nil {
		t.Fatalf("failed to extract uploaded cache tarball: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "left-pad", "index.js")); err != nil {
		t.Errorf("expected left-pad/index.js in cache tarball: %v", err)
	}
}

func TestCacheNodeModulesMissingDir(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	workspaceDir := t.TempDir() // no node_modules directory created

	if err := client.CacheNodeModules(context.Background(), "proj-x", workspaceDir, "somehash"); err != nil {
		t.Fatalf("CacheNodeModules with missing node_modules should return nil, got: %v", err)
	}

	if _, ok := fake.GetObject("projects/proj-x/node_modules/somehash.tar.gz"); ok {
		t.Error("expected nothing to be uploaded when node_modules is missing")
	}
}

func TestRestoreNodeModulesCacheHit(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	// Pre-seed a cache tarball.
	cacheSrc := t.TempDir()
	writeFile(t, filepath.Join(cacheSrc, "react", "index.js"), "module.exports = React")
	var buf bytes.Buffer
	if err := tarGzAll(context.Background(), cacheSrc, &buf); err != nil {
		t.Fatalf("tarGzAll returned error: %v", err)
	}
	fake.PutObject("projects/proj-restore/node_modules/hash-xyz.tar.gz", buf.Bytes())

	workspaceDir := t.TempDir()
	restored, err := client.RestoreNodeModules(context.Background(), "proj-restore", workspaceDir, "hash-xyz")
	if err != nil {
		t.Fatalf("RestoreNodeModules returned error: %v", err)
	}
	if !restored {
		t.Fatal("expected restored=true on cache hit")
	}

	data, err := os.ReadFile(filepath.Join(workspaceDir, "node_modules", "react", "index.js"))
	if err != nil {
		t.Fatalf("expected extracted node_modules/react/index.js: %v", err)
	}
	if string(data) != "module.exports = React" {
		t.Errorf("extracted content = %q, want %q", string(data), "module.exports = React")
	}
}

func TestRestoreNodeModulesCacheMiss(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	workspaceDir := t.TempDir()
	restored, err := client.RestoreNodeModules(context.Background(), "proj-miss", workspaceDir, "no-such-hash")
	if err != nil {
		t.Fatalf("RestoreNodeModules on cache miss should return nil error, got: %v", err)
	}
	if restored {
		t.Fatal("expected restored=false on cache miss")
	}
}

func TestRestoreNodeModulesOverwritesExisting(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	// New cache tarball only contains "new-pkg".
	cacheSrc := t.TempDir()
	writeFile(t, filepath.Join(cacheSrc, "new-pkg", "index.js"), "new")
	var buf bytes.Buffer
	if err := tarGzAll(context.Background(), cacheSrc, &buf); err != nil {
		t.Fatalf("tarGzAll returned error: %v", err)
	}
	fake.PutObject("projects/proj-overwrite/node_modules/hash-new.tar.gz", buf.Bytes())

	workspaceDir := t.TempDir()
	// Pre-existing node_modules with stale content that should be wiped.
	writeFile(t, filepath.Join(workspaceDir, "node_modules", "stale-pkg", "index.js"), "stale")

	restored, err := client.RestoreNodeModules(context.Background(), "proj-overwrite", workspaceDir, "hash-new")
	if err != nil {
		t.Fatalf("RestoreNodeModules returned error: %v", err)
	}
	if !restored {
		t.Fatal("expected restored=true")
	}

	if _, err := os.Stat(filepath.Join(workspaceDir, "node_modules", "stale-pkg")); !os.IsNotExist(err) {
		t.Errorf("expected stale-pkg to be removed before extraction, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspaceDir, "node_modules", "new-pkg", "index.js")); err != nil {
		t.Errorf("expected new-pkg to be extracted: %v", err)
	}
}

func TestWorkspaceExistsTrueAndFalse(t *testing.T) {
	fake := newFakeS3Server(t)
	client, err := NewClient(context.Background(), Config{
		Bucket:    "test-bucket",
		Region:    "us-east-1",
		Endpoint:  fake.URL(),
		AccessKey: "test-access-key",
		SecretKey: "test-secret-key",
	})
	if err != nil {
		t.Fatalf("NewClient returned error: %v", err)
	}

	exists, err := client.WorkspaceExists(context.Background(), "proj-none")
	if err != nil {
		t.Fatalf("WorkspaceExists returned error: %v", err)
	}
	if exists {
		t.Error("expected exists=false for a project with no uploaded workspace")
	}

	fake.PutObject("projects/proj-present/workspace.tar.gz", []byte("data"))
	exists, err = client.WorkspaceExists(context.Background(), "proj-present")
	if err != nil {
		t.Fatalf("WorkspaceExists returned error: %v", err)
	}
	if !exists {
		t.Error("expected exists=true for a project with an uploaded workspace")
	}
}

// TestTarGzHonoursContextCancellation covers the cooperative-cancellation
// requirement: compressing a large node_modules tree runs under the bootstrap
// attempt deadline, so a walk that ignored ctx could outlive it and leave the
// sandbox alive but permanently unready.
func TestTarGzHonoursContextCancellation(t *testing.T) {
	srcDir := t.TempDir()
	for i := 0; i < 50; i++ {
		writeFile(t, filepath.Join(srcDir, fmt.Sprintf("file-%d.js", i)), "contents")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var buf bytes.Buffer
	if err := TarGz(ctx, srcDir, &buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("TarGz error = %v, want context.Canceled", err)
	}
}

// TestUntarGzHonoursContextCancellation is the extraction-side counterpart.
func TestUntarGzHonoursContextCancellation(t *testing.T) {
	srcDir := t.TempDir()
	for i := 0; i < 50; i++ {
		writeFile(t, filepath.Join(srcDir, fmt.Sprintf("file-%d.js", i)), "contents")
	}
	var buf bytes.Buffer
	if err := TarGz(context.Background(), srcDir, &buf); err != nil {
		t.Fatalf("TarGz returned error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := UntarGz(ctx, t.TempDir(), &buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("UntarGz error = %v, want context.Canceled", err)
	}
}
