package agent

import (
	"context"
	"encoding/json"
	"testing"
)

func TestNewRegistryRegistersAllTools(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir, nil)

	wantTools := []string{
		"read_file",
		"write_file",
		"update_file",
		"delete_file",
		"list_files",
		"run_command",
	}

	tools := reg.GetTools()
	if len(tools) != len(wantTools) {
		t.Fatalf("got %d tools, want %d: %+v", len(tools), len(wantTools), tools)
	}

	gotNames := make(map[string]bool)
	for _, tool := range tools {
		gotNames[tool.Name] = true
		if tool.Execute == nil {
			t.Errorf("tool %q has nil Execute func", tool.Name)
		}
		if tool.Description == "" {
			t.Errorf("tool %q has empty Description", tool.Name)
		}
	}

	for _, name := range wantTools {
		if !gotNames[name] {
			t.Errorf("expected tool %q to be registered", name)
		}
	}
}

func TestRegistryExecuteUnknownTool(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir, nil)

	_, err := reg.Execute(context.Background(), "does_not_exist", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("expected error for unknown tool, got nil")
	}
}

func TestMapToolsToLLM(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir, nil)

	llmTools := mapToolsToLLM(reg.GetTools())
	if len(llmTools) != len(reg.GetTools()) {
		t.Fatalf("got %d llm.Tools, want %d", len(llmTools), len(reg.GetTools()))
	}

	toolsByName := make(map[string]Tool)
	for _, tool := range reg.GetTools() {
		toolsByName[tool.Name] = tool
	}

	for _, lt := range llmTools {
		if lt.Type != "function" {
			t.Errorf("Tool.Type = %q, want %q", lt.Type, "function")
		}
		orig, ok := toolsByName[lt.Function.Name]
		if !ok {
			t.Fatalf("llm.Tool %q does not correspond to a registered tool", lt.Function.Name)
		}
		if lt.Function.Description != orig.Description {
			t.Errorf("Description mismatch for %q: got %q, want %q", lt.Function.Name, lt.Function.Description, orig.Description)
		}
		if string(lt.Function.Parameters) != string(orig.Parameters) {
			t.Errorf("Parameters mismatch for %q", lt.Function.Name)
		}
	}
}
