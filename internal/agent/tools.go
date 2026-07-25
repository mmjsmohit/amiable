package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mmjsmohit/amiable/internal/ws"
)

// openWorkspaceRoot opens workspaceDir as an os.Root and validates relPath
// for use within it.
//
// A lexical filepath.Clean/HasPrefix check is NOT sufficient to contain file
// access: it stops "../secret.txt" but not "link/secret.txt" where
// workspace/link is a symlink pointing outside the workspace, because the
// standard os functions follow intermediate symlinks. os.Root confines every
// operation to the directory tree and refuses to traverse symlinks that escape
// it, which also closes the TOCTOU window an EvalSymlinks pre-check would leave
// open.
//
// Callers must use the returned *os.Root's methods (ReadFile, WriteFile, Stat,
// Remove, MkdirAll) with the returned relative path — never os.ReadFile and
// friends on a joined pathname. Close the Root when done.
func openWorkspaceRoot(workspaceDir, relPath string) (*os.Root, string, error) {
	if relPath == "" {
		return nil, "", fmt.Errorf("path must not be empty")
	}
	if filepath.IsAbs(relPath) {
		return nil, "", fmt.Errorf("path must be relative to the workspace: %s", relPath)
	}

	// Reject traversal lexically up front so the caller gets a clear error
	// rather than an opaque os.Root failure. os.Root remains the real boundary.
	cleaned := filepath.Clean(relPath)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return nil, "", fmt.Errorf("path escapes workspace directory: %s", relPath)
	}

	root, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return nil, "", fmt.Errorf("failed to open workspace: %w", err)
	}
	return root, cleaned, nil
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // JSON Schema
	Execute     func(ctx context.Context, args json.RawMessage) (string, error)
}

type Registry struct {
	workspaceDir string
	wsServer     *ws.Server
	tools        map[string]Tool
}

func NewRegistry(workspaceDir string, wsServer *ws.Server) *Registry {
	reg := &Registry{
		workspaceDir: workspaceDir,
		wsServer:     wsServer,
		tools:        make(map[string]Tool),
	}
	reg.registerAll()
	return reg
}

func (r *Registry) GetTools() []Tool {
	var list []Tool
	for _, t := range r.tools {
		list = append(list, t)
	}
	return list
}

func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage) (string, error) {
	t, ok := r.tools[name]
	if !ok {
		return "", fmt.Errorf("tool not found: %s", name)
	}
	return t.Execute(ctx, args)
}
