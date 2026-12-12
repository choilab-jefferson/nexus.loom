package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
)

var (
	wirePrefix = compact.PrefixHeader{SystemPrompt: "sys"}
	wireMsgs   = []compact.Message{{Role: "user", Content: "hi"}}
)

func fastRetries(t *testing.T) {
	t.Helper()
	old := retryBaseDelay
	retryBaseDelay = time.Millisecond
	t.Cleanup(func() { retryBaseDelay = old })
}

func TestRetry429HonorsRetryAfterThen200(t *testing.T) {
	fastRetries(t)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	start := time.Now()
	body, err := doJSONPost(context.Background(), srv.Client(), srv.URL, nil, map[string]any{}, "")
	if err != nil {
		t.Fatalf("expected success after retry: %v", err)
	}
	if string(body) != `{"ok":true}` || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("body=%q calls=%d", body, calls)
	}
	if el := time.Since(start); el < 900*time.Millisecond {
		t.Fatalf("Retry-After not honored, elapsed %v", el)
	}
}

func TestRetry5xxExhaustsAndNoRetryOn4xx(t *testing.T) {
	fastRetries(t)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	if _, err := doJSONPost(context.Background(), srv.Client(), srv.URL, nil, map[string]any{}, ""); err == nil {
		t.Fatal("expected error")
	}
	if got := atomic.LoadInt32(&calls); got != int32(maxRetries+1) {
		t.Fatalf("expected %d attempts, got %d", maxRetries+1, got)
	}

	atomic.StoreInt32(&calls, 0)
	srv4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv4.Close()
	_, _ = doJSONPost(context.Background(), srv4.Client(), srv4.URL, nil, map[string]any{}, "")
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("400 must not be retried, calls=%d", calls)
	}
}

func TestRetryStopsOnContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := doJSONPost(ctx, srv.Client(), srv.URL, nil, map[string]any{}, ""); err == nil {
		t.Fatal("expected ctx error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("backoff ignored context")
	}
}

func TestOversizedBodyRejected(t *testing.T) {
	old := maxResponseBytes
	maxResponseBytes = 1024
	defer func() { maxResponseBytes = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer srv.Close()
	_, err := doJSONPost(context.Background(), srv.Client(), srv.URL, nil, map[string]any{}, "")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size error, got %v", err)
	}
}

func TestHTTPTimeoutEnv(t *testing.T) {
	t.Setenv("LOOM_HTTP_TIMEOUT", "")
	if httpTimeout() != 600*time.Second {
		t.Fatal("default")
	}
	t.Setenv("LOOM_HTTP_TIMEOUT", "7s")
	if httpTimeout() != 7*time.Second {
		t.Fatal("duration")
	}
	t.Setenv("LOOM_HTTP_TIMEOUT", "9")
	if httpTimeout() != 9*time.Second {
		t.Fatal("seconds")
	}
	t.Setenv("LOOM_HTTP_TIMEOUT", "junk")
	if httpTimeout() != 600*time.Second {
		t.Fatal("fallback")
	}
	if NewOpenAIProvider("https://api.openai.com", "k", "m", false).Client.Timeout != 600*time.Second {
		t.Fatal("cloud provider should use fallback timeout")
	}
	t.Setenv("LOOM_HTTP_TIMEOUT", "3s")
	if NewAnthropicProvider("", "k", "m", false).Client.Timeout != 3*time.Second {
		t.Fatal("provider should pick up env timeout")
	}
}

