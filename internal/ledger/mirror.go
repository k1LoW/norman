package ledger

import (
	"context"
	"strings"

	"github.com/k1LoW/norman/internal/gitx"
)

// mirrorRemote is the remote in the ledger's own git config that main is relayed to. It lives
// in the bare repo's config, not in a commit, because it says where this copy of the ledger is
// backed up and not how jobs run.
const mirrorRemote = "mirror"

// Mirror returns the URL main is relayed to, or "" when none is set.
func (l *Ledger) Mirror(ctx context.Context) string {
	url, err := l.Repo.Git(ctx, "config", "--get", "remote."+mirrorRemote+".url")
	if err != nil {
		return ""
	}
	return url
}

// SetMirror sets the URL main is relayed to. An empty url removes it.
func (l *Ledger) SetMirror(ctx context.Context, url string) error {
	if url == "" {
		if l.Mirror(ctx) == "" {
			return nil
		}
		_, err := l.Repo.Git(ctx, "config", "--remove-section", "remote."+mirrorRemote)
		return err
	}
	_, err := l.Repo.Git(ctx, "config", "remote."+mirrorRemote+".url", url)
	return err
}

// PushMirror pushes main to the mirror. It never forces: a mirror that was pushed to directly is
// reported, not overwritten.
func (l *Ledger) PushMirror(ctx context.Context) error {
	r := &gitx.Repo{Dir: l.Repo.Dir, Env: append(append([]string{}, l.Repo.Env...), "GIT_TERMINAL_PROMPT=0")}
	_, err := r.Git(ctx, "push", "--quiet", mirrorRemote, MainRef+":"+MainRef)
	return err
}

// MirrorHead returns the commit main points to on the mirror, or "" when it has no main.
func (l *Ledger) MirrorHead(ctx context.Context) (string, error) {
	r := &gitx.Repo{Dir: l.Repo.Dir, Env: append(append([]string{}, l.Repo.Env...), "GIT_TERMINAL_PROMPT=0")}
	out, err := r.Git(ctx, "ls-remote", mirrorRemote, MainRef)
	if err != nil {
		return "", err
	}
	sha, _, _ := strings.Cut(out, "\t")
	return sha, nil
}
