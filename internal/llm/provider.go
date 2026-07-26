package llm

import (
	"context"
	"encoding/json"
)

// Provider is the interface that all LLM backends implement.
type Provider interface {
	// ChatCompletion sends a conversation to the LLM and returns the full response.
	// The response may contain tool calls that the agent loop must execute.
	ChatCompletion(ctx context.Context, req ChatRequest) (*ChatResponse, error)
}

type ChatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools,omitempty"`
	Temperature float64   `json:"temperature,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
}

type Message struct {
	Role       string     `json:"role"` // "system", "user", "assistant", "tool"
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type Tool struct {
	Type     string       `json:"type"` // "function"
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // JSON Schema
}

type ToolCall struct {
	ID               string `json:"id"`
	Type             string `json:"type"` // "function"
	ThoughtSignature string `json:"thought_signature,omitempty"`
	Function         struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON-encoded arguments
		Id        string `json:"id,omitempty"`
	} `json:"function"`
}

type ChatResponse struct {
	Content   string     `json:"content"`    // Text response (may be empty if tool_calls present)
	ToolCalls []ToolCall `json:"tool_calls"` // Tool calls to execute (may be empty)
}
