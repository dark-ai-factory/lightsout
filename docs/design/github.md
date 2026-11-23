# GitHub adapter (WI-12)

Requirement IDs: INTG-1 (forge adapter), with the SEC-10, SEC-11 and NFR-8 constraints. This is the design of
`internal/forge/github`. The package already holds the webhook hint parser (`hint.go`, NFR-5).

WI-12 lands in three parts, so each can be reviewed and tested on its own:

| Part | Scope | Needs |
| --- | --- | --- |
| **12a** (this change) | Contract fixes in `internal/forge`, GitHub App auth, the client with error mapping and bounded pagination, and every read interface. | Nothing external. `httptest` and hand-written fixtures. |
| **12b** | Writes: `IssueWriter`, `CheckWriter`, `MergeQueue`, `BranchPusher`, and the `cmd/factory serve` wiring. | 12a. |
| **12c** | `forgetest.Harness` over recorded fixtures, and a recorder under `tools/`. | A live App and network. |

## Dependencies (NFR-8)

One module is added, with one transitive module:

| Module | Version | Why |
| --- | --- | --- |
| `github.com/google/go-github/v93` | v93.0.0 | The only GitHub client library the repo allows (AGENTS.md). v93 is the newest major on the module proxy (v92 and v93 exist, v94 does not). It needs Go 1.26 or newer, and the repo is on 1.27. |
| `github.com/google/go-querystring` | v1.2.0 | A hard requirement of go-github. Nothing else. |

`go list -m all` goes from 29 to 31 modules. `go-cmp` was already present. go-github is a new major every few months,
and each one breaks its Go API. So the adapter keeps its use of it narrow: go-github builds requests (base URL,
path traversal check, headers), sends them, classifies errors (`RateLimitError`, `AbuseRateLimitError`,
`ErrorResponse`, `RedirectionError`, `AcceptedError`) and parses `Link` headers for the next page. The response
bodies are decoded into small DTOs in this package, covering only the fields the adapter reads. A go-github major
bump then touches `client.go` and `appauth.go` only, and a field GitHub adds or renames never changes what we read.
`depguard` keeps go-github inside `internal/forge/github`.

Rejected:

- `github.com/bradleyfalzon/ghinstallation`: it wraps go-github, so it couples the repo to one go-github major, and
  it pulls a JWT library.
- `github.com/golang-jwt/jwt`: RS256 is 30 lines over `crypto/rsa`, and we must control `iat`, `exp` and the
  signer anyway.
- `golang.org/x/sync/singleflight`: its shared call runs under the first caller's context, so one canceled caller
  fails every waiter. The token source has its own small in-flight refresh (see below).

go-github's own client-side rate-limit short-circuit is disabled (`WithDisableRateLimitCheck`). It remembers a
reset time against `time.Now()` and then refuses calls locally, which cannot be tested with an injected clock and
would turn one 403 into a stream of synthetic errors. The caller (the event loop) owns backoff, and the adapter
only reports the wait.

## Contract changes in `internal/forge` (and the fake and `forgetest`)

Each is a place where the fake made an easier promise than GitHub can keep. The Codex findings were checked
against the code first, and all were right.

