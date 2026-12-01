package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/tools"
)

// GeminiProvider calls the Gemini `generateContent` endpoint with `x-goog-api-key` header and functionDeclarations.
type GeminiProvider struct {
	BaseURL string
	APIKey  string
	Model   string
	PHIMode bool
	Client  *http.Client
}

func NewGeminiProvider(baseURL, apiKey, model string, phiMode bool) *GeminiProvider {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://generativelanguage.googleapis.com"
	}
	if strings.TrimSpace(apiKey) == "" {
		apiKey = ResolveAPIKey("GEMINI_API_KEY", "GOOGLE_API_KEY", "NEXUS_GEMINI_API_KEY")
	}
	if strings.TrimSpace(model) == "" {
		model = envModelOr("gemini-3.8-flash")
	}
	return &GeminiProvider{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		PHIMode: phiMode,
		Client:  newHTTPClient(),
	}
}

func (p *GeminiProvider) Chat(ctx context.Context, prefix compact.PrefixHeader, msgs []compact.Message, maxTokens int) (Response, error) {
	if p.PHIMode {
		return Response{}, &policy.ViolationError{
			Reason: "PHI mode prohibits cloud GeminiProvider",
		}
	}
	if strings.TrimSpace(p.APIKey) == "" {
		return Response{}, fmt.Errorf("GEMINI_API_KEY, GOOGLE_API_KEY or NEXUS_GEMINI_API_KEY is not set in the environment (or the optional Nexus token file ~/.config/nexus/tokens.env)")
	}
	cleanModel := strings.TrimPrefix(p.Model, "models/")
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", p.BaseURL, cleanModel)
	return doGeminiGenerateContent(ctx, p.Client, endpoint, p.APIKey, cleanModel, "gemini", prefix, msgs, maxTokens)
}

// GoogleAgentPlatformProvider calls Vertex AI / Google Agent Platform (`publishers/google/models/...:generateContent`).
type GoogleAgentPlatformProvider struct {
	BaseURL  string
	APIKey   string
	Project  string
	Location string
	Model    string
	PHIMode  bool
	Client   *http.Client
}

func NewGoogleAgentPlatformProvider(baseURL, apiKey, model string, phiMode bool) *GoogleAgentPlatformProvider {
	if strings.TrimSpace(apiKey) == "" {
		apiKey = ResolveAPIKey("NEXUS_GOOGLE_AGENT_API_KEY")
	}
	if strings.TrimSpace(model) == "" {
		model = envModelOr("gemini-3.8-flash")
	}
	proj, loc := resolveGAPProjectAndLocation()
	return &GoogleAgentPlatformProvider{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		APIKey:   apiKey,
		Project:  proj,
		Location: loc,
		Model:    model,
		PHIMode:  phiMode,
		Client:   newHTTPClient(),
	}
}

func resolveGAPProjectAndLocation() (string, string) {
	proj := strings.TrimSpace(os.Getenv("NEXUS_GCP_PROJECT"))
	loc := strings.TrimSpace(os.Getenv("NEXUS_GCP_LOCATION"))

	cfgPath := strings.TrimSpace(os.Getenv("NEXUS_GAP_CREDIT_CONFIG"))
	if cfgPath == "" {
		cfgDir := strings.TrimSpace(os.Getenv("NEXUS_CONFIG_HOME"))
		if cfgDir == "" {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				cfgDir = filepath.Join(home, ".config", "nexus")
			}
		}
		if cfgDir != "" {
			cfgPath = filepath.Join(cfgDir, "google-agent-platform-credit.json")
		}
	}
	if cfgPath != "" {
		if data, err := os.ReadFile(cfgPath); err == nil {
			var parsed struct {
				Project   string `json:"project"`
				ProjectID string `json:"project_id"`
				Location  string `json:"location"`
			}
			if json.Unmarshal(data, &parsed) == nil {
				if proj == "" {
					if parsed.Project != "" {
						proj = parsed.Project
					} else {
						proj = parsed.ProjectID
					}
				}
				if loc == "" && parsed.Location != "" {
					loc = parsed.Location
				}
			}
		}
	}
	if loc == "" {
		loc = "global"
	}
	return proj, loc
}

