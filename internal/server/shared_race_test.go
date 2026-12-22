package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/ledger"
	"github.com/k1LoW/norman/internal/ops"
)

func (e *env) mirrorPath() string {
	return e.l.Mirror(e.ctx)
}

func (e *env) recentLog() string {
	e.srv.mu.Lock()
	defer e.srv.mu.Unlock()
	return strings.Join(e.srv.recent, "\n")
}

// startSync starts the loop's sync without waiting for it.
func (e *env) startSync() {
	e.srv.mu.Lock()
	e.srv.shared.last, e.srv.shared.synced = time.Time{}, ""
	e.srv.mu.Unlock()
	e.srv.syncShared(e.ctx)
}

// mirrorClaim returns the message of the claim commit ref points to on the mirror, or "".
func mirrorClaim(t *testing.T, mirror, ref string) string {
	t.Helper()
	sha, err := exec.Command("git", "-C", mirror, "rev-parse", "--verify", "--quiet", ref).Output()
	if err != nil {
		return ""
	}
	out, err := exec.Command("git", "-C", mirror, "log", "-1", "--format=%B", strings.TrimSpace(string(sha))).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

// holdPushesOf installs a pre-receive hook on the mirror that keeps the push creating a job claim
// of the named node waiting while <mirror>/hold exists, as a slow network would. It touches
// <mirror>/held once the push is waiting.
func holdPushesOf(t *testing.T, mirror, node string) (release func()) {
	t.Helper()
	return holdClaimPushes(t, mirror, node, "$new")
}

// holdReleasesOf is holdPushesOf for the push that deletes a job claim of the named node.
func holdReleasesOf(t *testing.T, mirror, node string) (release func()) {
	t.Helper()
	return holdClaimPushes(t, mirror, node, "$old")
}

func holdClaimPushes(t *testing.T, mirror, node, side string) (release func()) {
	t.Helper()
	_ = os.Remove(filepath.Join(mirror, "held"))
	hook := `#!/bin/sh
dir="` + mirror + `"
while read old new ref; do
  case "$ref" in
  refs/norman/claims/jobs/*)
    if [ -f "$dir/hold" ] && git cat-file -p "` + side + `" 2>/dev/null | grep -q '^node: ` + node + `$'; then
      touch "$dir/held"
      while [ -f "$dir/hold" ]; do sleep 0.05; done
    fi
    ;;
  esac
done
exit 0
`
	if err := os.MkdirAll(filepath.Join(mirror, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mirror, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mirror, "hold"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Remove(filepath.Join(mirror, "hold")) }
}

func waitFile(t *testing.T, p string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(p); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", p)
}

// While a's leased push of the job claim is still on its way, b takes the claim and starts the job.
// a starts a job only once its claim is on the mirror.
func TestSharedPassWaitsForTheClaimPush(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()

	mirror := a.mirrorPath()
	release := holdPushesOf(t, mirror, "a")
	defer release()

	// a's pass asks for the claim; the push is now waiting on the mirror.
	a.srv.Pass(a.ctx)
	waitFile(t, filepath.Join(mirror, "held"))

	// b claims x and starts it.
	for range 3 {
		b.passes(1)
		b.settle()
	}
	if !b.hasJob(x.ID) {
		t.Fatal("setup: b must run x")
	}
	t.Logf("claim on the mirror: %s", mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)))

	// Any pass on a while its push is still waiting, such as the one fsnotify or the tick triggers.
	a.srv.Pass(a.ctx)
	startedDuringPush := a.hasJob(x.ID)

	release()
	a.settle()
	a.passes(1)
	a.settle()

	t.Logf("a started x while its claim push was in flight: %v", startedDuringPush)
	t.Logf("after a's push ended: a has jobs/%s: %v, b has jobs/%s: %v", ledger.ShortID(x.ID), a.hasJob(x.ID), ledger.ShortID(x.ID), b.hasJob(x.ID))
	t.Logf("claim on the mirror: %s", mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)))
	localClaim, _ := a.l.Repo.Resolve(a.ctx, ledger.JobClaimRef(x.ID))
	t.Logf("a's local job claim: %q", localClaim)
	t.Logf("a state: %s, b state: %s", a.state_(x.ID), b.state_(x.ID))
	t.Logf("a log:\n%s", a.recentLog())
	if a.hasJob(x.ID) && b.hasJob(x.ID) {
		t.Fatalf("x runs on both nodes at once")
	}
}

