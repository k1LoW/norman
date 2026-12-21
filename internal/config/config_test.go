package config

import (
	"os"
	"path/filepath"
	"strings"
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

func TestLoadNodeName(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    string
		wantErr bool
	}{
		{"unset", "", "", false},
		{"a name", "node:\n  name: work-mac\n", "work-mac", false},
		{"any is an affinity", "node:\n  name: any\n", "", true},
		{"a leading bang", "node:\n  name: \"!a\"\n", "", true},
		{"a slash", "node:\n  name: a/b\n", "", true},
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
			if err == nil && c.Node.Name != tt.want {
				t.Fatalf("got %q, want %q", c.Node.Name, tt.want)
			}
		})
	}
}

func TestSetLedgerLeavesNodeOut(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := SetLedger("/x.git"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "norman", "config.yaml")) //nolint:gosec // t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "node") {
		t.Fatalf("an unset node must not be written\n%s", b)
	}
}
