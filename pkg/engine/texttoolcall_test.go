package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

var offeredTools = map[string]bool{"read_file": true, "list_dir": true}

func TestDetectTextToolCall(t *testing.T) {
	match := map[string]string{
		"bare":            `{"name":"read_file","arguments":{"path":"a.txt"}}`,
		"padded":          "  \n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.txt\"}}\n",
		"parameters":      `{"name":"read_file","parameters":{"path":"a.txt"}}`,
		"input":           `{"tool":"read_file","input":{"path":"a.txt"}}`,
		"function string": `{"function":"read_file","arguments":{"path":"a.txt"}}`,
		"openai shape":    `{"type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}`,
		"string args":     `{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}`,
		"empty args":      `{"name":"list_dir","arguments":{}}`,
		"fenced json":     "```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}\n```",
		"fenced bare":     "```\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}\n```",
		"tool_call tag":   "<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}\n</tool_call>",
		"two tags":        "<tool_call>{\"name\":\"read_file\",\"arguments\":{}}</tool_call>\n<tool_call>{\"name\":\"list_dir\",\"arguments\":{}}</tool_call>",
		"call tag":        "<|call|>{\"name\":\"read_file\",\"arguments\":{}}<|/call|>",
		"harmony suffix":  "{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}<|call|>",
		"array":           `[{"name":"read_file","arguments":{}},{"name":"list_dir","arguments":{}}]`,
	}
	for name, c := range match {
		if got := detectTextToolCall(c, offeredTools); got == nil {
			t.Errorf("%s: expected a match for %q", name, c)
		}
	}
	miss := map[string]string{
		"empty":             ``,
		"prose":             `I will call read_file now.`,
		"prose with json":   `Here is the call: {"name":"read_file","arguments":{"path":"a"}} done.`,
		"unknown tool":      `{"name":"delete_everything","arguments":{}}`,
		"no arguments":      `{"name":"read_file"}`,
		"args not object":   `{"name":"read_file","arguments":["a"]}`,
		"args bad string":   `{"name":"read_file","arguments":"path=a"}`,
		"unrelated json":    `{"answer":42,"items":[1,2]}`,
		"name only mention": `{"name":"read_file is useful","arguments":{}}`,
		"array with other":  `[{"name":"read_file","arguments":{}},{"name":"nope","arguments":{}}]`,
		"empty array":       `[]`,
		"tag trailing":      "<tool_call>{\"name\":\"read_file\",\"arguments\":{}}</tool_call> and then I stop",
		"unclosed tag":      "<tool_call>{\"name\":\"read_file\",\"arguments\":{}}",
		"two json objects":  `{"name":"read_file","arguments":{}} {"name":"list_dir","arguments":{}}`,
		"fence plus prose":  "Sure:\n```json\n{\"name\":\"read_file\",\"arguments\":{}}\n```",
		"double fence":      "```json\n```json\n{\"name\":\"read_file\",\"arguments\":{}}\n```\n```",
		"code in fence":     "```go\nfmt.Println(1)\n```",
	}
	for name, c := range miss {
		if got := detectTextToolCall(c, offeredTools); got != nil {
			t.Errorf("%s: unexpected match %v for %q", name, got, c)
		}
	}
	if detectTextToolCall(`{"name":"read_file","arguments":{}}`, nil) != nil {
		t.Error("no offered tools must never match")
	}
}

const textCall = `{"name":"read_file","arguments":{"path":"a.txt"}}`

func runText(t *testing.T, mock *providers.ScriptedMockProvider, c TaskConstraints) (TaskResult, *bytes.Buffer) {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if c.MaxTurns == 0 {
		c.MaxTurns = 10
	}
	spec := TaskSpec{TaskID: "text-call", Instruction: "go", Constraints: c}
	res := RunTask(context.Background(), spec, policy.DefaultPolicyConfig(ws), mock, trace.NewWriter(&buf))
	return res, &buf
}

func textEvents(t *testing.T, buf *bytes.Buffer) []map[string]any {
	var out []map[string]any
	for _, ev := range traceEvents(t, buf) {
		if ev["t"] == "text_tool_call" {
			out = append(out, ev)
		}
	}
	return out
}