// A self-hosted OpenAI-compatible server (sglang, vLLM) gets no default timeout: a non-streamed
// reasoning generation can take longer than 600 s before headers arrive.
func TestOpenAISelfHostedTimeout(t *testing.T) {
	t.Setenv("LOOM_HTTP_TIMEOUT", "")
	t.Setenv("OPENAI_BASE_URL", "")
	for _, u := range []string{"http://127.0.0.1:30000", "http://localhost:8000", "http://10.1.2.3:8000"} {
		if got := NewOpenAIProvider(u, "k", "m", false).Client.Timeout; got != 0 {
			t.Fatalf("%s: timeout %v, want none", u, got)
		}
	}
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:30000")
	if got := NewOpenAIProvider("", "k", "m", false).Client.Timeout; got != 0 {
		t.Fatalf("OPENAI_BASE_URL local: timeout %v, want none", got)
	}
	t.Setenv("OPENAI_BASE_URL", "")
	if got := NewOpenAIProvider("", "k", "m", false).Client.Timeout; got != 600*time.Second {
		t.Fatalf("default api.openai.com: timeout %v, want 600s", got)
	}
	t.Setenv("LOOM_HTTP_TIMEOUT", "1800")
	if got := NewOpenAIProvider("http://127.0.0.1:30000", "k", "m", false).Client.Timeout; got != 1800*time.Second {
		t.Fatalf("explicit LOOM_HTTP_TIMEOUT: timeout %v, want 1800s", got)
	}
}

// capture serves a canned response and records the request.
func capture(t *testing.T, resp string, path *string, hdr *http.Header, body *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*path = r.URL.Path
		*hdr = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, body)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenAIWire(t *testing.T) {
	var path string
	var hdr http.Header
	var body map[string]any
	srv := capture(t, `{"choices":[{"finish_reason":"tool_calls","message":{"content":"ok","tool_calls":[{"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}],"usage":{"prompt_tokens":11}}`, &path, &hdr, &body)

	resp, err := NewOpenAIProvider(srv.URL, "sk-x", "gpt-4o", false).Chat(context.Background(), wirePrefix, wireMsgs, 300)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/chat/completions" || hdr.Get("Authorization") != "Bearer sk-x" {
		t.Fatalf("path=%s auth=%s", path, hdr.Get("Authorization"))
	}
	// The test server is on loopback, so this is the self-hosted shape: no forced temperature
	// (TestOpenAICloudKeepsGreedyTemperature covers the cloud shape).
	if _, hasTemp := body["temperature"]; body["max_tokens"] != float64(300) || hasTemp || body["max_completion_tokens"] != nil {
		t.Fatalf("classic shape wrong: %v", body)
	}
	if body["model"] != "gpt-4o" || body["messages"].([]any)[0].(map[string]any)["role"] != "system" {
		t.Fatalf("bad body: %v", body)
	}
	if resp.Content != "ok" || resp.PromptTokens != 11 || resp.StopReason != StopToolUse ||
		len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Arguments["path"] != "a.go" {
		t.Fatalf("bad parse: %+v", resp)
	}
}

func TestOpenAIReasoningModelShape(t *testing.T) {
	for _, m := range []string{"o3-mini", "o1", "gpt-5", "gpt-5-mini"} {
		var path string
		var hdr http.Header
		var body map[string]any
		srv := capture(t, `{"choices":[{"finish_reason":"stop","message":{"content":"x"}}]}`, &path, &hdr, &body)
		if _, err := NewOpenAIProvider(srv.URL, "k", m, false).Chat(context.Background(), wirePrefix, wireMsgs, 64); err != nil {
			t.Fatal(err)
		}
		if body["max_completion_tokens"] != float64(64) {
			t.Errorf("%s: want max_completion_tokens, got %v", m, body)
		}
		if _, ok := body["max_tokens"]; ok {
			t.Errorf("%s: max_tokens must be absent", m)
		}
		if _, ok := body["temperature"]; ok {
			t.Errorf("%s: temperature must be absent", m)
		}
	}
	for _, m := range []string{"gpt-4o", "gpt-4.1", "llama3", "omni-x"} {
		if isOpenAIReasoningModel(m) {
			t.Errorf("%s misclassified as reasoning", m)
		}
	}
}

