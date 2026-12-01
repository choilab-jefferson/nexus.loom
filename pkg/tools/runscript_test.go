package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

// cat stands in for an interpreter: it "runs" the script by printing it, so no language runtime is needed.
func scriptCfg(t *testing.T) *policy.PolicyConfig {
	t.Helper()
	cfg := policy.DefaultPolicyConfig(t.TempDir())
	cfg.AllowCommands = [][]string{{"cat"}, {"python3"}}
	return cfg
}

func exec1(t *testing.T, name string, args map[string]any, cfg *policy.PolicyConfig) ToolResult {
	t.Helper()
	res, err := Execute(context.Background(), name, args, cfg)
	if err != nil {
		t.Fatalf("%s: unexpected fatal error: %v", name, err)
	}
	return res
}

func writeWS(t *testing.T, cfg *policy.PolicyConfig, rel, content string) {
	t.Helper()
	p := filepath.Join(cfg.Workspace, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunScriptWritesThenRuns(t *testing.T) {
	cfg := scriptCfg(t)
	res := exec1(t, "run_script", map[string]any{"path": "scripts/a.txt", "content": "hello script\n", "interpreter": []string{"cat"}}, cfg)
	if res.IsError || !strings.HasPrefix(res.Output, "wrote 13 bytes to scripts/a.txt (created)\n") || !strings.Contains(res.Output, "hello script") {
		t.Fatalf("want write line then run output, got %+v", res)
	}
	if res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("exit code: %+v", res.ExitCode)
	}
	got, err := os.ReadFile(filepath.Join(cfg.Workspace, "scripts/a.txt"))
	if err != nil || string(got) != "hello script\n" {
		t.Fatalf("script not written: %q %v", got, err)
	}
}

func TestRunScriptPassesArgs(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "extra.txt", "from-arg\n")
	res := exec1(t, "run_script", map[string]any{"path": "a.txt", "content": "A\n", "interpreter": []string{"cat"}, "args": []string{"extra.txt"}}, cfg)
	if !strings.Contains(res.Output, "A\n") || !strings.Contains(res.Output, "from-arg") {
		t.Fatalf("args not appended after the script path: %q", res.Output)
	}
}

func TestRunScriptWriteRefusedRunsNothing(t *testing.T) {
	cfg := scriptCfg(t)
	for _, path := range []string{"../escape.txt", ".git/hook.txt"} {
		res, err := Execute(context.Background(), "run_script", map[string]any{"path": path, "content": "x", "interpreter": []string{"cat"}}, cfg)
		if err == nil && (!res.IsError || res.ExitCode != nil) {
			t.Fatalf("%s: write refusal must run nothing, got %+v", path, res)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg.Workspace), "escape.txt")); err == nil {
		t.Fatal("script escaped the workspace")
	}
	// existing, unread file: write_file's stale guard refuses, so nothing runs
	writeWS(t, cfg, "old.txt", "precious\n")
	res := exec1(t, "run_script", map[string]any{"path": "old.txt", "content": "new", "interpreter": []string{"cat"}}, cfg)
	if !res.IsError || res.ExitCode != nil || !strings.Contains(res.Output, "was not read in this run") {
		t.Fatalf("want write_file refusal and no run, got %+v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(cfg.Workspace, "old.txt")); string(b) != "precious\n" {
		t.Fatalf("file changed: %q", b)
	}
	// write globs apply
	cfg.WriteAllow = []string{"out/**"}
	res = exec1(t, "run_script", map[string]any{"path": "s.txt", "content": "x", "interpreter": []string{"cat"}}, cfg)
	if !res.IsError || res.ViolationKind != "path_not_allowed" || res.ExitCode != nil {
		t.Fatalf("write glob miss must refuse and run nothing: %+v", res)
	}
}

