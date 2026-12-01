package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

func TestToolErrorsDefaultUnlimited(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	pol.AllowCommands = [][]string{{"echo"}}

	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "run_command", map[string]any{"argv": []string{"tail", "-5", "a.txt"}}),
		toolCallResp("2", "run_command", map[string]any{"argv": []string{"cut", "-d,", "a.txt"}}),
		toolCallResp("3", "run_command", map[string]any{"argv": []string{"grep", "x", "a.txt"}}),
		toolCallResp("4", "run_command", map[string]any{"argv": []string{"sed", "s/a/b/", "a.txt"}}),
		toolCallResp("5", "run_command", map[string]any{"argv": []string{"awk", "{print}", "a.txt"}}),
		toolCallResp("6", "run_command", map[string]any{"argv": []string{"echo", "ok"}}),
		providers.Response{Content: "finished", RawStopReason: "stop"},
	)
	var buf bytes.Buffer
	spec := TaskSpec{
		TaskID:      "err-unlim",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 10},
	}
	res := RunTask(context.Background(), spec, pol, mock, trace.NewWriter(&buf))
	if res.Status != "success" || res.ExitCode != policy.ExitOK {
		t.Fatalf("got %s/%d (%s)", res.Status, res.ExitCode, res.Output)
	}
	done := assertSingleDone(t, &buf, "success")
	if done["tool_errors_total"] != float64(5) {
		t.Fatalf("done.tool_errors_total = %v, want 5", done["tool_errors_total"])
	}

	// Verify tool_result trace fields and absence of strike-limit counter text.
	var toolEvs []map[string]any
	for _, ev := range traceEvents(t, &buf) {
		if ev["t"] == "tool_result" {
			toolEvs = append(toolEvs, ev)
		}
	}
	if len(toolEvs) != 6 {
		t.Fatalf("tool_result count = %d, want 6", len(toolEvs))
	}
	for i := 0; i < 5; i++ {
		if toolEvs[i]["is_error"] != true || toolEvs[i]["consecutive_errors"] != float64(i+1) {
			t.Fatalf("tool_result[%d] = %v", i, toolEvs[i])
		}
	}
	if toolEvs[5]["is_error"] != false || toolEvs[5]["consecutive_errors"] != float64(0) {
		t.Fatalf("tool_result[5] = %v", toolEvs[5])
	}
	for _, turnMsgs := range mock.RecordedMsgs {
		for _, m := range turnMsgs {
			if strings.Contains(m.Content, "the run ends at") {
				t.Fatalf("unexpected strike-limit warning when unlimited: %q", m.Content)
			}
		}
	}
}

func TestToolErrorsOptInLimitWithWarning(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	pol.AllowCommands = [][]string{{"echo"}}

	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "run_command", map[string]any{"argv": []string{"tail", "-5", "a.txt"}}),
		toolCallResp("2", "run_command", map[string]any{"argv": []string{"cut", "-d,", "a.txt"}}),
		toolCallResp("3", "run_command", map[string]any{"argv": []string{"grep", "x", "a.txt"}}),
	)
	limit := 3
	var buf bytes.Buffer
	spec := TaskSpec{
		TaskID:      "err-limit",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 10, MaxConsecutiveToolErrors: &limit},
	}
	res := RunTask(context.Background(), spec, pol, mock, trace.NewWriter(&buf))
	if res.Status != "tool_error_strikes" || res.ExitCode != policy.ExitTaskFail {
		t.Fatalf("got %s/%d, want tool_error_strikes/1", res.Status, res.ExitCode)
	}
	// On turn 3, the 2nd error result sent to the model must contain "the run ends at 3".
	t3Last := mock.RecordedMsgs[2][len(mock.RecordedMsgs[2])-1]
	if !strings.Contains(t3Last.Content, "the run ends at 3") {
		t.Fatalf("2nd error result = %q, want 'the run ends at 3'", t3Last.Content)
	}
}

func TestRepeatedIdenticalFailingCallHint(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	sameArgs := map[string]any{"path": "missing.txt"}
	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "read_file", sameArgs),
		toolCallResp("2", "read_file", sameArgs),
		providers.Response{Content: "recovered", RawStopReason: "stop"},
	)
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		TaskID:      "repeat-hint",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 6},
	}, pol, mock, trace.NewWriter(&buf))
	if res.Status != "success" || res.ExitCode != policy.ExitOK {
		t.Fatalf("got %s/%d", res.Status, res.ExitCode)
	}
	// Turn 3 sees the 2nd tool result.
	t3Last := mock.RecordedMsgs[2][len(mock.RecordedMsgs[2])-1]
	if !strings.Contains(t3Last.Content, "this exact call failed 2 times") {
		t.Fatalf("2nd identical error result = %q", t3Last.Content)
	}
}

func TestFatalViolationStillExits2(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	pol.PHIMode = true // path escape stays fatal in PHI mode (3f5c25f)
	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "read_file", map[string]any{"path": "../outside.txt"}),
	)
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		TaskID:      "fatal",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 4},
	}, pol, mock, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitHarnessErr || res.Status != "policy_violation" {
		t.Fatalf("got %s/%d, want policy_violation/2", res.Status, res.ExitCode)
	}
}

