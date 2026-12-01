package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// Nine large reads (~640 tokens each) on a ~1700-token base cross the 6200 trigger at turn
// 9. Folding only to the trigger would leave ~6000, so the next large read re-compacts; folding
// to the 80% watermark (4960) absorbs it.
// A threshold compaction folds to the low watermark, traces target_tokens, and the next
// turns (small appended results) do not compact again.
func TestThresholdCompactionFoldsToTargetAndDoesNotThrash(t *testing.T) {
	ws := t.TempDir()
	big := strings.Repeat("alpha beta gamma delta\n", 120) // ~2.7KB, ~670 tokens
	for i := 1; i <= 12; i++ {
		body := big
		if i > 9 {
			body = "hello\n"
		}
		if err := os.WriteFile(filepath.Join(ws, fmt.Sprintf("f%d.txt", i)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol := policy.DefaultPolicyConfig(ws)
	prov := &fnProvider{fn: func(n int, _ []compact.Message) (providers.Response, error) {
		if n <= 12 {
			return providers.Response{RawStopReason: "tool_calls", ToolCalls: readCall(fmt.Sprint(n), fmt.Sprintf("f%d.txt", n))}, nil
		}
		return providers.Response{Content: "done", RawStopReason: "stop"}, nil
	}}
	const maxCtx = 6200
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		Instruction:      "go",
		MaxContextTokens: maxCtx,
		Constraints:      TaskConstraints{MaxTurns: 16, NoTurnNotices: true},
	}, pol, prov, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("got %s/%d: %s", res.Status, res.ExitCode, res.Output)
	}
	target := float64(compact.TargetTokensFor(maxCtx))
	var thresholds []map[string]any
	for _, ev := range traceEvents(t, &buf) {
		if ev["t"] == "compaction" && ev["reason"] == "threshold" {
			thresholds = append(thresholds, ev)
		}
	}
	if len(thresholds) != 1 {
		t.Fatalf("want exactly 1 threshold compaction (no thrash), got %d: %v", len(thresholds), thresholds)
	}
	ev := thresholds[0]
	if ev["target_tokens"] != target {
		t.Fatalf("target_tokens = %v, want %v", ev["target_tokens"], target)
	}
	if after := ev["tokens_after"].(float64); after > target {
		t.Fatalf("tokens_after %v above target %v", after, target)
	}
}

// The over-budget escalation is unchanged: an unfoldable context still escalates.
func TestEscalationUnchangedWithTarget(t *testing.T) {
	pol := policy.DefaultPolicyConfig(t.TempDir())
	mock := providers.NewScriptedMockProvider()
	var buf bytes.Buffer
	res := RunTask(context.Background(), TaskSpec{
		Instruction:      strings.Repeat("x", 4000),
		MaxContextTokens: 200,
		Constraints:      TaskConstraints{MaxTurns: 2},
	}, pol, mock, trace.NewWriter(&buf))
	if res.ExitCode != policy.ExitEscalate || res.Escalation == nil || !strings.Contains(res.Escalation.Reason, "context_over_budget") {
		t.Fatalf("got exit=%d status=%s", res.ExitCode, res.Status)
	}
}
