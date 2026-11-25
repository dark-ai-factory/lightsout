# Unflagged fixes (WI-22)

Status: landed 2026-11-25. Covers INT-17 and INT-10 (v1 phase). Code: `internal/contract` (the field `fixes`),
`internal/fix` (the record, the authorization, the reproducer check, `Reroute`), `internal/oracle` (`sign.go`),
`internal/specplan` (`RenderFixSpec`) and `internal/intake` (`fixrecord.go`).

A Fix changes behavior to match what was always meant. It does not ship behind a feature switch, so it needs an
authority a Feature does not: **the owner of the code** says, in the contract, which classes of unflagged fixes are
allowed. The PRD's Decision Log (PRD.md:453) is explicit that a Fix within the approved policy proceeds without routine
ideator intervention. So there is **no ideator approval of a fix record**: QE records the fix, the owner's contracts
authorize it (or not), and an authorized record goes straight to planning. Ambiguity, or a refusal, returns the issue to
refining with the reason.

## The contract field (`fixes`)

```yaml
fixes:
  requireSwitch: true        # no unflagged fix under this directory
  unflagged:                 # classes the owner authorizes (topmost contract on the path only)
    - name: rounding
      boundaries: [http-api, db-write]   # the oracle's boundary names
      operations: [update]
      fields: [total, tax]
```

Compile rules (`contracts.md`, merge rules):

- `requireSwitch` is safety, only on: it ORs down the tree, and `false` under an ancestor's `true` is `loosening`. It
  never goes with `unflagged` in one contract (`conflict`), and a non-empty `unflagged` under an ancestor's
  `requireSwitch` is `loosening`.
- `unflagged` is safety, narrow. **The topmost contract on a path must declare it**: a non-empty list below a topmost
  contract that does not declare it is `loosening`, so a child can never open unflagged fixes under a silent root. Every
  class of a contract must fit inside **one** class of every ancestor that declares the field (each list a subset, exact
  bytes). An ancestor with an empty list rejects every child class. Duplicate class names in one contract are `conflict`.
- Resolution exposes `FixLevels` (the declaring contracts, root to leaf, each with its classes) per stack and
  `FixSwitchRequired` with its sources per path and per change (OR over the stacks). When the topmost contract of a
  stack does not declare `unflagged`, `FixLevels` is empty (fail closed), whatever a child says. Classes are charged to
  the resolve work budget. `validatorVersion` is 4, so every stored trust digest went stale once.

## The record and its revision

`fix.Record` (JSON members in snake_case, except that the nested `oracle` object is a `contract.GateRef` and so uses
its keys `producerId`, `workflowId`, `workflowRevision` and `checkId`; every member present, except that `callers[].reliance` and `deltas[].record`, `operation` and `field`
may also be omitted (they decode as empty) and are the only ones that may be empty; strict decode, at most 64 KiB, `fix.Decode`) holds the report (`observed`, `expected`),
the callers that rely on the old behavior (path, symbol, reliance), the correction, the reproducer (`path`, `name`), the
oracle (`contract.GateRef`, pinned) and its case manifest digest, and the expected oracle `deltas` (case, boundary,
record, operation, field, before, after; each scalar is `{kind, text}` with kind `null`, `bool`, `string` or `number`).
No delta is a Task. `Validate` returns a `*fix.Error{Field, Reason}` wrapping `ErrInvalid` and never echoes a value.

`fix.Revision(forge, node, seq, classificationRevision, scenarioRevision, record)` is 64 hex, a SHA-256 over
length-prefixed fields in the domain `lightsout.fix.record.v1`, bound to the issue, the request sequence and the
classification, so the same record on another issue, or on this one after an edit, has another revision. The golden
vector is `internal/fix/testdata/digests.golden`.

## State flow

```
classified --(fix)--> fix-recording --SubmitFix(authorized)--> planning
                           |
                           +--SubmitFix(ambiguous | refused)--> refining
```

- `classified -> fix-recording` (basis `fix-requested`): QE is asked through the `ScenarioWriter` with
  `ScenarioRequest{Kind: "fix", Paths}`; the key is `intake-fix/<hmac>` in its own domain, so a feature's scenario key
  can not answer it.
- `SubmitFix` takes a `FixDraft`: either a record with exactly one visible scenario, or `Ambiguous` text. It answers the
  issue's current request or it is stale. The draft carries only what the `ScenarioRequest` gave QE (key, repo, number,
  node ID). The key is recomputed from the row (binding generation, fix round, classification revision) and compared in
  constant time, so a key from before a transfer or from an earlier round never answers.
