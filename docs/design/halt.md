# Halt and resume (WI-36)

Implements SEC-6, v1 phase: only a current admin can halt or resume the installation; a halt fences queued loop work, agent
sessions and, through a hook for WI-18, merges; a resume binds to the exact halt revision; and a command from a non-admin, a
revoked admin, a replay, a stale or wrong-state command, one in the wrong place, an edited comment or an app-posted one is
denied and audited. The code is `internal/halt`, with changes in `internal/store`, `internal/loop`, `internal/runtime`,
`internal/quota`, `internal/install` and `cmd/factory`.

GitHub is the only v1 UI, so the commands are comments on one issue, the **control issue** named by the install config
(`halt.controlIssue`, see `install.md`): `/lightsout halt <revision>` and `/lightsout resume <revision>`. The factory keeps a
notice on that issue that shows the state and the exact next command.

## State

One store row per installation, kind `halt`, ID and Repo both the install ID. The payload (schema version 1, decoded with
`encoding/json/v2`, unknown or duplicate members are `ErrState`):

```
{"v":1, "epoch":"<64 hex>", "generation":n, "halted":bool, "by":"<forge>:<id>", "decision":"<decision ID>", "at":"<time>",
 "installRevision":"<hex>", "notice":{"revision":"<hex>"|"", "comment":"<id>"|""}}
```

- `epoch` is 32 random bytes from the injected `io.Reader`, fixed when the row is created. `generation` counts transitions:
  odd means halted. `Load` checks the invariants and fails closed (`ErrState`): `halted` equals an odd generation, the row's
  `CurrentRevision` equals `Revision(installID, epoch, generation)`, and ID equals Repo equals the install ID. A missing row is
  `ErrNoState`.
- `Revision` is the SHA-256 of `"lightsout/halt-state/v1\n"`, then `field(installID)`, `field(epoch)`, `field(u64be(generation))`
  (`field` is an 8-byte big-endian length and the bytes), as lowercase hex. It is the row's `CurrentRevision`, so the store's
  compare-and-swap on the version and the revision is the only serialization a transition needs.
- A transition writes generation+1 with the new `CurrentRevision` and `ApprovedRevision` = the revision the grant was for.
  `by` is `<forge>:<id>` of the admin (never the login).

## Commands

`halt.Service.HandleIssueCommand` handles both verbs (`Verbs()` returns them as `IssueVerb`s with `Control: true`). It is
called by the router after the parse, the rate limit and the re-read, and does, in this order:

1. Reads the **current** install config and fails closed with a plain error (retried) if it is nil, has no revision, or is not
   this installation's (ID and forge). Roles are therefore resolved against the config of the moment: an admin removed in
   install revision 2 cannot act after revision 2 becomes current (SEC-10, NFR-5).
2. Builds an authorizer from that config (`authz.New(cfg.AuthzConfig(), cfg.RoleSource(), Denials, Now)`), per execution.
3. Maps the decision's location to the installation **only if** the comment is on the control issue: the comment's, the
   issue's and the delivery's repo are all the control repo, the comment's and the issue's numbers are the control number, and
   the issue is not a pull request. Anything else keeps its repository location and `Authorize` denies it `wrong-place`.
4. Returns the function for the loop's transaction. It loads the state and computes `fits`: a halt while running or a resume while
   halted. If it fits, the target revision is the row's current revision. If it does not, the target revision is
   `unreachableRevision(installID, d.Revision)`, a domain-separated digest that never equals the claimed one, so `Authorize`
   denies it as `stale` whoever sent it, and the denial is audited. `Authorize` runs in the transaction (replay protection by
   `Consume`, the grant in the decision chain). Only a grant writes, and the write is `Put(row, version, rev)`: two commands
   that both fit lose to one compare-and-swap, the loser rolls back with its grant and is denied `stale` on its retry.

