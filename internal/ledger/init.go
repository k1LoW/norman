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

// WriteHooks places pre-receive and post-receive scripts that call back into norman, replacing
// whatever hooks are there.
func WriteHooks(ledgerPath, normanExe string) error {
	for _, h := range []string{"pre-receive", "post-receive"} {
		if _, err := syncHook(ledgerPath, ledgerPath, normanExe, h); err != nil {
			return err
		}
	}
	return nil
}

// SyncHooks makes the ledger's hooks that norman wrote call normanExe, and reports whether it had
// to rewrite any of them. A hook that already matches is left untouched, and so is a hook norman
// did not write, a missing one included, since replacing it would drop whatever it checks.
func SyncHooks(ledgerPath, normanExe string) (bool, error) {
	return rewriteHooks(ledgerPath, normanExe, func(string) bool { return true })
}

// RepairHooks points each of the ledger's hooks whose norman is no longer executable at
// normanExe, and reports whether it rewrote any. Each hook is judged on its own, so a hook that
// names a working norman is left to the server that wrote it even when the other one is stale,
// and a hook it cannot read as norman's, a missing one included, is not touched.
func RepairHooks(ledgerPath, normanExe string) (bool, error) {
	return rewriteHooks(ledgerPath, normanExe, func(exe string) bool {
		fi, err := os.Stat(exe) //nolint:gosec // only checks whether the norman a hook of the ledger names still exists
		return err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0
	})
}

// rewriteHooks points each hook of norman's for this ledger whose norman matches at normanExe.
// The ledger path the hook already names is kept, since the same ledger can be opened through
// another path, such as one under a symlink, and the hook would otherwise flip between them.
func rewriteHooks(ledgerPath, normanExe string, match func(exe string) bool) (bool, error) {
	changed := false
	for _, h := range []string{"pre-receive", "post-receive"} {
		b, err := os.ReadFile(filepath.Join(ledgerPath, "hooks", h))
		if err != nil {
			continue
		}
		exe, named, ok := hookExe(string(b), ledgerPath, h)
		if !ok || !match(exe) {
			continue
		}
		c, err := syncHook(ledgerPath, named, normanExe, h)
		changed = changed || c
		if err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// syncHook writes the hook name into the ledger at dir, naming the ledger as named.
func syncHook(dir, named, normanExe, name string) (bool, error) {
	script := hookScript(named, normanExe, name)
	p := filepath.Join(dir, "hooks", name)
	if b, err := os.ReadFile(p); err == nil && string(b) == script {
		if fi, err := os.Stat(p); err == nil && fi.Mode().Perm()&0o111 != 0 {
			return false, nil
		}
	}
	if err := replaceFile(p, []byte(script), 0o755); err != nil {
		return false, err
	}
	return true, nil
}

// hookExe reads the norman that a hook calls and the ledger path it names, accepting only a hook
// that is exactly what hookScript, or legacyHookScript before the PATH fallback, writes for a path
// that is this ledger. A custom hook that merely has an exe= or exec line of the same shape must
// never be taken for norman's and replaced.
func hookExe(script, ledgerPath, name string) (string, string, bool) {
	lines := strings.Split(strings.TrimSuffix(script, "\n"), "\n")
	if len(lines) < 2 {
		return "", "", false
	}
	last := lines[len(lines)-1]
	var exe, prefix string
	var write func(ledgerPath, normanExe, name string) string
	switch second := lines[1]; {
	case strings.HasPrefix(second, "exe="):
		exe, _, _ = shellUnquote(strings.TrimPrefix(second, "exe="))
		prefix = `exec "$exe" hook ` + name + " --ledger "
		write = hookScript
	case strings.HasPrefix(second, "exec "):
		exe, _, _ = shellUnquote(strings.TrimPrefix(second, "exec "))
		prefix = "exec " + shellQuote(exe) + " hook " + name + " --ledger "
		write = legacyHookScript
	}
	if exe == "" {
		return "", "", false
	}
	rest, ok := strings.CutPrefix(last, prefix)
	if !ok {
		return "", "", false
	}
	named, tail, ok := shellUnquote(rest)
	if !ok || tail != "" || script != write(named, exe, name) {
		return "", "", false
	}
	if named != ledgerPath {
		a, err := os.Stat(named) //nolint:gosec // compares the ledger a hook names with the one it sits in
		if err != nil {
			return "", "", false
		}
		b, err := os.Stat(ledgerPath)
		if err != nil || !os.SameFile(a, b) {
			return "", "", false
		}
	}
	return exe, named, true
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

// legacyHookScript is the hook norman wrote before hookScript gained the PATH fallback, kept so
// that ledgers set up then can still be recognized and repaired.
func legacyHookScript(ledgerPath, normanExe, name string) string {
	return fmt.Sprintf("#!/bin/sh\nexec %s hook %s --ledger %s\n", shellQuote(normanExe), name, shellQuote(ledgerPath))
}

// shellQuote quotes s for sh. Go's %q is not enough: sh still expands $(...) and backquotes inside
// double quotes, and the ledger's path can come from origin's URL.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
