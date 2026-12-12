package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
)

const reasoningResp = `{"choices":[{"finish_reason":"tool_calls","message":{"content":"","reasoning_content":"plan: read all stages","tool_calls":[{"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}],"usage":{"prompt_tokens":11}}`

// toServer sends every request to srv whatever host the URL names, so a provider can be given
// a cloud base URL (not self-hosted) while the test still captures its request.
type toServer struct{ srv *httptest.Server }

func (t toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	u, _ := url.Parse(t.srv.URL)
	r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
	return http.DefaultTransport.RoundTrip(r)
}

func historyWithReasoning() []compact.Message {
	return []compact.Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", Content: "", Reasoning: "earlier plan", ToolCalls: []compact.ToolCall{{ID: "c0", Name: "read_file", Arguments: map[string]any{"path": "x"}}}},
		{Role: "tool", Content: "1: x", ToolCallID: "c0", ToolName: "read_file"},
	}
}

func TestOpenAISelfHostedSamplingAndReasoning(t *testing.T) {
	t.Setenv("LOOM_EXTRA_BODY", "")
	var path string
	var hdr http.Header
	var body map[string]any
	srv := capture(t, reasoningResp, &path, &hdr, &body)
	resp, err := NewOpenAIProvider(srv.URL, "k", "qwen3.8-27b-fp8", false).Chat(context.Background(), wirePrefix, historyWithReasoning(), 300)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := body["temperature"]; ok {
		t.Fatalf("self-hosted request must leave sampling to the server: %v", body)
	}
	msgs := body["messages"].([]any)
	if got := msgs[2].(map[string]any)["reasoning_content"]; got != "earlier plan" {
		t.Fatalf("assistant reasoning must be resent to a self-hosted server, got %v", msgs[2])
	}
	if _, ok := msgs[1].(map[string]any)["reasoning_content"]; ok {
		t.Fatalf("only assistant messages carry reasoning: %v", msgs[1])
	}
	if resp.Reasoning != "plan: read all stages" {
		t.Fatalf("reasoning_content not parsed: %+v", resp)
	}
}

func TestOpenAIParsesReasoningField(t *testing.T) {
	var path string
	var hdr http.Header
	var body map[string]any
	srv := capture(t, `{"choices":[{"finish_reason":"stop","message":{"content":"done","reasoning":"vllm style"}}]}`, &path, &hdr, &body)
	resp, err := NewOpenAIProvider(srv.URL, "k", "m", false).Chat(context.Background(), wirePrefix, wireMsgs, 300)
	if err != nil || resp.Reasoning != "vllm style" {
		t.Fatalf("%v %+v", err, resp)
	}
}

func TestOpenAICloudKeepsGreedyTemperature(t *testing.T) {
	t.Setenv("LOOM_EXTRA_BODY", "")
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_, _ = w.Write([]byte(reasoningResp))
	}))
	t.Cleanup(srv.Close)
	p := NewOpenAIProvider("https://api.example.com", "k", "gpt-4o", false)
	p.Client = &http.Client{Transport: toServer{srv}}
	resp, err := p.Chat(context.Background(), wirePrefix, historyWithReasoning(), 300)
	if err != nil {
		t.Fatal(err)
	}
	if body["temperature"] != float64(0) {
		t.Fatalf("cloud request keeps temperature 0: %v", body)
	}
	if _, ok := body["messages"].([]any)[2].(map[string]any)["reasoning_content"]; ok {
		t.Fatal("reasoning must not be sent to a cloud endpoint")
	}
	if resp.Reasoning != "" {
		t.Fatalf("cloud reasoning is not kept: %q", resp.Reasoning)
	}
}

func TestOpenAIExtraBodyOnPlainProvider(t *testing.T) {
	t.Setenv("LOOM_EXTRA_BODY", `{"temperature":0.6,"top_p":0.95}`)
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_, _ = w.Write([]byte(reasoningResp))
	}))
	t.Cleanup(srv.Close)
	p := NewOpenAIProvider("https://api.example.com", "k", "gpt-4o", false)
	p.Client = &http.Client{Transport: toServer{srv}}
	if _, err := p.Chat(context.Background(), wirePrefix, wireMsgs, 300); err != nil {
		t.Fatal(err)
	}
	if body["temperature"] != 0.6 || body["top_p"] != 0.95 {
		t.Fatalf("LOOM_EXTRA_BODY not applied: %v", body)
	}
}