func TestTextToolCallNudgeThenNativeCall(t *testing.T) {
	mock := providers.NewScriptedMockProvider(
		stop(textCall),
		toolCallResp("1", "read_file", map[string]any{"path": "a.txt"}),
		stop("done: hello"),
	)
	res, buf := runText(t, mock, TaskConstraints{})
	if res.Status != "success" || res.Output != "done: hello" || res.Turns != 3 {
		t.Fatalf("got %s turns=%d output=%q", res.Status, res.Turns, res.Output)
	}
	evs := textEvents(t, buf)
	if len(evs) != 1 || evs[0]["name"] != "read_file" || evs[0]["nudge"] != float64(1) || evs[0]["limit"] != float64(2) || evs[0]["turn"] != float64(1) {
		t.Fatalf("events = %v", evs)
	}
	// The notice is visible to the model on turn 2; the native call then executed.
	second := mock.RecordedMsgs[1]
	if n := second[len(second)-1]; n.Role != "user" || !strings.Contains(n.Content, "tool-calling interface") {
		t.Fatalf("notice missing: %+v", n)
	}
	executed := false
	for _, ev := range traceEvents(t, buf) {
		if ev["t"] == "tool_result" && ev["name"] == "read_file" && ev["is_error"] == false {
			executed = true
		}
	}
	if !executed {
		t.Fatal("native read_file call not executed")
	}
	assertSingleDone(t, buf, "success")
}

func TestTextToolCallAcceptedAfterLimit(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop(textCall), stop(textCall), stop(textCall), stop("unreached"))
	res, buf := runText(t, mock, TaskConstraints{})
	if res.Status != "success" || res.ExitCode != policy.ExitOK || res.Output != textCall || res.Turns != 3 {
		t.Fatalf("got %s turns=%d output=%q", res.Status, res.Turns, res.Output)
	}
	if evs := textEvents(t, buf); len(evs) != 2 || evs[1]["nudge"] != float64(2) {
		t.Fatalf("events = %v", evs)
	}
	assertSingleDone(t, buf, "success")
}

func TestTextToolCallCustomLimitAndOff(t *testing.T) {
	one, zero := 1, 0
	mock := providers.NewScriptedMockProvider(stop(textCall), stop(textCall))
	res, buf := runText(t, mock, TaskConstraints{MaxTextToolCallNudges: &one})
	if res.Status != "success" || res.Turns != 2 || len(textEvents(t, buf)) != 1 {
		t.Fatalf("limit 1: %s turns=%d", res.Status, res.Turns)
	}
	mock = providers.NewScriptedMockProvider(stop(textCall))
	res, buf = runText(t, mock, TaskConstraints{MaxTextToolCallNudges: &zero})
	if res.Status != "success" || res.Turns != 1 || res.Output != textCall || len(textEvents(t, buf)) != 0 {
		t.Fatalf("off: %s turns=%d", res.Status, res.Turns)
	}
}

func TestTextToolCallNotNudged(t *testing.T) {
	for name, answer := range map[string]string{
		"mentions tool": "I read the file with read_file and it says hello.",
		"unrelated":     `{"answer": 42}`,
		"unknown tool":  `{"name":"delete_everything","arguments":{}}`,
		"embedded":      `To read it call {"name":"read_file","arguments":{"path":"a.txt"}} as shown.`,
	} {
		mock := providers.NewScriptedMockProvider(stop(answer))
		res, buf := runText(t, mock, TaskConstraints{})
		if res.Status != "success" || res.Turns != 1 || res.Output != answer || len(textEvents(t, buf)) != 0 {
			t.Errorf("%s: %s turns=%d events=%v", name, res.Status, res.Turns, textEvents(t, buf))
		}
	}
}

func TestTextToolCallVariantsNudged(t *testing.T) {
	for name, text := range map[string]string{
		"fenced":   "```json\n" + textCall + "\n```",
		"wrapper":  "<tool_call>\n" + textCall + "\n</tool_call>",
		"call tag": "<|call|>" + textCall + "<|/call|>",
	} {
		mock := providers.NewScriptedMockProvider(stop(text), stop("final"))
		res, buf := runText(t, mock, TaskConstraints{})
		if res.Status != "success" || res.Output != "final" || len(textEvents(t, buf)) != 1 {
			t.Errorf("%s: %s output=%q", name, res.Status, res.Output)
		}
	}
}

func TestTextToolCallNotNudgedOnLastTurn(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop(textCall))
	res, buf := runText(t, mock, TaskConstraints{MaxTurns: 1})
	if res.Status != "success" || res.Output != textCall || len(textEvents(t, buf)) != 0 {
		t.Fatalf("got %s %q", res.Status, res.Output)
	}
}

func TestTextToolCallBeforeOutputSchema(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop(textCall), stop(`{"answer":42}`))
	res, buf := runSchema(t, mock, testSchema, nil)
	if res.Status != "success" || res.Output != `{"answer":42}` || res.Turns != 2 {
		t.Fatalf("got %s turns=%d output=%q", res.Status, res.Turns, res.Output)
	}
	if len(textEvents(t, buf)) != 1 {
		t.Fatalf("text events = %v", textEvents(t, buf))
	}
	// The text call was not counted as an invalid answer: one validation, attempt 1, ok.
	evs := validationEvents(t, buf)
	if len(evs) != 1 || evs[0]["ok"] != true || evs[0]["attempt"] != float64(1) {
		t.Fatalf("validation events = %v", evs)
	}
}
