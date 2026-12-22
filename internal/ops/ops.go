// Package ops holds the ledger operations shared by the commands and the server, so that every
// event goes through the same validation and commit path.
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/templates"
)

// Emit is the single path for writing an event, it validates the event, applies mutate to the
// job's issue (if any) and commits both in one commit on ref.
func Emit(ctx context.Context, l *ledger.Ledger, ref string, opts ledger.CommitOptions, typ, job, subject string, data any, mutate func(tx *ledger.Tx, is *ledger.Issue) error) (string, error) {
	return l.Commit(ctx, ref, opts, func(tx *ledger.Tx) error {
		ev, err := ledger.NewEvent(typ, job, subject, data)
		if err != nil {
			return err
		}
		if mutate != nil {
			is, err := tx.Issue(job)
			if err != nil {
				return err
			}
			if err := mutate(tx, is); err != nil {
				return err
			}
		}
		tx.SetEvent(ev)
		return nil
	})
}

// EmitRaw commits an event given as JSON data on the job's current head, without touching the
// issue file. It backs `norman emit`.
func EmitRaw(ctx context.Context, l *ledger.Ledger, typ, job string, data json.RawMessage) (string, error) {
	ref, _, err := l.Head(ctx, job)
	if err != nil {
		return "", err
	}
	is, err := l.IssueAt(ctx, mustResolve(ctx, l, ref), job)
	if err != nil {
		return "", err
	}
	var d any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &d); err != nil {
			return "", fmt.Errorf("--data: %w", err)
		}
	}
	return Emit(ctx, l, ref, ledger.CommitOptions{}, typ, job, is.Subject, d, nil)
}

func mustResolve(ctx context.Context, l *ledger.Ledger, ref string) string {
	sha, _ := l.Repo.Resolve(ctx, ref)
	return sha
}

type NewOptions struct {
	Workflow  string
	Subject   string
	Params    map[string]any
	Body      string
	CreatedBy string
	Parent    string
	State     string // queued (default) or proposed
	MaxDepth  int
	// Node is which nodes may run the issue on a shared ledger, as "<name>", "!<name>", "any", or
	// "!" for every node but this one. Empty means this node.
	Node string
}

// New files an issue on main together with its issue.created event.
func New(ctx context.Context, l *ledger.Ledger, o NewOptions) (*ledger.Issue, error) {
	subject, err := ledger.NormalizeSubject(o.Subject)
	if err != nil {
		return nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	state := o.State
	if state == "" {
		state = ledger.StateQueued
	}
	createdBy := o.CreatedBy
	if createdBy == "" {
		createdBy = "human"
	}
	node, err := nodeSpec(ctx, l, o.Node)
	if err != nil {
		return nil, err
	}
	is := &ledger.Issue{
		ID: id.String(), Workflow: o.Workflow, Subject: subject, Params: o.Params,
		State: state, Parent: o.Parent, CreatedBy: createdBy, Node: node, Body: strings.TrimRight(o.Body, "\n") + "\n",
	}
	// A subject given already normalized leaves subject_raw out, so a server still running an
	// older norman, whose schema has no subject_raw, can read the issue.
	if raw := strings.TrimSpace(o.Subject); subject != "" && raw != subject {
		is.SubjectRaw = raw
	}
	if o.Parent != "" && o.MaxDepth > 0 {
		depth, err := parentDepth(ctx, l, o.Parent)
		if err != nil {
			return nil, err
		}
		if depth+1 > o.MaxDepth {
			return nil, fmt.Errorf("parent chain would be %d deep, over the limit %d", depth+1, o.MaxDepth)
		}
	}
	_, err = l.Commit(ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		if ok, err := workflowExists(tx, o.Workflow); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("workflow %q does not exist (workflows/%s/main.ts)", o.Workflow, o.Workflow)
		}
		if subject != "" {
			issues, err := l.ListIssues(ctx)
			if err != nil {
				return err
			}
			for _, other := range issues {
				if ledger.Active(other.State) && other.Workflow == o.Workflow && other.Subject == subject {
					return fmt.Errorf("an unfinished %s issue for %s already exists: %s", o.Workflow, subject, other.ID)
				}
			}
		}
		if err := tx.PutIssue(is); err != nil {
			return err
		}
		ev, err := ledger.NewEvent(ledger.EvIssueCreated, is.ID, subject, map[string]any{
			"request": ledger.Request(is.Body), "workflow": o.Workflow, "subject": subject, "created_by": createdBy,
		})
		if err != nil {
			return err
		}
		tx.SetEvent(ev)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return is, nil
}

// nodeSpec resolves the node affinity given to norman new. On a ledger that is not shared it
// stays empty, so that the issue file reads the same as before nodes existed.
func nodeSpec(ctx context.Context, l *ledger.Ledger, spec string) (string, error) {
	if !l.Shared(ctx) {
		if spec != "" {
			return "", errors.New("a node can be chosen only when the ledger is shared (node.name in the config and a mirror)")
		}
		return "", nil
	}
	switch spec {
	case "":
		return l.Node, nil
	case "!":
		return "!" + l.Node, nil
	}
	if !ledger.ValidNodeSpec(spec) {
		return "", fmt.Errorf("node %q must be a node name, !<name>, ! or any", spec)
	}
	return spec, nil
}

func workflowExists(tx *ledger.Tx, name string) (bool, error) {
	_, ok, err := tx.ReadFile("workflows/" + name + "/main.ts")
	return ok, err
}

func parentDepth(ctx context.Context, l *ledger.Ledger, id string) (int, error) {
	depth := 0
	seen := map[string]bool{}
	for id != "" {
		if seen[id] {
			return 0, errors.New("parent chain has a cycle")
		}
		seen[id] = true
		depth++
		is, _, err := l.Current(ctx, id)
		if err != nil {
			return 0, err
		}
		id = is.Parent
	}
	return depth, nil
}

// Approve moves a proposed issue to queued.
func Approve(ctx context.Context, l *ledger.Ledger, id string) error {
	unlock, err := l.LockIssues(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return underClaim(ctx, l, id, func() error { return approve(ctx, l, id) })
}

func approve(ctx context.Context, l *ledger.Ledger, id string) error {
	_, err := Emit(ctx, l, ledger.MainRef, ledger.CommitOptions{}, ledger.EvIssueApproved, id, "", nil, func(tx *ledger.Tx, is *ledger.Issue) error {
		if is.State != ledger.StateProposed {
			return fmt.Errorf("issue %s is %s, not proposed", id, is.State)
		}
		is.State = ledger.StateQueued
		return tx.PutIssue(is)
	})
	return err
}

// Types writes the current norman.d.ts and tsconfig.json into main.
func Types(ctx context.Context, l *ledger.Ledger) (bool, error) {
	changed := false
	_, err := l.Commit(ctx, ledger.MainRef, ledger.CommitOptions{}, func(tx *ledger.Tx) error {
		changed = false
		for _, p := range []string{templates.TypesPath, templates.TSConfigPath} {
			cur, ok, err := tx.ReadFile(p)
			if err != nil {
				return err
			}
			want := templates.File(p)
			if ok && string(cur) == string(want) {
				continue
			}
			tx.Put(p, want)
			changed = true
		}
		if !changed {
			return ledger.ErrAbort
		}
		tx.SetMessage("update workflow SDK types to version " + templates.SDKVersion + "\n")
		return nil
	})
	if errors.Is(err, ledger.ErrAbort) {
		return false, nil
	}
	return changed, err
}