Every denial path is audited by `Authorize` on the denial chain, for admins and non-admins alike (the reason is never in the
reply or the log). The router returns the single `refused` reply.

## Fences

- **Loop work.** `halt.Gate` is the `loop.Fence` and the quota `Fence`. `Halted(ctx, tx)` reads the state in the loop's own
  transaction, with `Txn.GetForShare` (`SELECT ... FOR SHARE` on PostgreSQL), so the halt row stays share-locked until that
  transaction ends; `HaltedNow` reads in a transaction of its own; `Check` returns `ErrHalted` or the read's error.
  The halt transition takes the same row first with `Txn.GetForUpdate`, before `Authorize` writes anything, so both sides
  lock in one order (a deadlock still maps to `store.ErrRetry`). The guarantee: once a halt commits, no fenced
  transaction that read "running" is still open, because the halt waited for it; a fenced transaction that starts later
  reads "halted". The memory store runs one transaction at a time, which gives the same guarantee. See `state.md`
  (Halt fence) for what the router and events do with it. A deferral is written with `Txn.Defer`, which does not count an
  attempt, so a halt of any length neither dead-letters work nor leaves it one failure from `max-attempts`.
- **Holdout outcomes.** `holdout.Store.RecordOutcome` calls `Gate.HaltedShared` through the holdout write transaction's
  rows (the halt row only), which gives the same barrier as loop work: a halt commits either before the read, and the
  record is refused, or after the record commits. The in-memory backend falls back to `HaltedNow` (test only).
- **Sessions.** `Session.Halt` stops with the reason `halted`. `quota.Scheduler` refuses to start a session while halted,
  checks again after the launch, and its `Fence` halts the sessions it owns (`quota.md`). `halt.Service.FenceTask` (every
  `FenceEvery`, default 2 s) calls every `Fencer` while the state is halted. It reads the store only (no forge call), so a
  slow forge cannot delay it.
- **Merges.** A hook for WI-18: its merge dequeue and merge call must call `Gate.Check` (or be a `Fencer`) and not merge while it
  returns an error. Nothing merges in v1 today, so there is nothing to wire yet.

## The notice

`Service.Task` runs every `WatchEvery` (default 5 s), and that cadence reads the store only. A state that moved is posted at once,
with no forge read. The forge read that checks the recorded notice (`GetComment`, a REST and a GraphQL call on GitHub) runs at most
once per `NoticeCheckEvery` (default 5 min, by the injected clock), counted from the last post or check and kept on the service, so
a deleted, edited or foreign notice is re-posted within that time. The task creates the row if it is missing (`Ensure`: `Put` with expect 0, a conflict
means another factory won), then makes sure the control issue carries the factory's notice of the current state. The body is a
deterministic render: the marker line `<!-- lightsout:halt <revision> -->`, running or halted and the generation, who made the last
transition (`<forge>:<id>`), and the exact next command in a fenced code block. It is multi-line, so the command grammar never
reads it as a command. It is posted when the recorded notice is not for the current revision, or when `GetComment` says it is gone,
or its author is not the factory, or it was edited, or its body differs from the render. The notice is recorded in the same row
(`notice`) by a compare-and-swap on the version and the revision the render read: if a transition committed meanwhile, the record
conflicts and the next tick posts the new state's notice (the stale comment stays on the issue, harmless, since its command
names a revision that no longer fits). A forge error other than not-found is logged by type and retried on the next tick, so an
outage cannot post duplicates.

## Decisions and rejected alternatives

- **A revision derived from a random epoch and a generation** (accepted). A resume binds to the exact halt: halt 1, resume, halt 2,
  then a resume naming halt 1 is stale. The epoch is random, so the revision of the next state cannot be computed from public
  data, and a row recreated after a database loss starts a sequence no earlier command matches.
- **A fixed halt revision** (rejected). A constant (`"halt"` hashed once, say) would make every halt command and every resume
  valid forever: a replay of an old approved resume would resume any later halt, and the audit trail could not say which halt a
  resume ended.
