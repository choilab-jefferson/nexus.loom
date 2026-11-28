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

func TestTurnCapNoticesAndFrozenPrefix(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	// 5 turns, each calling list_dir so the run hits max_turns=5.
	var script []providers.Response
	for i := 1; i <= 5; i++ {
		script = append(script, providers.Response{
			Content:       "step text",
			RawStopReason: "tool_calls",
			ToolCalls:     []compact.ToolCall{{ID: "c", Name: "list_dir", Arguments: map[string]any{"path": "."}}},
		})
	}
	mock := providers.NewScriptedMockProvider(script...)
	var buf bytes.Buffer
	spec := TaskSpec{
		TaskID:      "tc-1",
		Instruction: "do work",
		Constraints: TaskConstraints{
			MaxTurns:    5,
			TurnWarning: intPtr(2),
		},
	}
	res := RunTask(context.Background(), spec, pol, mock, trace.NewWriter(&buf))
	if res.Status != "max_turns_exhausted" || res.ExitCode != policy.ExitTaskFail {
		t.Fatalf("got %s/%d", res.Status, res.ExitCode)
	}

	// Turn 4 (index 3) should end with "2 turns remain of 5"; turn 5 (index 4) with final turn notice.
	if len(mock.RecordedMsgs) != 5 {
		t.Fatalf("recorded %d turns, want 5", len(mock.RecordedMsgs))
	}
	t4Last := mock.RecordedMsgs[3][len(mock.RecordedMsgs[3])-1]
	if !strings.Contains(t4Last.Content, "2 turns remain of 5") {
		t.Fatalf("turn 4 last msg = %q", t4Last.Content)
	}
	t5Last := mock.RecordedMsgs[4][len(mock.RecordedMsgs[4])-1]
	if !strings.Contains(t5Last.Content, "final turn") {
		t.Fatalf("turn 5 last msg = %q", t5Last.Content)
	}

	// Exactly two turn_notice events and equal frozen_prefix_hash on all turn_start events.
	evs := traceEvents(t, &buf)
	var notices []map[string]any
	var prefixHashes []string
	for _, ev := range evs {
		switch ev["t"] {
		case "turn_notice":
			notices = append(notices, ev)
		case "turn_start":
			if h, ok := ev["frozen_prefix_hash"].(string); ok {
				prefixHashes = append(prefixHashes, h)
			}
		}
	}
	if len(notices) != 2 || notices[0]["kind"] != "warn" || notices[1]["kind"] != "final" {
		t.Fatalf("turn_notice events = %v", notices)
	}
	if len(prefixHashes) != 5 {
		t.Fatalf("turn_start count = %d, want 5", len(prefixHashes))
	}
	for _, h := range prefixHashes {
		if h != prefixHashes[0] {
			t.Fatalf("frozen_prefix_hash drifted: %v", prefixHashes)
		}
	}
}

