# Quotas and CI rate limits (WI-33)

Implements COST-2 (a team's concurrent agent sessions and gate-of-record CI runs, with a FIFO queue) and COST-3 (CI
triggers per factory change per hour). The code is `internal/quota`. There is no HTTP API in this item.

## Charging rule

`ChargeFor(quotas, repo)` is the one place that decides who pays.

- A repo listed under a team's `repos` in the install file is charged to that team, at that team's limits.
- Any other repo is its own team, keyed `_repo:<hex sha256 of the repo ID>`, at the `defaultTeam` limits.

The default is per team, not one pool for all unlisted repos: a pool shared by every unlisted repo would let one busy repo
starve the rest, and a limit that every repo shares is not a per-team limit. The `_repo:` prefix cannot start a `teamId`
(those start with a lower-case letter), so a repo team never collides with a configured one. A CODEOWNERS or path
resolver for monorepos replaces `ChargeFor` later; nothing else in the package knows how a team is chosen. A repo moved
between teams in the install file takes effect on the next call, and a holder keeps the slot it has (lowering a limit or
moving a repo never evicts).

## Rows

Both kinds are store rows (`quota`, `ci-rate`), schema version 1, changed only by compare-and-swap. Payloads are
strictly decoded (unknown fields refused); a row that fails its checks is `ErrCorrupt`.

- `quota`, ID and Repo are the team key: `{"seq":n,"holders":[{"r","k","g","since","exp"}],"queue":[{"r","k","enq","seen"}]}`.
  `r` is `agent-session` or `ci-run`. `k` is the request ID (`^[A-Za-z0-9._:-]{1,128}$`) of a session, or the 64 hex digits
  of a CI run. `g` is the ledger's `seq` when the slot was granted: the fencing generation.
- `ci-rate`, ID `ci:<64 hex>`, Repo is the repo: `{"seq":n,"triggers":[{"id","at"}],"team":"","g":0,"live":0}`. The ID is
  `sha256(uvarint(len(repo)) || repo || change)`, so field boundaries cannot shift. The same 64 hex digits are the key of
  the change's slot in its team ledger.
- `quota`, ID `_req:<64 hex>` (`sha256(request ID)`): the request index, `{"team":"","g":0,"exp":"..."}`. It names the team
  slot a session request holds, so one request ID cannot hold slots on two teams, even after an install change moved its
  repo, and even across factory instances. It is never decoded as a team ledger (its own strict decode). `AcquireSession`
  locks and reads it with the team row; if it names another team with `exp > now`, the acquire is `ErrHeldElsewhere` (an
  `ErrInUse`) and writes nothing. A grant writes it; `Renew` first checks that it names exactly the grant's team and generation, and is `ErrLeaseLost`
  (writing nothing) if it is cleared or names another team or generation, and only then extends the holder and `exp` together; `Release` clears it only when team and `g`
  match. A cleared entry stays as a small tombstone (about 100 bytes). `AcquireSession` accepts a holder the team row
  already lists only if the index names it (same team and generation); otherwise the holder lost its authority, and the acquire
  is `ErrHeldElsewhere` without writing the index. That holder lapses at its `exp`, its owner's next `Renew` is
  `ErrLeaseLost`, and a later acquire grants a new generation.

Times are RFC3339Nano UTC. No field needs escaping: every string is in a closed ASCII set. Size: team keys are at most 193
bytes, limits are at most 1000 (so at most 1000 holders per resource), queues at most 512 per resource. The worst row is
about 650 KB against the store's 1 MiB cap, and a test builds it and writes it on both stores.

A row is rejected as corrupt for: a version other than 1, an unknown resource, a key outside its set, a malformed team
value, a duplicate holder or waiter, a key that is both holder and waiter, and a generation or trigger ID above `seq`.

## Leases, fencing, queue

- A session holds its slot for `SessionLease` (3m), renewed at a third of that by its owner. A CI run holds it for
  `CIRunLease` (6h).
- A holder is live while `exp > now`. `Renew` and `Release` apply only to the holder with the matching generation, so a
  holder whose lease ran out, and whose slot another request took, cannot renew or release the new holder (`ErrLeaseLost`
  on renew, no-op on release).
- The queue is FIFO per resource. A request is granted when its place is within the free slots: the head waits for a
  slot, and a later request cannot overtake it. Asking again refreshes `seen`; a waiter not seen for `QueueTTL` (60s, at
  least three poll intervals) loses its place. `WithdrawSession` and `WithdrawCIRun` leave the queue at once. A queue is
  bounded (`MaxWaiters`, 512 per resource); a full queue answers `QueuedError{Full: true}` and enqueues nothing.
