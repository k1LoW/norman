---------------------------- MODULE SharedClaims ----------------------------
(***************************************************************************)
(* The claim protocol of a norman ledger shared by several nodes through  *)
(* its mirror, for one issue that any node may run.                        *)
(*                                                                         *)
(* Each node keeps its own bare repo. The mirror holds main and the job    *)
(* claim refs/norman/claims/jobs/<id>. A node changes a mirror ref only   *)
(* with a leased push (compare and swap). A node starts the job only on   *)
(* its local claim ref.                                                    *)
(*                                                                         *)
(* main is modeled as the sequence of edits made to the one issue file.  *)
(* One main that is not a prefix of the other cannot be merged without a  *)
(* conflict, because both changed that file. A job branches from main and *)
(* merges back with MergeJob, which conflicts when main changed the issue *)
(* file since the job started.                                             *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Nodes,      \* node names, node.name in the config
    MaxIds,     \* bound on how many claim commits are ever made
    MaxRetries, \* bound on how many times the issue is retried
    WithCli,    \* whether norman stop and norman retry run next to the servers
    Mutant      \* "none", or a deliberately broken variant (see run.sh mutants)

None == [n |-> "none", id |-> 0]

VARIABLES
    mClaim,     \* the job claim on the mirror
    mMain,      \* main on the mirror, as the sequence of edits to the issue
    lClaim,     \* lClaim[n] local refs/norman/claims/jobs/<id> of node n
    lMain,      \* lMain[n] main of node n's ledger
    sClaim,     \* sClaim[n] refs/norman/mirror/claims/jobs/<id>, the last fetch
    sMain,      \* sMain[n] refs/norman/mirror/heads/main, the last fetch
    running,    \* running[n] node n has jobs/<id>
    base,       \* base[n] the length of main the running job branched from
    lock,       \* lock[n] who holds node n's claim lock (claimMu plus norman-claims.lock)
    startLock,  \* startLock[n] who holds node n's start lock (startMu plus norman-start.lock)
    srv,        \* srv[n] where node n's server is in claimShared
    sNew,       \* sNew[n] the claim commit the server pushes
    sLease,     \* sLease[n] the value the server's push leases against
    own,        \* own[n] the claim commit node n's server took and checked (shared.own)
    ownFlag,    \* ownFlag[n] the same kept per issue, only for the own-by-issue mutant
    cli,        \* cli[n] where a norman stop or retry on node n is
    cKind,      \* cKind[n] "stop" or "retry"
    cNew, cLease, cHeld,
    nextId,     \* the next claim commit id
    nextEdit,   \* the next edit id, so that every commit to main differs
    conflict,   \* a sync or a MergeJob met a git conflict
    starts,     \* how many times the job was started, on any node
    retries     \* how many times the issue was retried

vars == <<mClaim, mMain, lClaim, lMain, sClaim, sMain, running, base, lock, startLock,
          srv, sNew, sLease, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextId,
          nextEdit, conflict, starts, retries>>

Edit(k, n) == [k |-> k, n |-> n, e |-> nextEdit]

State(m) == IF m = <<>> THEN "queued"
            ELSE CASE m[Len(m)].k = "done" -> "done"
                   [] m[Len(m)].k = "cancel" -> "canceled"
                   [] OTHER -> "queued"   \* "retry"

Prefix(a, b) == Len(a) <= Len(b) /\ SubSeq(b, 1, Len(a)) = a

Ours(c, n) == c /= None /\ c.n = n
\* trackPushed records a push in a tracking ref, and skips it while a fetch
\* holds the fetch turn, so the ref may keep what it had.
Tracked(new, old) == {new, old}
\* caughtUp in internal/server/shared.go
CaughtUp(n) == Prefix(sMain[n], lMain[n])

Init ==
    /\ mClaim = None
    /\ mMain = <<>>
    /\ lClaim = [n \in Nodes |-> None]
    /\ lMain = [n \in Nodes |-> <<>>]
    /\ sClaim = [n \in Nodes |-> None]
    /\ sMain = [n \in Nodes |-> <<>>]
    /\ running = [n \in Nodes |-> FALSE]
    /\ base = [n \in Nodes |-> 0]
    /\ lock = [n \in Nodes |-> "free"]
    /\ startLock = [n \in Nodes |-> "free"]
    /\ srv = [n \in Nodes |-> "idle"]
    /\ sNew = [n \in Nodes |-> None]
    /\ sLease = [n \in Nodes |-> None]
    /\ own = [n \in Nodes |-> None]
    /\ ownFlag = [n \in Nodes |-> FALSE]
    /\ cli = [n \in Nodes |-> "idle"]
    /\ cKind = [n \in Nodes |-> "stop"]
    /\ cNew = [n \in Nodes |-> None]
    /\ cLease = [n \in Nodes |-> None]
    /\ cHeld = [n \in Nodes |-> FALSE]
    /\ nextId = 1
    /\ nextEdit = 1
    /\ conflict = FALSE
    /\ starts = 0
    /\ retries = 0

(***************************************************************************)
(* Server: Pass -> startJob -> claimShared (internal/server/shared.go),    *)
(* which runs ClaimShared (internal/ledger/shared.go) and then             *)
(* stillQueued.                                                            *)
(***************************************************************************)

OwnClaim(n) == IF Mutant = "own-by-issue" THEN ownFlag[n] ELSE own[n] = lClaim[n]

\* Pass lists the queued issue when claimable (caughtUp) and mayStart. startJob,
\* holding the start lock it tried for, finds no claim of its own and calls
\* claimShared, which takes the claim lock and fetches in ClaimShared, then plans
\* the leased push. A local claim equal to the mirror's counts as held.
ClaimFetch(n) ==
    /\ srv[n] = "idle" /\ lock[n] = "free" /\ ~running[n]
    /\ startLock[n] = "free"
    /\ State(lMain[n]) = "queued"
    /\ CaughtUp(n)
    /\ (sClaim[n] = None \/ Ours(sClaim[n], n))   \* mayStart
    /\ ~(Ours(lClaim[n], n) /\ OwnClaim(n))
    /\ sClaim' = [sClaim EXCEPT ![n] = mClaim]
    /\ sMain' = [sMain EXCEPT ![n] = mMain]
    /\ IF Ours(lClaim[n], n) /\ mClaim = lClaim[n]
       THEN /\ srv' = [srv EXCEPT ![n] = "checking"]
            /\ UNCHANGED <<lock, sNew, sLease, nextId, lClaim>>
       ELSE IF mClaim = None \/ mClaim.n = n
       THEN /\ Ours(lClaim[n], n) \/ nextId <= MaxIds
            /\ lock' = [lock EXCEPT ![n] = "server"]
            /\ srv' = [srv EXCEPT ![n] = "pushing"]
            /\ sNew' = [sNew EXCEPT ![n] = IF Ours(lClaim[n], n) THEN lClaim[n] ELSE [n |-> n, id |-> nextId]]
            /\ sLease' = [sLease EXCEPT ![n] = mClaim]
            /\ nextId' = IF Ours(lClaim[n], n) THEN nextId ELSE nextId + 1
            /\ UNCHANGED lClaim
       ELSE /\ UNCHANGED <<lock, srv, sNew, sLease, nextId>>   \* held by another node
            /\ lClaim' = [lClaim EXCEPT ![n] = None]          \* a stale local copy goes
    /\ UNCHANGED <<mClaim, mMain, lMain, running, base, startLock, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextEdit, conflict, starts, retries>>

\* The leased atomic push. On success the claim is written here in ClaimLocal.
ClaimPush(n) ==
    /\ srv[n] = "pushing"
    /\ IF mClaim = sLease[n]
       THEN /\ mClaim' = sNew[n]
            /\ srv' = [srv EXCEPT ![n] = "writing"]
            /\ UNCHANGED lock
       ELSE /\ srv' = [srv EXCEPT ![n] = "idle"]   \* lost, nothing local
            /\ lock' = [lock EXCEPT ![n] = "free"]
            /\ UNCHANGED mClaim
    /\ UNCHANGED <<mMain, lClaim, lMain, sClaim, sMain, running, base, startLock, sNew, sLease, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

\* A push that reached the mirror but whose answer was lost: no local write.
ClaimPushNoAnswer(n) ==
    /\ srv[n] = "pushing"
    /\ mClaim = sLease[n]
    /\ mClaim' = sNew[n]
    /\ srv' = [srv EXCEPT ![n] = "idle"]
    /\ lock' = [lock EXCEPT ![n] = "free"]
    /\ UNCHANGED <<mMain, lClaim, lMain, sClaim, sMain, running, base, startLock, sNew, sLease, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

\* The local claim ref is written, the claim lock released, and claimShared
\* goes on to stillQueued.
ClaimLocal(n) ==
    /\ srv[n] = "writing"
    /\ lClaim' = [lClaim EXCEPT ![n] = sNew[n]]
    /\ \E c \in Tracked(sNew[n], sClaim[n]) : sClaim' = [sClaim EXCEPT ![n] = c]
    /\ lock' = [lock EXCEPT ![n] = "free"]
    /\ srv' = [srv EXCEPT ![n] = IF Mutant = "no-still-queued" THEN "idle" ELSE "checking"]
    /\ own' = [own EXCEPT ![n] = IF Mutant = "no-still-queued" THEN sNew[n] ELSE own[n]]
    /\ ownFlag' = [ownFlag EXCEPT ![n] = IF Mutant = "no-still-queued" THEN TRUE ELSE ownFlag[n]]
    /\ UNCHANGED <<mClaim, mMain, lMain, sMain, running, base, startLock, sNew, sLease, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

\* stillQueued fetches and reads the issue on the mirror's main and on main
\* here. Queued on both: the claim commit becomes the server's own. Otherwise it
\* is kept for ReleaseFinished, which waits for main on the mirror.
StillQueued(n) ==
    /\ srv[n] = "checking"
    /\ sClaim' = [sClaim EXCEPT ![n] = mClaim]
    /\ sMain' = [sMain EXCEPT ![n] = mMain]
    /\ IF State(mMain) = "queued" /\ State(lMain[n]) = "queued"
       THEN /\ own' = [own EXCEPT ![n] = lClaim[n]]
            /\ ownFlag' = [ownFlag EXCEPT ![n] = TRUE]
       ELSE UNCHANGED <<own, ownFlag>>
    /\ lClaim' = IF Mutant = "still-queued-gives-back" /\ ~(State(mMain) = "queued" /\ State(lMain[n]) = "queued")
                 THEN [lClaim EXCEPT ![n] = None] ELSE lClaim
    /\ srv' = [srv EXCEPT ![n] = "idle"]
    /\ UNCHANGED <<mClaim, mMain, lMain, running, base, lock, startLock, sNew, sLease, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

\* startJob: holding the start lock, not while claimShared runs, only on the
\* claim commit it checked, only from a main that has the mirror's.
Start(n) ==
    /\ (Mutant = "start-ignores-start-lock" \/ startLock[n] = "free")
    /\ srv[n] = "idle" /\ ~running[n]
    /\ Ours(lClaim[n], n)
    /\ (Mutant = "start-on-any-claim" \/ OwnClaim(n))
    /\ CaughtUp(n)
    /\ State(lMain[n]) = "queued"
    /\ running' = [running EXCEPT ![n] = TRUE]
    /\ base' = [base EXCEPT ![n] = Len(lMain[n])]
    /\ starts' = starts + 1
    /\ own' = [own EXCEPT ![n] = None]
    /\ ownFlag' = [ownFlag EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<mClaim, mMain, lClaim, lMain, sClaim, sMain, lock, startLock, srv, sNew, sLease, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, retries>>

\* The job ends with done (or is canceled or fails on its branch); finalize
\* merges jobs/<id> into main. MergeJob conflicts when main changed the issue
\* since the job branched.
End(n, k) ==
    /\ running[n]
    /\ running' = [running EXCEPT ![n] = FALSE]
    /\ IF Len(lMain[n]) = base[n]
       THEN /\ lMain' = [lMain EXCEPT ![n] = Append(lMain[n], Edit(k, n))]
            /\ nextEdit' = nextEdit + 1
            /\ UNCHANGED conflict
       ELSE /\ conflict' = TRUE /\ UNCHANGED <<lMain, nextEdit>>
    /\ UNCHANGED <<mClaim, mMain, lClaim, sClaim, sMain, base, lock, startLock, srv, sNew, sLease, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextId, starts, retries>>

(***************************************************************************)
(* syncShared: SyncMain, ReleaseFinishedClaims, SweepClaims.               *)
(***************************************************************************)

Fetch(n) ==
    /\ sClaim' = [sClaim EXCEPT ![n] = mClaim]
    /\ sMain' = [sMain EXCEPT ![n] = mMain]
    /\ UNCHANGED <<mClaim, mMain, lClaim, lMain, running, base, lock, startLock, srv, sNew, sLease, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

\* SyncMain after its fetch: fast-forward here, or push main here when it has
\* the mirror's. Mains that each changed the issue conflict.
SyncMain(n) ==
    LET r == sMain[n]
        l == lMain[n]
    IN
    /\ IF Prefix(l, r)
       THEN /\ lMain' = [lMain EXCEPT ![n] = r]
            /\ UNCHANGED <<mMain, sMain, conflict>>
       ELSE IF Prefix(r, l)
       THEN /\ IF Prefix(mMain, l)
               THEN /\ mMain' = l
                    /\ \E m \in Tracked(l, sMain[n]) : sMain' = [sMain EXCEPT ![n] = m]
               ELSE UNCHANGED <<mMain, sMain>>
            /\ UNCHANGED <<lMain, conflict>>
       ELSE /\ conflict' = TRUE
            /\ UNCHANGED <<lMain, mMain, sMain>>
    /\ UNCHANGED <<mClaim, lClaim, sClaim, running, base, lock, startLock, srv, sNew, sLease, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, starts, retries>>

\* ReleaseFinishedClaims: an issue no longer queued, or a queued one whose claim
\* is not the one the server took and checked to start it on, once main here is
\* on the mirror, and not while a command holds the start lock, since the command
\* may be acting on that claim. Only the local ref goes.
ReleaseFinished(n) ==
    /\ (Mutant = "release-during-command" \/ startLock[n] = "free")
    /\ lClaim[n] /= None /\ ~running[n]
    /\ State(lMain[n]) /= "queued" \/ (srv[n] = "idle" /\ ~OwnClaim(n))
    /\ (Mutant = "release-before-push" \/ Prefix(lMain[n], sMain[n]))
    /\ lClaim' = [lClaim EXCEPT ![n] = None]
    /\ UNCHANGED <<mClaim, mMain, lMain, sClaim, sMain, running, base, lock, startLock, srv, sNew, sLease, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

\* SweepClaims under the claim lock: a claim of this node on the mirror, as the
\* last fetch saw it, with no local ref, is deleted with a lease.
Sweep(n) ==
    /\ (Mutant = "sweep-without-lock" \/ lock[n] = "free")
    /\ Ours(sClaim[n], n) /\ lClaim[n] = None
    /\ mClaim = sClaim[n]
    /\ mClaim' = None
    /\ \E c \in Tracked(None, sClaim[n]) : sClaim' = [sClaim EXCEPT ![n] = c]
    /\ UNCHANGED <<mMain, lClaim, lMain, sMain, running, base, lock, startLock, srv, sNew, sLease, own, ownFlag, cli, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

(***************************************************************************)
(* norman stop and norman retry on node n of the issue with no job branch  *)
(* here (ops.Stop, ops.Retry, both through ops.underClaim): ClaimShared,    *)
(* FetchMirror again, catchUp, then the commit on main, all under the start *)
(* lock. A command that fails gives back a claim it took.                  *)
(***************************************************************************)

Wants(k, m) == IF k = "stop" THEN State(m) = "queued" ELSE State(m) = "canceled"

CliFetch(n, k) ==
    /\ WithCli
    /\ cli[n] = "idle" /\ ~running[n] /\ lock[n] = "free"
    /\ Wants(k, lMain[n])
    /\ k = "retry" => retries < MaxRetries
    /\ startLock[n] = "free"
    /\ cKind' = [cKind EXCEPT ![n] = k]
    /\ sClaim' = [sClaim EXCEPT ![n] = mClaim]
    /\ sMain' = [sMain EXCEPT ![n] = mMain]
    /\ cHeld' = [cHeld EXCEPT ![n] = Ours(lClaim[n], n)]
    /\ LET sl == [startLock EXCEPT ![n] = "cli"] IN
       IF k = "retry" /\ Mutant = "retry-without-claim"
       THEN /\ cli' = [cli EXCEPT ![n] = "claimed"]
            /\ UNCHANGED <<lock, cNew, cLease, nextId, startLock>>
       ELSE IF Ours(lClaim[n], n) /\ mClaim = lClaim[n]
       THEN /\ cli' = [cli EXCEPT ![n] = "claimed"]
            /\ startLock' = sl
            /\ UNCHANGED <<lock, cNew, cLease, nextId>>
       ELSE IF mClaim = None \/ (mClaim.n = n /\ lClaim[n] = None)
       THEN /\ nextId <= MaxIds
            /\ lock' = [lock EXCEPT ![n] = "cli"]
            /\ startLock' = sl
            /\ cli' = [cli EXCEPT ![n] = "pushing"]
            /\ cNew' = [cNew EXCEPT ![n] = [n |-> n, id |-> nextId]]
            /\ cLease' = [cLease EXCEPT ![n] = mClaim]
            /\ nextId' = nextId + 1
       ELSE UNCHANGED <<lock, cli, cNew, cLease, nextId, startLock>>   \* refused, held elsewhere
    /\ UNCHANGED <<mClaim, mMain, lClaim, lMain, running, base, srv, sNew, sLease, own, ownFlag, nextEdit, conflict, starts, retries>>

CliPush(n) ==
    /\ cli[n] = "pushing"
    /\ IF mClaim = cLease[n]
       THEN /\ mClaim' = cNew[n]
            /\ lClaim' = [lClaim EXCEPT ![n] = cNew[n]]
            /\ \E c \in Tracked(cNew[n], sClaim[n]) : sClaim' = [sClaim EXCEPT ![n] = c]
            /\ cli' = [cli EXCEPT ![n] = "claimed"]
            /\ UNCHANGED startLock
       ELSE /\ cli' = [cli EXCEPT ![n] = "idle"]
            /\ startLock' = [startLock EXCEPT ![n] = "free"]
            /\ UNCHANGED <<mClaim, lClaim, sClaim>>
    /\ lock' = [lock EXCEPT ![n] = "free"]
    /\ UNCHANGED <<mMain, lMain, sMain, running, base, srv, sNew, sLease, own, ownFlag, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

\* FetchMirror again now that the claim is ours, catchUp, then the commit:
\* issue.canceled for a stop of a queued issue, issue.retried for a retry of a
\* canceled one. Either may fail before it commits, and then a claim the command
\* took is given back in CliGiveBack. A command that fails after its commit,
\* such as a clean whose teardown fails, keeps the claim like one that succeeds.
CliCommit(n) ==
    /\ cli[n] = "claimed"
    /\ LET fresh == IF Mutant = "stop-catches-up-to-stale-main" THEN sMain[n] ELSE mMain
           ok == Prefix(fresh, lMain[n]) \/ Prefix(lMain[n], fresh)
           caught == IF Prefix(lMain[n], fresh) THEN fresh ELSE lMain[n]
           k == cKind[n]
       IN /\ IF ok /\ Wants(k, caught)
             THEN /\ lMain' = [lMain EXCEPT ![n] = Append(caught, Edit(IF k = "stop" THEN "cancel" ELSE "retry", n))]
                  /\ nextEdit' = nextEdit + 1
                  /\ retries' = IF k = "retry" THEN retries + 1 ELSE retries
                  /\ IF Mutant = "give-back-after-commit" /\ ~cHeld[n]
                     THEN /\ cli' = [cli EXCEPT ![n] = "givingback"]
                          /\ UNCHANGED startLock
                     ELSE /\ cli' = [cli EXCEPT ![n] = "idle"]
                          /\ startLock' = [startLock EXCEPT ![n] = "free"]
             ELSE /\ UNCHANGED <<lMain, nextEdit, retries>>
                  /\ IF cHeld[n]
                     THEN /\ cli' = [cli EXCEPT ![n] = "idle"]
                          /\ startLock' = [startLock EXCEPT ![n] = "free"]
                     ELSE /\ cli' = [cli EXCEPT ![n] = "givingback"]
                          /\ UNCHANGED startLock
          /\ sMain' = [sMain EXCEPT ![n] = fresh]
    /\ UNCHANGED <<mClaim, mMain, lClaim, sClaim, running, base, lock, srv, sNew, sLease, own, ownFlag, cKind, cNew, cLease, cHeld, nextId, conflict, starts>>

\* GiveBack, still under the start lock: the claim is deleted on the mirror with
\* a lease, best effort, and then here. A push that does not reach the mirror
\* leaves it to Sweep.
CliGiveBack(n) ==
    /\ cli[n] = "givingback"
    /\ \/ /\ mClaim = lClaim[n] /\ mClaim /= None
          /\ mClaim' = None
          /\ \E c \in Tracked(None, sClaim[n]) : sClaim' = [sClaim EXCEPT ![n] = c]
       \/ UNCHANGED <<mClaim, sClaim>>
    /\ lClaim' = [lClaim EXCEPT ![n] = None]
    /\ cli' = [cli EXCEPT ![n] = "idle"]
    /\ startLock' = [startLock EXCEPT ![n] = "free"]
    /\ UNCHANGED <<mMain, lMain, sMain, running, base, lock, srv, sNew, sLease, own, ownFlag, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

\* The command is killed after it took the claim and before its commit. The
\* claim stays, here and on the mirror, and the start lock goes with the process.
CliKilled(n) ==
    /\ cli[n] = "claimed"
    /\ cli' = [cli EXCEPT ![n] = "idle"]
    /\ startLock' = [startLock EXCEPT ![n] = "free"]
    /\ UNCHANGED <<mClaim, mMain, lClaim, lMain, sClaim, sMain, running, base, lock, srv, sNew, sLease, own, ownFlag, cKind, cNew, cLease, cHeld, nextId, nextEdit, conflict, starts, retries>>

Next ==
    \E n \in Nodes :
        \/ ClaimFetch(n) \/ ClaimPush(n) \/ ClaimPushNoAnswer(n) \/ ClaimLocal(n)
        \/ StillQueued(n) \/ Start(n)
        \/ End(n, "done") \/ End(n, "cancel")
        \/ Fetch(n) \/ SyncMain(n) \/ ReleaseFinished(n) \/ Sweep(n)
        \/ CliFetch(n, "stop") \/ CliFetch(n, "retry")
        \/ CliPush(n) \/ CliCommit(n) \/ CliGiveBack(n) \/ CliKilled(n)

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* What the protocol promises.                                             *)
(***************************************************************************)

\* The job never runs on two nodes at once.
NoDoubleRun == \A n, m \in Nodes : n /= m => ~(running[n] /\ running[m])

\* The job starts once, and once more after each retry at most.
StartedOncePerRun == starts <= retries + 1

\* No sync or MergeJob meets a conflict on the issue.
NoConflict == ~conflict

TypeOK ==
    /\ starts \in 0..(MaxRetries + 1) \/ starts > MaxRetries + 1
    /\ \A n \in Nodes : lock[n] \in {"free", "server", "cli"}
    /\ \A n \in Nodes : startLock[n] \in {"free", "cli"}
=============================================================================
