package policy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadTokenFileParsesAndEnvWins(t *testing.T) {
	t.Cleanup(ResetTokenFile)
	t.Setenv("LOOM_TF_A", "")
	t.Setenv("LOOM_TF_B", "env-b")
	p := filepath.Join(t.TempDir(), "keys.env")
	body := "# c\nLOOM_TF_A=\"file-a\"\nexport LOOM_TF_B='file-b'\nbroken line\nEMPTY=\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveAPIKey("LOOM_TF_A"); got != "" {
		t.Fatalf("nothing is read before LoadTokenFile, got %q", got)
	}
	if err := LoadTokenFile(p); err != nil {
		t.Fatal(err)
	}
	if got := ResolveAPIKey("LOOM_TF_A"); got != "file-a" {
		t.Fatalf("file key = %q", got)
	}
	if got := ResolveAPIKey("LOOM_TF_B"); got != "env-b" {
		t.Fatalf("env must win, got %q", got)
	}
	if got := ResolveAPIKey("EMPTY"); got != "" {
		t.Fatalf("empty value must not resolve, got %q", got)
	}
}

func TestLoadTokenFileMissingIsError(t *testing.T) {
	t.Cleanup(ResetTokenFile)
	if err := LoadTokenFile(filepath.Join(t.TempDir(), "nope.env")); err == nil {
		t.Fatal("expected error for unreadable token file")
	}
}