// Losing a claim to a push that lands at the same moment is the ordinary way to lose. It must not
// count as a mirror failure, which stops a from claiming anything for mirrorRetry.
func TestSharedLosingAClaimRaceIsNotAMirrorFailure(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	y, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "y", Node: "a"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	if x.ID > y.ID {
		t.Fatal("setup: x must sort first")
	}

	mirror := a.mirrorPath()
	release := holdPushesOf(t, mirror, "a")
	defer release()
	a.srv.Pass(a.ctx)
	waitFile(t, filepath.Join(mirror, "held"))
	// b's push lands first. No pass runs on a meanwhile.
	for range 3 {
		b.passes(1)
		b.settle()
	}
	if !b.hasJob(x.ID) {
		t.Fatal("setup: b must run x")
	}
	release()
	a.settle()

	a.srv.mu.Lock()
	backoff := !a.srv.shared.claimErr.IsZero()
	a.srv.mu.Unlock()
	t.Logf("a log:\n%s", a.recentLog())
	t.Logf("a backs off from claiming for %s: %v", mirrorRetry, backoff)

	// y is for a only, and nothing holds it.
	for range 5 {
		a.sync()
		a.srv.Pass(a.ctx)
		a.settle()
		a.passes(1)
	}
	t.Logf("a has jobs/x: %v, y on a: %s", a.hasJob(x.ID), a.state_(y.ID))
	if backoff || a.state_(y.ID) != ledger.StateDone {
		t.Fatalf("a lost one claim race and claims nothing for the next %s: y is %s", mirrorRetry, a.state_(y.ID))
	}
}

// The issue is retried on a while a's sync is still deleting its old job claim on the mirror. The job
// a then starts holds a claim b can see, so b does not start it too.
func TestSharedRetryDuringAReleaseKeepsTheClaim(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	for range 3 {
		a.passes(1)
		a.settle()
	}
	if !a.hasJob(x.ID) {
		t.Fatal("setup: a must run x")
	}
	if err := ops.Stop(a.ctx, a.l, x.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	a.passes(2)
	if a.hasJob(x.ID) || a.state_(x.ID) != ledger.StateCanceled {
		t.Fatalf("setup: x must be canceled and merged on a: %s", a.state_(x.ID))
	}

	mirror := a.mirrorPath()
	release := holdReleasesOf(t, mirror, "a")
	defer release()

	// The loop's sync pushes main, then releases x's job claim. The delete is now on its way.
	a.startSync()
	waitFile(t, filepath.Join(mirror, "held"))

	// The retry waits for the claim lock the sweep holds, so it runs in its own goroutine, as it
	// would in its own process.
	retried := make(chan error, 1)
	go func() { retried <- ops.Retry(a.ctx, a.l, x.ID) }()
	a.passes(1)
	startedDuringRelease := a.hasJob(x.ID)

	release()
	a.settle()
	if err := <-retried; err != nil {
		t.Fatalf("retry on a: %v", err)
	}
	t.Logf("a started x while the release of its claim was in flight: %v", startedDuringRelease)
	t.Logf("claim on the mirror after the release: %q", mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)))
	localClaim, _ := a.l.Repo.Resolve(a.ctx, ledger.JobClaimRef(x.ID))
	t.Logf("a's local job claim after the release: %q, a has jobs/x: %v", localClaim, a.hasJob(x.ID))

	a.sync()
	b.sync()
	for range 3 {
		b.passes(1)
		b.settle()
		b.sync()
	}
	t.Logf("a has jobs/x: %v (%s), b has jobs/x: %v (%s)", a.hasJob(x.ID), a.state_(x.ID), b.hasJob(x.ID), b.state_(x.ID))
	t.Logf("claim on the mirror: %q", mirrorClaim(t, mirror, ledger.JobClaimRef(x.ID)))
	if a.hasJob(x.ID) && b.hasJob(x.ID) {
		t.Fatal("x runs on both nodes at once")
	}
}

