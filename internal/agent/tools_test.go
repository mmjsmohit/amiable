package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gorillaws "github.com/gorilla/websocket"
	"github.com/mmjsmohit/amiable/internal/ws"
)

// wsTestHarness starts a real ws.Server, connects one client via an
// httptest server, and provides a helper to read the next broadcast message
// received by that client (with a timeout).
type wsTestHarness struct {
	server *ws.Server
	conn   *gorillaws.Conn
	cancel context.CancelFunc
}

func newWSTestHarness(t *testing.T) *wsTestHarness {
	t.Helper()
	s := ws.NewServer()
	ctx, cancel := context.WithCancel(context.Background())
	go s.Start(ctx)

	httpSrv := httptest.NewServer(http.HandlerFunc(s.HandleConnection))
	t.Cleanup(httpSrv.Close)

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http")
	conn, _, err := gorillaws.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		cancel()
		t.Fatalf("failed to dial test websocket server: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	t.Cleanup(cancel)

	h := &wsTestHarness{server: s, conn: conn, cancel: cancel}

	// HandleConnection sends to the server's unbuffered register channel
	// synchronously right after the WS upgrade succeeds, so by the time
	// Dial() has returned the handshake is done; give the Start() loop a
	// brief moment to finish processing the registration before the caller
	// broadcasts anything.
	time.Sleep(50 * time.Millisecond)
	return h
}

func (h *wsTestHarness) readMessage(t *testing.T) ws.Message {
	t.Helper()
	h.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, data, err := h.conn.ReadMessage()
	if err != nil {
		t.Fatalf("failed to read broadcast message: %v", err)
	}
	var msg ws.Message
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatalf("failed to unmarshal broadcast message: %v", err)
	}
	return msg
}

func execTool(t *testing.T, reg *Registry, name string, args interface{}) (string, error) {
	t.Helper()
	argBytes, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("failed to marshal args: %v", err)
	}
	return reg.Execute(context.Background(), name, json.RawMessage(argBytes))
}

func TestToolReadFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world"), 0644); err != nil {
		t.Fatalf("failed to seed file: %v", err)
	}
	reg := NewRegistry(dir, nil)

	content, err := execTool(t, reg, "read_file", map[string]string{"path": "hello.txt"})
	if err != nil {
		t.Fatalf("read_file returned error: %v", err)
	}
	if content != "hello world" {
		t.Errorf("content = %q, want %q", content, "hello world")
	}
}

func TestToolReadFileRejectsDirectoryTraversal(t *testing.T) {
	parent := t.TempDir()
	workspaceDir := filepath.Join(parent, "workspace")
	if err := os.MkdirAll(workspaceDir, 0755); err != nil {
		t.Fatalf("failed to create workspace dir: %v", err)
	}
	secretPath := filepath.Join(parent, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("top secret"), 0644); err != nil {
		t.Fatalf("failed to seed outside file: %v", err)
	}

	reg := NewRegistry(workspaceDir, nil)

	content, err := execTool(t, reg, "read_file", map[string]string{"path": "../secret.txt"})
	if err == nil {
		t.Fatalf("expected read_file to reject a path escaping the workspace, got content: %q", content)
	}
	if content == "top secret" {
		t.Fatal("SECURITY BUG: read_file leaked content from outside the workspace directory")
	}
}

func TestToolWriteFileRejectsDirectoryTraversal(t *testing.T) {
	parent := t.TempDir()
	workspaceDir := filepath.Join(parent, "workspace")
	if err := os.MkdirAll(workspaceDir, 0755); err != nil {
		t.Fatalf("failed to create workspace dir: %v", err)
	}
	reg := NewRegistry(workspaceDir, nil)

	_, err := execTool(t, reg, "write_file", map[string]string{
		"path":    "../outside.txt",
		"content": "malicious content",
	})
	if err == nil {
		t.Fatal("expected write_file to reject a path escaping the workspace")
	}
	if _, statErr := os.Stat(filepath.Join(parent, "outside.txt")); !os.IsNotExist(statErr) {
		t.Fatal("SECURITY BUG: write_file wrote a file outside the workspace directory")
	}
}

