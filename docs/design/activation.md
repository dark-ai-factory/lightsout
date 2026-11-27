# Contract activation and the protected policy path (CON-2, CON-6, CON-10)

Status: accepted after a Codex review, 2026-11-22. WI-11 lands the domain, the store state, batch authorization and
the comment intake. Merge wiring, install-wide revalidation and publishing the plan to the PR are follow-ups (see
"Not in WI-11").

## Principles

- **A protected change is a proposal, never a product change.** A product change (a factory change row of type
  product) that touches a protected path fails (CON-6; WI-14 owns the Verify gate). A protected proposal touches
  only protected paths and is approved on its own path.
- **The previous policy governs its successor.** Classification, validation, ownership and gate evidence for a
  proposal come from the *active* policy, never from the proposal (CON-2). A proposal cannot attest to its own
  adoption (CON-6).
- **Activation happens when the merge is observed.** Approval and merge are separate steps. An approved proposal
  changes nothing until the forge reports that the approved head landed and the landed protected files match what was
  approved. Until then the previous policy governs every PR, the proposal included. A closed, force-pushed or ejected
  proposal never becomes policy.
- **Authorize at execution, nothing cached.** Approvals are kept as *pending evidence*: canonical comment IDs. At the
  execution step every pending comment is re-read by ID and the whole set is authorized in one transaction, together
  with the state change. A stored grant is never reused (SEC-10).

## Packages

| Package | Responsibility |
| --- | --- |
| `internal/activation` | Plan, classification, approval identity, intake, approve and observe transitions. |
| `internal/authz` | `Check` (all checks except consumption, audits denials, never grants) and `AuthorizeAll` (batch). |
| `internal/store` | Row kind `repo` (the active policy pointer). |
| `internal/contract` | Raw-byte digests of the contract files a `Set` was loaded from. |
| `internal/loop` | Change commands on pull requests, routed to a typed handler; exported command grammar and decision builder; app-mediated comments are not a person's word (#27). |

## Active policy state

A store row of kind `repo`, ID = the forge repository ID, one per managed repository. No row means nothing was ever
activated (generation 0).

- `CurrentRevision` is the **active policy revision**: the full commit SHA of the landed merge that activated the
  policy. Verify (WI-14, WI-18) reads contracts and CODEOWNERS at this SHA.
- Payload v1: `generation` (activations so far, at least 1), `trust_digest` (`contract.TrustDigest` at activation),
  `install_revision`, `contracts` (each contract file path and the SHA-256 of its raw bytes), `codeowners` (the
  governing file's path and raw-byte SHA-256, or none), `change` (the proposal's change node ID).
- Only the observe transition writes it, by a compare-and-swap on version and `CurrentRevision`. Two first activations
  racing on an absent row: exactly one creates it.

## The proposal (change row)

A store row of kind `change`, ID = the pull request's issue node ID (stable across renames and transfers).

