# Non-switchable changes (WI-17)

Status: implemented 2026-11-24, WI-17, PIP-9.

`internal/nonswitch` is a pure evaluation package, like `internal/gate`, `internal/oracle` and `internal/review`. It
decides the PIP-9 gates of one change from its inputs, does no I/O, reads no clock and authorizes nothing. The
acceptance criteria and where each lives:
- **Record effects, callers, rollout order, recovery and independent gate results:** `Declaration` and `Record`.
- **An owner approves the exact revision and impact:** `Declaration.Approval` feeds `review.Snapshot.NonSwitchable`. WI-18
  authorizes the targets review returns.
- **An errant flag-off side effect blocks the change:** the `side-effects` obligation.
- **Missing evidence for switchable work requires coverage or replanning:** the `coverage` obligation of an undeclared change.
- **Migrations use separate expand and contract trains:** the `migration` obligation.

## Inputs and trust
The declaration is **untrusted plan data**. It comes from the spec writer's plan (WI-20), so it can be wrong, hostile or
edited after an approval. `Validate` fails closed on every field, with bounds on every list and string. Paths must be
specific: the first segment of every pattern must be literal, so a declaration cannot isolate "everything" with `**`,
`*/**` or `**/*`. Patterns such as `src/**` are accepted, and the owner approves them as part of the impact revision. An invalid declaration blocks (`invalid-declaration`) and produces no approval data or record.

Text fields reject control characters: C0 (except newline and tab in free text), DEL, C1 (`U+0080` to `U+009F`) and
invisible Unicode format characters (category Cf, such as a bidi override or a zero-width space). Identifiers (callers,
rollout order, the isolation attester) and the change ID also reject whitespace. A declaration cannot hide text from the
owner who approves it.

Every string in a `Decision`, `Declaration` or `Record` is raw text. A renderer escapes it before output.

`Evaluate` rejects input that is not bound to this change with `Error` and `invalid-input`, and then says nothing else:
- the gate and oracle decisions must be for the same target (forge, repo, PR, head and candidate) and the same policy and
  install revisions
- the oracle decision must have the input's kind, issue and authorization ID, so a decision for a fix cannot stand in for
  a task
- a nil oracle decision is always invalid: `oracle.Evaluate` handles zero oracles itself, and keeps `protected-path`
- detection must be for the candidate SHA, and a declaration for this change and PR
- the declaration's history must be the history of exactly this declaration, at generation 1 or more. With no
  declaration the history digest must be empty (a removal)
- the isolation evidence is for this head and this exact declaration digest (an edited declaration stales it), has an
  attester (an identifier: 1 to 256 bytes, no whitespace, control or format characters), and exists only for a declared
  change
- detection has at most `maxFindings` (20000, `contract.MaxResolvePaths`) findings
- the gate decision is consistent: its disposition is one of pass, pending, blocked or error; a pass has at least one
  mandatory obligation, and every mandatory obligation passed with a run ID and a job ID; and every mandatory gate of the
  effective contract has a mandatory obligation with that gate reference; every mandatory obligation names a mandatory
  gate of the contract (no foreign mandatory obligation), and a pass needs at least one mandatory gate in the contract
- the oracle decision's disposition must be known and explained: a `pass` has no reasons and only passing results, a
  `pending` or `blocked` has a change-level reason or a non-passing result, and an `error` must say why (a change-level
  `invalid-input` or an errored result)
- the oracle results match the effective contract's oracles one to one, keyed by gate reference and pinned case manifest
  digest: a missing, foreign, wrong-pin or duplicated result is invalid. The one exception is an `error` whose only reason
  is `invalid-input`, which carries no results and yields an `Error`. With no oracles in the contract the decision must
  not be a pass and must say `oracle-missing`
- the change ID, and a non-empty contract train, are identifiers (no whitespace, control or format characters), as is the
  expand evidence's train

## The authz decision
The owner approval reuses `authz.OpApproveLightsOn` and the code-owner role, one target per owner area, as review already
builds them for CON-8. This settles WI-15's open question: PIP-9 needs no new operation.

A lights-on approval and a PIP-9 approval of the same head must not be interchangeable, and an approval must not survive a
change in what the owner was shown. Both are bound into the revision review hashes into `authz.Target.Revision`
(`review.ApprovalManifest`):
- the **impact revision** is `sha256` over the impact domain (`lightsout/non-switchable-impact/v1`) with a `purpose: pip-9`
  tag, the change ID (so an approval of one change ID cannot be replayed under another for the same PR), the category, the rationale, the sorted effects, the sorted paths, the migration and the **coverage gap**
- the **recovery revision** is the kind and the steps in order
- the generation, head, callers and rollout order come from the manifest itself

So replaying an approval of full coverage after the oracle starts disclosing a gap (or after the gap moves from
queued-jobs to reads) is denied by authz as stale. `Record.ApprovalRevision` is exactly the manifest digest review
computes, and a test builds a review input to prove they agree.

