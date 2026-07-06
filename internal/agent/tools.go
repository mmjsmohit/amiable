package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mmjsmohit/amiable/internal/ws"
)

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
