package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

func clearAnthropicEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"ANTHROPIC_API_KEY", "NEXUS_ANTHROPIC_API_KEY"} {
		t.Setenv(k, "")
	}
	t.Cleanup(policy.ResetTokenFile)
}

func TestNoImplicitTokensEnvExitsWithTokenFileHint(t *testing.T) {
	clearAnthropicEnv(t)
	cfg := t.TempDir()
	t.Setenv("NEXUS_CONFIG_HOME", cfg)
	t.Setenv("HOME", cfg)
	if err := os.WriteFile(filepath.Join(cfg, "tokens.env"), []byte("ANTHROPIC_API_KEY=file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := buildProvider("anthropic", "", false)
	if err == nil || !strings.Contains(err.Error(), "--token-file") {
		t.Fatalf("expected missing-key error naming --token-file, got %v", err)
	}
}

func TestTokenFileFlagSuppliesKeyAndEnvWins(t *testing.T) {
	clearAnthropicEnv(t)
	tf := filepath.Join(t.TempDir(), "keys.env")
	if err := os.WriteFile(tf, []byte("export ANTHROPIC_API_KEY=\"file-key\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := tf
	bf := budgetFlags{tokenFile: &path}
	if err := bf.applyTokenFile(); err != nil {
		t.Fatal(err)
	}
	if got := policy.ResolveAPIKey("ANTHROPIC_API_KEY"); got != "file-key" {
		t.Fatalf("key from --token-file = %q", got)
	}
	if _, err := buildProvider("anthropic", "", false); err != nil {
		t.Fatalf("buildProvider with --token-file key: %v", err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "env-key")
	if got := policy.ResolveAPIKey("ANTHROPIC_API_KEY"); got != "env-key" {
		t.Fatalf("env must win over --token-file, got %q", got)
	}
}

func TestEnvKeyWorksWithoutTokenFile(t *testing.T) {
	clearAnthropicEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "env-key")
	if _, err := buildProvider("anthropic", "", false); err != nil {
		t.Fatalf("env key must be enough: %v", err)
	}
}

func TestTokenFileUnreadableExits2(t *testing.T) {
	clearAnthropicEnv(t)
	missing := filepath.Join(t.TempDir(), "absent.env")
	if code := runPromptMode([]string{"-p", "x", "--provider", "mock", "--token-file", missing, "--workspace", t.TempDir()}); code != policy.ExitHarnessErr {
		t.Fatalf("unreadable --token-file must exit 2, got %d", code)
	}
}

func TestCapabilitiesListsTokenFile(t *testing.T) {
	m := capabilitiesMap()
	tf, ok := m["token_file"].(map[string]any)
	if !ok || tf["flag"] != "--token-file" || tf["default"] != "none" {
		t.Fatalf("token_file = %v", m["token_file"])
	}
}