- Payload v1: `type` (`protected-proposal`), `pr` (number), `head` (the head SHA the plan was computed at), `plan`
  (the plan digest), `areas` (key, paths, revision for each), `pending` (see below), `used`, `state` (`collecting`,
  `approved`, `activated`), and on approval the `merge_intent` and the `evidence`. Abandoning a proposal that is
  closed unmerged arrives with the merge wiring (#30).
- **Pending** holds `{comment ID, area key, principal}`. A principal keeps at most one entry per area (a newer comment
  of the same owner supersedes the older), and each area holds at most 8 entries, so one owner cannot fill the list
  and a full area refuses only itself.
- **Used** holds the comment IDs consumed by committed approvals, in the order they were consumed, at most 512 (past
  that, an approval is refused with `approval-limit`). A reset (a new plan) never clears it. Intake ignores a consumed
  comment that still passes `Check` (no pending entry, no write, and no audit record: nothing new was decided, the
  decision was authorized and consumed already). `Check` runs first, so a consumed comment redelivered under a plan
  that changed meanwhile is denied as stale and audited like any other. Approve skips consumed comments when it
  collects. Without it a head that rewinds to an approved plan,
  with a redelivered consumed comment, would make Approve replay a consumed decision and fail.
- **Merge intent** (written by Approve, read by Observe): expected `head`, `plan` digest, `base` (the trusted base),
  `generation` (the active generation the plan was made under, 0 for a bootstrap), `trust_digest` and
  `install_revision`.
- **Evidence** (written by Approve, bounded): the trusted CODEOWNERS revision and path, the install revision, the
  contract files the validation checked (`Scope.Checked`, at most 256 kept, the audit record carries the full count and
  digest) and the registry's answer for every gate it asked about (gate reference, registered; at most 256 kept). The
  approval's audit record carries `codeowners_revision`, `codeowners_path`, `install_revision`, `checked_count`,
  `checked_digest`, `registry_count` and `registry_digest`, since the full lists do not fit an audit attribute (4 KiB).
- `CurrentRevision` is the plan digest. Every write that depends on a plan is a compare-and-swap on it, so a plan that
  moved between `Prepare` and the transaction is `store.ErrConflict` and the work is redone.
- A PR the store already knows as a product change is never a proposal.

## Trusted base

- **Generation ≥ 1:** the active policy revision. A drift check runs first. The active revision must be an ancestor of
  the default-branch head (`Commits(head, active)` is empty; unrelated histories are not-found, and both block), and
  `Compare(active revision, default-branch head)` must contain no protected path under the active policy. Drift
  (protected files on main that were never activated, for example an admin bypass or a rewritten branch) blocks every
  activation until resolved. The ancestry test comes first because the compare is three-dot, relative to the merge
  base, and says nothing about a head that does not contain the active revision.
- **Generation 0 (bootstrap, CON-10):** the head of the default branch, resolved at execution with `ResolveRef` on the
  configured `refs/heads/<name>`. The branch name comes from configuration, never from the PR payload. Unrelated
  merges to main make a bootstrap approval stale; that is accepted for v1. Branch-protection evidence for that ref is
  not provable on real GitHub yet (#25); WI-18's install check owns it.
- **Install baseline.** `New` rejects a baseline whose protected patterns do not cover every CODEOWNERS location
  (`codeowners.Locations()`), so an ownership file cannot be added unprotected at a higher-priority location. The
  baseline also decides what else is protected; CI definitions (`.github/workflows/**`) belong in it, and an edit that
  touches only them is a protected proposal of its own, mixed with product code it is blocked.
- **A proposal must contain the active revision** (`behind-active-policy`). At generation 1 and later the PR head
  must descend from the active revision (`Commits(head, active)` is empty). A proposal branched before the last
  activation holds older copies of protected files than the policy that judges it, and its three-dot delta would hide
  that. It rebases first.
- The trusted contract set is the active revision's (empty at generation 0). Trusted ownership is `codeowners.Load`
  at the trusted base. Any load error blocks. There is no fallback. Both are checked against the repo row: the
  contract files against its `contracts` digests, and the governing CODEOWNERS path and raw-byte SHA-256 against its
  `codeowners` record (absent equals absent). A mismatch is `trusted-invalid`, so a row that no longer describes the
  repository at its revision never governs.

## Forge failures: block or retry

A forge read that fails is one of two things. A failure no retry can clear (`forge.ErrTooLarge`, `ErrInvalid`,
`ErrSymlink`, `ErrUnsupported`, `gittree.ErrInvalidEntry`, or a file that must exist and does not) says the content
cannot be read as it stands: the plan blocks with a fixed reason chosen by the *caller* of the read, never by the
helper (an oversized head tree is `invalid-contracts`, an oversized trusted tree `trusted-invalid`, an unreadable
comparison `tree-unreadable`, a landed commit that cannot be read `landed-mismatch`). Otherwise intake would fail and
be retried forever, unanswered and unaudited, and anyone able to put an oversized blob in a branch could keep the
factory busy. Only `forge.ErrIncomplete`, `*forge.RateLimitError`, store errors and context errors stay plain
retryable errors. This is a whitelist: only the permanent errors above (and a symlink, special entry or invalid entry
when comparing landed files) block or make an entry irregular. Any other error, unknown status, `forge.ErrForbidden`
or a network failure included, is a plain error the caller retries, so a transient 502 never becomes a permanent
`landed-mismatch`. A truncated ancestry answer (`forge.ErrIncomplete` from `Commits`) is also retryable today even
though a non-empty answer already proves "not an ancestor" (#32 changes the adapter).

## Work per call

Every `Prepare`, `Approve` and `Observe` call reads the forge through a per-call memo. `Tree` is memoized by
(repository, SHA), and `ReadFile` is not forwarded to the forge at all: it is the memoized tree plus `fs.ReadFile`
(a missing file is `forge.ErrNotFound`, a symlink on the path keeps `forge.ErrSymlink`), because the GitHub adapter's
own `ReadFile` rebuilds the whole commit tree per call. File contents are memoized by (repository, SHA, path). So
the activator calls the forge's `Tree` at most once per (repository, SHA) and `ReadFile` never. The memo is a value
of the call, never package state, and is dropped when the call returns: nothing is cached across calls (SEC-10). An
answer a retry could change (incomplete, rate limited, cancelled) is not remembered.

Also bounded: a plan reads at most `MaxCaseManifests` (64) distinct oracle case manifest paths, more blocks as
`too-many-manifests`. Not bounded by this: `Compare` and `Commits` still list trees and commits inside the adapter,
once per call that needs them (a drift check, the delta, the landed comparison).

## Plan

`Prepare(ctx, repo, pr)` reads only. It returns a `*Plan` or a typed `*BlockedError{Reason}` with a fixed reason
vocabulary (never error text).

1. **Re-read the PR.** It must be open, target the configured default branch, and not be known as a product change.
2. **Trusted base**, as above, with the drift check.
3. **Classify the PR's own delta.** `Compare(default-branch head, PR head)` (three-dot, so the delta from the merge
   base). Each `Path` and `PreviousPath` is classified by the *trusted* policy in one
   `Policy.Resolve` call, so one change has one work budget: product (no protected path), protected proposal (only
   protected paths) or mixed (blocked). A path that is not a valid repository path blocks as `invalid-path`, and a
   change beyond the work budget (`contract.ErrTooComplex`, for example more than `contract.MaxResolvePaths` paths)
   as `too-complex`. A forge answer that is known to be incomplete (`forge.ErrIncomplete`) is not a policy outcome:
   it is a plain, retryable error.
4. **Load both contract sets.** Trusted, and the proposal's at the PR head. Changed contract files are those whose
   raw-byte digest differs, plus added and removed files, including both sides of a rename. At generation 0 every
   contract file at the head is changed, since none is active yet; that includes files already on main. A changed
   contract file that the Compare list does not show must hold the default branch head's bytes, else the plan cannot
   show that the delta is complete (or the default branch is behind the active policy) and blocks as
   `behind-default-branch`.
   Only `.factory.yaml` is a contract. `contract.Load` reports `.factory.yml` and every name that folds to a contract
   file name (`contract.IsContractFileName`) as misnamed, so a proposal holding one fails to load and blocks.
5. **Validate under the install baseline and defaults.** A full `Compile` of the proposal set (always, WI-04a), and
   `ValidateChanged` with the changed directories, the install registry (always non-nil) and the stored trust
   digest. Every `darkMergeOracle.caseManifest` is read at the head, checked against its pin and validated with
   `oracle.ValidateManifest`. A manifest path must be protected under the trusted policy (install config protects the
   manifest directory), else the plan blocks. That keeps a manifest change and its pin together on the protected path.
6. **Successor CODEOWNERS.** Load the head's CODEOWNERS too. It must load. If the governing location changes (a file
   added at a higher-priority location, or the governing file removed), the displaced and the incoming paths both join
   the approval paths.
7. **Areas.** Every path to approve is grouped by the trusted CODEOWNERS rule that owns it (`File.Owners`): the
   changed protected paths of the delta, the changed contract files, and the governing CODEOWNERS paths from step 6.
   An area's key is the trusted file's revision and path and the rule's line. Its paths are sorted and deduplicated.
   A path with no owner, or whose winning rule has no owners, blocks.
8. **Identity.** The plan digest is SHA-256 over a domain string `lightsout/contract-activation/v1` and the
   length-prefixed fields: forge, installation ID, repository ID, change node ID, PR number, active generation, trusted
   base SHA, head SHA, install revision, current trust digest, and the areas (keys and paths). Each area's approval
   revision is SHA-256 over `lightsout/contract-activation-area/v1`, the plan digest and the area key. The area
   revision is `authz.Target.Revision`. Binding the change node ID stops a command copied to another PR at the same
   head. A head that moves and later returns to the same SHA keeps its revision: a commit SHA names an immutable tree,
   the same binding as a lights-on approval (CON-8).

`Plan.Render(w)` writes the owner-facing view: head, trusted base, generation, the changed contract files and their
gates (the CI mappings an onboarder draft declares, CON-10), validation results, and each area's paths and the
exact command to approve it. Escape all repo text with `contract.EscapeText`.

### The plan as a check run (WI-12b)

`Plan.CheckRun()` builds a `forge.CheckRunInput` named `lightsout/contract-activation` on the plan's head: completed
and **neutral**. `PublishPlan(ctx, w, p)` creates it through a `CheckWriter` (one method, `CreateCheckRun`). The check is
informational and is never gate evidence. A neutral conclusion satisfies a required check, so **it must never be
configured as a required check**.

- **The summary** is fixed text: the digest, head, trusted base and generation in code spans, then one line per area,
  exactly ``- Area `<key>` (N paths): approve with `/lightsout activate-contract <area revision>` ``. Every value from
  the repository goes through `markdown.Code`, which escapes before it wraps in a code span, so a path cannot add a
  line, a mention, a link, a heading or an approval command. A hostile key that contains the command word has it
  broken as well, so `/lightsout` appears only inside the fixed approval spans.
- **All or nothing.** If the complete summary does not fit `forge.MaxCheckOutputChars`, the summary is a fixed message
  ("This plan has N owner areas, too many to list in one check run. Split the proposal."), the title says so, and no
  approval line is published at all. A partial list of commands is never shown.
- **The text** holds one entry per changed contract file (with its gates), one for validation and one per area with
  its paths, fitted by whole entries with an "N more entries not shown" line. A group is never cut in half.
- **No call site yet.** Publishing needs a fresh `Prepare` on each PR re-read, which arrives with WI-18 and WI-19.
  `serve` registers `activation.Verb()` with WI-11b and WI-18.


## Intake: an approval comment

Command `/lightsout activate-contract <area-revision>` on the proposal PR (operation `activate-contract`, role
`contract-owner`, repo scope, subject `change`). The comment router reads the comment, rate-limits it and builds the
decision as for every verb, then hands it to the activation handler:

0. **Pre-authorization gates.** Before any forge read of the proposal, the decision's principal must be a user (a bot
   or an app is not a person), the comment must be the original (not edited, not quoted), and the forge must say the
   principal holds at least write access on the repository (`RepoPermission`, read live; an unknown or revoked actor
   has none). Anyone else is refused through the same audited denial as a blocked plan, with no `Tree`, `Compare` or
   `ReadFile` call, so a non-owner cannot make the factory plan a proposal. These gates only save work: they never
   grant, and step 3 still decides at execution.