| Change | Reason |
| --- | --- |
| `CompareFileLimit = 300`. `Compare` documents that an answer of 300 or more files is ambiguous, so an adapter recovers the complete list from the merge base's and the head's trees or returns `ErrIncomplete`. The suite checks 299, 300 and 301 files: exact below the limit, and at or above it either exactly the right number of files or `ErrIncomplete`, never a different length. | GitHub's compare lists at most 300 files, so exactly 300 cannot be told from a cut-short list. (The backlog's "3000 files" is the limit of the single-commit route: for compare it is 300.) The fake always recovers the full list, and a fake-only test pins that. |
| `Comment.ViaApp` and `Review.ViaApp` (the stable ID of the App that made it, from `performed_via_github_app`; the fake has `SetCommentViaApp` and `SetReviewViaApp`). | Text a bot wrote on a person's behalf is not that person's word. Decisions that depend on an author's intent must refuse a comment or review with `ViaApp` set. That check belongs to the loop (#27, WI-10h), and the adapter only reports the fact. Reviews rarely carry the field, so an absent value means "not reported", which is weaker than "none" (a 12c item). |
| `ChangedFile` modes come from trees. The adapter diffs the merge base's tree against the head's and uses compare only for the merge base and rename hints. Documented on `DiffReader`. | GitHub's compare lists no modes, so a symlink or an executable bit would be invisible in the file list. Policy gates (CON-6, CON-7) need `OldMode` and `NewMode`. |
| `JobExecution` documents when `Provenance` is Complete: only with job-specific evidence for the callee workflow (repo, path, commit), joined to the job by check-run ID. Otherwise Incomplete, with the callee fields empty. | GitHub's jobs API does not say which reusable-workflow file ran a job. WI-13 note "Callee identity". |
| The suite's foreign-app synthetic Actions job moves behind an optional `forgetest.ForeignJobs` interface that only the fake implements. The same-name foreign check run stays a required case. | GitHub cannot be made to invent a foreign app's Actions job. A `TODO(WI-12c)` marks the real same-name foreign check and the single-leg rerun to record. |
| `CheckRunInput.Output` and `CheckRun.Output` (`CheckOutput{Title, Summary, Text}`), with `MaxCheckOutputChars = 65535`. `CreateCheckRun` returns `ErrTooLarge` for an over-limit field and never truncates. **Truncation, with the "N more" line, is the caller's job** (`switches.Render` already knows what a line is). The fake enforces and the suite tests it. | 12b publishes `switches.Render` output. A silent truncation by the writer could cut an `@` escape or a line in half, and only the renderer knows where a clean cut is. The limit counts characters (runes). |
| `CreateIssue` documents that the adapter alone cannot make it exactly once. The control plane must serialize durable intent per (original repo, key) and block an unresolved create (timeout, 5xx, cancel) until a read-back finds the issue or proves it absent. After a transfer the adapter may return the transferred issue or create a new one. The suite checks sequential retries only. | GitHub has no create-if-absent, so "search, then create" races and search indexes lag. The fake stays strict. |
| `RepoPermission` for a revoked or deleted actor is `PermNone` **or** `ErrNotFound`. The suite accepts both. | GitHub answers 404 for a deleted and an unknown account alike, so an adapter cannot return `PermNone` for the first and `ErrNotFound` for the second. Consumers treat both as no access. |
| `gittree.NewLazy`, with `Entry.Size` and a `Loader`. A lazy entry needs a positive size; only the empty blob (`gittree.EmptyBlobSHA`) may have size 0, and a listing without a size is refused. | `Tree` must not fetch every blob of a large repo. The tree lists names, modes, SHAs and sizes, checks the limits up front from the declared sizes, and loads a blob when it is opened. A missing or zero size would skip every check of the loaded bytes, so it is not accepted. Lazy content is fetched on every open and never cached, so a long-lived tree holds no content and each read is verified again (a cache keyed by verified blob SHA is a later optimization). |

Not changed, but to know:

- `Issue.IsPullRequest` is set when GitHub's issue view is a pull request (the REST `pull_request` key). We flag it instead of refusing: labels, types and comments work on pull requests through the issue API, and the suite requires reading a pull request as an issue. Intake (ideas) must refuse a flagged issue. `GetIssueByNodeID` returns issues only, and a pull request's node is `ErrNotFound`.
- `Issue.TransferredFrom` has no REST source. The adapter reads it from GraphQL `TransferredEvent`. A transfer from
  a repo the token cannot see reads `"0"` (set, so the issue still reads as transferred).
- `Commits` returns `ErrIncomplete` when the commits collected do not equal `total_commits`. GitHub's comparison lists at most 250 commits, and the page bound (`MaxPages` x 100) limits what the adapter would read anyway.
- `JobExecution.RunAttempt` is the job's own attempt (an older attempt keeps its number).
  The WI-13 conformance note, "an incomplete record's RunAttempt equals its run's attempt", is ambiguous for a job
  of an older attempt. The gate's older-records skip should be re-read against this when 12c records a rerun.

## Authentication

Files: `appauth.go`.

- **App JWT.** RS256 over `crypto/rsa`. `iat` is 60 seconds in the past (clock skew), `exp` is 9 minutes ahead (limit
  10), `iss` is the App ID or client ID. The clock is injected. Tests verify the claims and the signature with the
  public key, and that another key does not verify.
