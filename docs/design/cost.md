# Cost metering and notices (WI-35)

Implements COST-1 (the issue shows the estimated and actual cost; going over budget notifies the ideator and the code
owners, and never pauses work) and COST-5 (run records attribute tokens, GPU time and CI time to each feature, failed
attempts included; team and train totals reconcile to the run records), v1 phase. It is a library: nothing in production
calls it yet. The code is `internal/runrecord` (a leaf: the record, the ledger interface, an in-memory ledger and the
conformance suite), `internal/cost` (the meter) and `internal/cost/notify` (the notices). There is no HTTP API in this item.

## Run records

One record per launched agent session, and one per CI job execution (every attempt, merge-group runs included).

- `ID` is 64 hex digits of a SHA-256 over uvarint-length-prefixed fields, so no two field lists share a digest.
  A session is `("lightsout.cost.session.v1", requestID)`. A CI job is `("lightsout.cost.ci-job.v1", repo, runID, jobID)`.
  Each attempt of a job has its own job ID, so each attempt is its own record. A test pins the digests (`-update`).
- Fields: source (`session`, `ci-job`), source reference, repo, feature (the issue node), change, plan revision, train,
  team, role, outcome (`succeeded`, `failed`), `At` (UTC, microseconds) and usage (tokens, GPU seconds, CI seconds).
  `Validate` bounds every field (printable ASCII, lengths, tokens at most 1e12, GPU seconds at most 1e9, CI seconds at
  most 35 days), requires a feature or a train, a change only with a feature, and the per-source zeros: a session has no
  CI seconds, a CI job has no tokens or GPU seconds.
- **Insert-only.** `cost_records` (migration 0008) carries the append-only triggers (ENABLE ALWAYS) and the runtime role
  holds SELECT and INSERT only. CHECK constraints mirror `Validate`, so the database refuses a row that breaks an
  invariant even if the application is wrong.
- **Idempotency on source fields, first-write attribution.** `Append` of an existing ID compares only the source fields
  (ID, source, source reference, repo, outcome, usage). A match is a repeat: the stored record is returned and the
  attribution and `At` keep their first write. A mismatch is `ErrConflict` and nothing changes. So a replayed usage report
  never counts twice, a repo moved to another team keeps its past charges with the team that was charged, and two features
  that both run the same merge-group job count it once, under the first. The meter logs `cost_attribution_kept` at debug
  when a repeat's attribution differs.
- **The train tag.** A record has at most one train, and a train's total is the sum of the records tagged with it. A
  train-wide CI run has no feature. `SumBy(feature)[""]` holds the records with no feature.

## Reconciliation (COST-5)

For every filter and every dimension (feature, team, train), the sum of `SumBy(filter, dim)` equals `Sum(filter)`, and a
train's `Sum(Filter{Train})` equals its entry in `SumBy(Filter{}, train)`. Totals are computed from the records, never kept
as separate counters, so they cannot drift. Sums are checked: past `MaxInt64` the memory ledger returns `ErrOverflow`, and
PostgreSQL sums as `numeric` and maps a value above `MaxInt64` to `ErrOverflow`. `ledgertest.Run` holds the conformance
cases, and `TestReconcile_TeamAndTrainTotals` builds a mixed ledger.

## Trusted meter (SEC-1)

A usage report is untrusted input. Attribution (repo, feature, change, plan revision, train, role) comes from the
factory's own launch, bind and plan state, never from the report. Tokens and GPU seconds come from the trusted meter's
whole-session total (the WI-30 gateway, outside the sandbox), written once at session end, with the outcome from the
runtime's stop reason. The team is `quota.ChargeFor(install quotas, repo).Team` at record time.

## CI jobs

`RecordCIJobs` takes `forge.JobExecution` values. A job is skipped (and never hashed) if it is not in the attributed repo,
has no run or job ID, has no conclusion, has a zero time or ends before it starts. Conclusions: success and neutral are
`succeeded`; failure, cancelled and timed-out are `failed`; skipped carries no cost and is counted as skipped; any other
value is skipped. Duration is rounded up to whole seconds. A duration over 35 days cannot be real: it is counted as
anomalous, not recorded, and logged at warn with no values from the job. Errors are joined and the other jobs are still
recorded. The source reference is `ci:<run>/<attempt>/<job>`; an empty attempt is recorded by its job ID.

