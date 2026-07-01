package llm

import (
	"fmt"
)

// NewProvider returns the concrete Provider implementation based on providerName.
// If providerName is "proxy", it returns a ProxyProvider pointing to the LLM proxy URL.
func NewProvider(providerName, apiKey, model string, proxyURL, projectID string) (Provider, error) {
	switch providerName {
	case "gemini":
		return NewGeminiProvider(apiKey, model), nil
	case "proxy":
		if proxyURL == "" {
			return nil, fmt.Errorf("proxyURL is required when providerName is 'proxy'")
		}
		return NewProxyProvider(proxyURL, projectID), nil
	default:
		return nil, fmt.Errorf("unknown LLM provider: %s (supported: gemini, proxy)", providerName)
	}
}
