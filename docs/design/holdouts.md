# Holdout store (WI-21)

Status: proposed 2026-11-22, before implementation. Covers WI-21: INT-6, INT-7, INT-9 and AGT-2 (store side). The
Acceptance runner and its repair loop are WI-24, service identities are WI-30, and the scenario/intent records come
from WI-19 and WI-20.

## What it protects
QE binds each ideator-approved public scenario (Given/When/Then, readable on the issue) to **private** executable
material: test code, extra private cases, fixtures and assertions. If a coder, a PR reviewer or customer CI could read
that material, Acceptance would stop being an independent check (P4). The store is the only place private material
lives, and every read and write of it is authorized and audited.

## Principles
- **Closed access policy, checked per call.** A caller is a factory-verified workload identity (WI-30 supplies the
  verifier; WI-21 defines the interface). Access is decided by role and binding at the moment of the call, never cached.
- **Immutable, content-addressed revisions.** A suite revision is never edited. Its ID is the SHA-256 of its canonical
  encoding, so a run, review or regression PR can name exactly what it used (INT-7, PIP-3).
- **Public and private are separate types.** The public view (scenario IDs, intent revision, suite revision number, counts)
  is a different Go type from the private bundle, so private data can't flow into an issue comment by accident. The
  suite revision number is `SuiteStatus.HeadNumber`. The content-address revision ID is factory-internal: it is an
  unsalted SHA-256 of the private bundle, so publishing it would be a guess-confirmation oracle, and it is never
  published to the forge, a coder or a prompt (SEC-11, WI-24f).
- **Fail closed and audit both outcomes.** An unknown role, a lookup error or a failed audit append denies.

## Model (`internal/holdout`)
```go
type SuiteID struct { Repo forge.RepoID; Issue int }     // one suite per feature issue (or authorized fix)
type Revision string                                     // "sha256:<hex>" of the canonical bundle

type Bundle struct {                                     // private; never rendered
    Suite          SuiteID
    Parent         Revision                              // "" for the first revision
    IntentRevision string                                // exact ideator-approved scenario revision (WI-19/20)
    Scenarios      []Binding                             // one per public scenario ID, sorted
    Files          []File                                // test code, fixtures, assertions: {Path, Mode, Bytes}, sorted, bounded
    Correction     *Correction                           // set on a correction revision (INT-9)
    Author         Caller                                // QE session that proposed it
}
type Binding struct { ScenarioID string; Layer string /* e.g. go-integration, cypress */; Entry string; Private []string /* extra private case IDs */ }
type Correction struct { Replaces Revision; FailedRun string; Reason string } // preserves the original failure (INT-9)
```
Bounds: ≤ 1024 files, ≤ 4 MiB per file, ≤ 64 MiB per bundle, ≤ 256 scenarios; paths validated like repo paths.

## Lifecycle
1. **Propose** (QE only): `Propose(ctx, caller, Bundle) (Revision, error)`. Stored as `proposed`. `Parent` must be the
   suite's current head (compare-and-swap), so concurrent proposals can't silently fork. A correction must name the
   revision it replaces and the failed run, and carry a reason.
2. **Review** (scenario reviewer only, a session independent of the author): `Review(ctx, caller, rev, intentRevision,
   verdict)`. The reviewer must name the exact intent revision; it must equal the bundle's `IntentRevision` **and** the
   currently approved intent (looked up through an injected `IntentSource`, never from the caller). `approve` makes the
   revision `active`; `reject` lists mismatched public scenario IDs, which block hand-off (INT-9). The reviewer can't
   approve a revision whose author is the same session or principal.
3. **Run access** (Acceptance runner only): `Open(ctx, caller, RunGrant) (Reader, error)`. A `RunGrant` names one run
   ID, one suite and one active revision, and expires. The orchestrator (WI-24) issues it; the store records it, and
   `Open` succeeds only for the runner identity bound to that run, before expiry, at most once per grant. The `Reader` is
   read-only and scoped to that revision's files. `OpenPinned` is `Open` with the job's claimed public pins (repo, issue,
   candidate SHA, artifact digest, switch config digest, switch key), compared in the Open transaction after the unknown-run, fence, assignment, reuse, expiry, usability and session checks and
   before the intent check, any file read and any state change. A
   mismatch is a bare `ErrDenied` with audit reason `pins`; nothing is opened or read. A job that is not the grant must
   not spend the one-shot attempt or block a successor. Open's other rules apply unchanged.
4. **Intent changes.** While the approved intent differs from the revision's intent revision, or is absent (no approved
   intent and no pending edit), an active revision is reported stale and a frozen-after-failure revision is reported not
   eligible; both are refused for grants, runs and attestation. The first write path (IssueGrant, Open/OpenPinned,
   AttestCoverage) that sees this commits a permanent `stale` mark on an active revision; after that only a new proposal
   and review restore progress. A pending edit never marks: IssueGrant and AttestCoverage
   refuse with ErrIntentPending (code `intent-pending`), and Open/OpenPinned deny with audit reason `pending`. While a
   pending edit has no approved intent, as the production source reports it, Status and Read may still display an active
   revision as stale, but nothing is stored and reverting the edit restores it. See the residual bullets.

## Access policy
| Role (WI-30 workload identity) | Read private | Propose | Review | Open for a run |
| --- | --- | --- | --- | --- |
| `qe` (for this repo) | yes | yes | no | no |
| `scenario-reviewer` (for this repo) | yes | no | yes | no |
| `acceptance-runner` | no | no | no | only with a matching, unexpired, unused grant (`OpenPinned` also needs the job's pins to equal the run's) |
| `coder`, `pr-reviewer`, `spec-writer`, customer CI, humans, anything else | **no** | no | no | no |

Every call names a caller; the store asks the `Verifier` (WI-30) to confirm it, then checks role and repo scope.

## Public regression tests (INT-7)
- After Acceptance succeeds, QE proposes a public regression test (a normal PR through Verify). `LeakCheck(ctx, caller,
  rev, publicFiles)` blocks the PR if it contains any private file's bytes, any private fixture's digest, or any private
  string literal of 16 or more bytes from the bundle (after whitespace normalization). It returns only file paths and
  counts, never the matched private text.
- Cases published that way are recorded as **disclosed**. Before the feature can requalify, the head revision must keep
  at least one undisclosed private case per scenario (QE "retains or adds fresh private coverage").

## Output hygiene (AGT-2, PIP-15)
The store exposes `Public(rev)`: scenario IDs, intent revision, revision ID and counts. Failure reporting to coders
(scenario ID, expected outcome, sanitized symptom, run reference) is WI-24; the store gives it no API that returns
private bytes to a non-runner caller.

## Storage
An interface with an in-memory implementation in WI-21. The PostgreSQL backend comes after WI-10d lands (follow-up),
in its own tables with the same exact-allowlist discipline. Content at rest is not encrypted in v1; the store database
is factory-owned and never reachable from coder or CI sandboxes (RUN, SEC-1).

## Audit
Every call appends an `audit` entry: actor (the verified caller), subject (the issue, by its bound node ID, see WI-21h), action, revision and outcome.
Denials are audited too. No audit entry contains private bytes.

## Tests (SEC-11 negative tests are mandatory)
Coder, PR reviewer, customer CI and an unverified identity are denied every read. A runner with a grant for another
run, another revision, an expired grant or a reused grant is denied. QE can't review; the reviewer can't propose; the
author session can't approve its own revision. A stale intent blocks `Open`. A concurrent proposal from an old parent
conflicts. A regression PR containing a private fixture, a private literal or a whole private file is blocked, and the
result doesn't echo the private text.

## Revisions after the Codex review (2026-11-22; they replace the conflicting parts above)
1. **Callers and grants.**
   - `Verifier.Verify(ctx, credential) (Workload, error)` returns the authenticated workload: role, repo, principal,
     session and assignment. The store takes a `Workload` only from the verifier, never from the caller's arguments.
     Service access is separate from `internal/authz`, which serves human decisions.
   - Grants are minted only by the `acceptance-scheduler` role (WI-24), from a **run record** that pins the candidate SHA,
     artifact digest, switch-config digest, feature switch key, the canonical switch config JSON (PIP-3, persisted append-only
     with the run), intent revision and suite revision: `IssueGrant(ctx, w, RunRecord)`.
   - A grant is redeemed **once per attempt**: `Open(ctx, w, grantID, attempt)`. Issuing a replacement attempt fences
     every earlier one, and only the current attempt may record an outcome: `RecordOutcome(ctx, w, grantID, attempt,
     outcome)`. Outcomes are stored, so a later correction can cite an authoritative failed run.
   - WI-24 requirement: the private reader and driver run outside the candidate's sandbox, and candidate code never sees
     the reader or its credentials.
2. **Freshness and independence.**
   - At review and at open, the store checks atomically that the revision is eligible and that the **current** intent
     revision (from `IntentSource`) is approved and equals the bundle's. A pending, unapproved intent edit blocks use of
     the previous approval.
   - `Author` comes from the verified workload. The reviewer must differ from the author in **both** principal and
     session; the same qualified model is fine.
   - **Freeze:** once a run on revision R records a failure, a plain successor of R is refused. Only a correction that
     replaces R and cites a failed run recorded for the same suite and revision may supersede it, and it needs its own
     independent review before a rerun (INT-9, PIP-15).
