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

// fnProvider answers call N (1-based) with fn(N, msgs) and records every request.
type fnProvider struct {
	fn    func(n int, msgs []compact.Message) (providers.Response, error)
	calls [][]compact.Message
}

func (p *fnProvider) ProviderName() string { return "mock" }
func (p *fnProvider) ModelName() string    { return "mock-model" }
func (p *fnProvider) Chat(_ context.Context, _ compact.PrefixHeader, msgs []compact.Message, _ int) (providers.Response, error) {
	p.calls = append(p.calls, append([]compact.Message(nil), msgs...))
	return p.fn(len(p.calls), msgs)
}

func readCall(id, path string) []compact.ToolCall {
	return []compact.ToolCall{{ID: id, Name: "read_file", Arguments: map[string]any{"path": path}}}
}

// runThresholdCompaction forces a threshold compaction before turn 4 and returns the
// messages sent on turn 4 plus the trace events.
func runThresholdCompaction(t *testing.T, cmd string, allow [][]string, files map[string]string) ([]compact.Message, []map[string]any, TaskResult) {
	t.Helper()
	ws := t.TempDir()
	files["f1.txt"] = strings.Repeat("alpha beta gamma delta\n", 250)
	files["f2.txt"] = "hello\n"
	files["f3.txt"] = "hello\n"
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol := policy.DefaultPolicyConfig(ws)
	pol.AllowCommands = allow
	prov := &fnProvider{fn: func(n int, _ []compact.Message) (providers.Response, error) {
		switch n {
		case 1:
			return providers.Response{RawStopReason: "tool_calls", PromptTokens: 100, ToolCalls: readCall("1", "f1.txt")}, nil
		case 2:
			return providers.Response{RawStopReason: "tool_calls", PromptTokens: 700, ToolCalls: readCall("2", "f2.txt")}, nil
		case 3:
			return providers.Response{RawStopReason: "tool_calls", PromptTokens: 3400, ToolCalls: readCall("3", "f3.txt")}, nil
		}
		return providers.Response{Content: "done", RawStopReason: "stop", PromptTokens: 400}, nil
	}}
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		Instruction:      "go",
		MaxContextTokens: 3300, // the system prompt and tool schemas count toward the budget
		OnCompactCmd:     cmd,
		Constraints:      TaskConstraints{MaxTurns: 8, NoTurnNotices: true},
	}, pol, prov, trace.NewWriter(&buf))
	if len(prov.calls) < 4 {
		t.Fatalf("want >=4 provider calls, got %d (%s/%d: %s)", len(prov.calls), res.Status, res.ExitCode, res.Output)
	}
	return prov.calls[3], traceEvents(t, &buf), res
}

func reinjectEvent(evs []map[string]any) map[string]any {
	for _, ev := range evs {
		if ev["t"] == "compaction_reinject" {
			return ev
		}
	}
	return nil
}

func TestOnCompactCmdInjectsAfterFold(t *testing.T) {
	msgs, evs, res := runThresholdCompaction(t, "cat mem.txt", [][]string{{"cat"}}, map[string]string{"mem.txt": "link-1 cas:abc\n"})
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("got %s/%d: %s", res.Status, res.ExitCode, res.Output)
	}
	last := msgs[len(msgs)-1]
	if last.Role != "user" || last.Content != "[loom: working memory after compaction]\nlink-1 cas:abc\n" {
		t.Fatalf("last message = %s %q", last.Role, last.Content)
	}
	prev := msgs[len(msgs)-2]
	if prev.Role != "tool" {
		t.Fatalf("injected message must follow the conversation tail, got prev role %s", prev.Role)
	}
	var folded bool
	for _, m := range msgs {
		folded = folded || (m.Elided && strings.HasPrefix(m.Content, "[loom:folded"))
	}
	if !folded {
		t.Fatal("expected a folded tool message before the injection")
	}
	ev := reinjectEvent(evs)
	if ev == nil || ev["turn"] != float64(4) || ev["bytes"] != float64(len("link-1 cas:abc\n")) || ev["exit_code"] != float64(0) {
		t.Fatalf("bad compaction_reinject event: %v", ev)
	}
}