- **Key.** `ParsePrivateKey` takes PEM (PKCS#1 or PKCS#8), and `NewTokenSources` takes any `crypto.Signer`. Both
  require RSA of at least 2048 bits. Errors never echo key bytes.
- **Installation tokens.** `TokenSpec` requires an installation, a non-empty repository ID set and a non-empty
  permission set, so no token is installation-wide. `TokenSources.Source(spec)` returns one `TokenSource` per
  canonical (installation, sorted repo IDs, sorted permissions): the same spec in any order is the same object, and a
  different set (read versus write, wider versus narrower) never shares a token. The spec's maps are copied.
  `ReadPermissions()` is the read set: metadata, contents, issues, pull_requests, checks, actions, members (org) and
  administration, all `read`. Administration read is what GitHub requires for rulesets and branch protection.
- **Answer checks.** The token answer must say `repository_selection: selected`, must not grant a permission or a
  level that was not asked for, and, must list exactly the requested repositories. Otherwise the
  token is refused.
- **Refresh.** A token is replaced when less than five minutes remain (configurable). Concurrent callers share one
  request: the first becomes the leader and the rest wait on its result or on their own context. If the leader's
  context ends, the followers retry as the new leader instead of failing.
- **Failed refresh.** If a refresh fails while the cached token has not yet expired, the cached token is returned (and the error, never the token, is logged); once it expires the error is returned.
- **Lifetime.** The refresh margin is at most half of a token's lifetime, so a short-lived token is not minted anew on every call. A token answer that is already expired is refused. A 401 from the API invalidates the cached token (if it is still that one) and the request is retried once with a fresh token. If that fresh token is refused too, 401s are returned as they are for 30 seconds (injected clock), so a route that always refuses costs two mints, not one per call. A rate limit on the token request is a `*forge.RateLimitError`.
- **Answer checks (more).** A permission in the answer must have been requested and have a valid level no higher than requested, and the answer must list the requested repositories exactly.
- **Secrets.** Tokens and JWTs are never logged or put in errors (a test greps the log and error text for them). The
  client sends the token only to the API origin, never follows a redirect, and so cannot leak it through a
  `Location` header.

12b adds a write `TokenSpec` (contents, issues, pull_requests and checks `write`, scoped to the repos it works on, and
**without** `workflows`, which coders must never get, SEC-3). The structure is ready: `TokenSources` is the factory
and the client takes any `TokenProvider`.

## Client, errors and pagination

`BaseURL` must be `https`, except for a loopback host (tests). REST answers are capped (32 MiB by default, `MaxBodyBytes`), an over-cap answer is an error, and an `HTTPClient` with no timeout gets 30 seconds.

Files: `client.go`, `graphql.go`.

- `Config.BaseURL` is the exact REST root: `https://api.github.com/` or `https://ghe.example.com/api/v3/` for GitHub
  Enterprise Server. The GraphQL URL is derived (`.../api/graphql` for GHES) and can be overridden.
- Every path is built from stable repository IDs (`/repositories/{id}/...`), so a repo rename never changes a read.
  Every value placed in a path goes through `url.PathEscape`, and an empty segment is refused. go-github rejects a
  `..` segment after decoding. Tests use hostile logins, team slugs, orgs, refs and branch names. Refs keep their
  slashes (each segment is escaped), which is how GitHub's ref routes work.
- **Errors.** 404 and a redirect (a transferred or moved object) are `ErrNotFound`. A primary or secondary rate
  limit, or any 429, is `*forge.RateLimitError`: the wait is `Retry-After`, else the time to `x-ratelimit-reset` on
  the injected clock, else a default of one minute, and never negative. 403 is `ErrForbidden`, 409 `ErrConflict`,
  400 and 422 `ErrInvalid`, a 202 ("still computing") `ErrIncomplete`, and anything else (5xx) is `*APIError`. A
  GraphQL `RATE_LIMITED` inside a 200 is a rate limit too.
- **Lists.** Every list is read page by page up to `MaxPages` (default 50 of 100). The links must advance one page at a
  time, and a wrapped list's `total_count` must equal what was collected. Anything else (a failed page, a skipped
  page, a cursor or `after` link, any `next` rel in any form, two `Link` headers, a list that changed while it was read, too many pages, a count that does not add up) is an error and a nil result, never a partial list.

## Read interfaces

Required permissions are in brackets. `(r)` is the REST route and `(g)` is GraphQL.

