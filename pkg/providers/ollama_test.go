package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const ollamaOK = `{"model":"m","done_reason":"stop","eval_count":900,"message":{"role":"assistant","content":"hi"}}`

// ollamaOptions captures the options object of the request the server received.
func ollamaOptions(t *testing.T, maxTokens int) map[string]any {
	t.Helper()
	var opts map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Options map[string]any `json:"options"`
		}
		_ = json.Unmarshal(b, &req)
		opts = req.Options
		_, _ = w.Write([]byte(ollamaOK))
	}))
	defer srv.Close()
	resp, err := NewOllamaProvider(srv.URL, "m", false).Chat(context.Background(), wirePrefix, wireMsgs, maxTokens)
	if err != nil {
		t.Fatal(err)
	}
	if resp.OutputTokens != 900 || resp.ReasoningTokens != 0 {
		t.Fatalf("usage: %+v", resp)
	}
	return opts
}

func TestOllamaNumPredictDefaultsToNumCtx(t *testing.T) {
	opts := ollamaOptions(t, 0)
	if opts["num_ctx"] != float64(OllamaNumCtx) || opts["num_predict"] != float64(OllamaNumCtx) {
		t.Fatalf("default num_predict must equal num_ctx: %v", opts)
	}
	if opts := ollamaOptions(t, 3000); opts["num_predict"] != float64(3000) {
		t.Fatalf("explicit cap not honored: %v", opts)
	}
}

func TestOllamaTimeoutEnv(t *testing.T) {
	t.Setenv("LOOM_OLLAMA_TIMEOUT", "")
	t.Setenv("LOOM_HTTP_TIMEOUT", "")
	if NewOllamaProvider("http://127.0.0.1:1", "m", false).Client.Timeout != 0 {
		t.Fatal("ollama must have no whole-request timeout by default")
	}
	t.Setenv("LOOM_HTTP_TIMEOUT", "30s")
	if got := NewOllamaProvider("http://127.0.0.1:1", "m", false).Client.Timeout; got != 30*time.Second {
		t.Fatalf("explicit LOOM_HTTP_TIMEOUT: %v", got)
	}
	t.Setenv("LOOM_OLLAMA_TIMEOUT", "2h")
	if got := NewOllamaProvider("http://127.0.0.1:1", "m", false).Client.Timeout; got != 2*time.Hour {
		t.Fatalf("LOOM_OLLAMA_TIMEOUT: %v", got)
	}
	t.Setenv("LOOM_OLLAMA_TIMEOUT", "junk")
	t.Setenv("LOOM_HTTP_TIMEOUT", "")
	if NewOllamaProvider("http://127.0.0.1:1", "m", false).Client.Timeout != 0 {
		t.Fatal("invalid value falls back to no timeout")
	}
}

func TestOllamaSlowHeadersNoTimeout(t *testing.T) {
	t.Setenv("LOOM_OLLAMA_TIMEOUT", "")
	t.Setenv("LOOM_HTTP_TIMEOUT", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond) // headers only after the whole "generation"
		_, _ = w.Write([]byte(ollamaOK))
	}))
	defer srv.Close()
	p := NewOllamaProvider(srv.URL, "m", false)
	if _, err := p.Chat(context.Background(), wirePrefix, wireMsgs, 0); err != nil {
		t.Fatalf("slow generation failed: %v", err)
	}
	// A configured timeout still applies.
	p.Client.Timeout = 50 * time.Millisecond
	if _, err := p.Chat(context.Background(), wirePrefix, wireMsgs, 0); err == nil {
		t.Fatal("configured timeout should fire")
	}
}