- A queued answer is a value returned after a successful commit: the waiter is stored. `RetryAfter` is the poll interval.
- Time comes from the factory's clock. The ledger assumes the factories that share a store keep NTP-synchronized clocks.
  Clock skew between factories sharing a store must stay under `SessionLease/3`: a holder is live to one factory while
  another already reads its lease as lapsed. The owner closes that gap by stopping a session whose renewals failed
  before its lease can lapse (see Scheduler). A trigger dated in the future by a fast clock is kept and counted, so skew cannot shed the rate count.

## CI

CI is keyed per change, not per push. The first trigger of a change takes a slot on its team; later triggers of the same
change share that slot (`live` counts the triggers that still hold it) and extend its lease. A change keeps its slot on
the team that granted it even if its repo is charged to another team later.

`ChargeCIRun` checks in this order: the hourly rate, then the slot. A rate-limited call writes nothing and takes no queue
place. A queued call is not counted. A granted call records a trigger and writes the team row, then the `ci-rate` row, in
one transaction (always in that order).

`RefundCIRun` removes the trigger and takes one off `live`; at zero it releases the slot. A refund of a trigger that is not
in the window is a no-op, which makes it idempotent and safe when two charges share an instant (each has its own trigger ID).

Interim gap (COST-2): later pushes of the same change share one slot (`live` goes up), and with no run-completion
signal one change can have up to `ciRunsPerPRPerHour` gate-of-record runs in flight on one CI-run slot. Per-run slot
accounting needs `ReleaseCIRun` (WI-18); WI-30 must not route agent pushes through `CIPusher` before WI-18 lands.

`CIPusher` wraps a `forge.BranchPusher`. It refunds when `forge.IsPushRefusal(err)` is true: the push caused no ref
transition (`ErrConflict`, `ErrForbidden`, `ErrInvalid`, `ErrTooLarge`, `ErrSymlink`, `ErrNotFound`, `ErrUnsupported`, as one
chain). A joined error, an `*forge.UnresolvedPushError`, a context error and any other failure are not refusals and keep both
charges: the push may have reached the forge and started CI, so the limit fails closed. The trade-off is that an ambiguous
failure holds a CI-run slot until `CIRunLease` (6h) ends, and that is accepted until WI-18 can release it.

When the refund itself fails, `Push` returns a `*RefundFailedError{Push, Refund}`. It unwraps to the push's refusal only, so
`IsPushRefusal` is still true for it, and the charge stays until its lease ends.

## Scheduler

`Scheduler` owns the sessions it starts. `Start` validates the request (`StartRequest.Validate`, no quota call on an
invalid request), takes a session slot, launches, and hands the session to an owner goroutine. A request ID
that already holds a slot, on any team (the request index row), is `ErrInUse`: nothing is launched and nothing is released, so the first session is
undisturbed.