// An issue retried while the ledger was used from one machine holds its subject claim without a
// node. Once the ledger is shared, the node that filed it must still be able to run it.
func TestSharedIssueRetriedBeforeSharingRuns(t *testing.T) {
	var x string
	a, _ := newSharedEnvs(t, func(a *env) {
		x = a.file("one", "o/r#1")
		if err := ops.Stop(a.ctx, a.l, x, "later"); err != nil {
			t.Fatal(err)
		}
		if err := ops.Retry(a.ctx, a.l, x); err != nil {
			t.Fatal(err)
		}
	})
	subject, _ := ledger.SubjectClaimRef("one", "o/r#1")
	if err := a.srv.claimRunningJobs(a.ctx); err != nil {
		t.Fatal(err)
	}
	a.srv.recover(a.ctx)
	// One pass at a time, each after the claim it asked for has settled.
	for range 10 {
		a.sync()
		a.srv.Pass(a.ctx)
		a.settle()
	}
	t.Logf("x is %s on a, a has jobs/x: %v", a.state_(x), a.hasJob(x))
	t.Logf("job claim on the mirror: %q", mirrorClaim(t, a.mirrorPath(), ledger.JobClaimRef(x)))
	t.Logf("subject claim on the mirror: %q", mirrorClaim(t, a.mirrorPath(), subject))
	if is, _, err := a.l.Current(a.ctx, x); err == nil {
		t.Logf("mayStart(x) on a: %v", a.srv.mayStart(a.ctx, is))
	}
	if a.state_(x) != ledger.StateDone {
		t.Fatalf("x never ran on the only node that holds its claims: %s", a.state_(x))
	}
}

// The mirror cannot be reached when the server first starts on a shared ledger, so the claim of
// the job already running here is not taken. It must be taken once the mirror is back.
func TestSharedRunningJobClaimIsRetried(t *testing.T) {
	var x string
	a, b := newSharedEnvs(t, func(a *env) {
		x = a.file("ask", "")
		a.passes(2)
		if !a.hasJob(x) {
			t.Fatal("setup: a must run x before the ledger is shared")
		}
	})
	mirror := a.mirrorPath()
	if err := a.l.SetMirror(a.ctx, filepath.Join(t.TempDir(), "unreachable.git")); err != nil {
		t.Fatal(err)
	}
	_ = a.srv.claimRunningJobs(a.ctx) // server start, mirror down, so it fails
	a.srv.recover(a.ctx)
	if err := a.l.SetMirror(a.ctx, mirror); err != nil {
		t.Fatal(err)
	}
	// The mirror is back; the loop goes on for a while.
	for range 5 {
		a.sync()
		a.passes(1)
		a.settle()
	}
	t.Logf("a log:\n%s", a.recentLog())
	t.Logf("job claim on the mirror after a's loop ran with the mirror back: %q", mirrorClaim(t, mirror, ledger.JobClaimRef(x)))
	b.sync()
	for range 3 {
		b.passes(1)
		b.settle()
		b.sync()
	}
	t.Logf("a has jobs/x: %v (%s), b has jobs/x: %v (%s)", a.hasJob(x), a.state_(x), b.hasJob(x), b.state_(x))
	if a.hasJob(x) && b.hasJob(x) {
		t.Fatal("x runs on both nodes at once")
	}
}

