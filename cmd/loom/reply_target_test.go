package main

import (
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/filebus"
)

func TestReplyTarget(t *testing.T) {
	cases := []struct {
		name   string
		sender string
		meta   map[string]any
		want   string
	}{
		{"no reply_to uses sender", "alice", nil, "alice"},
		{"valid reply_to wins", "uid/proj/iid", map[string]any{"reply_to": "carol"}, "carol"},
		{"invalid reply_to falls back to sender", "alice", map[string]any{"reply_to": "bad/target"}, "alice"},
		{"empty reply_to falls back to sender", "alice", map[string]any{"reply_to": ""}, "alice"},
		{"non-string reply_to falls back to sender", "alice", map[string]any{"reply_to": 7}, "alice"},
		{"ALL reply_to falls back to sender", "alice", map[string]any{"reply_to": "ALL"}, "alice"},
		{"all reply_to falls back to sender", "alice", map[string]any{"reply_to": "all"}, "alice"},
	}
	for _, c := range cases {
		if got := replyTarget(filebus.Message{Sender: c.sender, Meta: c.meta}); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestEmitRefusesBroadcast(t *testing.T) {
	r := newRig(t)
	s := &server{cfg: r.cfg(), bus: r.host}
	for _, to := range []string{"ALL", "all"} {
		if id := s.emit(to, "loom.result", "x", nil, "", nil); id != "" {
			t.Errorf("emit to %q was sent: %s", to, id)
		}
	}
}
