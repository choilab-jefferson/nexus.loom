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
