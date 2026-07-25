package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/mmjsmohit/amiable/internal/ws"
)

// safeJoin joins relPath onto workspaceDir and verifies the resulting,
// cleaned path stays within workspaceDir. filepath.Clean(filepath.Join(...))
// alone does NOT prevent directory traversal: a relPath like "../secret.txt"
// or "../../etc/passwd" cleans to a path outside workspaceDir, and an
// absolute relPath (e.g. "/etc/passwd") is joined verbatim by
// filepath.Join, both of which would let a malicious/compromised LLM tool
// call read, write, or delete files outside the intended workspace. This
// helper rejects any relPath that would escape workspaceDir.
func safeJoin(workspaceDir, relPath string) (string, error) {
	cleanedWorkspace := filepath.Clean(workspaceDir)
	target := filepath.Clean(filepath.Join(cleanedWorkspace, relPath))

	if target != cleanedWorkspace &&
		!strings.HasPrefix(target, cleanedWorkspace+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes workspace directory: %s", relPath)
	}
	return target, nil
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
