# Recovery of a blocked train and the line stop (WI-27: REC-1, REC-2, REC-3, REC-4)

Status: accepted, WI-27, REC-1 to REC-4 (v1 phase). Library level, inside `internal/union`: no production adapter, no `cmd/` wiring, no HTTP
API, no SQL migration (every row is a `store.KindTrain` row) and no new module dependency. It builds on union.md (the scheduler) and
candidate.md (manifests and the matrix).

A train that is **blocked by a definite failure** does not just wait to be carried. The scheduler finds what broke it, takes only that out,
and qualifies the rest on a **replacement** train, or, when it cannot, **stops the line** and pages the owner. Everything runs on the
re-read the scheduler already has (`RereadTrain`): one step per re-read, at most one new train or one call of the inverse port, every effect
behind the halt rule (SEC-6), every state change an audit record (never `slog`).

## Classification: what is a definite failure

A gate is **definitely failing** only when the newest recorded attempt of a mandatory gate of that manifest concluded
`candidate.ConclusionFailure`. A timeout, a cancellation, a neutral or skipped result, a mismatch or a stale result blocks a train (the
matrix qualifier is strict) but says nothing about the code, so it starts no recovery.

A failure needs **evidence to be recorded as one** (SEC-11): `judge` accepts a `failure` only when at least one job of the execution is live
(no `SupersededBy`) and concluded failure, as a success needs a live successful job. A failure with no jobs, one whose only live job
succeeded, or one with a job of another commit (or another configuration or source on the execution) is recorded as a **mismatch**: it
still blocks the train, but it is no evidence, never a definite failure, and so never starts a recovery, never makes a probe `bad` (the probe is
`inconclusive` and the line stops, `probe-inconclusive`) and never directs an inverse at a change.

A blocked train of the queue's own work, with no stop and no recovery active, is classified by its legs, in this order:

1. **release-defaults** definitely fails: an *unflagged* recovery (REC-2). The code is wrong with every switch at its default.
2. else **exact** or **all-on** definitely fails: a *switched* recovery (REC-1). Some switch, or a mix of them, is wrong.
3. else only **all-off** definitely fails: the line stops at once, `inconclusive-all-off`. No switch the train sets explains it. The train
   is settled as a blocked train first (its features are carried and counted), then the line stops.
4. else (timeouts or indeterminate results only): carried exactly as before. No recovery, no stop.