## Generation rules
`History{Generation, Digest}` is persisted per change. `Observe(declaration)` computes an **observed digest**:
- `""` when the plan has no declaration
- the declaration digest when it is valid
- `invalid:` and a digest over a lossless, length-prefixed encoding of every field when it is malformed. The encoding is
  not JSON, so invalid UTF-8 is never replaced and two different malformed declarations never collide.

An equal observed digest keeps the generation. Anything else, including a removal and a malformed edit, gives the next
generation. So A, then B, then A gives 1, 2, 3, and so do A, nothing, A and A, malformed, A. A restored declaration never reuses
a generation, so an approval of the earlier state cannot apply (SEC-10). `Observe` errors only on integer overflow.

## Side-effect and coverage rules
For a declared change the obligations are `declaration`, `gates`, `side-effects`, `undeclared` (path isolation), `isolation`
(within-file attestation) and `migration`.
- `gates` maps the gate decision across. Every mandatory obligation's execution is recorded.
- `side-effects` runs in this order, and the first match wins:
  1. any oracle result with reason `difference` or `unauthorized-difference`, or with a nonzero difference count whatever
     its reason and kind, blocks with `errant-side-effect`. An authorized Fix delta blocks too. Nothing downgrades it, not an uncovered path and not a coverage gap the owner would approve.
  2. a change-level `invalid-input` is an error
  3. `protected-path` blocks, even with no oracles
  4. the worst other non-pass result keeps its disposition, with `oracle-evidence`
  5. otherwise it passes

  v1: every oracle difference blocks a declared change, including an intended effect; whether declared effects can
  authorize a structured oracle delta is an open user decision (follow-up).
- **Coverage never blocks a declared change by itself.** `Decision.Coverage` carries the oracle's reasons and per-path gaps
  (`oracle.Decision.Gaps`), and `Uncovered` says there are any. The owner approves the exact gap, because it is in the impact
  revision, and WI-18 shows it to them (PIP-1) before the approval. A restored identical gap at the same head reuses the
  revision by design: the owner approved exactly that disclosed state.
- `undeclared`: a finding of detection outside every declared pattern blocks with `not-isolated`. A finding inside the
  patterns but of another category than the declared one blocks with `category-mismatch` (the sorted, deduplicated paths
  are the evidence); when both occur `not-isolated` wins. A declared change also needs detection to corroborate it: a complete
  detection with no finding inside the declared paths of the declared category replans with `declaration-unsupported`
  (action `declare-or-replan`), even with no findings at all and even with a coverage gap. An incomplete detection is pending (`detection-incomplete`,
  rerun it). **A nil detection never passes**: it is pending with `detection-missing` (action `run-detection`), for a
  declared and an undeclared change alike.
- `isolation`: path matching cannot tell two logical changes in one file apart (INT-18), so a declared change also needs an
  `IsolationEvidence` from an independent reviewer: the diff at `HeadSHA` contains only the declared change, bound to the
  declaration digest. No evidence is pending (`isolation-unattested`, action `attest-isolation`), `Isolated=false` blocks
  (`not-isolated`) and `Isolated=true` passes. The evidence is copied into the `Record` and its digest.

The `Record` carries the verdicts, not only the executions: each mandatory gate result has its disposition and raw gate
reason, each oracle result its disposition, reason and observation and difference counts, and the record its own
`Disposition`, equal to the decision's. All of them are in `Record.Digest()`, so flipping a gate from pass to blocked
changes the digest. Advisory (non-mandatory) gate obligations are not recorded.

An **undeclared** change is switchable. `coverage` replans (`coverage-missing`) when the oracle reports `oracle-missing` or
`oracle-incomplete`. Differences stay WI-16's verdict. Detection that finds a non-switchable path replans with
`undeclared-non-switchable`, so the change is declared or split. A coverage obligation whose oracle decision has the change-level
reason `invalid-input` is an `Error`, not a pass.

