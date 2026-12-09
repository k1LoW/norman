package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadPermissionMode(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    string
		wantErr bool
	}{
		{"default", "", "auto", false},
		{"only comments", "# nothing set\n", "auto", false},
		{"dontAsk", "claude:\n  permission_mode: dontAsk\n", "dontAsk", false},
		{"a mode that prompts", "claude:\n  permission_mode: default\n", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", dir)
			if err := os.MkdirAll(filepath.Join(dir, "norman"), 0o755); err != nil { //nolint:gosec // t.TempDir
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "norman", "config.yaml"), []byte(tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load()
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && c.Claude.PermissionMode != tt.want {
				t.Fatalf("got %q, want %q", c.Claude.PermissionMode, tt.want)
			}
		})
	}
}