// The ledger becomes shared under a server that is running a job, as norman mirror set does on a
// machine whose config already has node.name. The running job takes its claim, so the other node
// does not start it.
func TestSharedTurnedOnUnderARunningServer(t *testing.T) {
	var x string
	a, b := newSharedEnvs(t, func(a *env) {
		x = a.file("ask", "")
		a.passes(2)
		if !a.hasJob(x) {
			t.Fatal("setup: a must run x before the ledger is shared")
		}
	})
	// No restart, so no claimRunningJobs. The loop goes on.
	for range 5 {
		a.sync()
		a.passes(1)
		a.settle()
	}
	t.Logf("job claim on the mirror after a's loop ran shared: %q", mirrorClaim(t, a.mirrorPath(), ledger.JobClaimRef(x)))
	b.sync()
	for range 3 {
		b.passes(1)
		b.settle()
		b.sync()
	}
	t.Logf("a has jobs/x: %v (%s), b has jobs/x: %v (%s)", a.hasJob(x), a.state_(x), b.hasJob(x), b.state_(x))
	if a.hasJob(x) && b.hasJob(x) {
		t.Fatal("x runs on both nodes at once")
	}
}

// norman status must say that the sync with the mirror fails, as it does for a ledger used from
// one machine.
func TestSharedBoardShowsSyncFailure(t *testing.T) {
	a, _ := newSharedEnvs(t, nil)
	if err := a.l.SetMirror(a.ctx, filepath.Join(t.TempDir(), "unreachable.git")); err != nil {
		t.Fatal(err)
	}
	a.push(map[string]string{"workflows/two/main.ts": oneCommand})
	a.startSync()
	a.settle()
	a.srv.mu.Lock()
	sharedErr := a.srv.shared.err
	a.srv.mu.Unlock()
	d := a.srv.Board(a.ctx)
	t.Logf("shared sync error: %q", firstLine(sharedErr))
	t.Logf("board: mirror=%q mirror_err=%q", d.Mirror, d.MirrorErr)
	if sharedErr == "" {
		t.Fatal("setup: the sync must fail")
	}
	if d.MirrorErr == "" {
		t.Fatal("the board reports a healthy mirror while the sync fails")
	}
}

// A node whose main conflicts with the mirror's starts no new job, so it takes no claim either, and
// an issue any node may run goes to another node.
func TestSharedConflictedNodeTakesNoClaims(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	any1, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "anywhere", Node: "any"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()

	// Both machines edit the same workflow file, and b reaches the mirror first.
	b.push(map[string]string{"workflows/ask/main.ts": askOnce + "// edited on b\n"})
	b.sync()
	a.push(map[string]string{"workflows/ask/main.ts": askOnce + "// edited on a\n"})
	a.startSync()
	a.settle()
	a.srv.mu.Lock()
	syncErr := a.srv.shared.err
	a.srv.mu.Unlock()
	t.Logf("a's sync: %s", syncErr)
	if !strings.Contains(syncErr, "merge them by hand") {
		t.Fatalf("setup: a must be in conflict with the mirror, got %q", syncErr)
	}

	own, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "for a"})
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		a.srv.mu.Lock()
		a.srv.shared.last = time.Time{} // sync now instead of after mirrorRetry
		a.srv.mu.Unlock()
		a.srv.syncShared(a.ctx)
		a.settle()
		a.srv.Pass(a.ctx)
		a.settle()
		a.passes(1)
		a.settle()
	}
	mirror := a.mirrorPath()
	t.Logf("issue for any node: a %s (jobs ref: %v), claim on the mirror: %q", a.state_(any1.ID), a.hasJob(any1.ID), mirrorClaim(t, mirror, ledger.JobClaimRef(any1.ID)))
	t.Logf("issue for a:        a %s (jobs ref: %v), claim on the mirror: %q", a.state_(own.ID), a.hasJob(own.ID), mirrorClaim(t, mirror, ledger.JobClaimRef(own.ID)))

	// b is healthy and idle.
	for range 6 {
		b.sync()
		b.srv.Pass(b.ctx)
		b.settle()
		b.passes(1)
		b.settle()
	}
	t.Logf("issue for any node on b: %s (jobs ref: %v)", b.state_(any1.ID), b.hasJob(any1.ID))
	if a.hasJob(own.ID) || mirrorClaim(t, mirror, ledger.JobClaimRef(own.ID)) != "" {
		t.Errorf("a must take no claim while main conflicts with the mirror")
	}
	if b.state_(any1.ID) != ledger.StateDone && a.state_(any1.ID) != ledger.StateDone {
		t.Errorf("no node runs the issue for any node: a holds its claim and never starts it")
	}
}