func TestToolDeleteFileRejectsDirectoryTraversal(t *testing.T) {
	parent := t.TempDir()
	workspaceDir := filepath.Join(parent, "workspace")
	if err := os.MkdirAll(workspaceDir, 0755); err != nil {
		t.Fatalf("failed to create workspace dir: %v", err)
	}
	victimPath := filepath.Join(parent, "victim.txt")
	if err := os.WriteFile(victimPath, []byte("do not delete me"), 0644); err != nil {
		t.Fatalf("failed to seed outside file: %v", err)
	}
	reg := NewRegistry(workspaceDir, nil)

	_, err := execTool(t, reg, "delete_file", map[string]string{"path": "../victim.txt"})
	if err == nil {
		t.Fatal("expected delete_file to reject a path escaping the workspace")
	}
	if _, statErr := os.Stat(victimPath); os.IsNotExist(statErr) {
		t.Fatal("SECURITY BUG: delete_file deleted a file outside the workspace directory")
	}
}

// newSymlinkEscapeWorkspace creates a workspace containing "link", a symlink
// pointing at a sibling directory outside the workspace, and seeds that outside
// directory with secret.txt. A purely lexical containment check accepts
// "link/secret.txt" because it never resolves the symlink, so the standard os
// functions would happily follow it out of the workspace.
func newSymlinkEscapeWorkspace(t *testing.T) (workspaceDir, outsideDir string) {
	t.Helper()

	parent := t.TempDir()
	workspaceDir = filepath.Join(parent, "workspace")
	outsideDir = filepath.Join(parent, "outside")
	for _, dir := range []string{workspaceDir, outsideDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("failed to create %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("top secret"), 0644); err != nil {
		t.Fatalf("failed to seed outside file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(workspaceDir, "link")); err != nil {
		t.Fatalf("failed to create escaping symlink: %v", err)
	}
	return workspaceDir, outsideDir
}

func TestToolReadFileRejectsSymlinkEscape(t *testing.T) {
	workspaceDir, _ := newSymlinkEscapeWorkspace(t)
	reg := NewRegistry(workspaceDir, nil)

	content, err := execTool(t, reg, "read_file", map[string]string{"path": "link/secret.txt"})
	if err == nil {
		t.Fatalf("expected read_file to reject a symlink escaping the workspace, got content: %q", content)
	}
	if content == "top secret" {
		t.Fatal("SECURITY BUG: read_file followed a symlink out of the workspace directory")
	}
}

func TestToolWriteFileRejectsSymlinkEscape(t *testing.T) {
	workspaceDir, outsideDir := newSymlinkEscapeWorkspace(t)
	reg := NewRegistry(workspaceDir, nil)

	if _, err := execTool(t, reg, "write_file", map[string]string{
		"path":    "link/planted.txt",
		"content": "malicious content",
	}); err == nil {
		t.Fatal("expected write_file to reject a symlink escaping the workspace")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "planted.txt")); !os.IsNotExist(err) {
		t.Fatal("SECURITY BUG: write_file wrote through a symlink out of the workspace directory")
	}
}

func TestToolUpdateFileRejectsSymlinkEscape(t *testing.T) {
	workspaceDir, outsideDir := newSymlinkEscapeWorkspace(t)
	reg := NewRegistry(workspaceDir, nil)

	if _, err := execTool(t, reg, "update_file", map[string]string{
		"path":    "link/secret.txt",
		"search":  "top secret",
		"replace": "overwritten",
	}); err == nil {
		t.Fatal("expected update_file to reject a symlink escaping the workspace")
	}
	data, err := os.ReadFile(filepath.Join(outsideDir, "secret.txt"))
	if err != nil {
		t.Fatalf("failed to read outside file: %v", err)
	}
	if string(data) != "top secret" {
		t.Fatal("SECURITY BUG: update_file modified a file outside the workspace directory")
	}
}

func TestToolDeleteFileRejectsSymlinkEscape(t *testing.T) {
	workspaceDir, outsideDir := newSymlinkEscapeWorkspace(t)
	reg := NewRegistry(workspaceDir, nil)

	if _, err := execTool(t, reg, "delete_file", map[string]string{"path": "link/secret.txt"}); err == nil {
		t.Fatal("expected delete_file to reject a symlink escaping the workspace")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "secret.txt")); os.IsNotExist(err) {
		t.Fatal("SECURITY BUG: delete_file deleted a file outside the workspace directory")
	}
}

