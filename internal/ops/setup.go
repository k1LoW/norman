package ops

import (
	"context"
	neturl "net/url"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
)

// SetUpResult says what SetUp did.
type SetUpResult struct {
	Work     string // top level of the working repo
	Ledger   string
	Imported bool   // the ledger was made from the repo's existing main, not the templates
	Mirror   string // the old origin, now the URL main is relayed to
	// MirrorErr is the first relay's failure. The ledger is set up anyway and the server retries
	// once it runs.
	MirrorErr error
}

// SetUp turns dir, a git repo with a working tree, into the place to edit a new ledger created
// at ledgerPath. A repo without commits gets the templates; a repo with commits on main gives
// them to the ledger, through the same pre-receive checks as any push. origin is pointed at the
// ledger, and the URL it had before becomes the mirror that main is relayed to, so a push to
// origin is checked first and reaches the old origin only when it is accepted.
func SetUp(ctx context.Context, dir, ledgerPath, normanExe string, now time.Time) (*SetUpResult, error) {
	work, err := TopLevel(ctx, dir)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(ledgerPath)
	if err != nil {
		return nil, err
	}
	if ents, err := os.ReadDir(abs); err == nil && len(ents) > 0 {
		return nil, fmt.Errorf("%s exists and is not empty", abs)
	}
	res := &SetUpResult{Work: work, Ledger: abs}
	origin, err := gitOut(ctx, work, "remote", "get-url", "origin")
	if err != nil {
		origin = ""
	}
	// The relay takes over pushing, so it goes where pushes went, which is the push URL when
	// fetch and push differ (such as fetching over HTTPS and pushing over SSH).
	pushTo := ""
	if origin != "" {
		origin = LocalURL(origin, work)
		if pushTo, err = gitOut(ctx, work, "remote", "get-url", "--push", "origin"); err != nil {
			pushTo = origin
		}
		pushTo = LocalURL(pushTo, work)
	}
	for _, u := range []string{origin, pushTo} {
		if u != "" && isLedger(u) {
			return nil, fmt.Errorf("origin of %s is already the ledger %s", work, u)
		}
	}

	saved, err := gitOut(ctx, work, "config", "--get-regexp", `^remote\.origin\.`)
	if err != nil {
		saved = ""
	}

	head, err := gitOut(ctx, work, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		head = ""
	}
	if head == "" {
		// HEAD can be unborn, as after git switch --orphan, while main has commits. Starting from
		// the templates or origin would reset main and lose them.
		if _, err := gitOut(ctx, work, "rev-parse", "--verify", "--quiet", "refs/heads/main"); err == nil {
			return nil, fmt.Errorf("main of %s has commits but HEAD is on a branch without any; run git switch main", work)
		}
	}
	if head == "" && origin != "" {
		// An origin that already holds a ledger, such as its GitHub copy added with git remote
		// add, is where to start from. Starting from the templates would diverge from it.
		remote, err := gitOut(ctx, work, "ls-remote", "origin", "refs/heads/main")
		if err != nil {
			return nil, fmt.Errorf("cannot read origin (%s) to see whether it holds a ledger: %w", origin, err)
		}
		if remote != "" {
			if _, err := gitOut(ctx, work, "fetch", "--quiet", "origin", "main"); err != nil {
				return nil, err
			}
			if _, err := gitOut(ctx, work, "checkout", "--quiet", "-B", "main", "FETCH_HEAD"); err != nil {
				return nil, err
			}
			head = "main"
		}
	}
	var l *ledger.Ledger
	if head == "" {
		if l, err = ledger.Init(ctx, abs, normanExe, now); err != nil {
			return nil, err
		}
	} else {
		branch, err := gitOut(ctx, work, "symbolic-ref", "--short", "HEAD")
		if err != nil {
			branch = "a detached HEAD"
		}
		if branch != "main" {
			return nil, fmt.Errorf("the ledger's branch is main, but %s is on %q; run git branch -m main", work, branch)
		}
		if _, err := ledger.InitBare(ctx, abs, normanExe); err != nil {
			return nil, err
		}
		if out, err := gitOut(ctx, work, "push", "--quiet", abs, "main:main"); err != nil {
			_ = os.RemoveAll(abs)
			return nil, fmt.Errorf("main of %s was not accepted as a ledger:\n%s", work, out)
		}
		if l, err = ledger.Open(ctx, abs); err != nil {
			_ = os.RemoveAll(abs)
			if errors.Is(err, ledger.ErrNotLedger) {
				// Open's message names the ledger just removed, which would only confuse.
				return nil, fmt.Errorf("main of %s is not a norman ledger, which has issues/ and workflows/; norman init starts from a repo with no commits, or from the main of an existing ledger such as its GitHub copy", work)
			}
			return nil, err
		}
		res.Imported = true
	}

	if err := link(ctx, l, work, abs, origin != "", res.Imported, pushTo); err != nil {
		// Leave the repo as it was, so the old origin is not lost and init can be run again.
		restoreOrigin(ctx, work, saved)
		_ = os.RemoveAll(abs)
		return nil, err
	}
	if pushTo != "" {
		res.Mirror = pushTo
		res.MirrorErr = l.PushMirror(ctx)
	}
	return res, nil
}

