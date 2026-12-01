package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// run_script traces like run_command: tool = run_script, redacted argv = interpreter + path + args,
// exit_code on the result, and a refusal as policy_violation_recovered with tool run_script.
func TestRunScriptTraceConventions(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	pol.AllowCommands = [][]string{{"cat"}}
	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "run_script", map[string]any{"path": "s.txt", "content": "hi\n", "interpreter": []any{"cat"}}),
		toolCallResp("2", "run_script", map[string]any{"path": "t.txt", "content": "x", "interpreter": []any{"rm"}, "args": []any{"--token", "sekrit"}}),
		providers.Response{Content: "done", RawStopReason: "stop"},
	)
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{Instruction: "go"}, pol, mock, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("%s/%d: %s", res.Status, res.ExitCode, res.Output)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "s.txt")); err != nil || string(b) != "hi\n" {
		t.Fatalf("script not written: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "t.txt")); err == nil {
		t.Fatal("a refused interpreter must not write the script")
	}
	var calls, results, violations []map[string]any
	for _, ev := range traceEvents(t, &buf) {
		switch ev["t"] {
		case "tool_call":
			calls = append(calls, ev)
		case "tool_result":
			results = append(results, ev)
		case "policy_violation_recovered":
			violations = append(violations, ev)
		}
	}
	if len(calls) != 2 || calls[0]["name"] != "run_script" || calls[0]["argv"].([]any)[0] != "cat" || calls[0]["argv"].([]any)[1] != "s.txt" {
		t.Fatalf("tool_call argv: %v", calls)
	}
	if a := calls[1]["argv"].([]any); len(a) != 4 || a[3] != "***" {
		t.Fatalf("secret arg not redacted: %v", a)
	}
	if results[0]["exit_code"] != float64(0) {
		t.Fatalf("tool_result lacks exit_code: %v", results[0])
	}
	if len(violations) != 1 || violations[0]["kind"] != "allowlist" || violations[0]["tool"] != "run_script" {
		t.Fatalf("violations: %v", violations)
	}
}
