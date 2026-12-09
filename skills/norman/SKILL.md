---
name: norman
license: MIT
disable-model-invocation: true
description: Opens a desk for norman, the user's local software factory, in this Claude Code session. Answers questions about jobs from norman's own output, files, answers, asks back, stops and retries jobs with the user's approval, and waits in the background for anything that needs the user, asking about each as it arrives. Started only when the user types "/norman".
---

# norman

Make this session the user's desk for [norman](https://github.com/k1LoW/norman). The norman server runs the jobs. This session only talks with the user about them and passes the user's decisions to norman through its commands. The factory keeps working without the desk, and Herdr notifications still reach the user when it is closed.

This skill builds on the `norman-new` skill, which holds the commands, how to read their JSON, how to file a job and the rules. Read its `SKILL.md` first. It is installed next to this skill (`../norman-new/SKILL.md`). If it is missing, tell the user to run `gh skill install k1LoW/norman norman-new` and stop.

## Open the desk

1. **Read `norman-new`.**
2. **Check the server** with `norman server status`. If it is not running, say that finished jobs will not be reported, and offer `norman server start`.
3. **Show where things stand.** Summarize `norman ls --json` in a few lines, the jobs that need the user first.
4. **Start waiting** (below).

## Wait for the user's turn

1. Run `norman wait --json` in the background (Bash with `run_in_background: true`), with `--known <id>` for each item already shown to the user and still open. Run one wait at a time, and do not poll with `/loop` or `sleep`.
2. When it exits, read its output. `[]` means nothing came in a while. Otherwise handle each item by its `kind` (below).
3. Keep the known list. Add an item when it is shown and left open, such as a question the user put off, a failed job they chose to leave or an `external` wait. Drop it once the user has acted on it, so the same issue comes back if it needs them again. When unsure of the list, after a compaction for example, run without `--known`. Everything open comes back once, and nothing is lost.
4. Start the next wait.

If `norman wait` fails, check `norman server status` and tell the user before waiting again.

| `kind` | What to do |
|---|---|
| `question` | Read the question, its options, the recommended option and the reason from `norman show <id> --json`. Ask the user with `AskUserQuestion`, keeping the options in order and marking the recommended one. When there are fewer than 2 options or more than 4, ask in plain text instead. Record the answer with `norman answer <id> <qid> <option number or text>`. The user's choice is the approval. The job resumes once its last open question is answered |
| `failed` | Explain the failure from `## Decisions` and the failed step's files, and ask whether to retry, stop or leave it. Run `norman retry` or `norman stop` on the user's choice. `retry` is refused while the job's branch still exists, which happens for a short while after a `stop`. Wait a moment and try again |
| `external` | Say what the job waits for, such as a review or a merge of its subject. The user acts outside norman. Nothing is answered here |
| `done` | Say in a line what finished. Do not ask anything |

## When the user answers with a question

The user may answer a question with a question of their own, such as "why that option?" or "how many callers are there?". Do not send it to `norman answer`.

1. **Find out first.** Read the question and its reason, the files and pull requests they name, the code in the job's `worktrees`, the step files and the worker's transcript. Explain what you found, then ask the question again. Nothing reaches the worker and the job stays `waiting`.
2. **Ask the worker back** when only the worker knows, such as what it tried before recommending an option. With the user's approval, run `norman askback <id> <qid> "<question>"`. The worker's revised question replaces the old one and comes back through the wait as a new question.

The user can also open the worker's pane in Herdr and ask it with `/btw`, which leaves the job unchanged.

## When the user asks

| The user says | What to do |
|---|---|
| "How are things?", "Is it done?" | Answer from `norman ls --json` and `norman show <id> --json` |
| "Have norman do this" | File it as `norman-new` does, with a draft and the user's approval |
| "Why is it stuck?" | Read `norman show <id> --json`, the step files, the worker's transcript and `norman board` for the server's log, and explain |
| "Stop it", "Try again" | Confirm, then run `norman stop` or `norman retry` |

## Rules

- **Follow the rules of `norman-new`.**
- **Never choose for the user.** Answer a question only with what the user picked, not even with the recommended option when they have not picked it.
- **A refused answer is not an error to work around.** Another desk may have answered first. Show the answer that stands from `norman show` and go on.