// link records the mirror in the new ledger and points the work repo's origin at the ledger.
func link(ctx context.Context, l *ledger.Ledger, work, abs string, hadOrigin, imported bool, pushTo string) error {
	if pushTo != "" {
		if err := l.SetMirror(ctx, pushTo); err != nil {
			return err
		}
	}
	var err error
	if !hadOrigin {
		_, err = gitOut(ctx, work, "remote", "add", "origin", abs)
	} else {
		// Every other URL of origin would keep sending pushes past the ledger, which git
		// continues to do even when the ledger rejects them. set-url changes only the first.
		if _, err = gitOut(ctx, work, "config", "--replace-all", "remote.origin.url", abs); err == nil {
			_, _ = gitOut(ctx, work, "config", "--unset-all", "remote.origin.pushurl")
			// A push refspec could send git push origin to a branch other than main, which the
			// ledger neither checks as workflows nor relays.
			_, _ = gitOut(ctx, work, "config", "--unset-all", "remote.origin.push")
			// A narrowed refspec, such as from git remote add -t, may not fetch main.
			_, err = gitOut(ctx, work, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
		}
	}
	if err != nil {
		return err
	}
	if out, err := gitOut(ctx, work, "fetch", "--quiet", "origin"); err != nil {
		return fmt.Errorf("fetch from the ledger: %s", out)
	}
	if imported {
		_, err = gitOut(ctx, work, "branch", "--quiet", "--set-upstream-to=origin/main", "main")
	} else {
		var out string
		if out, err = gitOut(ctx, work, "checkout", "--quiet", "-B", "main", "--track", "origin/main"); err != nil {
			err = fmt.Errorf("check out the ledger's main: %s", out)
		}
	}
	return err
}

// restoreOrigin puts back origin's settings as git config --get-regexp printed them, or removes
// origin when there were none. It runs even when ctx is canceled.
func restoreOrigin(ctx context.Context, work, saved string) {
	// An interrupt that caused the failure must not also stop the restore.
	ctx = context.WithoutCancel(ctx)
	_, _ = gitOut(ctx, work, "config", "--remove-section", "remote.origin")
	for line := range strings.SplitSeq(saved, "\n") {
		if key, value, ok := strings.Cut(line, " "); ok {
			_, _ = gitOut(ctx, work, "config", "--add", key, value)
		}
	}
}

// isLedger reports whether url is a local ledger, a repo whose pre-receive hook calls norman. A
// copy of a ledger's content, such as its mirror, has the same tree and is not one.
func isLedger(url string) bool {
	if u, err := neturl.Parse(url); err == nil && u.Scheme == "file" {
		url = u.Path
	}
	b, err := os.ReadFile(filepath.Join(url, "hooks", "pre-receive"))
	return err == nil && strings.Contains(string(b), " hook pre-receive ")
}

// DefaultLedgerPath is where `norman init` puts the ledger for the repo at dir, laid out like
// ghq after origin (<base>/<host>/<owner>/<repo>.git) so that repos of the same name under other
// owners do not collide. A repo without a recognizable origin goes under <base>/local/.
func DefaultLedgerPath(ctx context.Context, dir, base string) (string, error) {
	top, err := TopLevel(ctx, dir)
	if err != nil {
		return "", err
	}
	if origin, err := gitOut(ctx, top, "remote", "get-url", "origin"); err == nil {
		if host, owner, repo, ok := splitRemoteURL(origin); ok {
			return filepath.Join(base, host, filepath.FromSlash(owner), repo+".git"), nil
		}
	}
	return filepath.Join(base, "local", filepath.Base(top)+".git"), nil
}

// splitRemoteURL reads host, owner and repo from git@host:owner/repo.git, ssh://git@host/owner/repo
// and https://host/owner/repo.git. A local path has no host and is not split, and neither is a URL
// with an empty, "." or ".." part.
func splitRemoteURL(url string) (host, owner, repo string, ok bool) {
	var rest string
	switch {
	case strings.Contains(url, "://"):
		_, rest, _ = strings.Cut(url, "://")
		host, rest, _ = strings.Cut(rest, "/")
	case strings.Contains(url, ":") && !strings.HasPrefix(url, "/"):
		host, rest, _ = strings.Cut(url, ":")
	default:
		return "", "", "", false
	}
	if _, after, found := strings.Cut(host, "@"); found {
		host = after // drop the user
	}
	host, _, _ = strings.Cut(host, ":") // drop a port
	parts := strings.Split(strings.Trim(strings.TrimSuffix(rest, ".git"), "/"), "/")
	if len(parts) < 2 {
		return "", "", "", false
	}
	// The parts become directories under the data directory, so none may climb out of it.
	for _, p := range append(parts, host) {
		if p == "" || p == "." || p == ".." {
			return "", "", "", false
		}
	}
	// owner keeps every namespace above the repo, such as a GitLab group and its subgroups.
	return host, strings.Join(parts[:len(parts)-1], "/"), parts[len(parts)-1], true
}

// LocalURL makes a relative local path absolute against base, because the ledger uses the URL
// from its own directory and the server from wherever it started. URLs with a scheme, scp-like
// host:path URLs and absolute paths are returned as they are.
func LocalURL(url, base string) string {
	if url == "" || filepath.IsAbs(url) || strings.Contains(url, "://") {
		return url
	}
	if i := strings.Index(url, ":"); i > 0 && !strings.Contains(url[:i], "/") {
		return url
	}
	return filepath.Join(base, url)
}

// TopLevel returns the top directory of the git working tree that contains dir.
func TopLevel(ctx context.Context, dir string) (string, error) {
	top, err := gitOut(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%s is not a git repository with a working tree; run git init first", dir)
	}
	return top, nil
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // fixed git subcommands
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && s != "" {
			return s, fmt.Errorf("git %s: %s", strings.Join(args, " "), s)
		}
		return s, err
	}
	return s, nil
}
