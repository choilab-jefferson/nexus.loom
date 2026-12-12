package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/tools"
)

// OpenAIProvider calls an OpenAI-compatible `/v1/chat/completions` endpoint.
type OpenAIProvider struct {
	BaseURL string
	APIKey  string
	Model   string
	PHIMode bool
	Client  *http.Client
	// Endpoint, when set, is the full chat-completions URL (e.g. Agent Platform's OpenAI-compatible MaaS endpoint);
	// AuthHeader names the header the key goes in ("" = Authorization: Bearer); ExtraBody is merged into the request
	// (model-card sampling/thinking; when set, no default temperature is forced); Name labels the provider.
	Endpoint   string
	AuthHeader string
	ExtraBody  map[string]any
	Name       string
}

// envJSONObject parses an environment variable holding a JSON object; nil when unset or not an object.
func envJSONObject(name string) map[string]any {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	return m
}

// NewGoogleAgentPlatformOpenAIProvider: Agent Platform's OpenAI-compatible endpoint for partner/open models on MaaS
// (e.g. openai/gpt-oss-120b-maas, deepseek-ai/deepseek-v4.1-flash-1017-maas), with the Agent Platform API key in
// x-goog-api-key and the project/location of NEXUS_GCP_PROJECT / NEXUS_GCP_LOCATION. LOOM_EXTRA_BODY (JSON object)
// carries the model card's sampling and reasoning settings.
func NewGoogleAgentPlatformOpenAIProvider(model string, phiMode bool) (*OpenAIProvider, error) {
	proj, loc := resolveGAPProjectAndLocation()
	if proj == "" {
		return nil, fmt.Errorf("Google Agent Platform project is not configured: set NEXUS_GCP_PROJECT (and NEXUS_GCP_LOCATION)")
	}
	if loc == "" {
		loc = "global"
	}
	host := fmt.Sprintf("%s-aiplatform.googleapis.com", loc)
	if loc == "global" {
		host = "aiplatform.googleapis.com"
	}
	p := &OpenAIProvider{
		BaseURL:    "https://" + host,
		APIKey:     ResolveAPIKey("NEXUS_GOOGLE_AGENT_API_KEY"),
		Model:      model,
		PHIMode:    phiMode,
		Client:     newHTTPClient(),
		Endpoint:   fmt.Sprintf("https://%s/v1/projects/%s/locations/%s/endpoints/openapi/chat/completions", host, proj, loc),
		AuthHeader: "x-goog-api-key",
		ExtraBody:  envJSONObject("LOOM_EXTRA_BODY"),
		Name:       "google-agent-platform-openai",
	}
	return p, nil
}

func NewOpenAIProvider(baseURL, apiKey, model string, phiMode bool) *OpenAIProvider {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = os.Getenv("OPENAI_BASE_URL")
		if baseURL == "" {
			baseURL = "https://api.openai.com"
		}
	}
	if strings.TrimSpace(apiKey) == "" {
		apiKey = ResolveAPIKey("OPENAI_API_KEY", "NEXUS_OPENAI_API_KEY", "LOOM_API_KEY")
	}
	if strings.TrimSpace(model) == "" {
		model = envModelOr("gpt-4o-mini")
	}
	return &OpenAIProvider{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		APIKey:    apiKey,
		Model:     model,
		PHIMode:   phiMode,
		Client:    newOpenAIHTTPClient(baseURL),
		ExtraBody: envJSONObject("LOOM_EXTRA_BODY"),
	}
}

// selfHosted reports whether p talks to a self-hosted server (loopback or private base URL, no
// fixed cloud Endpoint): sglang, vLLM, llama.cpp. Those get the model card's sampling defaults
// and have reasoning_content resent; cloud endpoints keep the previous request shape.
func (p *OpenAIProvider) selfHosted() bool {
	return p.Endpoint == "" && IsLocalEndpoint(p.BaseURL)
}

