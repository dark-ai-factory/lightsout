# Acceptance (WI-24: PIP-3, PIP-15, SEC-11)

Acceptance runs the approved **private** suite against a feature that has merged, with the feature enabled, and decides
whether the feature qualifies. `internal/acceptance` is the scheduler (`Service`) and the runner (`Runner`). The holdout
store (`holdouts.md`) holds the suite, issues the grants and records the outcomes; Acceptance never reads a private byte
except inside the runner.

## What it does

- It runs only when the plan is **complete and handed off** (`PlanView.HandedOff`: the committed spec names the current
  plan revision) and **every planned pull request merged through Verify** (`PlanView.AcceptanceReady`, fed with what
  verify recorded: `Verifier.MergedPullRequest`).
- A run records the **candidate SHA, the artifact digest, the switch config digest, the suite revision and the intent
  revision** (the holdout store's `RunRecord`), and a per-scenario pass or fail.
- **Only an independent, final success qualifies the feature.** `Qualification(repo, number)` re-reads the plan, the row
  and the holdout store's own `RunResult`: the state is `passed`, the run passed at the current plan revision, the plan is
  still complete, handed off and merged, the approved scenarios are the run's, and the store says the run is final and
  passed. A fix or a task is never run or qualified here (`not-a-feature`, WI-22a).
- A failure keeps the feature **dark and ineligible**. Acceptance never writes repo files or flags and never pushes: its
  forge port can comment and label, nothing else.

## State machine

One row per feature (`f:<issue node ID>`, kind `acceptance`, see `state.md`): `waiting | running | retrying | passed |
repairing | blocked`, with a fixed `wait_reason` code, the run in flight (`current`) and the last eight runs (`history`).
A run has a `basis` (`initial | repair | suite-correction | plan-change`) and a `verdict` (`running | passed | failed`).

Triggers: a merge attributed to the feature (`MergeObserved`, from verify, which also wakes the feature's acceptance
subject in the transaction that records the merge, so Acceptance never sees a merge before its row commits), the runner's
`Waker` after an outcome, an `issues` event with a canonical issue number (the loop wants the acceptance subject in the
same transaction as the issue's own, so a close or a **reopen** is re-read; with no acceptance re-reader configured only
the issue's subject is wanted), and the poll `Task()` (`acceptance-poll`), which wakes the entries of each repository's open set
(`open:<repo>`) whose time came. Each wake is a re-read, `RereadAcceptance`, through `loop.AcceptanceSubject`
(`{acceptance, n<number>}`) under the loop's halt fence.

A re-read, in order:

1. **Read.** The issue (not found, a pull request: nothing; **closed**: `wait_reason issue-closed`, out of the open set,
   no run, repair or page), the plan (a stale draft or a kind other than feature leaves the open set), the rows.
2. **Merge readiness.** For each bound plan pull request, what verify recorded. A plan pull request, or a ledger entry,
   merged **without a Verify pass** blocks the feature (`merged-without-pass`): no run, one page per offender
   (`acceptance-merged-without-pass`, key `acceptance-page:merged-without-pass:<node>:<PR>`), a receipt naming the
   pull request numbers. The block is **terminal in v1**: a new plan revision
   does not excuse the merge (PIP-3, SEC-10), and a stronger block already there (repair cap, runner unavailable, ledger
   full) keeps its reason, with the offenders recorded beside it. The owner's way out is a follow-up. Qualification reads
   the same merge facts fresh, so an offender no re-read has processed yet, a closed issue, or a Verify-passed merge the
   passed candidate does not contain all void it; the last also starts a new run (basis `feature-merge`). A ledger that
   overflowed (more than 64 merges) blocks with `merge-ledger-full` and pages the owner once (`acceptance-ledger-full`).
3. **Intent reset.** If the approved scenario revision differs from the row's, the budget (`repairs`, `refunded`) and
   the pinned suite revision start again, the current run goes to the history and the feature waits (audit basis
   `intent-changed`).
4. **Cases.** No run, or a pass at an older plan revision, and ready: start (`initial` or `plan-change`). Running or
   retrying: poll. Repairing and ready: start on either trigger below. Blocked: start only on a suite correction.
   Passed at the current plan revision: nothing.

### Pins and candidate selection

`Start` asks the holdout store's `Status` for the suite; not eligible (including a correction proposed and not reviewed)
is `wait suite-not-eligible` with a receipt listing the blocking public scenario IDs. The **run ID** is
`acc-` plus 40 hex digits of SHA-256 over a domain-prefixed, length-prefixed (node, plan revision, suite head, seq), and
the assignment is `acceptance-run:<run>:<attempt>`. `RunResult(run)` comes first: **not found** means ask the `Candidates`
port (a default-branch commit that contains every merge in `Contains` (the plan's merge commits and the ledger's
Verify-passed commits), has a verified artifact and serves the switch on, the earliest such commit; none is
`ErrCandidateUnavailable` and the feature waits) and issue attempt 1; **found** means a crash came after the grant, so
the stored run is adopted and neither `Candidates` nor a second grant is used. The scheduler validates the SHA (40 or 64
lowercase hex) and the digests (`sha256:` and 64 hex). Grant refusals map to wait reasons: `not-attested` (INT-7
requalification), `intent-not-approved` (stale or pending intent), `suite-not-eligible`.

### Finality and `SettleRun`

A run is **final** when an attempt recorded a failure, or the current attempt recorded a pass and every other opened
attempt has an outcome or is abandoned (`holdouts.md`, WI-24 revisions). A fenced attempt may still report a **failure**
until its own deadline, so a pass with such an attempt inside its deadline is not final and is not a qualification. When
a run is `Settleable` (an opened, unrecorded attempt is past its deadline) the scheduler calls `SettleRun`, which abandons
those attempts for good (their `RecordOutcome` is refused `late` afterwards), and uses the result it returns. The verdict
is **fixed** in the row when a final result is first read and never revised from a later read.

A **dead attempt** (never opened and past its grant's expiry, or opened with no report past its deadline) gets a new
attempt (same pins, next assignment) up to `MaxAttempts` (default 3), then the feature is blocked and the owner paged
(`acceptance-runner-unavailable`).

### The repair loop, the cap and the INT-9 refund

A failed final run pins the failing **suite revision**: `Pinned` is frozen across repairs (the holdout store refuses a
plain successor, INT-9). While `repairs < install timers.acceptanceRepairs` (read from the install config, PIP-15) the
scheduler charges a round (`repairs+1`, run `charged`), sends a `RepairRequest` (key `acceptance-repair:<run>`) and
moves to `repairing`. The coder gets `Feedback` and nothing else: the **public scenario ID, the expected observable
outcome (the approved scenario's Then lines), a fixed symptom text and the run reference**. At the cap the feature is
`blocked` (`repair-cap`), the owner is paged once (key `acceptance-page:<run>`, `acceptance-repair-cap`) and no further
repair is requested.

A repairing feature reruns on one of two triggers, both from rows that Verify wrote:

- **A repair merged through Verify** (`basis repair`): the ledger has a commit with a Verify pass that the failed run did
  not contain. A repair is a pull request **attributed to the feature** (WI-31, WI-20n): a merge with no feature never
  reruns, and a merge without a pass blocks and pages. A repair is **not** a replan (INT-15).
- **A corrected suite** (`basis suite-correction`, INT-9): the suite head is not the pinned revision, is eligible, and the
  approved intent is the failed run's. The round charged to the corrected failure is **refunded once** (`refunded` names
  the run). The start's audit record carries `corrects_run` and `replaced_revision`, and the running receipt names both
  run and revision. The correction's reason is private and is never read. A head change under another intent revision
  is an intent reset instead.

A blocked feature reruns only on a suite correction.

### The intent reset

See step 3: the intent revision is the unit a budget belongs to. A new approved revision gives a new budget.

## The runner

`Runner.Run(job)`: (1) halted: `ErrHalted`, nothing opened; (2) the runner credential for the job's assignment and
`Open` (a `holdout.ErrDenied` is returned as it is); (3) the `Driver` with the job and `Reader.Bindings()`; (4) the
report is checked against the bindings (an unknown or duplicate ID, a pass with a symptom, a failure without a defined
symptom: `ErrBadReport`, nothing recorded; a bound scenario the driver left out failed with `not-run`); (5)
`RecordOutcome` (retried in process up to three times on errors other than denied, invalid and conflict, because
`Open` is one-shot, with no sleep); (6) `Waker.Wake`. A failing driver gets `ErrDriver`, never wrapped, with the static log
message `acceptance_driver_failed`, after every bound scenario was recorded failed with `unexpected-error`.

**The Runner and the Driver run outside the candidate's sandbox.** Candidate code never sees the Reader, a credential or
the runner's output (AGT-2). A report has no free-text field.

## Symptom vocabulary

`behavior-mismatch`, `unexpected-error`, `timeout`, `candidate-unavailable`, `not-run` (`holdout.Symptom`). Fixed
texts: "the observed behavior did not match the expected outcome", "the feature failed with an unexpected error", "the
scenario did not finish in time", "the candidate could not be reached", "the scenario did not run". A legacy failure
with no recorded symptom renders "no symptom recorded"; a legacy failure naming no scenario marks every scenario failed
with `not-run`.

## The halt rule (SEC-6)

Before **every** external write (`IssueGrant`, `SettleRun`, `Dispatch`, `RequestRepair`, `Page`, `CreateComment`,
`AddLabels`, `RemoveLabel`) the scheduler calls `Halt.HaltedNow`. Halted, or an error, returns `*loop.RetryError{Deferred:
true, Err: loop.ErrHalted}` at once, with no further effect: the loop defers the item without counting an attempt. All
external effects of a re-read come **before** the function it returns and each is idempotent (the dispatcher by (run,
attempt), the repair request and the page by key, receipts by marker); the function does the compare-and-swap of the
feature row, the open set and the audit records, in that order. A holdout write is never made inside a `store.Tx`.

## Receipts, labels and audit

A receipt is idempotent by the marker line `<!-- lightsout:acceptance:<run or node>:<event> -->`: it is posted unless a
comment of the factory starts with the marker and equals the body. The issue carries exactly one
`lightsout:acceptance-<state>` label. Receipts render only public scenario IDs, the approved Then text, the fixed
symptom texts, the run ID, the candidate SHA, the artifact and switch-config digests and the suite and intent revisions,
all through `markdown.Escape`. Every transition is an `ActionStateTransition` record by `{factory, lightsout-acceptance}`
with the build version (#103), subject `{issue, repo, node ID}` and attributes `from, basis, run_id, attempt, candidate,
artifact, switch_config, suite_revision, intent_revision, plan_revision, repairs` (and `failed` for a failure).

## Ports

`Plans`, `Merges`, `Holdouts`, `Credentials`, `Candidates`, `Dispatcher`, `Repairs`, `Pager`, `Halt`, `Forge`,
`RepoSource` (scheduler); `RunnerStore`, `Driver`, `Waker`, `RunnerCredentials`, `Halt` (runner). `StoreWaker` wakes the
acceptance subject in one transaction. `*intake.Service`, `*verify.Verifier`, `*holdout.Store` and `*halt.Gate` satisfy
`Plans`, `Merges`, `Holdouts` and `Halt`.

## Pass observers (WI-26, PIP-3, PIP-11)

`Deps.PassObservers` (optional) are told, through `PassObserver.FeaturePassed(ctx, tx, PassObservation)`, of each feature that
passed **for good**: only the `p.remove = true` branch of `passed()` records an observation, so a pass for an older plan or intent,
a pass with a repair no run covers, a failure and a repair never do. `Finish` calls every observer after the feature row and the
open-set row are put and **before** the audit records, in the same transaction, so what an observer keeps cannot disagree with the
feature row. An observer error rolls the transaction back. An error that wraps `ErrObserverDeferred` becomes a
`*loop.RetryError{Deferred: true}`: the item waits without counting an attempt, the feature row stays as it was read, and the next
re-read finishes the pass again from the holdout store's final run. That does not run the holdout again or post a second receipt:
the run was already dispatched and settled, and the receipt is idempotent by its marker (`TestPassObserver_DeferredDoesNotRerunHoldoutOrDuplicateReceipt`).
An observer must do no external I/O and be idempotent by `(Node, RunID)`. Union is the one observer (union.md).

## The leak test (SEC-11)

`TestLeak_FailedAcceptancePublishesNothingPrivate` plants a canary in the private file bytes, paths, entry names, private
case IDs and the driver's error text, fails the scenarios through two repairs and the block, and asserts the canary and
the private paths are absent from every comment and label, the check runs, the log, both audit chains, every row payload
and every job, repair request and page.

## Residuals and owners

- **The check-then-write window** (WI-36b): the halt check precedes each write but is not in the same transaction as it.
- **`ListComments` is unbounded** (WI-19a): the receipt check reads every comment of the issue.
- **Later fenced failures are audit-only.** A fenced attempt that records a failure after the scheduler settled the run is
  refused `late`, so it is never evidence; the refusal is in the audit log only.
- **Blocked features leave the open set.** A suite correction or a new plan revision does not wake a blocked feature by
  itself; the wiring of that wake is WI-24b.
- A dispatch is re-sent when a re-read adopts a run whose attempt is not opened yet (idempotent by contract).
- Owned elsewhere: **WI-24a** INT-7 (the requalification that clears `not-attested`); **WI-24b** the serve wiring
  (`RequireDurable`, `MergeObservers`, the loop's `Acceptance` and `Task`); **WI-24c** the production `Dispatcher` (a
  `halt.Fencer`), `Driver` and `Candidates`; **WI-20b** the `Pager`; **WI-31** and **WI-20n** the repair pull requests,
  which are attributed to the feature and are not INT-15 replans; **WI-22a** the fix skip; **WI-26** `ManifestID` (done: union.md); and the
  PIP-1 Checks display.
