package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

const testSchema = `{"type":"object","required":["answer"],"additionalProperties":false,"properties":{"answer":{"type":"integer"}}}`

func stop(content string) providers.Response {
	return providers.Response{Content: content, RawStopReason: "stop"}
}

func runSchema(t *testing.T, mock *providers.ScriptedMockProvider, schema string, retries *int) (TaskResult, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	spec := TaskSpec{
		TaskID:      "schema",
		Instruction: "answer",
		Constraints: TaskConstraints{MaxTurns: 10, OutputSchema: json.RawMessage(schema), OutputSchemaRetries: retries},
	}
	res := RunTask(context.Background(), spec, policy.DefaultPolicyConfig(t.TempDir()), mock, trace.NewWriter(&buf))
	return res, &buf
}

func validationEvents(t *testing.T, buf *bytes.Buffer) []map[string]any {
	var out []map[string]any
	for _, ev := range traceEvents(t, buf) {
		if ev["t"] == "output_validation" {
			out = append(out, ev)
		}
	}
	return out
}

func TestOutputSchemaValidPasses(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop("```json\n{\"answer\": 42}\n```"))
	res, buf := runSchema(t, mock, testSchema, nil)
	if res.Status != "success" || res.ExitCode != policy.ExitOK {
		t.Fatalf("got %s/%d: %s", res.Status, res.ExitCode, res.Output)
	}
	if res.Output != `{"answer": 42}` {
		t.Fatalf("output = %q, want the unfenced JSON", res.Output)
	}
	evs := validationEvents(t, buf)
	if len(evs) != 1 || evs[0]["ok"] != true || evs[0]["attempt"] != float64(1) {
		t.Fatalf("events = %v", evs)
	}
	// The schema is told to the model in the first user message.
	if first := mock.RecordedMsgs[0][0].Content; !strings.Contains(first, `"required":["answer"]`) {
		t.Fatalf("schema missing from first prompt: %q", first)
	}
}

func TestOutputSchemaRetryThenSuccess(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop("the answer is 42"), stop(`{"answer":"x"}`), stop(`{"answer":42}`))
	res, buf := runSchema(t, mock, testSchema, nil)
	if res.Status != "success" || res.Output != `{"answer":42}` || res.Turns != 3 {
		t.Fatalf("got %s turns=%d output=%q", res.Status, res.Turns, res.Output)
	}
	evs := validationEvents(t, buf)
	if len(evs) != 3 || evs[0]["ok"] != false || evs[0]["will_retry"] != true || evs[1]["ok"] != false || evs[2]["ok"] != true || evs[2]["attempt"] != float64(3) {
		t.Fatalf("events = %v", evs)
	}
	// The validation error reaches the model on the next turn.
	last := mock.RecordedMsgs[2]
	fb := last[len(last)-1]
	if fb.Role != "user" || !strings.Contains(fb.Content, "$.answer: expected type integer, got string") {
		t.Fatalf("feedback = %+v", fb)
	}
	assertSingleDone(t, buf, "success")
}

func TestOutputSchemaPersistentlyInvalidFails(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop("nope"), stop("still nope"), stop("{}"), stop(`{"answer":1}`))
	res, buf := runSchema(t, mock, testSchema, nil) // default 2 retries = 3 attempts
	if res.Status != "output_schema_invalid" || res.ExitCode != policy.ExitTaskFail {
		t.Fatalf("got %s/%d: %s", res.Status, res.ExitCode, res.Output)
	}
	if !strings.Contains(res.LastError, `missing required property "answer"`) {
		t.Fatalf("last_error = %q", res.LastError)
	}
	evs := validationEvents(t, buf)
	if len(evs) != 3 || evs[2]["will_retry"] != false {
		t.Fatalf("events = %v", evs)
	}
	if len(mock.RecordedMsgs) != 3 {
		t.Fatalf("model calls = %d, want 3", len(mock.RecordedMsgs))
	}
	assertSingleDone(t, buf, "output_schema_invalid")
}

func TestOutputSchemaRetriesZero(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop("nope"), stop(`{"answer":1}`))
	res, _ := runSchema(t, mock, testSchema, intPtr(0))
	if res.Status != "output_schema_invalid" || len(mock.RecordedMsgs) != 1 {
		t.Fatalf("got %s after %d calls", res.Status, len(mock.RecordedMsgs))
	}
}

func TestOutputSchemaUnsupportedKeywordIsHarnessError(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop(`{}`))
	res, _ := runSchema(t, mock, `{"oneOf":[{}]}`, nil)
	if res.Status != "harness_error" || res.ExitCode != policy.ExitHarnessErr || !strings.Contains(res.Output, `"oneOf"`) {
		t.Fatalf("got %s/%d: %s", res.Status, res.ExitCode, res.Output)
	}
	if len(mock.RecordedMsgs) != 0 {
		t.Fatal("provider must not be called")
	}
}

func TestOutputSchemaOffByDefault(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop("plain text"))
	res, buf := runSchema(t, mock, "", nil)
	if res.Status != "success" || res.Output != "plain text" || len(validationEvents(t, buf)) != 0 {
		t.Fatalf("got %s %q", res.Status, res.Output)
	}
	if strings.Contains(mock.RecordedMsgs[0][0].Content, "JSON Schema") {
		t.Fatal("prompt must be unchanged without a schema")
	}
}
