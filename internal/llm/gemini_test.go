package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// withFakeGeminiServer swaps geminiAPIBaseURL to point at an httptest server
// for the duration of the test, restoring it afterward.
func withFakeGeminiServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	orig := geminiAPIBaseURL
	geminiAPIBaseURL = srv.URL
	t.Cleanup(func() {
		geminiAPIBaseURL = orig
		srv.Close()
	})
	return srv
}

func TestGeminiMapsSystemInstruction(t *testing.T) {
	var captured geminiRequest
	withFakeGeminiServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := decodeGeminiRequest(r)
		captured = body
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(geminiResponse{})
	})

	p := NewGeminiProvider("test-key", "gemini-2.5-flash")
	_, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{
			{Role: "system", Content: "You are a helpful assistant."},
		},
	})
	if err != nil {
		t.Fatalf("ChatCompletion returned error: %v", err)
	}

	if captured.SystemInstruction == nil {
		t.Fatal("expected systemInstruction to be set")
	}
	if len(captured.SystemInstruction.Parts) != 1 {
		t.Fatalf("expected 1 systemInstruction part, got %d", len(captured.SystemInstruction.Parts))
	}
	if !strings.Contains(captured.SystemInstruction.Parts[0].Text, "You are a helpful assistant.") {
		t.Errorf("systemInstruction text = %q, want it to contain the system message", captured.SystemInstruction.Parts[0].Text)
	}
}

func TestGeminiMapsUserMessage(t *testing.T) {
	var captured geminiRequest
	withFakeGeminiServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := decodeGeminiRequest(r)
		captured = body
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(geminiResponse{})
	})

	p := NewGeminiProvider("test-key", "gemini-2.5-flash")
	_, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{
			{Role: "user", Content: "Build me a todo app"},
		},
	})
	if err != nil {
		t.Fatalf("ChatCompletion returned error: %v", err)
	}

	if len(captured.Contents) != 1 {
		t.Fatalf("expected 1 content entry, got %d", len(captured.Contents))
	}
	if captured.Contents[0].Role != "user" {
		t.Errorf("role = %q, want %q", captured.Contents[0].Role, "user")
	}
	if len(captured.Contents[0].Parts) != 1 || captured.Contents[0].Parts[0].Text != "Build me a todo app" {
		t.Errorf("unexpected parts: %+v", captured.Contents[0].Parts)
	}
}

func TestGeminiMapsAssistantToolCall(t *testing.T) {
	var captured geminiRequest
	withFakeGeminiServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := decodeGeminiRequest(r)
		captured = body
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(geminiResponse{})
	})

	p := NewGeminiProvider("test-key", "gemini-2.5-flash")
	_, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{
			{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{
						ID:   "call-1",
						Type: "function",
						Function: struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
							Id        string `json:"id,omitempty"`
						}{Name: "write_file", Arguments: `{"path":"a.txt","content":"hi"}`},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ChatCompletion returned error: %v", err)
	}

	if len(captured.Contents) != 1 {
		t.Fatalf("expected 1 content entry, got %d", len(captured.Contents))
	}
	content := captured.Contents[0]
	if content.Role != "model" {
		t.Errorf("role = %q, want %q", content.Role, "model")
	}
	var fc *geminiFunctionCall
	for _, part := range content.Parts {
		if part.FunctionCall != nil {
			fc = part.FunctionCall
		}
	}
	if fc == nil {
		t.Fatal("expected a functionCall part")
	}
	if fc.Name != "write_file" {
		t.Errorf("functionCall.Name = %q, want %q", fc.Name, "write_file")
	}
	if fc.Args["path"] != "a.txt" {
		t.Errorf("functionCall.Args[path] = %v, want %q", fc.Args["path"], "a.txt")
	}
}

func TestGeminiReturnsTextContent(t *testing.T) {
	withFakeGeminiServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(geminiResponse{
			Candidates: []geminiCandidate{
				{
					Content: geminiContent{
						Role: "model",
						Parts: []geminiPart{
							{Text: "Hello from Gemini"},
						},
					},
				},
			},
		})
	})

	p := NewGeminiProvider("test-key", "gemini-2.5-flash")
	resp, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion returned error: %v", err)
	}
	if resp.Content != "Hello from Gemini" {
		t.Errorf("Content = %q, want %q", resp.Content, "Hello from Gemini")
	}
	if len(resp.ToolCalls) != 0 {
		t.Errorf("expected no tool calls, got %d", len(resp.ToolCalls))
	}
}

