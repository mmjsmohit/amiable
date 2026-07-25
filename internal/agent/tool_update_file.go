package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/mmjsmohit/amiable/internal/diff"
	"github.com/mmjsmohit/amiable/internal/ws"
)

type updateFileArgs struct {
	Path    string `json:"path"`
	Search  string `json:"search"`
	Replace string `json:"replace"`
}

func (r *Registry) registerUpdateFile() {
	r.tools["update_file"] = Tool{
		Name:        "update_file",
		Description: "Updates part of an existing file using a search-and-replace block.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {
					"type": "string",
					"description": "Relative path of the file to update"
				},
				"search": {
					"type": "string",
					"description": "Exact text block to search for"
				},
				"replace": {
					"type": "string",
					"description": "Replacement text block"
				}
			},
			"required": ["path", "search", "replace"]
		}`),
		Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
			var parsed updateFileArgs
			if err := json.Unmarshal(args, &parsed); err != nil {
				return "", err
			}

			// Confine access to the workspace, including through symlinks.
			root, relPath, err := openWorkspaceRoot(r.workspaceDir, parsed.Path)
			if err != nil {
				return "", err
			}
			defer root.Close()

			// Read file content
			data, err := root.ReadFile(relPath)
			if err != nil {
				return "", fmt.Errorf("failed to read file for update: %w", err)
			}
			oldContent := string(data)

			// Find search block
			count := strings.Count(oldContent, parsed.Search)
			if count == 0 {
				return "", fmt.Errorf("search block not found in file %s", parsed.Path)
			}
			if count > 1 {
				return "", fmt.Errorf("search block is not unique in file %s (found %d occurrences)", parsed.Path, count)
			}

			// Replace content
			newContent := strings.Replace(oldContent, parsed.Search, parsed.Replace, 1)

			// Write updated content
			if err := root.WriteFile(relPath, []byte(newContent), 0644); err != nil {
				return "", fmt.Errorf("failed to write updated file: %w", err)
			}

			// Compute diff
			diffText := diff.ComputeDiff(oldContent, newContent)

			// Broadcast diff to WebSocket clients
			if r.wsServer != nil {
				r.wsServer.Broadcast(ws.Message{
					Type: ws.TypeFileDiff,
					Data: ws.FileDiffData{
						Path:      parsed.Path,
						Operation: "modify",
						Diff:      diffText,
						Content:   newContent,
						Timestamp: time.Now().Unix(),
					},
				})
			}

			return fmt.Sprintf("Successfully updated file %s", parsed.Path), nil
		},
	}
}