1. Prepare the plan fresh. A blocked plan, or a pull request whose node ID is not the one the router routed, refuses
   the command through an audited denial: the returned transaction checks the decision against the change subject
   with an empty target (no revision, no area), which authz denies and audits whoever the commenter is, so probing a
   blocked proposal leaves exactly one record on the denial chain. The router maps the denial to `refused`, and logs
   it; the handler does not log.
2. Find the area whose revision the command names. If none, use the first area as the target, so the stale or
   unknown revision is denied and audited.
3. `authz.Check` the decision against `Target{Revision: area revision, Paths: area paths}`, with a role source built
   for this execution from the trusted CODEOWNERS (a role source of one repository never serves another). A denial is
   audited and refuses the command.
4. In the transaction, after `checkActive` (the active policy is still the one the plan was made under, else
   `store.ErrConflict`): read the change row. A comment in `used` does nothing. A row that is not
   `collecting` is never reset or overwritten while its merge intent's head is still the PR head: an approved proposal
   is in the merge queue, and resetting it would erase the approval the head merges under (nothing would then
   activate). That command is refused through the audited denial. When the PR head has moved away from the intent's
   head, the approval is stale and the row starts over. If the row is missing, or its plan
   digest differs, the row is (re)written with the new plan and an empty `pending`, keeping `used` (approvals bound to
   the old plan are stale anyway), but only when the row is the very version Prepare read: a plan computed against an
   older row never resets a newer one, it is `store.ErrConflict` and the loop retries with a fresh Prepare. A pass
   then adds `{comment ID, area key, principal}` to `pending` under the rules above. Nothing is consumed and no grant
   is written.

