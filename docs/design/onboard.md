# Contract onboarder draft (WI-32, CON-10)

Status: built 2026-11-29. CON-10 is partial: this covers drafting only. `internal/onboard` reads a repository's CI
configuration, CODEOWNERS and `.gitattributes` at a full commit SHA and drafts its first contract. The proposal PR, the owner's
sponsorship and the activation wiring are follow-ups ([activation.md](activation.md) and later items). Nothing here writes to
the forge.

## The mapping rule and its basis

[gates.md](gates.md) "Pinning" decides what a gate can be: a mandatory gate names a reviewed workflow pinned at a full commit
SHA, and an execution matches only if its executed workflow commit equals that pin. "An in-repo workflow always executes at the
candidate commit, so it can never match a pin." So the onboarder maps exactly one kind of job: a **caller job that uses a
reusable workflow pinned at a full SHA**, `uses: <owner>/<name>/<path>@<40 hex>`. The check name the forge reports for such a
job is `<caller name> / <callee job name>`, which is why a gate's `checkId` is `caller / lint`.

Everything a drafted gate says comes from the install's gate registry and the forge's resolver, never from the repository:

- The **repository ID** of the callee comes from `RepoResolver.RepoID(owner/name)`, as the forge reports it now. A fork with the
  same SHA resolves to another ID, so its `workflowId` matches nothing.
- The **workflow ID** is `<repo ID>/<path>` ([gates.md](gates.md) "Canonical identity forms").
- A **candidate gate** is a registered `GateRef` with that workflow ID, the pinned SHA as its revision, and a `checkId` that
  starts with `<caller name> / `. Its producer, revision and check ID are the registry's.

The caller's rendered name is its static `name:` or, with none, its key.

Two more conditions come from where gates are evaluated:

- **The merge queue.** A gate is evaluated on the merge queue's candidate (`Event == "merge_group"`, gates.md). A job reports
  there only if its workflow runs for `merge_group`. The onboarder reads the workflow's top-level `on` (a string, a list or a
  map; a YAML 1.1 reader's boolean `true` key is accepted for it too) and maps jobs only when it names `merge_group` and, if
  `merge_group` has `types`, they are exactly `[checks_requested]`. A `merge_group` mapping with `branches` or `branches-ignore` is not mapped either: the
  workflow may not run for the default branch's queue, so the owner maps it by hand. Otherwise every job of the workflow is `unsuitable` with
  reason `not-triggered-on-merge-group`.
- **One name, one job.** A check name is not scoped to its workflow, so two jobs of the repository with the same rendered name
  would be one gate to the forge, and dedupe would silently merge them. Both are `unsuitable` with reason `duplicate-check-name`.
  The rule compares rendered job names only. A collision with a caller's `<caller> / <job>` check name is a follow-up.

## Statuses

