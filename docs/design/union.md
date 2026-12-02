# Union scheduler (WI-26: PIP-5, PIP-11, FLG-3, COST-5)

Status: accepted, 2026-11-27. WI-27 (recovery, REC-1 to REC-4) is in [recovery.md](recovery.md); this file says where it joins the
scheduler. Covers WI-26: PIP-5 (the configuration matrix), PIP-11 (cadence and skipping trains) and, for PIP-10,
the overlap library only (overlap.md). It completes the handoffs of WI-25a (#88: the result model, `ManifestID`, the envelope and
`Decode`, and the P6 retry cap), WI-17 (expand evidence and the assignment of the contract train), WI-24 (the `Qualification`
consumer) and WI-35 (#116: the train's CI cost and its receipt).

`internal/union` is the scheduler. The candidate package (candidate.md) builds and judges manifests and the matrix; this package
decides **when** a train runs, **which** features it carries, dispatches the gates, reads their results, records the verdict, and
answers the questions the other packages ask. It is built from `Service.RereadTrain`, which the loop calls (the `train` subject,
`loop.TrainSubject`, ID `repo`), the pass observer, `Propose`, the expand and contract lookups, the queries and a poll task.

## State machine

```
            nothing newly accepted               candidate not available
   idle ----------------------------> skipped   ------> wait (no row)
    | due                                        same inputs aborted before
    |----------------------------------------->  ------> wait (no row)
    | inputs rejected, not contained, or both phases
    |----------------------------------------->  aborted (one row, one page)
    | built
    v
 running --- policy moved, or results cannot be judged ---> aborted (the slot is given back)
    | every configuration has its answer
    v
 qualified | blocked --- a definite failure ---> recovery (recovery.md) --- qualified replacement ---> recovered
                          |                                  |
                          |  (timeouts and indeterminate     +--- anything else ---> line stop (until a train qualifies)
                          |   results only: carried as before)
```
A blocked train of the queue's own work (not a probe or a replacement, no stop or recovery active) that has a mandatory gate whose newest
attempt concluded `failure` starts a **recovery** instead of being carried: the failed train's features wait through it, and the
scheduler starts no other train until the recovery ends in a qualified replacement or stops the line (recovery.md). A blocked train with
only timeouts, cancellations or mismatches is carried exactly as before.

A repository is **due** at `NextDue(LastSlot, Interval(cadence, lastRun), now)`. `Interval` is the cadence, or twice the last
finished train's running time when that is longer (PIP-11). For an interval of a day or more, a due time on a weekend (UTC) rolls
forward to the next Monday 00:00 UTC; below a day every day counts. A zero `LastSlot` is due now under the same calendar. A train that
starts, or is skipped, takes the slot (`LastSlot = now`). An abort does not: a new train is tried again when its inputs change, no sooner than
`min(interval, AbortBackoff)` after an abort of a new train (`AbortBackoff` defaults to 1h; no weekend roll applies to it).
`LastRun` is set only when a train finishes **qualified or blocked**.

When due, `RereadTrain`:

1. re-reads each pending feature and each member of the head proposal with `Accepted.Qualification`. A terminal reason (no plan, not a
   feature, issue closed, unverified merge) drops the entry; any other reason that is not "passed" leaves it out of this train with its
   reason; a pass under another run makes it newly accepted again (and resets its carried count);
2. skips the train, with a `skipped` row (`nothing-newly-accepted`), unless a newly accepted feature, a usable queued proposal or an
   unresolved expand merge gives it work. Carried features alone never start a train, except when the queue is at `MaxPending`: a full
   queue with a passed carried feature runs a train of its carried features, which qualifies them or moves them towards parking, so
   the queue drains and the deferred passes can land (`TestTrain_PendingFullOfCarriedDrains`). A proposal member must be the issue whose
   Acceptance passed: the head proposal's members are read with `Forge.GetIssue`, and one whose node is not the node of its number's issue
   (or that is gone, or a pull request) drops the proposal for good, audited (`proposal-dropped`);
3. picks the members: the proposal's first, then the passed entries, at most 64, **newly accepted entries before carried ones** (so a full
   train leaves out a carried feature as `train-full`, never a newly accepted one), and reads their plans for the switch keys. A head
   proposal one of whose members is left out as `no-switch-key` or `plan-mismatch` can never run: it is dropped for good
   (`proposal-dropped`, reason `member-unusable`) so it does not hold up the queue; one left out as `train-full` waits. A plan that is
   not the feature's own (its repository, number or node differs) leaves the feature out (`plan-mismatch`). When no newly accepted feature, proposal
   or merge is left, the train is skipped, not built empty. A feature left out as `no-switch-key` or `plan-mismatch` never becomes usable
   by waiting: it is dropped from the queue, audited (`feature-dropped`, with the reason) and not paged, and a replan or a new Acceptance
   run adds it again. A queue that is still full after the terminal and these unusable entries are dropped is freed by the eviction step (below), which runs after that drop;
4. asks `Candidates.TrainCandidate` for a commit that contains every acceptance candidate and every unresolved expand merge. None: wait,
   with no row;
5. reads the Union policy, computes the fingerprint of the inputs, and waits if it is the last aborted train's. The fingerprint is the
   **original draft's**, the one this step compares: isolating features or consuming a proposal in step 7 does not change the
   fingerprint the train row and a later abort store, so the same inputs are not drafted and aborted again at every poll;