// Two nodes each finish their own job without syncing in between; the two mains must merge.
func TestSharedTwoNodesFinishDifferentJobs(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "x", Node: "a"})
	if err != nil {
		t.Fatal(err)
	}
	y, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "y", Node: "b"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	for range 10 {
		a.passes(1)
		a.settle()
		b.passes(1)
		b.settle()
		if a.state_(x.ID) == ledger.StateDone && b.state_(y.ID) == ledger.StateDone {
			break
		}
	}
	if a.state_(x.ID) != ledger.StateDone || b.state_(y.ID) != ledger.StateDone {
		t.Fatalf("setup: x on a is %s, y on b is %s", a.state_(x.ID), b.state_(y.ID))
	}
	a.sync()
	b.sync()
	a.sync()
	b.sync()
	for _, e := range []*env{a, b} {
		if e.state_(x.ID) != ledger.StateDone || e.state_(y.ID) != ledger.StateDone {
			t.Fatalf("node %s: x %s y %s", e.l.Node, e.state_(x.ID), e.state_(y.ID))
		}
		for _, id := range []string{x.ID, y.ID} {
			if sha, _ := e.l.Repo.Resolve(e.ctx, ledger.JobClaimRef(id)); sha != "" {
				t.Fatalf("node %s still holds the job claim of %s", e.l.Node, id)
			}
		}
	}
}

// A job running here can be stopped while main conflicts with the mirror's, since it is canceled on
// its own branch.
func TestSharedStopDuringAMainConflict(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	for range 3 {
		a.passes(1)
		a.settle()
	}
	if !a.hasJob(x.ID) {
		a.dump(x.ID)
		t.Fatal("setup: a must run x")
	}
	b.sync()
	b.push(map[string]string{"workflows/one/main.ts": oneCommand + "// edited on b\n"})
	b.sync()
	a.push(map[string]string{"workflows/one/main.ts": oneCommand + "// edited on a\n"})
	a.startSync()
	a.settle()
	a.srv.mu.Lock()
	syncErr := a.srv.shared.err
	a.srv.mu.Unlock()
	if !strings.Contains(syncErr, "merge them by hand") {
		t.Fatalf("setup: a must be in conflict with the mirror, got %q", syncErr)
	}
	if err := ops.Stop(a.ctx, a.l, x.ID, "runaway"); err != nil {
		t.Fatalf("a must stop its own job during a conflict: %v", err)
	}
	if got := a.state_(x.ID); got != ledger.StateCanceled {
		t.Fatalf("x is %s, want canceled", got)
	}
}

// A stop that fails after taking the job claim, here because main on b and on the mirror have each
// moved, gives the claim back, so a, which the issue is for, still starts it.
func TestSharedFailedStopGivesTheClaimBack(t *testing.T) {
	a, b := newSharedEnvs(t, nil)
	x, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "ask", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	a.sync()
	b.sync()
	if _, err := ops.New(b.ctx, b.l, ops.NewOptions{Workflow: "one", Body: "unsynced on b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.New(a.ctx, a.l, ops.NewOptions{Workflow: "one", Body: "pushed by a"}); err != nil {
		t.Fatal(err)
	}
	a.sync()
	if err := ops.Stop(b.ctx, b.l, x.ID, "from b"); err == nil {
		t.Fatal("setup: the stop must fail on b's diverged main")
	}
	if owner, _, _ := b.l.ClaimOwner(b.ctx, ledger.JobClaimRef(x.ID)); owner != "" {
		t.Fatal("a failed stop must not keep the job claim")
	}
	b.sync()
	for range 3 {
		a.sync()
		a.passes(1)
		a.settle()
	}
	if !a.hasJob(x.ID) {
		a.dump(x.ID)
		t.Fatal("a must start x once b's failed stop gave the claim back")
	}
}
