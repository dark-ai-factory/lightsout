# Change-shape gates (WI-14)

Status: implemented 2026-11-23. Covers WI-14: CON-7, CON-6, INT-18 and INT-19, with the PIP-9 isolation check.

`internal/shape` decides, for one pull request in a live merge group, the gates that depend on what the change
touches: protected paths, path access, owner areas, generated-only changes, non-switchable isolation and the soft
review budget. It has two layers, like `internal/gate`:

- `Collect` does all the I/O and returns an opaque `*Snapshot`.
- `Evaluate` is pure. It turns a snapshot and the plan's item into a `Decision` with one `Result` per gate.

Nothing here authorizes anything. A `needs-authorization` decision lists the approvals (`RequiredApprovals`) that WI-18
must authorize at execution time, in the merge transaction (issue #30). `needs-authorization` is never a pass.

Paths and reasons in a snapshot or a decision are raw repository text. Consumers must escape them before they write
them to a comment, a check run or a log.

## Trust

The policy is read at the **active policy revision**, never from the change (SEC-10). `activation.Activator.Active`
returns it: the contract set at the `repo` row's current revision, which must be exactly the set the activation
recorded, compiled under the install baseline, plus the CODEOWNERS at the same revision. A CODEOWNERS load or digest
failure goes into `Active.OwnersErr`, with the policy still returned, so the gate `factory/codeowners` can report it.
A contract-set problem is a `*BlockedError`. With no activation there is no row and `Active` returns
`ErrNoActivePolicy`: the caller blocks every product change, since no contract covers any path (CON-1).

`Active` maps one to one onto `shape.Trusted` (`Policy`, `Owners`, `OwnersErr`). `shape` does not import
`activation`, and WI-18 does the glue.

`Collect` refuses trusted input that does not belong together: `Owners` and `OwnersErr` both set or both nil, CODEOWNERS
at another revision or repository than the policy, or a policy that does not protect every `codeowners.Locations()`
path (an unprotected location would let a product change add an ownership file that outranks the governing one).

Attributes and independent generated evidence are read at the **group's base commit** (`Group.BaseSHA`, the merged
default-branch commit the group is built on) only, never at the member baseline and never at the candidate. The member
baseline of the second member of a group is the first member's candidate, which holds changes nobody has merged or
reviewed: if it counted, PR 1 adding `*.go linguist-generated` would let PR 2 behind it count one line for thousands of
hand-written ones (SEC-1). Line counts still diff member baseline against candidate, because that is what this member
changes. A file absent at `Group.BaseSHA` has no baseline evidence. What the change itself adds, including its own
`.gitattributes`, never decides anything about itself.

**Merge method.** A candidate must be a two-parent merge of the baseline and the member head. A queue that squashes or
rebases builds single-parent candidates, and every pull request then fails with `ErrNotMember`. That fails closed, but it
is a configuration error: WI-18's install check should verify that the queue uses the merge method.

**Generation 0.** With no activation `Activator.Active` returns `ErrNoActivePolicy`, and WI-18 blocks every product
change on it (nothing is covered, CON-1). This package is never called without a policy.

## Collect

`Collect(ctx, forge, Input, Trusted)` needs the live merge group the caller just read.

1. **Membership and chain.** Exactly one member must have the pull request, or the error wraps `ErrInvalidInput`. The
   baseline is the previous member's `CandidateSHA`, or the group's `BaseSHA` for the first member. One
   `Commits(Group.BaseSHA, candidate)` call must contain the whole chain up to this member: candidate 1 with parents
   `[Group.BaseSHA, head 1]` and candidate i with parents `[candidate i-1, head i]`, in that order. Any break wraps
   `ErrNotMember`. So a wrong but valid ancestor, another member's candidate, a rebuilt candidate, or an earlier
   candidate that is not built on the merged base is never judged (SEC-10).
2. **Delta.** `Compare(baseline, candidate)`. A forge error is returned wrapped and is retryable (`forge.ErrIncomplete`
   included). There is never a partial snapshot. A **permanent** size error (`forge.ErrTooLarge`) from `Commits`, `Compare`
   or a tree is a policy outcome, not a retry: the snapshot records it as `too-complex` and every gate that needs the diff
   blocks. A tracked name that cannot be a path (`gittree.ErrInvalidEntry`, such as a name with a backslash or a control
   character) is the same kind of outcome, with reason `invalid-path`. Both are in the snapshot, not errors. A permanent truncation that the adapter reports as `ErrIncomplete` (for example more than 250 commits) is
   tracked by #32 (WI-12e); until then it stays retryable.