| Interface | How |
| --- | --- |
| `IdentityReader` | `GetActor`: (r) `GET /user/{id}`. The answer's ID must be the one asked for. `IsTeamMember`: the account is read by ID (a deleted or suspended one is no member), then the team's member list (every page, bounded) is searched for the ID. No login is ever used to ask about an account, so a recycled or swapped login cannot answer for another. The list holds active members only, so a pending invitation is not a member. A team larger than `MaxPages` x 100 is `ErrIncomplete`, not false. A suspended account (GHES `suspended_at`) is `ErrNotFound` from `GetActor`, `PermNone` from `RepoPermission` and no member. [members] |
| `PermissionReader` | `GetRepo`, `RepoPermission` (collaborator permission, using the `permissions` flags so maintain and triage stay apart; the answer's user ID must match), `GetTeam` (`closed` is visible, `secret` is secret), `TeamRepoPermission` (the team's repo route with the repository media type; 404 with a known repo is `PermNone`). Unknown values are `PermUnknown`, which fails closed. |
| `IssueReader` | (r) issues, comments, sub-issues. Edit state and `TransferredFrom` from (g). `GetIssueByNodeID` resolves the node in (g), reads the issue by repo ID and number, and requires the same node ID back. An issue transferred away is a redirect, so it is `ErrNotFound` at its old address. A parent in another repo reads as no parent (v1). `ListSubIssues` compares each child's repository (from GraphQL `repository.databaseId`) with the parent's: a child of another repository fails the whole list with `ErrUnsupported`, and a child whose repository is unknown with `ErrIncomplete`. Nothing is relabelled or silently dropped. |
| `PRReader` | (r) pull requests and reviews. Edit state from (g). `HeadRepo` is empty for a deleted fork. A review state this adapter does not know (PENDING) is `ReviewStateUnknown`. |
| `DiffReader` | See the contract table: the compare route gives the merge base, rename hints and the commit list (every page), and the changed set is the tree difference. A hint cannot invent a rename: the trees must show the removal and the addition. |
| `TreeReader` | `ResolveRef` (`refs/heads/x` is sent as `heads/x`). `Tree` needs a full SHA, reads commit then tree (recursive), and on `truncated: true` walks the subtrees one level at a time, with a bound on requests. A level that is itself truncated, a walk over the bound or more entries than the limit is `ErrIncomplete` or `ErrTooLarge`. It never returns a partial tree. Modes 100644, 100755, 120000 and 160000 are surfaced, and any other mode or object type is an error. The tree is `gittree.NewLazy`: names are validated (no `..`, empty segment, control character or backslash; no slash inside a walked name), and a blob is fetched when opened and checked against its git object ID and declared size. `ReadFile` goes through `Tree`, so a symlink in any component is `ErrSymlink`. |
| `RulesReader` | (r) the branch, `rules/branches/{branch}`, each ruleset (repository or organization), and classic branch protection, merged. See below. |
| `CheckReader` | (r) check runs (`filter=all`, so none is hidden) and Actions runs and jobs. See below. |

