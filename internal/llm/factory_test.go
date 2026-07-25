package llm

import (
	"strings"
	"testing"
)

func TestNewProviderGemini(t *testing.T) {
	p, err := NewProvider("gemini", "test-key", "gemini-2.5-flash", "", "")
	if err != nil {
		t.Fatalf("NewProvider returned error: %v", err)
	}
	if _, ok := p.(*GeminiProvider); !ok {
		t.Errorf("expected *GeminiProvider, got %T", p)
	}
}

func TestNewProviderProxyRequiresURL(t *testing.T) {
	_, err := NewProvider("proxy", "", "", "", "proj-1")
	if err == nil {
		t.Fatal("expected error when proxy provider is selected without a proxyURL, got nil")
	}
	if !strings.Contains(err.Error(), "proxyURL") {
		t.Errorf("expected error to mention proxyURL, got: %v", err)
	}
}

func TestNewProviderProxyWithURL(t *testing.T) {
	p, err := NewProvider("proxy", "", "", "http://localhost:8090", "proj-1")
	if err != nil {
		t.Fatalf("NewProvider returned error: %v", err)
	}
	if _, ok := p.(*ProxyProvider); !ok {
		t.Errorf("expected *ProxyProvider, got %T", p)
	}
}

func TestNewProviderUnknown(t *testing.T) {
	_, err := NewProvider("unknown-provider", "key", "model", "", "")
	if err == nil {
		t.Fatal("expected error for unknown provider, got nil")
	}
}
