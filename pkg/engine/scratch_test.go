package engine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

func writeScratchCall(id, name string) providers.Response {
	return toolCallResp(id, "write_file", map[string]any{"path": ".loom/tmp/" + name, "content": "x\n"})
}

func runScratch(t *testing.T, ws string, mock providers.Provider) TaskResult {
	t.Helper()
	spec := TaskSpec{Instruction: "go", Constraints: TaskConstraints{MaxTurns: 6}}
	return RunTask(context.Background(), spec, policy.DefaultPolicyConfig(ws), mock, trace.NewWriter(&bytes.Buffer{}))
}

func TestScratchRemovedOnSuccessAndExcludedFromFilesChanged(t *testing.T) {
	ws := t.TempDir()
	mock := providers.NewScriptedMockProvider(
		writeScratchCall("1", "step.py"),
		toolCallResp("2", "write_file", map[string]any{"path": "keep.txt", "content": "k"}),
		providers.Response{Content: "done", RawStopReason: "stop"},
	)
	res := runScratch(t, ws, mock)
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("%s: %s", res.Status, res.Output)
	}
	if _, err := os.Stat(filepath.Join(ws, ".loom")); !os.IsNotExist(err) {
		t.Fatalf(".loom must be removed when empty after the run: %v", err)
	}
	if got := strings.Join(res.FilesChanged.Added, ","); got != "keep.txt" {
		t.Fatalf("files_changed.added = %q, want only keep.txt", got)
	}
}

func TestScratchRemovedOnFailureKeepsOtherLoomContent(t *testing.T) {
	ws := t.TempDir()
	jobs := filepath.Join(ws, ".loom", "jobs")
	if err := os.MkdirAll(jobs, 0o755); err != nil {
		t.Fatal(err)
	}
	mock := providers.NewScriptedMockProvider(
		writeScratchCall("1", "step.py"),
		providers.Response{Content: "boom", RawStopReason: "refusal"},
	)
	res := runScratch(t, ws, mock)
	if res.ExitCode == policy.ExitOK {
		t.Fatalf("precondition: run should fail, got %s", res.Status)
	}
	if _, err := os.Stat(filepath.Join(ws, ".loom", "tmp")); !os.IsNotExist(err) {
		t.Fatalf(".loom/tmp must be removed after a failed run: %v", err)
	}
	if _, err := os.Stat(jobs); err != nil {
		t.Fatalf(".loom/jobs must survive: %v", err)
	}
	if len(res.FilesChanged.Added) != 0 {
		t.Fatalf("scratch leaked into files_changed: %+v", res.FilesChanged)
	}
}

func TestScratchKeptOnPausedAndRemovedOnResumeEnd(t *testing.T) {
	ws := t.TempDir()
	mock := providers.NewScriptedMockProvider(
		writeScratchCall("1", "step.py"),
		providers.Response{Content: "wait", RawStopReason: "pause_turn"},
	)
	res := runScratch(t, ws, mock)
	if res.Status != "paused" {
		t.Fatalf("precondition: status %s", res.Status)
	}
	if _, err := os.Stat(filepath.Join(ws, ".loom", "tmp", "step.py")); err != nil {
		t.Fatalf("scratch must be kept on a paused run: %v", err)
	}
	if len(res.FilesChanged.Added) != 0 {
		t.Fatalf("scratch leaked into files_changed: %+v", res.FilesChanged)
	}
	// A later run that ends terminally cleans it up.
	res = runScratch(t, ws, providers.NewScriptedMockProvider(providers.Response{Content: "done", RawStopReason: "stop"}))
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("%s: %s", res.Status, res.Output)
	}
	if _, err := os.Stat(filepath.Join(ws, ".loom")); !os.IsNotExist(err) {
		t.Fatalf("scratch must be removed when the continued run ends: %v", err)
	}
}

func TestScratchSymlinkIsNotFollowed(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "precious.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".loom"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, ".loom", "tmp")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	res := runScratch(t, ws, providers.NewScriptedMockProvider(providers.Response{Content: "done", RawStopReason: "stop"}))
	if res.ExitCode != policy.ExitOK {
		t.Fatalf("%s: %s", res.Status, res.Output)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
		t.Fatalf("symlink target was touched: %q %v", b, err)
	}

	// A symlinked .loom itself is not followed either.
	ws2 := t.TempDir()
	real := t.TempDir()
	if err := os.MkdirAll(filepath.Join(real, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "tmp", "f"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(ws2, ".loom")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	runScratch(t, ws2, providers.NewScriptedMockProvider(providers.Response{Content: "done", RawStopReason: "stop"}))
	if _, err := os.Stat(filepath.Join(real, "tmp", "f")); err != nil {
		t.Fatalf("symlinked .loom target was touched: %v", err)
	}
}

func TestDefaultSystemPromptStatesNoShellRules(t *testing.T) {
	for _, want := range []string{"There is no shell", "argv", "run_script", "workspace-relative", ".loom/tmp/", "removed automatically"} {
		if !strings.Contains(defaultSystemPrompt, want) {
			t.Errorf("default system prompt lacks %q: %q", want, defaultSystemPrompt)
		}
	}
}