A comment made through an app is not its author's word (#27): the router builds its principal as an app, so
`authz` denies it as not a person, and audits it.

## Approve: the execution step

`Approve(ctx, repo, pr, candidateSHA)` is called by the merge path (WI-18) right before it enqueues the proposal. In
WI-11 tests call it directly.

1. Prepare the plan fresh. The PR head must equal the plan's head.
2. Require gate evidence: a required `GateEvidence` dependency is asked whether the *trusted* policy's gates passed
   on `candidateSHA` with evidence the proposal cannot control. There is no permissive default, so production cannot
   approve until WI-18 supplies one.
3. Re-read every pending comment by ID (`GetComment`), re-parse it with the same grammar and rebuild its decision.
   Deleted, edited or no-longer-matching comments drop out, and so do comments in `used`. For each area pick the
   oldest decision naming it.
4. Every area needs a decision, else `BlockedError{incomplete-approvals}` and no write. When the stored row is
   approved or activated for another plan digest while its merge intent still names the PR head, intake refuses to
   reset it, so Approve reports `stale-approval` instead: the owner must push a new commit to start a new proposal
   (or the proposal must be abandoned, #30) before it can be approved again.
5. In one transaction: CAS the change row on its plan digest; `authz.AuthorizeAll` all chosen decisions, one target
   per area (an owner of two areas approves each one); write the row as `approved` with the merge intent (head, plan,
   base, generation, trust digest, install revision), the evidence, and the chosen comments added to `used`; append a
   state-transition audit record with the plan digest, evidence digest, counts and the evidence attributes. Any denial
   rolls everything back. The denials stay on the denial chain.

## Observe: activation

`Observe(ctx, repo, merge forge.ObservedMerge)` runs when the forge reports a merge of an approved proposal. The
`ObservedMerge` is only a claim: Observe checks it against the forge and the store. Anything that fails adopts nothing
and returns a `*BlockedError`. A non-adopted merge is returned to the caller, which logs it; auditing it as a policy
breach is the merge wiring's (#30). Observe itself neither logs nor audits it.

1. The change row must be `approved` and `merge.HeadSHA` must equal its merge intent's head. Otherwise nothing is
   activated (a merge of an unapproved head is a policy breach to report, not to adopt).
2. The active state must be the one the approval was planned under (no generation mixing): no repo row when the intent
   says generation 0, else the same generation and active revision (`stale-base` otherwise), and the same install
   trust digest and install revision as the Activator's (`install-changed`). Approvals A and B made at generation 0
   cannot both activate, nor can B activate on top of A.
3. Re-read the pull request (`GetPullRequest`): it must be merged (`not-merged`), its head must be the intent's head,
   and its base ref must be the configured default branch (`wrong-base`). The merged commit must be reachable from
   the current default-branch head (`ResolveRef`, then `Commits(head, merged)` empty; `not-on-default-branch`), and
   the trusted base must be an ancestor of the merged commit (`Commits(merged, base)` empty; `not-descendant`).
   Without the last test a squash commit on a branch forked before the active revision could revert approved files
   and still compare clean, because the compare in step 4 is relative to the merge base.
4. Verify the landed tree: `Compare(trusted base, merged commit)` classified by the trusted policy. Every protected
   path that differs must be one of the approved area paths, with the same raw bytes and mode as at the approved
   head. The landed contract set must load, compile, and have the approved head's digests for every changed file.
5. In one transaction: require the change row to be unchanged and the repo row to be exactly the intent's (absent at
   generation 0, else the same revision and generation, else `stale-base`), CAS the repo row to
   `CurrentRevision = merged commit`, generation + 1, the new digests; set the change row to `activated`; append a
   state-transition audit record. Delivering the same observation twice activates once: the transaction takes the
   change row `FOR UPDATE` first, so a second delivery of the same observation waits for the first and then finds the
   change `activated` (a no-op success, never `stale-base` or a conflict). A different proposal approved under the
   same policy state finds the repo row moved (`stale-base`), or fails its CAS and is redone. The lock order is change
   row, then repo row, then audit head, and no other transaction takes a repo row lock before a change row lock.

## Not in WI-11 (follow-ups)

- Merge wiring ([#30](https://github.com/elliott-davis/lightsout/issues/30), WI-11b): calling `Approve` from the merge
  path, a production `GateEvidence` that proves independent evidence under the previous policy for the exact queue
  member, a merge intent that blocks dependent promotions until its outcome is known, calling `Observe` from observed
  merges, abandoning a proposal that is closed unmerged, and auditing a merge that was not adopted as a policy breach
  (WI-18). Until then a non-adopted merge is only returned to the caller.
- Install change ([#31](https://github.com/elliott-davis/lightsout/issues/31), WI-11c): a new install revision runs a
  full `Compile` and `CheckGates` across every managed repository and reports failures without deactivating (WI-07
  note), and an install generation fence in `Approve` lands with the install activation flow. WI-11 only binds the
  install revision and trust digest into the merge intent and refuses to adopt on a mismatch.
- Publishing `Plan.Render` as a check run on the proposal head ([#22](https://github.com/elliott-davis/lightsout/issues/22),
  WI-12b).
- Calling `Prepare` from pull-request events, which are re-read placeholders today (WI-18, WI-19).
