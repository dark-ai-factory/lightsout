# Scenarios, plans and the spec hand-off (INT-4, INT-5, INT-14, INT-15, INT-16, INT-21, FLG-1, COST-1)

Status: draft. WI-20 extends the intake state machine (`intake.md`) past the classification: QE scenarios the ideator
approves or rejects, the spec writer's plan with a minted switch, replans with a cap, an explicit `complete` flag, a cost
estimate and a hand-off that publishes the spec. All of it runs against `forge/fake` and `memstore` (and PostgreSQL in
the same tests). The production committer, the owners of an escalation and the writers are follow-ups (see
"Follow-ups"). INT-1's GitHub Checks clause and the production call sites of `activation.PublishPlan` and
`switches.CheckOutput` stay open and move to WI-18 (WI-12q first).

Code: `internal/specplan` (pure), `internal/intake` (`scenarios.go`, `feature.go`, `planning.go`, `replan.go`,
`handoff.go`, `intent.go`, `ports.go`), `internal/store` (kind `switch`, migration 0005).

## Everything in a plan is untrusted

A plan and the scenarios are written by models (SEC-1). They are bounded, validated, decoded strictly (`encoding/json/v2`,
unknown members and duplicate names rejected, at most 512 KiB), escaped with `internal/markdown` whenever the factory
renders them, and never logged at info level. `specplan.Validate` returns a typed `*specplan.Error{Field, Reason}`
wrapping `ErrInvalid` and never echoes a value. A scenario has no layer (INT-21): QE picks it when it binds the
scenario to a holdout, and a `layer` member is an unknown member.

## The authority rule

The **issue row is authoritative** for identity, ideator, classification, `ApprovedRevision` and the standing scenario
approval. The feature row keeps copies (repository, number, kind, `classification_revision`, `scenario_revision`,
scenario IDs) so a reader does not need the issue row to know what a plan is for, but **never acts on them alone**: every
operation on the feature row (`SubmitPlan`, `RequestReplan`, `BindPullRequest`, `Handoff`) reads the
issue row in the same transaction and checks `standing`: the issue is `planning`, its classification revision equals its
`ApprovedRevision`, and the feature row's copies equal the issue row's current values (for a feature, also the standing
`Approved` scenario revision and IDs). A mismatch is `ErrStaleDraft`. Corrupting either row stops the plan; it can not
widen it. The plan request is exempt: it checks standing against its re-read of the issue outside a transaction and
CAS-writes only the feature row's `PlanRequested`; the answer is re-checked by `planAnswerable` (the request key equals
the current plan key) and by `SubmitPlan`'s in-transaction standing check.

## The three rows and the write order

| Row | Kind | ID | Written by |
| --- | --- | --- | --- |
| Issue | `issue` | issue node ID | re-reads, `Submit*`, commands, and every operation below (as a compare-and-swap, so a concurrent re-read that read the old row loses) |
| Feature | `feature` | issue node ID | approval of scenarios (or classification of a task or fix), `SubmitPlan`, `RequestReplan`, `BindPullRequest`, `Handoff`, supersession |
| Switch | `switch` | `<repo>/<key>` | the first plan of a feature, once; never deleted |

Every new transaction follows one order, which keeps lock order the same everywhere:

1. `loop.WantReread` on the issue subject.
2. `Get` the issue row, then the feature row, then the switch row.
3. `authz.Authorize`, where there is a decision. It consumes the decision and appends the grant, in authz's own order.
4. `Put` the issue row, then the feature row, then create the switch row.
5. `Append` the transition and audit records last.

Every `Put` is a compare-and-swap on version and current revision. A `store.ErrConflict` or `store.ErrRetry` rolls the
transaction back and is returned to the caller, who retries with fresh reads. `ErrRetry` is how PostgreSQL's deadlock
victim (40P01), serialization failure (40001) and lock timeout (55P03) arrive: nothing was committed, and since an
operation that authorizes also appends, the whole operation (authorization included) runs again. The one place that
handles a conflict itself is the switch row: a create (`expect 0`) that conflicts is followed by a `Get`, and a row that
belongs to this node is accepted, any other is `ErrSwitchTaken`. The request to the spec writer (`planEffects`) runs
outside the re-read's transaction, is idempotent on its key, and records the key on the feature row only; it reads the
row again on a conflict.

## States

Issue row (in addition to `intake.md`):

| State | Meaning |
| --- | --- |
| `scenarios` | A classified feature. QE is asked for scenarios (`ScenarioRequest`). |
| `scenarios-proposed` | The scenarios are posted. `Row.CurrentRevision` holds the scenario revision, and only in this state besides `proposed`. |
| `fix-recording` | A classified fix: QE is asked for the fix record and its scenario (`fixes.md`). |
| `planning` | The scenarios are approved (a task skips them) or the fix record is authorized. The feature row holds the plan. |