## Budgets

- **Feature.** The current plan's estimate against the all-time actual of the feature, failed attempts included. An
  estimate of 0 is a real estimate: any use is over it. CI time is compared as seconds against `CIMinutes*60` with checked
  arithmetic (`cost.Over`).
- **Team.** Only teams listed under `budgets.teams` in the install file (see install.md). The period is the UTC calendar
  month. Any dimension over its budget (CI against `ciMinutes*60`) posts one notice per (team, YYYY-MM). A repo no team
  lists has no budget; this keeps the design off the open question about default-team charging (#115).
- Neither pauses work. The notice says so: "Work continues: budgets are informational (COST-1)." COST-6 later lets a
  contract enforce a budget.

## The notice protocol

`Notify(node, charge)` (a `cost.Charge{Team, Period}`) checks the feature (skipped before a plan exists, as `intake.ErrStaleDraft` says, and when the
feature no longer stands) and, for a non-zero charge, the team in the charge's UTC month (`YYYY-MM`, validated; a zero charge skips the team check). The period comes from the charge, which comes from the stored record's time, never from the clock, so a breach found just after midnight or retried next month is still the right month's. `Report(node, milestone)` posts the estimate-versus-actual receipt once per (node,
plan revision, milestone); without a plan it shows the actual cost and "no estimate". Milestones are `merged:<change>`
and `accepted:<n>`. A nil result means the notice is posted or was already posted. `ErrInProgress` means
another caller holds it, so retry later; it is never reported as success. An empty node is `runrecord.ErrInvalid`, as are
empty feature, team and train keys in the `Meter` queries (an empty key never sums the whole ledger). A team notice
needs a record of the feature charged to that team in that month (`ErrInvalid` otherwise), so a caller cannot post a notice of a team
the feature never used. A nil install config is an error, not a panic.

Each notice is a `cost-notice` state row whose ID is 64 hex digits of a length-prefixed digest of the key (scope, node or
team, plan revision or month, milestone), so the length of a node ID cannot overflow the store's key bound. Its payload
(version 1, strictly decoded) holds the state (`pending`, `posted`), the rendered body, a lease, the comment ID and the
audit attributes.

1. Read the row first, before any forge read: `posted` is done (nil, and no forge call), and `pending` with a live lease
   belongs to another caller (`ErrInProgress`). Only then read the caller's issue, which must be an issue and not a pull
   request. With no row, the caller's issue must be bound as it lives now (`intake.NoticeSubject.Current`; otherwise
   `ErrMoved`, with nothing written and nothing posted). Render the body, then read the clock again and create the row
   `pending` with a lease of `LeaseTTL` (default 2 minutes) measured from that read, so a slow render cannot create a
   lease that is already over; a caller that loses the create gets `ErrInProgress`. The payload records the (repo,
   number) of the issue the body was rendered for. `pending` past its lease is taken over by a
   compare-and-swap that extends the lease (a lost swap is `ErrInProgress` too). The stored body is posted only if the stored
   issue still lives at the (repo, number) it was rendered for and is `Current`. A team notice whose stored issue is
   gone, a pull request, moved or not current moves to the caller's issue and is rendered again for it, which needs
   the caller's issue to be current (`ErrMoved` otherwise). A feature or report notice whose issue moved is rendered
   again for the live issue if intake has adopted it, and is `ErrMoved` if not, so the old body and its mentions never
   reach another repository (SEC-10). Residual: if an earlier post was carried over by the transfer, the re-rendered
   notice is a second comment.
2. Post the **stored** body. A row that was just created posts at once without listing comments (only one caller can
   create a row, so no earlier post exists, and a long or incomplete thread cannot block the first notice). A row taken
   over lists the comments of its issue first and posts unless the factory's own comment, unedited, with
   exactly that body is already there. A comment by anyone else, or an edited one, with the marker does not count (it is
   logged `cost_notice_mismatch` and the notice is posted again), so a forged marker cannot suppress a notice. If the
   list is `forge.ErrIncomplete`, `cost_notice_dedup_incomplete` is logged at warn and the notice is posted anyway (a
   possible duplicate informational comment beats none); any other list error is returned and releases the lease.
