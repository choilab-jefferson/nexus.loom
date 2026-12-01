package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

func writeSchema(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOutputSchemaFlagExitCodes(t *testing.T) {
	origHook := testProviderHook
	defer func() { testProviderHook = origHook }()
	schema := writeSchema(t, `{"type":"object","required":["ok"]}`)
	run := func(schemaPath string, replies ...string) int {
		var rs []providers.Response
		for _, r := range replies {
			rs = append(rs, providers.Response{Content: r, RawStopReason: "stop"})
		}
		testProviderHook = func(string) providers.Provider { return providers.NewScriptedMockProvider(rs...) }
		return runMain([]string{"-p", "go", "--workspace", t.TempDir(), "--provider", "mock", "--output-schema", schemaPath})
	}
	if code := run(schema, `{"ok":true}`); code != policy.ExitOK {
		t.Fatalf("valid: exit %d", code)
	}
	if code := run(schema, "bad", `{"ok":1}`); code != policy.ExitOK {
		t.Fatalf("retry then valid: exit %d", code)
	}
	if code := run(schema, "bad", "bad", "bad"); code != policy.ExitTaskFail {
		t.Fatalf("persistently invalid: exit %d, want %d", code, policy.ExitTaskFail)
	}
	if code := run(filepath.Join(t.TempDir(), "missing.json"), `{}`); code != policy.ExitHarnessErr {
		t.Fatalf("missing schema file: exit %d, want %d", code, policy.ExitHarnessErr)
	}
	if code := run(writeSchema(t, `{"$ref":"#/x"}`), `{}`); code != policy.ExitHarnessErr {
		t.Fatalf("unsupported keyword: exit %d, want %d", code, policy.ExitHarnessErr)
	}
}
