package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// geminiAPIBaseURL is the base URL for the Gemini generateContent API.
// Overridable in tests to point at an httptest fake server instead of the
// real Google endpoint.
var geminiAPIBaseURL = "https://generativelanguage.googleapis.com"

type GeminiProvider struct {
	apiKey string
	model  string
}

func NewGeminiProvider(apiKey, model string) *GeminiProvider {
	if model == "" {
		model = "gemini-3.5-flash"
	}
	return &GeminiProvider{
		apiKey: apiKey,
		model:  model,
	}
}

func (p *GeminiProvider) ChatCompletion(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	geminiReq := geminiRequest{}

	// 1. Extract system instruction and contents
	var systemText string
	for _, msg := range req.Messages {
		if msg.Role == "system" {
			systemText += msg.Content + "\n"
			continue
		}

		content := geminiContent{
			Parts: []geminiPart{},
		}

		switch msg.Role {
		case "user":
			content.Role = "user"
			content.Parts = append(content.Parts, geminiPart{Text: msg.Content})
		case "assistant":
			content.Role = "model"
			if msg.Content != "" {
				content.Parts = append(content.Parts, geminiPart{Text: msg.Content})
			}
			for _, tc := range msg.ToolCalls {
				var args map[string]interface{}
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
					args = map[string]interface{}{}
				}
				content.Parts = append(content.Parts, geminiPart{
					ThoughtSignature: tc.ThoughtSignature,
					FunctionCall: &geminiFunctionCall{
						Name: tc.Function.Name,
						Args: args,
					},
				})
			}
		case "tool":
			content.Role = "function"
			var responseObj map[string]interface{}
			if err := json.Unmarshal([]byte(msg.Content), &responseObj); err != nil {
				// If not valid JSON, wrap it
				responseObj = map[string]interface{}{"output": msg.Content}
			}
			content.Parts = append(content.Parts, geminiPart{
				FunctionResponse: &geminiFunctionResponse{
					Name:     msg.ToolCallID, // Gemini maps response using function name
					Response: responseObj,
				},
			})
		}

		geminiReq.Contents = append(geminiReq.Contents, content)
	}

	if systemText != "" {
		geminiReq.SystemInstruction = &geminiInstruction{
			Parts: []geminiPart{{Text: systemText}},
		}
	}

	// 2. Map generation config
	geminiReq.GenerationConfig = &geminiGenConfig{
		Temperature: &req.Temperature,
	}
	if req.MaxTokens > 0 {
		geminiReq.GenerationConfig.MaxOutputTokens = &req.MaxTokens
	}

	// 3. Map tools
	if len(req.Tools) > 0 {
		gTool := geminiTool{}
		for _, t := range req.Tools {
			var params map[string]interface{}
			if len(t.Function.Parameters) > 0 {
				_ = json.Unmarshal(t.Function.Parameters, &params)
			}
			gTool.FunctionDeclarations = append(gTool.FunctionDeclarations, geminiFunctionDeclaration{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  params,
			})
		}
		geminiReq.Tools = []geminiTool{gTool}
	}

	// 4. Send request
	reqBody, err := json.Marshal(geminiReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal Gemini request: %w", err)
	}

	// req.Model overrides the provider's configured model for this call only,
	// so a single long-lived provider can still serve per-request model
	// selection (used by cmd/llm-proxy).
	model := p.model
	if req.Model != "" {
		model = req.Model
	}

	url := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s", geminiAPIBaseURL, model, p.apiKey)
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create http request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("gemini api returned status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var geminiResp geminiResponse
	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		return nil, fmt.Errorf("failed to decode gemini response: %w", err)
	}

	// 5. Parse response
	chatResp := &ChatResponse{}
	if len(geminiResp.Candidates) > 0 {
		candidate := geminiResp.Candidates[0]
		for _, part := range candidate.Content.Parts {
			if part.Text != "" {
				chatResp.Content += part.Text
			}
			if part.FunctionCall != nil {
				tc := ToolCall{}
				tc.ID = part.FunctionCall.Name
				tc.Type = "function"
				tc.ThoughtSignature = part.ThoughtSignature
				tc.Function.Name = part.FunctionCall.Name
				argsBytes, _ := json.Marshal(part.FunctionCall.Args)
				tc.Function.Arguments = string(argsBytes)
				chatResp.ToolCalls = append(chatResp.ToolCalls, tc)
			}
		}
	}

	return chatResp, nil
}

// Gemini specific structures
type geminiRequest struct {
	Contents          []geminiContent    `json:"contents"`
	Tools             []geminiTool       `json:"tools,omitempty"`
	SystemInstruction *geminiInstruction `json:"systemInstruction,omitempty"`
	GenerationConfig  *geminiGenConfig   `json:"generationConfig,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role"` // "user", "model", "function"
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	Name string                 `json:"name"`
	Args map[string]interface{} `json:"args"`
}

type geminiFunctionResponse struct {
	Name     string                 `json:"name"`
	Response map[string]interface{} `json:"response"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDeclaration `json:"functionDeclarations"`
}

type geminiFunctionDeclaration struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Parameters  map[string]interface{} `json:"parameters,omitempty"`
}

type geminiInstruction struct {
	Parts []geminiPart `json:"parts"`
}

type geminiGenConfig struct {
	Temperature     *float64 `json:"temperature,omitempty"`
	MaxOutputTokens *int     `json:"maxOutputTokens,omitempty"`
}

type geminiResponse struct {
	Candidates []geminiCandidate `json:"candidates"`
}

type geminiCandidate struct {
	Content geminiContent `json:"content"`
}
