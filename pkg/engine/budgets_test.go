package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

func writeBudgetConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBudgetsFilePrecedenceAndRunStartTrace(t *testing.T) {
	cfgPath := writeBudgetConfig(t, `{
  "models": [
    {
      "provider": "mock",
      "model": "mock-model",
      "context_window": 48000,
      "max_output_tokens": 8192,
      "reserve_tokens": 16384
    }
  ]
}`)
	pol := policy.DefaultPolicyConfig(t.TempDir())
	mock := providers.NewScriptedMockProvider(providers.Response{Content: "ok", RawStopReason: "stop"})
	var buf bytes.Buffer
	res := RunTaskWithOptions(context.Background(), TaskSpec{Instruction: "x"}, pol, mock, trace.NewWriter(&buf), RunOptions{
		ModelConfigPath: cfgPath,
	})
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("got %s/%d: %s", res.Status, res.ExitCode, res.Output)
	}
	evs := traceEvents(t, &buf)
	runStart := evs[0]
	if runStart["t"] != "run_start" {
		t.Fatalf("first event = %v", runStart)
	}
	b, ok := runStart["budgets"].(map[string]any)
	if !ok {
		t.Fatalf("run_start missing budgets: %v", runStart)
	}
	if b["compaction_at"] != float64(31616) || b["context_window"] != float64(48000) ||
		b["reserve_tokens"] != float64(16384) || b["max_output_tokens"] != float64(8192) {
		t.Fatalf("budgets = %v", b)
	}
	src := b["source"].(map[string]any)
	if src["compaction_at"] != "file" {
		t.Fatalf("source = %v", src)
	}

	// Acceptance Test 2: CLI flag --max-context-tokens 20000 overrides file entry.
	var buf2 bytes.Buffer
	flagCtx := 20000
	mock2 := providers.NewScriptedMockProvider(providers.Response{Content: "ok", RawStopReason: "stop"})
	res2 := RunTaskWithOptions(context.Background(), TaskSpec{Instruction: "x", MaxContextTokens: flagCtx}, pol, mock2, trace.NewWriter(&buf2), RunOptions{
		ModelConfigPath: cfgPath,
		BudgetOverrides: BudgetOverrides{MaxContextTokens: &flagCtx},
	})
	if res2.ExitCode != policy.ExitOK {
		t.Fatalf("got %s/%d", res2.Status, res2.ExitCode)
	}
	b2 := traceEvents(t, &buf2)[0]["budgets"].(map[string]any)
	if b2["compaction_at"] != float64(20000) || b2["source"].(map[string]any)["compaction_at"] != "flag" {
		t.Fatalf("flag override budgets = %v", b2)
	}

	// Env LOOM_MAX_CONTEXT_TOKENS and zero placeholder fields ignored.
	zeroCfg := writeBudgetConfig(t, `{"models":[{"provider":"mock","model":"mock-model","context_window":0,"max_output_tokens":0,"reserve_tokens":0,"keep_recent_tokens":0}]}`)
	t.Setenv("LOOM_MAX_CONTEXT_TOKENS", "19000")
	var buf3 bytes.Buffer
	mock3 := providers.NewScriptedMockProvider(providers.Response{Content: "ok", RawStopReason: "stop"})
	RunTaskWithOptions(context.Background(), TaskSpec{Instruction: "x"}, pol, mock3, trace.NewWriter(&buf3), RunOptions{
		ModelConfigPath: zeroCfg,
	})
	b3 := traceEvents(t, &buf3)[0]["budgets"].(map[string]any)
	if b3["compaction_at"] != float64(19000) || b3["source"].(map[string]any)["compaction_at"] != "env" {
		t.Fatalf("env fallback budgets = %v", b3)
	}
}

func TestBudgetsValidationExits2NamingModel(t *testing.T) {
	pol := policy.DefaultPolicyConfig(t.TempDir())
	// 1. reserve_tokens < max_output_tokens
	cfg1 := writeBudgetConfig(t, `{"models":[{"provider":"mock","model":"mock-model","context_window":48000,"max_output_tokens":8192,"reserve_tokens":4000}]}`)
	var buf1 bytes.Buffer
	res1 := RunTaskWithOptions(context.Background(), TaskSpec{Instruction: "x"}, pol, providers.NewScriptedMockProvider(), trace.NewWriter(&buf1), RunOptions{
		ModelConfigPath: cfg1,
	})
	if res1.ExitCode != policy.ExitHarnessErr || !strings.Contains(res1.Output, "mock-model") {
		t.Fatalf("expected exit 2 naming mock-model, got %d %q", res1.ExitCode, res1.Output)
	}

	// 2. context_window - reserve_tokens <= 0
	cfg2 := writeBudgetConfig(t, `{"models":[{"provider":"mock","model":"mock-model","context_window":8192,"max_output_tokens":8192,"reserve_tokens":8192}]}`)
	var buf2 bytes.Buffer
	res2 := RunTaskWithOptions(context.Background(), TaskSpec{Instruction: "x"}, pol, providers.NewScriptedMockProvider(), trace.NewWriter(&buf2), RunOptions{
		ModelConfigPath: cfg2,
	})
	if res2.ExitCode != policy.ExitHarnessErr || !strings.Contains(res2.Output, "mock-model") {
		t.Fatalf("expected exit 2 naming mock-model, got %d %q", res2.ExitCode, res2.Output)
	}
}

