---
name: verify-shared-claims
description: Model checks, with TLA+ and TLC, the promise that a norman ledger shared by several machines never runs one job on two of them, never runs it again after it ended unless it was retried, and never lets a stop, a retry or a job end collide on main. Use whenever a change touches how a shared ledger claims, starts, syncs, releases or sweeps a job, or how stop, retry, approve or clean change an issue, that is internal/ledger/shared.go, the claim and issue-lock functions in internal/ledger/ledger.go, internal/server/shared.go, startJob and Pass in internal/server/reconcile.go, or Stop, Retry, Approve, Clean, underClaim and catchUp in internal/ops. Also use when asked whether the multi-node claim protocol is still sound.
---

# Verify the shared ledger's claim protocol

## What is checked

When `node.name` and a mirror are set, several machines (nodes) share one ledger. Each node keeps its own bare repo and meets the others on the mirror. Before a node starts a job, it takes the job claim `refs/norman/claims/jobs/<id>` on the mirror with a leased push. Commands that change an issue on main (stop, retry, approve, clean) take the same claim first. Other nodes do not see a running job, because job branches are not replicated, so only that claim keeps them from starting it again.

`SharedClaims.tla` models one issue that any node may run. It covers every order of these steps on every node.

- The servers claim, start, end and sync the job.
- `norman stop` and `norman retry` run as their own processes.
- The issue can be stopped, retried and run again, up to `MaxRetries` times.

| Invariant | In plain words | Harm when broken |
| --- | --- | --- |
| `NoDoubleRun` | The job never runs on two nodes at once. | Two Claude workers do the same work on two machines, and both push. |
| `StartedOncePerRun` | The job is started at most once, plus once per retry. | A job that already ran runs again. |
| `NoConflict` | No sync of main and no `MergeJob` meets a conflict on the issue file. | That node stops pushing main, or its job branch never merges. A human has to resolve it. |

## When to run it

Run it when a diff touches any code in the coverage table below, or anything those functions call to decide on a claim. A change elsewhere, for example to how an agent step runs, does not need it.

## How to run

```sh
.claude/skills/verify-shared-claims/run.sh                 # servers and with-stop, about 2 minutes
.claude/skills/verify-shared-claims/run.sh mutants         # every broken variant must fail, about 1 minute
.claude/skills/verify-shared-claims/run.sh big             # servers with three nodes and five claim commits
.claude/skills/verify-shared-claims/run.sh with-stop.cfg   # one config with TLC's trace
```

The script installs pinned Java (`java@temurin-21`) and TLC (`tla2tools.jar` 1.7.4, checksum pinned) with `mise` on first use. The plain run prints one line per config, and both must pass.

- **`servers`** has the servers only.
- **`with-stop`** adds `norman stop` and `norman retry` on every node (`WithCli`). It is the one that finds races between commands and servers.

Read every result with the pstack `/statechart` skill. Give it `SharedClaims.tla` and the config. It tells an invariant violation as its shortest path in plain words, and draws a passing model as a chart of how a node moves between states. Name it by `/statechart`, and do not copy its commands into this skill.

## Coverage

