package compact

import (
	"strings"
	"testing"
)

func TestCompactMessagesWithKeepRecentTokens(t *testing.T) {
	prefix := PrefixHeader{SystemPrompt: "sys", ToolSchemasJSON: `[]`}
	big := strings.Repeat("x", 400) // ~100 tokens each
	msgs := []Message{
		{Role: "user", Content: "start"},
		{Role: "tool", Name: "read_file", Content: big},
		{Role: "tool", Name: "read_file", Content: big},
		{Role: "tool", Name: "read_file", Content: big},
		{Role: "tool", Name: "read_file", Content: "recent-1 " + strings.Repeat("y", 160)},
	}
	out, stats := CompactMessagesWithOptions(prefix, msgs, CompactionOptions{
		MaxContextTokens: 250,
		KeepRecentTokens: 60,
	})
	if !stats.Compacted || stats.FoldedCount == 0 {
		t.Fatalf("expected compaction, got %+v", stats)
	}
	// The most recent tool message (~45 tokens) should remain verbatim.
	if !strings.HasPrefix(out[len(out)-1].Content, "recent-1") || out[len(out)-1].Elided {
		t.Fatalf("most recent message should stay verbatim, got %q (elided=%v)", out[len(out)-1].Content, out[len(out)-1].Elided)
	}
	// Older tool messages should be folded.
	if !out[1].Elided {
		t.Fatalf("older tool message should be folded")
	}
}
