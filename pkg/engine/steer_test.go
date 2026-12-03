package engine

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// fakeInbox hands out one scripted batch per poll and counts the polls.
type fakeInbox struct {
	batches [][]string
	polls   int
}

func (f *fakeInbox) poll() []string {
	f.polls++
	if f.polls > len(f.batches) {
		return nil
	}
	return f.batches[f.polls-1]
}

func runSteer(t *testing.T, mock *providers.ScriptedMockProvider, in *fakeInbox, maxTurns int) (TaskResult, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	spec := TaskSpec{TaskID: "steer", Instruction: "go", Constraints: TaskConstraints{MaxTurns: maxTurns}}
	res := RunTaskWithOptions(context.Background(), spec, policy.DefaultPolicyConfig(t.TempDir()), mock, trace.NewWriter(&buf),
		RunOptions{Steer: in.poll})
	return res, &buf
}

func steerEvents(t *testing.T, buf *bytes.Buffer) []map[string]any {
	var out []map[string]any
	for _, ev := range traceEvents(t, buf) {
		if ev["t"] == "turn_notice" && ev["kind"] == "steer" {
			out = append(out, ev)
		}
	}
	return out
}

func TestSteerAppearsBeforeNextModelCall(t *testing.T) {
	mock := providers.NewScriptedMockProvider(toolTurn(1), stop("done"))
	// poll 1 (before call 1): nothing; poll 2 (before call 2, after the tool call): one steer.
	in := &fakeInbox{batches: [][]string{nil, {"STEER-ME change course"}}}
	res, buf := runSteer(t, mock, in, 10)
	if res.Status != "success" || res.Turns != 2 {
		t.Fatalf("got %s turns=%d", res.Status, res.Turns)
	}
	first, second := mock.RecordedMsgs[0], mock.RecordedMsgs[1]
	if strings.Contains(first[len(first)-1].Content, "STEER-ME") {
		t.Fatal("steer leaked into the first model call")
	}
	last := second[len(second)-1]
	if last.Role != "user" || last.Content != "STEER-ME change course" {
		t.Fatalf("second call did not end with the steer: %+v", last)
	}
	if prev := second[len(second)-2]; prev.Role != "tool" {
		t.Fatalf("steer must follow the tool result, got %+v", prev)
	}
	evs := steerEvents(t, buf)
	if len(evs) != 1 || evs[0]["turn"] != float64(2) || evs[0]["count"] != float64(1) || evs[0]["bytes"] != float64(len("STEER-ME change course")) {
		t.Fatalf("events = %v", evs)
	}
	if strings.Contains(buf.String(), "STEER-ME") {
		t.Fatal("steer text must not be traced")
	}
	assertSingleDone(t, buf, "success")
}

func TestSteerBlankIgnoredAndBatchOrdered(t *testing.T) {
	mock := providers.NewScriptedMockProvider(toolTurn(1), stop("done"))
	in := &fakeInbox{batches: [][]string{nil, {"  ", "one", "", "two"}}}
	res, buf := runSteer(t, mock, in, 10)
	if res.Status != "success" {
		t.Fatalf("got %s", res.Status)
	}
	second := mock.RecordedMsgs[1]
	if last := second[len(second)-1]; last.Content != "one\n\ntwo" {
		t.Fatalf("batch = %q", last.Content)
	}
	if evs := steerEvents(t, buf); len(evs) != 1 || evs[0]["count"] != float64(2) {
		t.Fatalf("events = %v", evs)
	}
}

func TestSteerOnlyBlankEmitsNothing(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop("done"))
	in := &fakeInbox{batches: [][]string{{"", " \n"}}}
	res, buf := runSteer(t, mock, in, 10)
	if res.Status != "success" || len(steerEvents(t, buf)) != 0 {
		t.Fatalf("got %s events=%v", res.Status, steerEvents(t, buf))
	}
}

// A steer that arrived during the model call that produced the final answer keeps the run going.
func TestSteerAfterFinalAnswerContinues(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop("first"), stop("second"))
	// poll 1 (before call 1): nothing; poll 2 (after the final answer): a steer; it is carried to call 2.
	in := &fakeInbox{batches: [][]string{nil, {"actually, also do X"}}}
	res, buf := runSteer(t, mock, in, 10)
	if res.Status != "success" || res.Output != "second" || res.Turns != 2 {
		t.Fatalf("got %s %q turns=%d", res.Status, res.Output, res.Turns)
	}
	second := mock.RecordedMsgs[1]
	if a, u := second[len(second)-2], second[len(second)-1]; a.Role != "assistant" || a.Content != "first" || u.Role != "user" || u.Content != "actually, also do X" {
		t.Fatalf("second call tail: %+v %+v", a, u)
	}
	// The carried steer is traced once, on the call that sends it.
	if evs := steerEvents(t, buf); len(evs) != 1 || evs[0]["turn"] != float64(2) {
		t.Fatalf("events = %v", evs)
	}
}

// On the last allowed turn the answer stands: a steer cannot extend the turn cap.
func TestSteerAfterFinalAnswerOnLastTurnIgnored(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop("only"), stop("unreached"))
	in := &fakeInbox{batches: [][]string{nil, {"too late"}}}
	res, _ := runSteer(t, mock, in, 1)
	if res.Status != "success" || res.Output != "only" || res.Turns != 1 {
		t.Fatalf("got %s %q turns=%d", res.Status, res.Output, res.Turns)
	}
}

func TestNoSteerHookUnchanged(t *testing.T) {
	mock := providers.NewScriptedMockProvider(toolTurn(1), stop("done"))
	res, buf := runText(t, mock, TaskConstraints{})
	if res.Status != "success" || res.Turns != 2 || len(steerEvents(t, buf)) != 0 {
		t.Fatalf("got %s turns=%d", res.Status, res.Turns)
	}
}
