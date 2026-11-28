package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

// TypeSafeProvider calls `POST /v1/systemone` (`typesafe` / `jev`) using TYPESAFE_API_KEY.
type TypeSafeProvider struct {
	BaseURL string
	APIKey  string
	Model   string
	PHIMode bool
	Client  *http.Client
}

func NewTypeSafeProvider(baseURL, apiKey, model string, phiMode bool) *TypeSafeProvider {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.typesafe.ai"
	}
	if strings.TrimSpace(apiKey) == "" {
		apiKey = ResolveAPIKey("TYPESAFE_API_KEY")
	}
	if strings.TrimSpace(model) == "" {
		model = envModelOr("jev-latest")
	}
	return &TypeSafeProvider{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		PHIMode: phiMode,
		Client:  newHTTPClient(),
	}
}

func (p *TypeSafeProvider) Chat(ctx context.Context, prefix compact.PrefixHeader, msgs []compact.Message, _ int) (Response, error) {
	if p.PHIMode {
		return Response{}, &policy.ViolationError{
			Reason: "PHI mode prohibits cloud TypeSafeProvider",
		}
	}
	if strings.TrimSpace(p.APIKey) == "" {
		return Response{}, fmt.Errorf("TYPESAFE_API_KEY is not set in the environment (or the optional Nexus token file ~/.config/nexus/tokens.env)")
	}

	stateParts := []string{prefix.RenderSystemBlock()}
	latestInstruction := ""
	for _, m := range msgs {
		stateParts = append(stateParts, fmt.Sprintf("[%s]\n%s", m.Role, m.Content))
		if m.Role == "user" && strings.TrimSpace(m.Content) != "" {
			latestInstruction = strings.TrimSpace(m.Content)
		}
	}

	questions := map[string]any{
		"q1": map[string]any{
			"type":         "noul",
			"instructions": latestInstruction,
		},
	}
	if strings.HasPrefix(latestInstruction, "{") {
		var parsedQ map[string]any
		if json.Unmarshal([]byte(latestInstruction), &parsedQ) == nil && len(parsedQ) > 0 {
			if _, hasType := parsedQ["type"]; hasType {
				questions = map[string]any{"q1": parsedQ}
			} else {
				questions = parsedQ
			}
		}
	}

	payload := map[string]any{
		"state": map[string]any{
			"context": strings.Join(stateParts, "\n\n"),
		},
		"model":     p.Model,
		"questions": questions,
	}
	headers := map[string]string{
		"Authorization": "Bearer " + p.APIKey,
	}

	body, err := doJSONPost(ctx, p.Client, p.BaseURL+"/v1/systemone", headers, payload, p.APIKey)
	if err != nil {
		return Response{}, err
	}

	var parsed struct {
		Answers any `json:"answers"`
		Usage   struct {
			InputTokens int `json:"input_tokens"`
			OutTokens   int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Response{}, fmt.Errorf("typesafe response decode error: %w", err)
	}
	ansBytes, _ := json.Marshal(parsed.Answers)
	promptToks := parsed.Usage.InputTokens
	if promptToks <= 0 {
		promptToks = compact.EstimateTotalTokens(prefix, msgs)
	}
	return Response{
		Content:       string(ansBytes),
		StopReason:    StopEndTurn,
		RawStopReason: "stop",
		PromptTokens:  promptToks,
		OutputTokens:  parsed.Usage.OutTokens,
		Model:         p.Model,
		Provider:      "typesafe",
	}, nil
}
