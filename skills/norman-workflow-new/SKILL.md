---
name: norman-workflow-new
license: MIT
description: Writes a new norman workflow (workflows/<name>/main.ts in the repo set up with norman init) from what the user wants to automate, following the norman SDK and its rules. Use when the user wants to create or draft a norman workflow, or asks how to automate something with norman. Phrases like "new norman workflow", "write a norman workflow", "/norman-workflow-new".
---

# norman-workflow-new

Write a workflow for [norman](https://github.com/k1LoW/norman). A workflow is a TypeScript file, `workflows/<name>/main.ts`, in the git repo the user set up with `norman init`, whose default export receives a `Workflow`. norman runs it step by step and records every step in the ledger.

## Steps

1. **Find the repo set up with `norman init`.** Its `origin` is the ledger and it has `workflows/norman.d.ts`. Ask the user for its path if the current directory is not one. If `workflows/norman.d.ts` is missing or old, ask the user to run `norman types` and pull.
2. **Read `workflows/norman.d.ts`.** It is the source of truth for the SDK. Do not use an API it does not declare.
3. **Ask what to automate,** if the request does not say. Settle these before writing.
   - What the job is about (the subject), such as a pull request `owner/repo#123`, a comment URL, other text such as `ENG-123`, or nothing.
   - Which steps need a worker (claude) and which are plain commands.
   - What a human must decide, and when.
   - What the job waits for outside norman, such as a merge or an approval, and how a command can see it.
   - When the job is done.
4. **Check the permissions.** For each `w.agent()` step, list the commands and tools the worker will need, including those of any skill the prompt tells it to use (read its SKILL.md). Compare them with `settings/factory.json`. Propose missing entries to the user rather than adding them, and point out that the file applies to every workflow in the ledger. Flag broad entries such as `gh api`, which can also write. The change ships in the same push as the workflow.
5. **Write `workflows/<name>/main.ts`.** Follow the rules below. Shared helpers go in `workflows/lib/` and are imported with a relative path.
6. **Type check,** if `tsc` is on `PATH`, with `tsc --noEmit -p workflows/tsconfig.json`.
7. **Show the workflow to the user** and let them commit and `git push origin`. norman validates the push, and relays it to the GitHub copy when one is set. A pushed workflow takes effect from the next job that starts. Jobs that are already running keep the revision they started with.
8. **Tell the user how to file a job,** for example `norman new <name> owner/repo#123` or `norman new <name> -m "request text"`.

## The SDK in short

| Call | What it does |
|---|---|
| `w.agent({ prompt, outputs?, session?, label?, timeout?, cwd?, addDirs?, model?, allowFailure? })` | Runs claude in a Herdr pane with the prompt and returns `{ ok, status, summary, dir, outputs }` |
| `w.command(argv, { label?, timeout?, cwd?, allowFailure? })` | Runs a command without an LLM. `outputs` is stdout parsed as JSON |
| `w.poll(argv, { every, timeout, until, label?, state?, cwd?, wakeOnMessage? })` | Runs the command every `every` until `until(outputs)` returns true. With `wakeOnMessage`, it also ends as soon as a message from `norman tell` waits, and returns it in `messages` |
| `w.ask(question, options?)` | Asks a human and returns the answer |
| `w.messages()` | Returns the messages told to the job with `norman tell` that it has not received yet, each `{ id, text }` |
| `w.any([w.wait.ask(...), w.wait.poll(argv, { every, until, timeout?, cwd? }), w.wait.messages(), w.wait.timer(after)])` | Waits for the branches and returns the first that wins as `{ index, value }`, like `Promise.any`. An answered question wins over the other branches, a failed branch drops out, a losing question is withdrawn, and it throws only when every branch fails |
| `w.worktree({ branch, repo?, existing? })` | Makes a worktree of the repo (found with ghq) and returns `{ repo, branch, path, claimed }` |
| `w.session()` | A value that lets several `w.agent()` calls share one claude conversation |
| `fail(reason)` | Fails the job. It cannot be caught |
| `s.string / s.int / s.bool / s.array / s.object` | Declares the shape of `outputs`. The worker must return it, and the result is typed from it |
| `w.subject`, `w.subjectRaw`, `w.repo`, `w.params`, `w.request`, `w.ledger` | The issue's normalized subject, the subject as given (such as a URL), the `owner/repo` of a GitHub subject, `--param` values, the body at filing time, and the read-only export of `playbooks/` and `settings/` (`w.ledger` keeps its path when the job is retried, while its contents follow `workflow_rev`) |

## Rules

- **The workflow cannot touch the world.** There is no `fetch`, timer, `console`, file or environment API, and npm packages cannot be imported. Anything outside goes through `w.command()`, `w.poll()` or `w.agent()`.
- **Keep it deterministic.** norman replays the workflow from the top every time it wakes up, and each SDK call returns its recorded result. The calls must come in the same order with the same arguments on every replay, or the job fails. Branch only on step results, `w.subject`, `w.params`, `w.request` and the clock. `Date` returns the commit time of the last step the replay has passed, and `Math.random` is seeded from the job id, so both are safe.
- **Every step has an end.** Give `timeout` where the defaults do not fit, and give `w.poll()` a `timeout`. A `w.any()` ends when a branch wins, so put a `w.wait.timer()` beside a question or a poll that may never end.
- **A failed step throws.** The job fails unless the step has `allowFailure: true`, in which case check `ok`. A result that is merely bad, such as review findings, belongs in `outputs`, not in a failure.
- **Ask for structured results.** When the workflow branches on what a worker found, declare `outputs` with `s` and read `r.outputs`. Do not parse `summary`.
- **Name files, not paths, in prompts.** norman tells the worker where its step directory is. Use `r.dir` afterwards to reach the files, such as `` `${r.dir}/report.html` ``.
- **Use `state: "external"` for waits outside norman.** While such a poll runs, the issue is in `external` state, which `norman wait` reports and which does not take a worker slot. Use it for things like waiting for a merge or an approval.
- **Leave no norman trace in target repos.** Branch names, files, commit messages and PR bodies must not mention norman.
- **Prefer workers' own judgment over long prompts.** Put shared conventions in `playbooks/` and point to them with `` `${w.ledger}/playbooks/<file>.md` ``.

## Example

Review a pull request on every new push until it is merged or closed.

```ts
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

Develop in a worktree, with a human deciding before the PR opens.

```ts
import { fail, s, type Workflow } from "norman";

export default function develop(w: Workflow) {
  const plan = w.agent({
    label: "plan",
    prompt: `Read ${w.subject} and choose a branch name that follows the repo's conventions`,
    outputs: s.object({ branch: s.string("branch name") }),
  });
  const wt = w.worktree({ branch: plan.outputs.branch });
  if (!wt.claimed) fail(`worktree ${plan.outputs.branch} is used by another job`);

  const coder = w.session();
  w.agent({ session: coder, label: "implement", prompt: `Implement ${w.subject}` });
  if (w.ask("Open a draft PR?", ["yes", "no"]) !== "yes") return;
  w.agent({ session: coder, label: "pr", prompt: "Open a draft pull request for this branch" });
}
```

Keep working until a time, such as "until 18:00".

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