func TestAnthropicWire(t *testing.T) {
	var path string
	var hdr http.Header
	var body map[string]any
	srv := capture(t, `{"stop_reason":"tool_use","content":[{"type":"text","text":"hello"},{"type":"tool_use","id":"tu1","name":"read_file","input":{"path":"b.go"}}],"usage":{"input_tokens":21}}`, &path, &hdr, &body)

	resp, err := NewAnthropicProvider(srv.URL, "ak", "claude-x", false).Chat(context.Background(), wirePrefix, wireMsgs, 256)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/messages" || hdr.Get("x-api-key") != "ak" || hdr.Get("anthropic-version") != "2023-06-01" {
		t.Fatalf("path=%s hdr=%v", path, hdr)
	}
	if body["max_tokens"] != float64(256) || body["model"] != "claude-x" {
		t.Fatalf("bad body: %v", body)
	}
	sys := body["system"].([]any)[0].(map[string]any)
	if sys["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatalf("missing cache_control: %v", sys)
	}
	if resp.Content != "hello" || resp.PromptTokens != 21 || resp.StopReason != StopToolUse ||
		len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "tu1" || resp.ToolCalls[0].Arguments["path"] != "b.go" {
		t.Fatalf("bad parse: %+v", resp)
	}
}

func TestGeminiWire(t *testing.T) {
	var path string
	var hdr http.Header
	var body map[string]any
	srv := capture(t, `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"hi"},{"functionCall":{"name":"read_file","args":{"path":"c.go"}}}]}}],"usageMetadata":{"promptTokenCount":5}}`, &path, &hdr, &body)

	resp, err := NewGeminiProvider(srv.URL, "gk", "models/gemini-3.5-flash", false).Chat(context.Background(), wirePrefix, wireMsgs, 128)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1beta/models/gemini-3.5-flash:generateContent" || hdr.Get("x-goog-api-key") != "gk" {
		t.Fatalf("path=%s hdr=%v", path, hdr)
	}
	cfg := body["generationConfig"].(map[string]any)
	if cfg["maxOutputTokens"] != float64(128) || cfg["temperature"] != float64(0) {
		t.Fatalf("bad generationConfig: %v", cfg)
	}
	if body["systemInstruction"] == nil || body["contents"].([]any)[0].(map[string]any)["role"] != "user" {
		t.Fatalf("bad body: %v", body)
	}
	if resp.Content != "hi" || resp.PromptTokens != 5 || resp.StopReason != StopToolUse ||
		len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Arguments["path"] != "c.go" {
		t.Fatalf("bad parse: %+v", resp)
	}
}

func TestAnthropicToolResultCacheBreakpoint(t *testing.T) {
	var path string
	var hdr http.Header
	var body map[string]any
	srv := capture(t, `{"stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1}}`, &path, &hdr, &body)
	msgs := []compact.Message{
		{Role: "user", Content: "q"},
		{Role: "assistant", ToolCalls: []compact.ToolCall{{ID: "a", Name: "read_file"}, {ID: "b", Name: "read_file"}}},
		{Role: "tool", ToolCallID: "a", Content: "r1"},
		{Role: "tool", ToolCallID: "b", Content: "r2"},
	}
	if _, err := NewAnthropicProvider(srv.URL, "ak", "claude-x", false).Chat(context.Background(), wirePrefix, msgs, 64); err != nil {
		t.Fatal(err)
	}
	blocks := body["messages"].([]any)[2].(map[string]any)["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("want 2 merged tool_result blocks, got %d", len(blocks))
	}
	if _, ok := blocks[0].(map[string]any)["cache_control"]; ok {
		t.Fatal("only the last tool_result may carry the breakpoint")
	}
	if blocks[1].(map[string]any)["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatalf("last tool_result lacks ephemeral breakpoint: %v", blocks[1])
	}
}