Feature row: `planning` (a plan is asked for), `planned`, `escalated` (the cap was reached), `superseded` (the issue left
the classified phase: an edit, a transfer) and `withdrawn` (the issue was closed).

Transitions of the issue row:

- `classified -> scenarios` (basis `scenarios-requested`) when a feature's `Classification.Revision` equals
  `ApprovedRevision`; a mismatch moves nothing (INT-3). A task goes `classified -> planning` (basis
  `plan-requested`), and the same transaction creates or resets its feature row. A fix goes `classified -> fix-recording`
  (basis `fix-requested`) and then, by `SubmitFix` with a record the owner's contracts authorize, `fix-recording ->
  planning` (basis `fix-recorded`), which creates or resets its feature row with `fix_revision` (`fixes.md`).
- `scenarios -> scenarios-proposed` by `SubmitScenarios` (basis `scenarios-proposed`).
- `scenarios-proposed -> scenarios` when the receipt was edited, replaced or deleted (basis `scenarios-tampered`, the
  scenario round grows so the next request has a new key).
- `scenarios-proposed -> planning` by `approve-scenarios` (basis `scenarios-approved`; the feature row's own record, `row=feature`, `from` `none` or the previous feature state, carries the same basis), creating or resetting the feature
  row in the same transaction.
- `scenarios-proposed -> refining` by `reject-scenarios` (basis `scenarios-rejected`), with the ideator's reasons stored in
  the same transaction. `ApprovedRevision` is `""`.
- `scenarios | scenarios-proposed | planning -> refining` when the title or body changed (as for `classified`); the feature
  row becomes `superseded`. A close withdraws the issue and the feature row. Both are audited on the feature row with the
  attribute `row=feature`.

Transitions of the feature row are audited as `ActionStateTransition` by the factory on the issue subject, target = the
new state, `row=feature`, with `from`, `basis`, `revision` and the fields below. `planned` records `basis` `plan` or
`replan`, `previous_revision`, `seq`, `switch`, `scenario_revision`, `complete`, the three estimate fields (COST-1), `author`
and, for each request the plan answers, `requested_by.<i>` and `reason.<i>` (each at most 1024 bytes). `replan-requested`
and `replan-cap` carry `requested_by`, `requested_session`, `request_kind`, `request_pr`, `request_gate`, `reason`,
`request_id`, `replans`. `pr-bound` and `spec-committed` carry the change, number, SHA and ref.

## Resets, keys and sequence numbers

Approving scenarios (or classifying a task or fix) creates the feature row, or resets it:

- New: state `planning`, round 1, `seq` 0.
- Existing: `seq` is kept and **never reset**, the declaration histories are kept and **never reset**, the round grows,
  and the plan, the replans, the requests, `committed`, `publishing` and the escalation are reset.
- **Key.** A task or fix is keyed `issue-<n>` (and so is its feature row from the start). A feature keeps its minted key
  only when its place (repository **and number**; an issue that was transferred away and back has a new number) and its
  kind are the same; otherwise the key is `""` and the first plan mints one. (The brief names the repository only; the
  number and the kind are added because a new number means other pull requests and a new kind a different plan.)
- **Bindings** of pull requests are dropped on every reset; the declaration histories are kept.
- A reservation (the `switch` row) is **never deleted**. A feature that becomes a task and back mints again, and may reuse
  the key its own node reserved (the row is a tombstone owned by the node). `intake.md`'s follow-up for split children
  holds: each kept child is a feature of its own and mints a distinct key.

## Digests and key domains

| Value | Function | Domain |
| --- | --- | --- |
| Plan revision | `specplan.PlanRevision(repo, node, seq, plan)` | `lightsout.specplan.plan.v1` |
| Scenario revision | `specplan.ScenarioRevision(forge, node, seq, scenarios)` | `lightsout.specplan.scenarios.v1` |
| Scenario request key | `intake.scenarioKey` (HMAC under the refine-key secret) | `lightsout.intake.scenario-key.v1` |
| Plan request key | `intake.planKey` (HMAC) | `lightsout.intake.plan-key.v1` |
| Replan request ID | `ReplanRequest.id` (SHA-256 over every field and the current plan revision) | `lightsout.intake.replan-request.v1` |

Each is a length-prefixed encoding of every field in a fixed order (not JSON; set-like lists are sorted). A plan that comes
back after an edit has a new `seq` and so a new revision. The golden vectors are `internal/specplan/testdata/digests.golden`
and the rendered spec `testdata/spec.golden`. Regenerate only with `-update`, then read the diff:

```
go test ./internal/specplan -run 'TestPlanRevision_Golden|TestSpecFiles_Golden' -update
```

The PostgreSQL schema golden changes only with `go test ./internal/store/pgstore -run TestSchemaGolden_PG -update` against
a database (`LIGHTSOUT_TEST_POSTGRES_URL`).

## Scenario commands (INT-4)

`/lightsout approve-scenarios <rev>` and `/lightsout reject-scenarios <rev>` (operations `OpApproveScenarios` and
`OpRejectScenarios`, role ideator) name the scenario revision in the receipt. A command is current only if all hold:

- the issue is in `scenarios-proposed` and `Row.CurrentRevision` is the revision that was read;
- `TitleBodyDigest` equals the digest of the title and body as the forge shows them now (its `ContentVersion` is part of
  it, so an edit that was reverted still makes the command stale);
- the identity, the open state and the ideator are the same, and the forge supplied the issue's `ContentVersion`;
- the receipt is intact (a comment of the factory, unedited, the exact body);
- the classification is a feature's and equals `ApprovedRevision`.

The target operation is the command's own when it is an approval or a rejection; any other verb on a scenario proposal
(`confirm-classification`) is checked against an approval and denied as the wrong operation. There is no policy fence: the
scenarios do not depend on the active policy. Comments the ideator posts after the receipt do not stale the command (only
the title and body do).

**Rejection reasons.** Before the transaction the factory lists the comments and counts only those that are
(a) by the bound ideator (same forge and ID), not made through an app, (b) not commands, (c) unedited (an edited or
edit-unknown one is counted in `ExcludedEdited` and left out), and (d) strictly after the receipt comment and strictly
before the command, both in list position and in time. They are joined with a blank line and kept to 8 KiB of whole
comments (if the first alone is longer it is cut at a character boundary and `Truncated` is set). Each comment's ID,
`ContentVersion` and SHA-256 are recorded with the issue's identity. The rejection is written in the same transaction as
the state change and its audit record, and the next `RefineRequest` carries it (`ScenarioRejection`). A transfer clears the
approval, the rejection and `EverApproved` (SEC-11).

`holdout.IntentSource` (`Service.Current`) reports an issue's intent from the forge and the row: `Approved` only while the
issue is `planning`; `Pending` while scenarios are proposed, or when the feature was approved once and is not `planning`
now; nothing for a pull request, a missing issue or a row whose identity is not the issue's.

## Switch minting (FLG-1)

`specplan.ValidateSwitchID`: lower-case words joined by single hyphens, 3 to 64 bytes, and never `issue-<n>`. The first
plan of a feature (its key is `""`) must pass it, must not be taken in the repository's catalog (`SwitchCatalog.Keys`,
compared with `strings.EqualFold`, so a mixed-case key and the Kelvin sign count), and is reserved in the same transaction
that records the plan: a `switch` row `<repo>/<key>` created with `expect 0`, owned by the node (`{node, number}` in the
payload). A reservation of another node is `ErrSwitchTaken`; one of this node (a retry after a failure that followed the
reservation, or a mint again after a change of kind) is accepted. Later plans must repeat the key. The same ID in another
repository is fine. A case variant of a key is not a valid ID (`ErrInvalidDraft`), so it can never be minted either.

## Replans (INT-15, INT-20)

`RequestReplan` takes the authenticated workload identity as a parameter (**the caller supplies it; WI-30 produces it**).
The role must be `coder`, `pr-reviewer` or `security-reviewer`, anything else is `ErrReplanDenied`. A split names a pull
request of the current plan and cites `shape.GateReviewBudget`. The request ID is a SHA-256 over every field and the
current plan revision, so a repeat is a no-op, not counted twice. At most 16 are pending (`ErrTooManyRequests`). If
`replans >= Replans` (the install's `Timers().Replans`, at least 1) the feature **escalates**: state `escalated`, an
escalation receipt that names the cap and says it is escalated to the contract owners of its paths, audit basis
`replan-cap`, and no request to the spec writer, ever, until the issue changes. Otherwise the request is appended, the
round grows, the state is `planning` and the spec writer is asked again with all pending requests. `replans` counts plans,
not requests: it grows when a plan is recorded and it is not the first since the reset.

## Plan view and acceptance

`Service.Plan` returns a deep copy (state, key, kind, revision, plan, replans, declaration histories, bindings, committed
spec, estimate) and whether the issue row still stands. `PlanView.AcceptanceReady(merged)` is false unless the state is
`planned`, the plan stands and `specplan.ReadyForAcceptance` holds (complete and every pull request merged). A pending
replan puts the feature back to `planning`, so it is false then (INT-16).

## The hand-off and the `SpecCommitter` contract (INT-5, INT-9)

`Handoff` reads the issue row and the feature row, and the issue from the forge (it must be the node, not a pull request,
and live where the row says). If the revision is committed already it returns it. A **feature** asks `Holdouts.Status`
and waits unless the suite is eligible (a receipt names the blocking scenario IDs once for each change of the list). A `Status` error, including an
intent-source failure (`ErrIntentUnavailable`), makes the hand-off return the error with nothing recorded and no receipt; it is
not `Waiting` (WI-21i).
Then:

1. **Tx1** claims `publishing = {plan_revision, "spec/<node>/<rev>"}` (compare-and-swap).
2. The spec is rendered from the *recorded* plan and the *approved* scenarios (`specplan.SpecFiles`, factory path
   `.lightsout/specs/<key>/spec.md` and `plan.json`) and `SpecCommitter.CommitSpec` writes it.
3. A feature asks the suite again; if it is no longer eligible, or its head moved, nothing is recorded (`Waiting`).
4. **Tx2** records `committed = {rev, sha, ref}` only if the plan revision, the scenario revision and the issue row's
   standing are still what the spec was made from, posts a receipt (path, ref, SHA, revision) and audits `spec-committed`.
   Otherwise the hand-off gets `ErrStaleDraft` and `committed` stays unset.

`SpecCommitter.CommitSpec` is **idempotent on `Key`** (`spec/<node>/<planRevision>`): a retry (after a crash before the
answer got back) returns the same `SpecRef`. It writes only to `specplan.SpecRef(key, planRevision)`
(`lightsout/<key>/spec/<the full plan revision>`; a pull request branch is `lightsout/<key>/pr/<id>`, a namespace of its own) and never moves a ref another revision wrote. So a slow hand-off of
an old revision can not change what a newer one committed, and its own write is harmless.

## The forward-only upgrade boundary

A feature row and an issue row written by this version are decoded strictly (`ErrBadRow` for any member it does not know),
payload version 1. Migration 0005 only widens the kind CHECK (additive). An older binary does not know the states
`scenarios`, `scenarios-proposed` and `planning` or the `scenarios` and `feature` members and fails closed (`ErrBadRow`);
rows are not rolled back. Run the new version on every worker before the first issue is classified.

## What later items consume

- **WI-18** (verify): `Plan.ExpandOf(prID)` names the one expand-phase PR of a contract PR's migration (none or several give false); a contract and its expand must be in the same plan in v1, which is how Verify picks the expand change from the contract's own approved plan (PIP-9). `specplan.Item` (from the recorded plan revision only), `specplan.CheckSwitchIntroduction` (the PR
  that adds the switch adds exactly the plan's key, default off; every other PR adds none; the verdict must pass),
  `PlanView` and the histories (`nonswitch.History` per pull request, observed on every plan revision and binding). No pull
  request inherits another's dark-merge evidence (INT-14). Agent pull requests that edit `.lightsout/specs/**` are refused.
- **WI-22** (landed): fixes (`fixes.md`). A fix is keyed `issue-<n>` like a task and has no scenarios in its plan, so
  `Plan`, `PlanRevision` and the key rules are unchanged. QE's one visible scenario and the reproducer ride in
  `RenderFixSpec` (`.lightsout/specs/issue-<n>/fix.md`), and `PlanView.Fix` holds the recorded fix.
- **WI-24**: `PlanView.AcceptanceReady` (INT-16).
- **WI-31**: `BindPullRequest` and `specplan.BranchName`, and coding only from `committed.ref` at the current plan revision.
- **WI-34 and WI-35**: the estimate (COST-1), on the issue in the plan receipt and in the audit record of every plan. WI-35 compares it with the actual cost and notifies on a breach; see [cost.md](cost.md).

## Follow-ups

- **WI-20a**: the production `SpecCommitter`: per-revision refs, a pull-request-create capability, through Verify, with the
  contract covering `.lightsout/specs/**`.
- **WI-20b**: assignment of the owner of an escalation, paging, and a command that resumes an escalated feature.
- **WI-20c**: recheck INT-12 feasibility of the plan's paths against the current policy generation before hand-off.
- The production `SwitchCatalog`, the `Holdouts` credential and the writers (scenario writer, spec writer): WI-19a, WI-30,
  WI-32.
- `PublishPlan` and `CheckOutput` call sites and the INT-1 Checks link move to WI-18 (WI-12q first). These criteria are
  still open.
