# Acceptance (WI-24: PIP-3, PIP-15, SEC-11)

Acceptance runs the approved **private** suite against a feature that has merged, with the feature enabled, and decides
whether the feature qualifies. `internal/acceptance` is the scheduler (`Service`) and the runner (`Runner`). The holdout
store (`holdouts.md`) holds the suite, issues the grants and records the outcomes; Acceptance never reads a private byte
except inside the runner.

## What it does

- It runs only when the plan is **complete and handed off** (`PlanView.HandedOff`: the committed spec names the current
  plan revision) and **every planned pull request merged through Verify** (`PlanView.AcceptanceReady`, fed with what
  verify recorded: `Verifier.MergedPullRequest`).
- A run records the **candidate SHA, the artifact digest, the feature switch key, the canonical switch config text with
  its digest, the suite revision and the intent revision** (the holdout store's `RunRecord`), and a per-scenario pass or
  fail. The config text is persisted in the append-only `holdout_runs` table, so an auditor reads what ran (PIP-3, NFR-4).
- **Only an independent, final success qualifies the feature.** `Qualification(repo, number)` re-reads the plan, the row
  and the holdout store's own `RunResult`: the state is `passed`, the run passed at the current plan revision, the plan is
  still complete, handed off and merged, the approved scenarios are the run's, and the store says the run is final and
  passed. The store's run must carry the plan's switch key and the scheduler row's switch config digest, and its stored
  config text must parse strictly (canonical), hash to its recorded digest and name the run's candidate SHA and switch
  key. Otherwise the answer is `run-not-final` (PIP-3, NFR-4, SEC-10). A fix or a task is never run or qualified here (`not-a-feature`, WI-22a).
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
   (`acceptance-merged-without-pass`, key `acceptance-page:merged-without-pass:<node>@<repo>#<n>:<PR>`), a receipt naming the
   pull request numbers. The block is **terminal in v1**: a new plan revision
   does not excuse the merge (PIP-3, SEC-10), and a stronger block already there (repair cap, runner unavailable, ledger
   full) keeps its reason, with the offenders recorded beside it. The owner's way out is a follow-up. Qualification reads
   the same merge facts fresh, so an offender no re-read has processed yet, a closed issue, or a Verify-passed merge the
   passed candidate does not contain all void it; the last also starts a new run (basis `feature-merge`). A ledger that
   overflowed (more than 64 merges) blocks with `merge-ledger-full` and pages the owner once (`acceptance-ledger-full`).
3. **Intent reset.** The reset happens only when the live intent confirms the new approval (not pending, approved
   revision equal to the view's), for a row in any state; a view that runs ahead of it changes nothing. If the approved scenario revision differs from the row's, the budget (`repairs`, `refunded`) and
   the pinned suite revision start again, the current run goes to the history and the feature waits (audit basis
   `intent-changed`). A reset lifts a repair-cap block, because a fresh approval is the decision the cap exists to
   obtain. A runner-unavailable block keeps its state, reason and label while its budget, pinned revision and current
   run are reset: re-approving does not fix an infrastructure cause (owner decision, #270). The block lifts by the two
   exits in step 4 (a healthy runner, or an installation admin), never by the reset; the fresh budget is what the run
   after the lift starts with. A view that runs ahead of the live intent leaves the block, its reason, its budget and its
   label as they were, and a held block stays on the poll (at `RunnerRecheck` for a runner-unavailable one with automatic lifts left, otherwise at `PollEvery`) until the live
   intent confirms (INT-9, SEC-10). That includes a block the held pass sets itself, when a run in flight on the old intent
   fails at the repair cap or loses its runner. Merged-without-pass and merge-ledger-full are checked first and stay
   (`TestRepair_CapLiftedByNewIntent`, `TestRepair_IntentResetRunnerUnavailableHeld`).
4. **Cases.** No run, or a pass at an older plan revision or under a switch key other than the plan's current key, and ready: start (`initial` or `plan-change`). Running or
   retrying: poll. Repairing and ready: start on either trigger below. Blocked: a runner-unavailable block never starts a run here, even with no current run and even on a suite correction
   (`TestRepair_RunnerUnavailableHeldStartsNothing`, `TestRepair_RunnerUnavailableHeldStartsNothingOnCorrection`): the pass ends in the runner-unavailable exits below, which either hold it or lift it (the lift commits alone and the next pass starts the run); other blocks start only on a suite correction.
   Passed at the current plan revision: a pass is **observed only when it stands, once per run** (below); otherwise
   it stays open on the poll.

A pass **stands** when the plan is ready (complete, handed off, with an approved intent), the plan view names this
place, the run is for the plan revision and the approved scenario revision in force, the run's pinned switch key is the plan's current key, no repair is waiting, and the live
intent (`Deps.Intents`, the rule intake applies to Handoff, IssueGrant and Open) is not pending and is the revision
the run was pinned to. A pass that does not stand keeps state `passed`, stays in the open set with
`after = now + PollEvery`, and sets `wait_reason` to `intent-not-approved` (no intent, a run pinned to an intent other than the
view's (a view ahead of the live intent), or a live intent that is pending or different) or `plan-not-ready`, with no receipt. The first look at which it stands tells the pass observers inside the
`finish` transaction and records the run in `observed_run`; a later look at the same run only leaves the open set, so a
run is observed once even when the plan flickers. A pass that finishes after the plan's key changed is not observed: the feature stays open and the next look starts a `plan-change` run. A deferral of the observer rolls `observed_run` back with the rest.
A passed row is labelled `lightsout:acceptance-waiting` (PIP-3) when it has a wait reason, its `passed_plan_revision` is not the view's revision, its run's switch key is not the view's key, a repair merged that the run's candidate does not contain, or its run's intent revision is not the view's. A waiting row whose current run passed, seen again at its passed plan revision and switch key with no new repair, returns to `passed` with audit basis `pass-restored` (PIP-3, AGT-6), carrying `wait_reason` when the restored pass does not stand; it is then observed or kept open as usual. The candidate and admission wait episodes are cleared whenever a pass is seen at the current plan, in any state, so an unpaged episode left by a refused replan start cannot page a later refusal at once. A label that moves between `passed` and `waiting` while the state stays `passed` gets one record, basis `pass-withheld` (with `wait_reason`) or `pass-stands`. The flip is decided from the label state stored on the row (`shown`), committed in the same transaction as its record. The forge label is a projection, so a label edit by a person neither adds nor suppresses a record. The stored decision (`shown`) never changes without a record committed alongside it. The forge label is written before the commit, so it can briefly show an uncommitted decision until the next pass sets it back.

### Pins and candidate selection

`Start` asks the holdout store's `Status` for the suite; not eligible (including a correction proposed and not reviewed)
is `wait suite-not-eligible` with a receipt listing the blocking public scenario IDs; a `Status` error (for example
`ErrIntentUnavailable`) fails the pass and is retried, and is not `wait suite-not-eligible`. The **run ID** is
`acc-` plus 40 hex digits of SHA-256 over a domain-prefixed (`lightsout.acceptance.run-id.v2`), length-prefixed (node,
plan revision, suite revision number, seq, SHA-256 of the sorted `contains` set). The suite revision number is the public
`SuiteStatus.HeadNumber`, not the head's content address: that address is an unsalted SHA-256 of the private bundle, so
hashing it into a public ID would hand out a guess-confirmation oracle for the private suite (SEC-11). Every input is
public. A suite correction is a new suite number and so a new run ID: a crash after a grant followed by a correction never
adopts the run on the old revision (`TestAcceptance_CrashAfterGrantThenCorrectionGrantsOnNewHead`). The merge set is in the hash, so a crash followed by a repair merge finds a
different run ID and can never adopt a stale run whose candidate predates the merge (PIP-15). The run row keeps its
`seq` and `suite_number`, and Qualification recomputes the ID from the row's own inputs: a mismatch (a plan revision, a merge set
or a sequence rewritten to fit another plan) is `ErrCorrupt`, an error and never a qualification. The assignment is `acceptance-run:<run>:<attempt>`. `RunResult(run)` comes first: **not found** means ask the `Candidates`
port (a default-branch commit that contains every merge in `Contains` (the plan's merge commits and the ledger's
Verify-passed commits), has a verified artifact and serves the switch on, the earliest such commit; none is
`ErrCandidateUnavailable` and the feature waits, for `Config.CandidateWait` before the owner is paged; see
[the candidate wait](#the-candidate-wait-wi-24cc-pip-15-p6)) and issue attempt 1; **found** means a crash came after the grant, so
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
The block holds across a renewed intent approval (owner decision, #270) and has two exits, both built on a snapshot the
row takes when it blocks (`runner_block`: the run, the attempt, `at` = when the last attempt died, and the repairs
charged then). A dead run whose retry cannot be admitted is not blocked; the owner is paged once after `AdmissionWait`
(see Admission).
A replacement attempt whose grant is refused with `ErrSuccessorPending` (a proposed successor is the suite head) waits with
`suite-not-eligible` instead of abandoning the run: approval of the successor then abandons the run and restarts it on the
successor, and rejection lets the run continue (`holdouts.md`, WI-21b).

#### Exits from a runner-unavailable block (PIP-15, P6, SEC-10, NFR-5)

**The runner is healthy again.** `Deps.RunnerHealth` (a `*dispatch.Pool` is one) answers `RecordedSince(at)`: a job that
**started after** the block and ran to a recorded outcome. A job that started before `at` is not evidence even if it
finished later, and a job that failed, was released or recorded nothing is not evidence. Every `Config.RunnerRecheck`
(default 5m) a blocked feature with lifts left looks for it, so the block stays in the open set (it holds a slot) and
the poll costs one in-memory read. Because the evidence is the pool's, not the feature's, one clear or any new run lets every
blocked feature lift at its own next recheck: a correlated outage clears as a cascade, with no operator action for the
rest. The lift also needs the plan ready and the **live intent re-read at exit**: it must not be pending and must equal the
view's intent (`liveConfirms`), so a view that runs ahead of the live intent holds the block (INT-9, SEC-10). An older
`intent_revision` in the row does not block it: the intent reset (step 3) runs first in the same pass and resets the budget,
and the lift then adopts the live revision. A halt defers the pass before anything is written. A health or intent read error
fails the pass and writes nothing.

**Bounded.** At most `Config.MaxRunnerLifts` (default 2) automatic lifts per incident. The count resets on an operator clear,
on any finalized run of the feature (`passed` or `failed`: its own run recorded an outcome) and on a transfer; an intent
reset does not reset it. With none left, the block leaves the open set and an operator's clear or a transfer gets the
feature out. A row with no `runner_block` snapshot (an older row; fail closed) also leaves the open set, but it has no block
revision to clear, so only a transfer (or a new issue) gets it out. A row whose snapshot `at` does not parse leaves the open
set too, and an admin can still clear it.

**The lift commits alone.** It abandons and archives the undecided run, sets state `waiting`, clears the snapshot, and
freezes a note (`lifted`: kind, the block's run, the repairs charged before the block and the repairs now; the receipt adds
the configured limit when it is posted). One audit record (basis `runner-lifted`, `lift` `runner-healthy` or `operator-clear`,
`blocked_run`, `repairs_attempted`, `runner_lifts`; the clear also carries `plan_revision`, `intent_revision`, `repairs`,
`decision_id` and `grant_seq`) is written, and the pass ends. The next pass that is not held by a pending intent settles the note (the repairs charged
now and the configured limit) and commits alone, posting nothing and starting no run: the budget shown is the one the run
starts with, because the intent reset has already decided. If a reset or a changed limit makes the settled note stale
before the receipt is posted, the next pass settles it again. The pass after posts the **lifted receipt** from the settled
note alone (fixed text by kind, counts, never a login) and then starts the run (`initial`, sequence number + 1), exactly as
the `transferred` receipt works. While the view runs ahead of a pending live intent the note stays unsettled and waits. A retry
posts nothing twice, even after a reset or a configuration change: the receipt shows the budget the run starts with, and the one
exception is a receipt already made public by a pass that later rolled back, which is never rewritten (the note stays as it is, so the retry renders the same bytes and skips). A refused
admission after the lift commits the pass (the note is cleared and an admission-wait episode starts); a halt-caused refusal defers it with the receipt already posted. The lift sits after the ledger-full, offenders and
intent-reset checks by position, so a merge without a pass still stays blocked. A lift without a reset keeps the repairs
charged (`TestRunnerBlock_LiftWithoutResetKeepsRepairs`, `TestRunnerBlock_HealthyLiftAfterResetStartsFreshBudget`).

**An installation admin clears it** (`Clearer`, `/lightsout clear-runner-block <block revision>`, authz operation
`clear-runner-block`, role admin, scope repo, subject issue). The blocked receipt prints the command with the **block
revision**: a SHA-256 over the feature node, repository, issue number, run ID and attempt of the snapshot, so a clear
for an earlier block is stale. Who may use it is decided at execution: the install config is read again (it must be this
installation's), the principal must be a user whose (forge, ID) is in `admins` (never a login) and the repository one the
installation manages. The handler reads the issue, the plan and the live intent, and the transaction reads the feature row and
the ledger again. The clear **stands** only for a feature at this place, blocked as runner-unavailable with a snapshot, with
no offender, carried offender or ledger overflow, on an open issue whose plan view is a feature here and whose live intent
confirms the view. When it does not stand, authz is aimed at a revision no block has, so the command is **denied as stale
and audited**, for an admin and a non-admin alike. The row's own intent revision is not compared: an older one is left for
the next pass's reset (`TestClear_BeforeResetPass`). A grant writes the lift as a compare-and-swap on the row's version in the
same transaction as the consume and the audit record, wakes the feature, and has no external effect: the woken pass posts the
receipt and starts the run. The clear restores the lift allowance (`TestClear_AdminClearsRunnerBlock`, `TestClear_Denials`,
`TestClear_RacesPassCommitsOnce`, `TestClear_ThroughRouter`). It is not a control verb, so a halted installation fences it.

**A suite that holds its revision limit** (PIP-15, INT-9, P6; "Revisions for WI-21ka" in holdouts.md). `Propose` refuses every
revision, a Correction included, once the suite holds its limit (32, raised by an admin to 48 and 64). The scheduler reads
`SuiteStatus.Limit/AtLimit` and tells the owner in two ways. A **stuck** suite (`Stuck()`: at the limit, head needs a successor,
nothing awaiting review) takes the wait reason `suite-capped`: the owner is paged once per limit (`acceptance-suite-capped`,
one audit record with basis `suite-capped`) and one receipt per limit and context (events `suite-capped-wait-<limit>`,
`suite-capped-repairing-<limit>` and `suite-capped-blocked-<limit>`) carries the raise command with
the revision of the limit the suite holds, or, at the ceiling, says the feature has to be filed again. The generic wait receipt is
not posted for it. A suite with a proposed head at the limit waits as before and pages nobody. A **frozen pinned head** at the
limit is still eligible, so nothing waits and nobody is paged, but the same receipt is posted (the Correction route is closed),
and so is one when a feature blocks at the repair cap on a head at the limit. After a failed status read a blocked feature
stays in the open set until a status read succeeds and then posts the blocked note, even if the plan is no longer ready. Tests: `TestSuiteCap_StuckWaitPagesOnce`,
`TestSuiteCap_ProposedHeadAtLimitDoesNotPage`, `TestSuiteCap_LevelsHaveDistinctReceipts`,
`TestSuiteCap_RepairingFrozenHeadReceiptNoPage`, `TestSuiteCap_RepairCapBlockGetsReceipt`,
`TestSuiteCap_RepairingThenBlockedPostsBlockedReceipt`, `TestSuiteCap_PendingEditWithNoApprovedIntentDoesNotPage`,
`TestSuiteCap_RepairCapBlockSurvivesStatusError`, `TestSuiteCap_RepairCapBlockSurvivesStatusErrorAndNotReadyPlan`,
`TestRenderSuiteCapped`.

**An installation admin raises it** (`Raiser`, `/lightsout raise-suite-cap <revision>`, authz operation `raise-suite-cap`, role
admin, scope repo, subject issue). The handler reads the install config, the plan view and the suite's live status with the
scheduler credential (a failed read makes the raise not stand, and the denial is audited). The transaction reads the cap row with
no lock; the raise **stands** only for an open issue whose plan view is a feature here, with a suite at its limit that is the cap
row's limit and below the ceiling. Otherwise authz is aimed at a revision no limit has and the command is denied as stale and
audited. A grant adds one step with a compare-and-swap `Put` of the cap row and an audit record (basis `suite-cap-raised`,
`from_limit`, `to_limit`, `decision_id`, `grant_seq`). It never reads or writes the feature row, so it works before hand-off.
It is not a control verb, so a halt fences it. Tests: `TestRaise_AdminRaisesSuiteCap`, `TestRaise_Denials`,
`TestRaise_ConcurrentFirstRaisesCommitOnce`, `TestRaise_ThroughRouter`, `TestNewRaiser_RequiresItsDeps`,
`TestSuiteCap_RaiseReopensCorrection`.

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
  the run), but refunds are **bounded per approved intent revision** by `Config.MaxRefunds` (default 3, at most 32).
  Past the bound the correction still reruns, but the round stays charged, so a fail, correct, fail loop reaches the
  repair cap, blocks and pages the owner (PIP-15, P6). A correction of a run that was not charged (the run that hit the cap)
  or whose round is already refunded is `not-charged`: nothing changes. Corrections proposed after the cap rerun, re-block
  and page once per new failed run (key `acceptance-page:<run>`), no repair is requested for them, and the loop is bounded
  by the suite's revision limit and gated by QE and an independent review (`TestRepair_SuiteCorrectionRefundsBounded`). The
  start's audit record carries `corrects_run`, `replaced_revision` (the raw address, as before), `replaced_suite_number`,
  `refund` (`refunded`, `allowance-used` or `not-charged`), `refunds_used`, `refunds_allowed` and `suite_number`. The running receipt
  says that the run follows a correction after run X failed on suite revision N, and then one of: "The repair round
  charged to that run was refunded (U of A refunds for this approval)." (`refunded`), "The repair round charged to that
  run still counts: this approval's A refunds are used." (`allowance-used`), or nothing (`not-charged`). The correction's
  reason is private and is never read. A head change under another intent revision is an intent reset instead, which
  restores the allowance with the budget.

**Receipt pins** show the suite revision by number (`- suite revision: \`N\``), which is the head's 1-based depth in its
Parent chain, 0 with no head. It is stable for a revision: a rejected proposal is not counted, and the next proposal reuses
its number, which is harmless because a rejected revision never runs. The content address stays internal (the store, the rows, the grants and the audit's
`suite_revision` attribute); the audit's `suite_number` attribute maps one to the other. No receipt, repair request,
prompt, page or label names it (SEC-11, `TestLeak_PublicSurfacesNeverNameTheSuiteContentAddress`).

A runner-unavailable block never reruns by itself, even with no current run and even on a suite correction
(`TestRepair_RunnerUnavailableHeldStartsNothing`, `TestRepair_RunnerUnavailableHeldStartsNothingOnCorrection`): only its exits (step 4) lift it, and the run after a lift is a new `initial` run, not a rerun; any other blocked feature reruns only on a suite correction.

When the cap is hit and **every failed scenario of every run that counted toward it was a `timeout`**, the page carries
`Page.Detail` = `every-failure-a-timeout` (`PageDetailAllTimeouts`) and the blocked receipt adds one fixed sentence: every
failure was a scenario that did not finish in time, so if the test platform stalled, check the runners before the feature is
approved again. A stalled platform looks exactly like that from the candidate's side. The rule is computed from the failed,
charged, unrefunded runs of the same intent in the history, whose number must equal the repairs charged (the history is bounded, so a
short one answers no) plus the run that hit the cap (`TestRepair_CapPageDetailOnlyWhenAllTimeouts`).

### The intent reset

See step 3: the intent revision is the unit a budget belongs to. A new approved revision gives a new budget.

### The candidate wait (WI-24cc, PIP-15, P6)

A feature whose merges are in but whose `Candidates` answer is `ErrCandidateUnavailable` (no merged build has a verified
artifact and the switch on) would wait for ever without a word. `Config.CandidateWait` (default
`DefaultCandidateWait`, 6h, the same as union's artifact timeout) bounds it. The row's `candidate_wait` field
(`since`, an RFC3339Nano UTC time, `set` and `paged`) is set at the first unavailable answer after the last candidate
was found. The episode is bound to the merge set: `set` is the digest (`sha256:` and 64 lowercase hex digits, the same
encoding the run ID uses) of the merge SHAs the candidate must contain. A change in the merge set starts a fresh episode
with a new `since`, a new page key and `paged` cleared, so a new merge, or a replan that changes the merge set, cannot inherit an old clock or an
old page; a replan that leaves the merge set unchanged keeps the episode, because the candidate it needs is the same. A valid candidate (in `grant`, after the switch config binding check), a started or adopted run, a closed issue
and a transfer (a fresh row) clear it; other waits (`suite-not-eligible`, `not-attested`, `intent-not-approved`) do
not touch it, so they neither start nor reset the clock. A row without the field decodes as before; a `since` that
does not parse, or a `set` that is missing or is not a digest, is a decode error.

Once the episode has lasted `CandidateWait`, the pass pages the owner once: key
`acceptance-page:candidate-unavailable:<node>@<repo>#<n>:<since in Unix nanoseconds>`, reason
`ReasonCandidateUnavailable` (`acceptance-candidate-unavailable`), no `RunRef`. It posts one receipt (event
`candidate-paged-<nanos>`, a fixed text with no config value and no run or forge text), writes one audit record with
basis `candidate-wait-paged` (`wait_reason`, `waiting_since`) and sets `paged`. It is a page without a block: the
feature stays `waiting` with reason `candidate-unavailable`, polls at `PollEvery`, and the run starts when a candidate
qualifies. The halt rule runs before the page, so a halted installation defers with no page and no change to the row. The
page is idempotent through the Pager key, the receipt's marker and the persisted `paged` flag; a pager error fails the
pass with nothing persisted, and the retry pages with the same key. A new episode (after a candidate was found, or a
close and reopen) has a new `since` and so a new key (`TestScheduler_CandidateWaitPagesOwnerAfterBound`,
`TestScheduler_CandidateWaitPagesOnce`, `TestScheduler_CandidateWaitRunsWhenCandidateArrives`,
`TestScheduler_CandidateFoundResetsWaitClock`, `TestScheduler_HaltedCandidateWaitNeverPages`,
`TestScheduler_CandidateWaitPagerErrorRetries`, `TestScheduler_CandidateWaitClosedIssueResetsClock`,
`TestScheduler_CandidateWaitSurvivesOtherWaits`, `TestScheduler_CandidateWaitMergeSetChangeStartsFreshEpisode`,
`TestScheduler_CandidateWaitMergeSetChangeAfterPage`, `TestScheduler_CandidateFoundButGrantRefusedResetsWaitClock`,
`TestScheduler_CandidateWaitReceiptFailureRetriesSamePage`, `TestScheduler_TransferClearsCandidateWait`, `TestNew_CandidateWaitConfig`, `TestDecodeFeature_MalformedCandidateWait`,
`TestRender_CandidatePagedFixedText`).

## The runner

`Runner.Run(job)`: (1) halted: `ErrHalted`, nothing opened; (2) the runner credential for the job's assignment and
`OpenPinned`. The job's repo, issue, candidate SHA, artifact digest, switch config digest and switch key are compared with the run
record inside the Open transaction, after the unknown-run, fence, assignment, reuse, expiry, usability and session checks and
before the intent check, any file read and any state change. A difference is a bare `holdout.ErrDenied` (audit reason `pins`), returned as it is:
nothing is opened, no private file is read and nothing is recorded or woken (PIP-15, SEC-10, P6). The dispatch pool classes a pins refusal
`denied` (like an expired or reused attempt) and no `acceptance_job_mismatch` line is logged; operators tell it apart by the
holdout denial audit reason `pins`. An `OpenPinned` the store refuses as halted (WI-24cka) is `ErrHalted` joined with `holdout.ErrHalted`, with nothing opened, released or woken; the scheduler re-dispatches the unopened attempt after the resume. The pool classes that refusal `halted` (the refusal does not wrap `holdout.ErrDenied`, and `classOf` checks `acceptance.ErrHalted` first in any case), with audit reason `halted`, or `halt-unknown` when the state cannot be read; (3) **job binding, as
defence in depth**: the job is compared again with `Reader.Pins()` and `Reader.Suite()` (run ID included, because the
reader was selected by it). Any difference is `ErrJobMismatch`, with the static log message `acceptance_job_mismatch` and
no attribute taken from the job; the driver is not called and nothing is recorded or woken. The `DriverInput` is built
from the pins, including the switch key and the pinned canonical config text (`DriverInput.SwitchConfig`), plus the
attempt and assignment of the job (which `OpenPinned` authenticated); (4) **the deadline**: the driver's context ends
at `Reader.ReportBy()` minus `RecordMargin` (default 30 seconds) on the runner's clock, with cause `ErrReportDeadline`
(`context.Cause`), and `DriverInput.Deadline` carries that time. With no time left the driver is not
called (`ErrDriverUnavailable`, log `acceptance_no_time_left`); (5) the `Driver`, called through a function that recovers a panic and discards its value
(it may hold private text): a panic is `ErrDriverUnavailable`. The driver may also return a `Cleanup`, which the runner
calls exactly once, last, after the outcome was recorded or the attempt released and the scheduler woken, on a context
detached from the job's and with a contained panic (`acceptance_driver_cleanup_panicked`). So teardown no longer voids a
report or delays a release (WI-24cf); (6) **the halt or cancel check after the driver**: if the
runner's context ended (a fence or a shutdown), or the installation is halted, or the halt state cannot be read, the run
returns `ErrHalted` (joined with the read error when there is one) and records nothing; (7) a driver error returned after the deadline, or an
`ErrDriverUnavailable`, is `ErrDriverUnavailable` unless it is an `ErrJobMismatch` or an `ErrBadReport`, which are checked first and keep their own result (a nil-error report is the candidate's verdict and is recorded even past
the driver's deadline; the holdout store refuses it as `late` past `ReportBy`), and an `ErrJobMismatch` from the driver is `ErrJobMismatch` (log `acceptance_job_mismatch`) and an `ErrBadReport` from the
driver (a scenario outside its layer) is `ErrBadReport` (log `acceptance_bad_report`), all recording nothing; (8) any other driver error records every bound scenario as `unexpected-error` and returns `ErrDriver`
with the static log message `acceptance_driver_failed` (that path is for drivers that cannot classify a failure; the
production driver always classifies); (9) otherwise the report is checked against the bindings (an unknown or duplicate
ID, a pass with a symptom, a failure without a defined symptom: `ErrBadReport`, nothing recorded; a bound scenario the
driver left out failed with `not-run`); (10) `RecordOutcome` (retried in process up to three times on errors other than
denied, invalid and conflict, because `OpenPinned` is one-shot, with no sleep; `ErrHalted` is not retried); (11) `Waker.Wake`, **after every record attempt,
even a failed one**: the scheduler reads the outcome from the holdout store (P6). A retry that is refused (denied or
conflict) after a transient failure is `ErrOutcomeUncertain`, not a denial: the earlier attempt may have committed. A
refusal on the first attempt is returned as it is. A failed record and a failed wake are joined.

**Driver attribution of the report deadline (WI-24cf, PIP-15, P6).** The production driver attributes a report deadline by
phase and cause. Only a deadline whose cause is `ErrReportDeadline` can be the candidate's, and only after the environment
is up and with a sizing window that covers `MinTestBudget` (default 2 minutes) and the bound suite's worst case
(per layer, `ceil(scenarios / parallelism) x ScenarioTimeout` from `Deps.Bounds`, summed; WI-24ci). The sizing window runs from provision
start to the deadline minus `Deps.ProvisionTimeout`, so the candidate's readiness inside that bound cannot change the verdict. A
`Provision` that overruns its declared bound is never charged (`acceptance_provision_overran`), because the adapter broke its bound (whatever it returned, `ErrCandidateDown` included). The bound covers the whole `Provision` call, so an adapter's readiness timeout must sit below it with explicit headroom, or a candidate that becomes ready at the edge escapes a charge. Then the interrupted
layer's unreported scenarios are `timeout` and later layers are left out of the report, which the runner records as
`not-run`. Before that (the deadline passed while provisioning, or with less than `MinTestBudget` left), or with any other
cause (a fence, a shutdown, a foreign deadline), the attempt is unavailable and records nothing. A report outside its
layer is `ErrBadReport` even after the deadline. A suite whose worst case exceeds that window logs `acceptance_suite_budget_short` and the overrun is unavailable
(`acceptance_driver_deadline_too_soon`), because a suite that cannot fit in the run is the platform's sizing fault. A complete report whose last-returning layer has no error and no `timeout`,
`candidate-unavailable` or `unexpected-error` symptom is returned whatever the budget; an executor's partial reports returned with an error after
the deadline are kept and checked against their layer; `ErrCandidateDown` after the deadline is treated the same way:
its reports are kept and checked, and the layer is interrupted; any other too-soon deadline is unavailable. A stalled candidate is thus a repair charged to the coder, bounded by the
repair cap, and not a page, when the bound suite fits that window; otherwise the attempt is unavailable and logs `acceptance_suite_budget_short`. The stalled-candidate rule is met for the production driver by
`TestRunnerDriver_StalledCandidate*`.

**A platform that is down (WI-24eba, `platform-stall-charged-as-timeout`).** A platform stall looks like a candidate stall, so
an executor that has **positive evidence** that its own platform (outside the candidate's environment) stopped answering
returns `driver.ErrPlatformDown`. The driver then records nothing, logs `acceptance_driver_platform_down` and returns
`ErrDriverUnavailable`, so the attempt is released unavailable and no timeout is charged, **before or after the report
deadline**. The check cannot be overridden by the candidate or the deadline: an error that also wraps `ErrCandidateDown`,
`context.Canceled`, `context.DeadlineExceeded` or `ErrReportDeadline` keeps today's handling. The executor's liveness check
must run on a context detached from the run's (`context.WithoutCancel`, with its own bound inside `Budget.ExecutorGrace`);
a probe timeout or a transport error is not evidence (the adapters, WI-24cb, implement this;
`TestLayered_PlatformDownIsUnavailable`, `TestRunnerDriver_PlatformDownReleasedUnavailable`).

**Run budget (WI-24ci, PIP-15, P6).** `driver.Budget` (`MaxRunDuration` M, `RecordMargin` R, `AdmissionWait` A,
`ExecutorGrace` G; P is `Deps.ProvisionTimeout`, required and positive; zero R, A and G take `DefaultRecordMargin`, `DefaultAdmissionWait` and
`DefaultExecutorGrace`) is checked by `Layered.CheckBudget`, which reports every violation as `ErrBudget`: (0) M
positive, R, A and G not negative (P must be positive too, which `driver.New` enforces); (1) M > R; (2) R >= G + `MinRecordWindow` (10s); (3) P + `MinTestBudget` + R <= M;
(4) a floor, not a suite sizing: P + one scenario round of every layer (the sum of the layers' `ScenarioTimeout`) + R <= M; (5) A > M + `TeardownTimeout` + R. WI-24b (#158) must call
`CheckBudget` at serve and refuse to start on an error.

**The record-nothing contract.** An attempt that will record nothing is released, so it ends at once and does not hold
the run, a successor approval or the time to page (WI-24ca). A pre-Open refusal (a job whose pins differ from the grant)
is refused by the store, which releases the unopened attempt with cause `pins`; the runner releases nothing and wakes
nothing for an Open denial, and the scheduler sees the release at its next look (at most `PollEvery`). Once the attempt is
opened, the runner releases it, and wakes the scheduler, for: an unavailable driver, a job mismatch (the post-Open check or
the driver's switch-key check), a bad report, a panic, a driver error after the deadline, no time left for the driver, and an `OpenPinned`
error that is not a denial (the open may have committed) as `fenced` if the job's context has ended (a fence or
shutdown) and as `unavailable` otherwise; and for a halt, fence or cancellation observed
by the post-driver check (6), or a record that the store refused as halted, as `fenced`. A release is made on a context
detached from the job's, bounded by ten seconds; if it fails it is logged with a static message and the attempt falls back to
its report deadline. There are two exceptions: after a record the store refused as halted, the scheduler is woken even if
the repeat release fails; and after an Open error, a denied release (the open did not commit) is logged at debug level and
wakes nothing. Nothing is released before the attempt is opened, after a credential error, an Open denial or an Open halt refusal, when
the outcome is uncertain, or after a record error that is not a halt. Only a report and `ErrCandidateDown` (a report of
`candidate-unavailable`, from the production driver) record. `Halt` and `Clock` are required in `RunnerDeps`. A halt,
fence or cancel that lands after check (6) does not stop `RecordOutcome` at the runner, but the store stops it
(WI-24ck). `RecordOutcome` reads the halt row in its own transaction under a shared lock, after every other refusal. A
halted state, or one that cannot be read, is `holdout.ErrHalted`, audited `halted` or `halt-unknown`. The runner returns
`ErrHalted` (joined with `holdout.ErrHalted`), records nothing and does not retry, even after a transient try: an earlier
try that had committed would have been refused as `recorded`, so `ErrHalted` proves nothing was recorded (P6). The store
has already released a halted refusal as `fenced`, and a halt-unknown refusal leaves the attempt opened; either way the
runner's own `fenced` release succeeds (a repeat is a success) and wakes the scheduler. A late failure is still refused
`late` once the run is settled. The in-memory backend reads the halt state in a separate transaction (test only); a durable
backend must serve the halt row in the write's transaction (`holdout.RowsTx`).

**The Runner and the Driver run outside the candidate's sandbox.** Candidate code never sees the Reader, a credential or
the runner's output (AGT-2). A report has no free-text field. The runner never echoes a driver's error text.

## Admission

The scheduler asks `Admission.Admit` before it issues a grant: in `grant` after the intent check and before the
credential and the candidate pick, and in `retryOrBlock` before it issues the next attempt's grant. A refusal returns
`*loop.RetryError{Deferred: true, Err: errors.Join(ErrNotAdmitted, cause)}`. That text holds for `retryOrBlock` and for
halt-caused refusals only; a non-halt refusal in `grant` commits an admission-wait episode (below). Where the pass rolls back, the feature row and the
open set are unchanged, nothing is posted, and no attempt is counted. A nil answer hands the pass one reservation and a `release` func. A pass holds at most one reservation (a retry that abandons its run and starts a new one in the same pass reuses it), and `RereadAcceptance` releases it when the pass ends, whatever the outcome: a dispatch, a wait, a deferral or rollback, or an error. `Dispatch` consumes nothing, and the reservation's TTL only covers a pass that crashed. The point is that a grant never waits for a free
runner and expires unopened (P6). The dispatcher is not asked again for the dispatch call: a deferred `RetryError` from
`Dispatch` passes through, and the next pass re-dispatches an unopened adopted attempt. `Admission` is required in
`Deps` (`TestScheduler_NotAdmittedIssuesNoGrant`, `TestScheduler_NotAdmittedBeforeNextAttempt`).

**The wedge bound (WI-24ce, PIP-15, P6).** A pool that never admits (for example, workers held by adapters that ignore
ctx), or a healthy but full pool under sustained load (admission is not FIFO, so one retry can starve), would hold a
dead run's retry for ever without a word. `Config.AdmissionWait` (default `DefaultAdmissionWait`, 2h) bounds it: the
page means the retry has been refused for `AdmissionWait`. It must exceed `MaxRunDuration` + `TeardownTimeout` +
`RecordMargin`, with headroom for queue depth. `New` also refuses an `AdmissionWait` not above twice `PollEvery`, as headroom for late passes and not a guarantee (a longer gap re-pages; see the WI-24ceb residual 1). The retry's `due` time is when the attempt died: `ReleasedAt` for a
released attempt, `ReportBy` for an opened one that never reported, else the grant's `ExpiresAt`; after a backoff
release (`unavailable` or `pins`) it is the end of the backoff. Once admission has refused for `AdmissionWait` past
`due`, the pass pages the owner once per waited-on attempt (`next` = last attempt + 1; key
`acceptance-page:admission-wedged:<run>:<next>`, reason `ReasonAdmissionWedged`, `acceptance-admission-wedged`), posts
one `awaiting-runner` receipt (event `awaiting-runner-<next>`), writes one audit record with basis `admission-wedged`
and sets the row's wait reason to `awaiting-runner`. It is a page without a block: no attempt was charged, the
runner-unavailable block and its exits (step 4) are not involved (that block follows a dead run's last charged attempt), and the retry goes ahead as soon as admission succeeds (the
attempt then clears the wait reason). Before the bound the refusal is the plain deferral. A refusal caused by a halt
never pages, and the halt rule runs before the page; the page is idempotent through the Pager key and the persisted
`wedge_paged` guard (the attempt already paged), which a close and reopen of the issue does not reset, unlike the wait
reason; a second wedge on the same run (a later attempt) pages again (`TestScheduler_AdmissionWedgePagesOwner`,
`TestScheduler_AdmissionWedgePagesOnce`, `TestScheduler_AdmissionWedgePagesEachEpisode`,
`TestScheduler_AdmissionWedgeReopenDoesNotRepage`, `TestScheduler_AdmissionRefusedWithinWaitDefers`,
`TestScheduler_AdmissionWaitCountsFromDue`, `TestScheduler_AdmissionWedgeRecoversWhenAdmitted`,
`TestScheduler_HaltedAdmissionNeverPagesWedge`, `TestScheduler_HungRunnerWedgesPoolPagesOwner`,
`TestNew_AdmissionWaitConfig`, `TestScheduler_AdmissionWedgePagerErrorRetries`).

**The grant-path bound (WI-24ceb, PIP-15, P6).** A run that would start through `grant` (the first run, a repair rerun, a
plan-change run, the run after a lift) used to defer on a refusal and persist nothing, so a wedged pool stalled it for
ever with no page. `grantNotAdmitted` gives it a persisted episode, `admission_wait` on the feature row
(`since`, `halt`, `paged`, `last_refused`, kept only while the episode is paged, so an unpaged refused pass that continues the episode (same halt revision) leaves the row
unchanged and a paged one still rewrites it once per pass), modelled on the candidate wait. A halt-caused refusal is still the plain deferral: no episode and
nothing written. Any other refusal reads the halt revision once (a halt that flipped after `Admit` writes nothing) and
starts the episode, or continues it; the pass then commits as an ordinary wait, including whatever it decided before
admission (an intent reset, an archived run, the cleared lift note), with `PollEvery` as the next look. A different halt
revision restarts the clock of an unpaged episode, so a halt never counts toward the bound; a paged episode stays paged
and only takes the new revision. A paged episode with no refusal for more than `AdmissionWait` starts a fresh episode when
the next refusal comes, so a later wedge pages again, and so does a halt longer than `AdmissionWait` over a paged episode
(an unpaged episode has no such gap rule). The episode survives other waits and blocks, as the candidate wait does, so an hourly
not-ready flicker does not hide a wedge. It is cleared when `Admit` succeeds, when a run starts or is adopted, on a
closed issue, and by a transfer (a fresh row). Once it has lasted `AdmissionWait`, the pass pages the owner once
(key `acceptance-page:admission-wedged:<scope>:<since-nanos>`, reason `ReasonAdmissionWedged`, no `RunRef`), posts one
receipt (event `admission-paged-<since-nanos>`, fixed text) and writes one audit record with basis `admission-wedged`,
`waiting_since`, and a Target of the committed state. The wait reason is `awaiting-runner` unless the feature is blocked, when the block's reason (e.g. `repair-cap`)
and state are kept and recorded; the page never blocks or unblocks, and the run starts when admission succeeds. Before the bound a refused pass leaves the previous wait reason in place. The retry
path (`retryOrBlock`, `notAdmitted`) is unchanged
(`TestScheduler_NotAdmittedIssuesNoGrant`, `TestScheduler_GrantAdmissionWedgePagesOwnerOnce`,
`TestScheduler_HungFinishedRunWedgesPoolPagesNewRun`, `TestScheduler_GrantAdmissionWedgeEveryStartPath`,
`TestScheduler_GrantAdmissionHaltNeverPages`, `TestScheduler_GrantAdmissionWedgeRecoversAndPagesEachEpisode`,
`TestScheduler_GrantAdmissionEpisodeSurvivesOtherWaits`, `TestScheduler_GrantAdmissionStalePagedEpisodeStartsFresh`,
`TestScheduler_GrantAdmissionEpisodeClears`, `TestScheduler_GrantAdmissionBlockedCorrectionStart`,
`TestScheduler_GrantAdmissionWedgePagerErrorRetries`,
`TestScheduler_GrantAdmissionRefusalCommitsPriorDecisions`,
`TestScheduler_GrantAdmissionLastRefusedOnlyWhilePaged`, `TestScheduler_GrantAdmissionOnePagePerContinuousWedge`, `TestDecodeFeature_MalformedAdmissionWait`).

## Production ports (WI-24c)

**The Picker** (`internal/acceptance/candidates`). `Candidate` validates the request (sorted, distinct, full
lowercase SHAs, a switch key), reads the default branch's head, and finds the newest merge S by a tournament over the
merges (each must contain the one before it; merges that are not linear are unavailable), then proves that every merge is
contained in S and S in the head. The commits it tries are S, then the head's first-parent commits after S oldest first,
ending with the head; when `Commits(S, head)` is incomplete (`forge.ErrIncomplete`, whatever its cause) or S is not on the
head's first-parent line (it came in through a second parent), only the head is tried. A walk longer than `MaxWalk`
(default 32) tries its first `MaxWalk-1` commits and the head. A commit qualifies when CI claims an artifact for it
(`Artifacts`, untrusted), the `candidate.ArtifactVerifier` vouches for exactly that claim, and the feature switch can be
served on. Only an empty, complete `Commits` answer proves containment (`Ancestry.Contains`): an incomplete answer is
"no". A failed read is returned and is not `ErrCandidateUnavailable`.

`Ancestry` caches definitive answers (commits are immutable): only a complete listing, empty (contained) or not,
and only for two full SHAs, keyed by (repository, ancestor, descendant) in a bounded FIFO (`Config.AncestryCache`,
default 4096; negative is an error). `forge.ErrNotFound`, `forge.ErrIncomplete` and any other error are not cached, nor are
ref names. Qualification reads (the artifact claim, the verifier, the tree) and the `Commits(S, head)` listing are not cached,
so a repeated pick makes no ancestry call but still repeats those (`TestPicker_SecondPickMakesNoAncestryCall`,
`TestAncestry_CachesOnlyDefinitiveAnswers`, `TestAncestry_CacheIgnoresRefNames`, `TestAncestry_CacheKeyedByRepo`,
`TestAncestryCache_BoundedEvictsOldest`, `TestAncestryCache_ConcurrentUse`).

**`SwitchConfig` v2** (`internal/acceptance/switchconfig.go`). The configuration a candidate runs with, as one JSON
document with fields in this order: `v` (the version, 2), `sha` (the full commit SHA), `flag_set` (the digest of the
tree's switch set, `switches.Set.Digest`), `feature` (the feature switch key) and `overrides` (exactly one entry in v2,
`{feature, variant}`: the feature switch served ENABLED with `defaultVariant` set to the variant whose value is true, no
targeting). Every other flag is served as the tree defines it.

The canonical form is `encoding/json` with `SetEscapeHTML(false)` and no trailing newline, and it is the only accepted
text: `ParseSwitchConfig` rejects unknown fields, trailing data, whitespace, reordered fields and duplicate keys by
requiring `Canonical()` to equal the input byte for byte. The digest is `sha256` over `lightsout/acceptance/switch-config/v2\n`
and that text (`SwitchConfigDigest`), so a v1 digest can never equal a v2 one. Keys and variants are 1 to 256 bytes, valid
UTF-8, with no control character, no 0x7f and no U+2028 or U+2029. The 256-byte bound equals the holdout store's field
bound and the canonical text is capped at the store's `MaxSwitchConfigBytes` (16 KiB); the rune set is slightly stricter than
the store's, so the canonical bytes stay stable under `encoding/json` and a configuration the Picker builds is never
one the store rejects. `SwitchConfigAt` (kept in `internal/acceptance/candidates`) uses the default switches limits,
as `candidate.Build` does, and `candidate.SwitchOnOff` is the same on/off rule, so the Picker and the driver cannot
disagree; a variant with no canonical form is `ErrNotServable`. The Picker returns the text with its digest
(`Candidate.SwitchConfig`) and rejects a request whose switch key fails the same text rule.

`holdout_runs.switch_key` and `holdout_runs.switch_config` are append-only like the rest of the row. Before it issues any
grant, `grant()` binds the candidate: the text must parse, hash to the candidate's digest, name the candidate's SHA and
name the plan's feature key, or the candidate is `ErrBadCandidate` and nothing is granted (SEC-10). The job then carries the
key the run was granted for, from the run's record, so a later change of the plan's key cannot change what a redispatch
claims. It is related to FLG-3 and `Manifest.Configuration()` only in intent: the PIP-5 matrix builds a
manifest per leg from a verified artifact and a policy, which Acceptance does not have at this point, so Acceptance pins
its own small configuration.

**`Layered`** (`internal/acceptance/driver`). It groups the bindings by layer (an unknown layer is
`ErrDriverUnavailable` before anything else), validates the pinned config text before provisioning
(its digest must equal the job's, it must parse and name the job's SHA and switch key, and the configuration re-derived
from the tree at the job's commit must have the same bytes; any difference or `ErrNotServable` is `ErrJobMismatch`),
provisions an `Environment`
from a public-only `Spec` (AGT-2), runs each layer's `Executor` in sorted order outside the environment and tears the
environment down with a context that is not cancelled. `ErrCandidateDown` from `Provision` or an executor is the
candidate's failure: every scenario of the layer is `candidate-unavailable` and the error is nil, so it records and
charges the coder. An adapter returns it only when its own platform is healthy; a platform failure is
`ErrDriverUnavailable`, which records nothing. Returned errors are sentinels with fixed text and never wrap a port's error.

**`Pool`** (`internal/acceptance/dispatch`). A bounded worker pool that is the `Dispatcher`, the `Admission` and a
`halt.Fencer`. `Admit` is nil only while the installation runs, `Run` is active and in-flight plus queued jobs plus live
reservations are fewer than the workers; a nil answer reserves a slot under a per-admission token and returns its
`release`, so concurrent admissions cannot oversubscribe the pool. `release` deletes that token and is idempotent, so a
second call, or one after a `Fence` or the TTL, frees nobody else's slot. `Dispatch` consumes no reservation: a
dispatched job counts through the queue or in flight, and it is queued even with none (an adopted unopened attempt). The
reservation of the pass that dispatched it is counted with it until that pass releases, which is conservative. `Fence`
clears the reservations. `ReserveTTL` (default 2 minutes, on the injected `Clock`) only covers a pass that crashed
without releasing (`TestScheduler_CandidateWaitReleasesAdmission`, `TestScheduler_AbandonedRunRestartsWithOneWorker`). `Dispatch` is idempotent by (run, attempt) and returns a deferred `RetryError` while halted, closed or
full. Workers re-check the halt state before a job. `Fence` cancels every in-flight job and drops the queue; the runner
then records nothing. The pool never retries or re-enqueues a job, not even on `ErrOutcomeUncertain` (WI-24df), and logs
`acceptance_run_failed` with the run ID, the attempt and a fixed class only.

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

## Qualification checks

Qualification reads everything fresh (PIP-3). Beyond the run and the merge facts it checks the **place**: the issue read
from the forge and the plan view must both name the (repo, number) asked about, or the answer is `no-plan`, before any
merge fact is read; a feature row stored at another place is `not-passed` (a read never resets). It checks the
**live intent** through `Deps.Intents`: a pending edit, or an approved revision other than the plan view's and the run's,
is `intent-changed` even when the plan view is stale (INT-9, SEC-10). A failure to read it is an error, not a
qualification.

The run must also carry the plan's current switch key and the scheduler row's switch config digest. Its stored config
text must parse strictly (canonical), hash to its recorded digest, and name the run's candidate SHA and switch key.
Otherwise the answer is `run-not-final` (PIP-3, NFR-4, SEC-10). A pass that finishes after the key changed is not
observed: the feature stays open and the next look starts a `plan-change` run.

## Transfers

Intake is the authority on place. After a transfer its feature row keeps the old repository, number and bindings until
a human re-approves at the new place, so acceptance must not reset, or read merges, until `Plans.Plan(node)` names the
place being asked about.

- **Park.** A re-read at a place whose stored feature row names another place (`foreign`) reads the plan. A stale draft,
  a plan that is not a feature, or a plan naming another place **parks**: no feature row, no audit, no observation, no
  label and no receipt. The number stays in the open set (`after = now + PollEvery`) while the issue is open and leaves
  it when it is closed. The same park covers a first read whose plan names another place, before any merge is read.
- **Reset.** Once the plan names the new place the row starts over the way a new issue would, and one audit record is
  written, basis `transferred`, with `from_repo`, `from_issue`, `prior_state`, `prior_wait_reason`, `repairs_dropped` and
  `offenders_carried` (`repo#pr` list). **Only `seq` is kept**, so a run ID is never reused. The repair budget resets, as on an
  intent change; repairs, refunds, the pinned suite revision, pages, history, the current run and the observed run
  reset. Offenders persist **per repository**: the merged-without-pass offenders of the old place are carried as
  `(repo, pr)` and block again whenever the feature is in the repository they merged in, so the PIP-3 block stays terminal
  in v1. The carried list is capped like the ledger (64); more sets `carried_overflow`, which blocks with `merge-ledger-full`.
  The carry reads the old place's ledger too, not only the row: its entries without a Verify pass are carried even when
  no re-read ever folded them (a transfer between two re-reads, or a closed issue), and an overflowed old ledger sets
  `carried_overflow`. `MergeObserved` records every merge without a Verify pass, and every overflow of the ledger it
  wrote, on the feature row itself at whatever place the row names, creating the row when it is missing. So a merge
  observed before any row existed is not orphaned in the old ledger, and a merge observed while a reset is running bumps
  the row's version, so the reset's compare-and-swap on the feature row conflicts and the pass retries and carries it. A
  row naming another place is woken, so it blocks promptly. A merge with a pass leaves the row untouched.
- **Transferred receipt.** Persist, then post. The pass that resets the row (under the halt guard) reads the old
  repository's name with `GetRepo` (a `not found`, `forbidden`, `invalid` or `unsupported` answer is permanent and leaves
  it empty, so the receipt names the repository by ID; any other error, such as an incomplete answer or a rate limit,
  is retryable and fails the pass with nothing written), commits the reset with a frozen
  `transferred` note on the feature row (prior state, wait reason and repairs, the old place, the repair limit, whether
  offenders were carried, whether the carry overflowed) and posts nothing; `after` is now, so the next pass follows
  promptly. That next pass posts the receipt before it dispatches any run, then clears the note in memory, so the clear
  commits with whatever else that pass decides (for example the first run's start), not in a commit of its own, and it
  does so even when the issue at the new place is closed. If the feature moves again before the receipt posted, nothing ran
  at the intermediate place, so the reset keeps the unposted note's old place and prior state (the place, state, wait
  reason and repairs of the first hop) and recomputes the rest; the audit record restates the first hop's `from_repo`,
  `from_issue`, `prior_state`, `prior_wait_reason` and `repairs_dropped` (the intermediate row dropped no repairs) and
  adds `via_repo` and `via_issue` for the intermediate place, so a reader must not add up `repairs_dropped` across
  records that carry `via_repo`. The second hop does not read the intermediate repository's name. The marker scope is `<node>@<repo>#<n>` (the new place), the
  event `transferred`. The body is rendered from the note alone, so a retry after a store conflict, or a re-read after a
  crash, renders the same bytes and the post is skipped; a receipt is never posted twice, and a late merge at the old
  place cannot change it. A halted pass defers and writes nothing, so the reset, and then the receipt, land after the
  resume. The receipt informs the approvals that follow at the new place (plan, pull requests, holdout suite) and the
  owner; it comes after the scenario approval that moved the feature (intake shows the prior state before that approval:
  WI-24dba). The non-overflow receipt opens with "Acceptance starts over at this place." and then reads "This feature was transferred from issue N in `owner/name`" (or "in the repository with ID `id`"
  when the name cannot be read), then one of: "which was blocked at the repair limit after N repairs", "was being repaired
  after N repairs", "had passed acceptance", "was blocked because a pull request merged without a published Verify pass",
  "was blocked because no runner reported", "was blocked because too many merges were attributed to it", "was blocked",
  "had an acceptance run in progress" or "was waiting for acceptance", with ", after N repairs" appended where repairs
  were used. Then "Its scenarios were approved again here, so the repair budget starts again (N repairs)", and, when
  offenders were carried, that they still block in the repository they merged in. When the carry overflowed, it says
  instead that the feature stays blocked here because too many merges were attributed to it at an earlier place, until
  the owner resolves it; it does not say the budget starts again. When a carried offender merged in the repository the
  feature has returned to, the receipt instead says "The feature stays blocked here because a pull request merged in this
  repository without a published Verify pass. The feature stays dark.", with no "starts over" and no "starts again"
  (overflow text wins if both apply). It never renders other row text. Transferred issues
  also carry the old place's receipts; the marker scope tells them apart.
- **Why this gives no new power.** The reset happens only after a human re-approved at the new place, and whoever can
  transfer an issue can close it and open a new one. Carrying offenders and the sequence means a transfer cannot be used
  to shed a block or reuse a run. Owner decision (2026-11-30, #263): the reset of the repair budget stands because a
  human re-approves at the new place, and the transferred receipt shows the prior state to the approvals that follow. A carried
  merged-without-pass offender blocks only in the repository it merged in, and a pass at the new place never qualifies
  the feature at the old one: `Qualification` for the old place reports `no-plan` or `not-passed`, and the union
  scheduler leaves out a feature whose plan names another repository. Pinned by
  `TestTransfer_CappedFeatureStartsFreshBudget`, `TestTransfer_NewPlacePassNeverQualifiesOldPlace` and
  `TestUnion_TransferredFeatureNotEligibleInOldRepo`.
- **Place in keys.** The merge ledger is `m:<node>@<repo>#<n>` with its place in the payload (a row naming another
  place is an error), so a late `MergeObserved` for the old place cannot touch the new ledger. Page keys are
  `acceptance-page:merged-without-pass:<node>@<repo>#<n>:<PR>` and `acceptance-page:ledger-full:<node>@<repo>#<n>`;
  node-scoped receipt markers (`wait-*`, `ledger-full`, `merged-without-pass-*`) use `<node>@<repo>#<n>` as their scope,
  so a transfer pages and posts again. Run-scoped receipts and pages are unchanged.
- **The old place.** A re-read of the old number drops it from its open set when the forge says not found, answers at
  another place, or the number is a pull request, and writes nothing. A stale forge that still answers at the old place
  finds the feature row at the new one and parks.
- **Row formats.** The WI-24d row formats changed under payload version 1: the place-keyed ledger
  `m:<node>@<repo>#<n>`, run rows that carry `seq` and `suite_number`, a run ID that hashes `contains` and the suite number (WI-24f), and `observed_run`. No
  migration exists because acceptance is not wired into a production binary yet (WI-24b). Rows from before WI-24d would
  read as `ErrCorrupt` (runs) or be ignored (ledgers), so the wiring item must start from an empty acceptance store.
- **Orphans.** Old-place ledger rows are never collected, and a run in flight at the old place is never cancelled: its
  result is ignored, because no row at the old place reads it.

## Receipts, labels and audit

A receipt is idempotent by the marker line `<!-- lightsout:acceptance:<run or node@repo#n>:<event> -->`: it is posted unless a
comment of the factory starts with the marker and equals the body. The issue carries exactly one
`lightsout:acceptance-<state>` label, except that a passed row shows `waiting` when it has a wait reason or its pass is not for the view's plan revision, switch key, repairs and intent revision. Receipts render only public scenario IDs, the approved Then text, the fixed
symptom texts, the run ID, the candidate SHA, the artifact and switch-config digests and the suite and intent revisions,
all through `markdown.Escape`. Every transition is an `ActionStateTransition` record by `{factory, lightsout-acceptance}`
with the build version (#103), subject `{issue, repo, node ID}` and attributes `from, basis, run_id, attempt, candidate,
artifact, switch_config, suite_revision, intent_revision, plan_revision, repairs` (and `failed` for a failure).
Every state change is such a record, including `passed` -> `waiting` on a kept-open pass (basis `waiting`) and the return to `passed` (basis `pass-restored`). A wait receipt is posted when the reason changes or the row was a kept-open pass.

Every receipt is capped at 60000 bytes, below GitHub's comment limit. Table rows are fitted whole with a "not shown"
trailer, cells and ID lists end in "and N more", and a long merged-without-pass marker event is hashed (`boundedEvent`).
`postReceipt` refuses a body over the cap before any forge call; the renderers make that unreachable
(`TestRender_ReceiptsFitLimit`, `TestReceipt_OversizedFailureDoesNotWedge`, `TestPostReceipt_RefusesOversizedBody`).
`postReceipt` counts only an unedited
comment of the factory (`TestPostReceipt_MarkerDenials`).

## Ports

`Plans`, `Intents`, `Merges`, `Holdouts`, `Credentials`, `Candidates`, `Dispatcher`, `Repairs`, `Pager`, `Halt`, `Forge`,
`RepoSource`, `Admission` (scheduler); `RunnerStore`, `Driver`, `Waker`, `RunnerCredentials`, `Halt` (runner). `StoreWaker` wakes the
acceptance subject in one transaction. `*intake.Service`, `*verify.Verifier`, `*holdout.Store` and `*halt.Gate` satisfy
`Plans` and `Intents`, `Merges`, `Holdouts` and `Halt`.

## Pass observers (WI-26, PIP-3, PIP-11)

`Deps.PassObservers` (optional) are told, through `PassObserver.FeaturePassed(ctx, tx, PassObservation)`, of each feature that
passed **for good**: only a pass that **stands** (see step 4) records an observation, so a pass for an older plan or intent,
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
and every job, repair request and page, and the repair prompt a coder is given.

`TestLeak_OtherPathsPublishNothingPrivate` scans the same surfaces after five other paths: a suite correction, a runner
that opened the suite and died, a merge without a pass, a full ledger and a suite that is not eligible. Each path first
asserts that its own surface is populated. The Postgres scan in `internal/secregress`
(`TestSEC11_FailedAcceptanceLeaksNothing`) covers the main fail, repair and block path and asserts that a run result
carries symptoms (migration 0012). It runs where `LIGHTSOUT_TEST_POSTGRES_URL` is set, as in CI. The five other paths and
the repair prompt run on the memory store only (an untracked low finding, #269).

## Residuals and owners

- **The check-then-write window** (WI-36b): the halt check precedes each write but is not in the same transaction as it.
- **`ListComments` is unbounded** (WI-19a): the receipt check reads every comment of the issue.
- **Later fenced failures are audit-only.** A fenced attempt that records a failure after the scheduler settled the run is
  refused `late`, so it is never evidence; the refusal is in the audit log only.
- **Blocked features leave the open set.** A suite correction or a new plan revision does not wake a blocked feature by
  itself; the wiring of that wake is WI-24b.
- **WI-24ca (done): attempts that will record nothing are released early.** The runner releases an opened attempt as
  `fenced` (a halt, a fence or a shutdown) or `unavailable` (the driver could not produce a report), the holdout store
  releases a halt-refused record as `fenced` and a pins-mismatched job as `pins`, and each release wakes the scheduler. A
  released attempt is dead at once: it no longer holds the run, the INT-9 approval of a successor or the time to page.
  Residuals are listed below.
- **WI-24ca residuals.** (1) A crash outside a halt charges its attempt at `ReportBy`. (2) The runner declares `fenced`
  for any cancellation and for its own halt reads, bounded by `MaxFencedAttempts`. (3) An unopened attempt costs one
  audited `RunResult` per `PollEvery`. (4) `unusable`, `stale`, `pending`, `intent-unavailable` and `session` Open
  denials are retried each poll until the grant expires. (5) Resolved by WI-24cf: a candidate that hangs to the driver
  deadline is charged `timeout`. (6) Up to `MaxAttempts` + `MaxFencedAttempts` retry receipts can be posted per run.
  (7) Production `RunnerCredentials` must mint a session per assignment (WI-24b).
- **WI-24cb:** the `Environments`, `Executors`, `Artifacts` and `Verifier` adapters do not exist yet; they need WI-28a,
  WI-30 and WI-25b. Environment resources must be unique per (RunID, Attempt), because one attempt's teardown can overlap
  the next attempt's provision on another worker, and executors must return within `Budget.ExecutorGrace` of ctx ending and enforce their `Deps.Bounds` (passed as `ExecInput.Bound`), and `Provision`, readiness included, must finish within the declared `Deps.ProvisionTimeout`, and a scenario cut short because ctx ended must be left unreported, or reported as `timeout` or `candidate-unavailable`, never as `behavior-mismatch` or a pass. The adapter's readiness bound must leave at least `Deps.MinTestBudget` before `DriverInput.Deadline`; if it does not, a slow-to-ready candidate is classed unavailable, not charged. The `Environment` receives a public `Spec` only, but executors send private case inputs to the
  candidate at `Endpoint()`, so an adapter must keep these invariants (acceptance criteria): the environment has no
  network egress (SEC-1); candidate stdout, logs and artifacts never reach a coder-, PR- or issue-visible surface
  (AGT-2, PIP-15); `Endpoint()` is an address the adapter assigns inside the sandbox network, never one the candidate
  declares. The negative test WI-24cb must add: a candidate echoes the request bodies it receives to stdout and attempts
  egress, and no leak surface (`internal/secregress`) contains them.
- **WI-24cc (done):** `candidate-wait-no-page` (`Config.CandidateWait`, `ReasonCandidateUnavailable`) and the ancestry
  cache (`Config.AncestryCache`). Residuals: (1) the bound counts halted time and factory downtime, so the first pass
  after a long halt or outage can page at once (low, same as WI-24ce residual 2); (2) a forge error from `Candidates`
  fails the pass and does not count toward the bound (the loop retries); (3) the cache lives in process memory, starts
  empty after a restart, and does not cover qualification reads (artifact claim, verifier, tree) or the `toTry`
  listing, which every pick repeats; (4) a blocked feature whose suite correction waits on a candidate can also page.
- **WI-24ce (done):** `admission-wedge-no-page` (`Config.AdmissionWait`, `ReasonAdmissionWedged`). Residuals: (1) a
  feature with no run waits on admission without a page (resolved by WI-24ceb); (2) applies to the retry path only: the bound counts
  halted time, factory downtime and closed-issue time, so the first refused pass after a long halt, outage or reopen can
  page at once (low; listed once on #284, untracked); (3) on the WI-24b #158 checklist: refuse `AdmissionWait` <=
  `MaxRunDuration` + `TeardownTimeout` + `RecordMargin`, size it for queue depth, and start `Pool.Run` before the
  scheduler's first pass, because a pre-Run `Admit` returns `ErrBusy`/`ErrClosed`, which counts as a non-halt refusal;
  (4) a hung adapter keeps its worker until restart, and the pool's shutdown waits on it (the runner does not abandon
  drivers, by design).
- **WI-24ceb (done):** `grant-admission-wait-no-page` (#297; the grant-path bound in `Config.AdmissionWait`).
  Residuals: (1) factory downtime counts toward the bound, and a downtime or missed passes longer than `AdmissionWait` over a
  paged wedge restart the episode, so it pages once more after another `AdmissionWait`; (2) a pool-wide wedge pages once per waiting feature, and
  pool-side stuck-worker detection is not built; (3) an unpaged episode spans other waits and blocks, so the first refusal
  after a long one can page at once (as WI-24cc); (4) the retry path still counts from due; (5) a halt between the page
  and the commit rolls back `Paged`, so after the resume the episode restarts and can page once more, and the first
  page has no audit record; (6) before the bound a refused pass leaves the previous wait reason in place; (7) a hung
  adapter holds its worker until restart.
- **WI-24cf (done):** `teardown-voids-report` and `slow-candidate-misattributed` (#285). Residuals: (1) an
  executor-infrastructure stall after the environment is up, with at least `MinTestBudget` spent, is charged `timeout`,
  bounded by the repair cap and page (#277); (2) WI-24ci makes an oversized suite non-chargeable, sized so the candidate cannot move the verdict;
  the static refusal landed in WI-21k (`holdout.Config.LayerCaps` caps scenarios per layer in suite writes, and `CheckBudget` sizes the run against the same caps); WI-24b must wire one `LayerCaps` value to both; (3) an executor or Cleanup that ignores ctx holds the worker (WI-24ce residual 4);
  (4) the wake lands while the worker still tears down, so a retry's Admit can return `ErrBusy` once, which the backoff
  and `AdmissionWait` absorb; (5) a non-production driver that returns an empty nil-error report after the deadline
  records `not-run`. The `AdmissionWait` sizing (`MaxRunDuration` + `TeardownTimeout` + `RecordMargin`) stays correct.
- **WI-24cg:** `picker-scheduler-integration`: the Picker is not tested through the scheduler.
- **WI-24ch:** `driver-error-logged-thrice`: a driver error is logged at three layers.
- **WI-24ci (done):** `recordmargin-vs-maxrunduration` (#288): `driver.Layered.CheckBudget` checks `RecordMargin`
  against `MaxRunDuration` and the other run bounds (the one-round-per-layer check is a floor); an overrun is charged only when the bound suite and `MinTestBudget` both fit the window from provision start to the deadline minus `Deps.ProvisionTimeout`, so the candidate's readiness cannot move the verdict, and a `Provision` that overruns its declared bound is never charged, whatever it returns (`acceptance_provision_overran`; the adapter's readiness timeout needs headroom below the bound); wiring it at serve is on the WI-24b checklist. WI-21k added `Budget.LayerCaps`: `CheckBudget` now sizes the suite through the caps (every capped layer needs a bound, and the caps' worst case plus `ProvisionTimeout`, `MinTestBudget` and `RecordMargin` must fit `MaxRunDuration`), and WI-24b passes the same `LayerCaps` value to `holdout.Config` and `Budget`.
- **Acceptance serves only the feature switch.** The prerequisite closure, the v3 format that carries dependencies, and
  the rule for prerequisites owned by unaccepted features land with WI-26a (#163), which first produces and authorizes
  plan dependencies.
- **A pins refusal still counts an attempt** (WI-24ca semantics): the store releases it as `pins`, and it counts toward
  `MaxAttempts`. Now that `jobOf` uses the pinned key, `JobPins.SwitchKey` catches only forged or stale jobs.
- **The scheduler does not re-prove containment.** It validates the candidate's shape and trusts the `Candidates`
  contract; the Picker proves containment at pick time.
- **Acceptance check runs** remain with WI-37e.
- **WI-24b must not wire acceptance into serve until WI-24cb has landed** (WI-24ca and WI-24eba have).
- **WI-24eba (done):** the exits from a runner-unavailable block (#277). Obligations: **WI-24b** (#158) registers
  `Clearer.IssueVerbs()` with the router, passes the dispatch `Pool` as `Deps.RunnerHealth`, and puts the pool and the holdout
  store on one clock source (`since` is a holdout `ReleasedAt`, `ReportBy` or `ExpiresAt`); **WI-24cb** (#281) gives the
  executors a liveness check that runs on a context detached from the run's (`context.WithoutCancel`, with its own bound inside
  `Budget.ExecutorGrace`) and returns `driver.ErrPlatformDown` only on positive evidence that the platform outside the
  candidate's environment stopped answering (a probe timeout or a transport error is not evidence), with an adapter test that a
  stalling candidate does not produce it. **WI-24cb** (#281) also runs the candidate isolated from the runner process, so a candidate crash or hang is reported as
  failed scenarios (`timeout` or `candidate-unavailable`) and never as a dead attempt, with an adapter test; **WI-20b**'s `Pager` renders `Page.Detail` (the fixed text for every failure a timeout), with a test. Residuals: (1) with no lifts left,
  only an operator (or a transfer) gets the feature out; a row with no `runner_block` snapshot leaves the open set and only a
  transfer (or a new issue) gets it out, because it has no block revision to clear (a snapshot whose `at` does not parse can
  still be cleared by an admin); (2) a blocked feature with lifts left holds an open-set slot (at most 256 per repository) and
  costs one pool read per `RunnerRecheck`; (3) an attempt that opens and never reports, such as a candidate that crashed or
  hung the runner, is treated as runner-unavailable, not as a failed run, so it gets at most `MaxAttempts` x
  (`MaxRunnerLifts`+1) uncharged attempts before only an admin can act; (4) the health evidence is another feature's run, held
  in process memory (`Pool.lastStart`), so a lone blocked feature, or one blocked across a restart with no later run, lifts
  only by an admin's clear.
- **Re-dispatch and the next look (WI-24ca).** Every pass re-sends an unopened current attempt to the dispatcher only
  (never a receipt, an audit record or `Dispatched`), because the pool's queue does not survive a fence, the end of
  `Pool.Run` or a restart. A halted installation, a closed pool or a full queue is a skip, not a failure. An unopened
  attempt is looked at every `PollEvery` (or at its grant's expiry if that is sooner), so a lost job is re-sent at most
  `PollEvery` later. The dispatcher must be idempotent by (`RunID`, `Attempt`).
- **Charged attempts (WI-24ca).** `MaxAttempts` counts charged attempts, from the holdout store's result and not the row's.
  `chargedAttempts` counts every attempt except, in attempt order, those released `fenced` or numbered in the run row's
  `halt_fenced`, until `MaxFencedAttempts` (default 10, cannot be switched off) were skipped; past that they count. The
  halt-revision credit: the row keeps `grant_halt`, the halt revision read just before the attempt was granted. When an
  attempt dies unreleased and a fresh read of the revision differs (a halt began after the grant, even one already lifted),
  its number is added to `halt_fenced`; so a grant that expired during a halt longer than `GrantTTL` is not charged. A row
  with no `grant_halt` (an adopted grant) is never credited. When a pass finds that the holdout store already holds a
  later attempt than the row names (an earlier pass granted it and failed before saving the row), no attempt is credited:
  the halt revision that pass read was not saved, so the credit fails closed, and such a double fault can page the owner
  up to one attempt early. Infrastructure failures (`unavailable`) and pins refusals are
  charged, but the next attempt waits `RetryBackoff` (default 1m), doubled for each charged attempt, at most an hour,
  counted from the release, so a short outage does not use up the cap in seconds. The `runner-retry` and
  `runner-unavailable` audit records carry `charged`, `released` (the cause) and `halt_fenced`; the runner-gone receipt
  says the charged count. The halt credit can over-credit an attempt that died of its own fault before a later halt
  began; the over-credit is bounded by `MaxFencedAttempts`.
- Owned elsewhere: **WI-24a** INT-7 (the requalification that clears `not-attested`); **WI-24b** the serve wiring
  (production must not set `AllowNonDurable`, `MergeObservers`, the loop's `Acceptance` and `Task`); **WI-20b** the `Pager`; **WI-31** and **WI-20n** the repair pull requests,
  which are attributed to the feature and are not INT-15 replans; **WI-22a** the fix skip; **WI-26** `ManifestID` (done: union.md); and the
  PIP-1 Checks display.