func TestUnlimitedToolErrorsBoundedByMaxTurns(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	var script []providers.Response
	for i := 0; i < 6; i++ {
		script = append(script, toolCallResp("c", "read_file", map[string]any{"path": "missing.txt"}))
	}
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		TaskID:      "unlim-bounded",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 5},
	}, pol, providers.NewScriptedMockProvider(script...), trace.NewWriter(&buf))
	if res.Status != "max_turns_exhausted" || res.ExitCode != policy.ExitTaskFail {
		t.Fatalf("got %s/%d, want max_turns_exhausted/1", res.Status, res.ExitCode)
	}
	if res.TurnsUsed != 5 || res.MaxTurns != 5 {
		t.Fatalf("turns_used=%d max_turns=%d, want 5/5", res.TurnsUsed, res.MaxTurns)
	}
	done := assertSingleDone(t, &buf, "max_turns_exhausted")
	if done["tool_errors_total"] != float64(5) || done["last_tool_ok"] != false {
		t.Fatalf("done trace fields = %v", done)
	}
}

func lastToolContent(mock *providers.ScriptedMockProvider, turn int) string {
	m := mock.RecordedMsgs[turn]
	return m[len(m)-1].Content
}

func TestMaxRepeatCallsStopsIdenticalSuccessfulCalls(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol := policy.DefaultPolicyConfig(ws)
	same := map[string]any{"path": "a.txt"}
	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "read_file", same),
		toolCallResp("2", "read_file", same),
		toolCallResp("3", "read_file", same),
		toolCallResp("4", "read_file", same),
		providers.Response{Content: "never reached", RawStopReason: "stop"},
	)
	limit := 3
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		TaskID:      "repeat-ok",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 10, MaxRepeatCalls: &limit},
	}, pol, mock, trace.NewWriter(&buf))
	if res.Status != "repeated_call" || res.ExitCode != policy.ExitTaskFail {
		t.Fatalf("got %s/%d (%s), want repeated_call/1", res.Status, res.ExitCode, res.Output)
	}
	if res.Turns != 3 {
		t.Fatalf("turns = %d, want 3", res.Turns)
	}
	// Warning at N-1: the 2nd result (seen on turn 3) carries it; the 1st does not.
	if strings.Contains(lastToolContent(mock, 1), "identical calls") {
		t.Fatalf("1st result has warning: %q", lastToolContent(mock, 1))
	}
	if !strings.Contains(lastToolContent(mock, 2), "the run ends at 3 identical calls") {
		t.Fatalf("2nd result = %q, want warning", lastToolContent(mock, 2))
	}
	var found map[string]any
	for _, ev := range traceEvents(t, &buf) {
		if ev["t"] == "repeated_call" {
			found = ev
		}
	}
	if found == nil || found["count"] != float64(3) || found["limit"] != float64(3) || found["name"] != "read_file" {
		t.Fatalf("repeated_call event = %v", found)
	}
	done := assertSingleDone(t, &buf, "repeated_call")
	if done["reason"] != "repeated_call" {
		t.Fatalf("done.reason = %v", done["reason"])
	}
}

func TestMaxRepeatCallsDifferentArgsReset(t *testing.T) {
	ws := t.TempDir()
	for _, n := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(ws, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol := policy.DefaultPolicyConfig(ws)
	a := map[string]any{"path": "a.txt"}
	b := map[string]any{"path": "b.txt"}
	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "read_file", a),
		toolCallResp("2", "read_file", a),
		toolCallResp("3", "read_file", b), // resets
		toolCallResp("4", "read_file", a),
		toolCallResp("5", "read_file", a),
		providers.Response{Content: "done", RawStopReason: "stop"},
	)
	limit := 3
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		TaskID:      "repeat-reset",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 10, MaxRepeatCalls: &limit},
	}, pol, mock, trace.NewWriter(&buf))
	if res.Status != "success" {
		t.Fatalf("got %s (%s), want success", res.Status, res.Output)
	}
}

func TestMaxRepeatCallsOneClampsToTwo(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol := policy.DefaultPolicyConfig(ws)
	same := map[string]any{"path": "a.txt"}
	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "read_file", same),
		toolCallResp("2", "read_file", same),
		providers.Response{Content: "never reached", RawStopReason: "stop"},
	)
	limit := 1
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		TaskID:      "repeat-one",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 10, MaxRepeatCalls: &limit},
	}, pol, mock, trace.NewWriter(&buf))
	if res.Status != "repeated_call" || res.Turns != 2 {
		t.Fatalf("got %s turns=%d (%s), want repeated_call after 2 calls", res.Status, res.Turns, res.Output)
	}
	// The first call's result carries the warning: the model got one warned attempt.
	if !strings.Contains(lastToolContent(mock, 1), "the run ends at 2 identical calls") {
		t.Fatalf("1st result = %q, want warning", lastToolContent(mock, 1))
	}
}

func TestMaxRepeatCallsDefaultOff(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol := policy.DefaultPolicyConfig(ws)
	same := map[string]any{"path": "a.txt"}
	var script []providers.Response
	for i := 0; i < 8; i++ {
		script = append(script, toolCallResp(strconv.Itoa(i), "read_file", same))
	}
	script = append(script, providers.Response{Content: "done", RawStopReason: "stop"})
	mock := providers.NewScriptedMockProvider(script...)
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		TaskID:      "repeat-off",
		Instruction: "go",
		Constraints: TaskConstraints{MaxTurns: 12},
	}, pol, mock, trace.NewWriter(&buf))
	if res.Status != "success" {
		t.Fatalf("got %s (%s), want success with guard off", res.Status, res.Output)
	}
	for _, turnMsgs := range mock.RecordedMsgs {
		for _, m := range turnMsgs {
			if strings.Contains(m.Content, "identical calls") {
				t.Fatalf("unexpected repeat warning when off: %q", m.Content)
			}
		}
	}
}