Every action of the model stands for the code below. One action is one step the code takes without anything else happening in between on that node. Last confirmed against commit `1934382` (fix/stop-claim-race, PR #47, stacked on feat/multi-node).

| Action | Code |
| --- | --- |
| `ClaimFetch` | `Server.Pass` (`claimable`, `mayStart`), `startJob` under `TryLockIssues` → `claimShared` (internal/server/shared.go) when the local claim is not the commit in `shared.own`, `Ledger.ClaimShared` up to its push: `lockClaims`, `FetchMirror`, the plan per ref (internal/ledger/shared.go); a local claim equal to the mirror's counts as held |
| `ClaimPush`, `ClaimPushNoAnswer` | the `git push --atomic --force-with-lease` in `ClaimShared`, and `pushOutcome` deciding won, lost or not reached |
| `ClaimLocal` | the local `UpdateRef` after the push, and the release of the claim lock |
| `StillQueued` | `Server.stillQueued`; queued on both mains puts the claim commit in `shared.own`, otherwise the claim is kept for `ReleaseFinishedClaims` |
| `Start` | `startJob` in internal/server/reconcile.go: `TryLockIssues`, the `claiming` check, the local job claim equal to `shared.own`, the check that main has the mirror's main, the queued state |
| `End` | a job ends, done, canceled or failed on its branch, and `finalize` → `Ledger.MergeJob` |
| `Fetch`, `SyncMain` | `Ledger.SyncMain`: fetch, then fast-forward, push, or merge-tree and push; `ErrMainConflict` is `conflict` |
| `ReleaseFinished` | `Ledger.ReleaseFinishedClaims` under `TryLockIssues`, with `Server.startsOn` as `keep`: an issue with no job branch here that is not queued, or is queued on a claim other than the one in `shared.own` while `claimShared` is not taking one, once main here is in the mirror's main; `Release` and `ReleaseOwned` delete only the local ref |
| `Sweep` | `Ledger.SweepClaims` under `lockClaims` |
| `CliFetch`, `CliPush`, `CliCommit`, `CliGiveBack`, `CliKilled` | `ops.Stop` of an issue with no job branch, and `ops.Retry`, under `Ledger.LockIssues` through `ops.underClaimWithin` (internal/ops/shared.go): `ClaimShared`, `FetchMirror` again, `catchUp`, then the commit (`cancel` or `retry`). `CliGiveBack` is `Ledger.GiveBack` of a claim the command took when it fails with main unchanged, a leased delete on the mirror and then the local ref. A command that fails after its commit keeps the claim. `CliKilled` is the process dying after the claim. `ops.Approve` and `ops.Clean` go through the same function and are not modeled separately |

Main is modeled as the sequence of edits to the one issue file. Two mains where neither is a prefix of the other conflict, as git's merge-tree sees two changes to one file. A job branch remembers the length of main it started from, and `MergeJob` conflicts when main grew since.

## Bounds and assumptions

- `servers` and `with-stop` have 2 nodes, up to 4 claim commits and 1 retry. `big` has 3 nodes and 5 claim commits, servers only.
- One issue, any affinity, and no subject or worktree claims. Approve, clean and requests are left out, since approve and clean use the same `underClaim` as stop and retry. The issue is filed before the steps start.
- Fetch, a leased push, and a local `update-ref` are each atomic, as git makes them. A push may reach the mirror without its answer reaching the node (`ClaimPushNoAnswer`).
- `CliGiveBack` is one step, while `GiveBack` deletes the claim on the mirror and then the local ref. A process killed between the two leaves a local claim with no claim on the mirror, which `ClaimShared` takes again as this node's own. That case is not modeled.
- A push is recorded in the tracking refs (`trackPushed`) only when the fetch turn is free, so `ClaimLocal`, `CliPush`, `CliGiveBack`, `Sweep` and `SyncMain` may each leave the tracking ref as it was.\n- Only safety is checked. Liveness is not, for example whether a queued issue is eventually started.
- A pass covers this model within its bounds. It does not cover the Go code line by line.

## Findings

None at the sync commit. Earlier findings, all fixed by PR #47, are each kept as a mutant that must fail.

| Finding | Mutant |
| --- | --- |
| #45, a stop on the node about to start the job canceled on main while the job started | `start-ignores-start-lock` |
| #46, the server started a job on a claim the stop took | `start-on-any-claim` |
| Two stops on two nodes canceled the issue twice, the second on a claim the first had released | `stop-catches-up-to-stale-main` |
| stillQueued gave back a claim before a stop's cancel on the same node reached the mirror | `still-queued-gives-back` |
| The server remembered a checked claim per issue, and after a stop and a retry started a job on a later claim it never checked | `own-by-issue` |
| A retry or approve on one node and a stop on another changed the issue on both mains | `retry-without-claim` |
| The server released a claim a command on the same node was acting on | `release-during-command` |
| A clean whose teardown failed after `issue.cleaned` gave back its claim before main reached the mirror, and another node retried the issue | `give-back-after-commit` |

## A real bug or a modeling error

For a violation, read the shortest path with `/statechart` and walk it step by step against the coverage table.

- If every step is something the code can do in that order, it is a real bug. Report it with the path in the code's words. Do not weaken an invariant, and do not change the model to make it pass.
- If a step does something the code cannot do, it is a modeling error. Examples are a step that lets another node act where the code holds a lock, or a guard the model forgot. Fix the model so the step matches the code, and say what changed.
- A model that checks more than the code does hides bugs the same way. A mutant that passes when it should fail is the usual sign. One example is a commit that checks again whether the job runs, where the code reads it only once.

## Updating the model for an intended change

1. Find the changed functions in the coverage table.
2. Change the matching actions so they do what the code now does, step by step. Add a new action for a new step that a lock does not cover.
3. Run `./run.sh` and `./run.sh mutants`. Both configs must pass, and every mutant must still fail. A mutant that now passes means its guard no longer matters, or the model lost it. Find out which.
4. When you add a guard to the code, add a mutant that removes it, and check that it fails.
5. Move the sync commit above only after you confirmed every row of the coverage table against the code at the new commit. Update the findings in the same edit.
