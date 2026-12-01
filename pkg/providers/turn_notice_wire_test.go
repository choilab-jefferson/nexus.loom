package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
)

func TestUserMessageAfterToolResultMergesIntoSingleUserTurn(t *testing.T) {
	msgs := []compact.Message{
		{Role: "user", Content: "start task"},
		{
			Role: "assistant",
			ToolCalls: []compact.ToolCall{
				{ID: "call-1", Name: "list_dir", Arguments: map[string]any{"path": "."}},
			},
		},
		{Role: "tool", ToolName: "list_dir", ToolCallID: "call-1", Content: "a.txt\n"},
		{Role: "user", Content: "[loom: 2 turns remain of 5. Finish the required steps; put your final answer in the last turn.]"},
	}

	t.Run("gemini", func(t *testing.T) {
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"ok"}]}}]}`))
		}))
		defer srv.Close()

		p := NewGeminiProvider(srv.URL, "test-key", "gemini-3.8-flash", false)
		if _, err := p.Chat(context.Background(), compact.PrefixHeader{SystemPrompt: "sys"}, msgs, 64); err != nil {
			t.Fatalf("GeminiProvider.Chat: %v", err)
		}
		contents, _ := body["contents"].([]any)
		if len(contents) != 3 {
			t.Fatalf("gemini contents len = %d, want 3 (strict user->model->user alternation): %v", len(contents), contents)
		}
		roles := []string{
			contents[0].(map[string]any)["role"].(string),
			contents[1].(map[string]any)["role"].(string),
			contents[2].(map[string]any)["role"].(string),
		}
		if roles[0] != "user" || roles[1] != "model" || roles[2] != "user" {
			t.Fatalf("gemini roles = %v, want [user model user]", roles)
		}
		lastParts := contents[2].(map[string]any)["parts"].([]any)
		if len(lastParts) != 2 {
			t.Fatalf("gemini merged user parts = %d, want 2 (functionResponse + notice)", len(lastParts))
		}
		rawLast, _ := json.Marshal(lastParts)
		if !strings.Contains(string(rawLast), "functionResponse") || !strings.Contains(string(rawLast), "2 turns remain of 5") {
			t.Fatalf("gemini last user parts missing functionResponse or notice: %s", rawLast)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}`))
		}))
		defer srv.Close()

		p := NewAnthropicProvider(srv.URL, "test-key", "claude-sonnet-5-5", false)
		if _, err := p.Chat(context.Background(), compact.PrefixHeader{SystemPrompt: "sys"}, msgs, 64); err != nil {
			t.Fatalf("AnthropicProvider.Chat: %v", err)
		}
		wireMsgs, _ := body["messages"].([]any)
		if len(wireMsgs) != 3 {
			t.Fatalf("anthropic messages len = %d, want 3 (strict user->assistant->user alternation): %v", len(wireMsgs), wireMsgs)
		}
		roles := []string{
			wireMsgs[0].(map[string]any)["role"].(string),
			wireMsgs[1].(map[string]any)["role"].(string),
			wireMsgs[2].(map[string]any)["role"].(string),
		}
		if roles[0] != "user" || roles[1] != "assistant" || roles[2] != "user" {
			t.Fatalf("anthropic roles = %v, want [user assistant user]", roles)
		}
		lastBlocks := wireMsgs[2].(map[string]any)["content"].([]any)
		if len(lastBlocks) != 2 {
			t.Fatalf("anthropic merged user blocks = %d, want 2 (tool_result + notice)", len(lastBlocks))
		}
		rawLast, _ := json.Marshal(lastBlocks)
		if !strings.Contains(string(rawLast), "tool_result") || !strings.Contains(string(rawLast), "2 turns remain of 5") {
			t.Fatalf("anthropic last user blocks missing tool_result or notice: %s", rawLast)
		}
	})
}