func TestCompactionUsesProviderPromptTokensOverEstimate(t *testing.T) {
	ws := t.TempDir()
	// f1.txt is ~2400 bytes (~600 tokens) so len/4 total stays below MaxContextTokens=1500,
	// while mock provider reports prompt_tokens = 1800 (> 1500) on turn 3.
	if err := os.WriteFile(filepath.Join(ws, "f1.txt"), []byte(strings.Repeat("alpha beta gamma delta\n", 100)), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 2; i <= 5; i++ {
		if err := os.WriteFile(filepath.Join(ws, fmt.Sprintf("f%d.txt", i)), []byte("hello world\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol := policy.DefaultPolicyConfig(ws)
	mock := providers.NewScriptedMockProvider(
		providers.Response{RawStopReason: "tool_calls", PromptTokens: 100, ToolCalls: []compact.ToolCall{{ID: "1", Name: "read_file", Arguments: map[string]any{"path": "f1.txt"}}}},
		providers.Response{RawStopReason: "tool_calls", PromptTokens: 700, ToolCalls: []compact.ToolCall{{ID: "2", Name: "read_file", Arguments: map[string]any{"path": "f2.txt"}}}},
		providers.Response{RawStopReason: "tool_calls", PromptTokens: 1800, ToolCalls: []compact.ToolCall{{ID: "3", Name: "read_file", Arguments: map[string]any{"path": "f3.txt"}}}},
		providers.Response{RawStopReason: "tool_calls", PromptTokens: 400, ToolCalls: []compact.ToolCall{{ID: "4", Name: "read_file", Arguments: map[string]any{"path": "f4.txt"}}}},
		providers.Response{Content: "done", RawStopReason: "stop", PromptTokens: 450},
	)
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		Instruction:      "go",
		MaxContextTokens: 1500,
		Constraints:      TaskConstraints{MaxTurns: 8},
	}, pol, mock, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("got %s/%d: %s", res.Status, res.ExitCode, res.Output)
	}
	var compEv map[string]any
	var sawDecision int
	for _, ev := range traceEvents(t, &buf) {
		if ev["t"] == "compaction" && ev["reason"] == "threshold" {
			compEv = ev
			if tt, ok := ev["target_tokens"].(float64); !ok || tt != float64(compact.TargetTokensFor(1500)) {
				t.Fatalf("threshold compaction event target_tokens = %v, want %d", ev["target_tokens"], compact.TargetTokensFor(1500))
			}
		}
		if ev["t"] == "turn_start" && ev["turn"] == float64(4) {
			sawDecision = int(ev["context_tokens_used_for_decision"].(float64))
		}
	}
	if compEv == nil {
		t.Fatalf("expected threshold compaction triggered by provider prompt_tokens, got trace:\n%s", buf.String())
	}
	if sawDecision < 1800 {
		t.Fatalf("turn 4 context_tokens_used_for_decision = %d, want >= 1800", sawDecision)
	}
}

type overflowMockProvider struct {
	failCount int
	calls     int
}

func (p *overflowMockProvider) ProviderName() string { return "mock" }
func (p *overflowMockProvider) ModelName() string    { return "mock-model" }
func (p *overflowMockProvider) Chat(_ context.Context, _ compact.PrefixHeader, _ []compact.Message, _ int) (providers.Response, error) {
	p.calls++
	if p.calls <= p.failCount {
		return providers.Response{}, &providers.ContextOverflowError{Status: 400, Msg: "maximum context length exceeded"}
	}
	return providers.Response{Content: "recovered after compact", RawStopReason: "stop"}, nil
}

func TestContextOverflowCompactAndRetry(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)

	// 1. Overflow once -> compact once (reason "overflow") + retry -> success.
	p1 := &overflowMockProvider{failCount: 1}
	var buf1 bytes.Buffer
	res1 := RunTask(context.Background(), TaskSpec{Instruction: "x"}, pol, p1, trace.NewWriter(&buf1))
	if res1.ExitCode != policy.ExitOK || p1.calls != 2 {
		t.Fatalf("single overflow: got %s/%d calls=%d (%s)", res1.Status, res1.ExitCode, p1.calls, res1.Output)
	}
	var sawOverflow bool
	for _, ev := range traceEvents(t, &buf1) {
		if ev["t"] == "compaction" && ev["reason"] == "overflow" {
			sawOverflow = true
			if tt, ok := ev["target_tokens"].(float64); !ok || tt <= 0 {
				t.Fatalf("overflow compaction event lacks target_tokens: %v", ev)
			}
		}
	}
	if !sawOverflow {
		t.Fatalf("expected compaction event with reason=overflow:\n%s", buf1.String())
	}

	// 2. Overflow twice -> escalation_required (context_over_budget, exit 3).
	p2 := &overflowMockProvider{failCount: 2}
	var buf2 bytes.Buffer
	res2 := RunTask(context.Background(), TaskSpec{Instruction: "x"}, pol, p2, trace.NewWriter(&buf2))
	if res2.ExitCode != policy.ExitEscalate || res2.Status != "escalation_required" || !strings.Contains(res2.Output, "context_over_budget") {
		t.Fatalf("double overflow: got %s/%d %q", res2.Status, res2.ExitCode, res2.Output)
	}
}

func TestBudgetsLookupGoogleAgentPlatformOpenAI(t *testing.T) {
	cfgPath := writeBudgetConfig(t, `{
  "models": [
    {
      "provider": "google-agent-platform-openai",
      "model": "deepseek-ai/deepseek-v4.1-flash-1017-maas",
      "context_window": 1048576,
      "max_output_tokens": 32768,
      "reserve_tokens": 32768,
      "keep_recent_tokens": 8192
    }
  ]
}`)
	prov := &providers.OpenAIProvider{
		Name:  "google-agent-platform-openai",
		Model: "deepseek-ai/deepseek-v4.1-flash-1017-maas",
	}
	b, err := ResolveBudgets(TaskSpec{Instruction: "x"}, RunOptions{ModelConfigPath: cfgPath}, prov)
	if err != nil {
		t.Fatalf("ResolveBudgets: %v", err)
	}
	if b.ContextWindow != 1048576 || b.MaxOutputTokens != 32768 || b.ReserveTokens != 32768 ||
		b.CompactionAt != 1015808 || b.KeepRecentTokens != 8192 || b.Source["compaction_at"] != "file" {
		t.Fatalf("unexpected budgets: %+v", b)
	}
	// gap-openai alias also resolves to google-agent-platform-openai.
	b2, err := ResolveBudgets(TaskSpec{Instruction: "x"}, RunOptions{
		ModelConfigPath: cfgPath,
		ProviderName:    "gap-openai",
		ModelName:       "deepseek-ai/deepseek-v4.1-flash-1017-maas",
	}, nil)
	if err != nil {
		t.Fatalf("ResolveBudgets alias: %v", err)
	}
	if b2.CompactionAt != 1015808 || b2.Source["compaction_at"] != "file" {
		t.Fatalf("unexpected alias budgets: %+v", b2)
	}
}

func TestResolveBudgetsOllamaDefaultsToNumCtx(t *testing.T) {
	t.Setenv("LOOM_MAX_OUTPUT_TOKENS", "")
	prov := &providers.OllamaProvider{Model: "qwen3:4b"}
	b, err := ResolveBudgets(TaskSpec{Instruction: "x"}, RunOptions{}, prov)
	if err != nil {
		t.Fatal(err)
	}
	if b.MaxOutputTokens != providers.OllamaNumCtx || b.Source["max_output_tokens"] != "default" {
		t.Fatalf("ollama default should be num_ctx: %+v", b)
	}
	// Other providers keep the 8192 default.
	b, err = ResolveBudgets(TaskSpec{Instruction: "x"}, RunOptions{ProviderName: "anthropic"}, nil)
	if err != nil || b.MaxOutputTokens != providers.DefaultMaxOutputTokens {
		t.Fatalf("anthropic default: %+v %v", b, err)
	}
	// Every explicit source still wins on ollama.
	t.Setenv("LOOM_MAX_OUTPUT_TOKENS", "4096")
	b, _ = ResolveBudgets(TaskSpec{Instruction: "x"}, RunOptions{}, prov)
	if b.MaxOutputTokens != 4096 || b.Source["max_output_tokens"] != "env" {
		t.Fatalf("env: %+v", b)
	}
	t.Setenv("LOOM_MAX_OUTPUT_TOKENS", "")
	spec := TaskSpec{Instruction: "x", Constraints: TaskConstraints{MaxOutputTokens: 2048}}
	b, _ = ResolveBudgets(spec, RunOptions{}, prov)
	if b.MaxOutputTokens != 2048 || b.Source["max_output_tokens"] != "spec" {
		t.Fatalf("spec: %+v", b)
	}
}

func TestRunStartRecordsOpenWrappers(t *testing.T) {
	for _, tc := range []struct {
		open []string
		want []any
	}{{nil, []any{}}, {[]string{"make", "npm"}, []any{"make", "npm"}}} {
		pol := policy.DefaultPolicyConfig(t.TempDir())
		pol.OpenWrappers = tc.open
		mock := providers.NewScriptedMockProvider(providers.Response{Content: "ok", RawStopReason: "stop"})
		var buf bytes.Buffer
		RunTaskWithOptions(context.Background(), TaskSpec{Instruction: "x"}, pol, mock, trace.NewWriter(&buf), RunOptions{})
		rs := traceEvents(t, &buf)[0]
		if rs["t"] != "run_start" || !reflect.DeepEqual(rs["open_wrappers"], tc.want) {
			t.Errorf("open=%v: run_start open_wrappers = %#v", tc.open, rs["open_wrappers"])
		}
	}
}