3. **Paths.** Every `Path` and every non-empty `PreviousPath`, resolved with one `Policy.Resolve`. An invalid path, a
   change that is too complex (`contract.ErrTooComplex`) or an empty diff is a policy outcome, recorded in the snapshot
   and blocked by `Evaluate`. It is not a `Collect` error.
4. **Protected tree probe (CON-6).** `Compare` lists files, never directories. For each literal protected location (every
   `codeowners.Locations()` entry, every literal directory prefix of the baseline's protected patterns, and their
   ancestors: `.github/workflows`, `.github/actions`, `.github`, `docs/CODEOWNERS`, `docs`, ...) the entry kind and mode
   is read with `Lstat` at the baseline and at the candidate.
   - A **leaf** location (a CODEOWNERS location or a literal protected file path) that differs in any way is a protected
     change, such as an empty directory appearing at `.github/CODEOWNERS`.
   - An **ancestor** directory that only holds protected paths is a protected change only when something that is not a
     directory is involved: a symlink, a file, a submodule. Going from absent to a directory or back is harmless, and
     whatever protected file is under it is caught by the patterns or by its own leaf probe. So adding `docs/guide.md`
     in a repository without `docs/` passes.
   - A location that is a symlink or a submodule, or lies below one, at **either** revision blocks with reason
     `protected-location-indirect`, even when nothing changed: with `.github/workflows` symlinked to `ci/wf`, editing
     `ci/wf/ci.yml` is editing a workflow. WI-18's install check should refuse such a repository up front, since every
     change in it fails until it is repaired.
   - Besides the literal locations, every symlink and gitlink entry at the baseline and at the candidate is checked with
     `Policy.ProtectedLinks`. It covers patterns that start with a wildcard (`**/Makefile`, `**/.claude/**`,
     `**/vendor/**`): a link at a path such a pattern matches, or one that a pattern can reach below, is indirect. A
     leading `**` run does not count as reaching below, because it would make every directory indirect. The exemption is
     sound only for a symlink whose target resolves inside the tree without passing through, landing on or containing
     another link. A changed symlink that fails that test is a protected change, and an unchanged one is pinned by the
     baseline. The probe reads the target of each symlink the change adds, retargets or changes the kind of (never an
     unchanged one, and each read is charged to the read budget, so an overrun is `too-complex`) and resolves it one
     component at a time from the link's parent, on folded keys. The link is a protected change when the target is
     empty, absolute, longer than 4096 bytes (PATH_MAX; it is not read at all when the link's size is over that), not
     valid UTF-8, or holds NUL, a backslash, a colon (a drive letter or an NTFS stream) or a control character; when a
     segment of the target or of the link's own directory folds to nothing (`.. `, an invisible name); when a `..`
     follows a normal segment of the target (only a leading run of `..` that pops the link's own parent directories is
     allowed, so an accepted, unchanged link stays pinned: a later link insertion on its path is itself a checked
     change); when a `..` climbs above the root; when any prefix of the walk equals a symlink or gitlink of either tree
     (checked before a later `..`, so `a/b/../foo` with `a/b` a link is caught); or when a link of either tree lies
     strictly below the final path. The prefixes of the walk include every directory above the link (its own directory
     and each prefix of it), so a target of `.`, a plain name or a leading `..` run that lands on a link is caught, for
     example `a/tools -> x` with a gitlink `A` on a case-insensitive checkout. As a result, a changed symlink under a
     directory that is, or folds onto, a link at either revision is a protected change. Any colon is rejected, even in a
     name that is valid on POSIX, because the tree may be checked out on Windows.
     A gitlink's content is in another repository, so gitlinks follow a separate changed-gitlink rule: any gitlink that
     differs between the baseline and candidate trees (added, removed, replaced by another kind, or re-pointed at
     another commit) is a protected change that blocks `protected-path`, wherever it sits. Every changed gitlink blocks
     because every compiled policy protects `**/.factory.yaml` and `**/.factory.yml` (`contract.compileProtected`), so a
     protected pattern can always match below a gitlink through its leading `**`, and a changed gitlink changes content
     the gate cannot see. That is CON-6 read literally. An unchanged gitlink is allowed, since its content is pinned. A link it
     reports is `protected-location-indirect`. Over budget, the gate is `too-complex`. WI-18's install check should use
     `ProtectedLinks` too, not only the literal locations.
5. **Folded ancestor guard.** `Policy.ProtectedAncestor(path)` is true when a changed path equals a protected location
   (the baseline's literal locations and every CODEOWNERS location with its ancestors, whatever the patterns say) in any
   of the forms the deny lists use (case folds, NFC/NFD, ignorable characters, trailing dots and spaces). So `.GitHub`
   added as a symlink is protected. `.githubx` is not. The patterns cannot catch this: it is no path under
   `.github/workflows/**`.
6. **Owner areas (INT-18).** The area of a changed path is the winning trusted-CODEOWNERS rule for its **leaf contract
   file**: `rule:<line>` when the rule has an owner that can approve (a user or team), else `unowned:<leaf contract>`. An
   email-only rule owns nothing. This is deliberate: two rules that name the same team are two areas, because the rule is
   the unit that decides who approves, and a change across two rules crosses an ownership boundary even when one team
   sits on both sides.
   The guard runs only after `Resolve` succeeded. A change that cannot be resolved is blocked anyway and must cost no
   per-path work, whatever its size.
7. **Path-exception groups (CON-7).** For a read-only, non-protected path, its own winning rule's line is the group. A path
   with no owner goes to an unowned list.
8. **Generated evidence and line counts (INT-19)**, for paths that are covered and not protected. See below.
9. **Budget.** The smallest `ReviewBudgetLines` over every resolved path, with its source.

## Gates

Gate IDs are exported constants. WI-18 must set `review.Config.SizeGateID` to `GateReviewBudget`, so a reviewer's split
request names the size gate (INT-20).

Dispositions rank error > blocked > needs-authorization > pass, and the decision takes the worst result. A nil
snapshot, or a plan whose `Change` or `PR` differs from the snapshot's, or whose `Revision` is empty, is an `error` with
reason `invalid-input`. `RequiredApprovals` is set only when the whole decision is `needs-authorization`.

| Gate | Requirement | Rule |
| --- | --- | --- |
| `factory/protected-path` | CON-6 | Any `Protected` path (either side of a rename), tree-probe change or `ProtectedAncestor` hit blocks (`protected-path`), and so does an indirect protected location or link (`protected-location-indirect`). A changed gitlink (added, removed, replaced or re-pointed) blocks (`protected-path`). A protected-link check over budget blocks (`too-complex`). A PR that touches only protected paths still fails: only a separately identified owner-led proposal goes to `internal/activation`, and WI-18 routes by PR identity, never by content. |
| `factory/path-access` | CON-7 | Unresolvable paths block (`invalid-path`, `too-complex`, `empty-change`). Then uncovered (`uncovered`), forbidden (`forbidden`) and unwritable (`not-writable`) block. All writable passes. Writable mixed with read-only blocks (`mixed-access`). A read-only path whose verdict came only through a folded form blocks (`ambiguous-path`, below). All read-only needs authorization, one target per CODEOWNERS rule group, unless a read-only path has no owner (`no-path-owner`) or CODEOWNERS is unavailable (`codeowners-unavailable`). Protected paths are the previous gate's, and left out here. |
| `factory/codeowners` | CON-7 | `Trusted.OwnersErr` blocks (`codeowners-invalid`). |
| `factory/shape-owner-area` | INT-18 | More than one area blocks (`multiple-owner-areas`), unless the plan's `CrossContracts` lists every touched leaf contract. |
| `factory/shape-generated-source` | INT-18 | At least one changed file and every one with independent generated evidence blocks (`generated-without-source`). |
| `factory/shape-non-switchable` | INT-18, PIP-9 | No declaration is `not-applicable`. Otherwise every pattern must compile and the list must not be empty (`invalid-declaration`), and every changed path, both sides of a rename, must match one (`not-isolated`). |
| `factory/review-budget` | INT-19 | Hand-written lines over the smallest budget block (`over-budget`) unless the plan's `BudgetJustification` is not blank. Unresolvable paths block (`budget-unknown`). |

Isolation of two logical changes inside one file is WI-17's evidence and WI-18's enforcement. This package checks only
paths.

### Ambiguous paths

The contract matches paths in folded forms (case, Unicode normalization, invisible characters, trailing dots), so
`API/billing/spec.yml` is read-only through `api/**`. CODEOWNERS does not fold, so it would route that path to the
catch-all rule and the wrong owner would approve the exception. `contract.PathPolicy.AccessFolded` says the access verdict
was decided only through a folded form (nothing at the deciding contract matched the path as written). A read-only path
with `AccessFolded` blocks `factory/path-access` with reason `ambiguous-path` and never reaches needs-authorization
(CON-7, SEC-10).

A read-only path is also ambiguous when it has a **sibling with a different name that folds to the same name**
(`contract.SegmentKey`) at any level of the path, in the member's baseline or its candidate: `api/Billing/spec.yml`
matches `api/**` as written, but collides with `api/billing/` on a case-insensitive checkout, and CODEOWNERS (no folding)
would ask the catch-all owner rather than the owner of `api/billing/`. Directories are listed once per commit and
directory, counted against the read cap below. A directory that cannot be listed within the budget counts as a
collision, since absence cannot be shown.

### Path-exception approvals

One `authz.Target` per CODEOWNERS rule group: operation `approve-path-exception`, scope the repository, subject the
change (audit subject kind `change`, the repository, the issue node ID), `Paths` exactly the group's sorted paths, and
`Revision` the hex SHA-256 over the domain `lightsout/path-exception/v1` and these length-prefixed fields (8-byte
big-endian length): forge, repository, change node ID, pull request number (decimal), PR head SHA, policy revision,
install revision, CODEOWNERS revision, rule key, then each sorted path. A push, a policy or install change, another
path set, another PR or another change needs a new approval.

## Generated evidence and the budget (INT-18, INT-19)

Generated status can only lower the budget count and only feed the generated-source rule. It never removes a path from
the protected, access or owner computations, which are made before and apart from it (and a test compares them with and
without markers).

**Independent evidence** (used by the generated-source rule): `linguist-generated` true at `Group.BaseSHA` for the file's
**new** path, or a generated header present in **both** the blob at `Group.BaseSHA` (same path) and the candidate's blob (a
removal needs only the base blob). A header only at the candidate is a hint and excludes nothing, and so is a header the
change removed while rewriting the file.
This is a deliberate reading of INT-19's "DO NOT EDIT headers" against SEC-1: a header is text the change itself
writes, so it can mark its own hand-written code as generated. Only what is already merged can vouch for a file. The contract's
`generated` flag is an override that only tunes INT-19, and is never independent evidence (contracts.md).

**`.gitattributes`** is read at `Group.BaseSHA` in every ancestor directory of the path (the old path for a removal or
rename). The supported subset is `pattern attr...` lines with `linguist-generated`, `linguist-generated=true` (true),
`-linguist-generated`, `linguist-generated=false` (false) and `!linguist-generated` (unspecified). The last matching
line in a file wins, and a deeper file overrides a shallower one. Skipped: comments, blank lines, `[attr]` macros,
quoted or negated patterns, character classes, escapes, non-ASCII patterns and directory-only (`foo/`) patterns. Skipping
is conservative: it only ever counts more lines and finds less evidence. A pattern without a `/` matches the base name
at any depth below the file's directory, and a leading or inner `/` anchors it there. A file over 64 KiB is never read and
one over 2048 lines is ignored, and either makes the count uncertain.

**Header**: within the first 10 lines and 4 KiB, a comment line (starting with `//`, `#`, `/*`, `*`, `--` or `<!--`)
that contains `Code generated` and `DO NOT EDIT`, both case-sensitive: the generator convention, such as Go's
`// Code generated ... DO NOT EDIT.` Prose such as "Hand-written; DO NOT EDIT without review." is not a header.

**Exclusion is decided by the file's new path and merged evidence only.** The old path of a rename or copy is used for
the line count (old content against new) and never for an exclusion or for independent evidence: otherwise renaming a
lockfile, a `testdata` file or a generated stub into code would keep its exclusion. A removal has only its old path.

**Excluded from the budget** (the first reason is kept per path): the contract's `generated` path, `linguist-generated`
at the base, a header in the base's blob, lockfiles by base name (`go.sum`, `package-lock.json`, `Cargo.lock`, ...),
test fixtures and binary blobs.
- A fixture is a **data** file (a fixed allowlist, `dataExts`: `.json .yaml .toml .txt .csv .xml .golden .snap .md
  .svg .html .bin .dat`, images, `.pdf`, archives, `.wasm`, and so on) under `fixtures`, `__fixtures__`, `__snapshots__`
  or `testdata`. Under `testdata`, which Go never builds, a `.go` file is a fixture too. Anything else there is counted:
  a script, a source file of another language, a file with no extension. The directory name alone hides nothing.
- A blob is binary when the blob at `Group.BaseSHA` for the same path has a NUL in its first 8 KiB, or when the
  candidate's blob starts with the signature of a binary format (PNG, JPEG, GIF, WebP, ICO, PDF, ZIP and its relatives,
  gzip, bzip2, xz, zstd, 7z, WASM, ELF, Mach-O, PE, WOFF, OTF, TTF, SQLite; `hasBinaryMagic`). A NUL in the change's own
  text proves nothing, so a script of any extension with a NUL in a comment is counted.
