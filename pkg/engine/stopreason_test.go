package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

func runOnce(t *testing.T, spec TaskSpec, resp ...providers.Response) TaskResult {
	t.Helper()
	spec.Instruction = "x"
	var buf bytes.Buffer
	return RunTask(context.Background(), spec, policy.DefaultPolicyConfig(t.TempDir()),
		providers.NewScriptedMockProvider(resp...), trace.NewWriter(&buf))
}

// noTruncRecovery is the old behaviour (max_output_truncations 0): end on the first truncation.
func noTruncRecovery() TaskSpec {
	zero := 0
	return TaskSpec{Constraints: TaskConstraints{MaxOutputTruncations: &zero}}
}

func TestMaxTokensNoToolsIsNotSuccess(t *testing.T) {
	res := runOnce(t, noTruncRecovery(), providers.Response{Content: "cut off", RawStopReason: "max_tokens"})
	if res.Status != "max_tokens" || res.ExitCode == policy.ExitOK {
		t.Fatalf("got %s/%d", res.Status, res.ExitCode)
	}
}

func TestTruncatedToolCallNotExecuted(t *testing.T) {
	tr := toolTurn(1)
	tr.RawStopReason = "max_tokens"
	// A second scripted turn would run if the tool call executed and the loop continued.
	res := runOnce(t, noTruncRecovery(), tr, providers.Response{Content: "ok", RawStopReason: "stop"})
	if res.Status != "max_tokens" || res.ExitCode == policy.ExitOK || res.Turns != 1 {
		t.Fatalf("truncated tool call not stopped: %s/%d turns=%d", res.Status, res.ExitCode, res.Turns)
	}
}

func TestStopReasonTable(t *testing.T) {
	cases := map[string]string{
		"refusal": "model_stop_error", "malformed_function_call": "model_stop_error",
		"MALFORMED_FUNCTION_CALL": "model_stop_error", "RECITATION": "model_stop_error",
		"OTHER": "model_stop_error", "BLOCKLIST": "model_stop_error",
		"PROHIBITED_CONTENT": "model_stop_error", "SPII": "model_stop_error",
		"pause_turn": "paused", "model_context_window_exceeded": "max_tokens",
		"MAX_TOKENS": "max_tokens",
	}
	for raw, want := range cases {
		for _, withTool := range []bool{false, true} {
			r := providers.Response{Content: "c", RawStopReason: raw}
			if withTool {
				r.ToolCalls = []compact.ToolCall{{ID: "c", Name: "list_dir", Arguments: map[string]any{"path": "."}}}
			}
			res := runOnce(t, noTruncRecovery(), r, providers.Response{Content: "ok", RawStopReason: "stop"})
			if res.Status != want || res.ExitCode == policy.ExitOK {
				t.Errorf("%s tool=%v: got %s/%d want %s", raw, withTool, res.Status, res.ExitCode, want)
			}
		}
	}
}

type capProvider struct{ got *int }

func (p capProvider) Chat(_ context.Context, _ compact.PrefixHeader, _ []compact.Message, n int) (providers.Response, error) {
	*p.got = n
	return providers.Response{Content: "ok", RawStopReason: "stop"}, nil
}

func TestMaxOutputTokensConfigurable(t *testing.T) {
	for _, c := range []struct {
		spec int
		env  string
		want int
	}{{0, "", 8192}, {0, "4096", 4096}, {1000, "4096", 1000}} {
		t.Setenv("LOOM_MAX_OUTPUT_TOKENS", c.env)
		got := 0
		var buf bytes.Buffer
		RunTask(context.Background(), TaskSpec{Instruction: "x", Constraints: TaskConstraints{MaxOutputTokens: c.spec}},
			policy.DefaultPolicyConfig(t.TempDir()), capProvider{&got}, trace.NewWriter(&buf))
		if got != c.want {
			t.Errorf("spec=%d env=%q: got %d want %d", c.spec, c.env, got, c.want)
		}
	}
}

