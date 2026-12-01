package compact

import (
	"strings"
	"testing"
)

// toolHistory builds a user prompt, n large tool messages and a small recent tail.
func toolHistory(n int) []Message {
	msgs := []Message{{Role: "user", Content: "start"}}
	for i := 0; i < n; i++ {
		msgs = append(msgs, Message{Role: "tool", Name: "read_file", Content: strings.Repeat("x", 2000) + strings.Repeat("\nline", i)})
	}
	msgs = append(msgs, Message{Role: "assistant", Content: "tail"})
	return msgs
}

func TestTargetTokensDefaultsToFractionOfMax(t *testing.T) {
	if got := TargetTokensFor(1000); got != 800 {
		t.Fatalf("TargetTokensFor(1000) = %d, want 800", got)
	}
	if got := TargetTokensFor(0); got != 0 {
		t.Fatalf("TargetTokensFor(0) = %d, want 0", got)
	}
	if got := (CompactionOptions{MaxContextTokens: 1000}).EffectiveTarget(); got != 800 {
		t.Fatalf("default target = %d, want 800", got)
	}
	if got := (CompactionOptions{MaxContextTokens: 1000, TargetTokens: 500}).EffectiveTarget(); got != 500 {
		t.Fatalf("explicit target = %d, want 500", got)
	}
	if got := (CompactionOptions{MaxContextTokens: 1000, TargetTokens: 5000}).EffectiveTarget(); got != 1000 {
		t.Fatalf("target above max must clamp to max, got %d", got)
	}
}

func TestCompactionFoldsToTargetNotJustMax(t *testing.T) {
	prefix := PrefixHeader{SystemPrompt: "sys", ToolSchemasJSON: `[]`}
	msgs := toolHistory(20) // ~500 tokens each, ~10000 total
	const max = 9500
	if EstimateTotalTokens(prefix, msgs) <= max {
		t.Fatal("fixture must start over the trigger")
	}
	out, stats := CompactMessagesWithOptions(prefix, msgs, CompactionOptions{MaxContextTokens: max, KeepRecentMsgs: 2})
	target := TargetTokensFor(max)
	if !stats.Compacted {
		t.Fatalf("expected compaction, got %+v", stats)
	}
	if stats.TokensAfter > target {
		t.Fatalf("TokensAfter = %d, want <= target %d", stats.TokensAfter, target)
	}
	// Folding must go past the old stop point: below max by more than one message.
	if max-stats.TokensAfter < 500 {
		t.Fatalf("headroom %d too small, folding stopped right below max", max-stats.TokensAfter)
	}
	// An explicit target is honored.
	_, s2 := CompactMessagesWithOptions(prefix, msgs, CompactionOptions{MaxContextTokens: max, TargetTokens: 4000, KeepRecentMsgs: 2})
	if s2.TokensAfter > 4000 || s2.FoldedCount <= stats.FoldedCount {
		t.Fatalf("explicit target 4000: after=%d folded=%d (default folded %d)", s2.TokensAfter, s2.FoldedCount, stats.FoldedCount)
	}
	_ = out
}

func TestNextTurnAfterCompactionDoesNotCompactAgain(t *testing.T) {
	prefix := PrefixHeader{SystemPrompt: "sys", ToolSchemasJSON: `[]`}
	msgs := toolHistory(20)
	const max = 9500
	opts := CompactionOptions{MaxContextTokens: max, KeepRecentMsgs: 2}
	out, stats := CompactMessagesWithOptions(prefix, msgs, opts)
	if !stats.Compacted {
		t.Fatal("expected first compaction")
	}
	// Append a modest tool result (~200 tokens), as the next turn would.
	out = append(out, Message{Role: "tool", Name: "read_file", Content: strings.Repeat("y", 800)})
	_, next := CompactMessagesWithOptions(prefix, out, opts)
	if next.Compacted {
		t.Fatalf("next turn compacted again: %+v", next)
	}
	if next.TokensAfter > max {
		t.Fatalf("next turn over max: %d", next.TokensAfter)
	}
}

func TestForceStillFoldsEverythingEligible(t *testing.T) {
	prefix := PrefixHeader{SystemPrompt: "sys", ToolSchemasJSON: `[]`}
	msgs := toolHistory(6)
	out, stats := CompactMessagesWithOptions(prefix, msgs, CompactionOptions{MaxContextTokens: 1000000, KeepRecentMsgs: 1, Force: true})
	if stats.FoldedCount != 6 {
		t.Fatalf("Force folded %d, want all 6 tool messages", stats.FoldedCount)
	}
	for i := 1; i <= 6; i++ {
		if !out[i].Elided {
			t.Fatalf("message %d not folded under Force", i)
		}
	}
}
