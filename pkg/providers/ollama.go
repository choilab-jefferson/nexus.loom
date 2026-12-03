package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/tools"
)

// OllamaProvider calls a local Ollama instance (`POST /api/chat`) with fixed num_ctx=32768 and keep_alive=-1.
// num_predict defaults to OllamaNumCtx (not DefaultMaxOutputTokens, which thinking tokens would exhaust).
// Ollama reports no separate thinking-token count: eval_count (OutputTokens) already includes thinking.
type OllamaProvider struct {
	BaseURL string
	Model   string
	PHIMode bool
	Client  *http.Client
}

func NewOllamaProvider(baseURL, model string, phiMode bool) *OllamaProvider {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = os.Getenv("OLLAMA_HOST")
		if baseURL == "" {
			baseURL = "http://127.0.0.1:11434"
		}
	}
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		baseURL = "http://" + baseURL
	}
	if strings.TrimSpace(model) == "" {
		model = strings.TrimSpace(os.Getenv("LOOM_MODEL"))
		if model == "" {
			model = DefaultOllamaModel(runtime.GOOS)
		}
	}
	return &OllamaProvider{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Model:   model,
		PHIMode: phiMode,
		Client:  newOllamaHTTPClient(),
	}
}

func (p *OllamaProvider) Chat(ctx context.Context, prefix compact.PrefixHeader, msgs []compact.Message, maxTokens int) (Response, error) {
	if p.PHIMode && !IsLocalEndpoint(p.BaseURL) {
		return Response{}, &policy.ViolationError{
			Reason: fmt.Sprintf("PHI mode prohibits non-local Ollama endpoint %q", p.BaseURL),
		}
	}
	var wireMsgs []map[string]any
	wireMsgs = append(wireMsgs, map[string]any{
		"role":    "system",
		"content": prefix.RenderSystemBlock(),
	})
	for _, m := range msgs {
		entry := map[string]any{
			"role":    m.Role,
			"content": m.Content,
		}
		if len(m.ToolCalls) > 0 {
			var tcs []map[string]any
			for _, tc := range m.ToolCalls {
				tcs = append(tcs, map[string]any{
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": tc.Arguments,
					},
				})
			}
			entry["tool_calls"] = tcs
		}
		wireMsgs = append(wireMsgs, entry)
	}

	var wireTools []map[string]any
	for _, s := range tools.ParseSchemasJSON(prefix.ToolSchemasJSON) {
		wireTools = append(wireTools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        s.Name,
				"description": s.Description,
				"parameters":  s.Parameters,
			},
		})
	}

	// num_predict counts thinking tokens, so the generic 8192 default would starve the answer of
	// a thinking model: with no cap given it is the context size, which still bounds a runaway.
	if maxTokens <= 0 {
		maxTokens = OllamaNumCtx
	}
	options := map[string]any{
		"num_ctx":     OllamaNumCtx,
		"num_predict": maxTokens,
		"temperature": 0.0,
	}
	payload := map[string]any{
		"model":      p.Model,
		"messages":   wireMsgs,
		"tools":      wireTools,
		"stream":     false,
		"keep_alive": -1,
		"options":    options,
	}

	body, err := doJSONPost(ctx, p.Client, p.BaseURL+"/api/chat", nil, payload, "")
	if err != nil {
		if strings.Contains(err.Error(), "connection refused") {
			return Response{}, fmt.Errorf("ollama not reachable at %s (start it with `ollama serve`, set OLLAMA_HOST, or pick another --provider such as anthropic or mock): %w", p.BaseURL, err)
		}
		return Response{}, tagModelErr(err, "ollama", p.Model)
	}

	var parsed struct {
		Model      string `json:"model"`
		DoneReason string `json:"done_reason"`
		Message    struct {
			Role      string `json:"role"`
			Content   string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		PromptEvalCount int `json:"prompt_eval_count"`
		EvalCount       int `json:"eval_count"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Response{}, fmt.Errorf("ollama response decode error: %w", err)
	}

	var tcs []compact.ToolCall
	for i, tc := range parsed.Message.ToolCalls {
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		tcs = append(tcs, compact.ToolCall{
			ID:        id,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	rawStop := parsed.DoneReason
	if rawStop == "" {
		rawStop = "stop"
	}
	return Response{
		Content:         parsed.Message.Content,
		ToolCalls:       tcs,
		StopReason:      NormalizeStopReason(rawStop, tcs),
		RawStopReason:   rawStop,
		PromptTokens:    compact.EstimateTotalTokens(prefix, msgs),
		PromptEvalCount: parsed.PromptEvalCount,
		OutputTokens:    parsed.EvalCount,
		Model:           p.Model,
		Provider:        "ollama",
	}, nil
}
