package engine

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// A run survives two 429s (Retry-After: 0) and the trace records both retries.
func TestRunSurvives429AndTracesProviderRetry(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) <= 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"done"}}]}`))
	}))
	defer srv.Close()

	prov := &providers.OpenAIProvider{BaseURL: srv.URL, Model: "stub", Name: "xai", Client: srv.Client()}
	var buf bytes.Buffer
	spec := TaskSpec{TaskID: "t-429", Agent: "coder", Instruction: "hi", Constraints: TaskConstraints{MaxTurns: 2}}
	res := RunTask(context.Background(), spec, policy.DefaultPolicyConfig(t.TempDir()), prov, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("exit=%d output=%s", res.ExitCode, res.Output)
	}
	out := buf.String()
	if n := strings.Count(out, `"t":"provider_retry"`); n != 2 {
		t.Fatalf("want 2 provider_retry events, got %d:\n%s", n, out)
	}
	for _, frag := range []string{`"provider":"xai"`, `"status":429`, `"attempt":2`, `"retry_after":true`, `"wait_s":0`} {
		if !strings.Contains(out, frag) {
			t.Errorf("trace missing %s:\n%s", frag, out)
		}
	}
}

// A primary that answers 503 on every try hands the run to the fallback: it completes, the trace has
// exactly one provider_switch, and usage is the sum over both providers' answered turns.
func TestRunCompletesOnFallbackAfter503(t *testing.T) {
	var primaryHits int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&primaryHits, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer primary.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"done"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
	}))
	defer fallback.Close()

	prov := providers.NewFallback(
		&providers.OpenAIProvider{BaseURL: primary.URL, Model: "big", Name: "cloudx", Client: primary.Client()},
		&providers.OpenAIProvider{BaseURL: fallback.URL, Model: "small", Name: "localx", Client: fallback.Client()},
	)
	var buf bytes.Buffer
	spec := TaskSpec{TaskID: "t-fb", Agent: "coder", Instruction: "hi", Constraints: TaskConstraints{MaxTurns: 2}}
	res := RunTask(context.Background(), spec, policy.DefaultPolicyConfig(t.TempDir()), prov, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitOK || res.Output != "done" {
		t.Fatalf("exit=%d output=%s", res.ExitCode, res.Output)
	}
	out := buf.String()
	if n := strings.Count(out, `"t":"provider_switch"`); n != 1 {
		t.Fatalf("want 1 provider_switch, got %d:\n%s", n, out)
	}
	for _, frag := range []string{`"from":"cloudx:big"`, `"to":"localx:small"`, `"reason":"server_error"`, `"status":503`, `"provider":"localx"`} {
		if !strings.Contains(out, frag) {
			t.Errorf("trace missing %s:\n%s", frag, out)
		}
	}
	if res.Usage.PromptTokens != 7 || res.Usage.CompletionTokens != 3 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if atomic.LoadInt32(&primaryHits) == 0 {
		t.Error("primary was never tried")
	}
}

// Without a fallback the same outage still ends the run as provider_error (exit 1).
func TestRunWithoutFallbackStillFailsOn503(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	prov := &providers.OpenAIProvider{BaseURL: srv.URL, Model: "big", Client: srv.Client()}
	var buf bytes.Buffer
	spec := TaskSpec{TaskID: "t-nofb", Agent: "coder", Instruction: "hi", Constraints: TaskConstraints{MaxTurns: 2}}
	res := RunTask(context.Background(), spec, policy.DefaultPolicyConfig(t.TempDir()), prov, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitTaskFail || res.Status != "provider_error" || strings.Contains(buf.String(), "provider_switch") {
		t.Fatalf("exit=%d status=%s", res.ExitCode, res.Status)
	}
}
