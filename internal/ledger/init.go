package ledger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/gitx"
	"github.com/k1LoW/norman/internal/templates"
)

// Init creates a new ledger at path, a bare repo with hooks and a first commit holding the
// templates. It refuses a path that exists and is not an empty directory.
func Init(ctx context.Context, path, normanExe string, now time.Time) (*Ledger, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if ents, err := os.ReadDir(abs); err == nil && len(ents) > 0 {
		return nil, fmt.Errorf("%s exists and is not empty", abs)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	r, err := InitBare(ctx, abs, normanExe)
	if err != nil {
		return nil, err
	}
	all := templates.All()
	paths := make([]string, 0, len(all))
	for p := range all {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var changes []gitx.Change
	for _, p := range paths {
		changes = append(changes, gitx.Change{Path: p, Data: all[p]})
	}
	tree, err := r.BuildTree(ctx, "", changes)
	if err != nil {
		return nil, err
	}
	sha, err := r.CommitTree(ctx, tree, nil, "init ledger\n", now)
	if err != nil {
		return nil, err
	}
	if err := r.UpdateRef(ctx, MainRef, sha, ""); err != nil {
		return nil, err
	}
	return Open(ctx, abs)
}

// InitBare creates an empty bare repo at abs with the ledger's settings and hooks, and no
// commit. A first push into it goes through the same pre-receive checks as any later push.
func InitBare(ctx context.Context, abs, normanExe string) (*gitx.Repo, error) {
	if ents, err := os.ReadDir(abs); err == nil && len(ents) > 0 {
		return nil, fmt.Errorf("%s exists and is not empty", abs)
	}
	out, err := exec.CommandContext(ctx, "git", "init", "--bare", "--initial-branch=main", abs).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git init: %w: %s", err, out)
	}
	r := gitx.Open(abs)
	if _, err := r.Git(ctx, "config", "receive.denyNonFastForwards", "true"); err != nil {
		return nil, err
	}
	if err := WriteHooks(abs, normanExe); err != nil {
		return nil, err
	}
	return r, nil
}

// WriteHooks places pre-receive and post-receive scripts that call back into norman.
func WriteHooks(ledgerPath, normanExe string) error {
	_, err := SyncHooks(ledgerPath, normanExe)
	return err
}

// SyncHooks makes the ledger's hooks call normanExe, and reports whether it had to rewrite any
// of them. A hook that already matches is left untouched.
func SyncHooks(ledgerPath, normanExe string) (bool, error) {
	changed := false
	for _, h := range []string{"pre-receive", "post-receive"} {
		script := hookScript(ledgerPath, normanExe, h)
		p := filepath.Join(ledgerPath, "hooks", h)
		if b, err := os.ReadFile(p); err == nil && string(b) == script {
			if fi, err := os.Stat(p); err == nil && fi.Mode().Perm()&0o111 != 0 {
				continue
			}
		}
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil { //nolint:gosec // git runs hooks only when they are executable
			return changed, err
		}
		// WriteFile keeps the mode of an existing file.
		if err := os.Chmod(p, 0o755); err != nil { //nolint:gosec // git runs hooks only when they are executable
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// hookScript falls back to norman on PATH when normanExe is gone, because the binary that wrote
// the hook can be removed or moved by a reinstall long before the server next rewrites it.
func hookScript(ledgerPath, normanExe, name string) string {
	return fmt.Sprintf("#!/bin/sh\nexe=%s\n[ -x \"$exe\" ] || exe=norman\nexec \"$exe\" hook %s --ledger %s\n",
		shellQuote(normanExe), name, shellQuote(ledgerPath))
}

// shellQuote quotes s for sh. Go's %q is not enough: sh still expands $(...) and backquotes inside
// double quotes, and the ledger's path can come from origin's URL.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