3. **Public regression.**
   - The disclosure review of the exact public diff happens before the first forge write (WI-24 and the regression flow
     own that; the QE session writing it gets only public intent and repo context).
   - `LeakCheck` stays as a backstop for exact copies only: whole private files and fixture digests. The 16-byte literal
     rule is dropped.
   - Retained coverage is an attestation, not a count: `AttestCoverage(ctx, w, rev, disclosed []string)` by the scenario
     reviewer, against pinned revisions. Requalification needs it.
4. **Storage.** Memory backend in WI-21, for tests and development only. The PostgreSQL backend (WI-21a, after WI-10d)
   is an explicit prerequisite for the first real Acceptance run, with no memory fallback in a production
   configuration. It must preserve suites, reviews, grant redemptions, outcomes and audit across restarts.
5. **No oracle for unauthorized callers.**
   - `Public(rev)` and match counts are cut; coders already see public intent on the issue.
   - Authorization happens **before** any lookup, so a denied caller gets the same status and bytes whether the revision
     exists or not, and the backend is never read (tested with a counting backend).
   - The success audit entry is committed before any private byte is returned; a failed audit append releases nothing.

## Revisions after review round 1 (2026-11-22; they replace the conflicting parts above)
1. **Freeze is re-checked at approval.** `Review` approve runs the successor rule in the same transaction: a parent
   with any recorded failure is replaced only by a correction (it replaces the parent and cites a failed run recorded
   for that suite and revision), otherwise `ErrFrozen`. While the parent's current attempt is opened with no
   recorded outcome, approval waits (`ErrState`), because the failure could still land. A fenced attempt never
   blocks (it cannot record), so the scheduler unblocks a dead runner by issuing a replacement attempt. A stuck
   plain successor is rejected, after which the correction path is open. `RecordOutcome` still records on a revision
   that went stale or superseded, because the failure is evidence.
2. **Assignments bind one attempt, ever.** Run IDs and assignments are globally unique (Backend contract). A runner
   is bound to the attempt whose assignment its credential carries, and the attempt is bound to the runner session
   on first `Open`: a session that opened an earlier attempt of the run cannot open a later one, and only that
   session may record the outcome.
3. **Public IDs only.** A rejection's `Mismatched` must be a non-empty subset (at most `MaxScenarios`) of the
   approved public scenario IDs from the `IntentSource`, with a bounded free-text `Reason` (P4 evidence, escaped in the
   audit entry, never shown to coders). `MismatchError` lists approved IDs the bundle does not bind and only counts
   bundle-only extras.