| Status | Meaning |
| --- | --- |
| `mapped` | a pinned reusable workflow whose checks are registered: drafted, with every candidate gate |
| `in-repo-unpinned` | a job with steps that a registered gate names (this workflow's repo ID and path, `checkId` equal to the name). It is reported, never drafted, and the reason cites gates.md "Pinning" |
| `unregistered` | no registered gate matches: an unknown repository, a workflow or job nobody registered, or a registry that has the workflow only at other revisions (the reason counts them and does not name them) |
| `ambiguous` | two candidate gates have the same `checkId` |
| `unsuitable` | the job's shape cannot be a gate: a name that is not a static string (`name-not-static`), `strategy.matrix` (`matrix-needs-owner-mapping`), a job-level `if` (`job-if`), `continue-on-error` at the job or in a step, a caller's `with:` or `secrets:` (`caller-inputs`: the inputs come from the candidate and are not pinned, gates.md "Known limitation"; the owner maps such a job by hand), a local `uses` (`./`), a `uses` whose ref is not a full commit SHA (40 or 64 lowercase hex, as `fullSHA` in `internal/onboard/onboard.go` checks) or that is not `owner/name/path@sha` (`uses-not-a-reusable-workflow`), an owner or repository that is not a valid GitHub name or a path that is not a plain file under `.github/workflows/` (`uses-name-invalid`, checked before the resolver is called), a workflow that does not run for `merge_group` (`not-triggered-on-merge-group`), a rendered name another job has (`duplicate-check-name`), or a job past the repository lookup bound (`too-many-repositories`) |
| `unparseable` | the workflow did not parse under the limits below |

A matrix job is unsuitable because each leg has its own rendered name; mapping legs is an owner decision (follow-up).

## Reading the repository

- The tree must implement `fs.ReadLinkFS`, or `Prepare` fails wrapping `forge.ErrUnsupported`. `SHA` must be a full SHA, checked
  first.
- `.github/workflows/*.yml` and `*.yaml` are read in sorted order. A symlink as `.github`, `.github/workflows` or a workflow
  file is `forge.ErrSymlink`. More than 64 files, or a file over 512 KiB, is `forge.ErrTooLarge`.
- Each file goes through `yamlsafe` (512 KiB, depth 32, 50,000 nodes). A file that does not pass, such as one with an anchor or
  a float, is an `unparseable` mapping: the rest of the repository is still read.
- `RepoResolver.RepoID` is called at most 64 times per `Prepare` (one per distinct `owner/name`, answers cached, a repository the
  forge does not know included). A job whose repository would be the 65th distinct one is `unsuitable` with reason
  `too-many-repositories`, and the resolver is not called for it.
- Every value read is untrusted (SEC-1). Job names and uses strings reach the result only through `yamlsafe.Escape` and are
  never rendered into the draft.

## Blockers

A blocker means there is no draft (the mappings are still returned):

| Code | Cause |
| --- | --- |
| `codeowners-invalid` | `codeowners.Load` returned a `*codeowners.ParseError`. Any other error is returned as an error |
| `no-owners` | CODEOWNERS gives `.factory.yaml` no owner, so nobody could sponsor the draft |
| `contract-exists` | the repository already has a root `.factory.yaml` |
| `no-gates` | no job mapped |

`Result.Owners` are the owners of `.factory.yaml`: the people who could sponsor the draft (sponsor display is a follow-up).

## `.gitattributes`

Only the root `.gitattributes` is read; nested files are a follow-up. At most 64 KiB is read (a line cut by the limit is dropped). A line whose attributes include `linguist-generated` or
`linguist-generated=true` names a generated path. The pattern is translated to a contract glob first: a pattern without a slash
matches at any depth in gitattributes, so it becomes `**/<pattern>` (`*.go` is `**/*.go`), and a leading slash anchors at the root,
so it is stripped. A translated pattern that passes `pathglob.Compile` goes to `Result.Generated` and into `paths.generated`; the
rest go to `Result.Skipped`, escaped, for the owner to look at.

If any line unsets or negates the attribute (`-linguist-generated`, `!linguist-generated`, `linguist-generated=false`), the
file cannot be translated pattern by pattern: a later line can take a path out of an earlier glob (`** linguist-generated`, then
`cmd/** -linguist-generated`), and a contract path list has no negation. The onboarder then drafts no generated paths and reports
every pattern that sets or unsets the attribute in `Result.Skipped` with an escaped reason, for the owner to map by hand.
Omitting generated paths is the conservative direction.

## The draft

When there is no blocker, `Result.Contract` is deterministic YAML in which every scalar is a JSON-quoted string:

```yaml
# Draft contract proposed by the Lightsout contract onboarder (CON-10).
# It is a draft: it needs a current owner to sponsor it and to activate it through the protected review path.
# ...
apiVersion: "factory/v1alpha1"
kind: "Contract"
paths:
  writable: []
  generated: [...]
gates:
  verify:
    - name: "caller-lint"
      producerId: "github-app:15368"
      workflowId: "4242/.github/workflows/gate.yml"
      workflowRevision: "<registered revision>"
      checkId: "caller / lint"
      mandatory: true
```

Gates are sorted by check ID. `name` is display only: the check ID lowercased, with every other character run turned into a
dash, made unique with a numeric suffix. `paths.writable` is empty: what agents may change is the owner's decision. The draft
is only a proposal: it needs sponsorship and activation through the protected path (CON-10).

## Self-check

Before it returns a draft, `Prepare` re-parses it with `contract.NewParser().Parse`, loads it as a root `.factory.yaml` with
`contract.Load` and compiles it with `contract.Compile(set, req.Baseline, req.Defaults)`. A failure is an error, never a draft:
an owner is never asked to sponsor a contract the factory would refuse.

## Tests

`TestPrepare_MapsPinnedReusableGate` feeds the drafted gate and a `forge.JobExecution` built per forge.md (job key
`caller / lint`, the callee's repo and path, the pinned workflow commit, complete provenance) to the real `internal/gate`
evaluation and asserts a pass, and that the same job at another workflow commit does not pass. The in-repo test uses the shape of
this repository's `ci.yml` and a registry like `testbeds/dogfood`: every job is `in-repo-unpinned` and the blocker is
`no-gates`, which is what the dogfood run will see until the factory's own workflows call a pinned reusable workflow.

## Not in WI-32

- The production `RepoResolver` (a forge adapter over the repository lookup).
- The proposal PR through activation, and the display of the sponsors.
- The conventions agent: reading the repository's conventions beyond CI, CODEOWNERS and `.gitattributes`.
- Matrix leg mapping.
- The AGT-8 inner-loop recipe, which the onboarder is also to record.
