package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// truncatedWrite is a response cut off at max_output_tokens that carries a write_file call.
func truncatedWrite(text string) providers.Response {
	return providers.Response{
		Content:       text,
		RawStopReason: "max_tokens",
		OutputTokens:  100,
		ToolCalls:     []compact.ToolCall{{ID: "w", Name: "write_file", Arguments: map[string]any{"path": "big.txt", "content": "partial"}}},
	}
}

func runTrunc(t *testing.T, mock *providers.ScriptedMockProvider, c TaskConstraints) (TaskResult, *bytes.Buffer, string) {
	t.Helper()
	ws := t.TempDir()
	var buf bytes.Buffer
	if c.MaxTurns == 0 {
		c.MaxTurns = 10
	}
	spec := TaskSpec{TaskID: "trunc", Instruction: "go", Constraints: c}
	res := RunTask(context.Background(), spec, policy.DefaultPolicyConfig(ws), mock, trace.NewWriter(&buf))
	return res, &buf, ws
}

func truncEvents(t *testing.T, buf *bytes.Buffer) []map[string]any {
	var out []map[string]any
	for _, ev := range traceEvents(t, buf) {
		if ev["t"] == "output_truncated" {
			out = append(out, ev)
		}
	}
	return out
}

func TestTruncationRecovered(t *testing.T) {
	mock := providers.NewScriptedMockProvider(truncatedWrite("writing the module"), stop("done"))
	res, buf, ws := runTrunc(t, mock, TaskConstraints{MaxOutputTokens: 1234})
	if res.Status != "success" || res.Output != "done" || res.Turns != 2 {
		t.Fatalf("got %s turns=%d output=%q", res.Status, res.Turns, res.Output)
	}
	if _, err := os.Stat(filepath.Join(ws, "big.txt")); err == nil {
		t.Fatal("truncated write_file call was executed")
	}
	for _, ev := range traceEvents(t, buf) {
		if ev["t"] == "tool_call" {
			t.Fatalf("unexpected tool_call event: %v", ev)
		}
	}
	evs := truncEvents(t, buf)
	if len(evs) != 1 || evs[0]["turn"] != float64(1) || evs[0]["count"] != float64(1) ||
		evs[0]["limit"] != float64(2) || evs[0]["max_output_tokens"] != float64(1234) {
		t.Fatalf("events = %v", evs)
	}
	// Turn 2 sees the truncated text (no tool calls) and the notice.
	second := mock.RecordedMsgs[1]
	n := len(second)
	if a := second[n-2]; a.Role != "assistant" || a.Content != "writing the module" || len(a.ToolCalls) != 0 {
		t.Fatalf("assistant msg = %+v", a)
	}
	if u := second[n-1]; u.Role != "user" || !strings.Contains(u.Content, "cut off at 1234 output tokens") ||
		!strings.Contains(u.Content, "NOT executed") || !strings.Contains(u.Content, "edit_file") {
		t.Fatalf("notice = %+v", u)
	}
	// The truncated turn's usage is counted.
	if res.Usage.CompletionTokens < 100 {
		t.Fatalf("truncated turn usage lost: %+v", res.Usage)
	}
	assertSingleDone(t, buf, "success")
}

func TestTruncationEmptyTextUsesPlaceholder(t *testing.T) {
	mock := providers.NewScriptedMockProvider(truncatedWrite(""), stop("done"))
	res, _, _ := runTrunc(t, mock, TaskConstraints{})
	if res.Status != "success" {
		t.Fatalf("got %s", res.Status)
	}
	second := mock.RecordedMsgs[1]
	if a := second[len(second)-2]; a.Role != "assistant" || a.Content != truncatedPlaceholder {
		t.Fatalf("assistant msg = %+v", a)
	}
}

func TestTruncationEndsAfterDefaultLimit(t *testing.T) {
	mock := providers.NewScriptedMockProvider(
		truncatedWrite("a"), truncatedWrite("b"), truncatedWrite("c"), stop("unreached"))
	res, buf, _ := runTrunc(t, mock, TaskConstraints{})
	if res.Status != "max_tokens" || res.ExitCode != policy.ExitTaskFail || res.Turns != 3 {
		t.Fatalf("got %s/%d turns=%d", res.Status, res.ExitCode, res.Turns)
	}
	if !strings.Contains(res.Output, "response truncated at max_output_tokens") {
		t.Fatalf("hint missing: %q", res.Output)
	}
	if evs := truncEvents(t, buf); len(evs) != 2 || evs[1]["count"] != float64(2) {
		t.Fatalf("events = %v", evs)
	}
	assertSingleDone(t, buf, "max_tokens")
}

func TestTruncationLimitZeroIsOldBehaviour(t *testing.T) {
	zero := 0
	mock := providers.NewScriptedMockProvider(truncatedWrite("a"), stop("unreached"))
	res, buf, ws := runTrunc(t, mock, TaskConstraints{MaxOutputTruncations: &zero})
	if res.Status != "max_tokens" || res.Turns != 1 || len(truncEvents(t, buf)) != 0 {
		t.Fatalf("got %s turns=%d", res.Status, res.Turns)
	}
	if _, err := os.Stat(filepath.Join(ws, "big.txt")); err == nil {
		t.Fatal("truncated write_file call was executed")
	}
}

func TestTruncationNotRecoveredOnLastTurn(t *testing.T) {
	mock := providers.NewScriptedMockProvider(truncatedWrite("a"), stop("unreached"))
	res, buf, _ := runTrunc(t, mock, TaskConstraints{MaxTurns: 1})
	if res.Status != "max_tokens" || res.Turns != 1 || len(truncEvents(t, buf)) != 0 {
		t.Fatalf("got %s turns=%d", res.Status, res.Turns)
	}
}

func TestTruncationRecoveryThenCheckpointResumable(t *testing.T) {
	// A truncation on turn 1 then a tool-call turn: the checkpoint written after turn 2 holds
	// the truncated exchange (assistant text without tool calls + notice), so resume starts from valid messages.
	mock := providers.NewScriptedMockProvider(truncatedWrite("part"), toolCallResp("1", "list_dir", map[string]any{"path": "."}), stop("done"))
	var cps []Checkpoint
	ws := t.TempDir()
	var buf bytes.Buffer
	spec := TaskSpec{TaskID: "trunc-cp", Instruction: "go", Constraints: TaskConstraints{MaxTurns: 10}}
	res := RunTaskWithOptions(context.Background(), spec, policy.DefaultPolicyConfig(ws), mock, trace.NewWriter(&buf),
		RunOptions{OnCheckpoint: func(c Checkpoint) { cps = append(cps, c) }})
	if res.Status != "success" || len(cps) == 0 {
		t.Fatalf("got %s checkpoints=%d", res.Status, len(cps))
	}
	msgs := cps[0].Msgs
	var sawAssistant, sawNotice bool
	for _, m := range msgs {
		if m.Role == "assistant" && m.Content == "part" && len(m.ToolCalls) == 0 {
			sawAssistant = true
		}
		if m.Role == "user" && strings.Contains(m.Content, "cut off at") {
			sawNotice = true
		}
	}
	if !sawAssistant || !sawNotice {
		t.Fatalf("checkpoint lacks truncation exchange: %+v", msgs)
	}
}