6. proves containment of every commit with `Ancestry` (`candidate-not-containing`) and the both-phases rule (`both-phases`);
7. builds the matrix. A `*MatrixRejectError` isolates its culprit when it can, with at most two rebuilds: the features whose switch the
   candidate lacks or cannot switch are left out (`switch-not-in-candidate`, `switch-not-switchable`) and the others run; a proposal the
   candidate still rejects is consumed (a proposal that turns on a switch no member owns is such a rejection, `unaccepted-switch`; the train keeps its rejections and a `proposal-rejected` reason, the owner is paged once for
   the proposal) and the train runs without it. Only a rejection that is not isolated aborts (`rejected`, or `unverified-artifact`); a
   verifier or tree I/O error waits;
8. puts the manifest rows and a `running` train row with no jobs, and wakes the train subject. It dispatches nothing and posts nothing in
   that transaction: a job sent before the commit would be orphaned by a conflict. The next re-read dispatches attempt 1 of every
   mandatory gate of every distinct manifest, with the same stable job keys, and posts the running receipt and label.

A **running** train re-reads the policy first (a changed revision aborts it: `policy-changed`), then moves each (manifest, mandatory
gate) pair one step: send attempt 1; read the result of an attempt that has none; record `timed-out` past `JobTimeout`; send the next
attempt when the newest is retryable and fewer than `MaxAttempts` were made. It judges only when no job is in flight, with
`QualifyMatrix`, and finishes the train as qualified or blocked: the proposal it used is consumed, the train joins the index of the last
64, the receipts and labels follow and the cost is read. A qualified train qualifies a **feature** only if its **exact manifest** (the
configuration the release will be, which the train qualified) fixes the feature's switch to the on variant, and its Acceptance, read
again now, still passes under the same run for the issue with its node (PIP-5, PIP-14, SEC-10, FLG-3). So `SwitchQualification` always
names a manifest that has the switch on, and `Qualified` is true of it. Those features leave the queue. The others are carried (or, when
their Acceptance no longer stands, stay as they are for the next look) and are not union-qualified.

A carried feature is **bounded** (P6): each finished train, qualified or blocked, that carries it under its current run without
qualifying it adds one to its `finished` count (a blocked train that began a recovery adds it only if the recovery ends in a stop,
recovery.md) (a feature whose Acceptance was lost does not count). At 2 it is **parked**: it leaves the
queue in the same re-read, an audit record `feature-parked` (node, number, run, train) is appended and the owner is paged once
(`union-page:feature-parked:<repohex>:<sha256 of the node>:<run>`, reason `union-feature-parked`). Its feature row keeps the last
verdict, so its `SwitchQualification` and label stay blocked (or none). A new Acceptance run adds it again with a count of 0. So a
feature whose switch breaks a gate when on blocks at most two trains, and does not block every train that would carry it
(`TestTrain_CarriedCulpritParkedAfterTwoTrains`).

**A bystander of a proposal is not counted.** A train that ran a proposal carries every pending feature, not only the proposal's members, and
the proposal's exact configuration turns on only what it names. Such a train counts a feature (`counted`) only when it is a proposal's own
configuration that turned the feature's switch on (the exact manifest fixes it on), or a leg that did turn it on (all-on, say) did not
qualify, read from the leg's verdict, not from the failing list, which has definite failures only and misses a timeout. Any other feature
of the train is a **bystander**: it is left exactly as it was, with no count, no carried train and no park, so two green or failing proposals
for one feature do not park the features beside it (`TestSettle_GreenBystanderOfProposalsNotParked`,
`TestSettle_BystanderCountedWhenItsLegFails`, `TestSettle_BystanderNotCountedOnExactOnlyFailure`). A proposal train that begins a recovery
records its bystanders in the recovery row (`bystanders`, sorted nodes, at most 64): the stop and the replacement that follow skip them too
(`TestStop_RecoveryStopSkipsProposalBystanders`). A recovery row from before has none and counts every feature. A train that runs no
proposal counts every feature, as before. A probe never settles the queues.

**A full queue evicts entries that cannot join a train (PIP-11, P6).** The step runs after the terminal and unusable drops (after `members` on
the train path, and before the skip on the paths that return before it), so one re-read never evicts and pages for an entry that the drop of
a `no-switch-key` or `plan-mismatch` entry would have made room for anyway. It acts only while the queue still fills `MaxPending`:

- **Every entry whose Acceptance no longer holds** (`not-passed`, `plan-changed`, `intent-changed`, `stale-candidate`) is evicted. Its next pass
  adds it again through `FeaturePassed`, so no pass is lost. Each gets a `feature-dropped` audit record (node, number, run, reason `queue-full`,
  `qualification` the reason it read), and the owner is paged once for all of them
  (`union-page:feature-evicted:<repohex>:<sha256 of the sorted node:run pairs>`, reason `union-feature-evicted`; one victim keeps the key
  `...:<sha256 of the node>:<run>`). A queue of dead entries therefore frees all its room in one re-read, not one place a cadence slot.
- **An entry whose pass stands** (`plan-not-ready`, `run-not-final`, anything else not terminal) is evicted only when no entry of the first kind
  exists and no usable passed entry remains: a real wedge, nothing in the queue can join a train. The earliest `AcceptedAt` goes (then queue
  order), one entry, audited the same way and paged with reason `union-feature-evicted-needs-run`. Acceptance reports a pass once, so this
  entry rejoins only when a new Acceptance run passes: eviction loses its pass, which is why it is the last resort.
- **Otherwise nothing is evicted**: a usable passed entry drains through a train.

