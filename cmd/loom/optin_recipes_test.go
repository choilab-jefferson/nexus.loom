package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

// recipeStep is one scripted tool call and the substring its tool result must contain.
type recipeStep struct {
	tool string
	args map[string]any
	want string
}

// recipeProvider replays steps in order and records every tool result it is shown.
type recipeProvider struct {
	steps   []recipeStep
	results []string
}

func (p *recipeProvider) Chat(_ context.Context, _ compact.PrefixHeader, msgs []compact.Message, _ int) (providers.Response, error) {
	base := providers.Response{RawStopReason: "stop", PromptTokens: 10, OutputTokens: 5, Provider: "mock"}
	if last := msgs[len(msgs)-1]; last.Role == "tool" {
		p.results = append(p.results, last.Content)
	}
	if n := len(p.results); n < len(p.steps) {
		s := p.steps[n]
		base.ToolCalls = []compact.ToolCall{{ID: "c" + string(rune('a'+n)), Name: s.tool, Arguments: s.args}}
		return base, nil
	}
	base.Content = "done"
	return base, nil
}

// recipeBins puts stub executables on PATH that print what they were given (and whether the
// API key and a lite variable reached them), so a recipe's allowed outcome is observable.
func recipeBins(t *testing.T, names ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		body := "#!/bin/sh\necho \"" + n + " ran: $* key=${ANTHROPIC_API_KEY:-unset} bus=${NEXUS_BUS_DIR:-unset}\"\n"
		if err := os.WriteFile(filepath.Join(dir, n), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func runRecipes(t *testing.T, steps []recipeStep, extra ...string) *recipeProvider {
	t.Helper()
	p := &recipeProvider{steps: steps}
	testProviderHook = func(string) providers.Provider { return p }
	t.Cleanup(func() { testProviderHook = nil })
	args := append([]string{"-p", "go", "--provider", "mock", "--workspace", t.TempDir(), "--max-turns", "40"}, extra...)
	if rc, _, errS := run(t, "", args...); rc != 0 {
		t.Fatalf("run exit %d: %s", rc, errS)
	}
	if len(p.results) != len(steps) {
		t.Fatalf("got %d tool results, want %d: %q", len(p.results), len(steps), p.results)
	}
	for i, s := range steps {
		if !strings.Contains(p.results[i], s.want) {
			t.Errorf("step %d %v %v: result %q lacks %q", i, s.tool, s.args, p.results[i], s.want)
		}
	}
	return p
}

func cmdStep(want string, argv ...string) recipeStep {
	a := make([]any, len(argv))
	for i, s := range argv {
		a[i] = s
	}
	return recipeStep{tool: "run_command", args: map[string]any{"argv": a}, want: want}
}

// The recipes in docs/opt-in-recipes.md, replayed through a scripted mock provider with stub
// executables: allowed examples run, the documented limits are refused.
func TestOptInRecipes(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-test-value")
	t.Setenv("NEXUS_BUS_DIR", "/tmp/bus-test")
	recipeBins(t, "curl", "claude", "loom", "nexus-lite", "python3", "make")

	steps := []recipeStep{
		// web fetch
		cmdStep("curl ran: -sS https://example.invalid/data.json", "curl", "-sS", "https://example.invalid/data.json"),
		cmdStep("forbidden shell evaluation argument", "curl", "-c", "jar.txt", "https://example.invalid/"),
		cmdStep("curl ran: --cookie-jar jar.txt", "curl", "--cookie-jar", "jar.txt", "https://example.invalid/"),
		// nested agent: -p is refused only for interpreters; the key is not passed without --pass-env
		cmdStep("claude ran: -p summarize README.md key=unset", "claude", "-p", "summarize README.md"),
		cmdStep("loom ran: -p list the tests", "loom", "-p", "list the tests"),
		cmdStep("forbidden shell evaluation argument", "claude", "-p", "run $(id)"),
		cmdStep("forbidden shell evaluation argument", "claude", "-p", "run `id`"),
		cmdStep("forbidden interpreter inline-code flag", "python3", "-p", "1"),
		// lite CLIs: prefix match only
		cmdStep("nexus-lite ran: job status", "nexus-lite", "job", "status"),
		cmdStep("nexus-lite ran: delegate worker do-it", "nexus-lite", "delegate", "worker", "do-it"),
		cmdStep("nexus-lite ran: bus send main hello key=unset bus=unset", "nexus-lite", "bus", "send", "main", "hello"),
		cmdStep("does not match any allow_commands entry", "nexus-lite", "bus", "read"),
		// launcher caveat: the launched command is not checked, make stays closed when run directly
		cmdStep("nexus-lite ran: job start build -- make test", "nexus-lite", "job", "start", "build", "--", "make", "test"),
		cmdStep("closed by default", "make", "test"),
		// pyexec through run_script
		{tool: "run_script", args: map[string]any{
			"path": ".loom/tmp/step.py", "content": "print(1)\n",
			"interpreter": []any{"nexus-lite", "pyexec"},
		}, want: "nexus-lite ran: pyexec .loom/tmp/step.py"},
	}
	runRecipes(t, steps,
		"--allow-cmd", "curl", "--allow-cmd", "claude -p", "--allow-cmd", "loom -p",
		"--allow-cmd", "python3",
		"--allow-cmd", "nexus-lite job", "--allow-cmd", "nexus-lite delegate",
		"--allow-cmd", "nexus-lite bus send", "--allow-cmd", "nexus-lite pyexec")
}

// --pass-env: the API key reaches the child only by exact name; NEXUS_* passes by prefix.
func TestOptInRecipesPassEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-test-value")
	t.Setenv("NEXUS_BUS_DIR", "/tmp/bus-test")
	recipeBins(t, "claude", "nexus-lite")

	runRecipes(t, []recipeStep{
		cmdStep("claude ran: -p hi key=sk-test-value", "claude", "-p", "hi"),
		cmdStep("bus=/tmp/bus-test", "nexus-lite", "bus", "send", "main", "hi"),
	}, "--allow-cmd", "claude -p", "--allow-cmd", "nexus-lite bus send",
		"--pass-env", "ANTHROPIC_API_KEY", "--pass-env", "NEXUS_*")

	// A prefix never carries a secret-looking name.
	runRecipes(t, []recipeStep{
		cmdStep("key=unset", "claude", "-p", "hi"),
	}, "--allow-cmd", "claude -p", "--pass-env", "ANTHROPIC_*")
}

// --open-wrapper: make runs only for an allowlisted prefix; npm stays closed unless named.
func TestOptInRecipesOpenWrapper(t *testing.T) {
	recipeBins(t, "make", "npm", "bash")
	runRecipes(t, []recipeStep{
		cmdStep("make ran: test", "make", "test"),
		cmdStep("does not match any allow_commands entry", "make", "deploy"),
		cmdStep("closed by default", "npm", "test"),
		cmdStep("forbidden shell or wrapper executable", "bash", "-c", "make test"),
	}, "--open-wrapper", "make", "--allow-cmd", "make test", "--allow-cmd", "npm test", "--allow-cmd", "bash")
}