- **Authorized** (`fix-recording -> planning`, basis `fix-recorded`): in one transaction the issue row records the fix
  (`fix.recorded`: revision, scenario revision, scenario, record, policy generation, the contract revision and the classes that admitted the record, as `contract_revision` and `matches`), the feature row is created or reset
  with `fix_revision`, a receipt shows the record (all escaped, with **no command**, and naming the class that authorized it at each level and the contract revision; it says the fix proceeds under the
  owner's policy and that editing the issue stops it), and the active policy generation is fenced: if it moved since the
  check, nothing is written and the submit is retried with a new check.
- **Ambiguous** (`-> refining`, basis `fix-ambiguous`): `fix_return` holds the question; the receipt shows it escaped and
  asks the ideator to clarify in the thread or edit the issue. The ideator's reply is new input, so the refinement key is
  new, and the next `RefineRequest` carries `FixReturn{Code, Text}`.
- **Refused** (`-> refining`, basis `fix-unauthorized`): the same, with `fix_return.code` the first refusal code and a
  receipt of fixed text per code (at most 20 escaped paths). No feature row is made.
- An edit of the title or body in `fix-recording` or `planning` returns the issue to refining and drops the record.
- **Proposal time**: a refiner draft of type fix is refused with `fix-needs-switch` (a contract requires a switch) or
  `no-fix-class` (a touched stack opens nothing) when the owner's contracts can never authorize it, on submit and when the
  policy moves, with the advice to propose it as a Feature. That prevents the refine, QE, refine loop.
- The intake-time check is an **early, fail-closed refusal only**. It grants nothing: authorization is derived again at
  merge.

## `fix.Authorize`

`Authorize(eff, Approved{ID, Repo, Issue, Record})` returns an `oracle.FixAuthorization` for exactly the record's deltas
(null, bool, string and number become nil, bool, string and `json.Number`), bound to `eff.Revision`, the oracle gate key,
its revision and the case manifest. A nil or revisionless `eff`, an ID that is not 64 hex, no repo, an issue below 1 or an
invalid record is an error wrapping `ErrInvalid`. Every other refusal is collected, not only the first, as a
`*RefusalError` sorted by code; its `Error()` holds no untrusted value; each `Refusal` has at most 20 paths and 20 contract sources, with their totals. `AuthorizeMatched` also returns the `Matches` (contract file and class name that admitted the record at each level, sorted, without duplicates); `Authorize` is its oracle part:

| Code | When |
| --- | --- |
| `switch-required` | `eff.FixSwitchRequired`, with its sources. |
| `conflict` | `eff.Conflicts` (a gate pinned at two revisions). |
| `no-fix-class` | an uncovered path, no paths, or a path whose stack index is out of range, or a stack that is not `fix.StackOpen` (no `FixLevels`, a first level that is not the stack's topmost contract, a level with no class, or a topmost fix contract that pins no oracle). The proposal-time assessment uses the same predicate. |
| `protected-path` | a touched path is protected. |
| `reproducer-path` | the reproducer path is not among `eff.Paths`, is not writable, or is protected. **Callers resolve over the change paths together with the reproducer path.** |
| `oracle-mismatch` | no oracle of `eff` has the record's gate reference and case manifest, or, on some touched open stack, no oracle with them is pinned by the topmost fix level's contract (the one that opened the classes). A child that pins its own oracle can not reuse the root's classes for it. Records the stack's paths and that contract as the source. |
| `outside-class` | on some stack, a delta is not matched at **every** `FixLevel` by one class listing its boundary, operation and field byte for byte. Records the paths, the level's source and the delta indexes. |

`Authorize` never changes `eff`, and its result is never cached.

## The reproducer check (`fix.EvaluateReproducer`)

The visible test the fix declares must fail on the baseline and pass on the candidate, as the oracle harness observed it.
The evidence is a harness-signed report, a second artifact of the **oracle job's run attempt**, under its own signature
domain (`lightsout.reproducer-report/v1\x00`), so the oracle's report signature can never stand for it
(`oracle.VerifyHarnessSignature` and `SignHarnessArtifact`, domain-separated, small-order keys rejected).

- Artifacts: `lightsout-reproducer-report` and its signature `lightsout-reproducer-report.sig` (at most 64 KiB).
- Report JSON, every member required, unknown and duplicate members rejected, no NUL:

```
{"schema": "lightsout.reproducer/v1", "repo", "job": {"runId", "runAttempt", "jobId"},
 "baselineSHA", "candidateSHA", "oracleRevision", "configs": {"baseline", "candidate"},
 "overlay": [paths], "test": {"path", "name", "sha256"},
 "baseline": {"result"}, "candidate": {"result"}}
```

  A result is `passed`, `failed`, `error`, `skipped` or `not-run`. The overlay is the set of candidate files placed onto the
  baseline checkout: exactly the reproducer file. A build or load failure is reported as `error`.
- Order of checks, the first failure wins: invalid input (empty authorization ID, invalid reproducer, test digest not 64
  hex, no keys, an oracle decision that is not for this fix authorization: kind, ID, repo, issue, policy revision);
  `comparison-not-pass` (the decision passed and has exactly one passing result for the pinned oracle, revision and case
  manifest; the decision may carry results for several oracles, and a result for an oracle the authorization does not target passes with `UnusedDeltas` 0 when it shows no difference, so only the single passing result for the authorized oracle, revision and case manifest is evidence; pending and
  error mirror); `delta-unobserved` when that result shows no difference or `Result.UnusedDeltas != 0` (every authorized
  delta of a fix must be observed: "N of M authorized deltas were not observed"); one report and one signature (`report-missing`, `report-ambiguous`); the report's digest
  (`report-unbound`); the signature, **before** the report is parsed (`report-unsigned`, `report-unbound`, or
  `report-malformed` for a broken envelope); the strict parse (`report-malformed`); the bindings (`report-unbound`:
  repo, job = the oracle result's run, attempt and job, both SHAs, the oracle revision, the loaded configs); the test
  (`test-mismatch`: path, name, file digest and the overlay equal the reproducer); `not-red-on-baseline` unless the
  baseline result is exactly `failed`; `not-green-on-candidate` unless the candidate result is exactly `passed`.
- The decision carries the run, attempt and job, the report digest and the key ID.

## `fix.Reroute`

`Reroute(kind, authErr, oracleDecision, reproducerDecision)` is `RouteReclassify` when the kind is fix and the refusal holds
`switch-required`, `outside-class`, `no-fix-class` or `reproducer-path`; when the kind is fix and an oracle result is an
`unauthorized-difference`; when the kind is fix and the reproducer decision is `delta-unobserved`; and when the kind is task and a result is a `difference`. Everything else is `RouteNone`.

## What later items consume

- **WI-18**, in the merge transaction (never cached, always derived again):
  1. `PlanView.Fix` must be present and `Standing`.
  2. Resolve the current `eff` over the change paths together with `Fix.Record.Reproducer.Path`.
  3. `auth, err := fix.Authorize(eff, fix.Approved{ID: Fix.Revision, Repo, Issue, Record: Fix.Record})`.
  4. `oracle.Evaluate(eff, Input{Kind: fix, Fix: &auth, ...})`.
  5. `fix.EvaluateReproducer(auth, Fix.Record.Reproducer, od, ReproducerInput{artifacts of the same oracle run attempt, keys, sha256 of Reproducer.Path at the candidate})`.
  6. Both must pass. `fix.Reroute` decides the reclassification message.
  7. Persist and audit `auth.ID`, both decisions' bindings, `ReproducerDecision.ReportSHA256` and `KeyID`.
  8. Never cache the authorization or either decision.
- **WI-12i** (the oracle harness): reads the reproducer `{path, name}` from the committed fix spec file
  (`.lightsout/specs/issue-<n>/fix.md`, the fenced JSON block of `RenderFixSpec`). It runs the test in fresh sandboxes on
  the baseline with an overlay of only `test.path`, and on the candidate. It signs with the oracle harness key, which never
  enters a sandbox, and reports build or load failures as `error`.
- **WI-32** (the QE adapter): answers a `ScenarioRequest` of kind fix with `fix.Decode` and `Service.SubmitFix`.

## Open follow-ups

- Before and after value constraints, and case-ID restrictions, on classes.
- Semantic review that the visible test reproduces the reported behavior (today only that it is red then green).
- A compile-time check that a contract declaring classes pins an oracle on its stack (today `fix.StackOpen` and `oracle-mismatch` close such a stack at authorization; the oracle must be pinned by the topmost fix level's contract).
