package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/mmjsmohit/amiable/internal/diff"
	"github.com/mmjsmohit/amiable/internal/ws"
)

type writeFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (r *Registry) registerWriteFile() {
	r.tools["write_file"] = Tool{
		Name:        "write_file",
		Description: "Writes contents to a file, creating it if it does not exist.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {
					"type": "string",
					"description": "Relative path of the file to write"
				},
				"content": {
					"type": "string",
					"description": "Full file contents to write"
				}
			},
			"required": ["path", "content"]
		}`),
		Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
			var parsed writeFileArgs
			if err := json.Unmarshal(args, &parsed); err != nil {
				return "", err
			}

			targetPath, err := safeJoin(r.workspaceDir, parsed.Path)
			if err != nil {
				return "", err
			}

			// Read old content if file exists
			var oldContent string
			operation := "create"
			if info, err := os.Stat(targetPath); err == nil && !info.IsDir() {
				if data, err := os.ReadFile(targetPath); err == nil {
					oldContent = string(data)
					operation = "modify"
				}
			}

			// Ensure directory exists
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return "", fmt.Errorf("failed to create directory: %w", err)
			}

			// Write content
			if err := os.WriteFile(targetPath, []byte(parsed.Content), 0644); err != nil {
				return "", fmt.Errorf("failed to write file: %w", err)
			}

			// Compute diff
			diffText := diff.ComputeDiff(oldContent, parsed.Content)

			// Broadcast diff to WebSocket clients
			if r.wsServer != nil {
				r.wsServer.Broadcast(ws.Message{
					Type: ws.TypeFileDiff,
					Data: ws.FileDiffData{
						Path:      parsed.Path,
						Operation: operation,
						Diff:      diffText,
						Content:   parsed.Content,
						Timestamp: time.Now().Unix(),
					},
				})
			}

			return fmt.Sprintf("Successfully wrote file %s", parsed.Path), nil
		},
	}
}
