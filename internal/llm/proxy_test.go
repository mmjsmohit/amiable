package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProxyPassThroughRequest(t *testing.T) {
	var capturedBody ChatRequest
	var capturedProjectHeader string
	var capturedPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedProjectHeader = r.Header.Get("X-Project-ID")
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ChatResponse{Content: "ok"})
	}))
	defer srv.Close()

	p := NewProxyProvider(srv.URL, "project-42")
	toolCall := ToolCall{ID: "call-1", Type: "function", ThoughtSignature: "exact-request-signature"}
	toolCall.Function.Name = "read_file"
	toolCall.Function.Arguments = `{"path":"a.txt"}`
	req := ChatRequest{
		Messages: []Message{{Role: "assistant", ToolCalls: []ToolCall{toolCall}}},
	}
	_, err := p.ChatCompletion(context.Background(), req)
	if err != nil {
		t.Fatalf("ChatCompletion returned error: %v", err)
	}

	if capturedPath != "/v1/chat/completions" {
		t.Errorf("path = %q, want %q", capturedPath, "/v1/chat/completions")
	}
	if capturedProjectHeader != "project-42" {
		t.Errorf("X-Project-ID header = %q, want %q", capturedProjectHeader, "project-42")
	}
	if len(capturedBody.Messages) != 1 || len(capturedBody.Messages[0].ToolCalls) != 1 || capturedBody.Messages[0].ToolCalls[0].ThoughtSignature != "exact-request-signature" {
		t.Errorf("unexpected request body: %+v", capturedBody)
	}
}

func TestProxyPassThroughResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ChatResponse{
			Content: "42",
			ToolCalls: []ToolCall{
				{ID: "1", Type: "function", ThoughtSignature: "exact-response-signature"},
			},
		})
	}))
	defer srv.Close()

	p := NewProxyProvider(srv.URL, "project-1")
	resp, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "what is 6*7"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion returned error: %v", err)
	}
	if resp.Content != "42" {
		t.Errorf("Content = %q, want %q", resp.Content, "42")
	}
	if len(resp.ToolCalls) != 1 {
		t.Errorf("expected 1 tool call, got %d", len(resp.ToolCalls))
	} else if resp.ToolCalls[0].ThoughtSignature != "exact-response-signature" {
		t.Errorf("ThoughtSignature = %q", resp.ToolCalls[0].ThoughtSignature)
	}
}

func TestProxyErrorStatusWithErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": "upstream LLM unavailable"})
	}))
	defer srv.Close()

	p := NewProxyProvider(srv.URL, "project-1")
	_, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err == nil {
		t.Fatal("expected error for non-200 status, got nil")
	}
	if !contains(err.Error(), "upstream LLM unavailable") {
		t.Errorf("expected error to include upstream error message, got: %v", err)
	}
	if !contains(err.Error(), "502") {
		t.Errorf("expected error to include status code 502, got: %v", err)
	}
}

func TestProxyErrorStatusWithoutErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	p := NewProxyProvider(srv.URL, "project-1")
	_, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err == nil {
		t.Fatal("expected error for non-200 status, got nil")
	}
	if !contains(err.Error(), "500") {
		t.Errorf("expected error to include status code 500, got: %v", err)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && indexOfSubstr(s, substr) >= 0
}

func indexOfSubstr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
