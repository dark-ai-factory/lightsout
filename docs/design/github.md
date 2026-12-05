# GitHub adapter (WI-12)

Requirement IDs: INTG-1 (forge adapter), with the SEC-10, SEC-11 and NFR-8 constraints. This is the design of
`internal/forge/github`. The package already holds the webhook hint parser (`hint.go`, NFR-5).

WI-12 lands in three parts, so each can be reviewed and tested on its own:

| Part | Scope | Needs |
| --- | --- | --- |
| **12a** (this change) | Contract fixes in `internal/forge`, GitHub App auth, the client with error mapping and bounded pagination, and every read interface. | Nothing external. `httptest` and hand-written fixtures. |
| **12b** | `CheckWriter`, comments and labels, the write token, Markdown-safe check output and the `cmd/factory serve` wiring. `IssueWriter` proper (WI-12j), `MergeQueue` (WI-12g), `BranchPusher` (WI-12h) and the oracle reads (WI-12i) moved out. | 12a. |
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

12b adds the write `TokenSpec` (`WritePermissions`, below) and stricter mint validation. See "Plan for 12b".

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
  key is absent, and the adapter sets `BypassUnknown=true` (and `BypassOther=true`, `EnforceAdmins=false`) and leaves
  `Complete` alone: an unknown list is not an incomplete answer, and the install check decides what it means. A present
  list is parsed into `Bypass` (`actor_type` and `actor_id`; `OrganizationAdmin`, `RepositoryRole`, `Team`, `Integration` and
  `DeployKey` have kinds of their own, any other type is `unknown`). It never holds individual users, so any entry sets
  `BypassOther`, and any type except the known-safe `Integration` (an App) and `DeployKey` clears `EnforceAdmins`. Classic
  protection adds `bypass_pull_request_allowances` users, teams and apps (user, team and integration entries) and, with
  `enforce_admins` off, an org-admin entry; users are also in `BypassActors`. A ruleset answer must carry the `id` that was asked for, otherwise `ErrIncomplete`.
  **Decision #25 (user's choice):** the install check reads the bypass list with a separate ruleset-auditor App.
- **Merge queue.** A `merge_queue` rule's `parameters.merge_method` (MERGE, SQUASH, REBASE) and `grouping_strategy`
  (ALLGREEN, HEADGREEN) become `MergeMethod` and `MergeGrouping`. An absent or unknown value, or two merge queue rules that
  disagree, make the answer not `Complete`.
- **`RulesAuditor`** (`auditor.go`). The ruleset-auditor App has `administration:write` (`AuditorPermissions`, with
  `metadata:read`, which GitHub always grants and the exact-grant mint check would otherwise refuse), which GitHub
  requires to show a ruleset's bypass list. Only the install-check component holds its key, and agents never get it. The
  adapter is a typed client whose only method is `BranchRules`, and it is not a `CheckWriter`, `IssueWriter`,
  `MergeQueue` or `BranchPusher`. It holds two clients: the factory's read client (`AuditorConfig.Reader`, required) does
  `/branches`, `/rules/branches` and `/branches/{b}/protection`, and the auditor's own client does only
  `GET /repositories/{id}/rulesets/{n}` (`Client.branchRules` takes the ruleset client as a parameter). Its transport
  refuses any method but GET and any path that does not match `^/(api/v3/)?repositories/[0-9]+/rulesets/[0-9]+$`, before
  anything is sent (`ErrAuditorReadOnly`). Every use is audited by the caller (`verify.AuditedRules`: a `privileged-read`
  record on the repo branch, appended before the read). With no auditor installed or configured the read token shows no
  list, and the factory treats the bypass list as unknown whatever the reader showed (`verify.Config.RulesAudited` false
  forces `BypassUnknown`), so every merge needs lights-on (CON-8). Human attestation was rejected.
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

### Merge queue reads (WI-18a, PIP-2)

`MergeGroups`, `ObservedMerges` and `QueueEntries` are the read half of the merge queue (`queue.go`, all GraphQL).
`Enqueue` and `Dequeue`, with their own token, are WI-12g's `QueueWriter` (see "Merge queue writes").

- **`MergeGroups`.** `GetRepo` gives the owner, name and default branch, then one query reads
  `repository.mergeQueue(branch).entries(first: 100)` with each entry's `position`, `state`, `pullRequest`
  (`number`, `headRefOid`), `baseCommit` and `headCommit` (with its first three parents). The cap is `maxQueueEntries` = 100.
  These are `ErrIncomplete`: a `databaseId` other than the repository's (rename safety); `totalCount` over the nodes read
  or over the cap; a null pull request; a number that is not positive or a `headRefOid` that is not a full lowercase
  40- or 64-digit SHA; a duplicate pull request number or position; a null `headCommit` in any state but `QUEUED`;
  and, for an entry with a `headCommit`, anything but exactly two parents with `parents[0]` equal to `baseCommit.oid`
  and `parents[1]` equal to `headRefOid` (so a squash or rebase queue fails here), a null `baseCommit` or a malformed SHA.
  A `QUEUED` entry with no `headCommit` is not in a group yet and is left out. A null `mergeQueue`, or no entries, is no
  groups. Entries are sorted by position. An entry continues the current group when its `baseCommit` equals the previous
  built entry's `headCommit`; otherwise it starts a group. A group is `{BaseSHA: first baseCommit, Members in order,
  CandidateSHA: the last member's}`, always active. A `headCommit` shared by two entries (a fork) is `ErrIncomplete`.
  The `baseCommit` chaining and the parent order are **unconfirmed against live GitHub** (WI-40); a wrong assumption
  fails closed, because the validation returns `ErrIncomplete` instead of a guessed group. `gh-readonly-queue` refs are
  not read and there is no commit cache.
