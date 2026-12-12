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

func TestReadPathsReadsInOrderWithHeaders(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "b.txt", "bravo\n")
	writeWS(t, cfg, "a.txt", "alpha\n")
	res := exec1(t, "read_file", map[string]any{"paths": []any{"b.txt", "a.txt", "./b.txt"}}, cfg)
	if res.IsError {
		t.Fatalf("%+v", res)
	}
	ib, ia := strings.Index(res.Output, "--- b.txt ---\n1: bravo"), strings.Index(res.Output, "--- a.txt ---\n1: alpha")
	if ib < 0 || ia < 0 || ib > ia {
		t.Fatalf("want b then a with headers:\n%s", res.Output)
	}
	if strings.Count(res.Output, "bravo") != 1 {
		t.Fatalf("duplicate path must be read once:\n%s", res.Output)
	}
}

func TestReadPathsGlobSortedAndPathFirst(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "stages/s2.md", "two\n")
	writeWS(t, cfg, "stages/s1.md", "one\n")
	writeWS(t, cfg, "stages/sub/s3.md", "three\n")
	writeWS(t, cfg, "start.md", "start\n")
	res := exec1(t, "read_file", map[string]any{"path": "start.md", "paths": []any{"stages/*.md"}}, cfg)
	i0, i1, i2 := strings.Index(res.Output, "--- start.md ---"), strings.Index(res.Output, "--- stages/s1.md ---"), strings.Index(res.Output, "--- stages/s2.md ---")
	if i0 < 0 || i1 < 0 || i2 < 0 || !(i0 < i1 && i1 < i2) {
		t.Fatalf("want start.md, s1, s2 in order:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "three") || strings.Contains(res.Output, "--- stages/sub") {
		t.Fatalf("a single * must not descend or read directories:\n%s", res.Output)
	}
}

func TestReadPathsLimitListsTheRest(t *testing.T) {
	cfg := scriptCfg(t)
	for i := 0; i < maxReadPaths+3; i++ {
		writeWS(t, cfg, fmt.Sprintf("f%02d.txt", i), fmt.Sprintf("content-%02d\n", i))
	}
	res := exec1(t, "read_file", map[string]any{"paths": []any{"f*.txt"}}, cfg)
	if got := strings.Count(res.Output, "--- f"); got != maxReadPaths {
		t.Fatalf("read %d files, want %d:\n%s", got, maxReadPaths, res.Output)
	}
	if !strings.Contains(res.Output, "[loom: 3 more files not read (limit 8 per call): f08.txt, f09.txt, f10.txt]") || strings.Contains(res.Output, "content-08") {
		t.Fatalf("limit note missing or file past the limit read:\n%s", res.Output)
	}
}

func TestReadPathsCapsPerFileAndScalesTotal(t *testing.T) {
	cfg := scriptCfg(t)
	cfg.MaxOutputBytes = 512
	big := strings.Repeat("y", 60) + "\n"
	writeWS(t, cfg, "big.txt", strings.Repeat(big, 40)) // about 2.6 KB, over the 512-byte cap
	for i := 0; i < 3; i++ {
		writeWS(t, cfg, fmt.Sprintf("s%d.txt", i), fmt.Sprintf("small-%d\n", i))
	}
	res := exec1(t, "read_file", map[string]any{"paths": []any{"big.txt", "s*.txt"}}, cfg)
	if !strings.Contains(res.Output, "[loom:truncated") {
		t.Fatalf("the big file section must be capped:\n%s", res.Output)
	}
	for i := 0; i < 3; i++ {
		if !strings.Contains(res.Output, fmt.Sprintf("1: small-%d", i)) {
			t.Fatalf("small files must survive the big one (total cap scales with files):\n%s", res.Output)
		}
	}
	if res.BytesPassed > 4*512 {
		t.Fatalf("total %d over 4 x cap", res.BytesPassed)
	}
}

func TestReadPathsSingleEntryKeepsSingleCap(t *testing.T) {
	cfg := scriptCfg(t)
	cfg.MaxOutputBytes = 256
	writeWS(t, cfg, "big.txt", strings.Repeat(strings.Repeat("z", 60)+"\n", 40))
	res := exec1(t, "read_file", map[string]any{"paths": []any{"big.txt"}}, cfg)
	if !res.Truncated || res.BytesPassed > 256 {
		t.Fatalf("one file must get the plain cap: %+v", res)
	}
}

