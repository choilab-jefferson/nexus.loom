package engine

import (
	"bytes"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

func emptyEvents(t *testing.T, buf *bytes.Buffer) []map[string]any {
	var out []map[string]any
	for _, ev := range traceEvents(t, buf) {
		if ev["t"] == "empty_reply" {
			out = append(out, ev)
		}
	}
	return out
}

func TestEmptyReplyNudgeThenAnswer(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop(""), stop("real answer"))
	res, buf := runText(t, mock, TaskConstraints{})
	if res.Status != "success" || res.Output != "real answer" || res.Turns != 2 {
		t.Fatalf("got %s turns=%d output=%q", res.Status, res.Turns, res.Output)
	}
	evs := emptyEvents(t, buf)
	if len(evs) != 1 || evs[0]["nudge"] != float64(1) || evs[0]["limit"] != float64(2) || evs[0]["turn"] != float64(1) {
		t.Fatalf("events = %v", evs)
	}
	// The model sees a non-empty assistant placeholder and the notice on turn 2.
	second := mock.RecordedMsgs[1]
	n, a := second[len(second)-1], second[len(second)-2]
	if n.Role != "user" || !strings.Contains(n.Content, "reply was empty") || a.Role != "assistant" || a.Content != emptyReplyPlaceholder {
		t.Fatalf("notice/placeholder missing: %+v %+v", a, n)
	}
	assertSingleDone(t, buf, "success")
}

func TestEmptyReplyWhitespaceOnlyNudged(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop(" \n\t "), stop("ok"))
	res, _ := runText(t, mock, TaskConstraints{})
	if res.Status != "success" || res.Output != "ok" || res.Turns != 2 {
		t.Fatalf("got %s turns=%d output=%q", res.Status, res.Turns, res.Output)
	}
}

func TestEmptyReplyRepeatedEndsNonSuccess(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop(""), stop(""), stop(""), stop("unreached"))
	res, buf := runText(t, mock, TaskConstraints{})
	if res.Status != "empty_response" || res.ExitCode != policy.ExitTaskFail || res.Turns != 3 {
		t.Fatalf("got %s exit=%d turns=%d", res.Status, res.ExitCode, res.Turns)
	}
	if !strings.Contains(res.Output, "empty reply") {
		t.Fatalf("output = %q", res.Output)
	}
	if evs := emptyEvents(t, buf); len(evs) != 2 || evs[1]["nudge"] != float64(2) {
		t.Fatalf("events = %v", evs)
	}
	assertSingleDone(t, buf, "empty_response")
}

func TestEmptyReplyCustomLimitAndOff(t *testing.T) {
	one, zero := 1, 0
	mock := providers.NewScriptedMockProvider(stop(""), stop(""))
	res, buf := runText(t, mock, TaskConstraints{MaxEmptyReplyNudges: &one})
	if res.Status != "empty_response" || res.Turns != 2 || len(emptyEvents(t, buf)) != 1 {
		t.Fatalf("limit 1: %s turns=%d", res.Status, res.Turns)
	}
	mock = providers.NewScriptedMockProvider(stop(""))
	res, buf = runText(t, mock, TaskConstraints{MaxEmptyReplyNudges: &zero})
	if res.Status != "empty_response" || res.Turns != 1 || len(emptyEvents(t, buf)) != 0 {
		t.Fatalf("off: %s turns=%d", res.Status, res.Turns)
	}
}

func TestEmptyReplyOnLastTurnEndsNonSuccess(t *testing.T) {
	mock := providers.NewScriptedMockProvider(stop(""))
	res, buf := runText(t, mock, TaskConstraints{MaxTurns: 1})
	if res.Status != "empty_response" || len(emptyEvents(t, buf)) != 0 {
		t.Fatalf("got %s", res.Status)
	}
}

func TestEmptyReplyWithToolCallIsNotEmpty(t *testing.T) {
	mock := providers.NewScriptedMockProvider(
		toolCallResp("1", "read_file", map[string]any{"path": "a.txt"}),
		stop("done"),
	)
	res, buf := runText(t, mock, TaskConstraints{})
	if res.Status != "success" || res.Turns != 2 || len(emptyEvents(t, buf)) != 0 {
		t.Fatalf("got %s turns=%d", res.Status, res.Turns)
	}
}