4. **Attestation.** `AttestCoverage` needs the same independence as `Review` (principal and session differ from the
   revision's author). Disclosures are an append-only suite-level set: each attestation must include every earlier
   disclosure (`ErrDisclosureRegression`), they carry forward to successors, and are bounded and held as maps.
5. **No retry after an outcome.** A replacement attempt is refused once any attempt of the run recorded an outcome
   (pass or fail). A rerun needs a new run ID and a new assignment.
6. **Audit accuracy.** The backend exposes the global run and assignment indexes to the transaction function
   (`ReadTx`), so uniqueness refusals happen before the success audit append. The backend still enforces the same
   rules at commit as defence in depth.
7. **Suite-scoped QE and reviewer.** A QE or scenario reviewer workload must carry `Assignment == SuiteID.Assignment()`
   (`suite:<repo>#<issue>`, issued by WI-30). Repo scope alone is denied (reason `assignment`).
8. **Requalification.** Once the suite has disclosed cases, `IssueGrant` needs the revision to carry an attestation
   covering all of them (`ErrNotAttested`).
9. **`LeakCheck`** may be called by the scenario reviewer as well as QE, so the disclosure review is independent of the
   author.
10. **`Status(ctx, cred, suite)`** for the scheduler, QE and the reviewer returns the head revision, its effective
    status, the head's parent revision (`SuiteStatus.Parent`, "" when the head has none; a content address, factory-internal like the head), the head's public
    number (`SuiteStatus.HeadNumber`: the head's 1-based depth in its Parent chain, 0 with no head; stable for a revision, a rejected proposal is not counted and
    the next proposal reuses its number, which is harmless because a rejected revision never runs; it is no oracle for the private bytes), whether it
    is eligible for the current intent, and the public scenario IDs blocking since the last
    rejection. No private bytes. Others get the uniform denial before any backend read.
11. **Runner denials** are one `ErrDenied` to the caller, with a specific audit reason (`unknown`, `assignment`,
    `fenced`, `expired`, `reused`, `unusable`, `stale`, `pending`, `session`, `intent-unavailable`, ...). A backend
    error other than not-found propagates as an error.
12. **No existence oracle for runners.** The run to suite lookup is one index call (`SuiteOfRun`, missing is
    `ok=false`, not an error) that costs the same for unknown and existing runs. A run of another repo and an unknown
    run share the denial and audit subject, and neither reads suite state.
13. **Refusals with an invalid suite** are audited using the decision form with the install-level subject.
14. **Effective status at read time.** `Read` and `Status` report an active revision as stale when the approved intent
    moved on, without waiting for a call to mark it. Marking still happens on use and is permanent.
15. **Bounds and paths.** `FailedScenarios` is de-duplicated, at most `MaxScenarios`, and must be bound scenario IDs.
    Disclosed and mismatched lists and their strings are bounded. File paths must be NFC, have no `.git` component
    (any case), and may not collide by duplicate, case folding or file-versus-directory prefix. Only test files may be
    executable.
16. **Blobs.** File bytes live in immutable blobs keyed by revision, written once at `Propose` in the same `Update`
    (`WriteTx.PutFiles`) and read by `Read` and `Open` (`ReadTx.Files`). The transaction state holds file metadata
    (path, mode, kind, size, SHA-256), and every blob read is checked against its digest. `LeakCheck` uses the digests
    and reads no blobs. The conformance suite in `internal/holdout/backendtest` (run against `memholdout` and, in
    `pgstore`, the PostgreSQL backend) is what WI-21a must pass.

## Revisions after review round 2 (2026-11-22; they replace the conflicting parts above, including round 1 item 1)
1. **Report deadline instead of fencing as the unblock.** `Config.MaxRunDuration` is required and positive. `Open` sets
   the attempt's `ReportBy = OpenedAt + MaxRunDuration`. An opened attempt, even one a replacement fenced, may still
   `RecordOutcome` a **failure** (never a pass) from its bound session until `ReportBy`; the failure freezes the
   revision like any other. A late outcome is refused (audit reason `late`), a fenced pass is refused (`fenced-pass`).
   Approval of a successor waits (`ErrState`) while any opened attempt on the parent has neither an outcome nor passed
   its `ReportBy`. After `ReportBy` the attempt is abandoned: it no longer blocks, and the first call that observes it
   marks it and appends an `abandoned` audit entry. A dead runner therefore cannot wedge a suite for longer than
   `MaxRunDuration`, and fencing never hides a failure. Replacement attempts keep all their eligibility checks.
2. **The reject reason never enters the audit log.** It is stored only in the private `ReviewRecord`. The audit entry
   carries its length and SHA-256.
3. **Content address on every release.** `Read` and `Open` build each returned file from the recorded metadata (path,
   mode, kind) plus blob bytes that match the recorded size and SHA-256, then recompute the bundle's content address and
   compare it with the revision ID. A missing blob, a different blob count, a bad digest, or coordinated metadata and
   blob tampering releases nothing, records nothing and writes no `ok` audit entry. `Propose` writes the blobs before
   the audit append, so a refused write leaves no phantom `ok` entry.
4. **Status.** `Eligible` also requires the attestation that the suite's disclosures need. `Blocking` is reported only
   while the head is not eligible: once a usable head exists, a rejected proposal no longer blocks hand-off.
5. **Approval fails closed** when `Bundle.Parent` is set but the parent record is missing (`ErrConflict`).
6. **Paths** also refuse Default_Ignorable_Code_Point characters (format characters such as U+200C, variation selectors,
   and the other default-ignorables), components ending in a dot or space, 8.3 short names (`~` and a digit) and colons.
7. **Backend conformance** (`internal/holdout/backendtest`, the suite WI-21a must pass) now takes a `reopen` hook and
   deep-compares every field of the state, blobs and indexes after commit and reopen. It also checks cross-suite
   run-ID and assignment races, a cancelled context, rollback after mutating existing records, `PutFiles` copying its
   input and a second write returning `ErrConflict`.

### Residuals accepted for v1
- **Same-repo wrong-assignment runner oracle (low).** A runner of the right repo with the wrong assignment is denied
  after the run's suite is resolved, so a runner can tell "a run of my repo exists" from "no such run". Runner-only,
  and the caller still learns nothing about suites or revisions.
- **A marked-stale revision never revives.** A write-path intent check (IssueGrant, Open/OpenPinned, AttestCoverage) that
  finds the approved intent moved or absent (no approved intent and no pending edit) marks an active revision `stale` and
  commits the mark even though it refuses the call. Absent covers a forge not-found, a transfer or a PR, a missing or
  mismatched row, and a non-feature classification. The mark is permanent: stale moves only to superseded, and a stale
  revision is refused for grants, runs and attestation even if the intent source later reports the revision's intent
  revision again. A re-approved proposal always carries a new intent revision ID, because `ScenarioRevision` binds a
  monotonic seq. Only a new proposal and review restore progress.
- **An unmarked active or frozen revision becomes eligible again if the intent returns.** A revision still stored as
  `active` that no write path marked while the intent had moved, and a `frozen-after-failure` revision (never marked
  stale), become eligible again if it is otherwise eligible (for example, it carries any disclosure attestation the suite
  requires) and the intent source reports their exact intent revision ID again (for example, an absent state clears).
  While the intent differs, Status reports an unmarked active revision stale and a frozen one not eligible. Read reports
  the active one stale and the frozen one frozen-after-failure and carries no eligibility, so callers decide eligibility
  from Status. Neither call marks. That is intended: the intent revision ID names the exact text approved.
- **Disclosure is tracked by case ID.** A reviewer attesting renamed cases is making a judgement the store cannot
  check; WI-24's disclosure review owns it.
- **Regression PR to disclosure linkage** is WI-24's: the store records what the reviewer attests, not which PR
  published the cases.
- **The QE session that writes the public regression test must get no suite assignment from WI-30**, or it could read
  the private suite. The store trusts the assignment as issued.

## Revisions for WI-21a (2026-11-25; they replace the conflicting parts above, including round 1 item 6's global serialization)
WI-21a adds the durable PostgreSQL backend (`pgstore.Store.Holdouts()`, INT-6, INT-9, NFR-4). No module dependencies
were added. It changes the backend contract as follows.

### Contract changes
1. **Per-suite serialization.** `Backend.Update` is atomic and serialized per suite, not globally. The PostgreSQL
   backend first takes an in-process per-suite gate, before it takes a connection, so writers queued on one suite wait
   without holding a holdout-pool connection and give up as `store.ErrRetry` after `LockTimeout`. It then takes a row
   lock on the suite (`INSERT ... ON CONFLICT DO NOTHING`, then `SELECT ... FOR UPDATE`), which serializes across
   processes. Within one process each suite's writers use at most one holdout connection, so suites do not block each
   other. Isolation across suites is still bounded by `HoldoutConns` concurrent busy suites per process, and by the
   decision-chain head lock, which covers only the final staged appends and the commit, not the function, writes,
   reload or verify (see "Revisions for WI-21d").
2. **Uniqueness is enforced at commit.** A run ID belongs to one suite and an assignment to one attempt, enforced by the
   primary key of `holdout_runs` and the unique `holdout_attempts.assignment`. A commit that breaks either is
   `ErrConflict` and stores nothing. The `ReadTx` lookups remain, so the refusal is the common path, but they are
   advisory. A lookup that fails reads as "taken" (fail closed) and fails the call.
3. **The success audit entry commits with the state.** A `WriteTx` that also implements `Auditor` appends in the same
   transaction, so a commit failure leaves no success entry. The store buffers its success entries (and the
   `abandoned` entries) during the function and flushes them just before the function returns, after every intent
   lookup and other I/O, through the transaction's auditor when there is one and through `Config.Audit` otherwise.
   A flush error aborts the transaction (`ErrAudit`). A refusal still commits stale and abandoned marking together
   with its buffered `abandoned` entries. `Read`, `Status` and `LeakCheck` keep appending directly before they release
   anything. A backend without a transaction auditor must serialize every writer.
4. **`CheckAppendOnly` and `CheckStorable`.** Every backend runs both before it commits. `CheckAppendOnly` (`ErrConflict`)
   refuses removing a revision, run or attempt, changing a bundle, file list, author, proposal time, review, run
   record, attempt identity, redemption, abandonment or outcome, clearing an attestation, or removing a disclosure;
   a new revision that is not proposed with no review or attestation, a new attempt that is not unopened, unabandoned
   and without an outcome, session or report deadline;
   a revision status change that is not a legal transition (proposed to active only with an approving review,
   proposed to rejected only with a rejecting review, active to stale, frozen-after-failure or superseded, stale or
   frozen-after-failure to superseded; rejected and superseded are terminal); head and last reject are free.
   `CheckStorable` (`ErrInvalid`) refuses what a faithful read-back cannot
   return: nil records, a key that differs from the record, file bytes inside a revision record, undefined statuses or
   verdicts, false members of a disclosed set, attempt numbers that are not positive and increasing, a session,
   deadline, abandonment or outcome on an unopened attempt, any string with invalid UTF-8 or NUL (file bytes exempt)
   and any time outside years 1..9999 or finer than a microsecond, and an issue or attempt number past `math.MaxInt32`. Neither error names a value. `CheckStorableFiles`
   covers blob paths and kinds, and `PutFiles` runs it before any statement.
5. **The store's clock is UTC at microsecond precision** so a stored time round-trips unchanged.
6. **`New` refuses a non-durable backend** with `ErrNotDurable` unless `Config.AllowNonDurable` is set (tests and development
   only). `memholdout` is not durable, and production wiring must not set the flag (WI-24).
7. **Lookups of unrepresentable text are not-found.** `RunSuite`, `AssignmentBound`, `SuiteOfRun` and `Files` answer
   not-found, with no error and no query, for text that no record could hold. A runner sending `"a\x00b"` gets the
   uniform denial.

### Tables, triggers and grants (migration 0006)
- **Mutable:** `holdout_suites` (head, last_reject) and `holdout_revision_status`. The runtime role has SELECT, INSERT
  and UPDATE on them and nothing else.
- **Insert-only:** `holdout_revisions`, `holdout_reviews`, `holdout_attestations` (replaced by inserting the next
  `seq`; the highest wins), `holdout_disclosures`, `holdout_runs`, `holdout_attempts`, `holdout_redemptions`,
  `holdout_abandonments`, `holdout_outcomes`. Each has the `forbid_change` row and statement triggers of 0001, ENABLE
  ALWAYS as in 0002, and SELECT and INSERT only for the runtime role. `Open` refuses a schema in which one is missing,
  disabled or different (`protectedTriggers`), and the grants are part of the runtime allowlist.
- **Blobs:** `holdout_blob_sets` and `holdout_blob_files` have SELECT and INSERT for the runtime role and **no
  triggers**: the revision is a content address over the bytes, so a changed blob is caught when read, and the owner
  must be able to purge a secret that was spilled into a bundle by mistake. A purged blob fails closed: `Open` and
  `Read` release nothing and the attempt stays unredeemed.
- A run's own `RunRecord` fields are stored as `rec_*` columns apart from the key columns, and the bundle and file
  list are jsonb through private DTOs (`"v":1`, unknown fields refused), compared after encoding so nothing is stored
  that does not read back identically. The domain types carry no JSON tags. Times are UTC; a zero `ReportBy` is NULL.
- After the diff is written the suite is read back in the same transaction and compared with the state the function
  asked for, so a column that is dropped fails the update instead of the next read.

### Pools and the connection budget
The backend runs on its own pool (`Config.HoldoutConns`, default 4, application name `lightsout-holdout`). A holdout
function calls the intent source, which reads through the worker pool, so sharing one pool could starve the lookup a
holding transaction waits on. Open establishes and keeps every holdout connection (never recycled) and fails if it
cannot. The server's `max_connections` and the role's `CONNECTION LIMIT` must cover `MaxConns + ReservedConns +
HoldoutConns` per process. The pool sets `log_parameter_max_length_on_error=0` (PostgreSQL lets any role set it) so a
failed statement does not log bound private bytes.
The revision limit is read from the control-plane row through the main pool while a holdout transaction is open, so the pool
order is the holdout pool, then the main pool, never the reverse (`TestHoldoutSuiteCapLimits_PG`).

### Reads, errors and wiring
- `View` is one REPEATABLE READ READ ONLY snapshot. A read that fails inside a function sets a sticky error that fails
  the whole call and makes index lookups answer "taken".
- `holdoutErr` never wraps the driver's error and never logs. A unique violation is `ErrConflict` naming only the
  constraint; deadlock, serialization failure and lock timeout are `store.ErrRetry`; unrepresentable values and check
  violations are `ErrInvalid`; anything else is the SQLSTATE alone.
- **Production auditor wiring.** `Config.Audit` is `audit.New(st.Denials())`: denials, refusals and read entries go to
  the denial chain over the reserved pool. Write `ok` and `abandoned` entries go to the decision chain through the
  backend's transaction, so they commit with the state.

### Residuals accepted for v1
- **Same-suite serialization spans the intent lookup.** The suite gate and row lock are held while the function calls
  the intent source, so a second writer of that suite waits (holding no connection) and gives up as `store.ErrRetry`
  after `LockTimeout`. Other suites are affected only through the `HoldoutConns` bound on concurrent busy suites per
  process and the decision-chain head lock, which covers only the final staged appends and the commit, not the
  function, writes, reload or verify (see "Revisions for WI-21d").
- **A View snapshot is held during the intent lookup**, at most `IdleInTxTimeout` (60s by default).
- **Holdout bytes are readable by the runtime role and present in backups (v1).** Operators should set
  `log_parameter_max_length` (and `log_statement` off) on the server so private bytes stay out of its log.
- **Status, head and last_reject are mutable for the runtime role.** The code-level transition rules of
  `CheckAppendOnly` apply to every backend, but there is no database-level transition trigger, so a compromised runtime
  role could still write any status. A trigger is a residual tracked as a follow-up.
- **A holdout write must not run inside a `store.Tx` that has appended a decision.** It takes the decision chain's head
  lock in its own transaction, so it would wait on the caller's lock until `lock_timeout` and return `store.ErrRetry`.
- **Read entries use the reserved pool**, the same as denials.
- **`memholdout` flushes success entries before its own checks** (test-only), because its transaction is not an auditor.

## Revisions for WI-21d (2026-11-27)
WI-21d fixes the three findings of #84 in the PostgreSQL backend (INT-6, NFR-4, NFR-5, SEC-1). They replace the
conflicting parts of the WI-21a section.

1. **The transaction's Auditor stages records.** `Append` keeps a copy and returns the zero `Entry`; `Update` appends
   the staged records to the decision chain after the writes, the reload and the verify, right before commit. The head
   lock therefore covers only the appends and the commit, not the function, the writes, the reload or the verify. This
   fixes contract items 1 and 3 and the first residual of #84. A record that cannot be appended (invalid, lock
   timeout) fails the call as `ErrAudit` and rolls the state back, so an entry and its state still commit together.