func TestOnCompactCmdCapsOutput(t *testing.T) {
	big := strings.Repeat("x", 3*onCompactMaxBytes)
	msgs, evs, _ := runThresholdCompaction(t, "cat big.txt", [][]string{{"cat"}}, map[string]string{"big.txt": big})
	last := msgs[len(msgs)-1].Content
	if !strings.HasPrefix(last, onCompactHeader) || !strings.Contains(last, "[loom:truncated ") {
		t.Fatalf("expected capped output with marker, got %d bytes", len(last))
	}
	body := strings.TrimPrefix(last, onCompactHeader)
	if len(body) > onCompactMaxBytes+64 {
		t.Fatalf("body %d bytes exceeds cap", len(body))
	}
	ev := reinjectEvent(evs)
	if ev == nil || int(ev["bytes"].(float64)) != len(body) {
		t.Fatalf("bytes in event %v does not match injected body %d", ev, len(body))
	}
}

func TestOnCompactCmdRefusedOrFailedInjectsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd   string
		allow [][]string
		exit  float64
	}{
		"not allowlisted": {"cat mem.txt", [][]string{{"ls"}}, -1},
		"no allowlist":    {"cat mem.txt", nil, -1},
		"nonzero exit":    {"cat missing.txt", [][]string{{"cat"}}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			msgs, evs, res := runThresholdCompaction(t, tc.cmd, tc.allow, map[string]string{"mem.txt": "x\n"})
			if res.ExitCode != policy.ExitOK {
				t.Fatalf("run must survive: %s/%d: %s", res.Status, res.ExitCode, res.Output)
			}
			for _, m := range msgs {
				if strings.Contains(m.Content, onCompactHeader) {
					t.Fatalf("nothing should be injected, found %q", m.Content)
				}
			}
			ev := reinjectEvent(evs)
			if ev == nil || ev["bytes"] != float64(0) || ev["exit_code"] != tc.exit {
				t.Fatalf("bad compaction_reinject event: %v", ev)
			}
		})
	}
}

func TestOnCompactCmdUnsetEmitsNothing(t *testing.T) {
	_, evs, _ := runThresholdCompaction(t, "", nil, map[string]string{})
	if ev := reinjectEvent(evs); ev != nil {
		t.Fatalf("unexpected event: %v", ev)
	}
}

func TestOnCompactCmdOverflowPath(t *testing.T) {
	ws := t.TempDir()
	for name, body := range map[string]string{"a.txt": "a\n", "b.txt": "b\n", "mem.txt": "mem-view\n"} {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol := policy.DefaultPolicyConfig(ws)
	pol.AllowCommands = [][]string{{"cat"}}
	prov := &fnProvider{fn: func(n int, _ []compact.Message) (providers.Response, error) {
		switch n {
		case 1:
			return providers.Response{RawStopReason: "tool_calls", ToolCalls: readCall("1", "a.txt")}, nil
		case 2:
			return providers.Response{RawStopReason: "tool_calls", ToolCalls: readCall("2", "b.txt")}, nil
		case 3:
			return providers.Response{}, &providers.ContextOverflowError{Status: 400, Msg: "maximum context length exceeded"}
		}
		return providers.Response{Content: "done", RawStopReason: "stop"}, nil
	}}
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		Instruction:  "go",
		OnCompactCmd: "cat mem.txt",
		Constraints:  TaskConstraints{MaxTurns: 8, NoTurnNotices: true},
	}, pol, prov, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitOK || len(prov.calls) != 4 {
		t.Fatalf("got %s/%d calls=%d: %s", res.Status, res.ExitCode, len(prov.calls), res.Output)
	}
	retry := prov.calls[3]
	if got := retry[len(retry)-1]; got.Role != "user" || got.Content != onCompactHeader+"mem-view\n" {
		t.Fatalf("retry request must end with the injection, got %s %q", got.Role, got.Content)
	}
	if ev := reinjectEvent(traceEvents(t, &buf)); ev == nil || ev["turn"] != float64(3) || ev["exit_code"] != float64(0) {
		t.Fatalf("bad compaction_reinject event: %v", ev)
	}
}