func TestReadPathsGlobEscapeRefusedWithoutListing(t *testing.T) {
	cfg := scriptCfg(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "leakname.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(cfg.Workspace, outside)
	if err != nil {
		t.Fatal(err)
	}
	for _, pat := range []string{filepath.Join(rel, "*.txt"), filepath.Join(outside, "*.txt")} {
		res := exec1(t, "read_file", map[string]any{"paths": []any{pat}}, cfg)
		if strings.Contains(res.Output, "leakname") || res.ViolationKind != "path_escape" {
			t.Fatalf("%s: want a path_escape refusal without names, got %+v", pat, res)
		}
	}
}

func TestReadPathsGlobSkipsDeniedWithoutNamingOrEnding(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "a.txt", "alpha\n")
	writeWS(t, cfg, ".env.local", "SECRET=1\n")
	res, err := Execute(context.Background(), "read_file", map[string]any{"paths": []any{"*"}}, cfg)
	if err != nil {
		t.Fatalf("a denied glob match must be skipped, not fatal: %v", err)
	}
	if strings.Contains(res.Output, "SECRET") || strings.Contains(res.Output, ".env") || !strings.Contains(res.Output, "1: alpha") {
		t.Fatalf("%q", res.Output)
	}
	if !strings.Contains(res.Output, "[loom: 1 glob matches skipped by workspace policy]") {
		t.Fatalf("skip count missing: %q", res.Output)
	}
}

func TestReadPathsExplicitDeniedPathIsFatalLikeReadFile(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "a.txt", "alpha\n")
	writeWS(t, cfg, ".env", "SECRET=1\n")
	_, readErr := execReadFile(map[string]any{"path": ".env"}, cfg)
	kind, ok := policy.ViolationKindOf(readErr)
	if !ok {
		t.Fatalf("precondition: read_file(.env) should be a violation, got %v", readErr)
	}
	res, err := Execute(context.Background(), "read_file", map[string]any{"paths": []any{"a.txt", ".env"}}, cfg)
	if strings.Contains(res.Output, "SECRET") {
		t.Fatalf("leaked: %q", res.Output)
	}
	if !kind.Recoverable() && err == nil {
		t.Fatal("an explicit denied path must be fatal as read_file is")
	}
}

func TestReadPathsHonorsReadGlobsInline(t *testing.T) {
	cfg := scriptCfg(t)
	cfg.ReadAllow = []string{"open/**"}
	writeWS(t, cfg, "open/a.txt", "ok\n")
	writeWS(t, cfg, "closed/b.txt", "no\n")
	res := exec1(t, "read_file", map[string]any{"paths": []any{"closed/b.txt", "open/a.txt", "closed/*.txt"}}, cfg)
	if strings.Contains(res.Output, "1: no") || !strings.Contains(res.Output, "not permitted for read") || !strings.Contains(res.Output, "1: ok") {
		t.Fatalf("%q", res.Output)
	}
	if res.ViolationKind != "path_not_allowed" {
		t.Fatalf("kind %q", res.ViolationKind)
	}
}

func TestReadPathsPHIEscapeIsFatal(t *testing.T) {
	cfg := scriptCfg(t)
	cfg.PHIMode = true
	writeWS(t, cfg, "a.txt", "alpha\n")
	for _, p := range []string{"../outside.txt", "../*.txt"} {
		_, err := Execute(context.Background(), "read_file", map[string]any{"paths": []any{"a.txt", p}}, cfg)
		if kind, ok := policy.ViolationKindOf(err); !ok || kind.Recoverable() {
			t.Fatalf("%s: want a fatal violation in PHI mode, got %v", p, err)
		}
	}
}

func TestReadPathsNoMatchAndEmpty(t *testing.T) {
	cfg := scriptCfg(t)
	writeWS(t, cfg, "a.txt", "alpha\n")
	res := exec1(t, "read_file", map[string]any{"paths": []any{"*.none", "a.txt"}}, cfg)
	if !strings.Contains(res.Output, "--- *.none ---\nerror: no readable files match") || !strings.Contains(res.Output, "1: alpha") {
		t.Fatalf("%q", res.Output)
	}
	res = exec1(t, "read_file", map[string]any{"paths": []any{}}, cfg)
	if !res.IsError || !strings.Contains(res.Output, "needs path or paths") {
		t.Fatalf("empty call must be a recoverable error: %+v", res)
	}
}

func TestReadFileSchemaHasPaths(t *testing.T) {
	for _, s := range BuiltinSchemas() {
		if s.Name != "read_file" {
			continue
		}
		props := s.Parameters["properties"].(map[string]any)
		if _, ok := props["paths"]; !ok {
			t.Fatal("read_file schema lacks paths")
		}
		if req, ok := s.Parameters["required"].([]string); ok && len(req) != 0 {
			t.Fatalf("path must not be required when paths exists: %v", req)
		}
		return
	}
	t.Fatal("no read_file schema")
}