- Names and attributes decide before any blob of the file is read. A header only in the candidate excludes nothing by
  itself.
- A file that already carries a generated header at `Group.BaseSHA` can be rewritten as hand-written code that keeps
  the header, and then counts no lines. This is a deliberate consequence of "merged evidence vouches for a file", and
  is tracked with #35.

**Lines** are added plus deleted lines between the baseline blob (old path) and the candidate blob, by a bounded Myers
O(ND) diff after stripping the common prefix and suffix. A line keeps its terminator, so a missing final newline and CRLF
are distinct content. There is a work cap per file (4M steps) and per snapshot (40M). On the cap, or for a blob over 1
MiB, the count falls back to the lines of both sides (the size in bytes for a blob over 1 MiB), an upper bound, and the
result reports `Uncertain`. A mode-only change and a pure rename count no lines.

## Bounded work and the Uncertain fallback (SEC-1)

`Collect` reads untrusted repository content, so it is bounded and honors cancellation: the context is checked in every
per-file, per-location and per-directory loop, and a cancelled context returns `ctx.Err()` wrapped, never a snapshot.

- **Work budget**, 40M steps per snapshot, shared by the line diff (4M per file), attribute matching and the sibling
  scan. A match attempt costs about pattern runes times path runes, plus a charge per line parsed. A directory listing
  is in-memory work on a tree already fetched, so it is charged here (each name's `SegmentKey` once, cached per commit
  and directory, with lookups O(1)) and not to the read cap. When the budget is spent, attribute matching stops (the
  path is then not generated), no more diffs run, and a read-only path whose siblings cannot be checked counts as a
  collision.
