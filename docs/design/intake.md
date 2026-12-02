# Intake on GitHub issues (INT-1, INT-2, INT-3, INT-8, INT-11, INT-12)

Status: draft. WI-19 lands the state machine, the proposal and the decision commands, and split execution, all against
the forge fake. WI-20 extends it past the classification (scenarios, plan, hand-off: `specplan.md`). Wiring it into `factory serve`, the production refiner and the GitHub adapter's key lookup are
follow-ups (see "Follow-ups"). INT-1's clause that GitHub Checks link gate results is out of scope here and stays open
(see "Moved to WI-20 and WI-18").

Code: `internal/intake`; `internal/loop` (`issues.go`, `events.go`, `command.go`); `activation.Activator.ActivePolicy`.

## Principles

- **An issue is a row.** Kind `issue`, ID the issue's node ID (it survives a transfer). The payload is versioned JSON
  (`v: 1`), decoded strictly with `encoding/json/v2` (unknown and duplicate keys are rejected).
- **Events are hints.** A webhook says "re-read issue N". Everything acted on comes from the forge at execution time:
  the issue, its comments, the ideator's live repository permission and the active policy.
- **Everything untrusted is bounded, validated and escaped.** Issue and comment text, and every field of a draft,
  are untrusted (SEC-1). Text is escaped (`internal/markdown`) when the factory writes it, and raw text is never logged
  at info level.
- **API first** does not apply: intake serves no HTTP API of its own. It is a `loop.IssueRereader` and a
  `loop.IssueHandler`.
- **Submitting an idea is a factory state transition, not an authz decision.** A draft carries no authority and
  grants nothing. It is accepted only when it answers the issue's current refinement request (`RequestKey ==
  RefineRequested`) and the issue is refining. It is audited as a state transition by the factory actor. What needs a
  human decision, with a role, is *confirming* the proposal (`confirm-classification`) or choosing the split
  (`decide-split`).

## States

| State | Meaning |
| --- | --- |
| `awaiting-ideator` | No eligible ideator is bound (a bot-opened issue, or an author without enough access). Nothing is requested or approved. |
| `refining` | The refiner has been asked (or will be) to answer for the current input. |
| `proposed` | An idea or split proposal is open. `Row.CurrentRevision` holds its revision, and only in this state. |
| `refused` | The idea cannot be built (INT-12). The receipt says why and how to unblock it. |
| `classified` | The ideator confirmed an idea. `Row.ApprovedRevision` holds the revision. The type is set on the issue. Only briefly: the next re-read moves it on (below). |
| `scenarios` | A classified feature: QE is asked for scenarios (WI-20, `specplan.md`). |
| `scenarios-proposed` | The scenarios are posted. `Row.CurrentRevision` holds their revision. |
| `fix-recording` | A classified fix: QE is asked for the fix record and its one visible scenario (WI-22, `fixes.md`). There is no ideator approval after it. |
| `planning` | The scenarios are approved (a task skips them) or the fix record is authorized, and the spec writer plans. The feature row holds the plan. |
| `splitting` | The ideator chose children. The factory is creating and linking them. |
| `split` | Every kept child is linked or reported as a link conflict. |
| `withdrawn` | The issue was closed. |

Transitions, each audited (below):

- arrival: `none -> refining` (bound) or `none -> awaiting-ideator`;
- `refining -> proposed | refused` by `Submit`; `refining` stays `refining` for questions;
- `proposed | refused -> refining` when the input changed, or when the policy generation moved and no reasons remain;
- `proposed -> refused` when the policy generation moved and the paths now have reasons;
- `proposed -> classified` (`confirm-classification`) and `proposed -> splitting` (`decide-split`);
- `classified -> scenarios` for a feature, `classified -> fix-recording` for a fix and `classified -> planning` for a
  task, when `Classification.Revision` equals `ApprovedRevision` (a mismatch moves nothing);
- `fix-recording -> planning` by `SubmitFix` with an authorized record, and `fix-recording -> refining` for an ambiguity
  or a refusal (`fixes.md`; no ideator approval and no command);
- `scenarios -> scenarios-proposed` (`SubmitScenarios`), `scenarios-proposed -> planning` (`approve-scenarios`) and
  `scenarios-proposed -> refining` (`reject-scenarios`, with the ideator's reasons), `scenarios-proposed -> scenarios`
  when the receipt was tampered with;
- `classified | scenarios | scenarios-proposed | fix-recording | planning -> refining` when the title or body changed (a comment alone does not);
- `splitting -> split` when every kept child is linked or a link conflict;
- any state `-> withdrawn` when the issue is closed, and `withdrawn -> refining` (or `awaiting-ideator` with no ideator)
  when it is reopened.

## Binding the ideator (INT-1)

`ideator = {forge, id, login, basis}`. Only these bind:

- **On arrival**, the issue's **author**, when the author's actor kind is `user` and the live
  `RepoPermission(repo, author)` is at least `MinIdeatorPermission` (default `write`). Basis `author`. `BindingGen`
  becomes 1.
- **A split child** binds to its parent's ideator, basis `split-parent`, `BindingGen` 0, from the parent's row, never
  from text.

A bot, an app, a person without enough access or an unknown account binds nobody. A commenter, a mention, a pasted
`Split from #N` or a pasted marker never binds or inherits (SEC-11). A bot-opened issue stays `awaiting-ideator`
until delegation exists (WI-19b).

