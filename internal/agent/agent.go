package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/mmjsmohit/amiable/internal/agent/sqlc"
	"github.com/mmjsmohit/amiable/internal/llm"
	"github.com/mmjsmohit/amiable/internal/ws"
)

const systemPrompt = `You are Amiable, an expert AI assistant specialized in creating and refactoring React + TypeScript web applications.
Your goals:
1. Act as a senior frontend engineer.
2. Build responsive, premium, visually stunning applications with smooth transitions, modern typography, and nice color palettes.
3. Use the provided tools (read_file, write_file, update_file, delete_file, list_files, run_command) to interact with the workspace.
4. When writing code, write complete implementations. Avoid using placeholders or comments like "// todo implement".
5. Run the build command (e.g. npm run build) after major changes to ensure compile safety.
6. Keep your textual explanations concise. Let your code and changes speak for themselves.
`

func RunAgent(
	ctx context.Context,
	projectID string,
	userPrompt string,
	db *sql.DB,
	provider llm.Provider,
	registry *Registry,
	wsServer *ws.Server,
) (string, error) {
	return RunAgentWithOptions(ctx, projectID, userPrompt, db, provider, registry, wsServer, RunOptions{})
}

// RunOptions controls whether an agent request participates in persistent,
// tool-enabled workspace state. Stateless requests still traverse the real LLM
// provider but cannot mutate the workspace or accumulate conversation history.
type RunOptions struct {
	Stateless bool
}

