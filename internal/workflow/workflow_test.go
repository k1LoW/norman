package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/norman/internal/templates"
)

type mapSource map[string]string

func (m mapSource) ReadFile(_ context.Context, p string) ([]byte, bool, error) {
	s, ok := m[p]
	return []byte(s), ok, nil
}

func build(t *testing.T, files map[string]string) *Bundle {
	t.Helper()
	src := mapSource{}
	maps.Copy(src, files)
	b, err := Build(context.Background(), src, "w")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func run(t *testing.T, b *Bundle, recs []Record, probe json.RawMessage) Outcome {
	t.Helper()
	return Replay(context.Background(), Ekuma{}, b, Env{Subject: "o/r#1", Repo: "o/r", Request: "req", Ledger: "/l"}, time.Unix(1000, 0), recs, probe)
}

// complete turns the Next of an outcome into a finished record with result.
func complete(o Outcome, result string) Record {
	return Record{Seq: o.Next.Seq, Kind: o.Next.Kind, ArgsHash: o.Next.ArgsHash, Site: o.Next.Site, Result: json.RawMessage(result), Time: time.Unix(2000, 0)}
}

const twoSteps = `
import { s, type Workflow } from "norman";
import { greet } from "../lib/greet.ts";
export default function (w: Workflow) {
  const r = w.agent({ prompt: greet(w.subject!), outputs: s.object({ n: s.int() }) });
  try {
    w.command(["echo", String(r.outputs.n)]);
  } catch (e) {
    w.command(["echo", "caught"]);
  }
}
`

func TestReplayStepsAndCatch(t *testing.T) {
	b := build(t, map[string]string{
		"workflows/w/main.ts":    twoSteps,
		"workflows/lib/greet.ts": `export function greet(s: string): string { return "review " + s; }`,
	})
	o := run(t, b, nil, nil)
	if o.Next == nil || o.Next.Kind != "agent" || o.Next.Seq != 0 {
		t.Fatalf("first next: %+v", o)
	}
	var args map[string]any
	if err := json.Unmarshal(o.Next.Args, &args); err != nil {
		t.Fatal(err)
	}
	if args["prompt"] != "review o/r#1" {
		t.Fatalf("args: %v", args)
	}
	if !strings.HasPrefix(o.Next.Site, BundleFile+":") {
		t.Fatalf("site: %q", o.Next.Site)
	}
	if orig := b.OriginalSite(o.Next.Site); !strings.HasPrefix(orig, "workflows/w/main.ts:5:") {
		t.Fatalf("original site: %q", orig)
	}
	r0 := complete(o, `{"ok":true,"status":"succeeded","summary":"","dir":"/d","outputs":{"n":7}}`)

	o = run(t, b, []Record{r0}, nil)
	if o.Next == nil || o.Next.Kind != "command" || !strings.Contains(string(o.Next.Args), `"7"`) {
		t.Fatalf("second next: %+v", o.Next)
	}
	// A failed command throws; the workflow's catch runs and makes another call.
	r1 := complete(o, `{"ok":false,"status":"failed","exit_code":1}`)
	o = run(t, b, []Record{r0, r1}, nil)
	if o.Next == nil || !strings.Contains(string(o.Next.Args), "caught") {
		t.Fatalf("catch path: %+v", o)
	}
	r2 := complete(o, `{"ok":true,"status":"succeeded","exit_code":0}`)
	o = run(t, b, []Record{r0, r1, r2}, nil)
	if !o.Done || o.Err != nil {
		t.Fatalf("expected done: %+v", o)
	}
}

func TestStopIsNotCaught(t *testing.T) {
	b := build(t, map[string]string{"workflows/w/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  for (;;) {
    try { w.command(["a"]); } catch (e) { w.command(["swallowed"]); }
  }
}`})
	o := run(t, b, nil, nil)
	if o.Next == nil || strings.Contains(string(o.Next.Args), "swallowed") || o.Calls != 1 {
		t.Fatalf("stop must not reach catch: %+v", o)
	}
}

func TestFailCannotBeCaught(t *testing.T) {
	b := build(t, map[string]string{"workflows/w/main.ts": `
import { fail, type Workflow } from "norman";
export default function (w: Workflow) {
  try { fail("nope"); } catch (e) { w.command(["swallowed"]); }
}`})
	o := run(t, b, nil, nil)
	var fe *FailError
	if !errors.As(o.Err, &fe) || fe.Reason != "nope" || o.Next != nil {
		t.Fatalf("expected fail: %+v", o)
	}
}

func TestMismatch(t *testing.T) {
	b := build(t, map[string]string{"workflows/w/main.ts": twoSteps, "workflows/lib/greet.ts": `export function greet(s: string): string { return "x" + s; }`})
	rec := Record{Seq: 0, Kind: "agent", ArgsHash: "different", Site: "workflow.js:1:1", Result: json.RawMessage(`{}`)}
	o := run(t, b, []Record{rec}, nil)
	if _, ok := errors.AsType[*MismatchError](o.Err); !ok {
		t.Fatalf("expected mismatch: %+v", o)
	}
}

func TestUncaughtException(t *testing.T) {
	b := build(t, map[string]string{"workflows/w/main.ts": `export default function () { throw new Error("boom"); }`})
	o := run(t, b, nil, nil)
	if o.Err == nil || !strings.Contains(o.Err.Error(), "boom") {
		t.Fatalf("expected exception: %+v", o)
	}
}

func TestPollUntilProbe(t *testing.T) {
	b := build(t, map[string]string{"workflows/w/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.poll(["gh"], { every: "1m", timeout: "1h", until: (o: { state: string }) => o.state === "MERGED" });
}`})
	o := run(t, b, nil, nil)
	inflight := Record{Seq: 0, Kind: o.Next.Kind, ArgsHash: o.Next.ArgsHash, Site: o.Next.Site}
	o = run(t, b, []Record{inflight}, json.RawMessage(`{"state":"OPEN"}`))
	if o.Next == nil || !o.Next.InFlight || o.Next.Until == nil || *o.Next.Until {
		t.Fatalf("open: %+v", o.Next)
	}
	o = run(t, b, []Record{inflight}, json.RawMessage(`{"state":"MERGED"}`))
	if o.Next.Until == nil || !*o.Next.Until {
		t.Fatalf("merged: %+v", o.Next)
	}
}