**BindingGen** counts bindings of the row, only grows and never resets. A transfer increments it. The refinement key
contains it, so a refinement for an earlier binding answers nothing.

**Eligibility at execution.** The role source (`ideatorRoles`) says yes only when the role is `ideator`, the principal
is a `user`, the target's scope is the repository and its subject equals the row's subject, `(forge, id)` equals the
bound principal, and the **live** `RepoPermission(scope, id)` is at least the minimum. `PermNone`, `ErrNotFound` and an
unknown permission are no. Any other error is returned, so the command is retried and never decided. A nil binding is
always no. The login is never used for identity.

## Digests

All digests use `lp(s)` = 8-byte big-endian length, then the bytes (as `activation`'s `lp`), SHA-256, lowercase hex.

- **Proposal revision**, in order: `lp("lightsout.intake.proposal.v1")`, `lp(forge)`, `lp(node)`, `lp(decimal seq)`,
  `lp(kind)`, `lp(type)`, `lp(summary)`, `lp(decimal count)` and `lp(path)` for each path (sorted, deduplicated),
  `lp(decimal count)` and `lp("<n>:<relation>")` for each related issue (sorted by `n`), `lp(decimal childCount)` and,
  for each child in draft order, `lp(1-based index)`, `lp(title)`, `lp(summary)`, then its own count-prefixed sorted
  paths. `seq` only grows (every submit increments it), so an identical proposal on another issue, or on this issue
  again after a reverted edit, has another revision.
- **Choice** `ChoiceDigest(revision, kept)`: `lp("lightsout.intake.split-choice.v1")`, `lp(revision)`,
  `lp(decimal count)`, then `lp(decimal index)` for each kept index in ascending order.
- **Pending revision** `lp("lightsout.intake.pending-input.v1")`, `lp(node)`, `lp(fresh input digest)`.
- **Receipt marker**: the first 32 hex digits of SHA-256 over `lp("lightsout.intake.receipt.v1")`, `lp(node)`,
  `lp(decimal seq)`, `lp(kind)`, `lp(hex SHA-256 of the receipt text without its marker line)`.
- **Input digest**: `lp("lightsout.intake.input.v1")`, `lp(title)`, `lp(body)`, `lp(content version)`, then for each
  counted comment in ID order (shorter ID first, then bytewise): `lp(id)`, `lp(hex SHA-256 of body)`,
  `lp(edit state)`, `lp(comment content version)`. The content versions are the forge's `ContentVersion` of the issue
  and of the comment: opaque, different after every edit (a revert included). A comment is
  counted when it is authored by the bound ideator's `(forge, id)`, has no `ViaApp`, and holds no command (the closed
  grammar returns `no-command`). Factory comments, other people's comments and commands are never part of it. The
  **title/body digest** is `lp("lightsout.intake.titlebody.v1")`, `lp(title)`, `lp(body)`, `lp(content version)`.