// EndpointURL builds the Google Agent Platform generateContent URL.
func (p *GoogleAgentPlatformProvider) EndpointURL() (string, error) {
	proj := p.Project
	loc := p.Location
	if proj == "" || loc == "" {
		rProj, rLoc := resolveGAPProjectAndLocation()
		if proj == "" {
			proj = rProj
		}
		if loc == "" {
			loc = rLoc
		}
	}
	if proj == "" {
		return "", fmt.Errorf("Google Agent Platform project is not configured: set NEXUS_GCP_PROJECT (and optionally NEXUS_GCP_LOCATION), or provide a JSON file {project, location} via NEXUS_GAP_CREDIT_CONFIG or $NEXUS_CONFIG_HOME/google-agent-platform-credit.json")
	}
	cleanModel := strings.TrimPrefix(p.Model, "models/")
	if p.BaseURL != "" {
		return fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:generateContent",
			p.BaseURL, proj, loc, cleanModel), nil
	}
	var host string
	switch loc {
	case "global":
		host = "aiplatform.googleapis.com"
	case "us", "eu":
		host = fmt.Sprintf("aiplatform.%s.rep.googleapis.com", loc)
	default:
		host = fmt.Sprintf("%s-aiplatform.googleapis.com", loc)
	}
	return fmt.Sprintf("https://%s/v1/projects/%s/locations/%s/publishers/google/models/%s:generateContent",
		host, proj, loc, cleanModel), nil
}

func (p *GoogleAgentPlatformProvider) Chat(ctx context.Context, prefix compact.PrefixHeader, msgs []compact.Message, maxTokens int) (Response, error) {
	if p.PHIMode {
		return Response{}, &policy.ViolationError{
			Reason: "PHI mode prohibits cloud GoogleAgentPlatformProvider",
		}
	}
	if strings.TrimSpace(p.APIKey) == "" {
		return Response{}, fmt.Errorf("NEXUS_GOOGLE_AGENT_API_KEY is not set in the environment (or the optional Nexus token file ~/.config/nexus/tokens.env)")
	}
	endpoint, err := p.EndpointURL()
	if err != nil {
		return Response{}, err
	}
	cleanModel := strings.TrimPrefix(p.Model, "models/")
	return doGeminiGenerateContent(ctx, p.Client, endpoint, p.APIKey, cleanModel, "google-agent-platform", prefix, msgs, maxTokens)
}