func TestRunScriptValidatesArgvBeforeWriting(t *testing.T) {
	cfg := scriptCfg(t)
	cases := []struct {
		name string
		args map[string]any
		kind string
	}{
		{"not allowlisted", map[string]any{"path": "s.txt", "content": "x", "interpreter": []string{"rm"}}, "allowlist"},
		{"eval flag interpreter", map[string]any{"path": "s.py", "content": "x", "interpreter": []string{"python3", "-c"}}, "eval_flag"},
		{"eval flag in args", map[string]any{"path": "s.py", "content": "x", "interpreter": []string{"python3"}, "args": []string{"-e"}}, "eval_flag"},
		{"shell wrapper", map[string]any{"path": "s.sh", "content": "x", "interpreter": []string{"bash"}}, "eval_flag"},
		{"no interpreter", map[string]any{"path": "s.sh", "content": "x"}, "malformed"},
		{"option-like path", map[string]any{"path": "-x", "content": "x", "interpreter": []string{"cat"}}, "malformed"},
	}
	for _, c := range cases {
		res := exec1(t, "run_script", c.args, cfg)
		if !res.IsError || res.ViolationKind != c.kind {
			t.Errorf("%s: want recoverable %s, got %+v", c.name, c.kind, res)
		}
	}
	entries, _ := os.ReadDir(cfg.Workspace)
	if len(entries) != 0 {
		t.Fatalf("a refused argv must write nothing, workspace has %d entries", len(entries))
	}
}

func TestRunScriptEmptyAllowlistRefused(t *testing.T) {
	cfg := policy.DefaultPolicyConfig(t.TempDir())
	res := exec1(t, "run_script", map[string]any{"path": "s.txt", "content": "x", "interpreter": []string{"cat"}}, cfg)
	if !res.IsError || res.ViolationKind != "allowlist" {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(filepath.Join(cfg.Workspace, "s.txt")); err == nil {
		t.Fatal("written despite empty allowlist")
	}
}

func TestRunScriptThenRead(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "stages/b.txt", "stage B\n")
	res := exec1(t, "run_script", map[string]any{"path": "n.txt", "content": "stages/b.txt\n", "interpreter": []string{"cat"}, "then_read_stdout_last_line": true}, cfg)
	if res.IsError || !strings.Contains(res.Output, "--- then_read stages/b.txt ---\n1: stage B") {
		t.Fatalf("run_script then_read_stdout_last_line: %+v", res)
	}
}

func TestRunCommandThenRead(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "a.txt", "alpha\n")
	writeWS(t, cfg, "b.txt", "beta\n")
	res := exec1(t, "run_command", map[string]any{"argv": []string{"cat", "a.txt"}, "then_read": []any{"b.txt", "a.txt"}}, cfg)
	if res.IsError || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("%+v", res)
	}
	want := "alpha\n\n--- then_read b.txt ---\n1: beta\n[loom: lines 1-1 of 1; file ends with a newline]\n--- then_read a.txt ---\n1: alpha\n"
	if !strings.HasPrefix(res.Output, want) {
		t.Fatalf("got %q, want prefix %q", res.Output, want)
	}
	plain := exec1(t, "run_command", map[string]any{"argv": []string{"cat", "a.txt"}}, cfg)
	if plain.Output != "alpha\n" {
		t.Fatalf("without then_read the output is unchanged: %q", plain.Output)
	}
}

func TestRunCommandThenReadStdoutLastLine(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "next.txt", "NEXT\n")
	writeWS(t, cfg, "ptr.txt", "ignored first\nnext.txt\n\n  \n")
	res := exec1(t, "run_command", map[string]any{"argv": []string{"cat", "ptr.txt"}, "then_read_stdout_last_line": true}, cfg)
	if !strings.Contains(res.Output, "--- then_read next.txt ---\n1: NEXT") {
		t.Fatalf("last non-empty line not used as the path: %q", res.Output)
	}
	// explicit list first, then the stdout path
	writeWS(t, cfg, "x.txt", "X\n")
	res = exec1(t, "run_command", map[string]any{"argv": []string{"cat", "ptr.txt"}, "then_read": []string{"x.txt"}, "then_read_stdout_last_line": true}, cfg)
	if strings.Index(res.Output, "then_read x.txt") > strings.Index(res.Output, "then_read next.txt") || !strings.Contains(res.Output, "then_read next.txt") {
		t.Fatalf("order: %q", res.Output)
	}
	// no output: an error note, not a fatal error
	writeWS(t, cfg, "empty.txt", "")
	res = exec1(t, "run_command", map[string]any{"argv": []string{"cat", "empty.txt"}, "then_read_stdout_last_line": true}, cfg)
	if res.IsError || !strings.Contains(res.Output, "printed no output line") {
		t.Fatalf("%+v", res)
	}
}