- **`ObservedMerges`.** One query reads the merged pull requests into the default branch, `first: 100`, ordered by
  `UPDATED_AT` descending (GitHub has no `MERGED_AT` order): `number`, `headRefOid`, `mergedAt`, `mergeCommit` and
  `mergedBy`. The window is `maxObservedMerges` = 100. A merge is missed only if 100 or more other merged pull requests
  into the base were updated after it before the next pass, and anyone who can comment on or label a merged pull request
  (on a public repository, any user) can drive that number. Overflow detection (against the last pass, or by walking the
  default branch's history) is WI-18s. A `databaseId` mismatch, a null `mergeCommit`, a malformed SHA or a missing `mergedAt`
  is `ErrIncomplete`. `mergedBy` is a User or Bot with its `databaseId`; any other type is `ActorUnknown`, and null is the
  zero `Actor`.
- **Consumer.** An `ErrIncomplete` from either call is a refusal in `verify.RereadRepo`, not a stall: the repository row
  is written refused with `merge-queue-unreadable` or `observed-merges-unreadable`, keeps its remembered groups, records
  no ejection and no merge, and wakes the members of the remembered groups, whose re-reads fail their candidates.
  A member re-read that finds the queue unreadable while the row is not yet refused writes nothing, returns the error and
  wakes the repository pass, which records the refusal.

**Install requirement for the verify check (WI-18a, until WI-18m).** GitHub required checks match by name, App and SHA,
not by branch. WI-18a writes the admission `Admitted` success live on every eligible pull request head, and that success
satisfies any branch's or ruleset's requirement of `lightsout/verify` for the same commit. Until WI-18m enforces it, an
install must not require `lightsout/verify` on any branch or ruleset other than the queue-protected default branch.

### Auditor custody (#25, SEC-2)

The auditor is a separate GitHub App, installation and key, wired by `--github-auditor-app-id`,
`--github-auditor-installation-id` and `--github-auditor-private-key-file` (all or none).

- `serve` refuses to start when the auditor's public key equals the factory's, when `GET /app` for the auditor's JWT
  returns the factory's App ID (one App with two keys) or any ID but the flag's, or when its installation (read with
  `TokenSources.Installation`) grants anything but `metadata:read` and `administration`, or no administration.
- One token per scoped repository, each with `repository_ids` of that one repository and exactly
  `metadata:read` and `administration:write`, minted once at startup so a bad grant stops the start. Each is cached and
  refreshed by its `TokenSource` (a token lives at most an hour and is refreshed at most halfway).
- The token is used only for `GET /repositories/{id}/rulesets/{n}`, through the path-allowlisted GET-only transport, behind
  `AuditedRules`, which appends a `privileged-read` record before each read. It is never given to the loop, the readers,
  the writers or a session: the sources and clients live only in the `rulesByRepo` value passed as `verify.Deps.Rules`,
  and a repository without an auditor is an error, never a fallback to the read token.
- These are guards against code mistakes, **not a compromise boundary**. A compromise of the serve process yields the key
  and every token. Isolating the key in a GET-only sidecar, minting per read and alerting out of band on ruleset changes
  is WI-18r.
- Without the flags, `serve` logs `rules_auditor_not_configured`: the bypass list is unknown, so every merge needs
  lights-on, a direct push is not ruled out, and lights-on approvals are unavailable until WI-36c lands (decision #25).
- The App must subscribe to `repository_ruleset`, `branch_protection_rule`, `branch_protection_configuration` and `merge_group`. A repository ruleset event
  wakes the repository's verify subject; an organization-level one carries no repository and is refused as
  `ErrMissingScope` until WI-18t fans it out.

### Merge queue writes (WI-12g, INTG-1)

`QueueWriter` (`queue_write.go`) is the adapter's `forge.MergeQueue`. `QueueEntries`, `MergeGroups` and
`ObservedMerges` delegate to the read client, so the queue token reaches GitHub only in the two mutations. The token's
least privilege supports SEC-2 and SEC-3 for the factory's own token. Their agent and reviewer clauses are not addressed
here.

- **Token.** `QueuePermissions()` is `metadata: read`, `pull_requests: read`, `merge_queues: write`. It is for the
  `enqueuePullRequest` and `dequeuePullRequest` mutations only. `contents: write` is absent because it would let the
  token push to every branch the rules leave unprotected (SEC-2, SEC-3), and `workflows` is never granted. The exact
  set is confirmed in WI-40.
- **Lazy mint.** `connectGitHub` builds the queue token source but does not mint it at startup: `Enqueue` has no
  reachable caller until WI-19a and the grant set awaits WI-40, so a startup mint would stop a start that nothing needs.
  When WI-19a wires `Enqueue`, add `"queue"` to the startup mint loop and `QueuePermissions` to `FactoryNeeds`.
  `merge_queues` is required of the installation at read only (see "Installation check (WI-40k)"), so a missing write
  grant does not stop the start until then. The token is still
  minted on first use, and a token answer that omits the grant still fails the first `Enqueue`, not the start.
- **Mutation-only transport.** The writer's HTTP client sends a request only if it is a POST to the GraphQL path whose
  body (at most 64 KiB) is the enqueue or the dequeue document, with variables exactly `{id, h}` (`h` a
  full lowercase SHA) or `{id}`, all strings. The body is scanned token by token: a duplicate key, a key that differs
  from an allowed one only by case, an unknown key or trailing data is refused. What is sent is a fresh encoding of the
  checked values, never the bytes read. Anything else is `ErrQueueWriterScope`, with nothing sent. Values travel
  as variables and are never interpolated into a document. This guards against a mistake in this package's code. It is
  not a compromise boundary: a compromise of the process holds the key (WI-18r).
- **`Enqueue` algorithm.**
  1. A malformed head (not 40 or 64 lowercase hex) or `pr <= 0` is `ErrInvalid`, with no request.
  2. The pre-read (`GetRepo` for the owner and name only, then one query for the repository's `defaultBranchRef`
     and the pull request's node ID, state, draft flag, base, head and queue entry through the read token, so the
     base and the default branch come from one snapshot; a null or empty `defaultBranchRef` is `ErrIncomplete`). An unknown pull request is `ErrNotFound`. A pull request that is not open, is a
     draft, whose base is not the default branch or whose head is not the expected one is `ErrConflict` with no
     mutation (unless it is already queued on a foreign base, see below), because a read positively showed it. Verify swallows `ErrConflict` at `Enqueue`, so nothing else
     returns it. A pull request already queued at that head returns its entry with no mutation.
  3. The mutation carries `expectedHeadOid`, so GitHub refuses a head that moved after the pre-read: a
     compare-and-swap.
  4. The answer must name the same pull request number, repository ID and head, and its entry must be in a known state
     (`AWAITING_CHECKS`, `LOCKED`, `MERGEABLE`, `QUEUED` or `UNMERGEABLE` with a merge commit that has a full SHA, or no merge commit and state `QUEUED`). Any other is `ErrIncomplete` with no
     read-back. An answer naming another base is the retarget race below.
  5. Only an ambiguous outcome (a transport error, a 5xx, a deadline, a 408, null data or a null entry with no GraphQL
     error, or a GraphQL error below the mutation's root) is read back: queued at the expected head on the default branch is success, a read that shows a conflict
     is `ErrConflict`, anything else returns the original, retryable error. A read-back that shows the pull request
     merged is `ErrIncomplete`, never `ErrConflict`: the enqueue may have caused the merge. A read-back that is rate
     limited keeps the `RateLimitError` visible next to the original error.
  6. An explicit refusal (a typed GraphQL error at the root or a 4xx other than 408) is never turned into success, even if the read-back shows the
     pull request queued. The read-back only decides whether it is `ErrConflict`. Otherwise the kind is the mapped one:
     `FORBIDDEN` is `ErrForbidden`, `NOT_FOUND` is `ErrNotFound` and any other type is `ErrInvalid`. A read-back that
     fails is appended as text (`read-back failed: <type>`), never joined, so the result is not `ErrConflict`.
  7. GitHub's error message text and the token never enter an error or a log: only a known GraphQL error type name (`NOT_FOUND`, `FORBIDDEN`, `RATE_LIMITED`, `UNPROCESSABLE`, `INTERNAL`), or "other", does.
     A failure to mint the queue token is a fatal error naming only its kind (rate limit, forbidden or incomplete), with no read-back.
- **Residual retarget race.** GitHub has no expected-base input. A retarget between the pre-read and the mutation is
  not refused by GitHub: the pull request may be queued on the other branch. Whenever a read shows the pull request
  queued while its base is not the default branch (the pre-read, the ambiguous read-back, the read after a refusal), and
  when the mutation's own answer names a foreign base, `Enqueue` returns `ForeignQueueError`, which unwraps to
  `ErrIncomplete` and never to `ErrConflict` (an entry may exist). Only in the last case, where the answer shows the
  factory queued it there, `Enqueue` first sends one best-effort `dequeuePullRequest` with the queue token and ignores
  its outcome except to log it. A pre-existing foreign entry, a refusal and an ambiguous read-back get no dequeue:
  nothing shows the factory queued it. `ErrConflict` from `Enqueue` means no queue entry was caused, and a request-level
  409 on a read is `ErrIncomplete`, because `ErrConflict` comes only from a validated read. The preventive base fence is
  a follow-up (before WI-19a).
- **`Dequeue`.** The pre-read says unknown (`ErrNotFound`), queued on a branch other than the default one
  (`ForeignQueueError`, `ErrIncomplete`) or not queued (`ErrInvalid`) with no mutation. The mutation is
  sent once and never retried. An ambiguous outcome is read back: out of the queue is success, still queued returns the
  original error. A refusal is read back once and is never success: a known pull request that is not queued is
  `ErrInvalid`, an unknown one `ErrNotFound`, otherwise the refusal is returned. No caller wires `Dequeue`: whether a halt dequeues pull requests from GitHub's merge queue is the
  owner's open decision #145 (WI-18u).
- **`QueueEntries`.** It lists the default branch's queue (state `QUEUED` with no merge commit is `QueueQueued`, a built
  entry is `QueueInGroup`), sorted by pull request, and refuses what `MergeGroups` refuses. GitHub's list holds no
  removed or merged entries, so absent means "no active entry observed". Consumers treat absent, removed and merged
  alike, and a merge is proved by the pull request's state and `ObservedMerges`, never by the list. It shares
  `MergeGroups`'s chain checks (two entries sharing a merge commit, or an entry based on a non-previous candidate, are
  `ErrIncomplete`).

### Label writer (WI-40k, SEC-3, INTG-1)

The 2026-12-05 live run refused a pull request label write (403) while the token held `issues: write`. Verify's
labels are therefore written with a token of their own, so `pull_requests: write` never reaches the general write token.

- **Token.** `LabelPermissions()` is `metadata: read`, `issues: write`, `pull_requests: write`. It is minted at
  startup with the read and write tokens. `workflows` and `contents` are never granted.
- **Route allowlist.** `LabelWriter` (`label_write.go`) builds its own client whose transport sends only two requests
  (anything else is `ErrLabelWriterScope`, with nothing sent and the token never attached to a request that left):
  a POST to `repositories/<id>/issues/<n>/labels` whose body is exactly `{"labels": [...]}` with one to ten strings,
  each starting with the verify prefix, scanned token by token (an unknown or duplicate key or trailing data is refused)
  and re-encoded, and a DELETE of `.../labels/<name>` with no body whose unescaped name starts with the prefix. This guards
  against a mistake in this package's code, not against a compromised process.
- **Reader read-back.** After a 404 on the DELETE, the issue is read to tell a label that is already gone from an issue
  that does not exist. That read goes through the Reader (the read token), never the label token.
- **Startup mint.** `connectGitHub` mints the label token with the read and write ones, so a missing grant stops the start.

### Installation check (WI-40k, SEC-3, INTG-1)

`CheckInstallation(inst, FactoryNeeds())` (`installcheck.go`) compares the installation, as the App itself reads it
(`TokenSources.Installation`, which now decodes `events` and `suspended_at`), with what the factory needs.

- **Needs.** `FactoryNeeds().Permissions` is the union of the read, write and label sets, at the highest level any of
  them asks for, plus `merge_queues: read` (the `merge_group` subscription needs it). The queue token's `merge_queues:
  write` is not checked until WI-19a wires `Enqueue` and adds `QueuePermissions` to the union, so until then the
  installation check requires `merge_queues` at read, and a write grant also passes. The events are `branch_protection_configuration`, `branch_protection_rule` and `repository_ruleset`
  (this document requires them for the rules), `check_run` (wakes a pending verdict when CI finishes), `issue_comment`
  (halt and resume, SEC-6), `merge_group` (the queue's candidates) and `pull_request` (wakes verify).
- **Problems.** `permission-missing`, `permission-too-low`, `permission-too-high`, `event-missing` and
  `installation-suspended`, sorted by kind and name, in an `InstallationError`. Every name is the factory's own string, a level the
  answer spells any other way is `unknown`, and each problem has a fixed owner action sentence, so nothing GitHub said is
  echoed.
- **Too high.** For `contents`, `administration` and `workflows` only: a level above the factory's need (an absent need
  is none). The rule is scoped to the union of the token sets, so `contents: write` becomes allowed when WI-12ha wires the
  push token and `PushPermissions` joins the union.
- **Where it runs.** At startup, in `connectGitHub`, after the App ID check and before any token is requested: an
  installation that fails refuses to start. And in `factory install verify --github-app-id ... --github-private-key-file ...
  [--github-api-url ...]`, which prints `ok github-installation` or one `fail github-installation:` line per problem and
  counts them with the offline failures. The API host must be one the install config names as a forge host, checked before any
  request.
- **What a green result covers.** The grants and the subscriptions. Not that GitHub delivers the webhooks (that needs a
  delivery probe), and not the cluster preflight. The dogfood preflight (WI-40l) now runs `CheckInstallation(FactoryNeeds())` on the factory installation and also stops when an App's settings and its installation differ.

### BranchPusher (WI-12h, SEC-2, SEC-3, INTG-1)

`Client.Pusher(ctx, PushBinding)` returns a `*Pusher`, the `forge.BranchPusher`. It has no merge, enqueue, check or issue
methods. There is no served HTTP API, no store change and no `serve` wiring in this item.

**Binding.** `PushBinding` holds the repo, the ref (`refs/heads/factory/<change-id>`), the trusted base (a full SHA), the
`PushPolicy` and `Authorize`.

- The token is a `PushPermissions()` token: `metadata: read` and `contents: write`, and never `workflows`. It never leaves
  the control plane, and the client that carries it is not shared with a coder.
- Binding is refused in this order: a nil `Deny` or `Authorize` (`ErrInvalid`), `Policy.Workflows` (`ErrUnsupported`: the
  push token never holds workflows), a ref that is not a factory ref (`ErrForbidden`), a trusted base that is not a full
  non-zero SHA (`ErrInvalid`), an unreadable repo or a mismatched ID, empty `node_id` or empty `default_branch` (`ErrIncomplete`), a ref that is
  the default branch (`ErrForbidden`), a trusted base that is not a commit of the repo (`ErrInvalid`) and a failing
  `Authorize` (`ErrForbidden`). The pusher keeps the repo's GraphQL node ID, which `updateRefs` needs.
- `Authorize` is the control plane's live recheck of the same principal, installation, repo, ref, trusted base and
  assignment revision. A reassignment, even to the same coder on a new base, makes it fail. It runs at bind, at the start of
  each `Push` and immediately before the ref mutation. The window that remains after the last call is the caller's to
  serialize (WI-30).

**Push, steps 1 to 8 (no ref mutation).** Every refusal here satisfies `forge.IsPushRefusal`.

1. Validate: a malformed or all-zero parent is `ErrNotFound`. `Authorize`. Re-read the repo: the default branch equal to
   the ref is `ErrForbidden`, a changed node ID is `ErrIncomplete`, and so is an answer with no default branch (a repo
   without one cannot be shown not to be the ref's branch).
2. Fence: read the ref exactly (`GET repositories/{id}/git/ref/heads/factory/<id>`, the singular route, which does not
   prefix-match). A ref at another SHA than the expected parent is `ErrConflict`, which includes a head rewound to an
   ancestor. An existing ref on a protected branch is `ErrForbidden`. `beforeOid` is the expected parent, or the zero OID
   when the ref is absent, and never another value read from the server.
3. Ancestry: the parent must exist (`ErrNotFound`). When the ref is absent (`beforeOid` is the zero OID) the parent must
   be the trusted base itself, else `ErrForbidden` with nothing sent (SEC-2, SEC-3: a new factory ref never starts at
   a descendant, such as another change's head). Then `compare(trustedBase, parent)` must give the trusted base as its
   merge base (`ErrForbidden` otherwise, and for a 404).
4. Build the tree locally from the base and parent listings with `pushrule.Apply`, validate it with `gittree.NewLazy`
   (`ErrTooLarge` or `ErrInvalid`), refuse `.git` paths, and compute every written blob's git ID locally. A tree listing
   is trusted only when it is the one asked for: an answer under another tree ID, or one that names a path twice, is
   `ErrIncomplete`, for the base, the parent and the read-back listing and for each level of a walk.
5. Policy before any upload: `pushrule.CheckModes` and `CheckPath` over `pushrule.Diff(base, applied)`, so a refused
   change sends no POST. `CheckModes` refuses (`ErrForbidden`, naming path and mode, never content) any differing path
   that is a symlink, a gitlink or another mode a `Change` cannot write, so a parent that carries one beyond the trusted
   base is refused. A symlink left untouched or deleted since the base is allowed. Tree entries are left out of the
   mode check, as `Diff` leaves them out, so a path that is a directory in the parent (a file replaced by `x/y`) is
   judged through its files. The fake applies the same rule.
   Upload cap (`Config.MaxPushBlobs`, default 50, a per-push bound: one push stays under GitHub's 80 content-creating
   requests a minute, but nothing limits pushes per minute, and a per-installation budget is future work (COST-3), and
   `Config.MaxPushBytes`, default 32 MiB of raw bytes): a push whose distinct new blobs exceed either is `ErrTooLarge`,
   after the policy and before any POST. Identical contents share a blob ID and count once.
6. Create blobs, the tree (`base_tree` is the parent's tree, deletes are `sha: null` and come before the writes, so a
   file replaced by a directory, or the reverse, deletes the old path first) and the commit with no author or
   committer. Each answer is checked against the local value (`ErrIncomplete`).
7. Read back the commit and list its tree fresh. Its files must equal the applied tree exactly: paths, modes (an executable
   bit that did not survive is `ErrIncomplete`, naming the path and both modes) and blob IDs. A stored tree that lists a
   path twice, or a path that was not meant, is `ErrIncomplete`.
8. Final checks: `CheckModes` and the policy over `Diff(base, readBack)`, `.git` over every read-back path, then `Authorize` again.

**Steps 9 and 10, the mutation.** One `updateRefs` GraphQL mutation with `force: false` and a `beforeOid`, sent with the
`update-refs-preview` Accept header. The request has a body and no `GetBody`, so `authTransport` does not replay it after a
401 (a comment next to the replay condition in `client.go` names this reliance, and a test pins it). No read of the ref ever
produces success.

| Answer | Result |
| --- | --- |
| 200, no errors, `data.updateRefs` an object with the key `clientMutationId` | the new commit SHA |
| HTTP 401, or 403 that is not a rate limit (a 403 with `Retry-After` or `X-RateLimit-Remaining: 0` is one, whatever the body says) | `ErrForbidden` |
| HTTP or GraphQL rate limit | `*forge.RateLimitError` (not a refusal) |
| Error typed `FORBIDDEN` at path length 1 or less | `ErrForbidden` |
| Error typed `UNPROCESSABLE` at path length 1 or less, ref moved, unreadable, or absent on an update | `ErrConflict` (also when it equals the new commit: the identical-commit loser) |
| The same, ref still at `beforeOid`, or still absent on a creation | `ErrForbidden` (a protection or ruleset, which refuses creation of an absent ref as well) |
| Anything else: transport error, context done, 5xx or other status, no or unknown type, a field-level error or an error path other than empty or `["updateRefs"]`, a result together with an error, a result that is not an object with `clientMutationId`, a malformed answer, null result with no error, an unreadable or oversized body (over 16 MiB) | `*forge.UnresolvedPushError` (matches `ErrIncomplete` only), with no ref read |

The cause of an unresolved error is a status or type label, never GitHub's message or the token. A body that fails to read
after dispatch, including one over the body cap, is a transport failure and never `ErrTooLarge`. The ref read that sorts an
`UNPROCESSABLE` answer runs on a context detached from the caller's, bounded by 30 seconds.

**Failures before the mutation** go through `refusal(op, err)`: a context error, rate limit or `ErrIncomplete` passes through,
anything matching a refusal sentinel becomes a single chain to that sentinel (this flattens the mapper's two-verb 404 and 422
errors), and anything else is `ErrIncomplete`.

**For WI-12c.** The suite's `Harness` models `AssignChange` through `Authorize` and `TrustedBase`. It must declare that
GitHub signs pushed commits (the suite's `Verified == false` check does not hold) and that the push token never holds
`Workflows` (the suite's `Workflows: true` case does not hold).

**For WI-30.** A `contents:write` token can also merge pull requests through REST, so SEC-2 relies on the push token never
leaving the control plane and on the `Pusher` having no merge method. Serialize reassignment with in-flight publication, or count an unresolved send as possibly published:
`IsPushRefusal` is false for it, so `CIPusher` keeps the charge.

### To confirm live (WI-40)

- The `merge_queues` permission's name and level, and that the queue token needs nothing more.
- A disposable-repository matrix, varying one grant at a time (and repeated on the qualified GHES version): the writer
  enqueues, the reader observes, the writer dequeues, and the reader is denied both writes.
- Whether the read token can read `mergeQueueEntry` without `merge_queues: read`.
- The error types for an `expectedHeadOid` mismatch and for an already-queued pull request.
- The answer shapes of both mutations.
- A live push and a live retarget between the pre-read and the mutation.
- The `mergeQueue` entries' `baseCommit` chaining and the parent order of `headCommit`.
- Whether the read token can read `mergeQueue`.
- What `mergedBy` is for a queue merge.
- Whether `/branches/{b}` needs `contents:read` (moot for the auditor, which never calls it).
- The real `gh-readonly-queue` ref names, for the fake.
- Whether a later failing `lightsout/verify` on a locked group's candidate stops the merge (the halt window).
- `BranchPusher` (WI-12h):
  - whether `updateRefs` is GA or needs the preview header on github.com and on the target GHES release
  - the error type and path of a stale `beforeOid`, and of a protected-branch or ruleset refusal
  - whether a change under `.github/workflows` without the `workflows` permission comes back as `FORBIDDEN`
  - that API commits made without an author are signed as the App, and which author and committer they get
  - whether `git/ref` reads lag after `updateRefs`
  - how GitHub orders and applies the items of one `POST git/trees` when a file becomes a directory or the reverse (we
    send every delete before the writes, and the fake applies them in order, deleting a path and everything below it)
  - a two-client race on create and on update, including the identical commit, counting ref transitions
  - which ruleset rules GitHub enforces on an `updateRefs` creation (a zero `beforeOid`), and whether a rule that blocks
    only force pushes or deletions lets creation through (WI-12hb, `absent-ref-protection-precheck`)
  - whether the commits and compare APIs resolve a commit that exists only in a fork of the repository (WI-12ha,
    `parent-provenance-wi30`, `trusted-base-not-reachable-from-default`)

### Confirmed live (WI-40, 2026-11-29)

The WI-40 live run (testbeds/dogfood, against `dark-ai-factory/lightsout`) stopped at `preflight`, before any change to the
repository. What the preflight did read, and what it could not:

- **Stopped:** the factory App (5978872) subscribes to `branch_protection_configuration`, `branch_protection_rule`,
  `check_run`, `check_suite`, `issues`, `issue_comment`, `merge_queue_entry`, `pull_request`, `pull_request_review`, `push`,
  `repository_ruleset` and `workflow_run`, not to `merge_group`. GitHub offers `merge_group` to an App only with the Merge
  queues permission, which the App does not have. Owner action: grant the factory App Merge queues (read, and the write
  level the queue token needs) and subscribe it to `merge_group`. The tool does not change App settings.
- **Confirmed:** the repository is org-owned, ID 1467020095, default branch `main`, merge commits allowed; no ruleset or branch
  protection targets `main`; both installations exist for their Apps; the factory App's installation token can run
  both reads of `factory serve`'s repository pass, `mergeGroupsQuery` (`mergeQueue(branch:$b){entries(first:100){...}}`) and
  `observedMergesQuery` (`pullRequests(states:MERGED,baseRefName:$b,...)`), copied verbatim from
  `internal/forge/github/queue.go` with `$b` set to `main`, without a GraphQL error while the repository has no merge
  queue. Those reads are the ones serve makes, so serve does not need the grant to start.
  Whether it still works with a queue present was not tested (no queue exists).
- **Not reachable** (nothing was queued, so there is no capture): the `mergeQueueEntry` and `enqueuePullRequest` error and
  answer shapes (including the `expectedHeadOid` mismatch and the already-queued errors), the `baseCommit` chaining and
  parent order of `headCommit`, the real `gh-readonly-queue` ref names, whether a later failing `lightsout/verify` stops a
  locked group's candidate, and `mergedBy` for a queue merge (no queue merge happened).
- **Not reachable by design:** the read-versus-write token matrix (`merge_queues` grants), because the tool never changes
  App permissions; the org ruleset case, because the tool may not create one; `lightsout/verify` as a required check,
  because it is advisory until the owner says so.
- **Backlog items** (#135 / WI-18m, WI-18v/y, WI-18ac, WI-12gc): not reachable in this run. Each needs a queued candidate
  with a lightsout/verify run on it, or a queue merge. Re-run `dogfood preflight`, `setup`, `run` and `probe` after the
  owner action above and fill this section in.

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

## IssueWriter and key lookup (WI-12j)

`Client` is a `forge.IssueWriter` and a `forge.IssueLocator`. Every write, and the key lookup, fails before any request
when `Factory.BotID` is not numeric (SEC-10). `CreateIssue` and `FindIssueByKey` also need `Factory.BotLogin`, a login ending
in `[bot]`. Authorship is decided by the numeric bot ID alone (SEC-10): the login is a list filter and a fail-closed
consistency check, and grants nothing.

### The key marker

GitHub has no create-if-absent, so `CreateIssue` writes the key into the body it sends: a last line
`<!-- lightsout:issue-key:v1:<repo ID>:<key> -->` after a blank line (`footer`). The repo ID is the repository the key was
minted for, so an issue transferred in from another repo does not answer for a key of this one.

- The grammar is **permanent**: `parseMarker` is pinned by hand-written fixtures in `testdata/issuekey`, which are
  regenerated only with `-update`. A change needs a new version in the prefix, and v1 must stay readable.
- `parseMarker` accepts the marker only as the last line after trailing whitespace is trimmed, with a repo ID matching
  `^[1-9][0-9]{0,19}$` and a key that satisfies `forge.ValidIssueKey`. The separator is a blank line in LF or CRLF form. Two
  markers: only the final one counts.
- Readers strip the marker, whatever repo it names, so `Issue.Body` is the text the factory wrote. `hasMarkerText` refuses
  caller text that contains the start of a marker, in any case.
- A body is at most `forge.MaxIssueBodyBytes` (64512), which leaves room for the longest footer under GitHub's 65536
  (`TestFooter_BodyHeadroom`). `UpdateIssueBody` keeps the footer of an issue of this repo and adds none to one without
  (a removed footer is not restored).

### The lookup

`FindIssueByKey` and the lookup inside `CreateIssue` list the bot's issues and read the marker of each.

- **botCheck first.** `GET /users/<login>` must answer the configured numeric ID and type `Bot`. The creator filter is by
  login, and a wrong login makes GitHub list nothing, which would read as "absent". The check runs once per lookup, and
  any failure of it is an error, never absent.
- **Newest first.** `creator=<login>&state=all&sort=created&direction=desc`. Offset pages shift toward the front when an issue
  is deleted during the scan, so the issues that matter most (recent creates) are on the first page and a deletion cannot make
  the scan skip them (#28).
- Only entries whose author ID is the bot's, that are not pull requests and whose marker names this repo and this key count.
  Several matches are `ErrConflict` (the error names numbers only). A person who can write can paste a key into an issue of
  their own, but never as the bot, so that issue is ignored.
- **An edited body never answers for its key (SEC-10, SEC-11).** After the marker filter, each candidate's edit evidence is
  read in one batched nodes query (`unedited`). A candidate counts only when `lastEditedAt` is null and the `userContentEdits`
  total is 0; an edited one is skipped, so it is found under no key, neither the one it was made with nor one planted in it.
  Evidence that is missing or unknown for a candidate is `ErrIncomplete`, never absent. Then 0 matches is absent, 1 is the
  match and several are `ErrConflict`, so an edited copy of a key does not conflict with the original. `UpdateIssueBody` is an
  edit too: after it, the issue no longer answers for its key. `CreateIssue`'s found path applies the same rule before it links
  a parent.
- Any error, including `ErrIncomplete` at `MaxPages`, is unknown, and `CreateIssue` returns it with no POST. **The MaxPages
  cliff:** a repo where the bot has made more than `MaxPages` pages (default 50, 100 per page) of issues cannot be scanned,
  and every keyed create then fails closed. The listing includes the bot's pull requests, which count toward `MaxPages`. Only an
  identity change (a create or delete) on page 1 or the last page fails the scan with `ErrIncomplete`, and a retry reads
  again; a label, comment, close or link on a listed issue does not. The operator action is
  to raise `MaxPages`; the follow-up WI-12ja adds a `since` lower bound once intake keeps a child's first-send time.
- `(zero, false, nil)` is authoritative only for creates older than the index's settle time: the caller treats an unresolved
  create as pending for its settle window (intake's `CreateSettle`).
- A found issue is returned as it is now; its labels and type are not repaired. With `Parent` the link is made under the
  never-move rules. The returned issue is read through the full REST-and-GraphQL join, and its node ID must equal the
  listing's.

### Create, and the answer

The POST body carries `body + footer`, the labels (plus `type:<t>` when the type is not native) and the native type's own
name when the repo offers one. The answer must be the bot's own issue (ID, login, title and raw body as sent), else
`ErrIncomplete`. Then, for this issue only, a dropped native type is set with a PATCH and verified, and dropped labels are
added. A repair failure is returned after the issue exists, and the retry finds it (and does not repair).

### Issue types

`resolveType` reads `repository(owner,name){databaseId issueTypes(first:100){totalCount nodes{name isEnabled}}}` with the write
token. The two outcomes are kept apart:

- **unsupported**: `issueTypes` is null, `totalCount` is 0, or no enabled node equals the name (ignoring case). The label
  `type:<t>` is used. So is the answer of a server that predates issue types, which is exactly an error list in which every
  error is `extensions.code` `undefinedField` on `typeName` `Repository` and `fieldName` `issueTypes`, with no repository in the
  data, for example `{"errors":[{"message":"Field 'issueTypes' doesn't exist on type 'Repository'","extensions":{"code":"undefinedField","typeName":"Repository","fieldName":"issueTypes"},"path":["query","repository","issueTypes"]}]}`.
  A rate limit is checked first, and any other shape (another type or field, a mixed list, a non-null repository) is
  inaccessible or unknown.
- **inaccessible or unknown**: a 403, any field error, a repository ID that differs, a total above the nodes returned. The
  error is returned, nothing is written, and it is never turned into the label fallback.

`SetIssueType` is `ErrInvalid` on a pull request. On the label fallback, a native feature, task or bug type is cleared first
(`PATCH {"type":null}`, and an answer that still shows a type is `ErrIncomplete` with no label added), so the two cannot
disagree; another native type, such as Epic, is left alone. `ClearIssueType` clears a native type only when it is feature, task or bug,
and removes only the labels `type:feature`, `type:task` and `type:bug` (by their exact current name). Types are lowercased on
read.

### Sub-issues never move

`AddSubIssue` reads both issues, and refuses before any write: a pull request (`ErrInvalid`), another parent in any repo
(`ErrConflict`), self (`ErrInvalid`, no request). The POST sends `replace_parent: false` and the child's database ID. The
answers do not say why they refuse, and message text is never read, so the child is read again: after a 422 or 409, under this
parent is success, under another is `ErrConflict`, otherwise the original error (`ErrInvalid` covers the forge's child-count and
depth limits); after a 404 (both issues were just read) under this parent is success, otherwise `ErrUnsupported`, meaning the
forge has no sub-issues here; after a success the child must be under the parent, else `ErrIncomplete`.

### ContentVersion (SEC-10, INTG-1)

`Issue.ContentVersion` and `Comment.ContentVersion` come from the nodes query, joined to the REST answer. The recipe is
`gh1;<sha256 of title NUL body>;<edit count>;<first edit ID>;<last edit ID>;<lastEditedAt as sent>;<last rename ID>`:

- The text is in it by hash because a deleted revision brings the count and the IDs back to earlier values.
- The first and the last `userContentEdits` and their count tell a revert from the original, and the last rename event tells a
  title change.
- GraphQL's title and body must equal REST's byte for byte (the raw body, before the marker is stripped). If they differ, the
  two answers were not one read (an edit between them), and the version is empty. The same for a missing or null edits or
  renames connection, a missing `lastEditedAt`, a negative or absent total, and a total above 0 without a node ID.
- `gh1` versions the recipe: a change to it gets `gh2`, so versions of two recipes never compare equal.
- A batch is 40 nodes, because every node now carries its body: 40 maximal bodies fit the 16 MiB answer cap, and an
  overflow is `ErrIncomplete`.

`Issue.ViaApp` is `performed_via_github_app`'s ID: an object with no valid ID reads as `invalid-app`, so it still counts as made
through an app.

### Accepted risks

- An edited body never answers for its key, whoever edited it (see the lookup), so an edit cannot redirect a key to text of
  someone's choosing, and a copied key in an edited issue cannot make the lookup ambiguous. The residual risk is a person
  editing a child whose create reply was lost, inside the settle window: the lookup then skips it, and a retry may create a
  duplicate, like the appended-text case below.
- Text appended after the footer by a person makes the marker not the last line, so the issue is not found by key (the
  same outcome as a removed footer): a create may be repeated after the settle window.
- The GHES version that first has `issueTypes` is not yet named (PRD profile B). Until it is, a GHES without it reads as
  "unsupported" and uses labels.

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
  bytes (and UTF-16 units) has to be confirmed with a multi-byte fixture. The contract counts runes, and the fitter
  (`markdown.FitGroups`) measures bytes, which is never less than either, so what it produces fits whichever GitHub uses.
- Settled by the 2026-12-05 live run: `issues: write` alone is not enough to label a pull request. GitHub refused the
  label write with a 403 while the token held `issues: write`. The verify labels now use their own token with
  `pull_requests: write` (see "Label writer (WI-40k)"), and `pull_requests` stays out of `WritePermissions`.
- WI-12j live probes:
  - `creator=<slug>[bot]` against App-created issues, and with a wrong login (does it list nothing, or everything?).
  - `GET /users/<slug>[bot]`: the id and the type.
  - `issueTypes` and `isEnabled` with the write token, and setting the type on create and on PATCH (does create keep a
    `type` field, and does it drop labels?).
  - `userContentEdits` ordering under `first:1` and `last:1`, and after a revision is deleted.
  - REST and GraphQL title and body byte equality (CRLF bodies in particular).
  - How GitHub's GraphQL JSON escapes bodies (`<`, U+2028, control and astral characters), with 40 maximal (65536
    character) comments in one nodes query: the size of the answer against the 16 MiB cap (`nodeBatch`).
  - The `sub_issues` 201, 404 and 422 shapes, and the child-count and depth limits.
  - Labels dropped at create.
  - The cost of one botCheck plus a full scan per keyed create.
  - The GHES error shape for a missing field (`extensions.code`, `typeName` and `fieldName` on `undefinedField` for
    `Repository.issueTypes`).
  - Whether deleting every revision of a body resets `lastEditedAt` or the `userContentEdits` total (which would make an
    edited issue read as original again).
  - Whether `PATCH {"type":...}`, adding labels or adding a sub-issue sets `lastEditedAt` or adds a `userContentEdit` on the
    issue (if so, a create whose later step failed would be invisible to its key).
  - Whether a never-edited issue reports `userContentEdits` `totalCount` 0.
- Whether an installation token answer lists organization-level grants (such as `members`) beside the repository
  ones. The mint check demands every requested permission at exactly the requested level and refuses any that was not
  requested, so an extra grant in the answer would stop startup.
- Whether a check run's output renders mentions (it should not), with a fixture of an escaped and an unescaped `@`.

## Plan for 12b

12b is split. What landed first (WI-12b), and what moved to its own items:

**Landed**

- **`forge.CheckWriter`** on the `Client` (`checks_write.go`). `CreateCheckRun` and `UpdateCheckRun` send the output
  exactly as given (title, summary and text only, never annotations, images or actions, never truncated or changed). An
  over-limit field is `ErrTooLarge` with no request. A SHA that is not 40 or 64 lowercase hex is `ErrNotFound`, as in
  the suite. Only an actual HTTP 422 (not a 400) is followed by a commit lookup, and only when `Config.CommitLookup` is set: the
  write token has no `contents` grant, so `serve` passes the reader client, which uses its own token. A commit the
  lookup confirms missing is `ErrNotFound`, an existing one keeps `ErrInvalid`, and a failed lookup is joined to the
  original error, never discarded. With no lookup the 422 stays `ErrInvalid`. `completed_at`
  comes from the injected clock. The answer must name the factory's App (`app.id` equals `Factory.AppID`), the request's
  name and the request's head SHA, and its status and conclusion must be the ones requested, else `ErrIncomplete`. `UpdateCheckRun` reads the run first and refuses another
  app's run with `ErrForbidden` before any PATCH (SEC-11), then checks the answer is the same run. A nil output leaves the
  run's output unchanged. A non-nil output equal to the zero `CheckOutput` is `ErrInvalid` with no request, so a caller
  cannot blank a run's output by accident.
- **Comments and labels** on the `Client` (`comments_write.go`), with the signatures of `forge.IssueWriter`:
  `CreateComment`, `AddLabels`, `RemoveLabel`. Bodies and labels are validated before any request. A comment's author is
  accepted only if its numeric account ID is the factory bot's (SEC-10): a comment by a same-login, different-ID
  account is `ErrIncomplete`. `RemoveLabel` treats a missing label as success and a missing issue as `ErrNotFound`
  (it reads the issue after a 404 to tell them apart).
- **`WritePermissions()`**: `metadata: read`, `issues: write`, `checks: write`. `issues: write` covers conversation
  comments on issues and pull requests and labels. `checks: write` covers check runs. `pull_requests` is absent until
  an operation needs it. `contents` is absent because the push token (`PushPermissions`: `metadata: read`, `contents: write`) is its own, and the merge queue has its own token
  (`QueuePermissions`, see "Merge queue writes"). `workflows` is never granted (SEC-3). Reading and writing use two token sources, so a read-only token is never one that can write.
- **Stricter mint validation.** Besides refusing a grant that was not requested or is higher than requested, the
  answer must hold every requested permission at exactly the requested level, else the error names the permission
  (never the token). A downgraded or missing grant stops startup instead of failing at the first write.
- **Bot identity by numeric actor ID.** `TokenSources.App` asks `GET /app` (with the App JWT) who the App is and
  checks a numeric configured AppID against the answer. `Client.ResolveBot(slug)` reads `GET /users/<slug>[bot]` and
  requires a `Bot` whose login equals `<slug>[bot]` (ASCII case only), and returns its numeric ID. `Config.Factory`
  carries the App ID (the producer of check runs) and the bot's account ID (the author of comments); every write
  fails before any request if either is missing or not numeric. Neither is ever compared by login.
- **Markdown-safe output.** `internal/markdown` holds the escaping that `switches` used (moved, byte-identical),
  `Code`, and `FitGroups`/`FitLines`. `switches.CheckOutput` and `activation.Plan.CheckRun` build the check output
  (see `docs/design/activation.md`).

**Deferred, each its own item**

| Item | Goes to |
| --- | --- |
| Keyed `CreateIssue`, `UpdateIssueBody`, `SetIssueType`, `AddSubIssue`, the idempotency marker and the `forge.IssueWriter` compile-time assertion. | landed in WI-12j (see "IssueWriter and key lookup") |
| The harness public key (WI-16) and the artifact reads (`lightsout-oracle-report` and `.sig`), which need a read interface in `internal/forge` | WI-12i |

The loop still has to serialize durable create intent per (repo, key), as the `CreateIssue` contract says. That is a
work item of the loop, not of the adapter. The write side keeps its own denial tests (a foreign check cannot be
updated, an answer for another run or app is refused).

### Serve wiring

`factory serve` (`cmd/factory/serve.go`) runs the control plane against GitHub. The flag surface is not stable until
WI-40.

| Flag | Meaning |
| --- | --- |
| `--listen` | address, default `:8080` |
| `--install`, `--install-revision` | install config and the commit it is at (both required). Its forge must be `github`, and its installation ID must be a positive decimal number: it is the GitHub installation ID, with no flag of its own |
| `--store postgres\|memory` | default `postgres`. `memory` logs a loud development-only warning and keeps nothing, so it refuses to start (before any GitHub call) when `--checkpoint-dir` already holds a checkpoint for either chain: it needs an empty directory every start, and it needs `--listen` on a loopback IP literal (the default `:8080` is refused) |
| `--postgres-url-file` | required for postgres. At most 64 KiB, trimmed. Never logged |
| `--checkpoint-dir` | required, must exist |
| `--bootstrap` | allow chains that have entries but no checkpoint (a deliberate first-run action). It applies only to the startup verify: the baseline checkpoint is written at startup, and later checkpoints never re-baseline |
| `--github-api-url`, `--github-graphql-url` | default `https://api.github.com/`; GraphQL optional |
| `--github-app-id` | required, numeric |
| `--github-private-key-file` | required, PEM |
| `--github-webhook-secret-file` | repeatable, at least one (rotation). Each is read once, bounded, trimmed of its trailing newline, and must not be empty |
| `--github-auditor-app-id`, `--github-auditor-installation-id`, `--github-auditor-private-key-file` | the ruleset auditor (#25), optional and all or none. See "Auditor custody" |
| `--repository` | repeatable, at least one, a numeric repository ID |

Startup order: the install config, the secret files, the store and the checkpoint directory, then the GitHub
credentials. `GET /app` must name the App ID of the flag, and both the read and the write token are minted at once, so
a bad key, a revoked installation, a downgraded grant or a wrong App stops the start. Then the bot account is resolved
and the clients built, then the scope, audit log, authorizer, the halt service, the verify orchestrator (with the
auditor, when configured) and the router (halt verbs only: the verify and activation verbs wait for WI-36c, #123, and
WI-19 adds issue verbs), event handlers, loop and HTTP handler. The loop's tasks include `verify-revoke-halted`. Only
then does `server.Run` verify the audit chains against the checkpoints, and only after that does it listen. The write
client posts the halt notices and verify's check runs and labels. Verify's `QueueEntries` reads through the read client
and its `Enqueue` goes to the `QueueWriter`, whose token is minted on first use (see "Merge queue writes"). `Dequeue` is
not exposed.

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
| WI-16 harness public key registration, and reading the `lightsout-oracle-report` and `.sig` artifacts | WI-12i: needs an artifact-read interface in `internal/forge` (none exists yet) |
| The `switches.Render` size bound with an "N more" line | Done in 12b: `switches.CheckOutput` fits `Render` to the limit at a row boundary. No call site yet |
| Fixtures proving an escaped `@`, `::` and `#` produce no mention or annotation | Done in 12b (`internal/markdown`, `switches.CheckOutput`, `activation.Plan.CheckRun` tests). Whether GitHub renders check output mentions is a 12c item |
| Caller binding, registration rules, the `workflowId` format and twin ambiguity (WI-13 notes) | WI-13a (#26) |
| Bypass actors for the install check | #25 (open decision) |
| Refusing comments and reviews with `ViaApp` set | #27, WI-10h (loop side) |
