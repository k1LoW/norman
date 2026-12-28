# norman

[![build](https://github.com/k1LoW/norman/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/k1LoW/norman/actions/workflows/ci.yml)

> A discreet butler for your repos. Work gets done, and nothing says norman did it.

norman is your personal, local butler for software errands. It keeps the ledger, sends Claude Code to do the work, and asks you whenever the decision is yours. You file issues in the ledger (a dedicated bare git repo), and norman works through each one by following a workflow written in TypeScript. It runs Claude Code in interactive mode inside your own [Herdr](https://herdr.dev) session, so every worker is a pane you can watch and step into.

## How it works

- **The ledger is the only state.** Issues, events and step results are commits in a bare git repo. The server keeps nothing it cannot rebuild from the ledger, so it can be stopped and restarted at any time and picks up where it left off.
- **Workflows are plain TypeScript.** A workflow is a function that calls `w.agent()`, `w.command()`, `w.poll()` and `w.ask()` with ordinary `if` and `for`. Each job runs to the end on the ledger revision it started with.
- **Workers are interactive `claude` sessions in Herdr.** norman opens a tab per job in a `norman` workspace of your Herdr session and drives it through the Herdr socket API. It never touches your own panes, never answers permission or trust prompts for you, and reads results from files, not from the screen.
- **Humans decide.** When a worker needs a decision, the job waits and you get a notification. Answer with `norman answer` and the job continues from there.
- **No trace in your repos.** Branch names, worktree paths, files, commit messages and PR bodies never mention norman, and norman itself never writes to GitHub. Only the commands a workflow runs do.

## Requirements

- Go 1.27 or later (to build)
- git 2.38 or later
- [Herdr](https://herdr.dev) 0.9.5 (socket protocol 22), with a running session
- [Claude Code](https://docs.anthropic.com/en/docs/claude-code) (checked with 2.1.334)
- [ghq](https://github.com/x-motemen/ghq), to find target repos from `owner/repo`
- `tsc` from TypeScript 7 (optional), used for type checking when it is on `PATH`

## Install

Download a binary from the [releases page](https://github.com/k1LoW/norman/releases) (macOS and Linux), or build it with Go.

```console
$ go install github.com/k1LoW/norman@latest
```

## Getting started

Make a git repo to keep your workflows in, and set it up with `norman init`.

```console
$ mkdir norman-pantry && cd norman-pantry
$ git init
$ git remote add origin git@github.com:you/norman-pantry.git   # optional
$ norman init
```

`norman init` creates the ledger, norman's own git repo, at `~/.local/share/norman/github.com/you/norman-pantry.git` (after `origin`, or under `local/` without one), and points `origin` at it. From then on you edit workflows here and `git push origin` as usual. norman checks every push, and when it accepts one, relays `main` to the URL `origin` had before, here the GitHub repo. norman's own records (issues and step results) are relayed there too. A push that fails the checks is rejected and reaches neither the ledger nor GitHub. Do not push to the GitHub repo directly.

```mermaid
flowchart LR
  W["working repo<br/>norman-pantry/<br/>(you edit workflows here)"]
  L[("ledger (bare repo)<br/>~/.local/share/norman/.../norman-pantry.git")]
  G[("GitHub repo<br/>you/norman-pantry")]
  S["norman server"]
  W -- "git push origin<br/>(checked by norman)" --> L
  L -- "relays main and norman's records" --> G
  S -- "reads workflows,<br/>commits issues, events and step results" --> L
  G -. "git clone + norman init<br/>on another machine" .-> W
```

On another machine, clone the GitHub repo and run `norman init` in it. The ledger starts from what is on GitHub. To add or change the GitHub copy later, use `norman mirror set <url>`, and check it with `norman mirror`.

### Running on several machines

Run norman on more than one machine at once by giving each one a name. Set `node.name` in `~/.config/norman/config.yaml` on every machine that shares the ledger, and give the ledger a mirror (the GitHub repo above). A ledger without both is used from one machine, as before. Give each machine its own name, and set it on every machine before running more than one at a time, since a machine without a name does not take part in the claims below.

```yaml
node:
  name: work-mac
```

Each machine keeps its own ledger and meets the others on the mirror. The server merges `main` with the mirror's every 15 seconds or so. Before it starts a job, it claims the job on the mirror, so that no two machines run the same job. A job runs to its end on the machine that claimed it, since its panes and worktrees live there.

An issue runs on the machine it was filed on, unless `norman new --node` says otherwise.

| `--node` | Who runs it |
|---|---|
| (none) | this machine |
| `<name>` | the machine named `<name>` |
| `any` | any machine with a free slot |
| `!<name>` | any machine but `<name>` |
| `!` | any machine but this one |

An issue no machine can take, such as one for `!` when no other machine is running, stays queued. Answer, tell or stop a job on the machine that runs it. The other machines refuse and name that machine. A retried job runs again on the machine that ran it, where its panes, worktrees and job directory are, and `norman clean` works only there. Stop of a queued issue, retry, approve and clean take the issue's claim on the mirror first, so they need the mirror to answer. They also refuse while `main` here and the mirror's each have changes the other lacks, which the next sync usually settles, so run them again then. When `main` here and on the mirror change the same file, `main` is not pushed until you merge them. Until then the other machines do not see what changed here, and this machine starts no new job, though the ones it runs go on. Pull both into your working repo, resolve, and `git push origin`.

`norman init` also records the ledger path in `~/.config/norman/config.yaml`, but only when no ledger is set there yet. If the config already points to another ledger, it is left unchanged and the other commands keep using that one. To use the new ledger, pass `--ledger`, set `NORMAN_LEDGER`, or edit `ledger:` yourself. If your Herdr session is not named `default`, set it there too.

```yaml
# ~/.config/norman/config.yaml
ledger: /Users/you/.local/share/norman/github.com/you/norman-pantry.git   # written by norman init
herdr:
  session: work
```

Trust norman's state directory in Claude Code once, so workers do not stop at the workspace trust prompt. Start `claude` in `~/.local/state/norman/<hash>/` (created by the first run) and choose "Yes, I trust this folder". Do the same once for each target repo. If a worker still stops at a trust prompt, norman turns it into a question that tells you what to choose.

File an issue. Any write command starts the server if it is not running. The ledger comes with one workflow, `adhoc`, which hands the issue body to a worker as its prompt.

```console
$ norman new adhoc -m "List the TODO comments in ~/src/github.com/you/repo and summarize them"
```

Watch the job in the `norman` workspace of your Herdr session, or follow it with `norman show <id>`. Everything else is a workflow you write (see below).

## Commands

| Command | Description |
|---|---|
| `norman init` | Set up the current git repo as the place to edit a new ledger |
| `norman mirror` / `norman mirror set <url>` / `norman mirror unset` | Show, set or remove where `main` is relayed to, such as a GitHub repo |
| `norman new <workflow> [subject]` | File an issue (`-m <text>` or `-F <file>` for the body, `-F -` for stdin, `--param k=v` to pass parameters, `--node` to choose the machine on a [shared ledger](#running-on-several-machines)) |
| `norman ls` / `norman show <id>` | List issues (`--all` to include done and canceled ones), or show an issue, its history and the size of its job directory (`--json`) |
| `norman wait` | Block until something needs a human (a question, a failure or an `external` wait) or a job finishes, and print it. Returns with nothing after `wait.idle_return`. Does not start the server (`--json`, `--known <id>` to skip items already shown, `--since <time>` to report jobs done from that time, now by default) |
| `norman answer <id> <qid> <answer>` | Answer a question with an option number or text |
| `norman askback <id> <qid> <question>` | Ask the worker back about an open question |
| `norman tell <id> <message>` | Tell a running job something new. Its workflow receives it with `w.messages()`, from a `w.poll()` with `wakeOnMessage`, or from a `w.wait.messages()` branch of `w.any()`, and `norman show` lists it until then |
| `norman stop <id>` | Cancel a job. Its panes and worktrees are kept until `norman clean`. `--clean` cleans it right away, and it can no longer be retried |
| `norman retry <id>` | Queue a failed or canceled job again, resuming from the failed step |
| `norman clean <id>` / `norman clean --older-than <duration>` | Close a failed or canceled job's panes and tab, remove its worktrees and release them, and remove the scratch files in its job directory. A cleaned job cannot be retried. `--older-than` (such as `7d`) cleans every such job that ended longer ago |
| `norman approve <id>` | Move a proposed issue to queued |
| `norman board` | Show the server's log, queue and running jobs |
| `norman server start\|stop\|restart\|status` | Manage the server |
| `norman types` | Write the current `norman.d.ts` and `tsconfig.json` into the ledger |

## Writing workflows

Workflows are yours to write. Put one in `workflows/<name>/main.ts` of the repo you set up with `norman init` and push it. It takes effect from the next job that starts. The default export receives a `Workflow`.

This one reviews a pull request whenever it gets a new push, until it is merged or closed.

```ts
// workflows/review/main.ts
import type { Workflow } from "norman";

export default function review(w: Workflow) {
  const [repo, num] = w.subject!.split("#");
  let reviewed = "";
  for (;;) {
    const pr = w.poll(["gh", "pr", "view", num, "-R", repo, "--json", "state,headRefOid"], {
      label: "await push",
      every: "30m",
      timeout: "30d",
      state: "external",
      until: (o: { state: string; headRefOid: string }) => o.state !== "OPEN" || o.headRefOid !== reviewed,
    });
    const { state, headRefOid } = pr.outputs as { state: string; headRefOid: string };
    if (state !== "OPEN") return;
    reviewed = headRefOid;
    const r = w.agent({
      label: "review",
      timeout: "30m",
      prompt: `Review the pull request ${w.subject} and write the result as report.html`,
    });
    w.command(["open", `${r.dir}/report.html`]);
  }
}
```

```console
$ norman new review you/repo#123
```

The job is in `external` state while it waits for a push, which means it waits on the world outside norman. When the PR is merged or closed, the workflow returns, the job is `done`, and its branch is merged into the ledger's `main`.

A job that waits in `external` for longer than `timeouts.park` is parked. So is a job whose question, from `w.ask()`, a `w.wait.ask()` or a worker, waits that long for an answer. norman closes its panes and tab, along with any pane you opened in that tab, and keeps its worktrees and scratch files. A later worker step opens a new pane, and one that shares a `w.session()` with an earlier step resumes the same conversation there. A worker that asked the question resumes its conversation in a new pane once you answer it or ask it back, so its first reply takes a little longer. If claude does not come back from that resume, the step fails. A job is not parked while one of its workers is working or has background work running, nor while its question needs the worker's pane, such as when the worker stopped at a screen or without a result. `norman show` tells whether a job is parked, and so does `norman ls --json`.

A subject is any text. A PR, issue or Discussion URL becomes `owner/repo#123`, and a comment URL keeps its anchor, as in `owner/repo#123/pullrequestreview-456`. Other text such as `ENG-123` is kept as given, and so is an organization Discussion URL, since it names no repository. Only one unfinished job may exist per workflow and subject. `w.subject` is the normalized subject, `w.subjectRaw` the subject as given, and `w.repo` the `owner/repo` of a GitHub subject.

Use `s` from `norman` to declare the outputs a worker must return, and `w.ask()` to ask a human.

```ts
import { s, type Workflow } from "norman";

export default function count(w: Workflow) {
  const r = w.agent({
    label: "count",
    prompt: `Count the open TODO comments in ${w.subject}`,
    outputs: s.object({ n: s.int() }),
  });
  if (r.outputs.n > 0) {
    w.ask(`There are ${r.outputs.n} TODOs. Go on?`, ["yes", "no"]);
  }
}
```

To wait for whichever of several things happens first, pass waits made with `w.wait` to `w.any()`. It works like `Promise.any`. The first branch that succeeds wins, a branch that fails (a poll that timed out) drops out, and it throws only when every branch fails. An answered question wins over every other branch, so an answer `norman answer` accepted is never lost. Otherwise the lowest index wins among the branches done at the same time. A question that loses is withdrawn, so it no longer shows up in `norman wait`.

```ts
const r = w.any([
  w.wait.ask("Post these findings as pending comments?", ["yes", "no"]),
  w.wait.poll(["gh", "pr", "view", num, "-R", repo, "--json", "state"], {
    every: "10m",
    until: (o: { state: string }) => o.state !== "OPEN",
  }),
  w.wait.timer("3d"),
]);
if (r.index !== 0) return; // merged, closed or nobody answered in time
```

To keep working until a time, loop on the clock.

```ts
import { s, type Workflow } from "norman";

export default function until(w: Workflow) {
  const end = new Date(String(w.params.until)); // e.g. 2026-12-10T18:00:00+09:00
  const coder = w.session();
  while (new Date() < end) {
    const r = w.agent({
      session: coder,
      label: "work",
      timeout: "1h",
      prompt: `${w.request}\nDo the next piece of work. Set done to true when nothing is left.`,
      outputs: s.object({ done: s.bool() }),
    });
    if (r.outputs.done) break;
  }
}
```

```console
$ norman new until -m "Fix the flaky tests" --param until=2026-12-10T18:00:00+09:00
```

The workflow's clock reads the commit time of the last step it has passed, so `new Date()` after a step is close to the real time and stays the same on every replay. The deadline is checked between steps, so a step that starts before it runs to its end. Keep `timeout` short to limit the overrun, and mind `limits.steps_per_job` (100 by default) for long loops.

To work on a repo, give the worker a worktree of its own.

```ts
const wt = w.worktree({ branch: "fix-flaky-tests" });
if (!wt.claimed) return;
w.agent({ label: "fix", cwd: wt.path, prompt: w.request });
```

`w.worktree()` adds a git worktree at `.worktrees/<branch>` of the repo in the subject (or `repo`), which ghq finds or clones. Pass `existing: true` to check out a branch that already exists. A branch is held by one job at a time: when another job holds it, `claimed` is false and `path` is empty. The worktree is removed when the job is done, and kept when it is stopped or fails until `norman clean` removes it.

Each job also has a directory, `~/.local/state/norman/<hash>/jobs/<id>/`. Steps without a worktree run in it, and workers are told to put scratch files there. Its `steps/` holds each step's files and is kept for good, so links to them keep working. Everything else in it is scratch, removed when the job is done or cleaned, and at server start for jobs that were already done or cleaned. `norman show <id>` shows how much each part takes, which helps with a job that waits long in `external`.

The workflow's JavaScript has no access to the outside world (no `fetch`, timers, files or environment). Everything that touches the world goes through a step, and every step is recorded in the ledger, so a job can be replayed after a restart. Run `norman types` to get `norman.d.ts`, the typed SDK, in the ledger.

## Skills for Claude Code

Three skills let the Claude Code you already use work with norman.

| Skill | What it does |
|---|---|
| `norman-new` | Files a job from any session ("have norman review this PR"). It shows a draft, runs `norman new` once you approve, and goes back to what it was doing without waiting for the job |
| `norman` | Started only with `/norman`. Turns the session into a desk that tells you how jobs stand, and waits in the background for questions, failures and finished jobs, asking you about each as it arrives. It needs `norman-new` |
| `norman-workflow-new` | Writes a workflow with you |

Install them with the GitHub CLI.

```console
$ gh skill install k1LoW/norman --all
```

## Configuration

`~/.config/norman/config.yaml` holds the ledger path, the Herdr session, limits and default timeouts. Every key is optional. These are the defaults.

```yaml
ledger: ""             # written by norman init
node:
  name: ""             # this machine's name, to share the ledger with other machines
herdr:
  session: default
limits:
  concurrency: 2       # workers running at once
  steps_per_job: 100
  issue_depth: 3       # limit on an issue's parent chain; norman new does not set a parent yet, so it has no effect today
timeouts:
  agent: 60m           # w.agent() without timeout
  command: 30m         # w.command() without timeout
  poll: 7d             # server-side fallback only; w.poll() requires timeout
  no_result: 10m       # how long a worker may sit idle without a valid result before you are asked
  park: 1h             # how long a job waits in external or for an answer before its panes and tab are closed; 0 keeps them open
wait:
  idle_return: 10m     # how long norman wait blocks before returning with nothing
claude:
  permission_mode: auto  # auto or dontAsk, passed to the workers as --permission-mode
```

With `auto`, Claude Code's classifier decides calls that `settings/factory.json` does not allow, so a worker can run more than the allow list names. Put what must never run in `deny`. With `dontAsk`, every call outside the allow list is refused. In both modes norman sets `permissions.denyInsteadOfPrompting`, so a call that would show a permission prompt is refused instead, and the worker asks you about it.

Durations take Go units plus `d` for days. The ledger is chosen from `--ledger`, then `NORMAN_LEDGER`, then the config file. Set `NORMAN_DEBUG` to log Herdr events. If you want notifications to show, enable toast delivery under `[ui.toast]` in your Herdr config. norman warns once in its log when Herdr does not show them.

## About the name

The name is a nod to Norman, the reliable, multi-talented butler in the anime series *The Big O*.
norman is an independent, unofficial open-source project and is not affiliated with or endorsed by the rights holders of *The Big O*.

## License

[MIT](LICENSE)