func TestToolRejectsAbsolutePath(t *testing.T) {
	parent := t.TempDir()
	workspaceDir := filepath.Join(parent, "workspace")
	if err := os.MkdirAll(workspaceDir, 0755); err != nil {
		t.Fatalf("failed to create workspace dir: %v", err)
	}
	reg := NewRegistry(workspaceDir, nil)

	if _, err := execTool(t, reg, "read_file", map[string]string{"path": "/etc/passwd"}); err == nil {
		t.Fatal("expected read_file to reject an absolute path")
	}
}

func TestToolWriteFileCreates(t *testing.T) {
	dir := t.TempDir()
	h := newWSTestHarness(t)
	reg := NewRegistry(dir, h.server)

	result, err := execTool(t, reg, "write_file", map[string]string{
		"path":    "new.txt",
		"content": "brand new content",
	})
	if err != nil {
		t.Fatalf("write_file returned error: %v", err)
	}
	if !strings.Contains(result, "new.txt") {
		t.Errorf("result = %q, want it to mention the file path", result)
	}

	data, err := os.ReadFile(filepath.Join(dir, "new.txt"))
	if err != nil {
		t.Fatalf("expected file to be created: %v", err)
	}
	if string(data) != "brand new content" {
		t.Errorf("file content = %q, want %q", string(data), "brand new content")
	}

	msg := h.readMessage(t)
	if msg.Type != ws.TypeFileDiff {
		t.Fatalf("message Type = %q, want %q", msg.Type, ws.TypeFileDiff)
	}
	fd := decodeFileDiffData(t, msg.Data)
	if fd.Operation != "create" {
		t.Errorf("Operation = %q, want %q", fd.Operation, "create")
	}
	if fd.Path != "new.txt" {
		t.Errorf("Path = %q, want %q", fd.Path, "new.txt")
	}
}

func TestToolWriteFileModifies(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "existing.txt"), []byte("old content"), 0644); err != nil {
		t.Fatalf("failed to seed file: %v", err)
	}
	h := newWSTestHarness(t)
	reg := NewRegistry(dir, h.server)

	_, err := execTool(t, reg, "write_file", map[string]string{
		"path":    "existing.txt",
		"content": "new content",
	})
	if err != nil {
		t.Fatalf("write_file returned error: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "existing.txt"))
	if err != nil {
		t.Fatalf("failed to read file: %v", err)
	}
	if string(data) != "new content" {
		t.Errorf("file content = %q, want %q", string(data), "new content")
	}

	msg := h.readMessage(t)
	fd := decodeFileDiffData(t, msg.Data)
	if fd.Operation != "modify" {
		t.Errorf("Operation = %q, want %q", fd.Operation, "modify")
	}
	if fd.Diff == "" {
		t.Error("expected non-empty diff for a modification")
	}
}

func TestToolUpdateFile(t *testing.T) {
	dir := t.TempDir()
	original := "function foo() {\n  return 1;\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "code.js"), []byte(original), 0644); err != nil {
		t.Fatalf("failed to seed file: %v", err)
	}
	h := newWSTestHarness(t)
	reg := NewRegistry(dir, h.server)

	_, err := execTool(t, reg, "update_file", map[string]string{
		"path":    "code.js",
		"search":  "return 1;",
		"replace": "return 2;",
	})
	if err != nil {
		t.Fatalf("update_file returned error: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "code.js"))
	if err != nil {
		t.Fatalf("failed to read file: %v", err)
	}
	if !strings.Contains(string(data), "return 2;") {
		t.Errorf("file content = %q, want it to contain %q", string(data), "return 2;")
	}

	msg := h.readMessage(t)
	fd := decodeFileDiffData(t, msg.Data)
	if fd.Operation != "modify" {
		t.Errorf("Operation = %q, want %q", fd.Operation, "modify")
	}
}

func TestToolUpdateFileRejectsMissingSearchBlock(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "code.js"), []byte("const a = 1;\n"), 0644); err != nil {
		t.Fatalf("failed to seed file: %v", err)
	}
	reg := NewRegistry(dir, nil)

	_, err := execTool(t, reg, "update_file", map[string]string{
		"path":    "code.js",
		"search":  "this text does not exist in the file",
		"replace": "whatever",
	})
	if err == nil {
		t.Fatal("expected error when search block is not found, got nil")
	}
}