3. In one transaction, compare-and-swap the row to `posted` and append the audit record (state transition, factory
   identity, target `cost-over-budget` or `cost-report`, attributes: scope, plan revision, milestone, team, period,
   estimated, actual and failed usage, the over dimensions, and the comment ID if it is 1 to 64 printable ASCII; otherwise
   it is left out and `cost_notice_comment_id_invalid` is logged).

Because the body is stored first, a retry after a crash between the post and step 3 finds the posted comment and records it;
it never renders a second, different notice, even if usage grew or the ideator was renamed. A failed post is returned (not also
logged) and the lease is released best effort, by setting it to now, so the next call takes the row over at once. If the
release fails too, both errors are returned and the lease simply runs out. Notify and Report never touch intake, feature, quota or
session rows: they cannot pause work.

**Residual risk.** If a caller is stalled for longer than the lease between step 1 and its post, another caller may take
the row over and post too, and the notice appears twice. The compare-and-swap in step 3 lets only one of them mark it
posted; the other gets a conflict. The lease is the bound on this, and a duplicate informational comment is the cost.

Train totals, featureless train-wide records included, are queryable through `Meter.Train` and `SumBy` and reconcile to the run
records; a train report surface is WI-26. Their team charge is checked only when a feature
charged to that team in that period calls `Notify`; a team breach caused only by train-wide records is not noticed by
itself (follow-up train-only-team-breach).

## Mentions

The cc line names the ideator and the code owners, at most 10, then "and N more".

- Who the notice is about is read for the issue as it lives now: a row written for another repository or number (a
  transferred issue) gives no ideator and no paths, as `intake`'s other readers check (SEC-10).
- The ideator is read by stable ID (`GetActor`); a revoked account is not mentioned.
- Owners come from the CODEOWNERS of the active policy at the paths of the issue's classification
  (`intake.NoticeSubject`, which works before any feature row exists) through `RoleSource.MentionableOwners`. A team is
  mentioned only if its org is the repository's owner, the team is visible, and it has write access. A user is checked **by
  login format only** (`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`): the forge has no by-login permission lookup, so a user owner
  without access to the repo can still be mentioned. Emails are dropped.
- A login that fails the format is never written, so no text from the forge or from CODEOWNERS can inject another mention.
  Every other interpolated string goes through `internal/markdown`.
- No active policy, a blocked policy, untrusted CODEOWNERS, no paths, an invalid path, a team too large to vet
  (`forge.ErrTooLarge`) or no mentionable owner (which includes owners whose login, org or team slug fails the
  format check) all post the
  notice with "No code owner could be resolved for these paths." Other failures are returned.
- Bodies, logins and usage are never logged at info level.

## What later items consume

- **WI-30**: the gateway meter's whole-session totals feed `SessionEnd`.
- **WI-31 / WI-33a**: the scheduler owner calls `RecordSession` at session end, then `Notify` for each of `Recorded.Charges` (the distinct (team, UTC month) pairs of the records the call stored or replayed, sorted, from the stored record so the first write wins; a replay whose kept attribution is another feature adds none; a CI batch can touch several).
- **WI-18**: `RecordCIJobs` for heads and merge groups (one owner per job, since a job counts once whoever records it
  first), then `Report(merged:<change>)`.
- **WI-24**: `Report(accepted:<n>)`.
- **WI-26**: WI-26 adds the train report surface (train tags on records and the per-feature train report).
- **WI-34**: `Feature()` totals the feature's spend (failed attempts included) and the breaker compares it with the plan estimate
  at F times with checked math, since `CIMinutes*60*factor` can overflow int64. See [breaker.md](breaker.md).
- A team report surface (a CLI or an API-first admin endpoint).

## Open items

- A re-pinned team notice moves only when its stored issue is gone or is a pull request; a repo that has left the install
  is not detected, because the install file has no repo list beyond the quota teams.
- The meter and notifier are not wired into `serve`.
