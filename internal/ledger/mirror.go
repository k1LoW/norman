package ledger

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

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

// mirrorTimeout bounds one exchange with the mirror, so a stalled transport cannot hold up the
// server's retries, post-receive or norman init forever.
const mirrorTimeout = 5 * time.Minute

// PushMirror pushes main to the mirror. It never forces: a mirror that was pushed to directly is
// reported, not overwritten.
func (l *Ledger) PushMirror(ctx context.Context) error {
	_, err := l.mirrorGit(ctx, "push", "--quiet", mirrorRemote, MainRef+":"+MainRef)
	return err
}

// MirrorHead returns the commit main points to on the mirror, or "" when it has no main.
func (l *Ledger) MirrorHead(ctx context.Context) (string, error) {
	out, err := l.mirrorGit(ctx, "ls-remote", mirrorRemote, MainRef)
	if err != nil {
		return "", err
	}
	sha, _, _ := strings.Cut(out, "\t")
	return sha, nil
}

// mirrorGit runs git against the mirror within mirrorTimeout. gitx.Repo is not used because
// killing git alone leaves its transport (ssh or a remote helper) running and holding the
// output pipes, so the call would still not return. The whole process group is killed instead.
func (l *Ledger) mirrorGit(ctx context.Context, args ...string) (string, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, mirrorTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	// rejected reads git's messages, which a locale would translate.
	cmd.Env = append(append(os.Environ(), "GIT_DIR="+l.Repo.Dir, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"), l.Repo.Env...)
	killGroupOnCancel(cmd)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil && parent.Err() == nil {
			err = fmt.Errorf("no answer within %s: %w", mirrorTimeout, err)
		}
		return "", &gitx.Error{Args: args, Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	return strings.TrimRight(stdout.String(), "\n"), nil
}