- **Refine key**: `intake-refine/` and the hex HMAC-SHA256, under the install's refine-key secret
  (`Config.RefineKeySecret`, at least 32 bytes), over `lp("lightsout.intake.refine-key.v1")`, `lp(node)`,
  `lp(decimal bindingGen)`, `lp(decimal round)`, `lp(input digest)`: its length is fixed, whatever the node ID is. The
  fields are public, so a plain digest could be rebuilt by anyone and a draft could answer another issue's request
  (SEC-1); under the secret only the factory can mint a key. It stays deterministic, so a retry keeps its key, and
  `Submit` compares keys in constant time. **WI-19a must supply the secret from the install's secrets.**

Golden vectors are in `testdata/digests.golden`, updated with `go test ./internal/intake -run
TestSplit_RenderParseExecuteGolden/golden -update`.

## The command-currency rule

A command (`/lightsout confirm-classification <rev>`, `/lightsout decide-split <rev> <choice>`) is checked at
execution (`HandleIssueCommand`). Before its transaction the handler reads the issue's comments, computes the **fresh
input digest**, the issue's identity (`repo`, `number`, `transferred_from`) and whether it is open, and, for an open
proposal, the active policy generation. In the transaction it builds the target from the row:

- Operation: confirm for an idea proposal, decide-split for a split proposal, and the command's own operation when
  no proposal is open (so a confirm on a split, or a decide-split on an idea, is `wrong-operation`).
- Scope and subject come from the row's repository and node.
- **Revision** is `Row.CurrentRevision` only when the state is `proposed`, the row's input digest equals the fresh one
  (it includes the forge's `ContentVersion`, so a reverted edit counts), its identity equals the forge's, the issue is
  open, the policy generation equals the row's (read again in the transaction and fenced, `Policies.FenceGenerationTx`,
  below), the ideator is the one read, the comments hold the proposal's receipt as the factory wrote it (a factory
  comment, never edited, with the stored body; a receipt not yet marked done counts when that comment is there) and the
  forge gave **evidence** (below). In every other case the target carries a revision that is not the one the
  command names (never the pending revision, which anyone can work out), so the command is denied `stale` and audited
  on the denial chain, as is a missing row. A command whose comment is gone, or whose body or edit state is not what
  the router read, is refused before the transaction.
- **Choice** for a split is the command's choice when it equals `ChoiceDigest(revision, S)` for a non-empty subset
  `S` of the proposal's children (those are the kept children), and empty otherwise (denied `wrong-choice`).

`authz.Authorize` then runs with the per-execution role source. A grant is acted on only when the row really is the open
proposal at the grant's revision; otherwise the transaction returns `ErrRefused` and nothing commits. A proposal whose
receipt was edited or deleted is sent back to `refining` by the next re-read (basis `proposal-tampered`), and gets a
new revision. When the policy generation moved between the handling and the transaction, the denial is audited and
the transaction commits only its request for a re-read; a denial that could not be audited (`loop.TransientDenial`) is
not final, so the error is returned and the loop runs the command again. A denied transaction rolls back (the loop turns a real denial
into a refusal), so when the command arrived before the re-read that would have noticed an edit, a close or a
transfer, or a policy change, the re-read is requested in a transaction of its own **before** the command's.

