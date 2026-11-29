# Circuit breaker (WI-34)

Implements COST-4 (stop and escalate a change whose agent fails the same gate of record N times in a row) and COST-7 (stop
and escalate after K iterations with no newly passing gate, or once the feature's spend passes F times its plan estimate).
The code is `internal/breaker`. N, K and F are the install timers `sameGateFailures` (required), `noProgressIterations`
(default 5) and `spendOverEstimateFactor` (default 5), read fresh from the install source on every call.

## Scope

It is a library: no HTTP API, and nothing in production calls it. COST-4 and COST-7 are therefore only partly met until the
consumers below are wired. Nothing here decides *how* a change is stopped or the owner paged; the `Stopper` and `Pager`
ports do, and are idempotent by key.

## COST-4: same-gate failures

The breaker counts per mandatory gate, keyed by `GateKey` (producer, workflow, check: **not** the pinned revision, so a
re-pinned gate keeps its streak).

- A failure is an obligation that is `Blocked` with reason `failed`. It counts once per **execution**, identified by the
  triple (RunID, RunAttempt, JobID) that `gate.judge` sets. `execKey` is a 128-bit SHA-256 digest of the length-prefixed
  triple, so it is a bounded printable string. A failure with a missing, over-long or non-printable part cannot be told
  from a replay and is not counted.
- **Head order.** The caller supplies `Observation.HeadSeq` (at least 1): a per-change monotonic head generation that it
  raises on every head change, including a force-push back to an earlier commit. It must advance only when the change's
  head changes, so it is a dedicated head-generation counter, never a general row version such as the Verify PR row, which is
  rewritten on approvals, member updates and check publishing. A higher number than the stored one is a new head, even for a commit seen before. The same number with the same
  commit is the same head. The same number with another commit is `ErrInvalid` and nothing changes. A decision is **current**
  when it is for the head after any move. A lower number is stale, and an `error` aggregate is never current (at a higher number it
  still moves the head, as any new head does, but it never settles it; the same-number-other-commit check still applies). A
  non-current decision does not settle the head, count it as settled or detect flakes. Its terminal **failures** are still folded into the gate streaks (those
  with a full execution identity), because an execution is a real gate result whatever order it arrives in. Its **passes are
  ignored entirely**: they do not set `Passed`, progress or the no-progress count, `LastPassAt`/`LastPassKey`, and do not drop
  failures. A stale or untrusted snapshot cannot credit progress or hide a streak.
- **Streak.** Each gate keeps `LastPassAt`/`LastPassKey` (the latest effective pass), `Fails`, the failed executions counted
  since then, each with its key and completion time (`gate.ObligationResult.Completed`), and `Cleared`. The streak is
  `len(Fails)`. Failures are never cleared by a head change, only by a pass. Every execution time is clamped to the factory
  clock (`min(completed, now)`), so a pass dated in the future cannot hide later failures. A failure dated in the future is stored undated, so its key survives a pass in `Cleared`. A replayed failure on a current decision still sets `FailSeq` for flake detection. Trip limits and the spend factor are stored capped at 1,000,000, so a trip is always committable (the comparison uses the real values).
  - A failure is ignored when its key is already in `Fails` or `Cleared`, or when it is dated and strictly before
    `LastPassAt` (on a tie the failure wins). An undated failure is stored at the latest time the gate knows, marked
    `Undated`, so only a strictly later pass clears it.
  - When a pass drops an undated failure, its key moves to `Cleared`, so a redelivery of it is still a replay (it has no time
    of its own to compare with the pass). Dropped dated failures are not kept: a redelivery is older than the pass and filtered.
  - A pass is ignored when its key equals `LastPassKey` or its time is at or before `LastPassAt`. Otherwise it sets
    `LastPassAt` and `LastPassKey` and drops the failures strictly before it. A replayed or late pass cannot reset a streak.
  - The time filter applies to streaks only. Flake detection still sees a late same-head failure.
  - Only terminal verdicts are folded: a pass, and a failure. A pending, missing, not-run, unpinned or incomplete result
    neither counts nor resets, and advisory gates are ignored. A decision whose aggregate is pending is folded (its terminal
    verdicts count).
- **Capacity.** At most 1024 failure keys are stored across all gates, `Cleared` keys included (`maxTotalFails`), and at most
  256 gates, chosen so that a maximal state encodes under `store.MaxPayloadBytes` (proved by a test). Evidence is never
  evicted. A failure that would pass the key cap is not stored, and a gate whose key does not fit in the gate list is skipped
  (an invalid key is still `ErrInvalid`); in either case the rest of the decision is still folded, the spend check still runs
  in the same call, and the change trips with the reason `state-capacity`, which fails closed. A flood of new gate keys cannot
  stop an existing gate's failure from being counted.
- **Flakes.** A gate that both passed and failed on the **current head generation** is a flake: `PassSeq`, `FailSeq` and
  `FlakeSeq` are head generations (not commits), set only by current decisions. A flake is counted when `PassSeq == FailSeq ==
  HeadSeq` and `FlakeSeq != HeadSeq`, so once per generation (a force-push back to a seen commit is a new generation). `Flakes`
  goes up, a `breaker-gate-flake` record is audited with the decision's head in `head`, and the failure still counts toward the
  streak. A stale or error decision, and a replay of an older head's results, cannot flake.

## COST-7: no progress and spend

- **No progress.** A head **settles** when the decision is current, its aggregate is pass or blocked, it has at least one
  mandatory gate, every mandatory gate is either passed or blocked as `failed` or `not-run` (a `missing`, `incomplete`,
  `ambiguous` or pending gate may still change), and its reasons do not hold `unattributed-running` (a running record that
  could not be attributed might still turn into a newer verdict). A head counts as an iteration at most once:
  - when a current decision settles it, it adds one only if no gate newly passed on it and at least one mandatory gate is not
    a pass. A head whose first settling decision was green is not counted then, but a later current settling decision of the
    same head that is not green counts it (a red rerun after a green one). The head is counted at most once (`HeadCounted`);
    `HeadGreen` records whether the latest settling decision was green. A head
    where every gate passes but the aggregate is blocked by a change-level reason (a policy conflict) adds nothing, and a head
    whose aggregate is pass never does;
  - when it is **superseded** by a higher head without progress, not yet counted and not last settled green, it adds one at that moment (an agent
    that pushes before Verify settles cannot dodge the rule). A head that made progress, or already counted, adds nothing when
    superseded. The observation that supersedes the Kth head is the one that trips, and the
    threshold is checked at that moment, before the new decision's obligations are folded, so the new head's first passes cannot
    reset the count.

  "Newly passing" means the first pass of a gate in the change's life (by a current decision), so a regained pass is not
  progress. A newly passing gate resets the count to 0, even after its head settled.
- **Spend.** The feature's total (`runrecord.Totals.All`, failed attempts included) is compared with the plan estimate: a
  dimension is over when actual > estimate x F, with checked arithmetic (a product that would overflow is never exceeded; CI
  compares seconds against minutes x 60 x F). An estimate of 0 is real: any use is over. The rule runs on every `Observe`,
  whatever the decision's disposition, and on `Check`. With no standing plan (`ErrStaleDraft`, a nil plan, not standing) the
  check is skipped and logged as `breaker_spend_skipped`. The plan must be the change's own: the plan's repository is the
  change's, and a binding has the change's plan pull request, number **and node ID**; if no binding names the change at all it
  is `ErrNotBound` (the decision is folded first, as below). A plan that **contradicts** the change's identity is different:
  whenever the plan is readable (standing or not), if its repository is not the change's, or any binding has the change's plan
  pull request, number or node ID but not all three, the call returns `ErrInvalid` ("identity contradicts plan binding")
  before the transaction. Nothing is folded, no row or audit record is written, and the `Stopper` and `Pager` are not called (a
  decision for another change must not move this one's counters or create a row for it). A row that already tripped is still
  settled first.
- **Limits are read fresh.** `Check` (and so `Allow`) also tests the stored counters against the limits it just read, without
  incrementing anything, so lowering N or K trips a change already at the new limit, audited as usual.

When several reasons hold in one call they are all recorded, in the order same-gate, no-progress, capacity, spend; the first
is the primary reason. A trip is terminal: nothing is counted afterwards, and only the contract owner's resume command clears
it (as with the replan cap, #66). A trip stores the change's feature, pull request number and node ID, and settling pages
that stored destination, not whatever the caller passes later. A row whose trip names another node than the change's is
`ErrCorrupt` (`Allow` fails closed). The pull request number is at most `math.MaxInt32`, the bound the state can store. A spend trip stores the plan revision, or a `sha256:` digest of
it when it is too long or not printable, so the trip can always be committed.

## Row and payload

Row kind `breaker` (see `state.md`), one per change, ID `sha256("lightsout.breaker.v1", repo, node)`. The payload (`v` 1) holds
the head and its `head_seq`, whether it made progress and settled, the iteration and no-progress counts, up to 256 gates
(flakes, pass/fail/flake head generations, the last effective pass and its key, the counted failures with their `undated`
flag, and the cleared undated keys), the trip and the
`stopped`/`escalated` flags. It is decoded strictly: unknown fields, trailing data, another version, duplicates, bad heads or
keys, over-bound lists, out-of-range counts, and `stopped` or `escalated` without a trip are `ErrCorrupt`. `encode` runs the
same validation first, so an unreadable row is never written. A corrupt row fails closed.

## Transactions and outbox

Every `Observe`, `Check` and `Allow` **first reads the row**. A tripped change goes straight to settling, without reading the
install, the plan or the spend, so a trip is always carried out. Otherwise the call reads the install, the plan and the
spend **before** one store transaction. In it, the row is locked, the step functions run, the row is written only if it
changed (a lost race is a wrapped `store.ErrConflict`, which the caller retries), and the audit records are appended in the
same transaction.

- A failure to read the **install** is returned before anything is folded, because no limits are known.
- A failure to read the **plan** or the **spend**, or an unbound change (`ErrNotBound`), does not stop the gate fold: the
  transaction runs with the spend unchecked, any trip is settled, and then the error is returned (wrapped, so
  `errors.Is(err, ErrNotBound)` holds). `Allow` returns it, so it fails closed.

After the commit, a tripped change is **settled**: the trip is the outbox. `Settle` calls the `Stopper` (key
`breaker-stop:<id>:<trip time>`) and, unless the installation is halted (SEC-6), the `Pager` (key
`breaker-page:<id>:<trip time>`), where the time is the trip's `At` in microseconds, so a retry of one trip repeats its keys and a
later trip of the same change gets new ones, and records each
success with a compare-and-swap (`stopped`, `escalated`). A failed call is returned, the trip stays committed, and any later
`Observe`, `Check` or `Settle` retries it. The stop is never deferred by a halt, only the page is. If the status re-read after
settling fails, the last known status is returned with the wrapped error.

## Audit records

All are `ActionStateTransition` by the factory actor on the change subject, written with `store.Txn.Append`:
`breaker-gate-flake`, `breaker-tripped`, `breaker-stopped`, `breaker-escalated`. Attributes are counts, digests and
identifiers only (`reason`, `reasons`, `limit`, `count`, `head`, `iterations`, `no_progress`, the gate identity, run IDs on a
flake or same-gate trip (each only when it is non-empty, at most 128 bytes and printable ASCII), `feature`, `pr`, `plan_revision`, `factor`, `over`, and the estimate and spend figures). No forge text.

## Consumers

- The Verify observer calls `Observe` with each gate decision of a change and the change's head generation (`HeadSeq`). The
  wiring must keep `HeadSeq` in a dedicated head-generation counter that advances only when the change's head changes
  (including a force-push back to an earlier commit), never a general row version such as the Verify PR row.
- WI-31's coder start path calls `Allow` before it launches an agent; it fails closed.
- The quota scheduler provides the `Stopper` (cancelling sessions and refusing new ones).
- WI-20b provides the `Pager`.
- The owner's resume command clears a trip (as with #66); the breaker has no clear operation yet.

## Residuals

- Verify does not consult the breaker yet.
- Acceptance holdout failures are not counted (PIP-15 has its own repair cap).
