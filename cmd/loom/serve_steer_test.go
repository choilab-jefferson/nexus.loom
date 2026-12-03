//go:build unix

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

// gateProvider makes its first model call block until released, so a test can send messages while a turn is
// "in the model". Call 1 answers with a list_dir tool call; every later call answers with text.
type gateProvider struct {
	mu      sync.Mutex
	n       int
	seen    [][]compact.Message
	entered chan struct{}
	release chan struct{}
	onCall  func(n int) // optional; runs inside every call after the first, before it answers
}

func newGate(t *testing.T) *gateProvider {
	t.Helper()
	g := &gateProvider{entered: make(chan struct{}, 1), release: make(chan struct{})}
	testProviderHook = func(string) providers.Provider { return g }
	t.Cleanup(func() { testProviderHook = nil })
	return g
}

func (g *gateProvider) Chat(_ context.Context, _ compact.PrefixHeader, msgs []compact.Message, _ int) (providers.Response, error) {
	g.mu.Lock()
	g.n++
	n := g.n
	g.seen = append(g.seen, append([]compact.Message(nil), msgs...))
	g.mu.Unlock()
	resp := providers.Response{RawStopReason: "stop", PromptTokens: 10, OutputTokens: 5}
	if n == 1 {
		g.entered <- struct{}{}
		<-g.release
		resp.ToolCalls = []compact.ToolCall{{ID: "c1", Name: "list_dir", Arguments: map[string]any{"path": "."}}}
		return resp, nil
	}
	if g.onCall != nil {
		g.onCall(n)
	}
	resp.Content = fmt.Sprintf("answer-%d", n)
	return resp, nil
}

func (g *gateProvider) call(i int) []compact.Message {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seen[i]
}

func (g *gateProvider) calls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n
}

