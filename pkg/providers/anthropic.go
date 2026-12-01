package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/tools"
)

// AnthropicProvider calls `POST https://api.anthropic.com/v1/messages` with ephemeral cache_control on the frozen prefix.
type AnthropicProvider struct {
	BaseURL string
	APIKey  string
	Model   string
	PHIMode bool
	Client  *http.Client
}

func NewAnthropicProvider(baseURL, apiKey, model string, phiMode bool) *AnthropicProvider {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.anthropic.com"
	}
	if strings.TrimSpace(apiKey) == "" {
		apiKey = ResolveAPIKey("ANTHROPIC_API_KEY", "NEXUS_ANTHROPIC_API_KEY")
	}
	if strings.TrimSpace(model) == "" {
		model = envModelOr("claude-sonnet-5-5")
	}
	return &AnthropicProvider{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		PHIMode: phiMode,
		Client:  newHTTPClient(),
	}
}

// markLastToolResultCacheable puts an ephemeral cache breakpoint on the last tool_result
// block, so the next turn reads the whole conversation up to here from cache instead of
// paying it as uncached input. The frozen prefix and tools keep their own breakpoints.
func markLastToolResultCacheable(wireMsgs []map[string]any) {
	for i := len(wireMsgs) - 1; i >= 0; i-- {
		blocks, ok := wireMsgs[i]["content"].([]map[string]any)
		if !ok {
			continue
		}
		for j := len(blocks) - 1; j >= 0; j-- {
			if blocks[j]["type"] == "tool_result" {
				blocks[j]["cache_control"] = map[string]any{"type": "ephemeral"}
				return
			}
		}
	}
}

func (p *AnthropicProvider) Chat(ctx context.Context, prefix compact.PrefixHeader, msgs []compact.Message, maxTokens int) (Response, error) {
	if p.PHIMode {
		return Response{}, &policy.ViolationError{
			Reason: "PHI mode prohibits cloud AnthropicProvider",
		}
	}
	if strings.TrimSpace(p.APIKey) == "" {
		return Response{}, fmt.Errorf("ANTHROPIC_API_KEY (or NEXUS_ANTHROPIC_API_KEY) is not set in the environment (or the optional Nexus token file ~/.config/nexus/tokens.env)")
	}
	if maxTokens <= 0 {
		maxTokens = DefaultMaxOutputTokens
	}

	systemBlocks := []map[string]any{
		{
			"type":          "text",
			"text":          prefix.RenderSystemBlock(),
			"cache_control": map[string]any{"type": "ephemeral"},
		},
	}

	var wireMsgs []map[string]any
	for _, m := range msgs {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			var blocks []map[string]any
			if strings.TrimSpace(m.Content) != "" {
				blocks = append(blocks, map[string]any{
					"type": "text",
					"text": m.Content,
				})
			}
			for _, tc := range m.ToolCalls {
				input := tc.Arguments
				if input == nil {
					input = map[string]any{}
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Name,
					"input": input,
				})
			}
			wireMsgs = append(wireMsgs, map[string]any{
				"role":    "assistant",
				"content": blocks,
			})
			continue
		}
		if m.Role == "tool" {
			trBlock := map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     m.Content,
			}
			// Merge consecutive tool results into a single user message per Anthropic wire format
			if len(wireMsgs) > 0 && wireMsgs[len(wireMsgs)-1]["role"] == "user" {
				if prevSlice, ok := wireMsgs[len(wireMsgs)-1]["content"].([]map[string]any); ok {
					wireMsgs[len(wireMsgs)-1]["content"] = append(prevSlice, trBlock)
					continue
				}
			}
			wireMsgs = append(wireMsgs, map[string]any{
				"role":    "user",
				"content": []map[string]any{trBlock},
			})
			continue
		}
		if m.Role == "user" && len(wireMsgs) > 0 && wireMsgs[len(wireMsgs)-1]["role"] == "user" {
			if prevSlice, ok := wireMsgs[len(wireMsgs)-1]["content"].([]map[string]any); ok {
				wireMsgs[len(wireMsgs)-1]["content"] = append(prevSlice, map[string]any{"type": "text", "text": m.Content})
				continue
			}
			if prevStr, ok := wireMsgs[len(wireMsgs)-1]["content"].(string); ok {
				wireMsgs[len(wireMsgs)-1]["content"] = prevStr + "\n\n" + m.Content
				continue
			}
		}
		wireMsgs = append(wireMsgs, map[string]any{
			"role":    m.Role,
			"content": m.Content,
		})
	}

	markLastToolResultCacheable(wireMsgs)

	var wireTools []map[string]any
	schemas := tools.ParseSchemasJSON(prefix.ToolSchemasJSON)
	for i, s := range schemas {
		t := map[string]any{
			"name":         s.Name,
			"description":  s.Description,
			"input_schema": s.Parameters,
		}
		if i == len(schemas)-1 {
			t["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		wireTools = append(wireTools, t)
	}

	payload := map[string]any{
		"model":      p.Model,
		"max_tokens": maxTokens,
		"system":     systemBlocks,
		"messages":   wireMsgs,
		"tools":      wireTools,
	}
	headers := map[string]string{
		"anthropic-version": "2023-06-01",
		"x-api-key":         p.APIKey,
	}

	body, err := doJSONPost(ctx, p.Client, p.BaseURL+"/v1/messages", headers, payload, p.APIKey)
	if err != nil {
		return Response{}, tagModelErr(err, "anthropic", p.Model)
	}

	var parsed struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens         int `json:"input_tokens"`
			OutTokens           int `json:"output_tokens"`
			CacheCreationTokens int `json:"cache_creation_input_tokens"`
			CacheReadTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Response{}, fmt.Errorf("anthropic response decode error: %w", err)
	}

	var textParts []string
	var tcs []compact.ToolCall
	for _, block := range parsed.Content {
		switch block.Type {
		case "text":
			textParts = append(textParts, block.Text)
		case "tool_use":
			tcs = append(tcs, compact.ToolCall{
				ID:        block.ID,
				Name:      block.Name,
				Arguments: block.Input,
			})
		}
	}
	return Response{
		Content:             strings.Join(textParts, "\n"),
		ToolCalls:           tcs,
		StopReason:          NormalizeStopReason(parsed.StopReason, tcs),
		RawStopReason:       parsed.StopReason,
		PromptTokens:        parsed.Usage.InputTokens,
		OutputTokens:        parsed.Usage.OutTokens,
		CacheCreationTokens: parsed.Usage.CacheCreationTokens,
		CacheReadTokens:     parsed.Usage.CacheReadTokens,
		Model:               p.Model,
		Provider:            "anthropic",
	}, nil
}
