package ledger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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
	for _, h := range []string{"pre-receive", "post-receive"} {
		script := fmt.Sprintf("#!/bin/sh\nexec %q hook %s --ledger %q\n", normanExe, h, ledgerPath)
		if err := os.WriteFile(filepath.Join(ledgerPath, "hooks", h), []byte(script), 0o755); err != nil { //nolint:gosec // git runs hooks only when they are executable
			return err
		}
	}
	return nil
}
