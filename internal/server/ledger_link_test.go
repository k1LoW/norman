package server

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

func TestRetryReplaysAStepThatPassedTheLedgerPath(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{
		"playbooks/p.md": "v1\n",
		"workflows/tidy/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.agent({ prompt: "follow " + w.ledger + "/playbooks/p.md" });
  w.command(["grep", "-rq", "v2", w.ledger]);
}`,
	})
	e.reply = func(string, string) any {
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("tidy", "")
	e.passes(4)
	if got := e.state_(id); got != ledger.StateFailed {
		e.dump(id)
		t.Fatalf("want failed on the old playbook, got %s", got)
	}
	link := e.srv.Paths.LedgerLink(id)
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("a job that can be retried keeps its link: %v", err)
	}
	before := e.view(id).Issue.WorkflowRev

	e.push(map[string]string{"playbooks/p.md": "v2\n"})
	e.retry(id)

	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
	v := e.view(id)
	if v.Issue.WorkflowRev == before {
		t.Fatalf("the retry must move workflow_rev from %s", before)
	}
	started := 0
	for _, ev := range v.Events {
		if ev.Type == ledger.EvStepStarted {
			started++
		}
	}
	if started != 3 {
		e.dump(id)
		t.Fatalf("only the failed step runs again, want 3 step.started, got %d", started)
	}
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a done job loses its link: %v", err)
	}
	if _, err := os.Stat(e.srv.Paths.RevDir(v.Issue.WorkflowRev)); err != nil {
		t.Fatalf("removing the link must keep the export: %v", err)
	}
}

func TestToolsFollowTheLedgerPathGivenAsTheirOperand(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{
		"playbooks/p.md": "v1\n",
		"workflows/bare/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["sh", "-c", "find " + w.ledger + " -name p.md | grep -q ."]);
  w.command(["grep", "-rq", "v1", w.ledger]);
  w.command(["sh", "-c", "d=$(mktemp -d) && cp -R " + w.ledger + " $d/x && test -f $d/x/playbooks/p.md && rm -rf $d"]);
}`,
	})
	id := e.file("bare", "")
	e.passes(4)
	if got := e.state_(id); got != ledger.StateDone {
		e.dump(id)
		t.Fatalf("want done, got %s", got)
	}
}

func TestJobStartedBeforeLedgerLinksKeepsItsRevisionPath(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{
		"playbooks/p.md": "v1\n",
		"workflows/old/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["test", "-d", w.ledger + "/playbooks"]);
  w.ask("go?", ["yes"]);
}`,
	})
	id := e.file("old", "")
	rev, err := e.l.Repo.Resolve(e.ctx, ledger.MainRef)
	if err != nil {
		t.Fatal(err)
	}
	// issue.started as a server from before the link recorded it.
	if _, err := ops.Emit(e.ctx, e.l, ledger.JobRef(id), ledger.CommitOptions{CreateFrom: rev, MustNotExist: true},
		ledger.EvIssueStarted, id, "", map[string]any{"workflow_rev": rev}, func(tx *ledger.Tx, cur *ledger.Issue) error {
			cur.State = ledger.StateRunning
			cur.WorkflowRev = rev
			return tx.PutIssue(cur)
		}); err != nil {
		t.Fatal(err)
	}
	e.passes(3)
	if got := e.state_(id); got != ledger.StateWaiting {
		e.dump(id)
		t.Fatalf("want waiting, got %s", got)
	}
	v := e.view(id)
	if want := e.srv.Paths.RevDir(rev) + "/playbooks"; !strings.Contains(string(v.Steps[0].Args), want) {
		t.Fatalf("want %s in the args, got %s", want, v.Steps[0].Args)
	}
}

func TestWorkerMayReadEveryExportAndEditNone(t *testing.T) {
	e := newEnv(t)
	e.push(map[string]string{"workflows/one/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) { w.agent({ prompt: "work" }); }`})
	e.reply = func(string, string) any {
		return map[string]any{"status": "succeeded", "summary": "done"}
	}
	id := e.file("one", "")
	e.passes(3)
	v, err := job.Load(e.ctx, e.l, id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(e.srv.Paths.Settings(v.Steps[0].Session))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	// A path that starts with // is absolute in a permission rule.
	root := "/" + filepath.Clean(e.srv.Paths.RevRoot()) + "/**)"
	if !slices.Contains(got.Permissions.Allow, "Read("+root) || !slices.Contains(got.Permissions.Deny, "Edit("+root) {
		t.Fatalf("want Read allowed and Edit denied on %s: %s", root, b)
	}
}