func TestServeSteerLandsBeforeNextModelCall(t *testing.T) {
	g := newGate(t)
	r := newRig(t)
	r.start(r.cfg())
	r.await("started", state("started"))

	task := r.send("loom.task", "", map[string]any{"prompt": "start"})
	<-g.entered // the turn is inside its first model call
	steer := r.send("loom.steer", "", map[string]any{"prompt": "STEER-ME use the other file"})
	g.release <- struct{}{}

	res := r.await("task result", result(task.ID))
	d := dataOf(res)
	if d["status"] != "success" || d["turns"] != float64(2) || res.Body != "answer-2" {
		t.Fatalf("result %s body=%q", res.Data, res.Body)
	}
	if g.calls() != 2 {
		t.Fatalf("steer must not start a turn of its own: %d model calls", g.calls())
	}
	if first := g.call(0); strings.Contains(first[len(first)-1].Content, "STEER-ME") {
		t.Fatal("steer reached the first call")
	}
	second := g.call(1)
	last := second[len(second)-1]
	if last.Role != "user" || last.Content != "STEER-ME use the other file" || second[len(second)-2].Role != "tool" {
		t.Fatalf("second call tail: %+v", second[len(second)-2:])
	}
	// Acked at the boundary once persisted; exactly one result for the one turn.
	if n := r.unackedFor(r.name); n != 0 {
		t.Fatalf("%d unacked after the turn", n)
	}
	results := 0
	for _, m := range r.got {
		if m.Kind == "loom.result" {
			results++
		}
	}
	if results != 1 {
		t.Fatalf("results = %d: %s", results, r.dump())
	}
	// Traced as turn_notice, without the text.
	raw, err := os.ReadFile(filepath.Join(r.dir, "state", r.name+".traces", task.ID+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"kind":"steer"`) || strings.Contains(string(raw), "STEER-ME") {
		t.Fatalf("trace: %s", raw)
	}
	// The steer is part of the persisted conversation.
	ctxRaw, _ := os.ReadFile(filepath.Join(r.dir, "state", r.name+".context.json"))
	if !strings.Contains(string(ctxRaw), "STEER-ME use the other file") {
		t.Fatal("steer missing from the persisted context")
	}
	_ = steer
}

func TestServeFollowupRunsAsNextTurn(t *testing.T) {
	g := newGate(t)
	r := newRig(t)
	r.start(r.cfg())
	r.await("started", state("started"))

	task := r.send("loom.task", "", map[string]any{"prompt": "start"})
	<-g.entered
	fu := r.send("loom.followup", "", map[string]any{"prompt": "FOLLOW-UP next question"})
	g.release <- struct{}{}

	first := r.await("first result", result(task.ID))
	second := r.await("second result", result(fu.ID))
	if dataOf(first)["user_turn"] != float64(1) || dataOf(second)["user_turn"] != float64(2) || dataOf(second)["status"] != "success" {
		t.Fatalf("results: %s | %s", first.Data, second.Data)
	}
	if first.ID >= second.ID {
		t.Fatalf("follow-up result %s must come after the first %s", second.ID, first.ID)
	}
	// The running turn never saw the follow-up; the next turn did, on top of the first turn's context.
	for _, m := range g.call(1) {
		if strings.Contains(m.Content, "FOLLOW-UP") {
			t.Fatal("follow-up leaked into the running turn")
		}
	}
	third := g.call(2)
	if last := third[len(third)-1]; last.Role != "user" || !strings.Contains(last.Content, "FOLLOW-UP next question") {
		t.Fatalf("third call tail: %+v", last)
	}
	if len(third) < 4 {
		t.Fatalf("follow-up turn lost the prior context: %d messages", len(third))
	}
	if n := r.unackedFor(r.name); n != 0 {
		t.Fatalf("%d unacked", n)
	}
}

// With no turn running, a steer is not lost: it starts a turn, like a prompt.
func TestServeSteerWhileIdleStartsTurn(t *testing.T) {
	useFakes(t)
	r := newRig(t)
	r.start(r.cfg())
	r.await("started", state("started"))
	m := r.send("loom.steer", "", map[string]any{"prompt": "hello there"})
	d := dataOf(r.await("result", result(m.ID)))
	if d["status"] != "success" || d["user_turn"] != float64(1) {
		t.Fatalf("result %v", d)
	}
}

// A steer is read from the body when data.prompt is empty, including a body_ref blob.
func TestServeSteerReadsBody(t *testing.T) {
	g := newGate(t)
	r := newRig(t)
	r.start(r.cfg())
	r.await("started", state("started"))
	task := r.send("loom.task", "", map[string]any{"prompt": "start"})
	<-g.entered
	r.send("loom.steer", "BODY-STEER plain dm text", nil)
	g.release <- struct{}{}
	r.await("result", result(task.ID))
	second := g.call(1)
	if last := second[len(second)-1]; last.Content != "BODY-STEER plain dm text" {
		t.Fatalf("tail: %+v", last)
	}
}

// setSkewWindow shrinks the bus skew window (read from VERSION when the server opens the bus).
func setSkewWindow(t *testing.T, r *rig, ms int) {
	t.Helper()
	v := fmt.Sprintf(`{"format":"nexus.filebus","version":1,"minor":0,"skew_window_ms":%d}`, ms)
	if err := os.WriteFile(filepath.Join(r.dir, "VERSION"), []byte(v+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.host.SkewWindowMS = int64(ms) // the test's own view of the inbox must use the same window
}

// An in-turn steer is not acked when it is read, so it cannot raise the cursor past an older message that is
// still waiting: a follow-up that sat in the inbox for longer than the skew window must still run.
func TestServeSteerDoesNotHideOlderFollowup(t *testing.T) {
	g := newGate(t)
	r := newRig(t)
	setSkewWindow(t, r, 300)
	var steerID string
	var midTurn int
	g.onCall = func(n int) {
		if n != 2 {
			return
		}
		msgs, _ := r.host.Unacked(r.name, "", 0) // the turn is running; the steer has been read, not acked
		for _, m := range msgs {
			if m.ID == steerID {
				midTurn++
			}
		}
	}
	r.start(r.cfg())
	r.await("started", state("started"))

	task := r.send("loom.task", "", map[string]any{"prompt": "start"})
	<-g.entered
	fu := r.send("loom.followup", "", map[string]any{"prompt": "OLD-FOLLOWUP"})
	time.Sleep(700 * time.Millisecond) // older than twice the skew window by the time the steer lands
	steerID = r.send("loom.steer", "", map[string]any{"prompt": "LATE-STEER"}).ID
	g.release <- struct{}{}

	r.await("task result", result(task.ID))
	second := r.await("followup result", result(fu.ID))
	if dataOf(second)["status"] != "success" {
		t.Fatalf("followup result %s", second.Data)
	}
	if midTurn != 1 {
		t.Fatalf("steer was acked while the turn was still running (seen unacked %d times)", midTurn)
	}
	last := g.call(g.calls() - 1)
	if m := last[len(last)-1]; m.Role != "user" || !strings.Contains(m.Content, "OLD-FOLLOWUP") {
		t.Fatalf("followup turn tail: %+v", m)
	}
	deadline := time.Now().Add(5 * time.Second)
	for r.unackedFor(r.name) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d unacked at the end", r.unackedFor(r.name))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// cancelProvider answers its first call with a final answer after cancelling the server, as a SIGTERM would.
type cancelProvider struct {
	mu      sync.Mutex
	n       int
	seen    [][]compact.Message
	entered chan struct{}
	release chan struct{}
	cancel  func()
}

func (c *cancelProvider) Chat(_ context.Context, _ compact.PrefixHeader, msgs []compact.Message, _ int) (providers.Response, error) {
	c.mu.Lock()
	c.n++
	n := c.n
	c.seen = append(c.seen, append([]compact.Message(nil), msgs...))
	c.mu.Unlock()
	if n == 1 {
		c.entered <- struct{}{}
		<-c.release
		c.cancel()
	}
	return providers.Response{RawStopReason: "stop", PromptTokens: 10, OutputTokens: 5, Content: fmt.Sprintf("answer-%d", n)}, nil
}

// A steer that the engine read after the final answer, but that the interrupted run never put in its
// conversation, is not acked: the next loom runs it as a task.
func TestServeSteerSurvivesInterruptAfterRead(t *testing.T) {
	c := &cancelProvider{entered: make(chan struct{}, 1), release: make(chan struct{})}
	testProviderHook = func(string) providers.Provider { return c }
	t.Cleanup(func() { testProviderHook = nil })
	r := newRig(t)
	c.cancel = func() { r.cancel() }
	r.start(r.cfg())
	r.await("started", state("started"))

	task := r.send("loom.task", "", map[string]any{"prompt": "start"})
	<-c.entered
	steer := r.send("loom.steer", "", map[string]any{"prompt": "CARRIED-STEER"})
	c.release <- struct{}{}
	r.await("interrupted result", result(task.ID))
	r.exit()

	msgs, err := r.host.Unacked(r.name, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].ID != steer.ID {
		t.Fatalf("unacked after the interrupt: %d messages, want only the steer", len(msgs))
	}
	if ctxRaw, _ := os.ReadFile(filepath.Join(r.dir, "state", r.name+".context.json")); strings.Contains(string(ctxRaw), "CARRIED-STEER") {
		t.Fatal("steer persisted although the run never applied it")
	}

	r.exited = false
	r.start(r.cfg()) // restart: the steer runs as a task
	d := dataOf(r.await("steer result", result(steer.ID)))
	if d["status"] != "success" {
		t.Fatalf("steer result %v", d)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	tail := c.seen[len(c.seen)-1]
	if m := tail[len(tail)-1]; m.Role != "user" || !strings.Contains(m.Content, "CARRIED-STEER") {
		t.Fatalf("restarted run did not see the steer: %+v", m)
	}
}

// A steer the engine applied is durably acked when the context holding it is written: a signal between that
// write and the boundary drain must not replay it as a task on restart.
func TestServeAppliedSteerNotReplayedAfterSignal(t *testing.T) {
	g := newGate(t)
	r := newRig(t)
	g.onCall = func(n int) {
		if n == 2 {
			r.cancel() // SIGTERM while the turn that applied the steer is still running
		}
	}
	r.start(r.cfg())
	r.await("started", state("started"))

	task := r.send("loom.task", "", map[string]any{"prompt": "start"})
	<-g.entered
	steer := r.send("loom.steer", "", map[string]any{"prompt": "APPLIED-STEER"})
	close(g.release)
	r.await("task result", result(task.ID))
	r.exit()

	if st, _ := r.host.ReadState(r.name); st[stateSteersApplied] == nil {
		t.Fatalf("the applied steer was not recorded as acked before exit: %v", st)
	}
	if ctxRaw, _ := os.ReadFile(filepath.Join(r.dir, "state", r.name+".context.json")); !strings.Contains(string(ctxRaw), "APPLIED-STEER") {
		t.Fatal("the applied steer is missing from the persisted context")
	}
	calls := g.calls()

	r.exited = false
	r.start(r.cfg()) // restart: the steer is acked, not run as a task
	deadline := time.Now().Add(5 * time.Second)
	for r.unackedFor(r.name) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d unacked after restart", r.unackedFor(r.name))
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if g.calls() != calls {
		t.Fatalf("the applied steer ran again as a task: %d model calls, want %d", g.calls(), calls)
	}
	r.fill()
	if m, ok := r.find(result(steer.ID)); ok {
		t.Fatalf("a result for the applied steer was emitted: %s", m.Data)
	}
	if st, _ := r.host.ReadState(r.name); st[stateSteersApplied] != nil {
		t.Fatalf("the durable steer ack record must be cleared once the bus ack is written: %v", st[stateSteersApplied])
	}
}