func TestGeminiReturnsToolCall(t *testing.T) {
	withFakeGeminiServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(geminiResponse{
			Candidates: []geminiCandidate{
				{
					Content: geminiContent{
						Role: "model",
						Parts: []geminiPart{
							{ThoughtSignature: "signed-thought-1", FunctionCall: &geminiFunctionCall{
								Name: "read_file",
								Args: map[string]interface{}{"path": "src/App.tsx"},
							}},
						},
					},
				},
			},
		})
	})

	p := NewGeminiProvider("test-key", "gemini-2.5-flash")
	resp, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "read the app file"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion returned error: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].Function.Name != "read_file" {
		t.Errorf("Function.Name = %q, want %q", resp.ToolCalls[0].Function.Name, "read_file")
	}
	if !strings.Contains(resp.ToolCalls[0].Function.Arguments, "src/App.tsx") {
		t.Errorf("Function.Arguments = %q, want it to contain the path", resp.ToolCalls[0].Function.Arguments)
	}
	if resp.ToolCalls[0].ThoughtSignature != "signed-thought-1" {
		t.Fatalf("ThoughtSignature = %q", resp.ToolCalls[0].ThoughtSignature)
	}
}

func TestGeminiReplaysThoughtSignatureAcrossFunctionTurn(t *testing.T) {
	const signature = "exact-gemini-3.5-thought-signature"
	requests := 0
	withFakeGeminiServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		req, err := decodeGeminiRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		if requests == 1 {
			json.NewEncoder(w).Encode(geminiResponse{Candidates: []geminiCandidate{{Content: geminiContent{Role: "model", Parts: []geminiPart{{ThoughtSignature: signature, FunctionCall: &geminiFunctionCall{Name: "read_file", Args: map[string]interface{}{"path": "a.txt"}}}}}}}})
			return
		}
		if len(req.Contents) != 3 {
			t.Fatalf("second request contents = %#v", req.Contents)
		}
		part := req.Contents[1].Parts[0]
		if part.ThoughtSignature != signature || part.FunctionCall == nil || part.FunctionCall.Name != "read_file" {
			t.Fatalf("replayed function part = %#v", part)
		}
		json.NewEncoder(w).Encode(geminiResponse{Candidates: []geminiCandidate{{Content: geminiContent{Role: "model", Parts: []geminiPart{{Text: "done"}}}}}})
	})

	p := NewGeminiProvider("test-key", "gemini-3.5-flash")
	first, err := p.ChatCompletion(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "read it"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.ToolCalls) != 1 || first.ToolCalls[0].ThoughtSignature != signature {
		t.Fatalf("first response = %#v", first)
	}
	encoded, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var proxied ChatResponse
	if err := json.Unmarshal(encoded, &proxied); err != nil {
		t.Fatal(err)
	}
	_, err = p.ChatCompletion(context.Background(), ChatRequest{Messages: []Message{
		{Role: "user", Content: "read it"},
		{Role: "assistant", ToolCalls: proxied.ToolCalls},
		{Role: "tool", ToolCallID: "read_file", Content: `{"content":"hello"}`},
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGeminiHandlesErrorStatus(t *testing.T) {
	withFakeGeminiServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":{"code":403,"message":"PERMISSION_DENIED"}}`))
	})

	p := NewGeminiProvider("test-key", "gemini-2.5-flash")
	_, err := p.ChatCompletion(context.Background(), ChatRequest{
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err == nil {
		t.Fatal("expected error for non-200 status, got nil")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("expected error to mention status code 403, got: %v", err)
	}
	if !strings.Contains(err.Error(), "PERMISSION_DENIED") {
		t.Errorf("expected error to include response body, got: %v", err)
	}
}

func TestGeminiDefaultsModelWhenEmpty(t *testing.T) {
	p := NewGeminiProvider("test-key", "")
	if p.model != "gemini-3.5-flash" {
		t.Errorf("model = %q, want default %q", p.model, "gemini-3.5-flash")
	}
}

// decodeGeminiRequest is a small test helper to decode the JSON body sent by
// the provider so assertions can inspect the mapped Gemini request shape.
func decodeGeminiRequest(r *http.Request) (geminiRequest, error) {
	var req geminiRequest
	err := json.NewDecoder(r.Body).Decode(&req)
	return req, err
}