func doGeminiGenerateContent(
	ctx context.Context,
	client *http.Client,
	endpoint, apiKey, model, providerName string,
	prefix compact.PrefixHeader,
	msgs []compact.Message,
	maxTokens int,
) (Response, error) {
	if maxTokens <= 0 {
		maxTokens = DefaultMaxOutputTokens
	}

	var contents []map[string]any
	for _, m := range msgs {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			var parts []map[string]any
			if strings.TrimSpace(m.Content) != "" {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				args := tc.Arguments
				if args == nil {
					args = map[string]any{}
				}
				part := map[string]any{
					"functionCall": map[string]any{
						"name": tc.Name,
						"args": args,
					},
				}
				if tc.ThoughtSignature != "" {
					part["thoughtSignature"] = tc.ThoughtSignature
				}
				parts = append(parts, part)
			}
			contents = append(contents, map[string]any{
				"role":  "model",
				"parts": parts,
			})
			continue
		}
		if m.Role == "tool" {
			tName := m.ToolName
			if tName == "" {
				tName = m.Name
			}
			frPart := map[string]any{
				"functionResponse": map[string]any{
					"name": tName,
					"response": map[string]any{
						"result": m.Content,
					},
				},
			}
			if len(contents) > 0 && contents[len(contents)-1]["role"] == "user" {
				if prevParts, ok := contents[len(contents)-1]["parts"].([]map[string]any); ok && len(prevParts) > 0 {
					if _, isFR := prevParts[0]["functionResponse"]; isFR {
						contents[len(contents)-1]["parts"] = append(prevParts, frPart)
						continue
					}
				}
			}
			contents = append(contents, map[string]any{
				"role":  "user",
				"parts": []map[string]any{frPart},
			})
			continue
		}
		role := "user"
		if m.Role == "assistant" {
			role = "model"
		}
		if role == "user" && len(contents) > 0 && contents[len(contents)-1]["role"] == "user" {
			if prevParts, ok := contents[len(contents)-1]["parts"].([]map[string]any); ok {
				contents[len(contents)-1]["parts"] = append(prevParts, map[string]any{"text": m.Content})
				continue
			}
		}
		contents = append(contents, map[string]any{
			"role": role,
			"parts": []map[string]any{
				{"text": m.Content},
			},
		})
	}

	var fnDecls []map[string]any
	for _, s := range tools.ParseSchemasJSON(prefix.ToolSchemasJSON) {
		fnDecls = append(fnDecls, map[string]any{
			"name":        s.Name,
			"description": s.Description,
			"parameters":  s.Parameters,
		})
	}

	genCfg := map[string]any{
		"maxOutputTokens": maxTokens,
		"temperature":     0.0,
	}
	if strings.HasPrefix(model, "gemini-4") {
		genCfg["thinkingConfig"] = map[string]any{
			"thinkingLevel": "low",
		}
	}
	// LOOM_GENERATION_CONFIG: a JSON object merged into generationConfig (model-card sampling and thinking settings,
	// e.g. {"temperature":1.0,"topP":0.95,"topK":64,"thinkingConfig":{"includeThoughts":true}}); absent = unchanged.
	for k, v := range envJSONObject("LOOM_GENERATION_CONFIG") {
		genCfg[k] = v
	}

	payload := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]any{
				{"text": prefix.RenderSystemBlock()},
			},
		},
		"contents": contents,
		"tools": []map[string]any{
			{"functionDeclarations": fnDecls},
		},
		"generationConfig": genCfg,
	}

	headers := map[string]string{
		"x-goog-api-key": apiKey,
	}
	body, err := doJSONPost(ctx, client, endpoint, headers, payload, apiKey)
	if err != nil {
		return Response{}, tagModelErr(err, providerName, model)
	}

	var parsed struct {
		Candidates []struct {
			FinishReason string `json:"finishReason"`
			Content      struct {
				Parts []struct {
					Text             string `json:"text"`
					Thought          bool   `json:"thought"`
					ThoughtSignature string `json:"thoughtSignature"`
					FunctionCall     *struct {
						Name string         `json:"name"`
						Args map[string]any `json:"args"`
					} `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount int `json:"promptTokenCount"`
			CandTokens       int `json:"candidatesTokenCount"`
			CachedTokens     int `json:"cachedContentTokenCount"`
			ThoughtsTokens   int `json:"thoughtsTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Response{}, fmt.Errorf("%s response decode error: %w", providerName, err)
	}
	if len(parsed.Candidates) == 0 {
		return Response{}, fmt.Errorf("%s response contained no candidates", providerName)
	}

	cand := parsed.Candidates[0]
	var texts []string
	var tcs []compact.ToolCall
	for i, part := range cand.Content.Parts {
		if part.Thought {
			continue
		}
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
		if part.FunctionCall != nil {
			tcs = append(tcs, compact.ToolCall{
				ID:               fmt.Sprintf("call_%d", i+1),
				Name:             part.FunctionCall.Name,
				Arguments:        part.FunctionCall.Args,
				ThoughtSignature: part.ThoughtSignature,
			})
		}
	}
	promptToks := parsed.UsageMetadata.PromptTokenCount
	if promptToks <= 0 {
		promptToks = compact.EstimateTotalTokens(prefix, msgs)
	}
	// Gemini reports thinking separately: candidatesTokenCount EXCLUDES
	// thoughtsTokenCount (totalTokenCount = prompt + candidates + thoughts), yet
	// thoughts are billed at the output rate. Fold them into OutputTokens so that
	// OutputTokens is the billed output for every provider and ReasoningTokens is
	// always a subset of it (as for OpenAI-compatible providers).
	thoughts := parsed.UsageMetadata.ThoughtsTokens
	return Response{
		Content:         strings.Join(texts, "\n"),
		ToolCalls:       tcs,
		StopReason:      geminiStopReason(cand.FinishReason, tcs, strings.Join(texts, "\n")),
		RawStopReason:   cand.FinishReason,
		PromptTokens:    promptToks,
		OutputTokens:    parsed.UsageMetadata.CandTokens + thoughts,
		CacheReadTokens: parsed.UsageMetadata.CachedTokens,
		ReasoningTokens: thoughts,
		Model:           model,
		Provider:        providerName,
	}, nil
}