func TestDeterministicClockAndRandom(t *testing.T) {
	b := build(t, map[string]string{"workflows/w/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command(["x", String(Date.now()), String(Math.random())]);
}`})
	o1 := run(t, b, nil, nil)
	o2 := run(t, b, nil, nil)
	if string(o1.Next.Args) != string(o2.Next.Args) || !strings.Contains(string(o1.Next.Args), `"1000000"`) {
		t.Fatalf("not deterministic: %s vs %s", o1.Next.Args, o2.Next.Args)
	}
}

func TestNoOutsideWorld(t *testing.T) {
	b := build(t, map[string]string{"workflows/w/main.ts": `
import type { Workflow } from "norman";
export default function (w: Workflow) {
  w.command([typeof fetch, typeof setTimeout, typeof console, typeof process]);
}`})
	o := run(t, b, nil, nil)
	if string(o.Next.Args) == "" || strings.Count(string(o.Next.Args), "undefined") != 4 {
		t.Fatalf("globals leaked: %s", o.Next.Args)
	}
}

func TestBundleRejectsNpmImport(t *testing.T) {
	_, err := Build(context.Background(), mapSource{"workflows/w/main.ts": `import x from "lodash"; export default function () { x(); }`}, "w")
	if err == nil {
		t.Fatal("npm import must fail")
	}
}

func TestShippedWorkflowsBundle(t *testing.T) {
	src := mapSource{}
	for p, b := range templates.All() {
		src[p] = string(b)
	}
	for _, name := range []string{"adhoc"} {
		if _, err := Build(context.Background(), src, name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