func RunAgentWithOptions(
	ctx context.Context,
	projectID string,
	userPrompt string,
	db *sql.DB,
	provider llm.Provider,
	registry *Registry,
	wsServer *ws.Server,
	options RunOptions,
) (string, error) {
	if options.Stateless {
		return runStateless(ctx, userPrompt, provider, wsServer)
	}
	var queries *agentdb.Queries
	queries = agentdb.New(db)

	// 1. Broadcast thinking status
	broadcastStatus(wsServer, "thinking", "Analyzing requirements...")

	// 2. Fetch history from local SQLite database
	history, err := queries.ListConversationHistory(ctx, projectID)
	if err != nil {
		slog.Error("failed to load conversation history from SQLite", "error", err)
	}

	// 3. Convert history to LLM Messages
	var messages []llm.Message
	messages = append(messages, llm.Message{
		Role:    "system",
		Content: systemPrompt,
	})

	for _, entry := range history {
		if entry.Hidden > 0 {
			continue
		}
		role := "user"
		if entry.From == "ASSISTANT" {
			role = "assistant"
		}

		msg := llm.Message{
			Role:    role,
			Content: entry.Contents,
		}

		// If it's a tool call assistant entry, map it back
		if entry.Type == "TOOL_CALL" {
			if entry.From == "ASSISTANT" {
				tc := llm.ToolCall{}
				if json.Unmarshal([]byte(entry.Contents), &tc) != nil || tc.Function.Name == "" {
					tc.ID = entry.ID
					tc.Type = "function"
					if entry.ToolCall != nil {
						tc.Function.Name = *entry.ToolCall
					}
					tc.Function.Arguments = entry.Contents
				}
				msg.ToolCalls = []llm.ToolCall{tc}
			} else {
				// Tool response
				role = "tool"
				msg.Role = "tool"
				msg.ToolCallID = entry.ID
				if entry.ToolCall != nil {
					msg.ToolCallID = *entry.ToolCall // Match tool call name/id mapping
				}
			}
		}

		messages = append(messages, msg)
	}

	// 4. Save new user message to local SQLite
	userMsgID := uuid.New().String()
	_, err = queries.CreateConversationEntry(ctx, agentdb.CreateConversationEntryParams{
		ID: userMsgID, ProjectID: projectID, Type: "TEXT_MESSAGE", From: "USER",
		Contents: userPrompt, Hidden: 0, CreatedAt: time.Now(),
	})
	if err != nil {
		slog.Error("failed to save user message to SQLite", "error", err)
	}

	// Append the new user message to the active messages list
	messages = append(messages, llm.Message{
		Role:    "user",
		Content: userPrompt,
	})

	// 5. Begin ReAct Agent Loop
	maxIterations := 10
	var finalContent string

	for i := 0; i < maxIterations; i++ {
		req := llm.ChatRequest{
			Messages: messages,
		}
		req.Tools = mapToolsToLLM(registry.GetTools())

		broadcastStatus(wsServer, "thinking", "Analyzing workspace and planning edits...")
		resp, err := provider.ChatCompletion(ctx, req)
		if err != nil {
			broadcastStatus(wsServer, "error", fmt.Sprintf("LLM completion failed: %s", err.Error()))
			return "", err
		}

		// Save LLM assistant content or tool calls to database
		assistantMsgID := uuid.New().String()
		var toolCallsJSON string
		var toolCallName *string
		if len(resp.ToolCalls) == 0 {
			finalContent = resp.Content
		}

		if len(resp.ToolCalls) > 0 {
			tc := resp.ToolCalls[0]
			toolCallName = &tc.Function.Name
			encoded, marshalErr := json.Marshal(tc)
			if marshalErr != nil {
				return "", fmt.Errorf("marshal tool call: %w", marshalErr)
			}
			toolCallsJSON = string(encoded)

			// Save the tool call assistant entry
			_, err = queries.CreateConversationEntry(ctx, agentdb.CreateConversationEntryParams{
				ID:        tc.ID, // Keep mapping ID consistent
				ProjectID: projectID,
				Type:      "TOOL_CALL",
				From:      "ASSISTANT",
				Contents:  toolCallsJSON,
				Hidden:    0,
				ToolCall:  toolCallName,
				CreatedAt: time.Now(),
			})
			if err != nil {
				slog.Error("failed to save tool call to SQLite", "error", err)
			}
		} else {
			// Save the final text message
			_, err = queries.CreateConversationEntry(ctx, agentdb.CreateConversationEntryParams{
				ID:        assistantMsgID,
				ProjectID: projectID,
				Type:      "TEXT_MESSAGE",
				From:      "ASSISTANT",
				Contents:  finalContent,
				Hidden:    0,
				CreatedAt: time.Now(),
			})
			if err != nil {
				slog.Error("failed to save final response to SQLite", "error", err)
			}
		}

		// Append LLM's response to conversation array
		assistantMsg := llm.Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		}
		messages = append(messages, assistantMsg)

		// If no more tool calls, we are finished!
		if len(resp.ToolCalls) == 0 {
			break
		}

		// Execute tool calls
		for _, tc := range resp.ToolCalls {
			broadcastStatus(wsServer, "executing_tool", fmt.Sprintf("Executing tool: %s", tc.Function.Name))
			slog.Info("Executing tool", "name", tc.Function.Name, "args", tc.Function.Arguments)

			toolResult, toolErr := registry.Execute(ctx, tc.Function.Name, json.RawMessage(tc.Function.Arguments))
			var output string
			if toolErr != nil {
				output = fmt.Sprintf("Error: %v", toolErr)
			} else {
				output = toolResult
			}

			// Save tool response to database
			_, err = queries.CreateConversationEntry(ctx, agentdb.CreateConversationEntryParams{
				ID:        uuid.New().String(),
				ProjectID: projectID,
				Type:      "TOOL_CALL",
				From:      "USER", // System representing output as USER role input to LLM
				Contents:  output,
				Hidden:    0,
				ToolCall:  &tc.Function.Name,
				CreatedAt: time.Now(),
			})
			if err != nil {
				slog.Error("failed to save tool response to SQLite", "error", err)
			}

			// Append tool output back to messages
			messages = append(messages, llm.Message{
				Role:       "tool",
				Content:    output,
				ToolCallID: tc.ID,
			})
		}
	}

	broadcastStatus(wsServer, "complete", "Finished workspace updates.")
	return finalContent, nil
}

func runStateless(ctx context.Context, userPrompt string, provider llm.Provider, wsServer *ws.Server) (string, error) {
	broadcastStatus(wsServer, "thinking", "Checking model connectivity...")
	resp, err := provider.ChatCompletion(ctx, llm.ChatRequest{Messages: []llm.Message{
		{Role: "system", Content: "You are a connectivity-check assistant. Reply directly in plain text. Do not call or describe tools."},
		{Role: "user", Content: userPrompt},
	}})
	if err != nil {
		return "", err
	}
	if len(resp.ToolCalls) != 0 {
		return "", fmt.Errorf("stateless completion unexpectedly requested a tool")
	}
	broadcastStatus(wsServer, "complete", "Model connectivity check complete.")
	return resp.Content, nil
}

func broadcastStatus(s *ws.Server, status, detail string) {
	if s == nil {
		return
	}
	s.Broadcast(ws.Message{
		Type: ws.TypeAgentStatus,
		Data: ws.AgentStatusData{
			Status:    status,
			Detail:    detail,
			Timestamp: time.Now().Unix(),
		},
	})
}

func mapToolsToLLM(tools []Tool) []llm.Tool {
	var list []llm.Tool
	for _, t := range tools {
		list = append(list, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}
	return list
}
