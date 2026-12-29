---
name: norman-new
license: MIT
description: Files a job with norman, the user's local butler for software errands, from any Claude Code session. Shows a draft (workflow, subject, body and params), files it with `norman new` once the user approves, reports the issue ID and goes back to the work at hand without waiting for the job. Also the reference for norman's commands and their JSON output. Use when the user wants to hand work to norman or the factory, such as "have norman review this PR", "file this with norman", "これも norman に回して", "工場に投げて", "/norman-new".
---

# norman-new

Hand one piece of work to [norman](https://github.com/k1LoW/norman). norman runs each job with its own Claude Code workers in Herdr, following a workflow, and records everything in its ledger (a bare git repo). This skill files the job and returns. It does not watch or wait for the job, so the session stays on what it was doing. Progress reaches the user as Herdr notifications, or in a session where they started the `norman` skill.

## Steps

1. **Find the workflows.** A job runs one workflow, `workflows/<name>/main.ts` on the ledger's `main`. Find the ledger path in the output of `norman server status` (after `ledger`), or in `NORMAN_LEDGER`, or in `ledger:` of `~/.config/norman/config.yaml`, and list them.

   ```console
   $ git --git-dir "$LEDGER" ls-tree -r --name-only main workflows | grep '/main.ts$'
   ```

   Read the `main.ts` of the workflow that fits (`git --git-dir "$LEDGER" show main:workflows/<name>/main.ts`) to see what it takes from `w.subject`, `w.params` and `w.request`. `adhoc` hands the body to a worker as its prompt, for a request no other workflow covers. If none fits, say so. Writing a workflow is the `norman-workflow-new` skill's job.
2. **Draft the issue.**
   - **Subject.** What the job is about, or nothing. A pull request, issue or repository Discussion as `owner/repo#123` or its URL, a comment as its URL, or any other text such as `ENG-123` (an organization Discussion URL is kept as given). Only one unfinished job may exist per workflow and subject.
   - **Body.** The request. The worker does not see this conversation, so write it to stand alone. Name the repo, paths and what done looks like.
   - **Params.** `--param k=v`, as the workflow reads them from `w.params`. Values are strings.
3. **Show the draft and wait for approval.** Show the exact `norman new` command. File it only after the user says yes. Approving one draft does not cover another.
4. **File it.**

   ```console
   $ norman new <workflow> [subject] [-m <body> | -F <file>] [--param k=v ...]
   ```

   The argument after the workflow is always the subject. Give the body with `-m`, or with `-F -` to read it from stdin, which suits a long body passed with a heredoc. The command prints `<short> <id>` and starts the server if it is not running.
5. **Report and go back.** Tell the user the short ID and that `norman show <short>` follows the job. Do not poll it or wait for it here.

## Commands

IDs can be given in full or as the short ID (the last 8 characters). Write commands start the server when it is not running. `norman wait` does not.

| Command | What it does |
|---|---|
| `norman new <workflow> [subject]` | File an issue (`-m <body>` or `-F <file>` for the body, `--param k=v`, repeatable) |
| `norman ls [--all] [--json]` | List issues. Without `--all`, done and canceled issues are left out |
| `norman show <id> [--json]` | Show an issue with its events |
| `norman wait [--json] [--known <id>] [--since <time>]` | Block until something needs a human or a job finishes |
| `norman answer <id> <qid> <answer>` | Answer an open question with an option number (from 1) or text |
| `norman askback <id> <qid> <question>` | Ask the worker back about an open question. It replaces the question with a new one |
| `norman tell <id> <message>` | Tell a running job something new, such as an afterthought for its PR. What the job does with it is up to its workflow |
| `norman stop <id>` | Cancel a job. Its panes and worktrees are kept until `norman clean`. `--clean` cleans it right away, and it can no longer be retried |
| `norman retry <id>` | Queue a failed or canceled job again, resuming from the failed step |
| `norman clean <id>` / `norman clean --older-than <duration>` | Close a failed or canceled job's panes and tab, remove its worktrees and release them, and remove the scratch files in its job directory. A cleaned job cannot be retried. `--older-than` (such as `7d`) cleans every such job that ended longer ago |
| `norman approve <id>` | Move a proposed issue to queued |
| `norman board` | Show the server's log, queue and running jobs |
| `norman server status` | Tell whether the server runs, and the ledger it serves |

## Reading the output

**Issue states.**

| State | Meaning |
|---|---|
| `proposed` | Filed by automation. Waits for `norman approve` |
| `queued` | Waits for a worker slot |
| `running` | A step is running |
| `waiting` | A question waits for a human answer. After a long wait norman parks the job, and the worker that asked resumes in a new pane once the question is answered or asked back |
| `external` | Waits on something outside norman, such as a merge or an approval. Takes no worker slot. After a long wait norman parks the job, which closes its panes and tab until the next step |
| `failed` | Waits for a human to `retry` or `stop` it |
| `done`, `canceled` | Finished |

**`norman ls --json`** is an array of `{id, short, state, workflow, subject, request}`, with `parked: true` on a parked job.

**`norman show <id> --json`** is the issue (`id`, `workflow`, `subject`, `params`, `state`, `sessions`, `panes`, `worktrees`, `body`) with `ref`, the ledger ref that holds it, and `events`, each `{type, time, commit, data}`. While the job directory exists, `job_dir` is its path, and `scratch_bytes` and `steps_bytes` are the sizes of its scratch files and of its `steps/`. `pending_messages` lists the messages told with `norman tell` that the workflow has not received yet, each `{id, text}`. `parked` is `true` from when norman parks the job until a step opens new panes, also when the job is then `waiting` or `failed`, so its empty `panes` do not mean that its panes were lost.

- The body has a `## Decisions` section with what norman did and why a step failed, and `## Questions` and `## Answers` sections. Questions there number their options from 1 and mark the recommended one.
- `issue.waiting` holds the questions in `data.questions`, each with `qid`, `question`, `options`, `recommended` and `reason`. `recommended` counts from 0 there, while `norman answer` counts from 1.
- `step.started` has the step's `seq`, `kind` and `session`. `step.finished` has its `status` and, in `result`, its `summary`, `outputs` and `dir`.
- Other events are `issue.created`, `issue.started`, `issue.answered`, `issue.asked_back`, `issue.told`, `issue.failed`, `issue.canceled`, `issue.retried`, `issue.parked`, `issue.done`, `step.delivered` and `step.polled`.

**Step files.** A finished step's `result.json` and the files its worker wrote are in the ledger at `jobs/<id>/steps/<seq>/` on `ref`, without logs. Read them with `git --git-dir "$LEDGER" show <ref>:jobs/<id>/steps/<seq>/result.json`. While the step runs they are in its `dir` on disk. A worker's transcript is `projects/*/<session>.jsonl` in Claude Code's config directory, `$CLAUDE_CONFIG_DIR` when it is set and `~/.claude` otherwise, with the session from `step.started`. If it is not found there, say so rather than guess.

**`norman wait --json`** is an array of `{id, kind, issue, short, workflow, subject, qid, question, options}`, everything that needs a human now and is not in `--known`.

- `kind` is `question` (an open question), `failed` (a job to retry or stop), `external` (a job waiting outside norman) or `done` (a job that just finished).
- `id` names one occurrence. It is `<issue>/<qid>` for a question, and `<issue>@<event id>` for `failed`, `external` and `done`, with the event that put the job there. Pass it to `--known` as it is. A job that fails again after a retry, or an `external` job that later fails, gets a new `id`, so a known `id` never hides it. Use `issue` or `short`, not `id`, with `show`, `answer`, `retry` and `stop`.
- Every item comes back on every call until its `id` is in `--known`.
- `done` lists the jobs that finished at or after `--since` (RFC 3339, the time `norman wait` started by default). It reads the ledger, so a job that finished while no wait ran, or while the server was down, is still reported.
- With nothing to report it returns `[]` after `wait.idle_return` (10 minutes by default).

## Rules

- **Answer from norman's output.** Run `norman ls` or `norman show` before saying anything about a job. Do not answer from memory.
- **Ask before changing anything.** Filing, answering, asking back, stopping, retrying and approving all wait for the user's yes.
- **Change state only through `norman`.** Do not edit or push ledger files to change an issue, do not type into a worker's pane or drive Herdr, and do not run `norman emit`, which is for norman's own hooks.
