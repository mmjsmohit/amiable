package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// roundTripFunc lets a test intercept the outbound Gemini HTTP call without a
// real network round trip.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// withStubTransport swaps http.DefaultClient's transport for the duration of a
// test. GeminiProvider uses http.DefaultClient directly, so this is the seam.
func withStubTransport(t *testing.T, fn roundTripFunc) {
	t.Helper()
	orig := http.DefaultClient.Transport
	http.DefaultClient.Transport = fn
	t.Cleanup(func() { http.DefaultClient.Transport = orig })
}

// TestGeminiChatCompletionModelSelection covers the per-request model override.
// cmd/llm-proxy builds a single long-lived provider at startup, so a request
// that names its own model must still reach that model's endpoint, while a
// request that names none must fall back to the provider's configured model.
func TestGeminiChatCompletionModelSelection(t *testing.T) {
	tests := []struct {
		name          string
		providerModel string
		requestModel  string
		wantPathPart  string
	}{
		{
			name:          "request model overrides provider model",
			providerModel: "provider-model",
			requestModel:  "request-model",
			wantPathPart:  "/models/request-model:generateContent",
		},
		{
			name:          "empty request model falls back to provider model",
			providerModel: "provider-model",
			requestModel:  "",
			wantPathPart:  "/models/provider-model:generateContent",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotURL string
			withStubTransport(t, func(r *http.Request) (*http.Response, error) {
				gotURL = r.URL.String()
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				rec.WriteString(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}]}`)
				return rec.Result(), nil
			})

			p := NewGeminiProvider("test-key", tc.providerModel)
			resp, err := p.ChatCompletion(context.Background(), ChatRequest{
				Model:    tc.requestModel,
				Messages: []Message{{Role: "user", Content: "hello"}},
			})
			if err != nil {
				t.Fatalf("ChatCompletion returned error: %v", err)
			}
			if resp.Content != "hi" {
				t.Fatalf("Content = %q, want %q", resp.Content, "hi")
			}
			if !strings.Contains(gotURL, tc.wantPathPart) {
				t.Fatalf("request URL %q does not contain %q", gotURL, tc.wantPathPart)
			}
		})
	}
}

// TestNewGeminiProviderDefaultModel documents that an empty model falls back to
// the package default rather than producing a request to "/models/:generateContent".
func TestNewGeminiProviderDefaultModel(t *testing.T) {
	p := NewGeminiProvider("test-key", "")
	if p.model == "" {
		t.Fatal("expected a default model when none is configured")
	}
}

// TestNewProviderUnknownName guards the factory's error path, which llm-proxy
// now relies on at startup (it log.Fatals instead of failing every request).
func TestNewProviderUnknownName(t *testing.T) {
	if _, err := NewProvider("nope", "k", "m", "", ""); err == nil {
		t.Fatal("expected an error for an unknown provider name")
	}
	if _, err := NewProvider("proxy", "k", "m", "", ""); err == nil {
		t.Fatal("expected an error when providerName is proxy but proxyURL is empty")
	}
	if _, err := NewProvider("gemini", "k", "m", "", ""); err != nil {
		t.Fatalf("gemini provider should construct without a proxy URL: %v", err)
	}
}