2. **A write that stores nothing rolls back.** If the diff is empty and no blobs or staged entries were written, `Update`
   returns without committing, so a refusal leaves no `holdout_suites` row. The upfront `INSERT ... ON CONFLICT DO
   NOTHING` and the `FOR UPDATE` stay, so serialization across processes is unchanged.
3. **No reload when nothing was written.** The transaction is the same, the row is locked and no statement ran, so
   verify compares the requested state with the loaded one.
4. **The write path compares through a canonical form and `reflect.DeepEqual`.** Empty slices and maps are nil and times
   are UTC; every field is compared, so a field storage drops is still a difference. go-cmp is test-only, and a test
   checks that no production file in `pgstore` imports it.

Residual: a suite's own writes still reload the whole suite, so one large suite slows only its own writers. Capping
revisions and metadata was a follow-up, done in WI-21k (see "Revisions for WI-21k").

## Revisions for WI-24 (2026-11-27)
WI-24 adds what Acceptance needs of the store (PIP-3, PIP-15, SEC-11). They add to the WI-21d text.

1. **`Outcome.Symptoms`.** An outcome carries one public symptom per failed scenario, from the closed set
   `behavior-mismatch`, `unexpected-error`, `timeout`, `candidate-unavailable` and `not-run` (`holdout.Symptom`). A pass
   has none. `RecordOutcome` refuses (`ErrDenied`, reason `bad-outcome`) a pass with symptoms, a symptom outside the set,
   a symptom for a scenario that did not fail, and a failure that does not name exactly one symptom per failed scenario.
2. **A failure names at least one failed scenario.** `{Passed: false, FailedScenarios: nil}` is now the `bad-outcome`
   denial: a failure that says nothing is not evidence.
3. **The legacy rule.** An outcome stored before migration 0012 is a failure with failed IDs and no symptoms. It loads
   with an empty map. `CheckStorable` allows a failure with an empty map (so a suite with pre-0012 failures never wedges
   on `Update`) and refuses a partly covered one. `CheckAppendOnly` treats a changed symptom as an outcome change
   (`ErrConflict`).
4. **`Reader.Bindings()`** returns a deep copy of the revision's scenario bindings, so the runner can check a driver's
   report against the bound scenarios. The result is private (entry and case IDs) and must never be logged.
   **`Reader.Pins()` and `Reader.ReportBy()`** return the run's public pins (run, suite revision, intent revision, candidate
   SHA, artifact digest, switch config digest, switch key and the canonical switch config; deliberately no assignment) and the attempt's report deadline, so the runner can
   check its job against the grant and bound the driver by the deadline. The store already refused a job with other pins
   in `OpenPinned` (reason `pins`); the runner's comparison is defence in depth.
