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
		if err := replaceFile(p, []byte(script), 0o755); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// RepairHooks points the ledger's hooks at normanExe only when the norman they name is no longer
// executable, and reports whether it did. Hooks that name a working norman are left to the server
// that wrote them, and hooks it cannot read as norman's, missing ones included, are not touched.
func RepairHooks(ledgerPath, normanExe string) (bool, error) {
	stale := false
	for _, h := range []string{"pre-receive", "post-receive"} {
		b, err := os.ReadFile(filepath.Join(ledgerPath, "hooks", h))
		if err != nil {
			return false, nil
		}
		exe, ok := hookExe(string(b), h)
		if !ok {
			return false, nil
		}
		if fi, err := os.Stat(exe); err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
			stale = true
		}
	}
	if !stale {
		return false, nil
	}
	return SyncHooks(ledgerPath, normanExe)
}

// hookExe reads the norman a hook written by hookScript, or by norman before the PATH fallback,
// calls.
func hookExe(script, name string) (string, bool) {
	for line := range strings.SplitSeq(script, "\n") {
		if rest, ok := strings.CutPrefix(line, "exe="); ok {
			if exe, tail, ok := shellUnquote(rest); ok && tail == "" {
				return exe, true
			}
			return "", false
		}
		if rest, ok := strings.CutPrefix(line, "exec "); ok {
			if exe, tail, ok := shellUnquote(rest); ok && strings.HasPrefix(tail, " hook "+name+" ") {
				return exe, true
			}
		}
	}
	return "", false
}

// shellUnquote reads one word quoted by shellQuote from the start of s and returns it with the
// rest of s.
func shellUnquote(s string) (string, string, bool) {
	var b strings.Builder
	for {
		switch {
		case strings.HasPrefix(s, "'"):
			end := strings.IndexByte(s[1:], '\'')
			if end < 0 {
				return "", "", false
			}
			b.WriteString(s[1 : 1+end])
			s = s[2+end:]
		case strings.HasPrefix(s, `\'`):
			b.WriteByte('\'')
			s = s[2:]
		default:
			return b.String(), s, b.Len() > 0
		}
	}
}

// replaceFile writes data next to path and renames it over path. git runs a hook as it finds it,
// so truncating a live hook in place would let a push that lands mid-write run an empty script,
// which exits 0 and skips norman's check.
func replaceFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