A blocked train while a stop or a recovery is active is carried as before. Beginning a recovery creates the recovery row, sets
`schedule.Recovery` and `train.RecoveryStarted`, appends `recovery-started`, adds one line to the blocked receipt ("Recovery started:
switched" or "unflagged"; the blocked receipt and labels stay as they were), and wakes the next re-read. It does **not** carry or park the
train's features: they count the failed train only if the recovery ends in a stop. While `schedule.Recovery` is set no other train starts.

## Probes and replacements

A **probe** is a train that exists to answer one question: does this configuration (REC-1) or this commit (REC-2) pass? It is a full train
row (`Kind` probe, `Recovery` its recovery's ID), built with `BuildMatrix` from the failed train's candidate (switched) or a commit's own
build (unflagged), but:

- Its verdict comes only from its **verdict leg**: exact for a switched probe, release-defaults for an unflagged one. Only that leg's
  manifest is dispatched (a filter in `drive`) and judged (`candidate.Qualify` of that one manifest in `judgeProbe`). Nothing else about the
  train machinery was changed. Qualified is `good`. A probe is `bad` only on a **definite failure of a search gate**: one of the gates the
  failed train definitely failed on the leg the search investigates (the exact or all-on leg of a switched recovery, the release-defaults
  leg of an unflagged one). The recovery row keeps their digests (`search_gates`), and a probe's definite failure is matched by the **gate key**
  (producer, workflow and check, never the revision, never the check's name alone, SEC-11): the digest is a SHA-256 over a length-prefixed
  encoding of the three, so field boundaries cannot be confused. Every other block stops the line: nothing definite is `probe-inconclusive`,
  and a definite failure of only other gates (including a search gate that ended non-definite beside another gate that failed definitely)
  is `probe-unrelated-failure`. Only a row from before WI-27a that still has a probe to judge fails closed (an empty `search_gates` matches nothing). A row already in the inverse or replacing phase at the upgrade finishes on WI-27 semantics, where blame rested on one failed run. No deployment runs `union.Service` before WI-26b, so no such row exists in practice. Availability cost:
  a probe that fails only a gate the failed train did not fail stops the line, where blaming it would be a guess (P4).
- It **qualifies nothing**: no `settleQueues`, no `indexFinished`, no `qual` or `feat` row, no `LastRun`, no slot, no label and no receipt.
  `LastEligible` is never a probe. The state transition is audited with the attribute `kind=probe`. A probe that ends `qualified` is a
  verdict, not a qualification.
- Its matrix may be rejected only by the candidate itself: a rejected probe stops the line (`probe-rejected`). The one exception is the
  solo probe (REC-1, below), whose refusal is an answer.
- A probe has a **role**. The search probes have none. A **confirming probe** (`confirm`) is a fresh run of the configuration (or commit) at the
  final `Hi`, and a **solo probe** (`solo`, switched only) is the isolation of the culprit. Both are recorded with `Index == Hi` and never move
  the bounds. The **passing-bound probe** (`confirm-lo`, unflagged rows only) is a fresh run of the commit at the final `Lo` before an inverse
  (REC-2, below): it is recorded with `Index == Lo` and `Hi - Lo == 1`, at most one per row, and only after a bad confirming probe. On the page
  their attempts are `confirming-probe`, `solo-probe` and `confirming-pass-probe`; a search probe is `probe`.
- Every probe row counts toward `MaxProbes`: the search, the confirming, the passing-bound and the solo probe alike.
- A **bad** probe records `probes[].gates`: the sorted, distinct digests of the search gates it definitely failed (at most 64, every one in
  `search_gates`). A probe that is not bad has none.

**Blame needs two failed runs of the same configuration.** When the search ends (`Hi - Lo == 1`) nothing is blamed yet: a **fresh confirming
probe** of the configuration at `Hi` runs first, even when a search probe at `Hi` was bad (and for `Hi = |S|`, or the failed head commit, it is
the failed train's own configuration run again). A confirming probe that is `good` stops the line, `failure-not-reproduced`: the bad result that set the final bound (the failed train's own,
or a search probe's) did not reproduce, so the cause of the failed train's failure is unknown, and nothing is ejected, reverted or labelled, and the failed train's features are carried as for any stop. A bad one is the
second failed run, and only then does the recovery act. A confirming probe that is inconclusive stops as any probe does.

**The confirming probe must fail a gate the bad run at `Hi` failed.** A confirming probe that fails search gates counts as bad only when it
shares at least one of them with the reference: the gates (`probes[].gates`) of the bad search probe at `Hi`, or, when `Hi` never moved and there is
no such probe, the failed train's own `search_gates` (so at the head every search-gate hit matches by design). Two different search gates that
failed once each reproduced neither, so the confirming probe is inconclusive and the line stops, `failure-not-reproduced` (P4). A bad confirming
probe in a stored row that has no gates, or none that overlap the reference, is a damaged row (`recovery-row-damaged`), and a legacy bad search
probe with no gates matches nothing, so such a row fails closed.

**Executor constraint (WI-26b).** A confirming probe is a **fresh run** with job keys that differ from the failed train's and from every other
train's (the key carries the train and the epoch). The executor must dispatch it and read its result, and must never answer it from a cached
result for the same manifest ID, or the two runs would be one run read twice and the confirmation would prove nothing. This covers the
passing-bound probe (`confirm-lo`) too: it runs the same manifest as the good search probe at `Lo`, so the executor must dispatch it fresh and never
answer it from that probe's cached result for the same manifest ID.

A **replacement** is a train with `Kind` replacement: the failed train's features minus the culprits, on a candidate and exact
configuration the recovery chose, judged as a normal train (all four legs). If it qualifies it is **settled as a normal train**, sets
`LastEligible`, clears a stop, and only then ejects (below). If it is blocked for any reason the line stops, `replacement-failed`: **there
are no further rounds** (REC-3).

Any **abort** of a probe or replacement (policy moved, results that cannot be judged, a train that could not start) stops the line,
`recovery-train-aborted`. It never sets `LastAbort`, never gives a slot back, and does not take the slot when it starts. A probe or replacement
holds no contract assignment (a change assigned to its sequence number is assigned again) and is no evidence of an expand (union.md, rule 14).

## REC-1: the switched recovery (switch-off)

`T` (`Target`) are the explicit values of the configuration the probes follow: the values its **exact** manifest **fixes** (`ModeFixed`) if exact
definitely failed, else its **all-on** leg's. A value that stays as the flag defines it (`ModeDefined`, possibly with targeting) is **never copied**
as an override into a probe or a replacement: copying would serve it unconditionally and drop the targeting. The variant each feature's switch
has there, whatever the mode, is kept apart (`Resolved`) and used only to order the features and to find the on-set, and to read a trigger
when a prerequisite goes back to its default. The replacement is built from a second value set, the **replacement base** (`ReplaceBase`, with
`SeparateBase` set): the failed **exact** manifest's own fixed values. It differs from `T` only when exact passed and only all-on failed, and
then a switch that was off in the exact configuration stays off in the replacement, whatever the probes followed (a feature that is off in the
failed exact can still be the culprit the all-on probes find: it is ejected and stays off). `Dependencies` are the failed exact manifest's. `S` are the failed train's features whose switch is at its on variant in
`T`, ordered **topologically** (`orderEdges`), a probe being a prefix with the rest off: an **on-side** dependency whose `When` fires in `T` and
whose `Requires` is the switch of a feature in `S` puts that feature first; an **off-side** dependency "X=off requires Y=off" (its `When` is X's
off variant and its `Is` is Y's) puts X before Y, so that no prefix has X off with Y on; ties go by node; a cycle stops with `dependency-cycle`.
A pair that flips together ("X=on requires Y=on" and "X=off requires Y=off") is therefore a cycle: it is not grouped, and it stops with
`dependency-cycle`. An empty `S` stops with `inconclusive-switches-off`.

Probe `i` (0 <= i <= |S|) is the exact configuration `T` with every switch of `S[i:]` set to its **off** variant (an empty off variant stops with
`culprit-not-disabled`), the same dependencies, the failed train's keys accepted, the same candidate. A prerequisite that only a
now-disabled feature needed goes back to its default: the candidate refuses an unaccepted switch left on. Its `Switches` are the keys left on.

Search: `Hi = |S|` is bad (that is what failed). `Lo = 0` is unknown, so **probe 0 first**: if it is bad the failure is not caused by these
switches and the line stops, `inconclusive-switches-off`. Then binary search while `Hi - Lo > 1`: good sets `Lo = mid`, bad sets `Hi = mid`.
`len(Probes)` reaching `MaxProbes` (default 16, at most 32) before the next probe stops with `probe-cap`: the confirming and the solo probe need
room too. Then comes the confirming probe at `Hi` (above). The culprit is `S[Hi-1]`, plus, transitively, every feature of `S` that needs a
culprit (`depends-on-ejected`): one with a dependency that requires a culprit switch at a variant other than its off variant when that feature
is on, and one that a culprit's off state requires off ("culprit=off requires feature=off").

**The solo probe.** A bisection over prefixes finds the first prefix that fails, which is where a failure that needs **earlier features too** is
completed, not necessarily the feature that is wrong. When `Hi >= 2` and the culprit's ancestors under `orderEdges` (what it needs,
transitively) do not fill the prefix (`needsSolo`), one more probe runs, after the confirmation: the culprit and its ancestors on, every other
feature off (`soloProbe`, role `solo`, `Index == Hi`). If it is `bad`, the culprit fails alone: reason `culprit`. If it is `good`, the failure
needs the earlier features: reason `culprit-with-earlier`, and the receipt says "with only the switch and what it needs on, train X passed: the
failure needs earlier features too". If the candidate **refuses** that configuration (a requirement it sees and the order cannot, through a
switch no feature owns; recorded with verdict `refused`, no train, and no `probe-rejected` stop), the search cannot tell whether the failure
needs earlier features: reason `culprit-unisolated`, and the receipt says "the candidate refused the isolated configuration". The two reasons
are told apart so that a refusal is never reported as a passing train. A solo probe that is inconclusive (or still pending on a row that
reached this point) stops the line as any probe does, and so does a confirming probe that is not `bad` on a row that reached the blame (a
damaged row, `recovery-row-damaged`): blame needs a bad confirming run. When the ancestors fill the prefix there is no
solo probe and the reason is `culprit`.

Replacement: features = the failed train's minus the culprits, `Ejects` = their nodes, method `switch-off`, exact = the replacement base with every
culprit key at its off variant (and the same dependency pruning), on the failed train's source and artifact. Before it begins, the built matrix is checked:
every culprit switch is at its off variant, **fixed by the candidate or, when the off variant is the flag's own default, as defined** (a
proposal of the default stays as defined, with no targeting), and the source and artifact are the failed train's. If it fails, or the
candidate rejects the replacement because a remaining feature needs a culprit, the dependents are added and the build is tried again, at most
`|S|` times, then the line stops (`culprit-not-disabled`, `replacement-failed`).

**Ejection**, only when the replacement qualified, is **two-phase**, as the line-stop page is. The deciding transaction changes rows only: each
culprit leaves the queue (only the entry of the **run it was ejected under**: a newer Acceptance run of the same feature that arrived while the
recovery ran stays queued, as `settleQueues` does), its feature row is the failed train's (verdict blocked, `Qualified` false, `Ejected` true,
`RunID` the ejected run), so `SwitchQualification` stays `union-blocked` with the failed exact manifest, `feature-ejected` is audited, the recovery
is `recovered`, and the announcement is recorded as owed (`schedule.Owed` names the recovery, the recovery row's `Announced` is false).

The **announcement** is the first thing a later re-read does (`announceOwed`), behind the halt rule: for each owed recovery it posts the receipt
`marker(replacement, ejected)` on each culprit's intake issue, which names the failed train, its manifests and their failing checks, the culprit
probe's failing manifest and checks (the confirming probe; "none recorded" is a defensive line), for a `culprit-with-earlier` the isolation
line (the passing solo train) and for a `culprit-unisolated` the refusal line, the passing replacement's exact manifest, the switch key, now off, and that the
source stays in artifact X at source Y, and sets the label `lightsout:union-ejected` (one union label at a time). Both are idempotent (the same
marker; a label that is right is not written); an issue that is gone, a pull request, or another node's is skipped (SEC-10). Then the row is put
with `Announced` set and the entry leaves `Owed`. An error leaves it owed and the re-read is retried; a recovery row that is damaged is audited
(`ejection-announcement-lost`) and given up, as there is nothing to announce from. A transaction that conflicts between run and commit, a policy
activation say, therefore leaves no label on a feature that was not ejected. Every string from the repository is escaped with `internal/markdown`
and the receipt fits the comment limit.

An ejected feature does not **rejoin under the run it was ejected under**: `FeaturePassed` ignores (returns nil, writes nothing) a pass whose run
is the `RunID` of the feature's row when that row is `Ejected`, and `headProposal` leaves out, with the fixed reason `ejected-by-recovery`, a
member whose passing run is the ejected one. A new Acceptance run adds it again.

## REC-2 and REC-3: the unflagged recovery

**Base** is `schedule.LastEligible`; without it, the newest qualified entry of the index of finished trains whose row is a normal or
replacement train (a probe never enters the index). With none: `no-eligible-manifest`. Without the `Changes` port: `changes-unavailable`.
`Changes.MergedBetween(base, failed)` lists every first-parent commit after the base up to the failed candidate, oldest first, with the
number, node and flag of the factory's own Verify record (never commit text; a commit the factory did not merge has number 0).
Malformed output (`ErrBadChanges`) and a failing port are **waited out**, never used (see "A port that fails" below); more than `MaxSuspects` =
128 stops (`too-many-changes`), none stops (`no-suspect-change`), a list that does not end at the failed candidate stops
(`changes-inconsistent`). The scheduler then **proves the chain** with the ancestry: the first change is not the base and contains it, and each later
change contains the one before it (`Contains(base, C_1)`, `Contains(C_i, C_{i+1})`); a list that fails any of them stops (`changes-inconsistent`). The
search blames the first change whose build fails, so an order the port got wrong would blame an innocent one. That no commit was **left out** cannot
be proved with the ancestry; it is the port's contract (residual, below).

If the base's policy revision differs from the failed train's, the base is probed first (`TrainCandidate{At: base}`); bad stops with
`eligible-base-fails`. Then bisect: `Lo = 0` (the base), `Hi = n`; probe `mid` runs `TrainCandidate{At: C_mid}` with **no features**, on its
release-defaults leg. `ErrCandidateUnavailable`, or a candidate whose SHA is not `At`, stops with `probe-artifact-missing`.

The culprit is `C_Hi`. **The checks that need no probe run first**: number 0 stops (`unattributed-change`: a commit the factory did not merge is
never blamed on a listed change nearby), `Flagged` stops (`flagged-change-fails-release-defaults`), and the ancestry must show the failed commit
contains it and the base does not (`changes-inconsistent`); a change that cannot be answered spends no probe. Then the **confirming probe**
runs at index `Hi`: for `Hi == n` it is the failed train's own candidate and artifact, run again (never asked for from `TrainCandidate`), else
a fresh request for `C_Hi`'s build, pinned to that commit (a candidate whose SHA is not `C_Hi`, or no build, stops with `probe-artifact-missing`).
The scheduler does not compare that artifact with the search probe's, so the Candidates adapter (WI-26b) must return the same artifact for the same commit. A good one stops the line, `failure-not-reproduced`; only a bad one goes on. With a
single change there is no search probe, and the confirmation is the only probe. The confirmation must also share a search gate with the bad run at
`Hi` (see "Probes and replacements").

**Source revision** (preferred): `TrainCandidate{Contains: the failed train's, Excludes: [culprit]}`; the ancestry must prove it contains
every commit and excludes the culprit, and that it is the failed commit or an ancestor of it (so it carries nothing the failed train never had),
else it is refused and never used. The replacement carries the failed train's features and its
proposal if it ran one (method `source-revision`).

**Passing bound re-run before an inverse** (REC-2, P4). This is a provisional, conservative choice pending the owner's ruling on #239: removing it would let an inverse rest on one passing run. An inverse lands on the default branch before any replacement is judged, so the single
pass that set `Lo` must reproduce too. When `sourceRevision` gives no build, a **passing-bound probe** (`confirm-lo`) runs first: a fresh run of the
release defaults of the commit at `Lo` (the base commit when `Lo == 0`), on its pinned build asked for with `TrainCandidate{At: sha}` exactly as every
search probe is. Its outcomes: good records it, and the inverse is submitted; a definite failure of a search gate stops the line,
`pass-not-reproduced` (the pass did not reproduce, nothing is reverted, no culprit is kept), except at the base (`Lo == 0`), where it stops with
`eligible-base-fails`, as a bad base search probe does; inconclusive or a failure of only other gates stop as
any probe does (`probe-inconclusive`, `probe-unrelated-failure`); `MaxProbes` used up stops with `probe-cap`; no build, a build of another commit or a
malformed digest at that commit stops with `probe-artifact-missing`. It runs only when `sourceRevision` gives no build; the switched and
source-revision paths do not run it, and rest on one pass at `Lo` plus a qualifying replacement. Once the probe is recorded the recovery is committed to the
inverse: the source revision is not asked again, and a stored row whose passing-bound probe is neither good nor pending is damaged
(`recovery-row-damaged`). Culprits are re-derived on every pass until a method is committed, so one left by a replacement that could not start
never stays on a row stopped later. The receipt and the audit of the ejected change cite the probe (`pass_probe`, "passing bound confirmed").

**Inverse** (REC-3), when there is no such build: with `Inverses` nil the line stops (`inverse-unavailable`). The re-read
that decides to use an inverse only records the decision (method `inverse`, phase `inverse`, attempt 1 marked `unsubmitted`) and wakes; the next
re-read calls `Submit` with key `union-inverse:<epoch>:<recID>:<attempt>`, behind the halt rule, audited `inverse-submitted`. Once the phase is
`inverse` the source revision is never consulted again, so a lost answer cannot abandon a real inverse change. A repair is recorded the same way
(attempt+1, `unsubmitted`) and submitted by the next re-read. Each later re-read calls `Status`; a status whose
attempt is not the current one is `ErrBadInverse` (a retried error, never used).

| Status | Effect |
| --- | --- |
| pending | past `InverseTimeout` (24h): `inverse-timeout`; else wait |
| conflict | attempt <= `InverseRetries`: record attempt+1 and `Submit` it on the next re-read (a repaired inverse, `inverse-repair-requested`); else `inverse-conflict-cap` |
| verify-failed / closed | `inverse-verify-failed` / `inverse-closed` |
| merged | needs `Head` and `MergeSHA` that are commits, a `VerifyRun` that is a valid ID, the ancestry of `Head` and of the failed commit in `MergeSHA`, and neither `MergeSHA` nor `Head` already in the failed commit; else `inverse-unverified` |

A status that is for another attempt, or whose state is unknown or whose pull request is negative, or whose `Head` or `MergeSHA` is not a commit or `VerifyRun` not
a valid ID, is **never used or stored**; it is a failing port, as an error is
(next section). Every attempt is remembered on the recovery row (`InverseHistory`: attempt, pull request, state; at most `MaxInverseAttempts` = 8, so
`New` refuses `InverseRetries` above `MaxInverseRetries` = 7) and the page lists one inverse attempt for each.

After a verified merge, `TrainCandidate{Contains: the failed train's + MergeSHA}` must be proved with the ancestry. None (or one that is not
proved) waits until `WaitingSince + ArtifactTimeout` (6h), then `replacement-artifact-missing`. The replacement is as above (method `inverse`).

**A port that fails.** `Changes.MergedBetween` that errors or returns a malformed list, `Inverses.Submit` that errors or answers for another attempt or
malformed, and `Inverses.Status` that does the same do not wedge the recovery and are not retried forever: the first failure of a run is committed (the
recovery row's `PortFailingSince`) with an audit record `recovery-port-failing` that holds a **fixed reason code only, never what the port said**, and the
recovery waits and asks again. A run belongs to one port (`PortFailing`: `changes`, `inverse-submit`, `inverse-status` or `matrix`): another port
failing starts a run of its own, and only a good answer of the failing port clears it. The matrix build (an unreadable tree or verifier) is a port too: it
stops the line with `probe-rejected` or `replacement-failed` at `ArtifactTimeout`. When the run lasts the timeout the line stops with a fixed reason: `ArtifactTimeout` (6h)
for `Changes` (`changes-unavailable`) and `Submit` (`inverse-unavailable`), `InverseTimeout` (24h) for `Status` (`inverse-unverified`). The owner is
paged by the next re-read, once.

**Ejection of a change** only when the replacement qualified: the evidence is proved again with the ancestry (the replacement excludes the
culprit, or contains `MergeSHA`) and `change-ejected` is audited, with the replacement's commit and artifact and, for an inverse, the pull request,
the merge and the verify run; the receipt `marker(replacement, change-ejected)` (the same evidence, and the confirming probe: its train and its failing manifest and checks, "none recorded" being a defensive line; the audit carries it as attr `probe`) and the label `lightsout:union-ejected` are owed,
posted by a later re-read as above, on the change's number if the issue there is the change's node (an edited issue, a forged marker comment or a
number that is another node's never ejects anything). Every other ending leaves the change unresolved and unlabelled.

When the replacement qualified but the evidence is **not proved** again (the ancestry no longer shows the culprit out of the replacement, or
there is no culprit change), the outcome says so: the recovery is `recovered` with outcome `recovered-unproved`, the audit
`change-ejection-unproved` carries the number, commit, failed train, recovery, method and the replacement's commit and artifact (a recovery
with no change records number 0 and an empty commit), and nothing is owed or labelled. The line is unblocked because the replacement qualified.

## The rows and their limits

| Row | Limit |
| --- | --- |
| `rec:<repohex>:<seq>` (recovery) | features <= 64, contains <= 64 + 256, expand merges <= 256, failing checks <= 64 (<= 128 bytes), search gates <= 64 (64 lowercase hex digits each, the digests of the gate keys: a train that fails more than 64 distinct gates on the searched leg stops with `target-too-large` and is never truncated), target, resolved and replace-base values <= 256 each, dependencies <= 64, order <= 64, changes <= `MaxSuspects` (128), probes <= 32 (each bad probe with up to 64 `gates`), culprits <= 64, inverse history <= 8. Worst case 677,997 bytes of the 1 MiB (a non-inverse row with a bad, fully gated passing-bound probe; the inverse-shaped worst case is 674,435) (`TestRecoveryRow_FullRowFitsAPayload`). |
| schedule row | adds `Recovery`, `Stop` (with its failing checks, <= 64, and the last resume's inputs), `LastEligible`, `Epoch`, `Owed` (<= `MaxOwed` = 4); worst case 954,531 bytes (`TestScheduleRow_FullRowFitsAPayload`). |
| train row | adds `Kind`, `Recovery`, `Ejects` (<= 64), `RecoveryStarted`, `Epoch`; every new field is omitted when empty. |
| feature row | adds `Ejected`. |

The recovery row holds the kind (switched or unflagged), the phase (probing, inverse, replacing, recovered, stopped), the failed train's
candidate, policy, features, the commits it contains, the failing check IDs, `Target` and `Dependencies` (switched, and the proposal an unflagged
recovery's replacement repeats), `Order`, `Lo`, `Hi`, the unflagged base, `Changes` and `BaseProbed`, `Probes` (train, index, verdict, manifest,
switches, role), the current train, the culprits (node, number, switch key, reason, change), the method, the inverse (attempt, state, PR, head, merge,
verify run, since) and the history of its attempts, the replacement, `WaitingSince`, `PortFailingSince`, `Announced`, the outcome and the attempts.
It is decoded strictly: unknown fields, trailing data, a wrong ID or a limit exceeded are `ErrCorrupt`, and every list is non-nil. A probe's `role` is none, `confirm` or `solo`; a confirming or solo probe sits at `Hi`, only once the search is done (`Hi - Lo <= 1`), there is at most one of each, a solo probe belongs to a switched row, and the verdict `refused` (a solo probe the candidate refused) has no train and belongs to a solo probe alone, while every other probe has a train. A probe with verdict `refused` has no manifest either, and a confirming probe that is `pending` has a current train. The culprit reasons `culprit-with-earlier` and `culprit-unisolated` belong to a switched row. So is a row that
breaks what its **kind** relies on, so that nothing indexes past a list or follows a nil pointer: an unflagged row's `Hi` is at most the number of its
changes; a switched row's `Hi` is at most the length of its order and every node of the order is one of its features; phase `inverse` or method
`inverse` or `source-revision` need an unflagged row whose first culprit has a change; method `switch-off` needs a switched row. A recovery whose
first culprit has no change anyway (it cannot be, once decoded) stops with `recovery-row-damaged` rather than panic. Train rows with an unknown `Kind` or a malformed `Epoch` are
`ErrCorrupt` too. The recovery row is read, compared (by version) and put in the same transaction as the schedule row; puts of new train rows
are create-only. A probe's `Verdict` is `pending` until it finishes.

## The epoch and the key formats

`Epoch` is 32 lowercase hex digits drawn from `Deps.Rand` (nil means `crypto/rand.Reader`, chosen in `New`, not at package level) when a
schedule is created, or when a re-read that **writes** needs one for a schedule written before epochs (`ensureEpoch`: before a train is drafted, a stop,
a recovery, an inverse key or a page). **A read path never draws one** (`decodeSchedule`, `LineStop`, `FeaturePassed`, `Propose`, `AssignContractTrain`,
`ExpandEvidence`): a pre-epoch schedule keeps its old key formats until a re-read writes, so a source of randomness that fails fails no reader.
`Deps.Rand` must be safe for concurrent use. A train copies the epoch when it is drafted. With an epoch:

- job key `union:<epoch>:<train>:<manifest>:<sha256 of the gate>:<attempt>`;
- receipt markers `<!-- lightsout:union:<train>@<epoch>:<event> -->`;
- page key of a line stop `union-page:line-stop:<epoch>:<recID>` (or the failed train's ID for a damage stop);
- page key of a full queue `union-page:pending-full:<epoch>:<repohex>:<n>` (the old format when the schedule has no epoch);
- inverse key `union-inverse:<epoch>:<recID>:<attempt>`.

The pages feature-parked (node+run), proposal-rejected (ref) and aborted (fingerprint) are deliberately epoch-free: they dedupe across stores.

A train with no epoch (drafted before WI-27) keeps its exact old formats, so a running train is never dispatched again by an upgrade. A schedule
rebuilt after a lost store or a damaged row has a **new** epoch, so a repeated train ID repeats no external key. A store that is lost entirely
(no schedule, no train rows) is a first install with a new epoch: no key it creates can collide with one of the earlier store, because every
key carries an epoch no earlier schedule had. Recovery IDs are `r:<repohex>:<seq>` and row IDs `rec:<repohex>:<seq>`, where `seq` is the
failed train's; both fit `store.MaxKeyBytes`.

## Line stop, the two-phase page and resume (REC-4)

`stopLine` runs in the deciding transaction and makes no external effect: it sets `schedule.Stop` (train, recovery, fixed reason code, since, the
failed candidate and policy revision, the exact manifest of `LastEligible` (or, with none remembered, the recovery's base), the **failing check IDs of
the train that caused the stop**, fixed at stop time, `Paged` false), sets the recovery `stopped` with its outcome, clears
`Recovery` and `Current`, carries the failed train's pending features (counted, and parked at the limit), appends `line-stop`, and wakes. The
reasons are fixed codes:
`inconclusive-all-off`, `inconclusive-switches-off`, `probe-inconclusive`, `probe-cap`, `probe-rejected`, `probe-artifact-missing`,
`replacement-failed`, `replacement-artifact-missing`, `recovery-train-aborted`, `dependency-cycle`, `culprit-not-disabled`, `target-too-large`,
`no-eligible-manifest`, `changes-unavailable`, `too-many-changes`, `no-suspect-change`, `eligible-base-fails`, `unattributed-change`,
`flagged-change-fails-release-defaults`, `changes-inconsistent`, `inverse-unavailable`, `inverse-timeout`, `inverse-conflict-cap`,
`inverse-verify-failed`, `inverse-closed`, `inverse-unverified`, `policy-changed`, `train-row-damaged`, `recovery-row-damaged`,
`schedule-rewound`, `schedule-damaged`, `failure-not-reproduced`, `probe-unrelated-failure`, `pass-not-reproduced`.

**Two phases.** The owner is told by a *later* re-read, so the stop is committed first. At the start of a re-read, a stop that is not `Paged` is
announced behind the halt rule: a page (key above, `ReasonLineStop`, with a `StopDetail` of public IDs and fixed codes only: the failed
train, the reason, the last eligible manifest, the failing check IDs stored on the stop and every attempt (kind `probe`, `confirming-probe`, `confirming-pass-probe`, `solo-probe`, `replacement` or `inverse`): each probe with its manifest and switches,
the replacement with its exact manifest and verdict, and each inverse attempt with its change number, pull request and state) and a receipt (marker of the failed train, event `line-stop`) on each issue of the failed train; then
`Paged` is set and `line-stop-paged` appended. Any error returns the error with `Paged` false, so the loop retries with the same keys.

The failing checks are those of the train that **caused** the stop: for an all-off stop the failed train's definite failures; for a stop of a
recovery its original failure's, merged with the gates the replacement failed when a replacement failed.

**While stopped:** a recovery never begins (a blocked train is carried as before). A train starts again only on a changed candidate or policy:
every re-read reads a candidate, even with no new work, and if the SHA, the artifact digest **and the whole policy (revision and install
revision)** equal the stop's, or equal those of the last train started while stopped that **blocked** (`Stop.Resumed`), it waits and writes no row;
otherwise it starts a normal train with the carried features, bypassing the "nothing new" skips. A candidate that blocked is not tried again until
something changes; a third candidate is. **Resume:** any train that
qualifies, normal or replacement, sets `LastEligible` and clears the stop (`line-resumed`, and the line "Line stop cleared" in that train's
receipt). Nothing else clears it. `Service.LineStop` reports it.

## Damage

- A **running train** whose row is `ErrCorrupt` is never judged or rewritten: the schedule's pointer is cleared and the line stops
  (`train-row-damaged`). The same for a train that is not `running`, or an ID that is not the repository's.
- A **recovery row** that is `ErrCorrupt`, absent or of another recovery stops the line (`recovery-row-damaged`) and clears `Recovery`;
  it is never rewritten. So does a schedule, train and recovery that **do not agree**: a running probe or replacement whose row names another
  recovery, a recovery whose `Current` is not the running train, a running replacement that is not the recovery's own, or a recovery already
  `recovered` or `stopped` that the schedule still points to.
- Every load reads the row after the schedule's last train. If it exists the schedule is behind its rows: the highest existing sequence number
  is found by doubling then bisecting (capped at `MaxInt32`), `Seq` is set to it and the line stops (`schedule-rewound`). A hole is found when
  the schedule reaches it, one load at a time; create-only puts mean an existing row is never overwritten.
- The poll, on `ErrCorrupt` from a schedule, still wakes the train subject (committing the wake) and reports the error once.
- A schedule row is **rebuilt only when it is genuinely damaged**: a payload that is not JSON, a field of the wrong type, or a shape or limit
  violation of a version this code knows. `RereadTrain` then builds a fresh schedule: `Seq` probed upward from 0, a new epoch, `LastEligible` nil,
  the old payload's SHA-256 recorded as the `damaged_digest` of the `line-stop` record, and the line stops (`schedule-damaged`). A row that is
  **well formed but not this version's**, with a field this code does not know or a `v` other than 1, **fails closed**: `RereadTrain` returns
  `ErrCorrupt` and writes nothing, as before WI-27, so a newer version's queue, index and expand evidence are never written over. The other writers
  and readers (the pass observer, `Propose`, `AssignContractTrain`, `ExpandEvidence`, `LineStop`) return `ErrCorrupt` on either.

## Ports

- `Candidates.TrainCandidate({Repo, Contains, At, Excludes})`: see union.md. `At` by equality; `Contains` and `Excludes` by the ancestry.
- `Changes.MergedBetween(ctx, repo, base, head)`: every first-parent default-branch commit after `base`, up to and including `head`, oldest
  first, **complete and contiguous on the first-parent chain** (the first commit's first parent is `base`, each next one's is the one before,
  the last is `head`; the scheduler proves the order and the base with the ancestry, not completeness), with `Number`, `Node` and `Flagged` from the
  factory's own Verify merge records. `ErrBadChanges` is a negative number, a number with an
  invalid node or a node without a number, a SHA that is not a full commit, a duplicate SHA or a duplicate non-zero number.
- `Inverses.Submit/Status(ctx, {Key, Repo, Train, Change, Attempt})` -> `{Attempt, State, PR, Head, MergeSHA, VerifyRun}`: idempotent by `Key`;
  attempt n > 1 is a repaired inverse of attempt n-1's conflict; `merged` is reported only when **the factory's Verify verdict passed**: every
  mandatory gate (not the admission check) of the merged candidate, bound to `Head`, the PR head of that same attempt at merge, and to that
  attempt. `VerifyRun` names that verdict. The scheduler checks the shape and the ancestry itself (the merge contains `Head` and the failed
  commit, and neither is already in the failed commit); it cannot look the verdict up, so this binding is the adapter's and a scheduler-side
  lookup is follow-up work (WI-26b).
- `Pager` is required; `Page` gains `Stop *StopDetail`, reason `union-line-stop`.
- `Config`: `InverseRetries` (required, >= 1 and at most 7; install `timers.inverseRetries`), `MaxProbes` (default 16, at most 32), `InverseTimeout` (default
  24h), `ArtifactTimeout` (default 6h). Negative values are refused. There is no `MaxRecoveryRounds`.

## Deviations and decisions

- **The source revision is preferred over an inverse** (P1: the smaller, more reversible act; no new change lands on the default branch).
- **Probes never qualify.** A good probe is a verdict only.
- **An all-off-only failure is inconclusive** and stops the line.
- **There are no further rounds** after a failed replacement.
- **Pending features are lost when a damaged schedule is rebuilt.** The accepted features are not rebuilt from Acceptance; a new Acceptance run adds
  each again. This is documented residual risk, not a recovery.
- A culprit's off variant that **equals the flag's own default** is `ModeDefined` in the built manifest, not `ModeFixed`: the assertion before the
  replacement begins accepts a variant that equals the off variant by either mode (no targeting is possible there, because the key is set
  explicitly).
- A **prerequisite** that only a now-disabled feature needed is returned to its default in probes and the replacement (otherwise the candidate
  rejects the unaccepted switch). Every other value is unchanged. When the replacement base is not `T`, a trigger that the base leaves as defined
  is not read (its variant is `T`'s, not the base's): a prerequisite may then stay set, which the candidate rejects, and the line stops
  (`replacement-failed`), never a wrong replacement.
- The replacement keeps the **other legs unchanged**: a culprit whose switch is on by default is forced off in the exact leg only, so a
  replacement can still be blocked on release-defaults or all-on, and then the line stops (`replacement-failed`).
- The recovery row has one field beyond the planned list, `Proposed`, saying that the failed train ran a proposal (its `Target` is then the exact of
  a source-revision or inverse replacement).
- The finished index entry has a `Kind` (omitted for a normal train), so that a replacement is no evidence of an expand whether the index still
  holds it or only its row does.
- A replacement does not resolve queued expand merges.
- **A failure is blamed only when it reproduces** (REC-1, REC-2, P4): a flaky failure of the failed train, or of one search probe, used to eject
  an innocent feature or revert an innocent change. The confirming probe, the gate-key match of probes and the honest outcomes above came
  from that defect (WI-27a).
- **The passing bound is re-run before an inverse** (REC-2, P4): the inverse path runs a fresh probe of the commit at `Lo`
  (`confirm-lo`) before it submits anything, and a pass that does not reproduce stops the line (`pass-not-reproduced`). `confirm-lo` is a
  provisional, conservative choice pending the owner's ruling on #239 (WI-27ad): removing it would let an inverse rest on one passing run.

## Rollback

An older binary **fails closed** on WI-27 rows: it decodes strictly, so a schedule with `recovery`, `stop`, `last_eligible` or `epoch`, a train
with `kind` or `epoch`, a feature row with `ejected` is `ErrCorrupt` to it and judges nothing. **Rolling back past WI-27 is unsupported.**
A schedule with `owed` or a `stop` with `failing_checks` or `resumed` is the same. A newer schedule that this code does not know is **not** rebuilt.
A forward upgrade is safe: every new field is omitted when empty, a running train keeps its old key formats, and the recovery base of a
schedule with no `LastEligible` comes from the index of finished trains (`TestUpgrade_PreWI27QualifiedThenFailure`).

WI-27a added to the recovery row its `search_gates`, a probe's `role`, the verdict `refused` and the culprit reasons `culprit-with-earlier` and
`culprit-unisolated`. A WI-27 binary decodes these strictly (an unknown field, verdict or reason) as `ErrCorrupt` (`recovery-row-damaged`) and gives
that recovery up, so the rollback fails closed. **Rolling back from WI-27a to WI-27 while a recovery is open is unsupported**: any recovery row
that has searched carries `search_gates`. Once no recovery row with these fields exists (every recovery is recovered or stopped and the line is
clear), rolling back is safe. Only a pre-WI-27a row that still has a probe to judge fails closed; a row already in the inverse or replacing phase at the upgrade finishes on WI-27 semantics, where blame rested on one failed run. No deployment runs `union.Service` before WI-26b, so no such row exists in practice.

WI-27ad adds `probes[].gates`, the probe role `confirm-lo`, the overlap invariant on bad confirming probes and the stop reason
`pass-not-reproduced`. A WI-27a binary reads a recovery row with any of them as `recovery-row-damaged`, and **rebuilds** a schedule whose stop has
the new reason (it is not one it knows), losing the queue, so **rolling back to WI-27a while either exists is unsupported**. From WI-27ad on, a
stop reason that is well formed but that the binary does not know fails closed and is never overwritten, as an unknown field or version does
(REC-4, `TestSchedule_UnknownStopReasonFailsClosed`). No deployment runs `union.Service` before WI-26b.

Forward upgrade: a recovery row written before WI-27ad that has a bad confirming probe (which never has gates) or an inverse phase or method
decodes as `recovery-row-damaged` in every phase, and an inverse row must carry a good `confirm-lo` at `Lo`. Consequences: an inverse or replacing
row stops and leaves an already-submitted inverse as it is. An owed recovered row is audited `ejection-announcement-lost`, and its receipt and
label are never posted. An unpaged stopped row pages with no attempts. This supersedes WI-27a's rule that post-probe rows finish on WI-27
semantics, and it is accepted because no deployment runs `union.Service` before WI-26b.

## Residuals and owners

- Production adapters for `Changes`, `Inverses`, `At` and `Excludes` (a customer-CI-aware `Candidates`): **WI-26b**.
- Agent repair of a conflicting inverse (the repaired attempt is requested through the port; who writes it): **WI-31**.
- `git bisect skip`: a commit with no build is a stop (`probe-artifact-missing`), not skipped.
- Rebuilding the pending queue after a lost schedule.
- A `Changes` list that leaves a commit out (the chain is proved, completeness is not); WI-26b.
- The scheduler-side lookup of an inverse's Verify verdict (`VerifyRun`); WI-26b.
- MET-3 and MET-8 (recovery metrics) and drill tagging of probes.
- **A flaky pass at `Lo` still shifts blame, less often.** The inverse path now needs two passing runs at `Lo`, so a culprit at `Lo` that passes with
  probability p still shifts blame about p times as often as before (the pass must reproduce). The switched and source-revision paths rest on one
  pass at `Lo` plus a qualifying replacement.
- **The gate overlap rule can stop the line on a real culprit** that fails different search gates on each run (`failure-not-reproduced`). That fails closed.
- **The `MaxProbes` floor** (WI-26b checklist, #164) must count the base probe, `log2(MaxSuspects)` search probes, the confirming probe and the
  passing-bound probe.
- The unflagged confirming probe below the head is not checked to run the search probe's artifact; WI-26b (follow-up `unflagged-confirm-same-artifact`).
  The same gap covers `confirm-lo`: its build is not compared with the artifact whose pass set `Lo` (`rec.Base.Candidate` when `Lo == 0`, else the
  candidate of the train of the `Lo` search probe).
- **The interaction partner is not identified.** `culprit-with-earlier` (and `culprit-unisolated`, which says even less) says the failure needs earlier features, not which. A feature that
  repeatedly breaks another may be the one ejected each time.
- **Off-side requirements of a feature being on, and requirements through non-feature switches, are not in the order.** The candidate refuses
  such a probe (`probe-rejected`); a refused solo probe is not a stop (above). Only "X=off requires Y=off" between two features is ordered.
- **Flip-together pairs stop** with `dependency-cycle`: they are not grouped.
- **`recovered-unproved` posts no receipt on the change's pull request**: the audit `change-ejection-unproved` is the record.
- **A train that fails more than 64 distinct gates on the searched leg cannot be searched** (`target-too-large`).
- The envelope digest is unkeyed (union.md).
