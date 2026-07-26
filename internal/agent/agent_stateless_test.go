package agent

import (
	"context"
	"database/sql"
	"testing"

	"github.com/mmjsmohit/amiable/internal/llm"
	_ "modernc.org/sqlite"
)

type capturingProvider struct {
	req llm.ChatRequest
}

type thoughtReplayProvider struct {
	t         *testing.T
	requests  int
	signature string
}

func (p *thoughtReplayProvider) ChatCompletion(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	p.requests++
	if p.requests == 1 {
		tc := llm.ToolCall{ID: "list_files", Type: "function", ThoughtSignature: p.signature}
		tc.Function.Name = "list_files"
		tc.Function.Arguments = `{}`
		return &llm.ChatResponse{ToolCalls: []llm.ToolCall{tc}}, nil
	}
	for _, msg := range req.Messages {
		if msg.Role == "assistant" && len(msg.ToolCalls) == 1 {
			if msg.ToolCalls[0].ThoughtSignature != p.signature {
				p.t.Fatalf("agent replayed thought signature %q, want %q", msg.ToolCalls[0].ThoughtSignature, p.signature)
			}
			return &llm.ChatResponse{Content: "done"}, nil
		}
	}
	p.t.Fatal("agent did not replay assistant tool call")
	return nil, nil
}

func TestRunAgentReplaysThoughtSignatureOnToolTurn(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE conversation_history (id TEXT PRIMARY KEY, project_id TEXT, type TEXT, "from" TEXT, contents TEXT, hidden INTEGER, tool_call TEXT, created_at DATETIME)`)
	if err != nil {
		t.Fatal(err)
	}
	provider := &thoughtReplayProvider{t: t, signature: "exact-thought-signature"}
	got, err := RunAgent(context.Background(), "p", "list files", db, provider, NewRegistry(t.TempDir(), nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != "done" {
		t.Fatalf("response = %q", got)
	}
}

func (p *capturingProvider) ChatCompletion(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	p.req = req
	return &llm.ChatResponse{Content: "AMIABLE_DEPLOY_SMOKE_OK"}, nil
}

func TestRunAgentStatelessOmitsToolsHistoryAndPersistence(t *testing.T) {
	provider := &capturingProvider{}
	got, err := RunAgentWithOptions(context.Background(), "deploy-smoke", "Return AMIABLE_DEPLOY_SMOKE_OK exactly.", nil, provider, nil, nil, RunOptions{Stateless: true})
	if err != nil {
		t.Fatal(err)
	}
	if got != "AMIABLE_DEPLOY_SMOKE_OK" {
		t.Fatalf("response = %q", got)
	}
	if len(provider.req.Tools) != 0 {
		t.Fatalf("stateless request exposed %d tools", len(provider.req.Tools))
	}
	if len(provider.req.Messages) != 2 || provider.req.Messages[1].Content != "Return AMIABLE_DEPLOY_SMOKE_OK exactly." {
		t.Fatalf("stateless messages = %#v", provider.req.Messages)
	}
}