- **Read budget**, 300 blob reads and 256 MiB per snapshot. The cap is low
  because the GitHub adapter costs one API call per blob, and an installation has about 5000 requests an hour shared by
  every repository. Over it, nothing more is read. Reads go where the answer is: files are classified by path, attribute
  and contract flag without a read, the files that count are read and diffed first, and only then is header evidence
  read for contract-excluded files, and only if every other file is independent evidence (the generated-source rule
  needs every file, so one hand-written file makes it moot). A change that regenerates hundreds of `gen/` files cannot
  starve the read of its one hand-written line. Reads are shared: when the member's baseline is the group's base
  (the first member) a blob is read once for both, and the base's blob is read only where it can decide something (a
  header on both sides, a NUL).
- **Size limits**: a blob over 1 MiB and a `.gitattributes` over 64 KiB are measured with `Lstat` and never opened. A
  blob over 1 MiB loses its NUL and header probe.

Every fallback only raises the count: a file that was not read counts its size in bytes (for both sides), a file the diff
gave up on counts the lines of both sides, an ignored attribute file excludes nothing. Each sets `Uncertain` on the review
budget result. A budget decision from an uncertain count is an upper bound, never an under-count.

## Residual risk

The tree-listing API cost lives in the GitHub adapter, not here: `Compare` lists both trees again, there is no tree
cache, and a truncated tree walks up to `MaxTreeRequests`. It is tracked by #36 (WI-12f)
(https://github.com/elliott-davis/lightsout/issues/36).

`.gitattributes` is not a protected path. A change that is reviewed and merged can plant `linguist-generated` evidence
that excludes later hand-written code from the budget. Protecting it is tracked by #35 (WI-14c)
(https://github.com/elliott-davis/lightsout/issues/35).

## v1 limits

- The generated-without-source rule is an approximation: it fires only when every changed file is independently
  generated. The trusted generator mapping that says which source a generated file belongs to is issue #33
  (https://github.com/elliott-davis/lightsout/issues/33).
- The line diff is an upper bound when capped.

## Out of scope

- Approval intake and authorization, and the merge transaction: WI-18 (issue #30).
- Publishing the results as checks: WI-18 (the PIP-1 output), through WI-12b's `CheckWriter`.
- The plan and its `PlanItem` content: WI-20. Non-switchable declarations: WI-17.
- The trusted generator mapping: issue #33.
