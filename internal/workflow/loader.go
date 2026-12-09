package workflow

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/k1LoW/norman/internal/gitx"
	"github.com/k1LoW/norman/internal/templates"
)

// CommitSource reads ledger files at one commit.
type CommitSource struct {
	Repo   *gitx.Repo
	Commit string
}

func (s CommitSource) ReadFile(ctx context.Context, p string) ([]byte, bool, error) { //nostyle:recvtype
	return s.Repo.ReadFile(ctx, s.Commit, p)
}

// Loader bundles and checks workflows, caching the result per commit and workflow.
type Loader struct {
	Repo *gitx.Repo
	// Warn receives warnings that do not stop a workflow (an outdated norman.d.ts).
	Warn func(msg string)

	mu    sync.Mutex
	cache map[string]*Bundle
}

func NewLoader(r *gitx.Repo, warn func(string)) *Loader {
	return &Loader{Repo: r, Warn: warn, cache: map[string]*Bundle{}}
}

func (l *Loader) Load(ctx context.Context, rev, name string) (*Bundle, error) {
	key := rev + "\x00" + name
	l.mu.Lock()
	b, ok := l.cache[key]
	l.mu.Unlock()
	if ok {
		return b, nil
	}
	src := CommitSource{Repo: l.Repo, Commit: rev}
	b, err := Build(ctx, src, name)
	if err != nil {
		return nil, err
	}
	if err := TypeCheck(ctx, l.Repo, rev); err != nil {
		return nil, err
	}
	if msg := CheckTypesVersion(ctx, src); msg != "" && l.Warn != nil {
		l.Warn(msg)
	}
	l.mu.Lock()
	l.cache[key] = b
	l.mu.Unlock()
	return b, nil
}

// CheckTypesVersion returns a warning when the ledger's norman.d.ts does not match this norman.
func CheckTypesVersion(ctx context.Context, src Source) string {
	b, ok, err := src.ReadFile(ctx, templates.TypesPath)
	if err != nil {
		return ""
	}
	if !ok {
		return templates.TypesPath + " is missing; run `norman types`"
	}
	if v := templates.TypesVersion(b); v != templates.SDKVersion {
		return fmt.Sprintf("%s is SDK version %q but norman expects %q; run `norman types`", templates.TypesPath, v, templates.SDKVersion)
	}
	return ""
}

// TypeCheck runs `tsc --noEmit` over workflows/ at rev when tsc is on PATH. Without tsc it does
// nothing.
func TypeCheck(ctx context.Context, r *gitx.Repo, rev string) error {
	tsc, err := exec.LookPath("tsc")
	if err != nil {
		return nil
	}
	dir, err := os.MkdirTemp("", "norman-tsc-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	entries, err := r.ListTree(ctx, rev, "workflows", true)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type != "blob" {
			continue
		}
		data, _, err := r.ReadFile(ctx, rev, e.Path)
		if err != nil {
			return err
		}
		p := filepath.Join(dir, filepath.FromSlash(e.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			return err
		}
	}
	cmd := exec.CommandContext(ctx, tsc, "--noEmit", "-p", filepath.Join(dir, "workflows", "tsconfig.json"))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("tsc --noEmit failed:\n%s", strings.ReplaceAll(out.String(), dir+string(filepath.Separator), ""))
	}
	return nil
}
