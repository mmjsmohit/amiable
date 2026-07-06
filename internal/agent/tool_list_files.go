package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

type FileItem struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

func (r *Registry) registerListFiles() {
	r.tools["list_files"] = Tool{
		Name:        "list_files",
		Description: "Lists all files in the workspace recursively, excluding node_modules, .git, and build outputs.",
		Parameters:  json.RawMessage(`{"type": "object", "properties": {}}`),
		Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
			var files []FileItem

			err := filepath.Walk(r.workspaceDir, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}

				rel, err := filepath.Rel(r.workspaceDir, path)
				if err != nil {
					return err
				}
				if rel == "." {
					return nil
				}

				// Exclude specific directories/files
				parts := strings.Split(rel, string(filepath.Separator))
				for _, part := range parts {
					if part == "node_modules" || part == ".git" || part == ".DS_Store" || part == "dist" || part == ".amiable" {
						if info.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
				}

				files = append(files, FileItem{
					Path:  filepath.ToSlash(rel),
					IsDir: info.IsDir(),
					Size:  info.Size(),
				})
				return nil
			})

			if err != nil {
				return "", err
			}

			resBytes, err := json.MarshalIndent(files, "", "  ")
			if err != nil {
				return "", err
			}
			return string(resBytes), nil
		},
	}
}