func TestRunCommandThenReadAfterFailure(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "a.txt", "alpha\n")
	res := exec1(t, "run_command", map[string]any{"argv": []string{"cat", "missing.txt"}, "then_read": []string{"a.txt"}}, cfg)
	if res.ExitCode == nil || *res.ExitCode == 0 || !strings.Contains(res.Output, "[exit_error:") || !strings.Contains(res.Output, "--- then_read a.txt ---\n1: alpha") {
		t.Fatalf("any exit code still reads: %+v", res)
	}
	// the exit_error note is never taken as the last output line
	res = exec1(t, "run_command", map[string]any{"argv": []string{"cat", "missing.txt"}, "then_read_stdout_last_line": true}, cfg)
	if strings.Contains(res.Output, "then_read [exit_error") {
		t.Fatalf("exit_error note used as a path: %q", res.Output)
	}
}

func TestThenReadRefusalsAreReadFileErrors(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "a.txt", "alpha\n")
	var want []string
	paths := []string{"../outside.txt", "nope.txt"}
	for _, p := range paths {
		_, err := execReadFile(map[string]any{"path": p}, cfg)
		if err == nil {
			t.Fatalf("read_file unexpectedly allowed %s", p)
		}
		want = append(want, err.Error())
	}
	res := exec1(t, "run_command", map[string]any{"argv": []string{"cat", "a.txt"}, "then_read": paths}, cfg)
	if res.IsError || !strings.HasPrefix(res.Output, "alpha\n") {
		t.Fatalf("a refused file must not make the call an error: %+v", res)
	}
	for _, w := range want {
		if !strings.Contains(res.Output, "error: "+w) {
			t.Errorf("then_read output lacks read_file error %q:\n%s", w, res.Output)
		}
	}
	if res.ViolationKind != "path_escape" {
		t.Errorf("a refused then_read path must be recorded as a violation kind, got %q", res.ViolationKind)
	}
}

// Deny patterns (.env*, .git) are fatal in read_file, so they are fatal through then_read too.
func TestThenReadDenyGlobIsFatalLikeReadFile(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "a.txt", "alpha\n")
	writeWS(t, cfg, ".env", "SECRET=1\n")
	_, readErr := execReadFile(map[string]any{"path": ".env"}, cfg)
	kind, ok := policy.ViolationKindOf(readErr)
	if !ok {
		t.Fatalf("precondition: read_file(.env) should be a violation, got %v", readErr)
	}
	res, err := Execute(context.Background(), "run_command", map[string]any{"argv": []string{"cat", "a.txt"}, "then_read": []string{".env"}}, cfg)
	if kind.Recoverable() {
		if err != nil || strings.Contains(res.Output, "SECRET") {
			t.Fatalf("%v %+v", err, res)
		}
		return
	}
	if err == nil || strings.Contains(res.Output, "SECRET") {
		t.Fatalf("then_read of a denied path must be fatal as read_file is: %v %+v", err, res)
	}
}

func TestThenReadHonorsReadGlobs(t *testing.T) {
	cfg := scriptCfg(t)
	cfg.ReadAllow = []string{"open/**"}
	writeWS(t, cfg, "open/a.txt", "ok\n")
	writeWS(t, cfg, "closed/b.txt", "no\n")
	res := exec1(t, "run_command", map[string]any{"argv": []string{"cat", "open/a.txt"}, "then_read": []string{"closed/b.txt", "open/a.txt"}}, cfg)
	if strings.Contains(res.Output, "no\n") || !strings.Contains(res.Output, "not permitted for read") || !strings.Contains(res.Output, "1: ok") {
		t.Fatalf("%q", res.Output)
	}
	if res.ViolationKind != "path_not_allowed" {
		t.Fatalf("kind %q", res.ViolationKind)
	}
}