5. **`RunResult` and `SettleRun`** (scheduler only, uniform `ErrDenied` for every other role before any backend read; an
   unknown run or another repo's run is `ErrNotFound`, audited as a denial with the install-level subject).
   `RunResult` is the public view of a run: the pins `IssueGrant` stored, the bound scenario IDs, each attempt's timing and
   state, `FailedScenarios` (sorted union over every recorded failure) and `Symptoms` (from the lowest-numbered failing
   attempt per ID). **Finality** is computed from persisted state only: a run is final when an attempt recorded a failure,
   or the current (last) attempt recorded a pass and every other opened attempt has an outcome or is abandoned. A fenced
   attempt that never opened never blocks, because `Open` is current-only. `Passed` is final with no recorded failure.
   `Settleable` says an opened, unrecorded, unabandoned attempt is at or past `ReportBy` by the store clock.
   `SettleRun` marks exactly those attempts of the run abandoned (an `abandoned` audit entry each, like
   `abandonedOrBlocked`, and a `settle-run` entry) and returns the result computed after. A pass whose fenced attempt is
   still inside `ReportBy` is not final, so only `SettleRun` after the deadline lets it count, and after it that
   attempt's `RecordOutcome` is refused `late` whatever the caller's clock says (a stepped-back clock cannot land a
   failure on a pass that qualified a feature).
6. **Migration 0012** creates the insert-only `holdout_outcome_symptoms` (run, attempt, scenario, symptom), with the
   append-only triggers (`ENABLE ALWAYS`) and `SELECT`/`INSERT` grants of 0006. There is no `CHECK` on the symptom's
   values (the vocabulary is Go's); the shape check only keeps free text out of the column. Symptom rows are written in
   the same step as their outcome; a load without them gives an empty map.

## Revisions for WI-24ck (2026-11-30)
WI-24ck fences `RecordOutcome` on the installation's halt state inside the write's own transaction (SEC-6, PIP-3, NFR-5).

1. **`Config.Halt` is required** (`holdout.HaltState`, which `*halt.Gate` implements). `New` refuses a nil one.
2. **A durable backend's `WriteTx` is a `RowsTx`.** `Rows()` returns a `store.SharedReader`; a `GetForShare` through it
   holds its lock until the write commits or rolls back, so a halt transition (`FOR UPDATE`) waits for the write. This
   co-locates a durable holdout backend with the control plane's `state_rows` for the halt row only. It is enforced by the
   backendtest rule `DurableWriteTxReadsRows` and by a runtime fail-closed check: when the backend is durable (it
   implements `DurableBackend`, or `AllowNonDurable` is not set), a write
   transaction that is not a `RowsTx` makes `RecordOutcome` fail with `ErrHalted` before it records anything.
3. **pgstore serves only `KindHalt`, and only on the write transaction.** View's transaction is REPEATABLE READ and READ
   ONLY, where `FOR SHARE` errors, so its `ReadTx` is not a `RowsTx`. A read of any other kind is refused with a plain
   error that is not sticky. A missing row is `store.ErrNotFound`; any other failure is sticky and fails the write.
4. **Lock order:** suite row `FOR UPDATE`, then the halt row `FOR SHARE` (inside `fn`), then the decision chain's head,
   then commit. The halt transition takes the halt row `FOR UPDATE` and then the chain head, so the two cannot deadlock.
5. **`ErrHalted` and the check order.** The halt read is the last check, right before the commit, so every other refusal
   (including a replay as `recorded`) is decided first. `ErrHalted` does not wrap `ErrDenied`, but the refusal is recorded
   on the denial chain with reason `halted` (halt state read as halted) or `halt-unknown` (state could not be read: fail
   closed, and a halt read error that wraps `ErrRetry` is still `halt-unknown`). A refused record leaves the attempt opened and recordable until `ReportBy`. A failure that is
   refused does not freeze the revision.
6. **Rejected alternatives.** A halt epoch stamped at check time and compared at commit leaves a gap between the compare
   and the commit; the share lock closes it. A backend-owned `Fence` port would push halt knowledge into every backend;
   the `RowsTx` seam keeps it to one read-only row.

## Revisions for WI-24ca (2026-11-30)
WI-24ca ends an acceptance attempt early when it will record nothing, so a fenced, dropped or failed attempt stops holding
the run, the successor's INT-9 approval and the time to page (PIP-15, P6, SEC-6). The items below replace the conflicting
parts above, including two earlier statements: WI-24cd's "a pins refusal does not spend the attempt" (item 2) and
WI-24ck's "a refused record leaves the outcome slot open until `ReportBy`" (item 3).

1. **`Store.ReleaseAttempt(ctx, cred, runID, attempt, cause)`** ends an opened attempt. Only an acceptance runner (the
   assignment's credential, in the session that opened the attempt) may call it, with `ReleaseFenced` or
   `ReleaseUnavailable`. Any other cause, including `pins`, is `ErrInvalid` before any backend write, with a `refused`
   audit entry. Causes: `fenced` (a halt, a fence or a shutdown cut the run short, or the store refused the record on a
   halt) and `unavailable` (the runner or its driver could not produce a report, or an Open may have committed without
   the runner getting a Reader). The check order inside the write is: not opened (`not-opened`), another session
   (`session`), an outcome exists (`recorded`), the same cause (a repeat: success, no state change, an `ok` entry with
   `repeat=true`), another cause (`released`), then abandoned or at or past `ReportBy` (`late`). Every refusal is the bare
   `ErrDenied` with that audit reason. A success writes an `ok` `release-attempt` entry with the cause and sets
   `Released` and `ReleasedAt` (the store clock). It does not read the halt state: it records no outcome, grants nothing,
   cannot make a run pass and only removes the attempt's ability to record, so it is allowed while halted, like `SettleRun`.
2. **`OpenPinned` releases a mismatched job.** A job whose pins differ from the grant is still refused as `pins`
   (after the unknown-run, fence, assignment, reuse, released, expiry, usability and session checks), but the attempt is
   now released with cause `pins` in the same transaction, with a `released` audit entry. It stays unopened: no session,
   no `ReportBy`, no file read and no intent check. This **replaces WI-24cd's "does not spend the attempt"**: the
   scheduler moves on and pages within its backoff, not after `GrantTTL`. It still never blocks a successor approval. An
   expired, fenced or reused attempt with bad pins keeps its own reason and is not released.
3. **`RecordOutcome` releases a halted refusal.** When the halt state reads as halted, the refusal still records no
   outcome and is `ErrHalted`, but the attempt is released `fenced` in the same transaction with a `released` entry. This
   **replaces WI-24ck's "leaves the outcome slot open until `ReportBy`"**. A halt-unknown refusal still leaves the attempt
   opened and rolls back; the runner releases it with `ReleaseAttempt`. `ErrHalted` still proves nothing was recorded.
4. **The `released` refusals.** `Open` and `OpenPinned` refuse a released attempt as `released` (before the expiry
   check), and `RecordOutcome` refuses one as `released` (after `recorded`, before `late` and before the halt read).
5. **Finality, `SettleRun` and INT-9.** A released attempt is never unsettled: it does not block `Final`, is never
   `Settleable`, and `SettleRun` does not abandon it. `abandonedOrBlocked` skips it, so a released attempt does not block
   the approval of a successor revision.
6. **Append-only and storable rules.** `CheckAppendOnly` refuses a release that changes or clears (cause or time), a new
   attempt born released, and an attempt released in the same write that gains an outcome or an abandonment.
   `CheckStorable` refuses a cause that is not defined, a cause without its time or a time without its cause, a release
   together with an outcome or an abandonment, a release on an unopened attempt for any cause but `pins`, and a time with
   sub-microsecond precision or outside years 1 to 9999. The backendtest conformance suite covers each.
7. **Migration 0015** creates the insert-only `holdout_releases` (run, attempt, cause, released at), with the
   append-only triggers (`ENABLE ALWAYS`) and `SELECT`/`INSERT` grants of 0006. There is no `CHECK` on the cause's values
   (the vocabulary is Go's); the shape check only keeps free text out of the column. There is no cross-table trigger for
   exclusivity with outcomes and abandonments: `CheckStorable` and `CheckAppendOnly` refuse it on every write, whatever
   code produced the state. There is no backfill: an attempt stored before the migration was never released.
8. **Rollback fails closed.** An older binary refuses to start against the newer schema (`checkApplied` refuses a
   schema newer than the binary knows), so it cannot ignore `holdout_releases` and treat a released attempt as open.

## Revisions for WI-24cka (2026-11-30)
WI-24cka fences `Open` and `OpenPinned` on the installation's halt state the way WI-24ck fenced `RecordOutcome` (SEC-6, PIP-3,
NFR-5). SEC-6 stays partial: the merge window (WI-18u) and the session-fence wiring (WI-31, WI-33a) remain.

1. **The halt read is in the Open write's own transaction.** `Open` and `OpenPinned` read the halt row through `RowsTx`
   under a shared lock, with the same lock order as item 4 of WI-24ck (suite row `FOR UPDATE`, then the halt row
   `FOR SHARE`, then the chain head). A halt transition therefore waits for an in-flight Open, and an Open that starts
   after the halt reads it and opens nothing. The read is the last check, after the intent check and the file load, so
   every other refusal (including a replay as `reused`) is decided first.
2. **Refusals are `ErrHalted`**, which does not wrap `ErrDenied`, audited with reason `halted` (read as halted) or
   `halt-unknown` (could not be read, fail closed). A durable backend whose write transaction is not a `RowsTx` fails
   closed the same way, before any halt read.
3. **The attempt stays unopened and unreleased.** The refusal sets no `Opened`, `Session` or `ReportBy`, returns no
   Reader and appends no success entry. It is not released because `CheckStorable` refuses a release of an unopened
   attempt for any cause except `pins`, and because it does not need one: an unopened attempt holds nothing (it blocks no
   approval and no outcome), it still expires at `GrantTTL` like any unopened grant, and the scheduler sends the same
   attempt again after the resume (the halt is credited, so it is not charged). `ErrHalted` from an Open proves nothing was opened.
4. **A pins mismatch while halted** is decided before the halt read, so it still releases with cause `pins`.
5. **Rejected alternative: release the refused attempt `fenced`.** It would need a storable and append-only rule change (a
   release of an unopened attempt), and it would burn the attempt, so the run would need a new grant after every halt
   that happened to land on a dispatch.
6. **Caller rule.** `Open` must not be called while the caller holds the halt row's update lock in another transaction.

## Revisions for WI-21c (2026-12-01)
WI-21c makes PostgreSQL refuse the holdout states a compromised runtime credential could otherwise write, and bounds the blob-set file
count (INT-6, INT-9, SEC-1, SEC-11). It replaces the WI-21a residual "Status, head and last_reject are mutable for the runtime
role" for the status column. Head and last_reject stay mutable (see item 5).

1. **Migration 0017 adds two guards.** `holdout_status_guard` runs on `holdout_revision_status`: a row is born `proposed`, its
   key never changes, and the status moves only along proposed -> active (needs an `approve` review row) or rejected (needs a
   `reject` one; a missing review refuses), active -> stale, frozen-after-failure or superseded, and stale or
   frozen-after-failure -> superseded. `holdout_outcome_guard` runs on `holdout_outcomes`: no outcome for a released attempt, no
   pass that names a failed scenario, and no pass on an attempt that has a later one. Both triggers are `ENABLE ALWAYS`, the
   functions are `SECURITY INVOKER` with a pinned `search_path`, and `Open` refuses a schema where either trigger or function is
   missing, disabled or different. A refusal raises `restrict_violation` (SQLSTATE 23001) with a static message, which
   `holdoutErr` maps to `ErrConflict`.
2. **Write order.** The store inserts a new review before it updates the status of an existing revision, because the status
   trigger reads the review row. "Review and activate" still commits in one write.
3. **`CheckAppendOnly` mirrors the outcome guard.** An outcome that appears in a write is a pass only on the run's last attempt
   in the new state and only with no failed scenario. A fenced attempt may still report a failure. `RecordOutcome` already refused
   both; the rules now hold for any backend, and the shared conformance suite checks them for memory and PostgreSQL.
4. **Blob-set bounds.** `holdout_blob_sets.file_count` has a `CHECK` of at most 1024, which equals `holdout.MaxFiles`.
   `holdout_blob_files.bytes` has a `CHECK` of at most 4194304 bytes, which equals `holdout.MaxFileBytes`, `path` has a `CHECK` of
   at most 4096 bytes, which equals `holdout.MaxPathBytes` (and pathglob's path limit, pinned by a test), and `kind` has a `CHECK`
   that it is `test`, `fixture` or `assertion`. All are validated, so a store that already holds a violating set must have it
   deleted before the upgrade. The read fails closed whatever the database holds: `Files` refuses a count outside 0..MaxFiles
   before it allocates. Its aggregate query then refuses a set by its row count, file sizes, sum, path lengths and kinds before
   it fetches any row contents. The scan loop applies the same bounds and refuses a row inserted between the queries (Update
   runs at READ COMMITTED) after fetching it. `CheckStorableFiles` refuses count, size, sum, path and kind with `ErrInvalid`
   before any statement, so every backend agrees.
5. **New v1 residual: consistency, not authorship.** The database checks that a state is reachable, not who wrote it. A
   compromised runtime credential can still forge a fully consistent history: an approving review under any principal followed
   by activation, a new attempt with a redemption and a pass, a head and last_reject of its choice, and audit entries through
   `audit_append`. Detection is the audit chain's external checkpoints. Prevention needs a definer-only write path or signed
   decisions, which is not v1. There are no release, abandonment, review or symptom guards. A forged release or abandonment can settle
   a pending opened attempt and so suppress the failure it would have reported, because a later attempt's pass then makes the run
   final. A forged review can activate a revision. Both fall within this same compromised-credential residual. `CheckStorable`
   still refuses an unstorable state on the next Update.

## Revisions for WI-21b (2026-12-01)

1. **Head-only grants.** `IssueGrant` refuses a revision that is not the suite's head with `ErrSuccessorPending`, which wraps
   `ErrState`; the audit reason is `successor-pending`. This covers first and replacement attempts. The invariant: `Propose`
   requires `Parent == Head` and refuses a child of a proposed head, `Reject` resets the head to the parent, and approval
   supersedes the parent. So a usable revision that is not the head always has a proposed successor as the head, and any other
   case fails closed. Without this, a live scheduler could keep issuing replacement attempts and restart the report window
   every time, so the successor's approval never found a quiet moment. `Open` is unchanged: the runner needs no new refusal
   class, and an attempt granted before the proposal can still open. The delay stays bounded by `GrantTTL` plus
   `MaxRunDuration` per already-issued attempt.
2. **The scheduler waits instead of abandoning.** On `ErrSuccessorPending` the replacement-attempt branch waits with
   `suite-not-eligible`. Approval supersedes the revision, so the next grant is `ErrState` and the run is abandoned and
   restarted on the successor. Rejection makes the revision the head again and the run continues.
   Before taking an admission slot, the retry branch (`successorPending` in `internal/acceptance/schedule.go`) reads `Status`
   and waits with `suite-not-eligible` only while the head is a proposed direct child of the run's revision
   (`Head != rev && Status == proposed && Parent == rev`). In two cases the revision is already superseded, so the grant
   returns `ErrState` and the run is abandoned and restarted: an approved successor that is not yet eligible (for example
   its intent edit is pending), and an unreviewed grandchild proposed on top of an approved successor. The post-grant
   `ErrSuccessorPending` branch stays as the race backstop.
3. **Finality (the old D5)** is resolved by WI-24 item 5 (`RunResult.Final`, `SettleRun`). Nothing changes here.
4. **Public `LeakCheck` paths** use the repository path rule plus no control characters (C0, DEL, C1), no line or paragraph separators and no bidi
   controls (overrides, isolates and directional marks such as LRM, RLM and ALM). Other zero-width characters (ZWSP, ZWJ, ZWNJ) stay legal. They name files of the managed
   repo's public regression PR and are never materialized, so the private rules (NFC, colons, invisible characters, short
   names) do not apply. The private short-name rule is now anchored: "~" and digits followed by a dot or the end of the
   component. This replaces round 2 item 6's "(~ and a digit)", so "v~2_test.go" is legal and "GIT~1" and "LONGNA~2.go" are not.
5. **Residual.** memholdout's `WriteTx` is not an `Auditor`, so a failed later append in the same flush can leave an earlier
   "abandoned" entry behind and duplicate it on the next call. It is test-only; pgstore stages entries in the write's
   transaction, so they roll back together.

## Revisions for WI-21f (2026-12-01)
WI-21f runs the Store-level scenarios on PostgreSQL too (INT-6, INT-9, SEC-11, NFR-4).

1. **One suite, two backends.** The scenarios that build a `holdout.Store` over a backend live in
   `internal/holdout/holdouttest`, parameterized by a `NewBackend` factory that returns the backend, the configured auditor
   and an `Entries` reader. They run on `memholdout` (`TestStoreSuite` in `internal/holdout`) and on PostgreSQL under the
   runtime role (`TestHoldoutStoreSuite_PG` in `pgstore`). `Entries` is ordered within each audit chain only: on PostgreSQL it
   concatenates the denial chain (denials, refusals, read-path entries) and the decision chain (success entries of updates), and a
   scenario filters by target instead of indexing across chains.
   Tests that need only functions and constructors stay in `internal/holdout`.
2. **Wrappers keep the backend's capabilities.** Fault, counting and gating wrappers rebuild the transaction through
   `wrapTx`, which exposes `Auditor` and `RowsTx` exactly when the inner transaction does, and `wrapBackend`, which keeps
   `DurableBackend`. A scenario that needs a plain transaction or its own auditor says so with a dedicated fake
   (`plainBackend`, `rowsBackend`, `txAuditBackend`), so each routing assertion holds on any backend.
3. **Audit-failure injection covers both auditors.** Arming the failing auditor fails the configured one and, through a hook on
   the wrapped transaction, the transaction's own `Append`, so a scenario cannot pass on one backend because its entries took
   the other path. On PostgreSQL that `Append` only stages, so the suite covers how the Store handles a failed append. The
   backend's commit-time append failure is covered by `TestHoldoutOpenAuditFailureReleasesNothing_PG` and
   `TestHoldoutProposeReviewAuditFailureStoresNothing_PG` in `pgstore`, which hold the decision-chain lock so the commit-time
   append fails.
4. **`StagedAuditPairsWithState`** checks that a committed write has exactly its success entries and a refused or failed write
   has none: a refused review, an audit failure, a backend read fault during `Open`, and a commit-time `ErrConflict`. The last
   case runs only when the backend's `WriteTx` is an `Auditor`, because memholdout flushes its success entries before its own
   checks (the residual in WI-21b item 5). A test over a deliberately leaky transaction auditor proves the check can fail.
5. **Which NFR-4 claim.** NFR-4 is cited for the audit-pairs-with-state reading: a committed write has its success entries,
   and a refused or rolled-back one has none. The PRD's edit and delete clause is covered by the existing `audit` and
   `pgstore` append-only tests and is not advanced here.

## Revisions for WI-21k (2026-12-01)
WI-21k bounds what a prompt-injected QE agent can grow through propose and reject cycles, and sizes the run budget against the
suite the store accepts (INT-6, SEC-1, PIP-15, P6).

1. **Two caps.** A suite holds at most `MaxRevisions` (64) revisions of any status, and a bundle's metadata is at most
   `MaxMetadataBytes` (512 KiB). The metadata measure is every text field except file bytes (repo, parent, intent revision,
   each scenario's ID, layer, entry and private case IDs, and a correction's replaces, failed run and reason) plus, per file,
   its path, its kind and 64 bytes for its digest. `Bundle.validate` checks the measure last, so an oversized bundle is
   `ErrInvalid` before any backend call. The stored record measures the same: its bundle plus its `FileMeta`.
2. **The reload bound.** Every write reloads the whole suite. With the caps, the revisions' metadata is at most
   64 x 512 KiB, about 32 MiB per suite, plus the runs, which the next item leaves uncapped.
3. **`ErrLimit` and the "limit" reason.** `Propose` on a suite that holds `MaxRevisions` revisions returns `ErrLimit`. It is
   a plain refusal inside the write: nothing is stored, and the audit log gets a "refused" entry with reason "limit". The
   count includes rejected and superseded revisions. A suite at the cap is closed to every proposal, a Correction of a frozen
   head included, because `ErrLimit` is checked before the parent, conflict and freeze checks. The holdout tables are
   append-only and no reset exists. The caller must treat `ErrLimit` as terminal for the suite and escalate it (block the
   feature and page the owner; P6). The owner recovery path is follow-up WI-21ka.
4. **`LayerCaps`.** `Config.LayerCaps` (layer name to the most scenarios it may take) is required and validated by `New`
   (non-empty, token names, each cap 1..`MaxScenarios`), and `New` keeps a clone. `Propose` refuses a bundle that binds a layer
   with no cap or more scenarios than its cap, as `ErrInvalid` with a fixed text that names no layer or case, after validation
   and before any backend read. A layer not in the map takes no scenarios.
5. **`CheckStorable`.** It refuses more than `MaxRevisions` revisions and any revision whose metadata is over
   `MaxMetadataBytes`, so every backend agrees (`backendtest` has both cases).
6. **The pgstore load guard.** `loadRevisions` reads at most `MaxRevisions+1` rows and fails when it sees more than
   `MaxRevisions`, so a suite forged past the cap makes View and Update fail closed instead of loading without bound.
7. **The driver sizes against the caps.** `driver.Budget.LayerCaps` is the same value as `holdout.Config.LayerCaps`.
   `CheckBudget` refuses invalid caps, a capped layer with no `Deps.Bounds` entry, and caps whose worst case (per layer,
   `ceil(cap / parallelism)` rounds of `ScenarioTimeout`, summed, saturating) plus `ProvisionTimeout`, `MinTestBudget` and
   `RecordMargin` exceeds `MaxRunDuration`. A suite the store accepted under caps that `CheckBudget` accepted then fits, with
   `MinTestBudget` of slack for the overhead before `Provision`. The run-time rule and `acceptance_suite_budget_short` stay as
   the backstop for a configuration mismatch or a slow start.
8. **WI-24b must pass one `LayerCaps` value to both** `holdout.Config` and `driver.Budget`. Two values that differ defeat the
   sizing, and nothing in the code can tell.

Residuals: a suite at the revision cap is closed for good, a frozen head's Correction included, until an owner raises its limit
("Revisions for WI-21ka"), so a caller must escalate `ErrLimit`; runs per suite are not capped (the scheduler creates them and the repair cap bounds them); a cap lowered after a
proposal is caught only at run time (the stored suite keeps its bindings, and the driver's backstop releases it unavailable);
a forged oversized jsonb row stays within the WI-21c compromised-credential residual (the owner role can write anything, and
the load guard refuses the revision count only).

## Revisions for WI-21ka (2026-12-01)
WI-21ka gives the owner a way out of a suite that holds its revision limit, and tells the owner when a suite is stuck there
(PIP-15, INT-9, SEC-10, P6). It changes the first item of "Revisions for WI-21k": the limit is no longer one number.

1. **The numbers.** `MaxRevisions` (64) stays the absolute ceiling: `CheckStorable`, the pgstore load guard and `CheckBudget`
   size against it, and none of them change. `BaseRevisionLimit` (32) is the limit of a suite nobody raised, and
   `RevisionRaiseStep` (16) is what one raise adds, so a suite goes 32, 48, 64 and no further. A test pins
   `(MaxRevisions - BaseRevisionLimit) % RevisionRaiseStep == 0`. The ceiling stays 64 because the reload bound (the whole
   suite is loaded on every write, about 32 MiB at 64 revisions) does not move with an owner's decision.
2. **The unlocked monotonic read.** `Config.Limits` (`RevisionLimits`, required) reports the current limit. `Propose` reads it
   only when the suite already holds `BaseRevisionLimit` revisions, and uses the base without a read below that. The read has
   no lock and runs in a transaction of its own (`suitecap.Limits`). A raise only increases the limit, so a stale read is never
   higher than the current one and can only refuse a revision that the current limit would take; it can never admit a revision
   the owner did not allow. That is why the read needs no `FOR SHARE` and no `RowsTx`, and why `pgstore` does not change. A
   read error, or a value outside `[BaseRevisionLimit, MaxRevisions]`, aborts the call as an error that is not `ErrLimit`, so
   nothing is stored and no ok audit entry is written (`LimitOutOfRangeFailsClosed`, `LimitErrorFailsClosed`).
3. **Status.** `SuiteStatus` gains `Limit` and `AtLimit`. `Status` reads the limit inside the same `View` as the suite, after the
   snapshot and before the ok audit entry, with the same fail-closed rule; a denied caller never reaches the read
   (`StatusDeniedReadsNoLimit`). Because the limit is read after the snapshot, `AtLimit` may lag a raise but never reports a
   limit older than the revisions it was compared with (`StatusLimitReadAfterSnapshot`).
4. **The Stuck predicate.** `SuiteStatus.Stuck()` is `AtLimit && NeedsSuccessor && Status != StatusProposed`: no revision can be
   added, none awaits review and the head can't become eligible without a new revision, so only an owner's raise moves the
   suite. `NeedsSuccessor` is false for any pending edit (the production source reports no approved
   intent while one is unprocessed) and a missing but attestable attestation, which clear without a new revision
   (`StuckNeedsSuccessor`). It is true for a rejected, stale or superseded head, a usable head whose approved intent moved, and a
   usable head that can't be attested whatever the intent state, judged from the stored status (`st.Disclosed` is the smallest
   set an attestation may disclose); the `unattestable head` subtests `current intent`, `pending edit without approved intent`,
   and `pending edit with approved intent` cover it. A failing intent source is not a status at all: `Status` returns
   `ErrIntentUnavailable` instead (WI-21i). A frozen head at the limit is still eligible (a
   retry can run), so it is not stuck; the closed Correction route is noted by receipt only (see acceptance.md).
5. **The cap row.** The limit lives in `internal/suitecap`, in a `KindAcceptance` row with ID `cap:<64 hex>`, a SHA-256 over a
   domain string and the length-prefixed repository and issue number, so the 256-byte repository ID and any issue number fit
   `store.MaxKeyBytes`. The payload (`v`, `repo`, `issue`, `limit`, `raises[]`) is decoded strictly and validated: the limit must be
   the base plus one step per recorded raise, at most the ceiling, each raise must run exactly one step from the previous limit,
   and the row's repository and issue must be the suite's. A row that fails is an error, never a lower or higher limit. The
   feature's own acceptance row gets no field and the Raiser never writes it.
6. **Lock order.** `Propose` takes no `state_rows` lock for the limit. The Raiser's transaction takes the re-read subject, then
   the audit chain head (the authorization), then a compare-and-swap `Put` of the cap row (insert when none exists). Two raises
   that read the same state cannot both commit: the loser's `Put` conflicts and rolls back with its grant
   (`TestRaise_ConcurrentFirstRaisesCommitOnce`).
7. **The raise.** `acceptance.Raiser` (`/lightsout raise-suite-cap <revision>`, operation `raise-suite-cap`, role admin, scope
   repo, subject issue) is authorized at execution against the current install config. The revision is a digest of the feature
   node, the suite and the limit the suite holds now, so a raise for an earlier limit, another issue or another repository is
   stale.

Residuals: at `MaxRevisions` a suite is closed for good and the feature has to be filed again as a new issue (the receipts say
so); intake escalates by receipt only, because a feature that is not handed off has no acceptance row to page from; the QE tool
must treat `ErrLimit` as terminal at the ceiling and as "ask the owner" below it; the runtime role can edit `state_rows`, which
the decoder still caps (a forged cap row cannot raise the limit past the ceiling or off the step grid); a raise rolled back
by an authz failure after the grant is recorded leaves the denial in the audit log and no raise, so the owner retries from the
current receipt. WI-24b wiring: `Raiser.IssueVerbs` into the router, and `suitecap.Limits` into `holdout.Config`.

## Revisions for WI-21da (2026-12-02)
WI-21da guards the PostgreSQL write path that stages audit records (NFR-4, INT-6). It advances only NFR-4's audit-pairs-with-state reading, not its edit and delete clause, and only the
availability of INT-6's PG store writes, not its access clauses.

1. **Staging `Append` validates.** `holdoutWriteTx.Append` runs `audit.ValidateRecord` before it stages a copy. An invalid
   record is refused and sets the transaction's sticky error, which keeps `holdout.ErrAudit` and the `*audit.RecordError`, so
   the write fails even if the caller ignores the error. Before this, the record failed only at commit, after the function
   had returned. A transaction that has already failed refuses every later `Append` with its sticky error. The returned
   `Entry` is still zero, so a caller must not use its `Seq` or `Hash`. The `Backend` contract now says that a nil error from
   a staging `Append` means the record commits with the state or the whole write fails, and that the flush is the last step
   of the function: no I/O and no state change after it. `ValidateRecord` checks what `Log.Append` checks before sealing;
   only the entry time is left to `Append`.
2. **The flush-last scenario.** `FlushIsTheLastStepOfEveryWrite` runs the Store over a probe. The probe wraps the backend's
   write function and every collaborator (transaction methods, the configured auditor, the intent source, revision limits,
   halt state and verifier). Once the function appends its first audit record, any further I/O is a problem that names the
   call, and the state must equal its snapshot at that first append when the function ends. The scenario drives propose,
   review (reject and approve), attest, grant, open, a pins-mismatch release, record-outcome, release-attempt and settle-run
   with an abandoned attempt. After each Store call it requires that call's own success target(s) among the entries flushed by
   the write functions that call ran (a call may run a View and an Update), so a call that flushes nothing cannot pass on an
   earlier call's entry. The probe also watches reads through a `Rows()` reader taken earlier. `TestFlushProbe_FlagsWorkAfterFlush` shows the probe flags each violation.
3. **Staged then failed writes on PostgreSQL.** `TestHoldoutStagedThenFailedWriteLeavesNoEntry_PG` stages a valid record as
   the first step and then fails by one path each: a sticky read failure the function ignores, a function error,
   unstorable state (`CheckStorable`), a history rewrite (`CheckAppendOnly`) and a run ID conflict with another suite, refused by
   the diff write. Each leaves no entry and no state change, and a later write on the same suite commits exactly one entry.
   `TestHoldoutInvalidStagedRecordFailsAtAppend_PG` replaces the earlier test that expected the failure at commit.
4. **The drift guard and the `ReleasedAt` fix.** `TestCanonicalState_CoversEveryNormalizedField` walks `holdout.State` and
   compares every slice, map and `time.Time` field with the set `canonicalState` normalizes, so a new field fails the test
   until it is covered. `TestCanonicalState_EquatesEquivalentSpellings` gives each covered field an equivalent spelling (empty
   for nil, the same instant in another zone) and requires `holdoutVerify` to accept it, with two negatives that must still fail.
   The test found that `canonicalState` did not convert `AttemptState.ReleasedAt` to UTC. The Store sets it from its clock, so
   with a clock in another zone every release write would have failed verification as `ErrInvalid`. `canonicalState` now
   converts it beside `ExpiresAt` and `ReportBy`.

## Revisions for WI-21e (2026-12-02)

1. **The durability default is inverted.** `Config.RequireDurable` is now `Config.AllowNonDurable`, and `New` returns
   `ErrNotDurable` for a non-`DurableBackend` unless it is set. The default fails closed, so the in-memory backend cannot reach
   production by omission. Tests and development set it. `haltedIn` fails closed on a write transaction without `RowsTx` for any backend unless the flag is
   set and the backend is not a `DurableBackend`. The serve-level test that a factory built with `memholdout` fails stays with WI-24b
   ([#158](https://github.com/dark-ai-factory/lightsout/issues/158)).
2. **View failures on `Read`, `Status` and `LeakCheck` are audited.** A backend `View` error is now recorded as a refusal
   (`holdout.read`, `holdout.status`, `holdout.leak-check`) before the wrapped error is returned, as `RunResult` already did.
   A `View` failure before the success entry is written leaves no `ok` entry; an audit append that fails ambiguously (persisted, but the acknowledgement was lost) can leave both an `ok` and a refused entry.
3. **`SuiteOfRun` failures are audited.** `runSuite` (runner calls) and `schedulerRun` (scheduler calls) record a denial with the
   install-level subject and the refusal code of the error, so the entry reveals nothing about whether the run exists. The
   return value is still a wrapped backend error, not `ErrDenied`. An unknown run on the scheduler path is still not audited,
   and the runner lookup still costs the same for a known and an unknown run.
4. **Scope.** This advances only the audit-every-call reading of NFR-4. Its edit and delete clause is untouched. This item does not advance NFR-5: the authorization checks are unchanged, and a backend failure is only kept distinct from a denial.

## Revisions for WI-21g (2026-12-02)

1. **The suite repo and the workload repo follow the package text rule.** A suite whose repo fails it (empty, over
   `maxFieldBytes`, invalid UTF-8, or a C0 control or DEL character) is invalid, so its denial or refusal is audited under the
   install subject. A workload whose repo fails it, or whose non-empty `TemplateVersion` fails it, is unverified. Before, a C0 or DEL
   repo passed both rules: such a suite was audited under an issue subject, and a workload with that repo verified and could act
   on its own suite. Now the workload is unverified and the suite is invalid, so every such call is denied and audited under the
   install subject.
2. **`Config.Logger` is optional.** A failed denial or refusal append is logged at error level as `holdout_audit_append_failed`
   with `op`, `reason`, `audit_error` and `field` only, never the error text (SEC-1). The call's result still does not depend on
   the log. Serve wiring passes its logger in WI-24b ([#158](https://github.com/dark-ai-factory/lightsout/issues/158),
   `holdout-logger-wiring`).
3. **Scope.** This advances only the audit-every-call reading of NFR-4, not its edit and delete clause, and adds a SEC-11
   private-fixture denial negative test. No schema or migration change. `CheckStorable`'s suite rule (it calls `SuiteID.valid`) now also
   refuses C0 and DEL repos on the PG write and read paths. No migration is needed. No production binary constructs the holdout
   store or a holdout `Verifier` yet (WI-30), and forge repo IDs are built from numeric forge database IDs, so no stored suite
   can hold such a repo. A row like that would now read as `ErrInvalid`, and this is accepted.

## Revisions for WI-21h (2026-12-02)

1. **The issue node is the canonical audit subject ID.** The holdout store audited an issue subject with the issue number as
   its ID, while every other package uses the issue's forge node ID, which is stable across a transfer. Now an issue audit
   subject of the holdout store is `{issue, repo, node ID}`, and the number never appears as a subject ID. An investigator
   joins holdout entries to intake's by one ID (`TestHoldoutAndIntakeShareIssueSubject`).
2. **Bound once, on the first Propose.** `Config.Issues` (`holdout.IssueNodes`, implemented by `intake.Service.IssueNode`)
   resolves a suite's issue to its node. The first Propose that stores a revision writes it to the suite as `State.IssueNode`
   (migration 0018: `holdout_suites.issue_node`, with a trigger that refuses a change or a clear once it is set, as
   `CheckAppendOnly` does). It lives outside `SuiteID`, `Bundle`, `RunRecord` and every revision digest, so none of them changes.
3. **Only Propose consults the forge.** It resolves after authorization and the suite check and before any backend work, with no
   cache. Every other call (Read, Status, LeakCheck, AttestCoverage, Review, IssueGrant, Open, OpenPinned, RecordOutcome,
   ReleaseAttempt, RunResult, SettleRun) takes the node from the suite's stored state inside its own transaction. Runner and
   scheduler paths never do forge I/O, so a forge outage cannot keep a fenced failure from landing, and an audit label never changes
   an acceptance decision. `FencedFailureNeedsNoForge` proves it: a second Store over the same backend, whose resolver always
   fails, records a fenced attempt's failure, freezes the revision, releases an attempt and settles the run, with zero lookups.
   `RunnerPathsDoNoIssueLookup` and `DeniedCallerDrivesNoIssueLookup` prove the denial paths make none.
4. **Subject rules.**
   - Authorization-time denials (unverified, role, repo, assignment) use the install subject with the claimed suite in the
     `suite` attribute (quoted whole, and only for a valid suite). A denied caller drives no read, and its claim is untrusted, so
     the entry never names an issue.
   - Run-lookup denials (`runSuite`, `schedulerRun`: an unknown run, another repo's run, a failed index lookup) are the bare
     install subject with no `suite` attribute: they claim only a run ID.
   - An issue audit subject always names the node bound in stored state, and a call that has not read the state has no node.
     Propose keeps the node it resolved as a local value only. Its refusals before the transaction (an invalid bundle, a layer
     over its cap) and a backend failure before the transaction body runs are the install decision form with the `suite`
     attribute, even when the forge now reports another node. Inside the transaction, a success entry names the node (the one
     this Propose binds, if the suite had none). A commit failure on the first bind rolls the binding back, so its refusal is
     also the install form. `ProposeRefusalsNeverNameTheUnboundNode` and `FirstBindCommitFailureLeavesNoNode` pin this.
   - The `suite` attribute is the claimed suite quoted whole (`strconv.QuoteToASCII`) and never truncated, so two suites of one
     long repo stay distinct (`SuiteAttrIsNotTruncated`). The success form for an unbound suite is the repo subject with ID equal
     to Repo, the repository as a whole (`UnboundSuiteSuccessUsesRepoSubject`).
   - A call that read the suite's state names the bound node. A call whose backend failed before it read the state has no
     node, so its entry is the install decision form with the `suite` attribute. A refusal is never skipped for want of a node.
   - A suite with no bound node (never proposed, or stored before WI-21h) falls back the same way: install plus the `suite`
     attribute, never a refusal. A success entry cannot use the install subject (the audit log accepts a tool call only on a
     change, issue or repo subject), so a call that succeeds on an unbound suite (for example Status on a suite nothing was
     proposed to) is recorded on the suite's repo subject with the `suite` attribute.
   - An investigator finds an issue's holdout work by the node subject, and claims and calls on unbound suites by the `suite`
     attribute. Decision-form entries are denials.
5. **`ErrIssueUnavailable` (refusal code `issue-unavailable`) applies to Propose only.** It covers a port error, an issue that
   is gone, a pull request, a transfer, a node that is not storable text (empty, over 256 bytes, invalid UTF-8, a control
   character: the node is untrusted forge text, SEC-1), and a node that disagrees with the bound one. The last case is refused
   inside the transaction and audited under the bound node: the forge answered inconsistently, so Propose fails closed and the
   suite keeps the node it was first bound to.
6. **Transfer.** The bound node stays, because it is stable. Propose on the old number is refused with `ErrIssueUnavailable`
   (the number no longer resolves), while every other call keeps naming the same node.
7. **No backfill and no legacy numeric entries.** `holdout.New` has no production caller before WI-24b, so no suite rows and no
   numeric-ID entries exist. An empty node on a legacy row only makes its entries fall back to the install subject.
8. **Scope.** This advances NFR-4's audit-every-call reading (not its edit and delete clause) and AGT-6's "with the work item
   ID" clause for holdout calls. Wiring `Config.Issues` is WI-24b's ([#158](https://github.com/dark-ai-factory/lightsout/issues/158)).

## Revisions for WI-21i (2026-12-02)

1. `Status` and `Read` return `ErrIntentUnavailable` (refusal code `intent-unavailable`) when the suite has a head and the intent
   source fails. They never report that case as a stored status or as not-eligible.
2. The lookup runs before the ok entry, so a failure leaves only the refusal. A stored record whose suite differs from the authorized suite is refused with `ErrConflict` before any lookup, and
   every intent lookup is keyed by the authorized suite, never by the stored one.
3. An empty suite consults no intent source.
4. `effective` is pure: it takes the intent state as an argument, and the caller looks it up and fails the call when the lookup fails.
5. Callers: the intake `Handoff` already returns the error, with no receipt and no record. On the Start path the acceptance scheduler
   returns the error, so the pass fails and is retried and is not `wait suite-not-eligible`; its deferred cap-note logs record
   the class `intent-unavailable` (`statusErrClass`). The Raiser treats it as a raise that does not stand.
6. Tests: `StatusIntentFailureIsAnError`, `ReadIntentFailureIsAnError`, `TestHandoff_IntentSourceFailureIsAnErrorNotAWait` and
   `TestAcceptance_SuiteStatusIntentUnavailableIsNotAWait`.

## Revisions for WI-21j (2026-12-02)

1. The residual "Re-approval of an identical intent revision revives a revision bound to it" was wrong for a revision marked
   stale. It is rewritten under "Residuals accepted for v1" (two bullets, [#95](https://github.com/dark-ai-factory/lightsout/issues/95)).
   The design does not change: the doc now matches the code.
2. The rule: IssueGrant, Open/OpenPinned and AttestCoverage mark a revision stale when the approved intent moved or is
   absent (no approved intent and no pending edit), and only if it is stored as `active`. Status, Read and LeakCheck never mark. A `frozen-after-failure` revision is never marked.
   The mark is permanent: stale moves only to superseded.
3. Test: `StaleMarkIsPermanentOnReapproval` in the holdouttest conformance suite.

## Revisions for WI-21fa (2026-12-05)

1. The cause: `TestHoldoutStoreSuite_PG` caps open stores at 3 and frees each slot in `t.Cleanup`. A test with parallel subtests runs its
   cleanups only after they finish, and the subtests need `-parallel` slots. A test that held a store and started parallel subtests, or opened a
   second store while holding one, could therefore wait on tests that wait on it, and hang the package.
2. The rules: a test that holds a Backend from the suite's factory (i) opens no other Backend while it or any ancestor test holds one, (ii) starts
   no parallel subtest, at any depth, and (iii) calls `t.Parallel()`, if at all, before it opens a Backend. Without (iii), three siblings that open and then pause
   hold every cap slot, and a fourth sibling that opens before pausing blocks the parent's `t.Run` forever. Three scenarios were restructured to follow
   the rules: `proposeValidation` runs its subtests in sequence, `backendErrorsAreNotDenials` moved its body into a parallel `run lookup fails`
   subtest, and `statusHeadNumberIsStablePerRevision` split into the parallel subtests `revision chain` and `rejected roots`. The setups of
   `statusIntentFailureIsAnError` and the bind helper of `proposeRefusalsNeverNameTheUnboundNode` became methods, so the source check sees that the parent opens nothing. No assertion changed.
3. The guards: `holdouttest.Run` wraps the factory with a holder registry and fails a test that breaks rule (i) at runtime. `TestNoParallelSubtestUnderABackendHolder`
   parses the package's sources and fails on a breach of rules (ii) and (iii). The check is syntactic and best-effort: it treats as a holder any body
   that mentions `nb`, calls a function or method (matched by name) that opens, or calls something it cannot resolve (by name and kind) while passing a `*testing.T` parameter, and it treats
   an unresolved subtest function as parallel. Its known blind spots are a table field that shares its name and kind with a declaration (for example `tc.run` and a sequential method `run`), a helper that calls `t.Parallel()` after an open, and `holders.go`, which the check does not scan.
   `TestHolderViolations_FlagsPlantedSources` shows it flags planted breaches. The tests run on memholdout in `make check`, so the PostgreSQL run does not
   need to hang to find a breach. `TestHoldoutStoreSuite_PG` also bounds its wait for a free store at 5 minutes, so a breach the checks miss fails the test and names it. That wait is the backstop.
