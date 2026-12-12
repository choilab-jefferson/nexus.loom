package compact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEstimateCountsReasoning(t *testing.T) {
	m := Message{Role: "assistant", Content: "x"}
	base := EstimateMessageTokens(m)
	m.Reasoning = strings.Repeat("r", 400)
	if got := EstimateMessageTokens(m); got != base+100 {
		t.Fatalf("want %d, got %d", base+100, got)
	}
}

func reasoningHistory() []Message {
	big := strings.Repeat("t", 4000)
	msgs := []Message{{Role: "user", Content: "task"}}
	for i := 0; i < 6; i++ {
		msgs = append(msgs,
			Message{Role: "assistant", Reasoning: strings.Repeat("r", 4000), ToolCalls: []ToolCall{{ID: "c", Name: "read_file"}}},
			Message{Role: "tool", Content: big, ToolCallID: "c"})
	}
	return msgs
}

func TestCompactionDropsOldReasoningBeforeFolding(t *testing.T) {
	msgs := reasoningHistory()
	total := EstimateTotalTokens(PrefixHeader{SystemPrompt: "s"}, msgs)
	// Over the trigger, but dropping the old reasoning alone reaches the target.
	out, st := CompactMessagesWithOptions(PrefixHeader{SystemPrompt: "s"}, msgs, CompactionOptions{MaxContextTokens: total - 100, KeepRecentMsgs: 4})
	if st.ReasoningDropped == 0 || st.FoldedCount != 0 || !st.Compacted {
		t.Fatalf("want reasoning dropped and nothing folded: %+v", st)
	}
	if out[1].Reasoning != "" || out[len(out)-2].Reasoning == "" {
		t.Fatal("oldest reasoning must go first, recent window kept")
	}
	if msgs[1].Reasoning == "" {
		t.Fatal("input history must not be mutated")
	}
}

func TestCompactionFoldsAfterReasoningWhenNeeded(t *testing.T) {
	msgs := reasoningHistory()
	_, st := CompactMessagesWithOptions(PrefixHeader{SystemPrompt: "s"}, msgs, CompactionOptions{MaxContextTokens: 3000, KeepRecentMsgs: 2})
	if st.ReasoningDropped == 0 || st.FoldedCount == 0 {
		t.Fatalf("a tight budget drops reasoning and then folds: %+v", st)
	}
}

func TestForcedCompactionStillFoldsWhenOnlyReasoningWasDropped(t *testing.T) {
	msgs := reasoningHistory()
	_, st := CompactMessagesWithOptions(PrefixHeader{SystemPrompt: "s"}, msgs, CompactionOptions{MaxContextTokens: 1 << 20, KeepRecentMsgs: 4, Force: true})
	if st.FoldedCount == 0 {
		t.Fatalf("overflow recovery must fold tool results: %+v", st)
	}
}

func TestMessageReasoningRoundTrip(t *testing.T) {
	b, _ := json.Marshal(Message{Role: "assistant", Content: "c", Reasoning: "why"})
	if !strings.Contains(string(b), `"reasoning":"why"`) {
		t.Fatal(string(b))
	}
	b, _ = json.Marshal(Message{Role: "assistant", Content: "c"})
	if strings.Contains(string(b), "reasoning") {
		t.Fatalf("empty reasoning must be omitted: %s", b)
	}
	var m Message
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":"c"}`), &m); err != nil || m.Reasoning != "" {
		t.Fatal("old context files must still load")
	}
}

// One thinking turn as large as the budget: folding cannot help, so the recent reasoning goes too.
func TestCompactionDropsRecentReasoningRatherThanOverflow(t *testing.T) {
	msgs := []Message{{Role: "user", Content: "task"}}
	for i := 0; i < 3; i++ {
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "c", Name: "read_file"}}},
			Message{Role: "tool", Content: strings.Repeat("t", 2000), ToolCallID: "c"})
	}
	msgs = append(msgs,
		Message{Role: "assistant", Reasoning: strings.Repeat("r", 40000), ToolCalls: []ToolCall{{ID: "d", Name: "search"}}},
		Message{Role: "tool", Content: "hit", ToolCallID: "d"})
	out, st := CompactMessagesWithOptions(PrefixHeader{SystemPrompt: "s"}, msgs, CompactionOptions{MaxContextTokens: 8000, KeepRecentMsgs: 4})
	if out[len(out)-2].Reasoning != "" || st.ReasoningDropped == 0 {
		t.Fatalf("recent reasoning must be dropped when still over target: %+v", st)
	}
	if st.TokensAfter > 8000 {
		t.Fatalf("still over budget: %+v", st)
	}
	if msgs[len(msgs)-2].Reasoning == "" {
		t.Fatal("input history must not be mutated")
	}
}
