package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
)

type downProvider struct{}

func (downProvider) Chat(context.Context, compact.PrefixHeader, []compact.Message, int) (providers.Response, error) {
	return providers.Response{}, &providers.StatusError{Status: 503, Msg: "HTTP 503 from stub"}
}

// mock is "down" (503), mock2 answers: the run exits 0 on the fallback with one provider_switch.
func TestFallbackModelFlagSwitchesRun(t *testing.T) {
	testProviderHook = func(name string) providers.Provider {
		if name == "mock" {
			return downProvider{}
		}
		return nil
	}
	t.Cleanup(func() { testProviderHook = nil })
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	rc, out, errS := run(t, "", "-p", "hi", "--provider", "mock", "--fallback-model", "mock2:m2", "--workspace", t.TempDir(), "--trace", tr)
	if rc != policy.ExitOK || !strings.Contains(out, "mock2 task complete") {
		t.Fatalf("rc=%d out=%s err=%s", rc, out, errS)
	}
	raw, _ := os.ReadFile(tr)
	if n := strings.Count(string(raw), `"t":"provider_switch"`); n != 1 || !strings.Contains(string(raw), `"reason":"server_error"`) {
		t.Fatalf("trace:\n%s", raw)
	}
}

// Under --phi a cloud fallback is refused at startup (exit 2) before any model call; a local one passes.
func TestFallbackModelPHIRefusesCloudAtStartup(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("NEXUS_SENSITIVITY", "")
	for _, fb := range []string{"openai:gpt-4o-mini", "anthropic:claude-sonnet-5-5", "gemini:gemini-3.8-flash"} {
		rc, _, errS := run(t, "", "-p", "hi", "--provider", "mock", "--phi", "--fallback-model", fb, "--workspace", t.TempDir())
		if rc != policy.ExitHarnessErr || !strings.Contains(errS, "PHI mode prohibits fallback provider") {
			t.Errorf("%s: rc=%d err=%s", fb, rc, errS)
		}
	}
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:9")
	t.Setenv("OPENAI_API_KEY", "k")
	if rc, _, errS := run(t, "", "-p", "hi", "--provider", "mock", "--phi", "--fallback-model", "openai:local", "--workspace", t.TempDir()); rc != policy.ExitOK {
		t.Errorf("local openai-compatible fallback under phi: rc=%d err=%s", rc, errS)
	}
}

func TestFallbackModelInvalidEntryExits2(t *testing.T) {
	for _, bad := range []string{"mock2", "auto:m", ":m", "mock2:", "nosuchprovider:m"} {
		rc, _, errS := run(t, "", "-p", "hi", "--provider", "mock", "--fallback-model", bad, "--workspace", t.TempDir())
		if rc != policy.ExitHarnessErr {
			t.Errorf("%q: rc=%d err=%s", bad, rc, errS)
		}
	}
}

func TestParseFallbackModelKeepsModelColons(t *testing.T) {
	p, m, err := parseFallbackModel(" Ollama:qwen3:4b ")
	if err != nil || p != "ollama" || m != "qwen3:4b" {
		t.Fatalf("p=%q m=%q err=%v", p, m, err)
	}
}

func TestTaskFileFallbackModels(t *testing.T) {
	testProviderHook = func(name string) providers.Provider {
		if name == "mock" {
			return downProvider{}
		}
		return nil
	}
	t.Cleanup(func() { testProviderHook = nil })
	dir := t.TempDir()
	task := filepath.Join(dir, "task.json")
	writeFile(t, task, `{"instruction":"x","constraints":{"max_turns":2,"fallback_models":["mock2:m2"]}}`)
	rc, out, errS := run(t, "", "run", "--task-file", task, "--provider", "mock", "--workspace", dir)
	if rc != policy.ExitOK || !strings.Contains(out, "mock2 task complete") {
		t.Fatalf("rc=%d out=%s err=%s", rc, out, errS)
	}
}

func TestCapabilitiesListFallbackModel(t *testing.T) {
	fm, ok := capabilitiesMap()["fallback_model"].(map[string]any)
	if !ok || fm["flag"] != "--fallback-model" || fm["trace_event"] != "provider_switch" {
		t.Fatalf("capabilities fallback_model = %v", fm)
	}
}

// --phi with --allow-fetch exits 2 at startup with a clear message (fetch_url always refuses under PHI).
func TestPHIWithAllowFetchExits2(t *testing.T) {
	rc, _, errS := run(t, "", "-p", "hi", "--provider", "mock", "--phi", "--allow-fetch", "example.com", "--workspace", t.TempDir())
	if rc != policy.ExitHarnessErr || !strings.Contains(errS, "--phi") || !strings.Contains(errS, "--allow-fetch") {
		t.Fatalf("rc=%d err=%s", rc, errS)
	}
	if rc, _, errS := run(t, "", "-p", "hi", "--provider", "mock", "--allow-fetch", "example.com", "--workspace", t.TempDir()); rc != policy.ExitOK {
		t.Fatalf("--allow-fetch without --phi: rc=%d err=%s", rc, errS)
	}
}