func TestThenReadPHIModeEscapeIsFatalLikeReadFile(t *testing.T) {
	cfg := scriptCfg(t)
	cfg.PHIMode = true
	writeWS(t, cfg, "a.txt", "alpha\n")
	_, readErr := execReadFile(map[string]any{"path": "../outside.txt"}, cfg)
	if kind, ok := policy.ViolationKindOf(readErr); !ok || kind.Recoverable() {
		t.Fatalf("precondition: read_file escape must be fatal in PHI mode, got %v", readErr)
	}
	_, err := Execute(context.Background(), "run_command", map[string]any{"argv": []string{"cat", "a.txt"}, "then_read": []string{"../outside.txt"}}, cfg)
	if err == nil {
		t.Fatal("then_read escape must be fatal in PHI mode, as read_file is")
	}
	if kind, ok := policy.ViolationKindOf(err); !ok || kind.Recoverable() {
		t.Fatalf("want a fatal violation, got %v", err)
	}
}

func TestThenReadCap(t *testing.T) {
	cfg := scriptCfg(t)
	var paths []string
	for i := 0; i < maxThenRead+3; i++ {
		rel := fmt.Sprintf("f%d.txt", i)
		writeWS(t, cfg, rel, fmt.Sprintf("content-%d\n", i))
		paths = append(paths, rel)
	}
	res := exec1(t, "run_command", map[string]any{"argv": []string{"cat", "f0.txt"}, "then_read": paths}, cfg)
	if got := strings.Count(res.Output, "--- then_read f"); got != maxThenRead {
		t.Fatalf("read %d files, want cap %d:\n%s", got, maxThenRead, res.Output)
	}
	if !strings.Contains(res.Output, "3 more path(s) not read (limit 8)") || strings.Contains(res.Output, "content-9") {
		t.Fatalf("cap note missing or file past the cap read:\n%s", res.Output)
	}
}

func TestThenReadOutputIsClamped(t *testing.T) {
	cfg := scriptCfg(t)
	cfg.MaxOutputBytes = 600
	writeWS(t, cfg, "big.txt", strings.Repeat("0123456789\n", 200))
	res := exec1(t, "run_command", map[string]any{"argv": []string{"cat", "big.txt"}, "then_read": []string{"big.txt"}}, cfg)
	if !res.Truncated || res.BytesPassed > 600 {
		t.Fatalf("the shared output cap applies: %+v", res.BytesPassed)
	}
}

func TestScriptArgv(t *testing.T) {
	got := ScriptArgv(map[string]any{"interpreter": []any{"python3", "-u"}, "path": "s.py", "args": []any{"a", "b"}})
	if strings.Join(got, " ") != "python3 -u s.py a b" {
		t.Fatalf("%v", got)
	}
}

func TestRunScriptSchemaDescribesPathAndInterpreter(t *testing.T) {
	for _, s := range BuiltinSchemas() {
		if s.Name != "run_script" {
			continue
		}
		props := s.Parameters["properties"].(map[string]any)
		path := props["path"].(map[string]any)["description"].(string)
		if !strings.Contains(path, "workspace-relative") || !strings.Contains(path, "/tmp") {
			t.Errorf("path description: %q", path)
		}
		interp := props["interpreter"].(map[string]any)["description"].(string)
		if !strings.Contains(interp, "non-shell") || !strings.Contains(interp, "bash/sh") {
			t.Errorf("interpreter description: %q", interp)
		}
		return
	}
	t.Fatal("run_script schema missing")
}

// A refused write path (write_file, run_script) points the model at the scratch dir.
func TestPathEscapeRefusalHintsScratchDir(t *testing.T) {
	cfg := scriptCfg(t)
	for _, tool := range []string{"write_file", "run_script"} {
		args := map[string]any{"path": "/tmp/x.py", "content": "print(1)\n"}
		if tool == "run_script" {
			// cat, not python3: the interpreter is resolved before the path check and CI images lack python3.
			args["interpreter"] = []string{"cat"}
		}
		res, err := Execute(context.Background(), tool, args, cfg)
		if err != nil {
			t.Fatalf("%s: unexpected fatal error: %v", tool, err)
		}
		if res.ViolationKind != "path_escape" || !strings.Contains(res.Output, "use a workspace path such as .loom/tmp/<name>") {
			t.Errorf("%s: kind=%q output=%q", tool, res.ViolationKind, res.Output)
		}
	}
	// read_file escapes carry no write hint.
	res, _ := Execute(context.Background(), "read_file", map[string]any{"path": "/etc/hostname"}, cfg)
	if strings.Contains(res.Output, ".loom/tmp") {
		t.Errorf("read_file refusal must not carry the scratch hint: %q", res.Output)
	}
}
