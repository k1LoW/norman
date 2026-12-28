package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestParseDuration(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"7d", 7 * 24 * time.Hour, false},
		{"1.5d", 36 * time.Hour, false},
		{" 2d ", 48 * time.Hour, false},
		{"72h", 72 * time.Hour, false},
		{"1h30m", 90 * time.Minute, false},
		{"30md", 0, true},
		{"1h30d", 0, true},
		{"72hd", 0, true},
		{"3dd", 0, true},
		{"1 d", 0, true},
		{"d", 0, true},
		{"Infd", 0, true},
		{"NaNd", 0, true},
		{"1e400d", 0, true},
		// The largest day count below the bound, and the bound itself, which is 2^63 ns.
		{"106751.9911673006d", 9223372036854771712, false},
		{"106751.99116730064d", 0, true},
		{"-106751.99116730064d", 0, true},
		{"72hours", 0, true},
		{"", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseDuration(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseDuration(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Fatalf("ParseDuration(%q) = %v, want %v", tt.in, got, tt.want)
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

func TestLoadPark(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want time.Duration
	}{
		{"default", "", time.Hour},
		{"other timeouts keep the default", "timeouts:\n  agent: 5m\n", time.Hour},
		{"a duration", "timeouts:\n  park: 1d\n", 24 * time.Hour},
		{"a bare zero", "timeouts:\n  park: 0\n", 0},
		{"zero with a unit", "timeouts:\n  park: 0s\n", 0},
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
			if err != nil {
				t.Fatal(err)
			}
			if got := time.Duration(c.Timeouts.Park); got != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}
