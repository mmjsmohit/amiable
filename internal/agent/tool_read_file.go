package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
)

type readFileArgs struct {
	Path string `json:"path"`
}

func (r *Registry) registerReadFile() {
	r.tools["read_file"] = Tool{
		Name:        "read_file",
		Description: "Reads the content of a file from the workspace.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"path": {
					"type": "string",
					"description": "Relative path of the file to read"
				}
			},
			"required": ["path"]
		}`),
		Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
			var parsed readFileArgs
			if err := json.Unmarshal(args, &parsed); err != nil {
				return "", err
			}
			// Safe join to prevent dir traversal
			targetPath, err := safeJoin(r.workspaceDir, parsed.Path)
			if err != nil {
				return "", err
			}
			content, err := os.ReadFile(targetPath)
			if err != nil {
				return "", fmt.Errorf("failed to read file %s: %w", parsed.Path, err)
			}
			return string(content), nil
		},
	}
}
