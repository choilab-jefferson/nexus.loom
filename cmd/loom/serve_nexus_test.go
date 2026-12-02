package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/engine"
	"github.com/choilab-jefferson/nexus.loom/pkg/filebus"
)

// A plain nexus/lite `bus send` is kind "dm" with the prompt in the body; a structured sender (uid/project/iid)
// cannot be a bus target, so --reply-to routes every reply (and the started/idle events) to a real name.
func TestServeDMAndReplyTo(t *testing.T) {
	useFakes(t)
	r := newRig(t)
	cfg := r.cfg()
	cfg.ReportTo, cfg.ReplyTo = "", "nexus-gw"
	r.start(cfg)
	if _, err := r.host.Send(filebus.Outgoing{Sender: "uid/proj/iid", Target: r.name, Kind: "dm", Body: "hello via dm"}); err != nil {
		t.Fatal(err)
	}
	var res filebus.Message
	for i := 0; i < 1500 && res.ID == ""; i++ {
		msgs, _ := r.host.Unacked("nexus-gw", "", 0)
		for _, m := range msgs {
			if m.Kind == "loom.result" {
				res = m
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if res.ID == "" {
		t.Fatal("no loom.result at nexus-gw")
	}
	if d := dataOf(res); d["status"] != "success" || res.Target != "nexus-gw" {
		t.Fatalf("result %s target=%s", res.Data, res.Target)
	}
}

func TestServeReplyToOverridesSender(t *testing.T) {
	r := newRig(t)
	cfg := r.cfg()
	cfg.ReplyTo = "fixed"
	s := &server{cfg: cfg}
	for _, m := range []filebus.Message{
		{Sender: "alice"},
		{Sender: "uid/p/i"},
		{Sender: "alice", Meta: map[string]any{"reply_to": "carol"}},
	} {
		if got := s.reply(m); got != "fixed" {
			t.Errorf("reply(%+v)=%q", m, got)
		}
	}
	s.cfg.ReplyTo = ""
	if got := s.reply(filebus.Message{Sender: "alice", Meta: map[string]any{"reply_to": "carol"}}); got != "carol" {
		t.Errorf("no --reply-to: got %q", got)
	}
}

func TestServeContextInAndPack(t *testing.T) {
	fakes := useFakes(t)
	r := newRig(t)
	seed := filepath.Join(filepath.Dir(r.ws), "seed.json")
	c := engine.BuildContext(nil, []compact.Message{{Role: "user", Content: "SEEDED codeword quokka-3"}}, engine.TaskResult{Status: "success"})
	if err := writeContext(seed, c); err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(filepath.Dir(r.ws), "pack.txt")
	os.WriteFile(pack, []byte("PACK-FACT-77\n"), 0o600)

	cfg := r.cfg()
	cfg.ContextIn, cfg.ContextPack = seed, pack
	r.start(cfg)
	task := r.send("loom.task", "", map[string]any{"prompt": "go"})
	r.await("result", result(task.ID))
	f := fakes["mock"]
	var sawSeed bool
	for _, m := range f.seen[0] {
		sawSeed = sawSeed || strings.Contains(m.Content, "quokka-3")
	}
	if !sawSeed {
		t.Error("seed context not used")
	}
	if !strings.Contains(f.pre[0].RepoSummary, "PACK-FACT-77") {
		t.Errorf("pack not in prefix: %q", f.pre[0].RepoSummary)
	}
	r.send("loom.stop", "", nil)
	r.exit()

	// A restart keeps the persisted context: a different --context-in is ignored once the state file exists.
	other := filepath.Join(filepath.Dir(r.ws), "other.json")
	c2 := engine.BuildContext(nil, []compact.Message{{Role: "user", Content: "OTHER codeword wombat-5"}}, engine.TaskResult{Status: "success"})
	if err := writeContext(other, c2); err != nil {
		t.Fatal(err)
	}
	st := filepath.Join(r.dir, "state", r.name+".context.json")
	before, _ := os.ReadFile(st)
	cfg.ContextIn, cfg.IdleTimeout = other, 50*time.Millisecond
	rc := serveLoop(context.Background(), cfg)
	after, _ := os.ReadFile(st)
	if rc != 0 || string(before) != string(after) || strings.Contains(string(after), "wombat-5") {
		t.Fatalf("existing state overwritten by --context-in (rc=%d)", rc)
	}
}

func TestServeContextFlagErrors(t *testing.T) {
	r := newRig(t)
	for name, mut := range map[string]func(*serveConfig){
		"stdin ctx":     func(c *serveConfig) { c.ContextIn = "-" },
		"missing ctx":   func(c *serveConfig) { c.ContextIn = filepath.Join(r.dir, "nope.json") },
		"missing pack":  func(c *serveConfig) { c.ContextPack = filepath.Join(r.dir, "nope.txt") },
		"reply-to ALL":  func(c *serveConfig) { c.ReplyTo = "ALL" },
		"reply-to path": func(c *serveConfig) { c.ReplyTo = "a/b" },
	} {
		cfg := r.cfg()
		mut(&cfg)
		if rc := serveLoop(context.Background(), cfg); rc != 2 {
			t.Errorf("%s: rc=%d, want 2", name, rc)
		}
	}
}