func TestRateLimitDelaySchedule(t *testing.T) {
	budget := 90 * time.Second
	var got []time.Duration
	var waited time.Duration
	for n := 0; ; n++ {
		d, ok := rateLimitDelay(n, waited, budget)
		if !ok {
			break
		}
		got = append(got, d)
		waited += d
	}
	want := []time.Duration{2, 4, 8, 16, 30, 30}
	if len(got) != len(want) {
		t.Fatalf("schedule %v", got)
	}
	for i := range want {
		if got[i] != want[i]*time.Second {
			t.Fatalf("step %d: got %v want %v", i, got[i], want[i]*time.Second)
		}
	}
	if waited != budget {
		t.Fatalf("total %v != budget %v", waited, budget)
	}
	// Last wait is clipped to the remaining budget.
	if d, ok := rateLimitDelay(4, 60*time.Second, 70*time.Second); !ok || d != 10*time.Second {
		t.Fatalf("clip: %v %v", d, ok)
	}
	// Zero budget disables the long schedule; huge n does not overflow.
	if _, ok := rateLimitDelay(0, 0, 0); ok {
		t.Fatal("zero budget must refuse")
	}
	if d, ok := rateLimitDelay(200, 0, time.Hour); !ok || d != rateLimitCap {
		t.Fatalf("overflow guard: %v %v", d, ok)
	}
}

func TestRetryMaxWaitEnv(t *testing.T) {
	t.Setenv("LOOM_RETRY_MAX_WAIT", "")
	if retryMaxWait() != 90*time.Second {
		t.Fatal("default")
	}
	t.Setenv("LOOM_RETRY_MAX_WAIT", "45")
	if retryMaxWait() != 45*time.Second {
		t.Fatal("seconds")
	}
	t.Setenv("LOOM_RETRY_MAX_WAIT", "250ms")
	if retryMaxWait() != 250*time.Millisecond {
		t.Fatal("duration")
	}
	t.Setenv("LOOM_RETRY_MAX_WAIT", "0")
	if retryMaxWait() != 0 {
		t.Fatal("zero")
	}
	t.Setenv("LOOM_RETRY_MAX_WAIT", "junk")
	if retryMaxWait() != 90*time.Second {
		t.Fatal("fallback")
	}
}

// shrinkRateLimit makes the 429 schedule milliseconds-long: 1,2,4,4,... ms.
func shrinkRateLimit(t *testing.T) {
	t.Helper()
	ob, oc := rateLimitBase, rateLimitCap
	rateLimitBase, rateLimitCap = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { rateLimitBase, rateLimitCap = ob, oc })
}