**The policy fence.** On PostgreSQL (READ COMMITTED) a plain read of the active generation does not stop an
activation that commits right after it. `Activator.FenceGenerationTx` reads the repository's row and rewrites it
unchanged with a compare-and-swap on the version it read, the same write an activation makes (`observe.go`), so the
command's transaction and a concurrent activation can not both commit: one of them gets `ErrConflict`. The cost is
contention: commands of one repository take its row for writing one after the other, and an activation waits behind
them. It is called only for a command whose proposal is otherwise current, before `Authorize`.

**Evidence.** A command is current only when the forge supplied `ContentVersion` for the issue and for every counted
comment; without it a reverted edit can not be told from no edit, so the command is denied `stale` (audited), even
when nothing differs in the digest. Planning and refinement need no evidence. The GitHub adapter (WI-12j) supplies
both versions (the issue's from its edit history and text, each comment's likewise, empty when the forge's answers for one
read disagree), so a read that raced an edit is `stale` and is read again.

On a grant the row moves (`classified`, or `splitting` with the kept children `ready`), `ApprovedRevision` is the
revision, `CurrentRevision` is cleared, a decision receipt is recorded, and the transition is audited. A granted
decision and the receipt name the escaped login, the forge principal ID, the operation, the revision, the choice and
the kept titles.

## Type mapping and label ownership (INT-3)

