package providers

import (
	"errors"
	"net/http"
	"strings"
)

// Identity exposes the resolved provider and model identifiers for per-model budget lookup.
type Identity interface {
	ProviderName() string
	ModelName() string
}

func (p *OllamaProvider) ProviderName() string { return "ollama" }
func (p *OllamaProvider) ModelName() string    { return p.Model }
func (p *OpenAIProvider) ProviderName() string {
	if p.Name != "" {
		return p.Name
	}
	return "openai"
}
func (p *OpenAIProvider) ModelName() string                 { return p.Model }
func (p *AnthropicProvider) ProviderName() string           { return "anthropic" }
func (p *AnthropicProvider) ModelName() string              { return p.Model }
func (p *GeminiProvider) ProviderName() string              { return "gemini" }
func (p *GeminiProvider) ModelName() string                 { return p.Model }
func (p *GoogleAgentPlatformProvider) ProviderName() string { return "google-agent-platform" }
func (p *GoogleAgentPlatformProvider) ModelName() string    { return p.Model }
func (p *TypeSafeProvider) ProviderName() string            { return "typesafe" }
func (p *TypeSafeProvider) ModelName() string               { return p.Model }

func (m *ScriptedMockProvider) ProviderName() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.Responses) > 0 && m.Responses[0].Provider != "" {
		return m.Responses[0].Provider
	}
	return "mock"
}

func (m *ScriptedMockProvider) ModelName() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.Responses) > 0 && m.Responses[0].Model != "" {
		return m.Responses[0].Model
	}
	return "mock-model"
}

// ContextOverflowError is returned when the provider rejects a request because the
// prompt exceeds the model's context window. The engine compacts once and retries once.
type ContextOverflowError struct {
	Status int
	Msg    string
}

func (e *ContextOverflowError) Error() string { return e.Msg }

// IsContextOverflow reports whether err is or wraps a *ContextOverflowError.
func IsContextOverflow(err error) bool {
	var o *ContextOverflowError
	return errors.As(err, &o)
}

func isContextOverflow(status int, body []byte) bool {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
	default:
		return false
	}
	b := strings.ToLower(string(body))
	for _, k := range []string{
		"context_length_exceeded",
		"maximum context length",
		"prompt is too long",
		"input token count",
		"exceeds the maximum number of tokens",
		"exceeds the context window",
		"context window",
		"too many tokens",
		"token limit",
		"request too large",
		"payload too large",
	} {
		if strings.Contains(b, k) {
			return true
		}
	}
	return false
}