**Offset pages are not a snapshot.** A deletion between page reads moves later items up a page and one is skipped. A
list of more than one page is read again at its first and its last page, and both must be unchanged (and the last still
last), otherwise it is `ErrIncomplete`. This catches a change before the first page is re-read and most changes near the
end, but **not** a deletion on a middle page made after that page was read and before the last page was: a list of three
or more pages without a total can still come back complete with an item missing. Known limit, tracked as WI-12d
([#28](https://github.com/elliott-davis/lightsout/issues/28)); SEC-10's re-check at execution bounds the impact.

### Edit state (SEC-10)

REST has no edit timestamp for issue bodies, comments or review bodies, and `updated_at` also moves for other reasons
and does not exist on reviews. So edit state is read from GraphQL: `Comment.lastEditedAt` is null exactly when the
content was never edited. One batched `nodes(ids: [...])` query (100 per request) covers a whole list. `null` is
`EditOriginal` and a timestamp is `EditEdited`. A field that is absent, or a node that was not returned, is
`EditUnknown`, never original. The answer for a node is trusted only under the ID that was asked for.

**A REST object is joined to its node.** `GetIssue` requires the GraphQL node of the answer to be present, to have the type that REST implies (`Issue`, or `PullRequest` when the REST answer has a `pull_request` key), and to carry the same repository ID and number. Otherwise the answer is `ErrIncomplete`: a missing node must not read as "never transferred". `ListSubIssues` applies the same rule.

**Field errors fail the batch.** GraphQL returns a field it could not read as `null` plus an entry in `errors`, which would read as "never edited" and "never transferred". So any error other than `RATE_LIMITED` (a rate limit) or a `NOT_FOUND` for a whole node (path exactly `["nodes", i]`, `i` in range and `nodes[i]` null: a deleted or invisible object) makes the whole batch `ErrIncomplete`, and nothing is returned. (We chose failing over marking the nodes unknown: a caller that gets a partial answer will use it.) 12c should confirm the shape of the NOT_FOUND error.

### Rules

`BranchRules.Complete` is false whenever the adapter met a rule type it does not know, a ruleset enforcement value it
does not map, a rule with no ruleset, or a ruleset whose bypass list it was not shown. `RequiredChecks` carry the
pinned integration ID (`""` when unpinned, including classic `app_id: -1`). `MergeQueueRequired` comes from a
`merge_queue` rule.

- **Bypass.** GitHub returns `bypass_actors` only to a caller with write access to the ruleset. With the read token the
  key is absent, and the adapter treats that as the worst case: `Complete=false`, `BypassOther=true`,
  `EnforceAdmins=false`. A present list never holds individual users (its types are roles, teams, apps, deploy keys and
  organization admins), so any entry sets `BypassOther`, and any type except the known-safe `Integration` (an App) and `DeployKey` clears `EnforceAdmins` (so `OrganizationAdmin`, `RepositoryRole`, `EnterpriseOwner`, `Team` and a type not seen before all do). A ruleset answer must carry the `id` that was asked for, otherwise `ErrIncomplete`. Classic bypass allowances for users become `BypassActors`. **Open decision #25:** how the install
  check obtains the bypass actors it cannot read with this token (a separate, narrowly scoped admin read at install
  time, or a human attestation). It is filed, and the owner decides. Until then WI-18 sees an incomplete answer.
- **Reading rulesets.** Every ruleset is read as `GET /repositories/{id}/rulesets/{id}?includes_parents=true`, which
  works with repository-level permission and also serves organization rulesets that apply. `/orgs/{org}/rulesets` is
  never used. A ruleset that the branch rules named and that cannot be read (404 or anything else) is `ErrIncomplete`,
  never `ErrNotFound`: `ErrNotFound` from `BranchRules` means an unknown branch.
- **Classic protection.** A 404 means "not protected" only when GitHub's message is exactly "Branch not protected". Any
  other 404 is `ErrIncomplete`, and a 403 (no Administration read) is `ErrForbidden`: never an answer from rulesets alone.
- **Enforcement** is the weakest of the sources (disabled, then evaluate, then active), so it does not depend on the
  order they are read in: the branch counts as active only if every source is. The branch rules route returns only
  enforced rules, so a weaker value is a signal worth surfacing. `EnforceAdmins` is the AND of the sources, and is
  false when no source held admins to anything.
- A branch with no rules is an empty, Complete set, and WI-18 must fail on it (WI-08 note).

### Jobs (PIP-2, CON-4, SEC-11)

`ListJobExecutions` lists the Actions jobs of every run at the commit (`head_sha`), across all attempts
(`filter=all`).

- `ProducerAppID` comes from the job's own check run, joined by ID and confirmed by name and commit. A foreign app's
  check with the same name has a different ID, so it is never taken as the job's producer. Without a joined check the
  job is Incomplete with no producer.
- `WorkflowRepo` and `WorkflowPath` come from the run, and only when the run's path is under `.github/workflows/` (a path such as `owner/shared/.github/workflows/x.yml` names a file elsewhere, so the job is Incomplete with the workflow fields empty). `referenced_workflows` must be present: an absent or null value is not "none", and the job is Incomplete. `WorkflowCommit` is the run's head commit only for `push` and
  `merge_group`, which run the commit itself. A `pull_request` run executes the merge commit, which no field names,
  so that job is Incomplete.
- A run that calls reusable workflows (`referenced_workflows` set) keeps the callee fields empty and every one of its
  jobs Incomplete, because the jobs API does not bind a job to its callee file. Complete needs job-scoped evidence
  (the OIDC `job_workflow_ref` and `job_workflow_sha` claims, joined by check-run ID), which a job would have to publish
  itself. That is a follow-up for the registration rules (WI-13 notes).
- `startup_failure`, `action_required`, `stale` and any unknown conclusion map to `ConclusionFailure`, never
  `ConclusionNone`. A skipped job with a start time stays skipped.
- `RunAttempt` is the job's own attempt. The gate orders records by each record's own canonical attempt and skips an older incomplete one only when a newer attempt is vouched, so this is what it needs (`TestJobExecutionRunAttemptIsTheJobsOwn`). An older attempt keeps its smaller number.
- `SupersededBy` is set on every older attempt of the same (run, rendered name) to the latest attempt's job ID. A
  single-leg rerun supersedes only that leg.

## Known gaps and things 12c must verify against a live App

- Whether the read token can read an organization ruleset through `rulesets/{id}?includes_parents=true` (org-ruleset permission), and the exact shape of the NOT_FOUND GraphQL error for a missing node.
- Suspended accounts: `suspended_at` on `GET /user/{id}` and in team member lists (GHES).

- `GET commits/{ref}` with a ref that holds slashes (`heads/feature/x`), sent with literal slashes and escaped
  segments. Record one.
- The jobs list with `filter=all` after a "re-run failed jobs": whether attempt 2 lists the successful legs again.
- `merge_group` run `path` and `head_sha` values, and `referenced_workflows` for a reusable gate.
- Whether `Comment.lastEditedAt` is populated for review bodies on GHES releases in the support window.
- The GHES GraphQL path and `x-ratelimit-reset` behavior on the disconnected profile.
- A same-name foreign check run, and a real single-leg rerun (the `TODO(WI-12c)` in the suite).
- Check-run output limits: GitHub documents 65535 characters for summary and text. Whether it counts characters or
  bytes (and UTF-16 units) has to be confirmed with a multi-byte fixture. The contract counts runes.

## Plan for 12b

1. **Writes** on the same `Client`, behind the existing interfaces: `IssueWriter` (create with a hidden
   `<!-- lightsout:key=... -->` marker, lookup by listing the factory's own issues with `creator` and `since` rather
   than search, idempotent labels and sub-issues, native issue types with the label fallback),
   `CheckWriter` (create and update, the factory's App ID as producer, output truncation left to the caller),
   `MergeQueue` (GraphQL enqueue and dequeue with the expected head SHA, merge groups and observed merges from
   `merge_group` runs and the merged PRs), and `BranchPusher` (a git-data push scoped to one ref, with the
   compare-and-swap on the parent, and the `workflows`-less token).
2. A write `TokenSpec` per managed repo set, and a `serve` wiring in `cmd/factory` that builds `TokenSources` from
   the App key (a file or secret mount) and starts one `Client` per installation.
3. The control plane (loop) serializes durable create intent per (repo, key), as the `CreateIssue` contract says.
   That is a work item of the loop, not of the adapter.
4. The write side gets its own denial tests (a foreign check cannot be updated, a push to a protected ref is
   refused, a stale parent conflicts), run against both the fake and the fixtures.

## Plan for 12c

1. A recorder under `tools/` that runs against a live App and a scratch org and writes sanitized responses (IDs and
   timestamps pinned, tokens removed) into `internal/forge/github/testdata/recorded/`.
2. A `forgetest.Harness` over those fixtures: the adapter plus a replay server. The setup methods (`AddRepo`,
   `AddIssue`, `CommitTree`...) become "load this recorded scenario" and the optional interfaces (`Editor`,
   `Identities`, `Permissions`, `TreeSetup`, `QueueSetup`, `FaultInjector`) are implemented only where a recording
   can honor them. A subtest that needs an interface the harness lacks is skipped, as the suite already does.
3. Record the items in "Known gaps", the CODEOWNERS wildcard-descent, inline-comment and unknown-owner cases (WI-09
   note), a team with a pending member, and the same-name foreign check and single-leg rerun.
4. CI replays the fixtures offline, and the recorder is run by hand, so `make check` stays offline.

## Owners of work that touches this adapter

| Item | Owner |
| --- | --- |
| WI-16 harness public key registration, and reading the `lightsout-oracle-report` and `.sig` artifacts | 12b: needs an artifact-read interface in `internal/forge` (none exists yet) |
| The `switches.Render` size bound with an "N more" line | 12b: the publisher truncates before `CreateCheckRun`. `Render` has no bound today |
| Fixtures proving an escaped `@`, `::` and `#` produce no mention or annotation | 12b |
| Caller binding, registration rules, the `workflowId` format and twin ambiguity (WI-13 notes) | WI-13a (#26) |
| Bypass actors for the install check | #25 (open decision) |
| Refusing comments and reviews with `ViaApp` set | #27, WI-10h (loop side) |
