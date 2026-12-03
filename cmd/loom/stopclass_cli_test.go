package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

// TestResultJSONCarriesStopClassAndRetryable: --json output has retryable and stop_class for a
// success (false) and a max_turns run (true), and the numbers match engine.Classify.
func TestResultJSONCarriesStopClassAndRetryable(t *testing.T) {
	orig := testProviderHook
	defer func() { testProviderHook = orig }()
	cases := []struct {
		name      string
		resp      providers.Response
		extra     []string
		exit      int
		status    string
		class     string
		retryable bool
	}{
		{"success", providers.Response{Content: "ok", RawStopReason: "stop"}, nil, policy.ExitOK, "success", "success", false},
		{"max_turns", providers.Response{Content: "step", RawStopReason: "tool_calls",
			ToolCalls: []compact.ToolCall{{ID: "c1", Name: "list_dir", Arguments: map[string]any{"path": "."}}}},
			[]string{"--max-turns", "1"}, policy.ExitTaskFail, "max_turns_exhausted", "max_turns", true},
	}
	for _, c := range cases {
		testProviderHook = func(string) providers.Provider { return providers.NewScriptedMockProvider(c.resp) }
		args := append([]string{"-p", "x", "--workspace", t.TempDir(), "--provider", "mock", "--json"}, c.extra...)
		rc, out, _ := run(t, "", args...)
		if rc != c.exit {
			t.Fatalf("%s: exit %d, want %d (out %s)", c.name, rc, c.exit, out)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
			t.Fatalf("%s: bad JSON %q: %v", c.name, out, err)
		}
		if m["status"] != c.status || m["stop_class"] != c.class || m["retryable"] != c.retryable {
			t.Fatalf("%s: status=%v stop_class=%v retryable=%v", c.name, m["status"], m["stop_class"], m["retryable"])
		}
		if m["schema_version"] != float64(1) {
			t.Fatalf("%s: schema_version = %v", c.name, m["schema_version"])
		}
	}
}
