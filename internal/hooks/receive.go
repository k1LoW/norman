// Package hooks implements the ledger's git hooks and the claude hooks.
package hooks

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/k1LoW/norman/internal/gitx"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/workflow"
)

type RefUpdate struct {
	Old, New, Ref string
}

func ParseRefUpdates(r io.Reader) ([]RefUpdate, error) {
	var ups []RefUpdate
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 {
			continue
		}
		ups = append(ups, RefUpdate{Old: f[0], New: f[1], Ref: f[2]})
	}
	return ups, sc.Err()
}

// PreReceive checks pushed ref updates. The pushed objects are still in quarantine, the git
// commands inherit GIT_OBJECT_DIRECTORY and GIT_ALTERNATE_OBJECT_DIRECTORIES from the hook's
// environment, and no ref is written here. Warnings go to warn and do not reject the push.
func PreReceive(ctx context.Context, repo *gitx.Repo, ups []RefUpdate, warn func(string)) error {
	var errs []error
	for _, u := range ups {
		switch {
		case strings.HasPrefix(u.Ref, ledger.JobsPrefix), strings.HasPrefix(u.Ref, "refs/norman/"):
			errs = append(errs, fmt.Errorf("%s: only norman writes jobs/* and refs/norman/*", u.Ref))
		case u.Ref == ledger.MainRef:
			if err := checkMain(ctx, repo, u, warn); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", u.Ref, err))
			}
		}
	}
	return errors.Join(errs...)
}

func checkMain(ctx context.Context, repo *gitx.Repo, u RefUpdate, warn func(string)) error {
	if u.New == gitx.ZeroSHA {
		return errors.New("deleting main is not allowed")
	}
	old := u.Old
	if old == gitx.ZeroSHA {
		old = ""
	}
	if old != "" && !repo.IsAncestor(ctx, old, u.New) {
		return errors.New("not a fast-forward; pull and push again")
	}
	var errs []error

	// New commits whose body is event-shaped must be valid events.
	revs := u.New
	if old != "" {
		revs = old + ".." + u.New
	}
	commits, err := repo.Log(ctx, revs, "", false)
	if err != nil {
		return err
	}
	for _, c := range commits {
		if _, ok, err := ledger.ParseEventMessage(c.Message); ok && err != nil {
			errs = append(errs, fmt.Errorf("commit %s: %w", c.SHA[:12], err))
		}
	}

	changed, err := repo.DiffNames(ctx, old, u.New)
	if err != nil {
		return err
	}
	workflowsChanged := false
	for _, p := range changed {
		if strings.HasPrefix(p, "workflows/") {
			workflowsChanged = true
		}
		if !strings.HasPrefix(p, "issues/") || !strings.HasSuffix(p, ".md") {
			continue
		}
		id := strings.TrimSuffix(path.Base(p), ".md")
		if sha, _ := repo.Resolve(ctx, ledger.JobRef(id)); sha != "" {
			errs = append(errs, fmt.Errorf("%s: the issue has a running job (jobs/%s); change it with norman commands", p, id))
			continue
		}
		data, ok, err := repo.ReadFile(ctx, u.New, p)
		if err != nil {
			return err
		}
		if !ok {
			continue // deleted
		}
		if _, err := ledger.ParseIssue(data); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
		}
	}

	if workflowsChanged {
		src := workflow.CommitSource{Repo: repo, Commit: u.New}
		entries, err := repo.ListTree(ctx, u.New, "workflows", true)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, e := range entries {
			parts := strings.Split(e.Path, "/")
			if len(parts) == 3 && parts[2] == "main.ts" && !seen[parts[1]] {
				seen[parts[1]] = true
				if _, err := workflow.Build(ctx, src, parts[1]); err != nil {
					errs = append(errs, err)
				}
			}
		}
		if err := workflow.TypeCheck(ctx, repo, u.New); err != nil {
			errs = append(errs, err)
		}
		if msg := workflow.CheckTypesVersion(ctx, src); msg != "" && warn != nil {
			warn(msg)
		}
	}
	return errors.Join(errs...)
}
