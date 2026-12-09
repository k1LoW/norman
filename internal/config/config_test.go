package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadKeepsDefaultsForAFileOfOnlyComments(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, "norman"), 0o755); err != nil { //nolint:gosec // t.TempDir
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "norman", "config.yaml"), []byte("# nothing set\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Limits.Concurrency != Default().Limits.Concurrency {
		t.Fatalf("defaults dropped: %+v", c)
	}
}