Each new grant gets a lease keeper, which renews the lease from the grant until the owner releases the slot, including
during the launch, so a slow launch keeps its slot. The keeper has a renewer, which calls `Renew` every `SessionLease/3`
after a success and every `SessionLease/12` after a failed attempt (any error but `ErrLeaseLost`, including an attempt the
watchdog abandoned), so several retries fit before the margin. The renewer attempts before it trips: it trips only when
a failed attempt ends at or past the margin. After a trip it keeps retrying on the short interval until `Expires`, so a
store that recovers keeps the slot while the stop is still being retried; it calls `lost` only on `ErrLeaseLost` or once
`now >= Expires`. Each attempt is abandoned at the margin, so a hung `Renew` cannot hold it. The keeper also has a watchdog, which sleeps until
`Expires - SessionLease/3` (the skew and stop margin) and trips the keeper if the grant was not renewed past it. A lost
lease (`ErrLeaseLost`) trips it too. Tripping cancels the lease context, which cancels the launch in flight and the
owner's event pump, and logs `quota_lease_expiring` (with the last renew error) or `quota_lease_lost`. So at `Expires -
SessionLease/3` the owner cancels the pump and begins the stop, whether or not a `Renew` is still in flight. The keeper
goes from `Start` to the owner with the session, so renewal never pauses between launch and adoption, and it goes on
while a stop is retried.

The owner pumps events and, on the pump's end, retries `Stop` with backoff until the runtime confirms; only then does
it end the keeper and release the slot. The stop begins at the margin, which leaves the skew's worth of time before the
ledger can hand the slot to someone else; that is not a guarantee. A stop the runtime never confirms can still outlive
the lease: the slot then lapses, and the owner logs `session_stop_abandoned` (with the stop error) and returns the error
from `Running.Err`. If the pump ends because the caller of `Start` is gone before the hand-off, the session is still
handed to an owner that stops it with backoff and releases after the confirmed stop; `Start` returns the original
cause. Only at shutdown does it fall back to a bounded, immediate stop. `Start` returns errors and does not log them;
the owner logs, because it has no caller, and a failed release is logged (`quota_release_failed`) and joined into
`Running.Err`.

`Run` tracks in-flight `Start` calls: when its context ends it waits for every `Start` to return (each either handed its
session to an owner or stopped and released it) and then for every owner. A launch in flight is cancelled at shutdown (the
launch context ends when `Run` closes, besides ending with the caller's context and the lease), so a hanging runtime call
cannot block `Run`; the launch-failure path then stops the keeper and releases the slot. Because of that, so no goroutine outlives `Run`. `Running` does
not expose the `runtime.Session`; callers cannot pump or stop it behind the owner.

## Halt (WI-36, SEC-6)

`SchedulerDeps.Fence` (required; `HaltedNow(ctx) (bool, error)`) is satisfied by the halt package's gate, which this
package does not import, and tells a halt from an unreadable state. `Start` checks it after `Validate` and before
`AcquireSession`: a halted installation, or one whose state cannot be read, takes no slot and launches nothing (`ErrHalted`
or the read's error, wrapped). After a successful launch, `Start` reads again, on a context detached from the caller's
(`context.WithoutCancel`, bounded by a short timeout), because a halt can commit while the launch runs and a caller the
launcher cancelled must not look like a halt. If it says halted, `Start` calls `Session.Halt` (best effort; the stop is
audited with the reason `halted`, never `cancelled`), marks the `Running` halted and stopped, and hands it to the owner,
so the owner retries the stop with backoff and releases the slot after the runtime confirmed it; `Start` returns no session
and an error wrapping `ErrHalted`. If the read fails, it is the ordinary fail-closed stop: the session is stopped and
handed to the owner with a wrapped cause, but `Halt` is not called and the reason is not "halted" (AGT-6). No watcher tick
is needed for either path.

`Scheduler.Fence(ctx)` (the `halt.Fencer` method; the scheduler keeps the sessions it owns in a set under its mutex, added by
`Start` before the hand-off, so a fence tick right after `Start` returns reaches it, and removed just before `done` closes) halts every owned session not yet halted, concurrently: `Session.Halt`, which on
success marks the session halted, and then always `Running.Stop`, so a failed halt is still stopped by the owner and tried again by
the next call. It returns the joined halt errors, nil with nothing owned. The wiring into `serve` is WI-31 / WI-33a.

## Isolation of failures

A corrupt row fails only calls on that team or that change. Readers-first version bumps: a change to a payload version
must first ship a reader that accepts both versions, then the writer; the strict decode refuses a version it does not know.

## Why CAS rows, not dedicated tables

The ledger is small (one row per team), every change is a read-modify-write of one or two rows, and the store's
compare-and-swap on `Put` already gives atomicity across factory instances without a new table or migration. The in-process
stripe locks only avoid conflicts between goroutines of one instance. Re-evaluate at NFR-10 scale: if one team's row
becomes a contention hot spot, move holders to their own table keyed by (team, resource, key).

## Open items

- Serve and WI-31 wiring (including adding the scheduler to the halt service's `Fencers`). The attempt-accounting concern of
  WI-10i (#29) is settled by `Txn.Defer` (WI-36): a `Deferred` retry no longer counts an attempt.
- `ReleaseCIRun`, fenced by the pushed head SHA (WI-18).
- A `merge_group` CI slot taken at `MergeQueue.Enqueue` (WI-12g, WI-18).
- WI-30 routes agent pushes through `CIPusher`. It must not land before WI-18: per-change sharing of a CI-run slot is an
  interim COST-2 gap (one change can have up to `ciRunsPerPRPerHour` runs in flight on one slot) until WI-18 adds
  `ReleaseCIRun` (fenced by head SHA) and per-run slot accounting.
- Wake-on-release: a queued request learns of a free slot only when it asks again.
- No audit entries for queue and rate decisions (COST-5).
- Drain-before-stop (#101).
- Ready-PR selection (INT-14, #71).
- Monorepo charging by owning team (a user question).
- Restart semantics and WI-28b orphan reaping: sessions of a restarted factory still hold their slots until the lease ends.
