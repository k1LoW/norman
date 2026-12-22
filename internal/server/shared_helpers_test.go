package server

import (
	"os"
	"path/filepath"
	"testing"
)

// advGhq puts a ghq that finds repo as o/r first in PATH.
func advGhq(t *testing.T, repo string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte("#!/bin/sh\n[ \"$1\" = list ] && echo "+shellQuote(repo)+"\nexit 0\n"), 0o755); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}