func (p *OpenAIProvider) Chat(ctx context.Context, prefix compact.PrefixHeader, msgs []compact.Message, maxTokens int) (Response, error) {
	if p.PHIMode && !IsLocalEndpoint(p.BaseURL) {
		return Response{}, &policy.ViolationError{
			Reason: fmt.Sprintf("PHI mode prohibits non-local OpenAI endpoint %q", p.BaseURL),
		}
	}
	if maxTokens <= 0 {
		maxTokens = DefaultMaxOutputTokens
	}

	var wireMsgs []map[string]any
	wireMsgs = append(wireMsgs, map[string]any{
		"role":    "system",
		"content": prefix.RenderSystemBlock(),
	})
	selfHosted := p.selfHosted()
	for _, m := range msgs {
		entry := map[string]any{
			"role":    m.Role,
			"content": m.Content,
		}
		// Thinking models' chat templates (Qwen3.x) re-render the reasoning of the assistant
		// turns since the last user message, so the model keeps its plan across tool calls.
		// Cloud APIs may refuse the field on input (DeepSeek), so only self-hosted servers get it.
		if selfHosted && m.Role == "assistant" && m.Reasoning != "" {
			entry["reasoning_content"] = m.Reasoning
		}
		if m.Role == "tool" && m.ToolCallID != "" {
			entry["tool_call_id"] = m.ToolCallID
		}
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			var tcs []map[string]any
			for _, tc := range m.ToolCalls {
				argBytes, _ := json.Marshal(tc.Arguments)
				tcs = append(tcs, map[string]any{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": string(argBytes),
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

	payload := map[string]any{
		"model":    p.Model,
		"messages": wireMsgs,
		"tools":    wireTools,
	}
	if isOpenAIReasoningModel(p.Model) {
		// Reasoning models reject max_tokens and any non-default temperature.
		payload["max_completion_tokens"] = maxTokens
	} else {
		payload["max_tokens"] = maxTokens
		// Self-hosted servers apply the model's generation_config (the model card's sampling);
		// greedy decoding degrades thinking models and makes them repeat.
		if p.ExtraBody == nil && !selfHosted {
			payload["temperature"] = 0.0
		}
	}
	for k, v := range p.ExtraBody {
		payload[k] = v
	}
	label := p.Name
	if label == "" {
		label = "openai"
	}
	headers := map[string]string{}
	if p.APIKey != "" {
		if p.AuthHeader != "" {
			headers[p.AuthHeader] = p.APIKey
		} else {
			headers["Authorization"] = "Bearer " + p.APIKey
		}
	}
	url := p.BaseURL + "/v1/chat/completions"
	if p.Endpoint != "" {
		url = p.Endpoint
	}

	body, err := doJSONPost(ctx, p.Client, url, headers, payload, p.APIKey)
	if err != nil {
		return Response{}, tagModelErr(err, label, p.Model)
	}

	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"` // sglang, vLLM < 0.10, DeepSeek
				Reasoning        string `json:"reasoning"`         // newer vLLM, OpenRouter
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			OutTokens           int `json:"completion_tokens"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Response{}, fmt.Errorf("openai response decode error: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return Response{}, fmt.Errorf("openai response contained no choices")
	}
	choice := parsed.Choices[0]
	var tcs []compact.ToolCall
	for i, tc := range choice.Message.ToolCalls {
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		tcs = append(tcs, compact.ToolCall{
			ID:        id,
			Name:      tc.Function.Name,
			Arguments: args,
		})
	}
	// Reasoning is kept only where it will be resent (self-hosted), so cloud runs carry no
	// unused thinking text in their context or estimates.
	var reasoning string
	if selfHosted {
		reasoning = choice.Message.ReasoningContent
		if reasoning == "" {
			reasoning = choice.Message.Reasoning
		}
	}
	return Response{
		Content:         choice.Message.Content,
		Reasoning:       reasoning,
		ToolCalls:       tcs,
		StopReason:      NormalizeStopReason(choice.FinishReason, tcs),
		RawStopReason:   choice.FinishReason,
		PromptTokens:    parsed.Usage.PromptTokens,
		OutputTokens:    parsed.Usage.OutTokens,
		CacheReadTokens: parsed.Usage.PromptTokensDetails.CachedTokens,
		ReasoningTokens: parsed.Usage.CompletionTokensDetails.ReasoningTokens,
		Model:           p.Model,
		Provider:        label,
	}, nil
}