The `undeclared` obligation of a declared change matches each unique finding path against the declared patterns, charged
to a work budget (like contract's resolve budget, about 1.6e9 units). When it is exhausted the obligation is `Error` with
`too-complex` (action `fix-declaration`), never a pass (SEC-1).

For an undeclared change `Decision.Disposition` does not include the oracle verdict: `protected-path` or a difference still
gives a nonswitch `Pass`. WI-18 must therefore require BOTH nonswitch `Pass` and `oracle.Decision` `Pass` for an undeclared
change.

## Expand and contract
A migration is declared with an ID and a phase. The expand phase passes. The contract phase waits (`pending`,
`awaiting-expand-train`) until the expand change has qualified in an earlier train. Qualified evidence must be bound:
the expand record is for the same migration ID and the expand phase, in the same forge and repo, for another change and
PR; the merge SHA is a full SHA, the train is an identifier and the qualification is a `sha256:` digest; and when the contract
train differs from the expand train. The expand evidence is also bound to the plan and to the assignment: `Input.ExpandOf` is the
expand change (`ExpandKey`: change node ID and PR) that Verify found in the contract's own approved plan, and the expand
record must be that change's, with the contract's issue; `ExpandEvidence.Seq` is at least 1; and, when the contract is assigned,
`Input.Contract` (`ContractAssignment`: change, train, `Seq`, expand merge, expand train) must be for this change, name
the evidence's merge and train, and have a later `Seq` and another train than the expand's. A contract phase whose plan holds zero or several
expands of the migration is `Blocked` with `expand-not-in-plan` (action `plan-expand-with-contract`): replan so the plan holds exactly one
expand of the migration. When the plan names exactly one expand but it has no complete intake binding yet (no PR number or
no change ID), Verify sets `Input.ExpandPlanned` and the contract is `Pending` with `expand-not-bound` (action
`ship-expand-in-train`), so the block does not stick to the head: once the binding appears the same head is evaluated
again. Invalid input are: `ExpandPlanned` together with `ExpandOf`; `ExpandPlanned`, `ExpandOf` or a `Contract` on a change that is not a contract phase; expand evidence or a `Contract` without `ExpandOf`; and expand evidence that Verify could not match to its own stored merge and record, which Verify marks with `Input.ExpandUnverified` (Verify, not the source, is the authority for the expand: its merge must be of the same change with the factory's pass, and its stored record must have the evidence record's digest and merge commit). `Record` and its `Digest()` now carry `ExpandRef.Seq` and `ContractSeq`
(`ContractTrain` stays). Digest changes are stored-data migrations. `EncodeRecord` and `DecodeRecord` (strict JSON v2: unknown, duplicate, differently cased and trailing members are rejected; unsorted,
`ErrBadRecord`) are how Verify stores a record: callers compare `Digest()`, never bytes. A contract phase with qualified, bound expand evidence but no assigned train is
pending (`contract-train-unassigned`, action `assign-contract-train`), so it never passes before the same-train check can
run. The expand record must itself be well formed: a change ID and PR, a valid declaration for that change and PR, and a
declaration digest that matches it, a passing disposition, a generation of 1 or more and an approval revision equal to the one recomputed from the record's own fields (64 bare lowercase hex digits, the
`review.ApprovalManifest` digest). WI-26 guarantees the contract train is later than the expand train.
Any failure makes the whole decision an `Error`. Expand evidence on a
change that is not a contract-phase migration is also invalid.

## For later items
**WI-18**
- Call oracle, then nonswitch, then review.
- Authenticate the isolation attestation before constructing `IsolationEvidence`: it must be signed by a reviewer or
  verifier key, never a coder session. nonswitch does not authenticate it.
- Supply `Detection` (WI-14b) and `IsolationEvidence` from an independent reviewer, and pass `Contract`. Without them
  nonswitch stays pending.
- Put `Decision.Approval` in `review.Snapshot.NonSwitchable` only, never in `LightsOn`, and pass `Declaration.Isolation()`
  to shape as `PlanItem.NonSwitchable`.
- For a declared change a nonswitch pass replaces the "`oracle.Decision` pass" precondition. For an undeclared change it
  does not: require both passes.
- Add a merge-boundary negative test: an undeclared change with `protected-path` or an unauthorized difference does not
  merge despite a nonswitch `Pass`.
- Persist and audit `Decision.Record` in the merge transaction, with its `Digest()` in the audit `Attrs`. Done at the intent
  (WI-26hca): the record row is written in the intent transaction and its digest is the `nonswitch_record` attr of `verify-pass-intent`.
- Show the escaped declaration, rationale and per-path gaps to the owner in the check output (PIP-1), before the approval.
- CON-8 lights-on impact digests use their own domain.
- Include the old paths of renames in `OwnerAreas`.
- Reconcile shape's subject ID (the change node) with review's (the PR number).

**WI-20**
- Call `History.Observe` in the spec writer's plan-change transaction, and persist it, on every plan revision, including
  removals and malformed edits (INT-15).
- Parse declarations strictly.

**WI-26**
- The authoritative qualification lookup ties the expand record and its merge SHA to a qualified manifest, and then fills
  `ExpandEvidence.Qualification` and `Qualified`.
- Assign the contract phase to a later, distinct train, pass it as `Input.Contract` (the `ContractAssignment` `AssignContractTrain`
  returns), and refuse a train that holds both phases. Pass `ExpandOf` only from `NonswitchRequest`'s expand key.

**WI-14b**
- Fill `Detection`, including dependency findings for gitlinks and `.gitmodules`, bound to the candidate SHA.

**Follow-ups**
- A review procedure that produces `IsolationEvidence` (within-file isolation) and attests the non-switchability rationale.
- Whether declared effects can authorize a structured oracle delta, instead of every difference blocking.
- An end-to-end CON-8 versus PIP-9 replay test once CON-8 impact exists.
