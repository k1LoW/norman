package server

import (
	"fmt"
	"math/rand"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

// TestSharedRandomInterleaving with norman stop, retry and approve run as their own processes on
// both nodes, concurrent with the servers' passes and syncs. No job runs on two nodes, no merge or
// sync conflicts, and every issue ends done or canceled on both.
func TestSharedRandomInterleavingWithCommands(t *testing.T) {
	for seed := int64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed)) //nolint:gosec // a seeded order of test steps
			a, b := newSharedEnvs(t, nil)
			nodes := []*env{a, b}
			clis := map[*env]*ledger.Ledger{}
			for _, e := range nodes {
				l, err := ledger.Open(e.ctx, e.l.Path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(l.Repo.Close)
				l.Node = e.l.Node
				clis[e] = l
			}
			var ids []string
			for i := range 6 {
				e := nodes[rng.Intn(2)]
				spec := []string{"any", "a", "b", "!a", "!b", ""}[rng.Intn(6)]
				subject := ""
				if rng.Intn(2) == 0 {
					subject = fmt.Sprintf("o/r#%d", i+1)
				}
				state := ""
				if rng.Intn(3) == 0 {
					state = ledger.StateProposed
				}
				wf := []string{"one", "one", "ask"}[rng.Intn(3)]
				x, err := ops.New(e.ctx, e.l, ops.NewOptions{Workflow: wf, Subject: subject, Body: "x", Node: spec, State: state})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, x.ID)
			}
			var mu sync.Mutex
			opLog := map[string]int{}
			var timeline []string
			var wg sync.WaitGroup
			cliOp := func(e *env, kind, id string) {
				defer wg.Done()
				l := clis[e]
				var err error
				switch kind {
				case "stop":
					err = ops.Stop(e.ctx, l, id, "random stop")
				case "retry":
					err = ops.Retry(e.ctx, l, id)
				case "approve":
					err = ops.Approve(e.ctx, l, id)
				}
				msg := "ok"
				begin := time.Now()
				_ = begin
				if err != nil {
					msg = err.Error()
					msg = strings.ReplaceAll(msg, id, "<id>")
					msg = strings.ReplaceAll(msg, ledger.ShortID(id), "<id>")
				}
				mu.Lock()
				opLog[e.l.Node+"."+kind+": "+msg]++
				timeline = append(timeline, fmt.Sprintf("%s %s.%s %s: %s", time.Now().Format("15:04:05.000"), e.l.Node, kind, ledger.ShortID(id), msg))
				mu.Unlock()
			}
			check := func(step int, what string) {
				for _, id := range ids {
					if a.hasJob(id) && b.hasJob(id) {
						t.Fatalf("step %d (%s): %s has jobs/<id> on both nodes", step, what, ledger.ShortID(id))
					}
				}
			}
			for step := range 150 {
				if rng.Intn(2) == 0 {
					e := nodes[rng.Intn(2)]
					id := ids[rng.Intn(len(ids))]
					kind := []string{"stop", "stop", "retry", "approve"}[rng.Intn(4)]
					wg.Add(1)
					go cliOp(e, kind, id)
				}
				e := nodes[rng.Intn(2)]
				var what string
				switch rng.Intn(4) {
				case 0:
					what = e.l.Node + ".sync"
					e.startSync()
					e.settle()
				case 1:
					what = e.l.Node + ".startSync+pass"
					e.startSync()
					e.srv.Pass(e.ctx)
					e.settle()
				case 2:
					what = e.l.Node + ".pass"
					e.srv.Pass(e.ctx)
				default:
					what = e.l.Node + ".pass+settle"
					e.srv.Pass(e.ctx)
					e.settle()
				}
				check(step, what)
			}
			wg.Wait()
			drain := func(n int) {
				for range n {
					for _, e := range nodes {
						e.srv.mu.Lock()
						e.srv.shared.claimErr = time.Time{}
						e.srv.mu.Unlock()
						e.srv.mu.Lock()
						e.srv.shared.last = time.Time{}
						e.srv.shared.synced = ""
						e.srv.mu.Unlock()
						e.srv.syncShared(e.ctx)
						e.settle()
						e.passes(1)
						e.settle()
					}
					check(-1, "drain")
				}
			}
			drain(10)
			// Approve what is still proposed, on a, so that everything can end.
			for _, id := range ids {
				if a.state_(id) == ledger.StateProposed {
					if err := ops.Approve(a.ctx, a.l, id); err != nil {
						t.Logf("final approve: %v", err)
					}
				}
			}
			drain(3)
			// Stop what still runs, where it runs, so that everything can end.
			for _, id := range ids {
				for _, e := range nodes {
					if e.hasJob(id) {
						if err := ops.Stop(e.ctx, e.l, id, "final"); err != nil {
							t.Logf("final stop on %s: %v", e.l.Node, err)
						}
					}
				}
			}
			drain(12)
			keys := make([]string, 0, len(opLog))
			for k := range opLog {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				t.Logf("op %s x%d", k, opLog[k])
			}
			for _, id := range ids {
				sa, sb := a.state_(id), b.state_(id)
				if (sa != ledger.StateDone && sa != ledger.StateCanceled) || sa != sb {
					t.Errorf("%s is %s on a and %s on b", ledger.ShortID(id), sa, sb)
				}
			}
			for _, e := range nodes {
				log := e.recentLog()
				if strings.Contains(log, "merge job branch") {
					t.Errorf("%s: a merge failed", e.l.Node)
				}
				if strings.Contains(log, "conflicts with the mirror") {
					t.Errorf("%s: main conflicted with the mirror", e.l.Node)
				}
				e.srv.mu.Lock()
				if e.srv.shared.err != "" {
					t.Errorf("%s: sync error left: %s", e.l.Node, e.srv.shared.err)
				}
				e.srv.mu.Unlock()
			}
			if out, _ := exec.Command("git", "-C", a.mirrorPath(), "for-each-ref", "refs/norman/claims").CombinedOutput(); len(out) > 0 { //nolint:gosec // a mirror under t.TempDir
				t.Errorf("claims left on the mirror after every issue ended:\n%s", out)
			}
			if t.Failed() {
				for _, id := range ids {
					is, _, _ := a.l.Current(a.ctx, id)
					t.Logf("issue %s node=%q subject=%q", ledger.ShortID(id), is.Node, is.Subject)
				}
				for _, e := range nodes {
					out, _ := e.l.Repo.Git(e.ctx, "for-each-ref", "--format=%(refname) %(objectname:short)", "refs/norman/claims", "refs/norman/mirror/claims", "refs/norman/jobs")
					t.Logf("%s refs:\n%s", e.l.Node, out)
					e.srv.mu.Lock()
					t.Logf("%s shared state: %+v", e.l.Node, e.srv.shared)
					e.srv.mu.Unlock()
				}
				for _, l := range timeline {
					t.Logf("timeline %s", l)
				}
				for _, e := range nodes {
					out, _ := e.l.Repo.Git(e.ctx, "log", "--format=%h %ad %s", "--date=format:%H:%M:%S", "-n", "40", "main")
					t.Logf("%s main:\n%s", e.l.Node, out)
					out, _ = e.l.Repo.Git(e.ctx, "log", "--format=%h %ad %s", "--date=format:%H:%M:%S", "-n", "40", ledger.MirrorMainRef)
					t.Logf("%s mirror main:\n%s", e.l.Node, out)
					out, err := e.l.Repo.Git(e.ctx, "merge-tree", "--name-only", "--write-tree", "main", ledger.MirrorMainRef)
					t.Logf("%s merge-tree main vs mirror: %v\n%s", e.l.Node, err, out)
				}
				t.Logf("a log:\n%s", a.recentLog())
				t.Logf("b log:\n%s", b.recentLog())
			}
		})
	}
}