func TestRetry429WithoutRetryAfterOutlastsShortBudget(t *testing.T) {
	fastRetries(t)
	shrinkRateLimit(t)
	t.Setenv("LOOM_RETRY_MAX_WAIT", "5s")
	var calls int32
	// 429 for far more attempts than maxRetries+1, then success.
	need := int32(maxRetries + 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) <= need {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	if _, err := doJSONPost(context.Background(), srv.Client(), srv.URL, nil, map[string]any{}, ""); err != nil {
		t.Fatalf("expected success after long 429 schedule: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != need+1 {
		t.Fatalf("calls=%d want %d", got, need+1)
	}
}

func TestRetry429BudgetExhausts(t *testing.T) {
	fastRetries(t)
	shrinkRateLimit(t)
	t.Setenv("LOOM_RETRY_MAX_WAIT", "10ms") // 1+2+4+3 -> 4 retries, 5 calls
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	if _, err := doJSONPost(context.Background(), srv.Client(), srv.URL, nil, map[string]any{}, ""); err == nil {
		t.Fatal("expected 429 error")
	}
	if got := atomic.LoadInt32(&calls); got != 5 {
		t.Fatalf("calls=%d want 5", got)
	}
}

func TestRetry429ZeroBudgetUsesShortBackoff(t *testing.T) {
	fastRetries(t)
	t.Setenv("LOOM_RETRY_MAX_WAIT", "0")
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	_, _ = doJSONPost(context.Background(), srv.Client(), srv.URL, nil, map[string]any{}, "")
	if got := atomic.LoadInt32(&calls); got != int32(maxRetries+1) {
		t.Fatalf("calls=%d want %d", got, maxRetries+1)
	}
}

func TestOpenAIReasoningTokens(t *testing.T) {
	var path string
	var hdr http.Header
	var body map[string]any
	srv := capture(t, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":50,"completion_tokens_details":{"reasoning_tokens":30}}}`, &path, &hdr, &body)
	resp, err := NewOpenAIProvider(srv.URL, "k", "m", false).Chat(context.Background(), wirePrefix, wireMsgs, 64)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ReasoningTokens != 30 || resp.OutputTokens != 50 {
		t.Fatalf("reasoning must be separate, not added: %+v", resp)
	}
	srv2 := capture(t, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":50}}`, &path, &hdr, &body)
	resp, err = NewOpenAIProvider(srv2.URL, "k", "m", false).Chat(context.Background(), wirePrefix, wireMsgs, 64)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ReasoningTokens != 0 || resp.OutputTokens != 50 {
		t.Fatalf("absent details: %+v", resp)
	}
}

func collectRetries(ctx context.Context, provider string) (context.Context, *[]RetryEvent) {
	var evs []RetryEvent
	return WithRetryObserver(ctx, provider, func(e RetryEvent) { evs = append(evs, e) }), &evs
}

func TestRetryObserverRetryAfterAndLongSchedule(t *testing.T) {
	fastRetries(t)
	shrinkRateLimit(t) // waits 1ms, 2ms, 4ms
	t.Setenv("LOOM_RETRY_MAX_WAIT", "5s")
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		switch {
		case n == 1:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		case n <= 3:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	ctx, evs := collectRetries(context.Background(), "xai")
	if _, err := doJSONPost(ctx, srv.Client(), srv.URL, nil, map[string]any{}, ""); err != nil {
		t.Fatal(err)
	}
	want := []RetryEvent{
		{"xai", 429, 1, 0, true},
		{"xai", 429, 2, time.Millisecond, false},
		{"xai", 429, 3, 2 * time.Millisecond, false},
	}
	if len(*evs) != len(want) {
		t.Fatalf("events=%+v", *evs)
	}
	for i, w := range want {
		if (*evs)[i] != w {
			t.Fatalf("event %d = %+v want %+v", i, (*evs)[i], w)
		}
	}
}

func TestRetryObserverBudgetExhaustedKeepsError(t *testing.T) {
	fastRetries(t)
	shrinkRateLimit(t)
	t.Setenv("LOOM_RETRY_MAX_WAIT", "10ms") // 1+2+4+3 -> 4 retries
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ctx, evs := collectRetries(context.Background(), "xai")
	_, err := doJSONPost(ctx, srv.Client(), srv.URL, nil, map[string]any{}, "")
	if err == nil || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("expected HTTP 429 error, got %v", err)
	}
	if len(*evs) != 4 {
		t.Fatalf("want 4 retry events, got %d", len(*evs))
	}
}

func TestRetryMaxWaitPerProviderOverride(t *testing.T) {
	t.Setenv("LOOM_RETRY_MAX_WAIT", "45s")
	t.Setenv("LOOM_RETRY_MAX_WAIT_XAI", "120")
	t.Setenv("LOOM_RETRY_MAX_WAIT_GOOGLE_AGENT_PLATFORM", "junk")
	if got := retryMaxWaitFor("xai"); got != 120*time.Second {
		t.Fatalf("xai=%v", got)
	}
	if got := retryMaxWaitFor("openai"); got != 45*time.Second {
		t.Fatalf("openai fallback=%v", got)
	}
	if got := retryMaxWaitFor("google-agent-platform"); got != 45*time.Second {
		t.Fatalf("invalid override must fall back, got %v", got)
	}
	if got := retryMaxWait(); got != 45*time.Second {
		t.Fatalf("global=%v", got)
	}
}

func TestRetryOverrideLimitsBudgetInDoJSONPost(t *testing.T) {
	fastRetries(t)
	shrinkRateLimit(t)
	t.Setenv("LOOM_RETRY_MAX_WAIT", "5s")
	t.Setenv("LOOM_RETRY_MAX_WAIT_XAI", "10ms") // 4 retries, 5 calls
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	ctx, _ := collectRetries(context.Background(), "xai")
	if _, err := doJSONPost(ctx, srv.Client(), srv.URL, nil, map[string]any{}, ""); err == nil {
		t.Fatal("expected error")
	}
	if got := atomic.LoadInt32(&calls); got != 5 {
		t.Fatalf("calls=%d want 5", got)
	}
}