// TestSchemaVersionOnResultAndTrace pins the docs/contract.md schema_version keys.
func TestSchemaVersionOnResultAndTrace(t *testing.T) {
	ws := t.TempDir()
	var buf bytes.Buffer
	prov := providers.NewScriptedMockProvider(providers.Response{RawStopReason: "stop", ToolCalls: []compact.ToolCall{
		{ID: "e", Name: "escalate", Arguments: map[string]any{"reason": "r", "minimal_context": "c"}}}})
	res := RunTask(context.Background(), TaskSpec{Instruction: "x"}, policy.DefaultPolicyConfig(ws), prov, trace.NewWriter(&buf))
	if res.SchemaVersion != 1 || res.Escalation == nil || res.Escalation.SchemaVersion != 1 {
		t.Fatalf("schema_version missing: %+v", res)
	}
	raw, _ := json.Marshal(res)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m["schema_version"] != float64(1) {
		t.Fatalf("TaskResult JSON schema_version = %v (%v)", m["schema_version"], err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected trace events, got %q", buf.String())
	}
	for _, l := range lines {
		var ev map[string]any
		if err := json.Unmarshal([]byte(l), &ev); err != nil || ev["schema_version"] != float64(1) {
			t.Fatalf("trace event lacks schema_version: %s", l)
		}
	}
}

func TestMaxTokensHintAndPrecedence(t *testing.T) {
	res := runOnce(t, noTruncRecovery(), providers.Response{Content: "cut off", RawStopReason: "max_tokens"})
	if !strings.Contains(res.Output, "--max-output-tokens") || !strings.Contains(res.Output, "LOOM_MAX_OUTPUT_TOKENS") || !strings.HasPrefix(res.Output, "cut off") {
		t.Fatalf("missing hint: %q", res.Output)
	}
	t.Setenv("LOOM_MAX_OUTPUT_TOKENS", "")
	if resolveMaxOutputTokens(0) != providers.DefaultMaxOutputTokens || providers.DefaultMaxOutputTokens != 8192 {
		t.Fatal("default should be 8192")
	}
	t.Setenv("LOOM_MAX_OUTPUT_TOKENS", "100")
	if resolveMaxOutputTokens(0) != 100 || resolveMaxOutputTokens(7) != 7 {
		t.Fatal("precedence spec > env broken")
	}
}

func TestStopEventPerTurnUsageSumsToFinal(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	mock := providers.NewScriptedMockProvider(
		providers.Response{
			RawStopReason: "tool_calls", PromptTokens: 100, OutputTokens: 10, CacheReadTokens: 40,
			ToolCalls: []compact.ToolCall{{ID: "c1", Name: "write_file", Arguments: map[string]any{"path": "a.txt", "content": "x"}}},
		},
		providers.Response{Content: "ok", RawStopReason: "stop", PromptTokens: 150, OutputTokens: 5, CacheCreationTokens: 7},
	)
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{TaskID: "u1", Agent: "coder", Instruction: "x", Constraints: TaskConstraints{MaxTurns: 4}}, pol, mock, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("exit %d: %s", res.ExitCode, res.Output)
	}
	var sum, n int
	wantReason := []string{"tool_use", "end_turn"}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		if ev["t"] != "stop" {
			continue
		}
		n++
		if int(ev["turn"].(float64)) != n || ev["reason"] != wantReason[n-1] {
			t.Fatalf("turn %d event wrong: %v", n, ev)
		}
		sum += int(ev["total_tokens"].(float64))
		cum := ev["cumulative"].(map[string]any)
		if int(cum["total_tokens"].(float64)) != sum {
			t.Fatalf("cumulative %v != running sum %d", cum, sum)
		}
	}
	if n != res.Turns {
		t.Fatalf("stop events %d != turns %d", n, res.Turns)
	}
	if sum != res.Usage.TotalTokens || sum != 265 {
		t.Fatalf("sum %d vs usage %d", sum, res.Usage.TotalTokens)
	}
	if res.Usage.CacheReadTokens != 40 || res.Usage.CacheCreationTokens != 7 {
		t.Fatalf("cache usage %+v", res.Usage)
	}
}

func TestReasoningTokensReachStopAndDoneNotDoubleCounted(t *testing.T) {
	pol := policy.DefaultPolicyConfig(t.TempDir())
	mock := providers.NewScriptedMockProvider(
		providers.Response{Content: "ok", RawStopReason: "stop", PromptTokens: 100, OutputTokens: 50, ReasoningTokens: 30},
	)
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{TaskID: "r1", Agent: "coder", Instruction: "x", Constraints: TaskConstraints{MaxTurns: 2}}, pol, mock, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("exit %d: %s", res.ExitCode, res.Output)
	}
	if res.Usage.ReasoningTokens != 30 || res.Usage.CompletionTokens != 50 || res.Usage.TotalTokens != 150 {
		t.Fatalf("usage %+v", res.Usage)
	}
	var sawStop, sawDone bool
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		switch ev["t"] {
		case "stop":
			sawStop = true
			if ev["reasoning_tokens"] != float64(30) || ev["output_tokens"] != float64(50) || ev["total_tokens"] != float64(150) {
				t.Fatalf("stop event %v", ev)
			}
		case "done":
			sawDone = true
			u := ev["usage"].(map[string]any)
			if u["reasoning_tokens"] != float64(30) || u["completion_tokens"] != float64(50) {
				t.Fatalf("done usage %v", u)
			}
		}
	}
	if !sawStop || !sawDone {
		t.Fatal("missing stop/done event")
	}
	// The TaskResult JSON (result file / loom.result data.usage) carries it too.
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Usage           map[string]any `json:"usage"`
		CumulativeUsage map[string]any `json:"cumulative_usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	for k, u := range map[string]map[string]any{"usage": out.Usage, "cumulative_usage": out.CumulativeUsage} {
		if u["reasoning_tokens"] != float64(30) || u["completion_tokens"] != float64(50) || u["total_tokens"] != float64(150) {
			t.Fatalf("result %s = %v", k, u)
		}
	}
}