A second re-read of a queue that now has room evicts nothing more (`TestSettle_FullQueueOfNotPassedYieldsOne`,
`TestSettle_EvictionPagesAtMostOncePerReread`, `TestSettle_UnusableDropMakesRoomBeforeEviction`, `TestSettle_UsablePassedEntriesKeepRunNotFinal`,
`TestSettle_DeadEntriesAreAllEvictedAndNewPassesAdmitted`, `TestSettle_WedgedQueueOfStandingPassesEvictsOneEarliest`).

## Rows, IDs and the byte budget

All rows are `store.KindTrain` rows with `Row.Repo` the repository. With `repohex` the hex SHA-256 of the repository ID, every ID is at
most 256 bytes whatever the repository is called (`TestIDs_FitLimitsForLongRepo`):

| What | ID |
| --- | --- |
| Train ID (the cost ledger's and the audit log's) | `t:<repohex>:<seq>` (matches runrecord's train pattern) |
| Schedule row | `sched:<repohex>` |
| Train row | `train:<repohex>:<seq>` |
| Manifest row | `manifest:<repohex>:<64 hex digits of the manifest ID>` |
| Qualified-manifest row | `qual:<repohex>:<64 hex digits of the manifest ID>`: the exact manifest of a qualified train, written once, by the earliest |
| Feature row | `feat:<repohex>:<hex SHA-256 of the node>`: the latest finished train that carried the feature, its verdict, run and whether it qualified it; `ejected` when a recovery left it out |
| Expand row | `expand:<repohex>:<expand merge commit>`: the first qualified train bound to the merge, `{v, merge, seq, train, manifest}`. Written once, by the re-read that resolved the merge's queue entry (`putFinishRows`, put only if absent), or by `ExpandEvidence`, or by an assignment, in the same transaction as the assign row. Every read decodes it strictly and is `ErrCorrupt` unless the version, merge, `seq >= 1`, the train name for `seq` and the manifest ID agree |
| Assign row | `assign:<repohex>:<hex SHA-256 of the change ID>`: the contract train of a change, `{v, change, expand_merge, expand_train, train}`, put with the schedule's cache and the `contract-train-assigned` audit record in one transaction. Every read is `ErrCorrupt` unless the version and change agree, both train IDs parse, the expand train is strictly before the contract train, the contract train is at most the schedule's next train (`Seq+1`), and the expand row of `expand_merge` exists and names the same expand train |
| Train assignment index | `tassign:<repohex>:<seq>`: the durable list of contract-phase changes assigned to the train, `{v, train, changes}`. It holds 1 to 256 sorted changes, is written in the same transaction as the assign row, and is strictly decoded: every read is `ErrCorrupt` unless the version and train agree, the list is sorted without duplicates and every change is a valid ID |
| Recovery row | `rec:<repohex>:<seq>`, the recovery of the failed train with that sequence number (recovery ID `r:<repohex>:<seq>`): recovery.md |

Every row is strictly decoded (unknown fields and trailing data are errors). The **schedule row** holds `Seq` (every row written, skipped
and aborted ones included), `Current`, `LastSlot`, `LastRun`, `LastAbort`, `After`, the pending features, the queued proposals, the
expand merges (at most 256 unresolved, and the 128 newest resolved), the index of the last 64 finished trains and the contract
assignments (the last 256). The index, the assignment list and the resolved merges are **caches**: `Qualified` and `SwitchQualification`
read the durable `qual` and `feat` rows and the train by sequence number, so a train 65 trains ago is still answered
(`TestQuery_QualificationSurvives64Trains`), and `ExpandEvidence` and `AssignContractTrain` read the durable `expand` and `assign` rows
(`TestExpandEvidence_StableAcrossEviction`). `phasesHold` reads the durable `tassign` index and the assign rows they list, and uses the schedule's assignment list only as a cross-check. Its worst case with every list at its
limit and every string at its longest is 954,531 bytes of the 1 MiB `store.MaxPayloadBytes` (`TestScheduleRow_FullRowFitsAPayload`, and
the same with the admissible character that encodes longest), which is why the limits are what they are: 512 pending, 16 proposals of at
most 16 members, 48 values, 16 dependencies and 96 bytes a string, 256 + 128 expand merges, 256 assignments and 64 features a train (the
rest wait for the next train). Ids, switch keys, variants and dependency fields are printable ASCII without `<`, `>`, `&`, `"`, `\` and
control characters, so JSON never escapes them and the budget counts one byte a character.
The `LastAbort` of the schedule holds the fingerprint, the train and `at`, when a new train was aborted (omitted when zero). The **recovery row**'s
worst case, with every list at its limit including its 64 `bystanders`, is 541,464 bytes (`TestRecoveryRow_FullRowFitsAPayload`). The **train
row** is sized at start with its longest job note (`evidence-redacted`) for every attempt.
The schedule row also holds `Recovery` (the recovery in progress), `Stop` (the line stop), `LastEligible` (the newest train that
qualified, never a probe) and `Epoch` (32 lowercase hex digits drawn when the schedule was created); the train row holds `Kind` (`""`,
`probe` or `replacement`), `Recovery`, `Ejects`, `RecoveryStarted` and `Epoch`. All are omitted when empty, so a row written before WI-27
decodes as it was. The **train row** holds the features, the left-out features, the pinned candidate and policy, the legs, the manifests with their envelope
digests, the rejections (each holds its leg, code and key, and for an unsatisfiable extreme a `detail` that keeps only the static closure codes `conflicts-with-accepted-switch`, `conflicts-with-prerequisite` and `unaccepted-prerequisite`, never repository text, SEC-1), the proposal, every job attempt and the failing configurations. A train that could outgrow its payload does not
start (`too-many-jobs`: manifests times mandatory gates times attempts is at most 1024, and its worst case, with the failing list, leaves 64
KiB free). The **manifest row** is the `candidate.Envelope`, immutable and put only if absent.

**Every load of a train** reads its manifest rows, decodes them, checks each envelope digest against the train's, checks that every manifest
pins the configured forge, this repository, the train row's candidate (source and artifact) and the train row's policy (revision and install
revision), and rebuilds the matrix with `MatrixOf`. `Qualified` and `SwitchQualification` use the same load, so a manifest row is read only
through its train row. Any damage is `ErrCorrupt`, and the train is never judged on it (`TestTrain_EnvelopeTamperIsError`, `TestTrain_RowCandidateMustMatchManifests`, `TestQuery_DamagedManifestIsCorrupt`). A running, qualified
or blocked row with no manifests, or without a release-defaults or an exact leg, is `ErrCorrupt` too, and `QualifyMatrix` of a matrix
with no such manifest is an error, never qualified (`TestTrain_ZeroMatrixRowIsNeverQualified`).

## Ports

`Accepted` (`*acceptance.Service`), `Plans` (`*intake.Service`), `Candidates`, `Ancestry`, `Policies`, `Cadence`, `Dispatcher`, `Results`, `Halt`
(`*halt.Gate`), `Forge`, `Merges` (`*verify.Verifier`, **required** since WI-26hc: Verify's merge record, node ID and stored non-switchable record of an expand change, `MergedChange`), `Costs` (`*cost.Meter`, optional), `Pager` (**required** since WI-27: a line stop pages the owner), `Changes` and `Inverses` (optional,
recovery.md), `Rand` (optional, nil is `crypto/rand`), `RepoSource`, `candidate.TreeReader` and `candidate.ArtifactVerifier`. `New`
refuses a nil required dependency.

- `Candidates.TrainCandidate(ctx, {Repo, Contains, At, Excludes})`: the newest default-branch commit that contains every commit in
  `Contains`, none of `Excludes`, equals `At` when it is set, and has a customer CI artifact; an error wrapping
  `ErrCandidateUnavailable` when there is none. What it returns is validated, `At` is checked by equality, and `Contains` and
  `Excludes` are proved again with `Ancestry`: a candidate that fails either is never used.
- `Policies.UnionPolicy(ctx, repo)`: the **active trusted revision** (the repository's `KindRepo` row, through activation) together with
  `Policy.UnionEffective()`. **Never the candidate's tree** (CON-2): a change under test must not choose the gates it is judged by.
- `Cadence.TrainCadence(ctx, repo)`: `Policy.TrainCadence()`.
- `Dispatcher.Dispatch(ctx, Job)` is idempotent by `Job.Key` (`union:<epoch>:<train>:<manifest>:<sha256 of the gate>:<attempt>` for a
  train drafted under an epoch, `union:<train>:...` for one drafted before WI-27, whose keys an upgrade must not change). A `Job` carries the
  manifest, the legs that share it, the source, artifact and configuration it must run, the switch values and the gate.
- `Results.Result(ctx, Job)` returns an `Execution{Gate, Source, Artifact, Configuration, Conclusion, Evidence, Jobs}` and whether there is
  one yet. It is untrusted. An adapter binds a result to the run the factory itself dispatched (see WI-26b below).

## Design rules

1. **One writer of the schedule row per transaction.** Every writer (the observer, `Propose`, `AssignContractTrain`, `RereadTrain`)
   reads the row and writes it back in a transaction that compares versions, and a loss is `ErrConflict`, which the loop retries.
   Nothing is lost: four concurrent passes and a re-read racing on the row lose no feature (`pg_test.go`).
2. **Effects come before the transaction function and are idempotent.** Dispatch, receipts, labels, pages and the cost record are all
   idempotent (by `Job.Key`, by the receipt marker, by the label state, by the page key, by the ledger's job ID), so a re-read that fails
   anywhere is simply run again (NFR-5).
3. **The halt rule.** `guard()` calls `HaltedNow` before every dispatch, comment, label, page and cost record and defers with
   `*loop.RetryError{Deferred: true, Err: loop.ErrHalted}`, which never counts as an attempt (SEC-6). The loop's fence guards the
   transaction itself.
4. **Audit last.** The transaction function re-gets and compares the rows, holds the active-policy row, puts the rows, and appends the
   audit records last. The records are `ActionStateTransition` by `{factory, lightsout-union}` on a `SubjectTrain` with the build
   version and the attributes `from`, `reason`, `candidate`, `artifact`, `policy_revision`, `install_revision`, `legs`, `features`,
   `proposal`, `fingerprint`, for each manifest `manifest.N` and `envelope_digest.N`, and for each result `gate_check.N`, `attempt.N` and
   `conclusion.N`. A result recorded as a mismatch has its own record (`union-result-mismatch`).
5. **The verdict is held against the active policy.** A train starts and finishes only if the repository's `KindRepo` row is still at the
   revision the train pinned (`GetForShare`, as verify holds it). A policy activation that commits first moves the revision and the
   transaction is redone (SEC-10, CON-2). A running train whose policy view differs is aborted (`policy-changed`) and gives its slot back.
6. **Union never writes acceptance rows.** It learns of a pass from `acceptance.PassObserver`, in the pass transaction, and re-reads each
   feature's qualification fresh before every train (PIP-3). At `MaxPending` the observer returns `ErrPendingFull`, which wraps
   `acceptance.ErrObserverDeferred`: the pass is deferred, nothing is written and nothing external is called. The page
   (`union-page:pending-full:<repohex>:<epoch>`) is sent from `RereadTrain`, never from the observer.
7. **A train is never judged on data it cannot verify.** See the load rule above.
8. **Results are untrusted.** An execution whose gate, source, artifact or configuration differs from its job, or whose conclusion is one
   only the factory may record or is unknown, is recorded as `mismatch` with the factory's own evidence and audited. So is an execution
   with a job of another repository (`job-repo`, never charged, COST-5), a success with no job that is both live (not superseded) and
   successful, and one with a **superseded job whose supersession is not real**. A supersession is real only when another job of the
   execution has the same non-empty run ID and job key, the same producer app, workflow repository, workflow path, workflow commit and event (each non-empty),
   and a strictly later attempt, `RunAttempt` parsed strictly as a positive integer with no sign, space or leading zero; and the
   `SupersededBy` names that job by `JobID`, or is `attempt:<n>` for its attempt `n`. Anything else, a job that supersedes itself, one of
   another job, run, producer, workflow, workflow commit or event, an equal or earlier attempt, missing provenance, is the mismatch `supersession`, as is a job key shared by two jobs of one attempt: a static-named matrix or a duplicate job name that is
   re-run becomes a final mismatch, since the re-run cannot be tied to the job that failed. It is judged before
   any success or failure is, so a failing job cannot be hidden behind an unrelated success (`TestJudge_SupersessionMustBeLaterAttemptOfSameJob`,
   `TestTrain_SuccessWithoutLiveJobIsNotPass`). `Qualify` also ignores a result for another source, artifact or configuration, so there are
   two walls (PIP-2, PIP-5, CON-4). Only `success` passes: `neutral`, `skipped` and `cancelled` are no evidence.
9. **Retries are infrastructure only, and capped (P6).** A `cancelled`, `timed-out`, `stale` or `mismatch` newest attempt is followed by the next
   attempt while fewer than `MaxAttempts` (install `timers.sameGateFailures`) were made, except a `supersession` mismatch, which is final. A failure, neutral or skipped result is final. Every
   attempt stays in the row and the receipt, and a recorded job is never read again. A job with no result past `JobTimeout` is recorded
   `timed-out` (`factory-timeout`) and is an attempt like any other. **Evidence that is not clean text** (more than 256 bytes, a control
   or format character, blank, invalid UTF-8) is never trusted and never changes what the conclusion says: on a `success` it is the
   mismatch `evidence`, retried like any, bounded and never a pass; on any other conclusion the conclusion stands, the evidence is
   recorded as `factory-redacted` with the note `evidence-redacted`, and an audit record `union-result-redacted` is appended. So a failure
   with hostile evidence still blocks, still starts a recovery, and the receipt never carries the text (`TestJudge_DirtyEvidence`).
10. **A train waits for its jobs.** It is judged only when no attempt is in flight, so the failing configurations and the attempts in the
    receipt are complete.
11. **An abort does not livelock (P6), and the abort of a recovery's train stops the line.** Every abort stores the fingerprint of the original draft's inputs (repository, candidate, artifact, policy revisions, the
    members and their runs and keys, the expand merges and the proposal's content). The same fingerprint is not tried again: the train waits
    and writes no row. Changed inputs are a new attempt, but not sooner than `min(interval, AbortBackoff)` after the abort (`LastAbort.At`; a row without it has no backoff), so a stream of commits that cannot start a train is one aborted row, one page and one receipt set an hour, not one each (`TestTrain_AbortBacksOff`). Every abort pages once (`union-page:aborted:<fingerprint>`). A probe or a replacement that aborts
    never sets `LastAbort` or gives a slot back: it stops the line (`recovery-train-aborted`), which pages the owner (recovery.md).
12. **A running train's abort gives the slot back and clears the running label.** The schedule's `LastSlot` returns to what it was before
    the train; an abort never sets `LastRun`.
13. **Proposals test a configuration nobody has.** `Propose` queues `{ref, members, values, dependencies}` FIFO, idempotent by ref and
    capped, in its own transaction, with no external I/O, and audits it. The head proposal gives the train its exact configuration (an empty
    set of values is the release defaults, not all-on). It is consumed when its train finishes qualified or blocked, or when the candidate
    rejects it (step 7), even if that train then aborts. An abort for any other reason never consumes it. `Qualified(manifest)` is true only for the exact manifest of a qualified train, re-read and decoded from its row, so a
    configuration no train ran as its exact one, one feature alone, say, is never qualified (PIP-5).
14. **Expand before contract (PIP-9).** Both `ExpandEvidence(ctx, repo, expandPR)` and `AssignContractTrain(ctx, repo, contract, expandPR)` take the expand pull request, not a record or a merge SHA. Verify chooses
    it from the contract's own approved plan (`verify.NonswitchRequest.ExpandPR`), never the adapter. They read Verify's stored pass record of that pull request through `Merges.MergedChange`: its merge record, its node ID and the non-switchable
    record of the merged candidate (row `<repo>/n<pr>/ns`, digest on the merged state). The record must be a well-formed expand record (nonswitch's `CheckExpand`: a passing, valid, digest- and approval-consistent
    expand-phase record) of this forge and repository, for that pull request, with `Record.Change` equal to the merged pull request's node ID, and its candidate and head must be the merged commit and the merge's head, with the factory's pass. `AssignContractTrain` also receives the contract change's declaration (`NonswitchRequest.Declaration`), which
    must be a valid contract-phase declaration of the same migration, in another change and PR.
    A merge Verify has not recorded yet is `ErrExpandNotMerged`; it is also the answer for a PR that closed unmerged or that Verify does not know, so it is retryable only while the PR can still merge, and callers must bound their retries. Callers feeding nonswitch must map it to "no expand evidence yet" (Pending), not to an error. Verify passes no `ExpandPR` while the plan's single expand has no complete binding yet: the contract is then pending `expand-not-bound` (not blocked), and union is not asked; it is blocked `expand-not-in-plan` only when the plan holds zero or several expands of the migration. A merge with the factory's pass but no usable stored record (an undeclared change, a merge from before records were stored, a merge of a candidate that was not an intent or published pass, or a missing or damaged record row) is `ErrExpandRecordMissing`, which is final. Any other mismatch is `ErrExpandMergeUnbound`, which is final.
    `AssignContractTrain` returns the `nonswitch.ContractAssignment` (change, train, train sequence, expand merge and expand train), for a standing assignment too, and `ExpandEvidence` carries the expand train's `Seq`; the evaluator binds the two (its `expandBound`).
    Nothing is queued or written before the bind passes, even for a standing assignment. An assignment drops the unresolved queue entries of its change and its resolved entry for the assigned merge, whose expand row the same transaction writes. The change's resolved entries for other merges are evidence and stay,
    and a change holds at most one unresolved queued merge: the latest request wins. `AssignContractTrain` returns `ErrContractTrainFull` (retryable once that train starts or is skipped, nothing written) when the next train's index already lists 256 changes. It assigns the next sequence after every finished or running train, only when
    the expand merge is contained in a qualified train; otherwise the merge is queued, the next train carries it, and the error is
    `ErrExpandNotQualified` (also while the merge is in a running train). A probe or a replacement is no evidence of an expand (a train of a
    recovery holds no change, and a replacement does not resolve a queued merge). A train that starts checks, from the `tassign` index and the assign rows, that every assignment for it names a
    strictly earlier expand train that is a qualified train of the queue's own work whose exact manifest is the expand row's. Any disagreement or damage aborts the train (`both-phases`, paged) and does not stall the repo. `ExpandEvidence` is the train in the merge's durable expand row (a resolved queue entry with no row is `ErrCorrupt` there too);
    failing that, the oldest qualified index train that contains the merge, which is then bound for good (the first hit is the answer from
    then on, however many trains qualify after it). Every path loads the train through `loadTrain` and proves ancestry against the exact
    manifest's source, outside any transaction. A false ancestry answer for the train in the row is `ErrExpandUnproven`, which is retryable and
    leaves the row as it is; a row that disagrees with its train is `ErrCorrupt`. The schedule's assignment list and resolved merges are never
    evidence: a resolved queue entry with no expand row is `ErrCorrupt`. Assignments are durable per change (the assign row) and audited
    (`contract-train-assigned`, with the manifest, and `replaced_train` for a reassignment). A standing assignment never moves to another
    expand merge; one that no longer stands (its train was skipped or aborted, or is a probe or a replacement) is assigned again, to a train
    of its own, with `replaced_train` in the record. An assignment is refused (`ErrCorrupt`) when the schedule is
    behind its trains (the row after its `Seq` exists), or when the expand train is above it, so a restored older schedule never assigns the
    expand train itself or a train that already ran.
15. **Labels are per feature (FLG-3).** Each member issue carries exactly one of `lightsout:union-running`, `-qualified` or `-blocked`. A
    blocked train labels every feature blocked; a qualified train labels `-qualified` only the features it qualified and clears the label
    of the others, so the label always agrees with `SwitchQualification`. A skipped or newly aborted train sets no label. An aborted
    running train gives each feature the label of its last finished verdict (read from its feature row: qualified, blocked, or none).
16. **Receipts** are idempotent by the marker `<!-- lightsout:union:<train>:<event> -->` (`<train>@<epoch>` for a train drafted under an epoch): skipped when a comment of the factory's own
    account starts with the marker and equals the body (anyone may write a marker, so the author counts). They show the train, the verdict and
    reason, the candidate and artifact, both policy revisions, the proposal (or "factory default: accepted switches on"), each leg's
    manifest and verdict or "unsatisfiable" with codes, each feature with its release-default variant and Acceptance run (FLG-3), the failing configurations with their gates, every attempt, the rejection codes (for an `unsatisfiable-extreme` rejection, its closure codes in parentheses, for example `all-on: unsatisfiable-extreme (unaccepted-prerequisite)`) and
    the per-train cost. Every repository-derived string goes through `markdown.Escape`, and the receipt is fitted to the comment limit.
17. **Cost (COST-5).** The CI jobs behind each result are recorded with `Attribution{Repo, Train}` when the result is first read, which is the
    only time it is read, unless the execution is of another gate, source, artifact or configuration, or has a job that ran on another commit than the manifest's source or in another repository (not this train's work), which is never
    charged to it, and the ledger is idempotent by job, so a re-read that records the same result again counts nothing twice. Records
    are never tagged with a feature: a train's cost is the train's. `Costs.Train` is read when the train finishes, for the receipt.
    `CostRecorded` says the train's cost was recorded.

## Queries

`Qualified(repo, manifestID)`; `SwitchQualification(repo, node)` (the latest finished train that carried the feature: `union-qualified` with
the Acceptance run and the exact manifest ID when that train qualified the feature, or `union-blocked`; none for a feature no train carried
or one a qualified train carried but did not qualify); `TrainFeatures(repo, trainID)` (the sorted feature nodes: empty for a skipped
train, and for an aborted one the features it carried, because they shared the CI cost it ran up, #120); `ExpandEvidence`; and `Task()`, the `union-poll` task, which wakes the train
subject of each repository whose `After` has passed or that has no schedule row yet.

## Deviations from the brief and decisions left open

- **`FactoryActorID` is a required `Config` field.** A receipt is skipped only if the factory's own account wrote it.
- **The cost is recorded when a result is read, not once at the finish,** because a recorded result is never read again and the executions are
  too large to keep in the train row. `CostRecorded` is set at the finish.
- **A job in the train row is `{manifest, gate, attempt, dispatchedAt, recorded{conclusion, evidence}, note}`,** not a stored
  `candidate.Result`: the result is rebuilt from the manifest, which it always matches.
- **A manifest row that exists is reused** when it decodes to the same ID, with its stored envelope digest recorded on the train, rather
  than being an error when the provenance differs: the same artifact verified again is the same candidate (candidate.md), and an error
  would wedge every later train over it. A row that does not decode is `ErrCorrupt`.
- **Queue limits** `MaxPending` 512, `MaxProposals` 16 and `MaxExpand` 256 are maxima: `New` refuses more, because the schedule row is
  proven to fit at them. A stored row is checked against these fixed maxima, not the configured values, so lowering a limit never makes a
  row corrupt: a queue over the lowered limit simply counts as full.
- **Train features record their on and off variants** (`on_variant`, `off_variant`) from the matrix at start, since a matrix rebuilt from
  storage cannot name them. A feature is qualified only when the exact manifest of a qualified train fixes its switch to its on variant, with no guess; the
  receipt says `default on` or `default off` by comparing the release default with those variants, and keeps the variant's name.
- **A success that folds a non-success job** (a skipped, neutral, cancelled or failed job not superseded by a later attempt) is recorded
  as a `conclusion` mismatch, never a pass (PIP-2), and so is a success with no live successful job.
- **Proposal limits** are 16 members, 48 values, 16 dependencies and 96 bytes a string, and **a train carries at most 64 features**, to keep the
  schedule row under the payload limit.
- **A proposal with a member that has not passed waits** (the member is left out with its reason); one with a gone member is dropped.
- **`Propose` does no authorization.** Who may propose is the proposal API's (below).

## Residuals and owners

- **PIP-9 bindings.** "Earliest" means first durably bound: the expand row keeps the train that first resolved or answered for the merge.
  Recovery's `readTrainRow` paths and the index copies of `row.Candidate` are still unbound to their manifests (WI-27c, #191). Renaming
  `cfg.Forge` while train rows are stored stops the line (`train-row-damaged`), which is intended. There is no repair API: an operator
  deletes a corrupt `expand` or `assign` row with store tooling. Deleting an assign row (or an expand row with its assign rows) for a train that has not started makes that train abort once, with `both-phases` (paged), and the line does not stop: the next train starts once its inputs change, as after any abort. The `tassign` row needs no edit and must not be deleted by hand, because losing it disables the recheck for that train. Deleting an expand row also requires deleting every assign row whose `expand_merge` is that merge: `existing` refuses an assign row whose
  expand row is missing or names another train, so a rebind would otherwise leave those changes permanently `ErrCorrupt`. Those changes are then
  assigned again from scratch, with a new `contract-train-assigned` record and no `replaced_train`. The operator must first check that the deleted
  assignments' contract trains have not already run with the change. Expand rows grow one per merged-with-pass PR presented with a well-formed expand record, and assign rows one per change, like `qual` rows.
  Assignments and resolved queue entries written before WI-26h have no assign or expand row and are not migrated: a list-only assignment is
  assigned again, and a resolved entry whose train left the index is `ErrCorrupt`. That is acceptable because no production code wired
  `internal/union` before WI-26h, so no such state exists. Assignments written by WI-26h code before WI-26ha have no `tassign` row, so their train aborts once with `both-phases` while the schedule cache still holds the assignment; once the cache has dropped it, the assignment is not rechecked. No such state exists either, because no production code wired `internal/union` before then. The both-phases recheck detects damage and lost writes (a lost `tassign` row only while the schedule cache still holds one of the train's assignments, since a missing row with an evicted or rebuilt cache reads as no assignments), not an actor who can rewrite the assign, expand and `tassign` rows together (the same class as the unkeyed digest). Binding an expand row is not audited (an untracked low finding, #248). The merge is bound to the record's PR, head
  and pass (WI-26hc). WI-26hca closed the rest of the PIP-9 bindings:
  the entry points take the expand pull request, which Verify chooses from the contract's own approved plan (`NonswitchRequest.ExpandPR`); they use Verify's
  stored pass record (the digest on the merged state, row `<repo>/n<pr>/ns`) and compare its node ID with `Record.Change`; a merge with no stored record is
  `ErrExpandRecordMissing`; and the nonswitch evaluator binds the contract assignment (expand merge, expand train, a later `Seq`) and the expand key to the
  expand evidence. Still open: the stored record's digest is not keyed, the same v1 residual as the envelope digest below; a contract and its expand must be in
  the same plan in v1 (`specplan.Plan.ExpandOf`); an expand merged before this build holds no stored record and cannot drive a contract; the union test against
  a real `*verify.Verifier` remains with WI-26b (union is tested against a fake `Merges`); and `ContractAssignment.Seq` is union's value passed on by the adapter,
  an ordering check, not independent evidence. WI-26b must pass `NonswitchRequest.Declaration` and the `ExpandPR` Verify gives it, and nothing else. Verify cross-checks only the record half of the source's expand evidence: before it evaluates a contract, it compares the evidence with its own stored merge and record of `ExpandPR` (merged with the factory's pass, the planned change's node, the same merge commit and the same record digest), and evidence it cannot match is invalid input (`Input.ExpandUnverified`). The qualification half (`ExpandEvidence.Qualified`, `Train`, `Qualification`, `Seq`) and the `ContractAssignment` (`Train`, `Seq`, `ExpandTrain`, `ExpandMerge`) are union's values, passed on by the adapter; the evaluator checks them only for consistency with each other. A stored record that is missing or damaged (`verify.ErrNonswitchRecordDamaged` from `MergedChange`) is also `ErrExpandRecordMissing`, final, wrapping it; nothing is written or queued. `AssignContractTrain`'s contract declaration is still caller-supplied: union checks only its validity, its phase, its migration ID and that it is not the expand change. The evaluator's `Contract.Change == in.Change` check prevents a wrong pass (on the WI-26b wiring checklist, #257 via #164). A read-only Verify port onto union's durable expand and assign rows is a follow-up (WI-26hcaa, #256) that must land before WI-26b wires the `NonswitchSource`. Other follow-ups: the same-plan restriction needs an owner ruling (WI-26hcac, #258); a final `ErrExpandRecordMissing` or `ErrExpandMergeUnbound` has no verdict the adapter can report yet (on the WI-26b wiring checklist, #259 via #164).
- **The envelope digest is unkeyed.** It detects damage and a partial edit of a manifest row, not an attacker who can rewrite the manifest
  row, the train row and the digest together. Closing that needs a key the store does not hold (a signature by the factory) and is not in v1.
- **The calendar reading.** "Working days" is Monday to Friday in UTC for an interval of a day or more. WI-26c: the user confirms it (time
  zone, holidays, a weekly interval's weekday).
- **WI-26a**: PIP-10 plan-time and per-diff wiring of `internal/overlap`, and plan dependencies (the dependencies a proposal carries are
  supplied by the caller today). **The dependency exemption is gone until then** (WI-26d): a dependency, which the caller supplies, never
  lets an unaccepted switch be turned on (candidate.md), so a proposal whose dependencies need such a switch is rejected
  (`unaccepted-switch`). A proposal whose dependencies make its all-on or all-off extreme unsatisfiable (`unsatisfiable-extreme`, WI-26dc) is
  rejected and consumed like any rejected proposal, and the train runs without it: every dependency is caller-supplied, so a proposer could
  otherwise drop an extreme on purpose (PIP-5, SEC-11). If it was the only new work, the train aborts and the proposal stays at the head of the
  queue (WI-26f, #174). A replacement train refused this way stops the line (`replacement-failed`). WI-26a re-adds an exemption, and may make an
  unsatisfiable extreme informational again, only for dependencies that come from the plan.
- **A `plan-not-ready` or `run-not-final` entry has a standing pass, and eviction loses it.** Acceptance reports the pass once, so the
  evicted feature rejoins only when a new Acceptance run passes (the page, reason `union-feature-evicted-needs-run`, says so). That is why
  such an entry is evicted only as a last resort: when nothing else in a full queue can join a train.
- **Rollback to a build from before WI-26d.** Its strict decoders reject `last_abort.at` and the recovery row's `bystanders`; it would retry a
  job noted `supersession`, which this build treats as final, and it treats a result noted `evidence-redacted` as an ordinary result. Roll
  back only with no running train and no recovery, or expect the schedule to read as damaged.
- **Rollback to a build from before WI-26dc.** Its strict decoders reject `rejections[].detail`, so a train row that recorded an
  unsatisfiable-extreme rejection reads as damaged. Roll back only when no stored train row carries one, or expect that train to read as damaged.
- **WI-26b**: the production adapters (`Candidates`, `Results`, `Dispatcher`, `Policies` through activation plus `UnionEffective`, `Cadence`
  through `Policy.TrainCadence`) and the serve wiring (the loop's `Union` and `Task`, `PassObservers`, production must not set `AllowNonDurable`). Two port
  contracts bind the adapters: the cadence comes from the active trusted revision's policy, the same revision as `Policies`, never from the
  candidate's tree (CON-2); and a result's gate, source and artifact come from forge-attested `JobExecution` provenance (producer app,
  workflow commit, head SHA), with the conclusion folding every job's conclusion so that any skipped, neutral or cancelled job is not
  success (PIP-2). The adapter also binds a result to the run **the factory itself dispatched**: a run ID returned at dispatch, or an
  unguessable per-dispatch nonce, never the deterministic `Job.Key` alone (anyone who can start a workflow can guess a key); the run's
  triggering actor must be the factory's app identity; each `JobExecution`'s producer, workflow path, workflow repository and workflow
  commit must match the job's gate; and `Configuration` comes from the factory's own dispatched and served record. The scheduler checks
  the rest (repository, commit, live successful job, supersession) and does not map producer or workflow identity itself.
- The **proposal HTTP API**, OpenAPI first (chi strict server), with its authorization.
- **WI-35e**: the even split of a train's CI cost across its features (a job shared by several features is split evenly, with the remainder
  spread deterministically, zero-feature trains reported as train-only, and nothing written to the feature ledger). Trains expose their
  feature set (`TrainFeatures`) for it (#120).
- **WI-27**: recovery of a blocked train (REC-1 to REC-4), the line stop, and what a damaged or lost row does: [recovery.md](recovery.md).
- The user's decision on how COST-2 counts `merge_group` runs is #115: counted as in flight, as decided.
