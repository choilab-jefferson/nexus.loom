package engine

import (
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// appendSteer appends each non-blank steering text as a user message before the model call of turn and
// traces one turn_notice (kind "steer"). The trace carries the count and byte size only, never the text.
func appendSteer(msgs []compact.Message, tw *trace.Writer, turn int, texts []string) []compact.Message {
	count, size := 0, 0
	for _, t := range texts {
		if strings.TrimSpace(t) == "" {
			continue
		}
		count++
		size += len(t)
		msgs = appendPlain(msgs, compact.Message{Role: "user", Content: t})
	}
	if count > 0 {
		_ = tw.Emit(map[string]any{"t": "turn_notice", "turn": turn, "kind": "steer", "count": count, "bytes": size})
	}
	return msgs
}