func TestToolUpdateFileRejectsNonUniqueSearchBlock(t *testing.T) {
	dir := t.TempDir()
	content := "dup\nother\ndup\n"
	if err := os.WriteFile(filepath.Join(dir, "code.js"), []byte(content), 0644); err != nil {
		t.Fatalf("failed to seed file: %v", err)
	}
	reg := NewRegistry(dir, nil)

	_, err := execTool(t, reg, "update_file", map[string]string{
		"path":    "code.js",
		"search":  "dup",
		"replace": "changed",
	})
	if err == nil {
		t.Fatal("expected error when search block is not unique, got nil")
	}
	if !strings.Contains(err.Error(), "not unique") {
		t.Errorf("expected error to mention non-uniqueness, got: %v", err)
	}
}

func TestToolDeleteFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "delete-me.txt")
	if err := os.WriteFile(target, []byte("bye"), 0644); err != nil {
		t.Fatalf("failed to seed file: %v", err)
	}
	h := newWSTestHarness(t)
	reg := NewRegistry(dir, h.server)

	_, err := execTool(t, reg, "delete_file", map[string]string{"path": "delete-me.txt"})
	if err != nil {
		t.Fatalf("delete_file returned error: %v", err)
	}

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("expected file to be deleted, stat err = %v", err)
	}

	msg := h.readMessage(t)
	if msg.Type != ws.TypeFileDelete {
		t.Fatalf("message Type = %q, want %q", msg.Type, ws.TypeFileDelete)
	}
}

func TestToolDeleteFileRejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "subdir"), 0755); err != nil {
		t.Fatalf("failed to seed directory: %v", err)
	}
	reg := NewRegistry(dir, nil)

	_, err := execTool(t, reg, "delete_file", map[string]string{"path": "subdir"})
	if err == nil {
		t.Fatal("expected error when deleting a directory, got nil")
	}
}

func TestToolDeleteFileMissingFile(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir, nil)

	_, err := execTool(t, reg, "delete_file", map[string]string{"path": "does-not-exist.txt"})
	if err == nil {
		t.Fatal("expected error when deleting a nonexistent file, got nil")
	}
}

func TestToolListFiles(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatalf("failed to mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatalf("failed to write %s: %v", rel, err)
		}
	}
	mustWrite("src/App.tsx", "export default App")
	mustWrite("src/components/Button.tsx", "export default Button")
	mustWrite("node_modules/react/index.js", "module.exports = React")
	mustWrite(".git/HEAD", "ref: refs/heads/main")
	mustWrite(".DS_Store", "macos junk")
	mustWrite("dist/bundle.js", "compiled output")
	mustWrite(".amiable/state.json", "{}")

	reg := NewRegistry(dir, nil)

	result, err := execTool(t, reg, "list_files", map[string]interface{}{})
	if err != nil {
		t.Fatalf("list_files returned error: %v", err)
	}

	var files []FileItem
	if err := json.Unmarshal([]byte(result), &files); err != nil {
		t.Fatalf("failed to unmarshal list_files result: %v", err)
	}

	paths := make(map[string]bool)
	for _, f := range files {
		paths[f.Path] = true
	}

	for _, want := range []string{"src/App.tsx", "src/components/Button.tsx", "src", "src/components"} {
		if !paths[want] {
			t.Errorf("expected %q to be listed, got paths: %v", want, paths)
		}
	}

	for _, excluded := range []string{"node_modules", "node_modules/react/index.js", ".git", ".git/HEAD", ".DS_Store", "dist", "dist/bundle.js", ".amiable", ".amiable/state.json"} {
		if paths[excluded] {
			t.Errorf("expected %q to be excluded from listing, got paths: %v", excluded, paths)
		}
	}
}

// decodeFileDiffData converts the generic Data field of a broadcast Message
// back into a strongly-typed ws.FileDiffData.
func decodeFileDiffData(t *testing.T, data interface{}) ws.FileDiffData {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("failed to marshal Data: %v", err)
	}
	var fd ws.FileDiffData
	if err := json.Unmarshal(b, &fd); err != nil {
		t.Fatalf("failed to unmarshal into FileDiffData: %v", err)
	}
	return fd
}