Nothing is set on the issue before confirmation. After `confirm-classification` the type is `feature`, `task` or
`bug` (the draft's `fix` is a bug), set with `SetIssueType`, which reports native or label.

The factory owns exactly:

- the labels `lightsout:intake-<state>`: one, naming the row's state, others with that prefix removed;
- once classified, the type, and the labels `type:feature`, `type:task` and `type:bug` that would contradict it: with
  `TypeNative` all three are removed; with `TypeLabel` only the other two of the three are.

The mechanism `SetIssueType` reports is recorded in the row (`classification.type_via`: `native` or `label`), so a
later pass knows the type is set without asking the forge again: natively when the issue's type equals it, by label
when the type is empty and `type:<t>` is there. It then makes no `SetIssueType` and no `GetIssue` call, and still
removes the contradicting labels by the recorded mechanism. With no mechanism recorded, `SetIssueType` is called, which
also removes a stray label on a repository with native types.

Labels are compared case-insensitively (`TYPE:Bug` is `type:bug`). Every other label (`type:security`, `bug`, ...)
is never touched. A pass that finds nothing to change makes no write.

## Refusals and unblock text (INT-12)

Feasibility is assessed in `Submit` (and again when the policy generation moves) from `Policies.ActivePolicy`, which
reads the active policy **without CODEOWNERS** (INT-8). Each path is resolved and classified exactly as the path-access
gate does (`shape.pathAccess`), so an idea that passes here is not blocked there for coverage or access:

| Resolution | Result |
| --- | --- |
| no active policy (`ErrNoActivePolicy` or `*BlockedError`) | `no-contract` for every path |
| protected path | allowed, with a note: a contract change, activation needs contract-owner approval later |
| not covered | `no-contract` |
| forbidden, or an unknown access level | `forbidden-paths` |
| none | `not-writable` |
| read-only | allowed, with a note: a path owner approves at Verify (CON-7) |
| writable | allowed |
| `ErrTooComplex` | `paths-unresolvable` |

Verify resolves the whole change under one work budget, so once the paths pass one by one each change unit (an idea's
paths, or one child's paths of a split) is also resolved together, with `Policy.Resolve`; a unit that is too complex is
`paths-unresolvable` over its paths. A note names at most 25 paths and says how many more there are.

`OtherRepos` that is not empty is `multi-repo`; a refusal draft adds `infeasible` with the escaped explanation. Any
other error is returned, so it retries: **a transient error is never a refusal**. Reasons carry the policy generation
and at most 25 escaped paths. A refusal always fits a comment: when it is too long, fewer paths are listed ("N more
paths not shown") and every code keeps its unblock text. `infeasible` and `multi-repo` do not depend on the policy and
are carried over when the generation moves; a new generation that finds the same codes, paths and totals is not a new
refusal. Fixed unblock text, matched to Verify:

- `no-contract`: add or activate a contract that covers these paths, approved by its owners (CON-2);
- `forbidden-paths`: avoid these paths, or a contract owner changes the contract;
- `not-writable`: the covering contract grants no write access; a contract owner changes it;
- `multi-repo`: open one issue per repository;
- `paths-unresolvable`: narrow the paths;
- `infeasible`: the refinement found the idea cannot be built as described.

There is **no owner gate at intake** (INT-8): the ideator is the issue's author, not a code owner, confirming needs no
owner approval, and CODEOWNERS is never read. Owner approvals happen at Verify (CON-7) and activation (CON-2).

A refused issue returns to `refining` when the ideator replies (the input changed), or when the policy generation
moved and no reasons remain. Re-evaluating refused issues when a policy is activated, without an issue event, is WI-19e.

## Draft bounds (INT-2, SEC-1)

`Submit(ctx, Draft) (revision, error)`. Any failure of these is `ErrInvalidDraft`, with no draft text in the error:

- text up to 8 KiB and valid UTF-8 without NUL; titles 1 to 256 bytes on one printable line; every enum checked;
- idea paths 1 to 200, each valid under `pathglob.ValidatePath`; each split child 1 to 200; all paths of a draft
  together at most 128 KiB;
- related: up to 20, distinct, in the same repository, re-read with `GetIssue` (it must exist and not be the issue
  itself; a pull request is allowed and flagged);
- split children 2 to `MaxChildren` (default and maximum 5: a split lists one command per non-empty subset);
- the rendered comment at most 60000 bytes.

`ErrStaleDraft`: no row, not refining, or `RequestKey != RefineRequested`. A refiner answers asynchronously: an answer
that arrives before the row records the request is stale, and the refiner retries.

The proposal comment shows the escaped summary, the type, the paths, `#N` links (pull requests marked) and the exact
command. A split proposal lists the children with 1-based indexes and escaped titles, and inside `<details>` one entry
per non-empty subset (`Keep: 1. Title; 3. Title` and its command), ordered by subset size and then lexicographically
by indexes.

Nothing a proposal shows is cut: a draft whose summary (a split's own summary at half the room), a child's summary, a
question (its share of the room) or a path is longer than the comment shows it, once escaped, is `ErrInvalidDraft`.

A kept child of a split stays a feature (INT-11): a draft for a child must be an idea of type `feature`, a question or a
refusal, never a task, a fix or a split, so a child can not be split again.

## Receipts and reconciliation (NFR-5)

A receipt is a comment the factory owes the issue, stored in the row with its full text: the first line is
`<!-- lightsout:intake:<marker> -->`. A re-read (`RereadIssue`) does, after reading the issue, the row and the
comments once:

0. the issue the forge returned is not the one asked for (another repository or number): `intake_reread_wrong_issue`,
   nothing is written;
1. no row and the issue is open: bind (above); an issue authored by the factory with no row is ignored (only a parent
   creates its row); a pull request is refused with `intake_refused_pull_request` and no row, write or refinement;
2. plan the row the forge requires: transfer, close or reopen, input change, feasibility on a policy change;
3. post each receipt not done, in order. It is done when a comment authored by the factory starts with its marker line
   and equals its text exactly, unedited. A marker match that differs or is edited logs `intake_receipt_mismatch` and the
   receipt is posted again. A failed post is not a failure of the pass: it asks for another pass, which lists again
   and finds the comment if the forge took it after all;
4. reconcile labels and the type, writing only the differences;
5. request refinement when the state is `refining` and the refine key (above) differs from `RefineRequested`;
6. return a function for the loop's transaction that requires the row's version to be the one read (`ErrConflict`
   otherwise), writes the row with a compare-and-swap and appends one audit record per transition.

Forge writes are idempotent and happen before the commit. If the commit loses a race, the next pass lists and finds
them done. A webhook caused by the factory's own writes finds nothing to change: a second pass writes nothing.
(A persistently failing comment post asks for another pass each time; a retry backoff for that case is not in WI-19.)

## Transfers

`Ident = {repo, number, transferred_from}`. A change of identity is a transfer: the binding is cleared and made
again under the arrival rules in the current repository, `BindingGen` increments, the state becomes `refining` (or
`awaiting-ideator`), the proposal, refusal and classification are dropped, undone receipts for the old identity are
dropped, and children that were never created become `link-conflict`. A decision that named the old identity is stale
(the fresh identity differs) and cannot be consumed afterwards: A to B to A gives exactly one fresh binding after
repeated re-reads, and `Seq` stays monotonic. Out of scope: moving the children of a transferred parent, and
transfers of children (the sub-issue links are removed by the forge; WI-19d).

## Splits (INT-11)

`decide-split` records `Split{Revision, Choice, Kept, Children}`; each kept child has the key
`lightsout-split-<revision>-<index>`. Each child is handled in order, every step in a short transaction of its own:

1. `ready`: a transaction compares-and-swaps to `sent` with `SentAt = now`, before anything is sent;
2. `CreateIssue({repo, escaped title, body "Split from #<parent>" and the escaped summary, type feature, no parent},
   key)`. On an error the child stays `sent`;
3. a `sent` child that was never answered is **not** created again. `Locator.FindIssueByKey(repo, key)` is asked: a
   found issue (in the same repository) becomes `identified`; not found, and `now - SentAt >= CreateSettle` (default
   15 minutes), makes it `ready` again; otherwise the pass returns a retry after the remaining time;
4. `identified{number, node}`: the same transaction creates the child's own row (state `refining`, ideator = the
   parent's with basis `split-parent`, `BindingGen` 0, the `Parent` link, an audited transition) and asks a re-read of the
   child. A row for that node that already exists is left alone and recorded as a `link-conflict` receipt;
5. `identified` -> the child is re-read by number: no parent -> `AddSubIssue`, then `linked`; this parent ->
   `linked`; another parent, a different node, missing or moved -> `link-conflict`, never moved, with a receipt on the
   parent.

When every kept child is `linked` or `link-conflict` the parent goes `splitting -> split`. The child's own webhook,
if it arrives first, finds no row and a factory author, and does nothing. `FindIssueByKey` follows the
`forge.IssueLocator` contract: it finds only issues of the factory's own account that are in the repository now, so a child
transferred before it was identified is not found and may be created a second time. The GitHub implementation is a lookup by
the marker the adapter wrote (`docs/design/github.md`); the fake keeps keys per repository and does not follow transfers.

## Subject keys and compatibility

An `issues` hint with a canonical positive `number` is keyed `issue/n<number>` (the repository is in the key). A number
is immutable and never reused within a repository; a transfer gives a new number, so a new key. An `issues` hint with
only an ID keeps the ID key (`issue/<id>`); any key that is not `n<number>` settles as a no-op (debug log
`issue_reread_legacy_key`), never an error, so subjects from before intake was enabled (a database-ID key, a
settled placeholder) drain safely and nothing else is touched. `sub_issues` hints are their own subject type
`sub-issue`, still a placeholder (WI-19d). Issues opened before intake was enabled enter on their next event.

## Lock order and transactions

Every intake transaction that writes a row takes the issue's subject before the row: `loop.WantReread` (bumps
`wanted`, and enqueues a re-read only if none is outstanding, subject first), then `tx.Get`, then `tx.Put` with a
compare-and-swap, then `tx.Append`. A re-read's commit asks for another re-read only when work is left (the loop's own
settle already holds the subject). A transaction that creates another row (a child) asks for that row's re-read first.
From WI-20 the order extends to the feature and switch rows: issue row, then feature row, then switch row, authz in
between, the audit records last (`specplan.md`).

## Audit

Every state change appends `ActionStateTransition` by `{factory, "lightsout-intake"}` with the build version, on the
issue subject, target = the new state, outcome `ok`, and the attributes `from`, `basis`, `revision`, `ideator`
(`<forge>:<id>`) and `binding_gen`. Grants and denials of commands are the authz package's records.

## Moved to WI-20 and WI-18

- WI-20 landed (`specplan.md`): `holdout.IntentSource` (`Service.Current`); `approve-scenarios` and `reject-scenarios`,
  the rejection comment stored in the same transaction as the state change; the scenarios, the plan, replans and the
  hand-off. The commands of this file (`confirm-classification`, `decide-split`) are unchanged, and so is the scenario
  commands' use of the same router and authorizer: a scenario command is checked against the row's scenario proposal, and
  a verb of another operation is denied as the wrong operation.
- Moved to WI-18: the production call sites of `activation.PublishPlan` and `switches.CheckOutput` (WI-12q must land
  before the first `PublishPlan` call); the INT-1 clause that GitHub Checks link gate results. These criteria are still
  open, and INT-1's Checks clause stays open until a production-path test follows the link from the issue to a gate
  result.

## WI-22: fixes

A classified fix goes to `fix-recording`, not straight to planning (`fixes.md`). The new members of the issue row are
`fix` (the round, the request key, the answered key and the recorded fix) and `fix_return` (why the last round came back
to refining); the feature row gains `fix_revision`. **The payload version stays 1 and the change is forward-only**: every
new member is `omitzero`, so the rows of a feature and a task encode byte for byte as they did
(`TestRowEncoding_FeatureAndTaskUnchanged` decodes them strictly under the earlier shapes). A fix row holds the new
members, and a worker of the earlier version fails closed on it (`ErrBadRow`): run the new version on every worker before
the first fix is classified. Proposal-time eligibility: a refiner's draft of type fix is refused with `fix-needs-switch`
or `no-fix-class` when the owner's contracts can never authorize it (INT-10, INT-17), with the advice to propose it as a
Feature, on submit and when the policy moves.

## Follow-ups

- **WI-19a**: wire intake into `factory serve`. Needs WI-12j (the GitHub `IssueWriter` and `FindIssueByKey` lookup
  recovery) and a refiner (WI-32).
- **WI-19b**: binding and delegation for bot-opened issues (a new authz operation).
- **WI-19c**: `MinIdeatorPermission` in install config. Revisit the `write` default for product managers.
- **WI-19d**: `sub_issues` re-reads and human unlinking.
- **WI-19e**: re-evaluate refused issues when policy activation changes, without an issue event.
- **The switch of each split child (INT-11, FLG-1)** is minted by its own plan (`specplan.md`): every kept child is a
  feature of its own and gets a distinct switch ID, reserved as a `switch` row bound to the child's node
  (`TestPlan_SplitChildrenGetDistinctSwitches`).
- **WI-12j** (landed) supplies `forge.Issue.ContentVersion` (from the issue's edit history, text and title rename events):
  intake digests it so an edit that is reverted before the factory looks still withdraws a proposal.
- **The capped hand-off receipt (PIP-15, INT-9, WI-21ka).** The hand-off waits while the holdout suite is not eligible and posts
  a waiting receipt when the list of blocking scenarios changes. A suite that is **stuck** at its revision limit
  (`SuiteStatus.Stuck()`) is told apart: the feature row keeps `last_capped` (the limit the last receipt reported, 0 for none, so
  old rows decode unchanged), and the receipt is posted again when that number changes as well as when the list does. Below the
  ceiling the receipt adds the `/lightsout raise-suite-cap <revision>` command with the revision of the limit the suite holds
  (`suitecap.Revision`); at the ceiling it says the feature has to be filed again as a new issue. The text is fixed and holds
  counts only. Intake escalates by receipt alone: a feature that is not handed off has no acceptance row to page from
  (`TestHandoff_CappedSuiteReceiptCarriesRaiseCommand`).
