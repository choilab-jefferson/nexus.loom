package main

import (
	"flag"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/engine"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

func TestToolsFlagCommaAndRepeatable(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	cap := addCapabilityFlags(fs)
	if err := fs.Parse([]string{"--tools", "read_file, write_file", "--tools", "list_dir", "--tools", "read_file"}); err != nil {
		t.Fatal(err)
	}
	spec := engine.TaskSpec{}
	cap.apply(&spec)
	if want := []string{"read_file", "write_file", "list_dir"}; !reflect.DeepEqual(spec.Constraints.Tools, want) {
		t.Errorf("tools = %v, want %v", spec.Constraints.Tools, want)
	}
}

func TestToolsFlagOverridesSpec(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	cap := addCapabilityFlags(fs)
	_ = fs.Parse([]string{"--tools", "read_file"})
	spec := engine.TaskSpec{}
	spec.Constraints.Tools = []string{"write_file"}
	cap.apply(&spec)
	if want := []string{"read_file"}; !reflect.DeepEqual(spec.Constraints.Tools, want) {
		t.Errorf("tools = %v, want %v", spec.Constraints.Tools, want)
	}

	fs = flag.NewFlagSet("t", flag.ContinueOnError)
	cap = addCapabilityFlags(fs)
	_ = fs.Parse(nil)
	spec.Constraints.Tools = []string{"write_file"}
	cap.apply(&spec)
	if want := []string{"write_file"}; !reflect.DeepEqual(spec.Constraints.Tools, want) {
		t.Errorf("unset flag must keep spec tools, got %v", spec.Constraints.Tools)
	}
}

func TestTaskFileToolsField(t *testing.T) {
	p := t.TempDir() + "/task.json"
	writeFile(t, p, `{"instruction":"x","constraints":{"tools":["read_file"]}}`)
	spec, err := engine.LoadTaskFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(spec.Constraints.Tools, []string{"read_file"}) {
		t.Errorf("tools = %v", spec.Constraints.Tools)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMaxDisallowedToolRequestsFlag(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	cap := addCapabilityFlags(fs)
	_ = fs.Parse(nil)
	spec := engine.TaskSpec{}
	cap.apply(&spec)
	if spec.Constraints.MaxDisallowedToolRequests != nil {
		t.Fatal("unset flag must leave the limit unset (no default)")
	}

	fs = flag.NewFlagSet("t", flag.ContinueOnError)
	cap = addCapabilityFlags(fs)
	if err := fs.Parse([]string{"--max-disallowed-tool-requests", "0"}); err != nil {
		t.Fatal(err)
	}
	cap.apply(&spec)
	if p := spec.Constraints.MaxDisallowedToolRequests; p == nil || *p != 0 {
		t.Fatalf("explicit 0 must be kept, got %v", p)
	}

	fs = flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addCapabilityFlags(fs)
	if err := fs.Parse([]string{"--max-disallowed-tool-requests", "-1"}); err == nil {
		t.Error("negative value should fail")
	}
}

func TestTaskFileMaxDisallowedField(t *testing.T) {
	p := t.TempDir() + "/task.json"
	writeFile(t, p, `{"instruction":"x","constraints":{"max_disallowed_tool_requests":3}}`)
	spec, err := engine.LoadTaskFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if v := spec.Constraints.MaxDisallowedToolRequests; v == nil || *v != 3 {
		t.Fatalf("got %v", v)
	}
}

func TestPathGlobFlagsAndPolicy(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	cap := addCapabilityFlags(fs)
	if err := fs.Parse([]string{"--read-glob", "inputs/**", "--write-glob", "work/**", "--write-glob", "outputs/**"}); err != nil {
		t.Fatal(err)
	}
	spec := engine.TaskSpec{}
	spec.Constraints.ReadGlobs = []string{"other/**"}
	cap.apply(&spec)
	if want := []string{"inputs/**"}; !reflect.DeepEqual(spec.Constraints.ReadGlobs, want) {
		t.Errorf("read globs = %v", spec.Constraints.ReadGlobs)
	}
	if want := []string{"work/**", "outputs/**"}; !reflect.DeepEqual(spec.Constraints.WriteGlobs, want) {
		t.Errorf("write globs = %v", spec.Constraints.WriteGlobs)
	}

	pol := policy.DefaultPolicyConfig(t.TempDir())
	applyPolicyExtras(spec, pol)
	if want := []string{"work/**", "outputs/**"}; !reflect.DeepEqual(pol.WriteAllow, want) {
		t.Errorf("WriteAllow = %v", pol.WriteAllow)
	}
	// Written files stay readable for verification.
	if want := []string{"inputs/**", "work/**", "outputs/**"}; !reflect.DeepEqual(pol.ReadAllow, want) {
		t.Errorf("ReadAllow = %v", pol.ReadAllow)
	}

	pol = policy.DefaultPolicyConfig(t.TempDir())
	applyPolicyExtras(engine.TaskSpec{}, pol)
	if !reflect.DeepEqual(pol.ReadAllow, []string{"**"}) || !reflect.DeepEqual(pol.WriteAllow, []string{"**"}) {
		t.Errorf("defaults changed: read %v write %v", pol.ReadAllow, pol.WriteAllow)
	}
}

func TestTaskFileGlobFields(t *testing.T) {
	p := t.TempDir() + "/task.json"
	writeFile(t, p, `{"instruction":"x","constraints":{"read_globs":["inputs/**"],"write_globs":["work/**"]}}`)
	spec, err := engine.LoadTaskFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(spec.Constraints.ReadGlobs, []string{"inputs/**"}) || !reflect.DeepEqual(spec.Constraints.WriteGlobs, []string{"work/**"}) {
		t.Errorf("got %+v", spec.Constraints)
	}
}

func TestCapabilitiesListsCapabilityRestriction(t *testing.T) {
	cr, ok := capabilitiesMap()["capability_restriction"].(map[string]any)
	if !ok {
		t.Fatal("capabilities lacks capability_restriction")
	}
	wantFlags := []string{"--tools", "--read-glob", "--write-glob", "--max-disallowed-tool-requests"}
	if !reflect.DeepEqual(cr["flags"], wantFlags) {
		t.Errorf("flags = %v", cr["flags"])
	}
	wantKeys := []string{"tools", "read_globs", "write_globs", "max_disallowed_tool_requests"}
	if !reflect.DeepEqual(cr["task_keys"], wantKeys) {
		t.Errorf("task_keys = %v", cr["task_keys"])
	}
	if cr["terminal_status"] != "constraint_failure" {
		t.Errorf("terminal_status = %v", cr["terminal_status"])
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	addCapabilityFlags(fs)
	for _, f := range wantFlags {
		if fs.Lookup(f[2:]) == nil {
			t.Errorf("listed flag %s is not registered", f)
		}
	}
}

func TestOpenWrapperFlag(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	cap := addCapabilityFlags(fs)
	if err := fs.Parse([]string{"--open-wrapper", "make", "--open-wrapper", "npm,make"}); err != nil {
		t.Fatal(err)
	}
	spec := engine.TaskSpec{}
	spec.Constraints.OpenWrappers = []string{"uvx"}
	cap.apply(&spec)
	if want := []string{"uvx", "make", "npm"}; !reflect.DeepEqual(spec.Constraints.OpenWrappers, want) {
		t.Errorf("open wrappers = %v, want %v", spec.Constraints.OpenWrappers, want)
	}
	t.Setenv("LOOM_GLOBAL_OPEN_WRAPPERS", "")
	t.Setenv("LOOM_AGENT_OPEN_WRAPPERS", "")
	pol := policy.DefaultPolicyConfig(t.TempDir())
	applyPolicyExtras(spec, pol)
	if !reflect.DeepEqual(pol.OpenWrappers, []string{"uvx", "make", "npm"}) {
		t.Errorf("policy OpenWrappers = %v", pol.OpenWrappers)
	}
	pol = policy.DefaultPolicyConfig(t.TempDir())
	applyPolicyExtras(engine.TaskSpec{}, pol)
	if len(pol.OpenWrappers) != 0 {
		t.Errorf("default must open nothing, got %v", pol.OpenWrappers)
	}
}

func TestOpenWrapperFlagUsageErrors(t *testing.T) {
	for _, name := range []string{"bash", "sudo", "cargo", "ma*"} {
		rc, _, errS := run(t, "", "-p", "x", "--provider", "mock", "--workspace", t.TempDir(), "--open-wrapper", name)
		if rc != policy.ExitHarnessErr {
			t.Errorf("--open-wrapper %s: exit %d, want 2", name, rc)
		}
		if !strings.Contains(errS, "open-wrapper") || !strings.Contains(errS, "openable names: make, npm, npx, uvx") {
			t.Errorf("--open-wrapper %s: unclear message %q", name, errS)
		}
	}
	// A task.json key is validated the same way.
	p := t.TempDir() + "/task.json"
	writeFile(t, p, `{"instruction":"x","constraints":{"open_wrappers":["sh"]}}`)
	rc, _, errS := run(t, "", "run", "--task-file", p, "--provider", "mock", "--workspace", t.TempDir())
	if rc != policy.ExitHarnessErr || !strings.Contains(errS, "always closed") {
		t.Errorf("task.json open_wrappers sh: exit %d, %q", rc, errS)
	}
}

func TestCapabilitiesListsOpenWrapper(t *testing.T) {
	ow, ok := capabilitiesMap()["open_wrapper"].(map[string]any)
	if !ok {
		t.Fatal("capabilities lacks open_wrapper")
	}
	if ow["flag"] != "--open-wrapper" || ow["task_key"] != "constraints.open_wrappers" {
		t.Errorf("open_wrapper = %v", ow)
	}
	if !reflect.DeepEqual(ow["openable"], []string{"make", "npm", "npx", "uvx"}) {
		t.Errorf("openable = %v", ow["openable"])
	}
	if !reflect.DeepEqual(ow["always_closed"], policy.ClosedWrappers()) {
		t.Errorf("always_closed = %v", ow["always_closed"])
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	addCapabilityFlags(fs)
	if fs.Lookup("open-wrapper") == nil {
		t.Error("open-wrapper flag not registered")
	}
}

func TestAllowFetchFlagUnionAndPolicy(t *testing.T) {
	t.Setenv("LOOM_GLOBAL_FETCH_DOMAINS", "")
	t.Setenv("LOOM_AGENT_FETCH_DOMAINS", "")
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	cap := addCapabilityFlags(fs)
	if err := fs.Parse([]string{"--allow-fetch", "a.example, b.example:8443", "--allow-fetch", "a.example"}); err != nil {
		t.Fatal(err)
	}
	spec := engine.TaskSpec{}
	spec.Constraints.FetchDomains = []string{"c.example"}
	cap.apply(&spec)
	if want := []string{"c.example", "a.example", "b.example:8443"}; !reflect.DeepEqual(spec.Constraints.FetchDomains, want) {
		t.Errorf("fetch_domains = %v, want %v", spec.Constraints.FetchDomains, want)
	}
	pol := policy.DefaultPolicyConfig(t.TempDir())
	applyPolicyExtras(spec, pol)
	if want := []string{"c.example:443", "a.example:443", "b.example:8443"}; !reflect.DeepEqual(pol.FetchDomains, want) {
		t.Errorf("policy fetch domains = %v, want %v", pol.FetchDomains, want)
	}
	// Default: nothing named, nothing reachable.
	pol = policy.DefaultPolicyConfig(t.TempDir())
	applyPolicyExtras(engine.TaskSpec{}, pol)
	if len(pol.FetchDomains) != 0 {
		t.Errorf("default must name no fetch domain, got %v", pol.FetchDomains)
	}
}

func TestAllowFetchFlagUsageErrors(t *testing.T) {
	for _, bad := range []string{"https://example.org", "*.example.org", "example.org/x"} {
		rc, _, errS := run(t, "", "-p", "x", "--provider", "mock", "--workspace", t.TempDir(), "--allow-fetch", bad)
		if rc != policy.ExitHarnessErr || !strings.Contains(errS, "allow-fetch") {
			t.Errorf("--allow-fetch %s: exit %d, %q", bad, rc, errS)
		}
	}
}

func TestCapabilitiesListsFetchURL(t *testing.T) {
	fu, ok := capabilitiesMap()["fetch_url"].(map[string]any)
	if !ok {
		t.Fatal("capabilities lacks fetch_url")
	}
	if fu["flag"] != "--allow-fetch" || fu["task_key"] != "constraints.fetch_domains" || fu["default"] != "off" || fu["scheme"] != "https" {
		t.Errorf("fetch_url = %v", fu)
	}
}