- **`controlIssue` as a `serve` flag** (rejected). The flags are not a stable interface until WI-40, and a flag is not
  reviewed, revisioned or activated like the install config. The install config is also where the admins are, so the place
  and the people change together and are audited together. A config that names no control issue is still valid for every
  other command; `serve` alone refuses it.
- **A separate notice row** (rejected). Two rows would need a cross-row atomic step to keep the notice and the state together.
  One row with a compare-and-swap is enough: a stale notice record loses the swap.
- **Out-of-state commands are denied through authz, not special-cased** (accepted). Aiming a command that does not fit at an
  unreachable revision makes it flow through the one `Authorize` path, so it is audited like every other denial, and an admin's
  and a non-admin's look the same in the denial chain's reason (`stale`) rather than the first leaking "you are an admin".
- **Fail closed everywhere.** A missing or corrupt row, an install config that is not this installation's, an unreadable fence:
  all defer or retry and never act or resume.

## Merges (WI-18)

The merge queue merges a pull request when the required `lightsout/verify` check on its merge group candidate is a success from
the factory's App, so the factory stops merges by making that check fail. `verify.RevokeHalted` is a periodic task, not a
`halt.Fencer`, that does this while the installation is halted: for every member of an active group that has an intent or a
published pass and has not merged, it writes a failure ("halted") on the candidate if the latest verify check is not one
already, and records the pass revoked in a store transaction. A revocation only tightens, so it is the one forge write allowed
while halted. It never writes a success and never calls `Enqueue` or `Dequeue` (dequeuing would reorder the queue). The
task is paced by the halt revision: every `RevokeEvery` tick sweeps for a 2-minute grace after the halt (and after any sweep that wrote), then a settled halt is swept once a minute, a rate limit waits out its retry-after and other forge errors back off to a minute. The
residual window is a merge the forge performs between the halt and the next tick (`RevokeEvery`, as the fence's period, up to a minute once settled) and a
success a publish already in flight writes after the halt, which the next tick undoes. A resume re-queues factory pull requests
(the orchestrator enqueues them again once their plan says they are ready); whether human pull requests are queued again is
WI-18e. See `verify.md`.

**Known window (SEC-6, awaiting an owner decision, WI-18u, [#145](https://github.com/elliott-davis/lightsout/issues/145)).** After a
halt a merge can still happen for up to one `RevokeEvery` tick, plus a publish already in flight. GitHub's merge queue cannot
be stopped atomically, a `Dequeue` would need WI-12g's token and would not close the window (a group the queue has locked may
still merge), and `RevokeHalted` deliberately never dequeues. Whether a halt should dequeue, and whether this window is
acceptable, is the owner's decision. `factory serve` runs it as the `verify-revoke-halted` task (WI-18a).

## Known windows

- holdout `Open`/`OpenPinned` and `RecordOutcome` are fenced store-side (WI-24ck, WI-24cka): a halt waits for an
  in-flight Open, and an Open after the halt opens nothing. An Open that committed before the halt still runs until the
  pool's fence cancels it, and the runner then releases it fenced.
- A halt takes effect when its comment has been delivered, re-read and committed by the loop. A fenced transaction that
  read "running" commits before the halt does (the halt waits for it), so none commits after it. A forge write a handler
  started before the halt (a comment or a push already in flight) is not recalled. The loop has no priority lane, so a
  halt behind a backlog waits its turn.
- A session is stopped by the next fence tick (`FenceEvery`) after the halt, plus the runtime's stop time, until the scheduler is
  wired into `serve` (WI-31, WI-33a): serve passes no `Fencers` today and runs no scheduler.
- The fence task fails closed on a state that is definitively bad (a missing row or a corrupt one, `ErrNoState` or
  `ErrState`): it calls the fencers and returns the error. A read that fails for another reason is unknown, so it does not
  fence (an outage is not a halt) and is retried on the next tick.
- The notice posted just before a transition is orphaned (see above). A notice is also re-posted when the control issue
  in the install config moves: it must be on the configured repository and issue.
- The notice task reads the install config under the same check as a command (not nil, has a revision, this
  installation's ID and forge) and posts nothing otherwise.
- The router's per-principal limit still applies to halt and resume. The repository bucket is skipped only for a comment
  on the control issue (`IssueVerb.Exempt`, which the service answers from the current install config; a config that cannot be read is an
  error, not "not exempt": the router returns it as a plain retryable failure before any charge, slot or read, so an
  outage cannot get a halt refused or deferred); on any other issue or repository a flood of principals drains it like any command. Control verbs are still
  never fenced.

## Tests

- Revision: a pinned golden recomputed from the written-out encoding; different by install, epoch and generation; bad inputs;
  `unreachableRevision` never equals the claimed revision or any state's.
- State and gate: missing is `ErrNoState`; corrupt payload, unknown or duplicate members, bad parity, wrong revision and a short
  epoch are `ErrState`; halted is `ErrHalted`.
- Commands (real router, events and loop over the forge fake and the real store): admin halts and resumes with one grant per
  transition; non-admin; revoked admin across install revisions; replay after the resume and a same-state replay (`Consume`);
  a resume naming an earlier halt; out-of-state commands from an admin and a non-admin; another issue, another repo, a transferred
  issue and pull requests on the control repo and elsewhere; edited, via-app and app-authored comments; install mismatch fails
  closed and recovers; concurrent halts (in memory, and on PostgreSQL with `LIGHTSOUT_TEST_POSTGRES_URL`) produce exactly one grant.
- Tasks: one notice per generation, re-post after a delete, an edit or a foreign author, a failed post is retried, an unreadable
  notice is not duplicated, no control issue, a transition while posting; the fence task fences only while halted, makes no
  forge call and is independent of a hung forge read.
- Loop and quota: halted re-reads and commands have no side effects and do not count attempts; a halt after the pre-check rolls
  back; an unreadable fence defers; control verbs run while halted, skip the repo bucket and receive pull request comments;
  a start refused while halted, a start that races a halt leaves no session (audited `halted`), the fence stops owned sessions
  and retries a failed halt.
- `serve` refuses to start without a control issue, with one outside `--repository`, or one that is missing or a pull request.

## Open items

- The merge fence: verify's writes of a success and of a queue entry read the halt state; `RevokeHalted` is wired into `serve` (WI-18a) and never dequeues (see "Merges"). The verify verbs (`approve-lights-on`, `approve-path-exception`) are held back by the WI-36c blocker below: serve registers none of them.
- Session fence wiring and reconciliation of sessions that outlive a restart: WI-31 and WI-33a add the quota scheduler to
  `Fencers`. After a restart, sessions of the previous process are not in any scheduler's owned set until WI-28b reaps orphans.
- Intake fence and the control-issue skip: intake's own reads are fenced only through the loop's re-read today. When intake is
  wired into `serve`, it should skip the control issue's subject so the notice comments do not wake issue re-reads.
- An admin CLI or API fallback for a halt when GitHub is unavailable (the API is OpenAPI-first, so it needs a spec change first).
- **Blocker before any non-control verb is wired into `serve`** (WI-19 issue verbs, WI-11b and WI-18 activation): halted
  command comments must stop polling the forge. Comment subjects are exempt from the loop's pre-read fence, so each halted
  command is re-read with `GetComment` every `FenceRecheck` (30 s) until resume. Settle them with a `halted` refusal, or park
  them and re-arm on resume. A test must show that `GetComment` calls do not grow with time x N while halted.
- Limiter `MaxBuckets` saturation: when the principal limiter's bucket table is full, a principal with no bucket is refused,
  which can include an admin. A control verb should have a reserved allowance.
- #104.
