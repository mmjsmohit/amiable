package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/mmjsmohit/amiable/internal/ws"
)

type deleteFileArgs struct {
	Path string `json:"path"`
}

func (r *Registry) registerDeleteFile() {
	r.tools["delete_file"] = Tool{
		Name:        "delete_file",
		Description: "Deletes a file from the workspace.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {
					"type": "string",
					"description": "Relative path of the file to delete"
				}
			},
			"required": ["path"]
		}`),
		Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
			var parsed deleteFileArgs
			if err := json.Unmarshal(args, &parsed); err != nil {
				return "", err
			}

			targetPath, err := safeJoin(r.workspaceDir, parsed.Path)
			if err != nil {
				return "", err
			}

			// Verify it's a file and exists
			info, err := os.Stat(targetPath)
			if err != nil {
				return "", fmt.Errorf("file not found: %w", err)
			}
			if info.IsDir() {
				return "", fmt.Errorf("path is a directory, not a file")
			}

			// Delete
			if err := os.Remove(targetPath); err != nil {
				return "", fmt.Errorf("failed to delete file: %w", err)
			}

			// Broadcast delete to WebSocket clients
			if r.wsServer != nil {
				r.wsServer.Broadcast(ws.Message{
					Type: ws.TypeFileDelete,
					Data: ws.FileDeleteData{
						Path:      parsed.Path,
						Timestamp: time.Now().Unix(),
					},
				})
			}

			return fmt.Sprintf("Successfully deleted file %s", parsed.Path), nil
		},
	}
}
