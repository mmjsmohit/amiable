package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"time"

	"github.com/mmjsmohit/amiable/internal/ws"
)

type runCommandArgs struct {
	Command string `json:"command"`
}

type wsWriter struct {
	server *ws.Server
	stream string
	buf    bytes.Buffer
}

func (w *wsWriter) Write(p []byte) (n int, err error) {
	n, err = w.buf.Write(p)
	if err != nil {
		return n, err
	}

	if w.server != nil {
		w.server.Broadcast(ws.Message{
			Type: ws.TypeCommandOutput,
			Data: ws.CommandOutputData{
				Output:    string(p),
				Stream:    w.stream,
				Timestamp: time.Now().Unix(),
			},
		})
	}
	return n, nil
}

func (r *Registry) registerRunCommand() {
	r.tools["run_command"] = Tool{
		Name:        "run_command",
		Description: "Executes a shell command in the workspace. Use this to install dependencies or build the application.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"command": {
					"type": "string",
					"description": "Shell command to execute"
				}
			},
			"required": ["command"]
		}`),
		Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
			var parsed runCommandArgs
			if err := json.Unmarshal(args, &parsed); err != nil {
				return "", err
			}

			cmd := exec.CommandContext(ctx, "sh", "-c", parsed.Command)
			cmd.Dir = r.workspaceDir

			stdoutWriter := &wsWriter{server: r.wsServer, stream: "stdout"}
			stderrWriter := &wsWriter{server: r.wsServer, stream: "stderr"}

			cmd.Stdout = stdoutWriter
			cmd.Stderr = stderrWriter

			err := cmd.Run()
			output := stdoutWriter.buf.String() + stderrWriter.buf.String()

			if err != nil {
				return output, fmt.Errorf("command execution failed: %w", err)
			}

			return output, nil
		},
	}
}