func TestTurnCapPartialOutputLastErrorAndDoneTrace(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)
	mock := providers.NewScriptedMockProvider(
		providers.Response{
			Content:       "turn 1 assistant",
			RawStopReason: "tool_calls",
			ToolCalls:     []compact.ToolCall{{ID: "1", Name: "read_file", Arguments: map[string]any{"path": "missing.txt"}}},
		},
		providers.Response{
			Content:       "turn 2 assistant",
			RawStopReason: "tool_calls",
			ToolCalls:     []compact.ToolCall{{ID: "2", Name: "list_dir", Arguments: map[string]any{"path": "."}}},
		},
		providers.Response{
			Content:       "turn 3 assistant",
			RawStopReason: "tool_calls",
			ToolCalls:     []compact.ToolCall{{ID: "3", Name: "list_dir", Arguments: map[string]any{"path": "."}}},
		},
		providers.Response{
			Content:       "turn 4 assistant",
			RawStopReason: "tool_calls",
			ToolCalls:     []compact.ToolCall{{ID: "4", Name: "list_dir", Arguments: map[string]any{"path": "."}}},
		},
		providers.Response{
			Content:       "turn 5 final partial",
			RawStopReason: "tool_calls",
			ToolCalls:     []compact.ToolCall{{ID: "5", Name: "list_dir", Arguments: map[string]any{"path": "."}}},
		},
	)
	var buf bytes.Buffer
	spec := TaskSpec{
		TaskID:      "tc-2",
		Instruction: "work",
		Constraints: TaskConstraints{MaxTurns: 5},
	}
	res := RunTask(context.Background(), spec, pol, mock, trace.NewWriter(&buf))
	if res.Status != "max_turns_exhausted" || res.ExitCode != policy.ExitTaskFail {
		t.Fatalf("got %s/%d", res.Status, res.ExitCode)
	}
	if res.PartialOutput != "turn 5 final partial" || res.PartialOutputTurn != 5 {
		t.Fatalf("partial_output = %q (turn %d), want %q (turn 5)", res.PartialOutput, res.PartialOutputTurn, "turn 5 final partial")
	}
	if !strings.Contains(res.LastError, "missing.txt") {
		t.Fatalf("last_error = %q, want mention of missing.txt", res.LastError)
	}
	if res.TurnsUsed != 5 || res.MaxTurns != 5 {
		t.Fatalf("turns_used=%d max_turns=%d", res.TurnsUsed, res.MaxTurns)
	}

	// Default W=5 should have emitted both warn (at turn 1, remaining=5) and final (at turn 5).
	evs := traceEvents(t, &buf)
	var kinds []string
	var doneEv map[string]any
	for _, ev := range evs {
		if ev["t"] == "turn_notice" {
			kinds = append(kinds, ev["kind"].(string))
		}
		if ev["t"] == "done" {
			doneEv = ev
		}
	}
	if len(kinds) != 2 || kinds[0] != "warn" || kinds[1] != "final" {
		t.Fatalf("default W=5 notices = %v, want [warn final]", kinds)
	}
	if doneEv["turns_used"] != float64(5) || doneEv["max_turns"] != float64(5) ||
		doneEv["partial_output_bytes"] != float64(len("turn 5 final partial")) ||
		doneEv["last_tool_ok"] != true {
		t.Fatalf("done trace fields = %v", doneEv)
	}

	// JSON serialization includes new TaskResult fields.
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["partial_output"] != "turn 5 final partial" || m["turns_used"] != float64(5) || m["max_turns"] != float64(5) {
		t.Fatalf("TaskResult JSON = %v", m)
	}
}

func TestNoTurnNoticesAndZeroWarnWindow(t *testing.T) {
	ws := t.TempDir()
	pol := policy.DefaultPolicyConfig(ws)

	// 1. --no-turn-notices: zero notices.
	mock1 := providers.NewScriptedMockProvider(toolTurn(1), toolTurn(1), toolTurn(1))
	var buf1 bytes.Buffer
	res1 := RunTask(context.Background(), TaskSpec{
		Instruction: "x",
		Constraints: TaskConstraints{MaxTurns: 3, NoTurnNotices: true},
	}, pol, mock1, trace.NewWriter(&buf1))
	if res1.Status != "max_turns_exhausted" {
		t.Fatalf("got %s", res1.Status)
	}
	for _, ev := range traceEvents(t, &buf1) {
		if ev["t"] == "turn_notice" {
			t.Fatalf("unexpected turn_notice with NoTurnNotices: %v", ev)
		}
	}
	for _, turnMsgs := range mock1.RecordedMsgs {
		for _, m := range turnMsgs {
			if strings.Contains(m.Content, "[loom: ") {
				t.Fatalf("unexpected notice text in message: %q", m.Content)
			}
		}
	}

	// 2. --turn-warning 0: disables warn notice only, keeps final-turn notice.
	mock2 := providers.NewScriptedMockProvider(toolTurn(1), toolTurn(1), toolTurn(1))
	var buf2 bytes.Buffer
	RunTask(context.Background(), TaskSpec{
		Instruction: "x",
		Constraints: TaskConstraints{MaxTurns: 3, TurnWarning: intPtr(0)},
	}, pol, mock2, trace.NewWriter(&buf2))
	var kinds []string
	for _, ev := range traceEvents(t, &buf2) {
		if ev["t"] == "turn_notice" {
			kinds = append(kinds, ev["kind"].(string))
		}
	}
	if len(kinds) != 1 || kinds[0] != "final" {
		t.Fatalf("TurnWarning=0 notices = %v, want [final]", kinds)
	}
}
