package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// After a switch to a small-window fallback, the budgets are recomputed for the fallback model and the
// smaller of each is kept: the repeated call already carries the fallback's output cap, and the trace
// records the clamped max_output_tokens and compaction_at.
func TestFallbackSwitchClampsBudgets(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer primary.Close()
	var gotMax int64
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		if v, ok := body["max_tokens"].(float64); ok {
			atomic.StoreInt64(&gotMax, int64(v))
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"done"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
	}))
	defer fallback.Close()

	cfg := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(cfg, []byte(`{"models":[
		{"provider":"cloudx","model":"big","context_window":100000,"max_output_tokens":8000,"reserve_tokens":8000},
		{"provider":"localx","model":"small","context_window":4000,"max_output_tokens":1000,"reserve_tokens":1000}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	prov := providers.NewFallback(
		&providers.OpenAIProvider{BaseURL: primary.URL, Model: "big", Name: "cloudx", Client: primary.Client()},
		&providers.OpenAIProvider{BaseURL: fallback.URL, Model: "small", Name: "localx", Client: fallback.Client()},
	)
	var buf bytes.Buffer
	spec := TaskSpec{TaskID: "t-fbb", Agent: "coder", Instruction: "hi", Constraints: TaskConstraints{MaxTurns: 2}}
	res := RunTaskWithOptions(context.Background(), spec, policy.DefaultPolicyConfig(t.TempDir()), prov, trace.NewWriter(&buf),
		RunOptions{ModelConfigPath: cfg})
	if res.ExitCode != policy.ExitOK || res.Output != "done" {
		t.Fatalf("exit=%d output=%s\n%s", res.ExitCode, res.Output, buf.String())
	}
	if got := atomic.LoadInt64(&gotMax); got != 1000 {
		t.Fatalf("fallback call max_tokens = %d, want 1000 (the fallback model's cap)", got)
	}
	out := buf.String()
	for _, frag := range []string{`"max_output_tokens":8000`, `"t":"provider_switch"`} {
		if !strings.Contains(out, frag) {
			t.Fatalf("trace missing %s:\n%s", frag, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, `"t":"provider_switch"`) {
			if !strings.Contains(line, `"max_output_tokens":1000`) || !strings.Contains(line, `"compaction_at":3000`) {
				t.Fatalf("provider_switch lacks the clamped budgets: %s", line)
			}
			return
		}
	}
}
