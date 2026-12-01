package providers

import (
	"context"
	"sync"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
)

// ScriptedMockProvider implements the deterministic replay transport for unit and CI gate tests.
type ScriptedMockProvider struct {
	mu           sync.Mutex
	Responses    []Response
	RecordedHash []string
	RecordedMsgs [][]compact.Message
	idx          int
}

func NewScriptedMockProvider(responses ...Response) *ScriptedMockProvider {
	return &ScriptedMockProvider{
		Responses: responses,
	}
}

func (m *ScriptedMockProvider) Chat(_ context.Context, prefix compact.PrefixHeader, msgs []compact.Message, _ int) (Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.RecordedHash = append(m.RecordedHash, prefix.PrefixHash())
	cloned := make([]compact.Message, len(msgs))
	copy(cloned, msgs)
	m.RecordedMsgs = append(m.RecordedMsgs, cloned)

	if m.idx >= len(m.Responses) {
		return Response{
			Content:       "done",
			StopReason:    StopEndTurn,
			RawStopReason: "stop",
			PromptTokens:  compact.EstimateTotalTokens(prefix, msgs),
			Model:         "mock-model",
			Provider:      "mock",
		}, nil
	}
	resp := m.Responses[m.idx]
	m.idx++
	if resp.StopReason == "" {
		resp.StopReason = NormalizeStopReason(resp.RawStopReason, resp.ToolCalls)
	}
	if resp.PromptTokens == 0 {
		resp.PromptTokens = compact.EstimateTotalTokens(prefix, msgs)
	}
	if resp.Provider == "" {
		resp.Provider = "mock"
	}
	if resp.Model == "" {
		resp.Model = "mock-model"
	}
	return resp, nil
}
