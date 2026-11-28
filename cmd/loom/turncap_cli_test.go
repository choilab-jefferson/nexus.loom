package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

func TestTurnCapContextOutAndContinue(t *testing.T) {
	ws := t.TempDir()
	ctxPath := filepath.Join(t.TempDir(), "ctx.json")
	origHook := testProviderHook
	defer func() { testProviderHook = origHook }()

	callTurn := 0
	testProviderHook = func(name string) providers.Provider {
		callTurn++
		if callTurn == 1 {
			return providers.NewScriptedMockProvider(
				providers.Response{
					Content:       "working on step 1",
					RawStopReason: "tool_calls",
					ToolCalls:     []compact.ToolCall{{ID: "c1", Name: "list_dir", Arguments: map[string]any{"path": "."}}},
				},
				providers.Response{
					Content:       "partial at cap",
					RawStopReason: "tool_calls",
					ToolCalls:     []compact.ToolCall{{ID: "c2", Name: "list_dir", Arguments: map[string]any{"path": "."}}},
				},
			)
		}
		return providers.NewScriptedMockProvider(providers.Response{
			Content:       "resumed and finished",
			RawStopReason: "stop",
		})
	}

	code := runMain([]string{
		"-p", "start",
		"--workspace", ws,
		"--provider", "mock",
		"--max-turns", "2",
		"--turn-warning", "2",
		"--context-out", ctxPath,
	})
	if code != policy.ExitTaskFail {
		t.Fatalf("first run exit = %d, want %d (max_turns_exhausted)", code, policy.ExitTaskFail)
	}
	raw, err := os.ReadFile(ctxPath)
	if err != nil {
		t.Fatalf("context-out not written at cap: %v", err)
	}
	if !strings.Contains(string(raw), "max_turns_exhausted") {
		t.Fatalf("context-out missing max_turns_exhausted status: %s", string(raw))
	}

	// Continue from --context-in after max_turns_exhausted.
	code2 := runMain([]string{
		"-p", "finish",
		"--workspace", ws,
		"--provider", "mock",
		"--context-in", ctxPath,
		"--context-out", ctxPath,
	})
	if code2 != policy.ExitOK {
		t.Fatalf("continued run exit = %d, want 0", code2)
	}
}
