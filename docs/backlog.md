# V1 backlog

Generated from [PRD.md](../PRD.md) v0.1 on 2026-11-21. Each work item (WI) implements the `v1` phase of the
requirement IDs it lists. Items are in dependency order: an item depends only on items above it. Every one of the
95 v1 requirement IDs appears in at least one item. Where a requirement spans layers, each item that touches it
says which part it owns.

Status values: `todo`, `in progress`, `done`. Update the status, and the commit that finished the item, as work
lands. Design notes for larger items live in [docs/design/](design/).

## How the order was chosen

1. **Pure domain first.** Contracts, audit, decisions and install config have no I/O dependencies and everything
   else consumes them. They are testable offline without fakes.
2. **Then the forge boundary.** One interface (`internal/forge`) with an in-memory fake, then the GitHub adapter.
   Every gate and intake item is built against the fake.
3. **Then the stages in pipeline order**: Verify, Intake, Acceptance, Union, Recovery. Verify comes before Intake
   because Intake's hand-off and every later stage depend on PRs being able to pass Verify.
4. **Runtime, cost and operations last** among the code items, since they wrap stages that already work against
   fakes. Qualification (milestones A and B) closes v1.

## Current run order

Dependency order says what *can* run; this says what runs next. On 2026-11-23 the user prioritized a testable slice:
a sandbox repo on real GitHub, where a hand-written PR gets a real factory verdict. GitHub (issues, comments, check
runs) is the factory's only v1 UI. The dispatcher (`/drive-backlog`) takes items from this list, top first, skipping
any whose dependencies aren't done.

1. **WI-12b** `factory serve` wiring and the write interfaces, so the factory can post to GitHub.
2. **WI-17**, then **WI-18**, the Verify stage and merge. WI-18 folds in WI-23d and needs the #25 decision.
3. **WI-40** Dev sandbox: a hand-written PR in a disposable repo gets the Verify verdict as a check run.
4. **WI-19** Intake on issues (refuse `forge.Issue.IsPullRequest`), then **WI-20** and **WI-22**.
5. **WI-21a** before **WI-24**, then **WI-25**, then dependency order for the rest.

## Phase 1: domain foundations

| WI | Work item | Requirement IDs | Depends on | Status |
| --- | --- | --- | --- | --- |
| WI-01 | Path globs | CON-7, CON-12 (support) | — | done (7966634) |
| WI-02 | Contract schema, parsing and discovery | CON-11, CON-4, CON-1 | — | done |
| WI-03 | Effective contract resolver and relational validation | CON-3, CON-5, CON-7, CON-9, CON-12, AGD-3, SEC-5 | WI-01, WI-02 | done |
| WI-02a | Accept numeric-looking gate pins as strings ([#1](https://github.com/elliott-davis/lightsout/issues/1)) | CON-4 | WI-02 | todo |
| WI-03a | Bound cross-stack source merging in Resolve ([#2](https://github.com/elliott-davis/lightsout/issues/2)) | CON-3 (availability), SEC-1 | WI-03 | todo |
| WI-03b | Pin Unicode normalization behavior and take x/text 0.44 ([#21](https://github.com/elliott-davis/lightsout/issues/21), supersedes PR #13) | SEC-5, CON-7 | WI-03 | todo |
| WI-04 | Incremental validation, explain, gate registry check, CLI | CON-13, CON-4 | WI-03 | done |
| WI-04a | Incremental scope versus the whole-set compile budget ([#3](https://github.com/elliott-davis/lightsout/issues/3)) | CON-13 (availability) | WI-04 | todo |
| WI-05 | Append-only audit log | NFR-4, RUN-5, AGT-6 | — | done |
| WI-06 | Identities, roles and revision-bound decisions | SEC-10, NFR-5 | WI-05 | done |
| WI-07 | Install config, role profiles and admission | RUN-6, AGT-7, NFR-2, SEC-1, CON-9, CON-5 | WI-03 | done |
| WI-07a | Install validation hardening (forge hosts, floating versions, loopback aliases) ([#4](https://github.com/elliott-davis/lightsout/issues/4)) | SEC-1, AGT-7 | WI-07 | todo |

- **WI-01** `internal/pathglob`: anchored globs (`*`, `?`, `**`), strict syntax, matching, and a conservative
  containment proof that fails closed. See [design/contracts.md](design/contracts.md).
- **WI-02** `internal/contract`: the embedded, versioned v1alpha1 JSON Schema, which rejects unknown fields (so a
  command field fails); hardened YAML parsing; strict decoding; gates identified by producer, workflow, pinned revision
  and check, never by name alone; discovery of `.factory.yaml` at any level (CON-1 coverage).
- **WI-03** The stack of contracts per path and per change (CON-3); merge rules per field (CON-12); lowest-level
  overrides over install defaults (CON-9); gate owner and mandatory/advisory with an unwaivable factory baseline (CON-5);
  path classification as writable, read-only or forbidden (CON-7 data, not Verify); core reviewers that can't be
  removed (AGD-3); sensitive paths that require the security reviewer (SEC-5 data).
  From the WI-01/02 review: deny lists match exactly, after case-folding and NFC normalization, or on any
  ancestor directory. A path that fails `ValidatePath` (including one over 256 segments) is an error, never
  "allowed", and gets a denial test. Re-validate any contract given to the resolver, since `NewSet` accepts
  hand-built ones. Document that `*.pem` is anchored and doesn't match `certs/key.pem`.
- **WI-02a** Found during WI-13. A contract `pin` written as bare digits, or as something YAML reads as a number (`1e5`-style digits), becomes a YAML number, so the schema rejects it. A real all-digit SHA is astronomically rare, but the schema should accept the string form: document "quote the pin" or coerce scalars for pin fields, and add a test.
- **WI-03a** The first WI-03 follow-up, which the user deferred from WI-03 on 2026-11-21. The change-level merge in `Resolve`
  (`mergeObligations`, `mergeOracles`, `mergeRequirements`) re-clones and re-sorts a shared identity's source list on every
  duplicate, and charges only the obligation count. With 1000 contracts sharing 64 gates per stage, and a change touching 969 paths,
  one Resolve takes 30 s to 3.5 min and never fails closed. The cost is quadratic in the number of stacks. Fix: gather each identity's sources
  across stacks and sort and dedupe once, charge Σ len(Sources) plus the final sort, and cache source ranks.
  Add a regression test for the shape and a mutant check. Its verification audits every loop in Compile and Resolve
  for an uncharged cost, not just this one. Security results are correct today; this is an availability issue only.
- **WI-04** Incremental validation of a contract with its ancestors and descendants; an explain command
  that shows each effective value and its source (CON-13); registered-identity and revision check against a consumer-defined registry (CON-4).
  From WI-03: `ValidateChanged` wraps `Policy.validate(dirs)`. The scope is the changed contracts, their dirKey ancestors and descendants, and any directory whose key collides with them (a parent re-pin makes descendants conflict). `Explain` surfaces `AccessSource`, `SensitiveSources`, `LightsOnSources`, `Obligation.Sources` and `Valued.Source`, all of which already exist, and must escape the raw repo path text they carry. `CheckGates` covers the baseline gates too. `buildStacks` sets no problem when a contract over the gate cap lies outside a partial scope: with incremental scopes, always record a problem or fail closed.
- **WI-04a** WI-04 follow-up (availability only). The compile work budget is shared across the whole set. Sibling contracts that each pass a scoped
  `ValidateChanged` can exceed it together, so the merged policy no longer compiles and the factory fails closed for the repo.
  Fix: per-contract budgets, or store the trusted spend with the trust digest and charge the scoped delta. Add a test where the siblings fit
  individually and fail together, and assert both paths agree. Until then, WI-11 runs a full Compile before activation.
- **WI-05** `internal/audit`: an append-only interface with no update or delete, and hash-chained entries. Every entry
  has an actor and a subject (change, issue or install). Agent and factory entries carry the template or build version
  (RUN-5). Every agent tool call, model call and repo write names a change or, before a PR exists, an issue (AGT-6). A
  `link` entry ties a change to the issue it came from. In-memory and file-backed stores first; PostgreSQL arrives with WI-10.
  The chain is unkeyed: a deliberate rewrite or truncation is caught only by `VerifyAgainst` with a checkpoint kept outside the log.
- **WI-06** `internal/authz`: forge identity, role, scope (repo or install) and the exact revision or digest a
  decision binds to. It rechecks at execution against a current role source, and rejects edited, copied, quoted, bot,
  stale, revoked and cross-repo decisions. Every decision, granted or denied, is audited. Negative tests per SEC-11.
  WI-05 already carries the evidence shape (`audit.Decision`, `ActorExternal` for bot and unverified principals); WI-06
  enforces that `Decision.Revision` is an immutable revision or digest.
- **WI-07** `internal/install`: install config with defaults for timers and caps (AGT-5, INT-15, PIP-15, REC-3, COST-2/3/4/7),
  the factory baseline gates (SEC-4 identities) and core reviewers, one pinned runtime, harness and model profile per enabled
  role (RUN-6, AGT-7), and a qualification record check that runs before admission (NFR-2 data). Validation fails any role
  that combines untrusted input, secrets and open egress (SEC-1).
  From WI-06: supply `authz.Config` (`Forge`, `InstallID`, per-operation `Expiry` with none as the default, `DenialAuditTimeout`). Define the install's admin principals by forge and stable ID, never by login, and who may change that list. Decide whether install-config changes go through authz (the PRD names "admin" in SEC-6 but only "Enterprise IT" in the roles table).
  From WI-03: supply `contract.Baseline` (mandatory gates, `Reviewers`, `PRReviewer` distinct from `SecurityReviewer`, `KnownAgents`, `Protected` patterns such as `.github/workflows/**` and `CODEOWNERS`) and `contract.Defaults` (each at least 1). `Compile` validates them, but install-time validation should report errors earlier and more clearly.
  From WI-04: back contract.GateRegistry from install config (registered {producerId, workflowId, workflowRevision, checkId}; no empty fields; 40/64 lowercase hex). Any change to the baseline, defaults, KnownAgents or the registry triggers a full Compile plus CheckGates across every managed repo and reports failures without silently deactivating. Replace the CLI's interim defaults in cmd/factory/contract.go (baseline(), defaults()) with --install so they can't drift.
- **WI-07a** WI-07 follow-up (no critical findings). Forge-host suffix matching (github.com, githubusercontent.com, githubcopilot.com, ghe.com, github.ai, ghcr.io, and forgeHosts with their subdomains); GitHub IP ranges, or a WI-30 note. More floating words (insiders, prerelease, pre, development, devel, unreleased, wip, newest, recent, previous, last, prod, production, live; glued forms like nightly2025; `/` in versions). Model-name false positives (qwen3-next-80b, flux.1-dev, stable-code-3b, …-preview-tts). More loopback aliases (host.containers.internal and similar).

## Phase 2: forge boundary and control-plane state

| WI | Work item | Requirement IDs | Depends on | Status |
| --- | --- | --- | --- | --- |
| WI-08 | Forge interface and in-memory fake | INTG-1 (interface) | WI-06 | done |
| WI-08a | Forge fake: remaining denial tests and fidelity ([#5](https://github.com/elliott-davis/lightsout/issues/5)) | SEC-2, SEC-3, SEC-11 | WI-08 | todo |
| WI-09 | CODEOWNERS ownership resolution | CON-2 (ownership) | WI-08 | done |
| WI-10 | State store and event loop (lands as WI-10a–c, see design/state.md) | NFR-5 (event paths), NFR-4 (durable store) | WI-05, WI-08 | done (WI-10a–c) |
| WI-10a | Store: interfaces, PostgreSQL and in-memory, audit backend, checkpoints | NFR-4, NFR-5 | WI-05, WI-08 | done |
| WI-10b | Webhook ingestion over an OpenAPI-first chi surface | NFR-5 | WI-10a | done |
| WI-10c | Event loop (NFR-5 coverage: the comment-command path; issue, review and check events are re-read placeholders until WI-18/WI-19) | NFR-5 | WI-10b | done (6cd9fce) |
| WI-10d | Store privilege check: exact allowlist, no owning roles ([#6](https://github.com/elliott-davis/lightsout/issues/6)) | NFR-4, NFR-5 | WI-10a | done |
| WI-10e | Store: default-ACL check refuses a harmless global function default ([#16](https://github.com/elliott-davis/lightsout/issues/16)) | NFR-4 | WI-10d | todo |
| WI-10f | Webhook ingestion: per-source limits for unauthenticated connections ([#17](https://github.com/elliott-davis/lightsout/issues/17)) | NFR-5, SEC-1 | WI-10b | todo |
| WI-10g | Loop: reconcile a hint lost to a header-swapped replay ([#24](https://github.com/elliott-davis/lightsout/issues/24)) | NFR-5 | WI-10c, WI-12b | todo |
| WI-10h | Loop: refuse decisions from comments posted through an app ([#27](https://github.com/elliott-davis/lightsout/issues/27)) | SEC-10 | WI-10c, WI-12a | done (7c3fefd; the review-evidence half is a WI-18 note) |
| WI-10i | Loop: role-less commenters can starve approvals via the deferral queue; slot memory and attempt accounting ([#29](https://github.com/elliott-davis/lightsout/issues/29)) | NFR-5, SEC-10 | WI-10c | todo |
| WI-11 | Contract activation and protected policy path | CON-2, CON-6, CON-10 (review path) | WI-04, WI-06, WI-09, WI-10 | done (7c3fefd) |
| WI-11b | Activation: merge wiring, production gate evidence, abandoned and aged approvals ([#30](https://github.com/elliott-davis/lightsout/issues/30)) | CON-2, CON-6 | WI-11, WI-18 | todo |
| WI-11c | Activation: revalidate every managed repo on an install change, install generation fence ([#31](https://github.com/elliott-davis/lightsout/issues/31)) | CON-2, CON-4 | WI-11 | todo |
| WI-11d | Activation: a concurrent duplicate delivery can fail with stale-base on PostgreSQL ([#82](https://github.com/elliott-davis/lightsout/issues/82)) | CON-6, CON-2, NFR-5 | WI-11 | done (cf7e1be) |
| WI-11e | Activation: enforce the lock order (change row, repo row, audit head) with a comment or PostgreSQL test ([#140](https://github.com/elliott-davis/lightsout/issues/140)) | CON-6, NFR-5 | WI-11d | todo |
| WI-11f | Activation: the already-activated no-op must check the observed merge commit ([#141](https://github.com/elliott-davis/lightsout/issues/141)) | CON-2, CON-6, SEC-11 | WI-11d | todo |
| WI-12 | GitHub adapter (lands as WI-12a–c, see design/github.md) | INTG-1 | WI-08 | in progress |
| WI-12a | Forge contract fixes, App auth, client and read interfaces | INTG-1 | WI-08 | done (cf69d63) |
| WI-12d | GitHub adapter: mid-list pagination deletions, bypass types that keep EnforceAdmins ([#28](https://github.com/elliott-davis/lightsout/issues/28)) | SEC-10, SEC-2 | WI-12a | todo |
| WI-12e | GitHub adapter: report content-driven size limits as ErrTooLarge, truncated Commits as non-empty; label pre-planning intake refusals ([#32](https://github.com/elliott-davis/lightsout/issues/32)) | NFR-5, SEC-10 | WI-12a, WI-11 | todo |
| WI-12f | GitHub adapter: cache trees per commit, budget tree-walk requests, over-bound walk is ErrTooLarge ([#36](https://github.com/elliott-davis/lightsout/issues/36)) | SEC-1 | WI-12a | todo |
| WI-12b | Write interfaces, `factory serve` wiring and publishing the activation plan ([#22](https://github.com/elliott-davis/lightsout/issues/22)) | INTG-1 | WI-12a, WI-10c | done (edd3556; INTG-1 partial) |
| WI-12g | GitHub adapter: MergeQueue. Acceptance from [#22](https://github.com/elliott-davis/lightsout/issues/22): a stale enqueue changes nothing ([#37](https://github.com/elliott-davis/lightsout/issues/37)) | INTG-1 | WI-12b | todo |
| WI-12h | GitHub adapter: BranchPusher. Acceptance from [#22](https://github.com/elliott-davis/lightsout/issues/22): one winner when two pushes race, and executable mode survives a readback ([#38](https://github.com/elliott-davis/lightsout/issues/38)) | INTG-1 | WI-12b | todo |
| WI-12i | GitHub adapter: oracle harness public key and `lightsout-oracle-report` / `.sig` artifact reads, which need a forge artifact-read interface ([#39](https://github.com/elliott-davis/lightsout/issues/39)) | INTG-1 | WI-12b, WI-16 | todo |
| WI-12j | GitHub adapter: IssueWriter proper: keyed CreateIssue, UpdateIssueBody, SetIssueType, AddSubIssue, the idempotency marker and the `forge.IssueWriter` assertion ([#40](https://github.com/elliott-davis/lightsout/issues/40)) | INTG-1 | WI-12b | todo |
| WI-12k | Serve: credential origin (https, exact API host and port) and a webhook secret minimum length ([#41](https://github.com/elliott-davis/lightsout/issues/41)) | SEC-1, INTG-1 | WI-12b | todo |
| WI-12l | Serve: load the install at the pinned revision, and tie `--store memory` to a dev mode ([#42](https://github.com/elliott-davis/lightsout/issues/42)) | NFR-4, NFR-5, SEC-10 | WI-12b | todo |
| WI-12m | Audit checkpoints: single-writer lock, missing checkpoint at seq 0, pgstore context sentinels ([#43](https://github.com/elliott-davis/lightsout/issues/43)) | NFR-4, SEC-1 | WI-12b | todo |
| WI-12n | GitHub adapter: exact-grant token mint on user-owned repositories (check early in WI-12c) ([#44](https://github.com/elliott-davis/lightsout/issues/44)) | INTG-1, SEC-3 | WI-12b | todo |
| WI-12o | GitHub adapter: verify GitHub's replies to check, label and comment writes ([#45](https://github.com/elliott-davis/lightsout/issues/45)) | INTG-1, SEC-11 | WI-12b | todo |
| WI-12p | GitHub adapter: App-JWT client response cap and a GHES `/api/v3/` serve test ([#46](https://github.com/elliott-davis/lightsout/issues/46)) | INTG-1, SEC-1, NFR-2 | WI-12b | todo |
| WI-12q | Activation plan check: distinct path rendering, no approval command for hidden paths, never a required check (before WI-18's PublishPlan call site) ([#47](https://github.com/elliott-davis/lightsout/issues/47)) | CON-2, PIP-2, SEC-11 | WI-12b | todo |
| WI-12r | Bounded `switches.CheckOutput` rendering and unused `markdown` exports ([#48](https://github.com/elliott-davis/lightsout/issues/48)) | FLG-2, INTG-1 | WI-12b | todo |
| WI-12c | Recorded-fixture conformance harness and recorder ([#23](https://github.com/elliott-davis/lightsout/issues/23)) | INTG-1 | WI-12b, WI-12g, WI-12h, WI-12j | todo |

- **WI-08** `internal/forge`: issues and comments with authenticated authors and edit state; issue types and
  `type:` labels; sub-issues; content and tree at a revision; check runs with producer and workflow identity; merge
  queue groups; and branch push scoped to one identity. The fake is the test double for everything below.
  Includes a read-only `fs.FS` over a git tree at a commit, which is the only input `contract.Load` may be given in
  production. Adapters must `url.PathEscape` gate identity values (`workflowId`, `checkId`) when building API paths.
- **WI-08a** WI-08 follow-up: forge fake gaps left after three fix rounds, found by the final verification.
  - **TOCTOU denial tests.** The re-plan after `Deny` (push.go) has no deterministic denial test. Add these cases:
    - Deny reassigns or revokes the change: ErrForbidden, ref unchanged.
    - Deny pushes on the same pusher: the outer push gets ErrConflict.
    - Deny re-bases to a different diff: ErrConflict.
  - **Pin these with tests that kill mutants:**
    - the RecordMerge member-index check, using stacked PRs;
    - the RecordMerge no-op clause;
    - mode-only diffs on workflow and denied paths;
    - `WorkflowRepo` in supersession;
    - deleting the ejected member's queue ref.
  - **Fidelity of RecordMerge outside a group.** Refuse drafts, octopus merges and another group's candidate, or mark every PR whose head landed as merged.
  - **Fidelity of AddCheckRun.** Reject a conclusion unless the status is completed, and reject an unknown head SHA.
  - **Symlinked .github.** Refuse a symlink or gitlink at a proper prefix of a workflow or denied path (`.github`, `.github/actions`).
  From WI-13: the fake lists only records whose CandidateSHA is bound, and supersedes only when the attempt parses and the producer and workflow match, so a newer unbound attempt can drop out and let an older success pass (impossible on real GitHub). Supersede on (RunID, JobKey) alone, with a fake-forge test.
- **WI-09** Parse CODEOWNERS (gitignore semantics) at a trusted revision and resolve each path's current owners.
  From WI-06: implement the owner roles of `authz.RoleSource` (`path-owner`, `code-owner`, `contract-owner`). Resolve by forge and stable ID, mapping the ID to its current login and team membership at execution time with no cache. Return true only when the principal owns every path in `Target.Paths`, and deny on any lookup error. Define how code-owner and contract-owner differ. Negative tests: a renamed login, a recycled login, and a team removal between decision and execution.
  From WI-08: use IdentityReader live with no cache. Read CODEOWNERS only via TreeReader.Tree at a full SHA. A symlinked CODEOWNERS (ErrSymlink) denies. A revoked actor (ErrNotFound) denies.
- **WI-10** PostgreSQL-backed state for issues, changes, features and trains; idempotent webhook ingestion with
  signature checks; one authorization path for issue events, checks, callbacks, API and admin actions (NFR-5).
  The PostgreSQL audit backend implements `audit.Backend` and serializes head selection and insert in the transaction
  that records the state change. Persist audit head checkpoints outside the log's storage and run `VerifyAgainst` at startup.
  The first HTTP surface: write its OpenAPI document first and serve it with chi (AGENTS.md, API first). Generate
  types and handler interfaces with oapi-codegen's chi strict-server output (tool pinned in `tools/go.mod`, plus its
  runtime module); justify both in the PR description.
  From WI-06 (see docs/design/authz.md, "Caller contract" and "Notes for WI-10"):
  - Route human decisions from `issue-comment`, `review`, `api` and `admin-cli` only through `Authorize`. Checks and callbacks use service identities (WI-30).
  - Set `Authenticated` only after the signature or credential check. Set `IntegrityOriginal` only after re-reading the forge's edit state at execution time.
  - Implement `authz.Tx`: `Consume` is a unique index that is never purged, and the grant append and the caller's state change share one transaction.
  - Act only through a compare-and-swap on `Grant.Target.Revision`.
  - Serialize the denial auditor's chain with the transactional one, or keep them on separate chains.
  - Rate-limit before `Authorize`, and never echo `DeniedError.Reason` back to the caller.
  From WI-08: map GetComment/GetReview re-reads to Integrity at execution time. EditUnknown, edited and deleted all deny. Check that Comment.Repo/Issue match the subject. Key issues by NodeID. ErrIncomplete and RateLimitError mean block and retry, never a partial result.
  From WI-07: implement install activation. It needs `quorum` granted OpActivateInstall decisions from distinct principals, taken only from the active revision's RoleSource, and consumed together with a compare-and-swap of the active generation in one transaction. Target.Revision = install.ActivationRevision(installID, activeGeneration, candidateCommit). Bootstrap happens once; refuse a second. Read the install config only via install.Load at a full SHA, refuse an empty InstallRevision on any production path, and store the install revision with every decision and evidence row. The quorum helper counts distinct principals, never grants; authz.Grant has no Principal field, so carry it alongside. Denial tests: the same approver twice; a member only of the candidate revision; a bot.
  From WI-15: review.Evaluate fails closed on any signed record inconsistent with the snapshot, but can't detect a record deleted outright or one whose signature was corrupted. Build the review snapshot from audited store records with a completeness proof (a per-change chain or sequence range), and set Snapshot.Complete only when that proof checks.
  WI-10a (the store) is done; WI-10d ([#6](https://github.com/elliott-davis/lightsout/issues/6)) closes its two open HIGH findings in the startup privilege check and must land before WI-10c serves real traffic. CI runs the PostgreSQL tests in the `postgres` job (`make test-postgres`); making it a required check is [#12](https://github.com/elliott-davis/lightsout/issues/12). Decided 2026-11-22: a `main` ruleset with an admin bypass requires `lint`, `test`, `postgres`, `actionlint` and `dco` from GitHub Actions, plus signed commits. `vuln` is not required. The owner applies the setting. Follow-up: `internal/store/pgstore/testdata/schema.golden` is generated on PostgreSQL 16 and v1 supports only that major version. Supporting another needs a regenerated golden and its own CI job (a CI change, so a human decision).
  WI-10c (serving WI-10b's handler): mount it under an `http.Server` with `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout` and `MaxHeaderBytes` set, because the handler bounds body size and concurrency but not slow clients. `/readyz` must be cheap or cached, since it is unauthenticated. The loop must also scope-check every object it re-reads from a webhook hint (docs/design/state.md, "HTTP surface (WI-10b)").
  From WI-10b, for WI-10c:
  - Coalesce work per subject, so a deduplicated delivery (receipts are keyed by body digest) never loses a re-read that is still needed.
  - Never widen scope from `repository_ids`, `added_repository_ids` or any other repository ID in a hint. Scope comes only from the install config.
  - The `Scope` implementation must treat repository ID "" as installation-only and never match a repository-level entry. Give it a test.
  - `organization` and `github_app_authorization` revocations are not hinted, so SEC-10 re-checks at execution time are required.
  - The unsigned event header picks the parser, so a replayed body can at most create a spurious re-read hint.
  From WI-23: persist switches.Record keyed by (repo, key). Write FirstSeenRevision and FirstSeenAt once, when Compare first reports the key as New at a merged revision. Take Default from Switch.Status() at the latest trusted revision. Keep Qualification as append-only, audited transitions written in the same transaction as the Acceptance or Union state change. Store Owner by stable ID, never from flag metadata. Tests: re-detecting a key must not reset FirstSeenAt; a key removed and then re-added must be decided explicitly.
  From WI-36 (07fa89b, WI-36a [#121](https://github.com/elliott-davis/lightsout/issues/121)): runtime install-config activation must replace serve's `staticInstall`, which keeps a removed admin's halt and resume rights until restart (`serve-static-install`).
- **WI-11** Activation of a contract revision requires approval of that exact revision by a current owner,
  under the previously trusted ownership and gate rules. A product change can never supply the policy that
  authorizes it (CON-2). Protected paths (contracts, CI definitions, CODEOWNERS) fail a product PR, and a protected
  proposal is evaluated under the current trusted policy (CON-6). An onboarder draft goes through the same path (CON-10).
  Protected-path matching case-folds, so a product PR can't add `x/.Factory.yaml`. That would fail every later
  contract load closed.
  From WI-06: use `authz.OpActivateContract` with `Target.Revision` set to the contract proposal revision and `Paths` set to the area. Require one grant per affected owner area under the previously trusted CODEOWNERS. Test that a proposal whose own CODEOWNERS edit would make the approver an owner is denied.
  From WI-03: protected-path classification already exists (`PathPolicy.Protected`; contract files and `Baseline.Protected` are always Forbidden). Reuse it; don't build a second matcher. Bind activation to `Effective.Revision`.
  From WI-04: validate a contract proposal with ValidateChanged plus the registry in one call, bound to the proposal revision. Derive changedDirs from the forge diff between the trusted and proposal revisions, never from the PR text: added, edited, deleted and renamed contracts, both sides of a rename. Pass dirs, not file paths. Misnamed, case-variant and symlinked contract files block. Assert the diff covers every contract file that differs. Store Scope.Checked and the registry answers with the activation decision for audit. derive Changed by comparing each contract file's digest against the trusted set, not only from the forge file list, which can be truncated. Include the old path of every rename. Always run a full Compile (about 2 s worst case) before activating anything. Incremental validation is for PR feedback only (WI-04a).
  From WI-09: build the owner RoleSource from codeowners.Load at the previously trusted base SHA, never the proposal head. Take that SHA from the protected default ref, never from the PR payload's base (GitHub serves fork commits by SHA). A Load error (ParseError, ErrSymlink, ErrTooLarge, ErrIncomplete) denies; never fall back. Record File.Revision() and File.Path() in the activation audit. RoleContractOwner checks the contract file paths being activated, which matches what GitHub's own code-owner review enforces (authz.md). Use one Target per owner area. Tests: a proposal that edits or adds .github/CODEOWNERS to make the approver an owner is denied; a repo A RoleSource never authorizes in repo B.
  From WI-07: activating a new install revision runs a full Compile plus CheckGates across every managed repo and reports failures without deactivating anything. Bind contract activation evidence to Effective.Revision plus Effective.InstallRevision.
  From WI-16: call `oracle.ValidateManifest` on every `darkMergeOracle.caseManifest` at activation, reading the file at the proposal revision and checking its SHA-256 against the pin. An oversized case matrix (over 4096 observations) or a boundary set that differs from the declared observables fails activation before CI runs.
  Landed as designed in [design/activation.md](design/activation.md): approvals are pending comment IDs authorized together at execution (`authz.AuthorizeAll`), and a policy activates only when its approved head is observed merged on the default branch. The active policy pointer is the store row of kind `repo`.
  From WI-18 (7bc542a, WI-18l [#132](https://github.com/elliott-davis/lightsout/issues/132)): Verify skips protected proposals entirely (`ProposalSource`; no check, no label, no SEC-4 scans), so they cannot merge through the queue and a later member waits on `earlier-member-unpublished`. WI-11b owns their merge path: `activation.Approve`/`Observe` for proposals and the SEC-4 scans on them.
  From WI-11d (cf7e1be, WI-11f [#141](https://github.com/elliott-davis/lightsout/issues/141)): WI-11b's merge wiring must surface a merge claim for an already-activated PR whose MergedCommit differs from the repo row's CurrentRevision as a `*BlockedError` (`activated-noop-ignores-merged-commit`). Any new transaction that locks the repo row must follow the lock order in design/activation.md: change row, then repo row, then audit head (WI-11e [#140](https://github.com/elliott-davis/lightsout/issues/140)).
  From WI-18a: the `activation.PublishPlan` call site moves to WI-11b, after WI-12q ([#47](https://github.com/elliott-davis/lightsout/issues/47)), with the production `GateEvidence`. serve's `refusedProposalGates` (`cmd/factory/verify.go`) is the placeholder.
- **WI-12** `internal/forge/github`: go-github implementation of WI-08, GitHub App auth, issue types, Checks
  publishing and the merge queue. Contract tests run the same suite against the fake and against recorded fixtures.
  From WI-16: register the oracle harness's Ed25519 public key at install, scoped to one repo and one oracle (`oracle.HarnessKey`), and expose it as `oracle.Input.HarnessKeys`; call `oracle.ValidHarnessKey` at registration to refuse small-order keys; the harness private key must never enter either sandbox or any step of the oracle job that runs candidate code. The harness uploads `lightsout-oracle-report` and `lightsout-oracle-report.sig` (`oracle.SignReport`).
  From WI-08: implement forgetest.Harness over recorded fixtures. Tests: url.PathEscape of identity values; an invalid tree name means Tree errors; modes 120000/160000; Compare at or beyond 300 files (the compare route's limit; 3000 is the single-commit route's) and truncated trees are recovered or give ErrIncomplete. JobExecution.Provenance is Complete only when every field, including reusable-workflow repo/commit, came from the API.
  From WI-09: verify CODEOWNERS wildcard-last-segment descent (`*.js` vs `lib.js/x.ts`), inline `# comment` among owners, and unknown-owner lines against recorded GitHub behavior. IsTeamMember maps GitHub's `state: pending` to false (active membership only).
  From WI-13:
    - **Callee identity.** Fill JobExecution's WorkflowRepo (stable repo ID), WorkflowPath and WorkflowCommit with the executed (callee) workflow. Bind job_workflow_ref and job_workflow_sha to the specific job, for example through job-scoped OIDC claims joined by check-run ID; if that fails, Provenance is Incomplete.
    - **Caller binding.** Either add the caller's repo, path and commit plus an inputs digest, or allow only org-required, input-free reusable workflows as gates and reject other reusable gates at registration.
    - **Registration rules, at the pinned commit:** fixed, unique rendered names; no `if:` on gate-defining work; no continue-on-error. Resolve a numeric workflowId to `<repo-id>:<path>`, or reject it.
    - **Conclusions.** Map stale, action_required and startup_failure to a completed non-success value, never ConclusionNone. ListJobExecutions lists Actions jobs only. Set SupersededBy on every older attempt.
    - **Conformance:** an incomplete record's RunAttempt equals its run's attempt (gate's older-records skip relies on it). Fixtures: matrix names, a single-leg rerun, a reusable callee, a skipped job with started_at set, and the twin-ambiguity cases through the fake.
  From WI-12b (#22): WI-12g and WI-12h carry the acceptance items WI-12b left untested: one winner when two pushes race, executable mode surviving a readback, and a stale enqueue changing nothing.
  From WI-12b (edd3556): WI-12b is a slice of INTG-1, not its completion; the rest is WI-12g–j, WI-12c, WI-17/18 and WI-19. Follow-ups WI-12k–r (#41–#48) cover: credential-origin and webhook-secret hardening (`credential-origin-exact-port`, `github-url-https`, `webhook-secret-min-length`); install provenance and the memory-store guard (`install-revision-provenance`, `memory-store-dev-guard`); checkpoint and pgstore startup (`checkpoint-dir-exclusive-lock`, `checkpoint-required-at-seq-zero`, `pgstore-conn-error-ctx-sentinel`); the user-account token mint (`token-org-grant-user-account`); write-reply verification (`check-output-body-equality`, `remove-label-labels-array-present`, `update-check-run-expected-head`); App-JWT cap and GHES (`appauth-response-cap`, `ghes-serve-test`); the plan check (`plan-check-path-truncation`, `neutral-check-never-required`); and hygiene (`switches-render-bounded-alloc`, `markdown-unused-exports`). WI-12c: run the live user-owned-repository check (WI-12n) first, since it may block the WI-40 sandbox; once fixtures record GitHub's echo of check output and comment bodies, do WI-12o.
  From WI-18a: `MergeGroups` and `ObservedMerges` landed in WI-18a (GraphQL, `internal/forge/github/queue.go`). WI-12g keeps `Enqueue`, `Dequeue`, `QueueEntries` and the contents write spec.
  From WI-19 (d78bdf5; docs/design/intake.md): WI-12j supplies `forge.Issue.ContentVersion` (for example from the last body edit time and title rename events) so a reverted edit still withdraws a proposal, and settles the intake contract in WI-19g (#60): a read-after-write-consistent negative `FindIssueByKey` (or an "unknown" result), an adapter-written marker that escaped text cannot produce, `AddSubIssue` with `replaceParent=false` and a conflict result, a parent compared by node ID, a type fallback that touches only the three classification labels plus a clear-type operation, and `forge.Issue.ViaApp` from `performed_via_github_app` (WI-19b, #55). Map permanent `AddSubIssue` errors distinctly (WI-19d, #57).
  From WI-23: publish the switches.Render output as App check output, within the Checks output size limit (with an "N more" line). Add fixtures that prove escaped `@`, `::` and `#` produce no mention and no annotation.

## Phase 3: Verify

| WI | Work item | Requirement IDs | Depends on | Status |
| --- | --- | --- | --- | --- |
| WI-13 | Gate-of-record evaluation | PIP-2, CON-4 (execution match), SEC-11 (foreign check) | WI-03, WI-08 | done |
| WI-13a | Gate registration rules and caller binding for reusable workflows ([#26](https://github.com/elliott-davis/lightsout/issues/26)) | PIP-2, SEC-11 | WI-13, WI-12a | todo |
| WI-14 | Path, protected-path and PR shape gates | CON-7, CON-6, INT-18, INT-19 | WI-11 | done (eb966e7) |
| WI-14a | Shape: trusted generator mapping for "generated output rides with its source" ([#33](https://github.com/elliott-davis/lightsout/issues/33)) | INT-18 | WI-14 | todo |
| WI-14b | Verify: submodules (gitlinks, .gitmodules) added by an agent change are a dependency change ([#34](https://github.com/elliott-davis/lightsout/issues/34)) | SEC-4, PIP-9 | WI-14, WI-17 | todo |
| WI-14c | Protect `.gitattributes` by default: planted generated evidence and checkout filters ([#35](https://github.com/elliott-davis/lightsout/issues/35)) | CON-6, INT-19, SEC-1 | WI-14 | todo |
| WI-15 | Review policy and evidence rule | AGT-3, AGT-4, AGT-5, SEC-5, AGD-3, CON-8, INT-20 | WI-03, WI-06 | done |
| WI-15a | Review evidence: dismissals and cross-claim confirmations ([#7](https://github.com/elliott-davis/lightsout/issues/7)) | AGT-4, SEC-11 | WI-15 | todo |
| WI-16 | Dark-merge oracle evaluation | PIP-13, PIP-4, INT-10 (comparison) | WI-13 | done |
| WI-16a | Oracle: exercise the call-site fallback on first introduction ([#14](https://github.com/elliott-davis/lightsout/issues/14)) | PIP-13 | WI-16 | todo |
| WI-16b | Oracle: contract-pinned allowed nondeterminism ([#15](https://github.com/elliott-davis/lightsout/issues/15)) | PIP-13 | WI-16 | deferred: post-v1 unless WI-38 needs it |
| WI-17 | Non-switchable changes | PIP-9 | WI-14, WI-15 | done (6770192) |
| WI-17a | Nonswitch input checks: expand record revisions, foreign oracle results, contract train scope, gate pass shape, canonical UTF-8 ([#49](https://github.com/elliott-davis/lightsout/issues/49)) | PIP-9, NFR-4, SEC-11 | WI-17 | todo |
| WI-17b | Isolation attestation: a producing review procedure, authentication and merge-base binding (before WI-18 relies on declared changes) ([#50](https://github.com/elliott-davis/lightsout/issues/50)) | PIP-9, INT-18, SEC-11 | WI-17 | todo |
| WI-17c | Detection for schema, data, proto, api and configuration, the migration phase and changed-path membership ([#51](https://github.com/elliott-davis/lightsout/issues/51)) | PIP-9, SEC-4 | WI-17, WI-14b | todo |
| WI-17d | Bind gate, oracle and nonswitch decisions to one path set and the current release defaults ([#52](https://github.com/elliott-davis/lightsout/issues/52)) | PIP-9, PIP-13, PIP-2 | WI-17 | todo |
| WI-17e | Declaration semantics: user decisions on oracle differences and empty callers; pattern breadth and undeclared coverage ([#53](https://github.com/elliott-davis/lightsout/issues/53)) | PIP-9, PIP-13, INT-18 | WI-17 | todo |
| WI-18 | Verify orchestrator and merge. PIP-2, SEC-2, SEC-4 and NFR-6 are built but not wired: nothing passes in production until WI-18a (serve wiring, with the `RevokeHalted` task) and WI-18b (reviews); WI-18a, with `RevokeHalted`, is a hard prerequisite of WI-18b | PIP-1, PIP-2, SEC-2, SEC-4, NFR-6 | WI-13–WI-17, WI-10 | done (7bc542a) |
| WI-18a | Wire Verify into serve: subjects, the auditor App, queue reads, ruleset events and the `RevokeHalted` task; change verbs wait on WI-36c, and proposal gate evidence is WI-11b ([#133](https://github.com/elliott-davis/lightsout/issues/133)) | PIP-2, SEC-2, SEC-6 | WI-18 | todo |
| WI-18b | Review dispatch and review evidence, oracle and non-switchable sources and install fields for Verify ([#134](https://github.com/elliott-davis/lightsout/issues/134)) | AGT-3, PIP-2, PIP-9 | WI-18a, WI-18m, WI-18s (hard prerequisite) | todo |
| WI-18f | Draft pull request in an active group is not revoked ([#126](https://github.com/elliott-davis/lightsout/issues/126)) | PIP-2, SEC-2 | WI-18 | todo |
| WI-18g | Approvals are planned only for members of an active group ([#127](https://github.com/elliott-davis/lightsout/issues/127)) | CON-8 | WI-18 | todo |
| WI-18h | Verdict output shows no switch table ([#128](https://github.com/elliott-davis/lightsout/issues/128)) | PIP-1, FLG-2 | WI-18 | todo |
| WI-18i | Self-approval policy for code owners (owner decision: a native review rule or an opt-in four-eyes setting) ([#129](https://github.com/elliott-davis/lightsout/issues/129)) | CON-8, SEC-10 | WI-18 | todo |
| WI-18j | Ruleset and branch protection events are not routed to the verify subject (owned by WI-18a) ([#130](https://github.com/elliott-davis/lightsout/issues/130)) | SEC-2, PIP-2 | WI-18 | done (folded into WI-18a) |
| WI-18k | Guard that the baseline gates carry the SEC-4 scan purposes ([#131](https://github.com/elliott-davis/lightsout/issues/131)) | SEC-4 | WI-18 | todo |
| WI-18l | Contract proposals skip the SEC-4 scans (owned by WI-11b) ([#132](https://github.com/elliott-davis/lightsout/issues/132)) | SEC-4, CON-6 | WI-18 | todo |
| WI-18m | Install rules and admission check hardening: a foreign-App verify pin, non-queue branches, the admission window, classic bypass users ([#135](https://github.com/elliott-davis/lightsout/issues/135)). WI-18a makes the admission 'Admitted' success live in serve on every eligible PR head. GitHub required checks match by name, App and SHA, not branch, so until WI-18m an install must not require `lightsout/verify` on any branch or ruleset other than the queue-protected default branch. WI-18m is a hard prerequisite of WI-18b | SEC-2 | WI-18 | todo |
| WI-18n | Approval binding and approval liveness fixes left at the round cap ([#136](https://github.com/elliott-davis/lightsout/issues/136)) | CON-8, SEC-10 | WI-18 | todo |
| WI-18o | Verdict fidelity and liveness fixes left at the round cap ([#137](https://github.com/elliott-davis/lightsout/issues/137)) | PIP-1, PIP-2 | WI-18 | todo |
| WI-18p | SEC-11 denial tests for foreign verify runs and consumed approvals; stale switches.md decision text ([#138](https://github.com/elliott-davis/lightsout/issues/138)) | SEC-11, FLG-2 | WI-18 | todo |
| WI-18q | PIP-1 partial and the SEC-4 critical-CVE reading (user question) ([#139](https://github.com/elliott-davis/lightsout/issues/139)) | PIP-1, SEC-4 | WI-18 | todo |
| WI-18r | Ruleset auditor custody: mint per read or revoke after use, audit each mint, isolate the key in a GET-only sidecar, out-of-band alert on ruleset changes ([#142](https://github.com/elliott-davis/lightsout/issues/142)) | SEC-2 | WI-18a | todo |
| WI-18s | ObservedMerges window: detect overflow against the last pass (or walk default-branch history) and fail closed. The window can be steered: anyone who can comment on or label a merged PR bumps its `updatedAt` (on a public repo, any user), and the halt deferral of verify subjects widens the time available. Fix direction: fetch `updatedAt` and `pageInfo.hasNextPage`, and return `ErrIncomplete` when a full page's oldest `updatedAt` is after the previous pass's `read_at` ([#143](https://github.com/elliott-davis/lightsout/issues/143)). Consequence until then: a member kept in `left` whose merge falls out of the window is classified as ejected, not as a breach | SEC-2 | WI-18a | todo |
| WI-18t | Org-level repository_ruleset events: fan out to every scoped repository's verify subject ([#144](https://github.com/elliott-davis/lightsout/issues/144)) | SEC-2, PIP-2 | WI-18a | todo |
| WI-18u | Owner decision: does a halt dequeue PRs in GitHub's merge queue, and is the one-tick post-halt merge window acceptable under SEC-6 (`halt-dequeue-window`, merge-fence-wi18) ([#145](https://github.com/elliott-davis/lightsout/issues/145)) | SEC-6 | WI-18a | todo |
| WI-40 | Dev sandbox: drive `factory serve` from a disposable GitHub repo | — (contributor tooling; exercises PIP-1, INTG-1) | WI-12b, WI-18 | todo |

- **WI-13** Every mandatory gate needs an execution record with its trusted producer, workflow identity, pinned
  revision, job identity, merge-group SHA, actual execution and explicit success. Skipped, neutral, missing, stale,
  foreign and same-name results block. A new queue head invalidates earlier results.
  From WI-03: treat `Effective.Conflicts` as a block, bind results to `Effective.Revision`, and treat `Obligation.Owner == factory` as unwaivable.
  From WI-08: evidence comes only from ListJobExecutions at the merge-group CandidateSHA. Block on: incomplete provenance, SupersededBy, a mismatched producer/workflow/commit/job key, Event != merge_group, or a non-success conclusion. A new candidate after an eject has no evidence.
- **WI-14** A change outside writable paths fails unless it touches only read-only paths and a path owner approves (CON-7).
  A change that mixes writable and read-only paths fails.
  A product PR that touches a protected path fails (CON-6). Shape rules fail with their gate ID (INT-18). The soft
  review budget counts hand-written lines only, and detects generated files from linguist attributes, DO NOT EDIT
  headers and contract paths, and compares the total against the smallest budget that applies (INT-19). The shape
  rules don't trust contract-declared `generated` paths alone.
  From WI-03: `Effective` has no change-level verdict. Build "all writable, or all read-only plus owner approval; mixed fails" from `Paths[i].Access`. Uncovered, Protected, `ErrInvalidPath` and `ErrTooComplex` all fail. Use the smallest `ReviewBudgetLines` across paths. `Generated` is an override, so never trust it alone. Escape raw path text in any output.
  From WI-09: CON-7 path exceptions pass Paths = exactly the read-only paths touched, with CODEOWNERS at the trusted base. A CODEOWNERS Load error is a failed gate with its own ID. A product PR that adds, modifies, deletes or symlinks any codeowners.Locations() path, or a case or normalization variant of one, fails as protected (CON-6).
  From WI-11: read contracts and CODEOWNERS at the active policy revision (the `repo` row's CurrentRevision; none means generation 0, so use the install baseline only) and classify every Path and PreviousPath in one `Policy.Resolve`. A factory product change that touches any protected path fails. `contract.Load` now refuses `.factory.yml` and every folded variant of the contract name (`contract.IsContractFileName`), so a product PR adding one must fail here, or every later load in that repo fails closed.
- **WI-14b** From WI-17: fill `nonswitch` `Detection`, including dependency findings for gitlinks and `.gitmodules`, bound to the candidate SHA. Define whether a finding must be on a changed path (WI-17c).
- **WI-15** Reviewer context excludes coder reasoning and holdouts (AGT-3). Provisional blocks carry location,
  invariant, consequence and verification plan, with confirmation or dismissal on evidence (AGT-4, P4). A round cap
  escalates to an owner (AGT-5). Sensitive paths need security signoff (SEC-5). Lights-on needs current owner
  approval of the exact change, impact and recovery plan (CON-8). A split request becomes a replan request (INT-20).
  From WI-03: when `SecuritySignoffRequired` is set, require explicit approval from `Effective.SecurityReviewer`. Every change needs both core reviewers plus the specialists from each stack (`Effective.Stacks[i].Reviewers`).
- **WI-15a** WI-15 follow-up (low; from the final security verification). (1) A key-verified, bound dismissal for an unknown claim is only rejected; make it inconsistent-evidence, as for confirmations, since its signed ClaimRef proves the claim existed (exploiting it needs a record deletion, which is WI-10's to prevent). (2) A verifier assigned to C1 who confirms naming C2 counts only against C1; also count it against the named claim when that claim is known.
- **WI-16** Compare baseline and merge-group candidate on responses, reads, writes, events and queued jobs. Dark
  features and Tasks require equivalence (PIP-4). An authorized Fix permits only its delta (INT-10). Record both
  SHAs, configs, the oracle revision and the result.
  Decided 2026-11-22 ([#15](https://github.com/elliott-davis/lightsout/issues/15)): exact-only comparison is acceptable for v1. Allowed nondeterminism is pinned through the oracle revision, since the trusted harness normalizes. WI-16b is post-v1 unless WI-38 needs it.
  From WI-23: take the first-introduced switches from switches.Compare(baselineSet, candidateSet).New, detected at the exact SHAs. Run the candidate with each of them explicitly off through a flagd override, and record the override values. Refuse on verdict error, or when any status is not default-off.
- **WI-17** Declared effects, affected callers, rollout order, recovery steps and owner approval of the exact revision.
  An errant flag-off side effect blocks. Expand and contract run as separate trains.
  From WI-15:
    - Build the approval with `review.ApprovalManifest` (internal/review/canon.go); don't define a second encoding.
    - Set `Snapshot.NonSwitchable` for every declared non-switchable change, even when LightsOn is false. It wins over LightsOn.
    - Bump `Generation` on every edit to impact, recovery, callers or rollout order, including an edit that is later restored. Never reuse a generation. ImpactRevision and RecoveryRevision are digests of the recorded effects and steps. Include the old paths of renames in OwnerAreas.
    - Still owned here: independent mandatory gate results, errant flag-off side effects (WI-16), isolation under INT-18 (WI-14), expand and contract trains, and "missing evidence requires coverage or replanning". Open decision: whether PIP-9 approvals need their own authz operation.
  From WI-16: `oracle.Evaluate` reports an errant flag-off side effect as a `difference` on the affected boundary (for example `queued-jobs`). WI-17 consumes that for non-switchable changes; it never downgrades it.
  From WI-14: build `shape.PlanItem.NonSwitchable` from the approved declaration. `factory/shape-non-switchable` checks only that every changed path matches the declared patterns, so the declaration's patterns need owner approval (a `**` declaration isolates nothing). Isolating two logical changes inside one file is this item's evidence and WI-18's enforcement.
  From WI-17 (6770192; docs/design/nonswitch.md): follow-ups WI-17a–e (#49–#53) cover: evaluator input checks (`expand-record-revisions-unchecked`, `oracle-zero-contract-foreign-results`, `contract-train-outside-contract-phase`, `gate-pass-invariants`, `gate-ref-match-quadratic`, `canonical-utf8-collision`, `round-named-test-file`); the isolation attestation (`isolation-attestation-producer`, `isolation-attestation-auth`, `isolation-merge-base-binding`); detection (`category-detector-missing`, `migration-phase-detection`, `detection-finding-changed-path`); WI-18 binding (`gate-oracle-path-set-binding`, `oracle-config-binding`); and declaration semantics, two of them user decisions (`errant-difference-semantics`, `empty-callers-allowed`, `declaration-pattern-breadth`, `undeclared-result-coverage`).
  From WI-33 (0f6a125, WI-33a [#112](https://github.com/elliott-davis/lightsout/issues/112)): before the real BranchPusher lands (WI-12h), write into the `forge.BranchPusher` contract and `forgetest` that a definitive sentinel error means no ref was updated; `quota.CIPusher` refunds the COST-3 charge on those sentinels and must refuse a refund for a joined or ambiguous error.
- **WI-18** The control plane alone merges, through the queue (SEC-2). Secret and dependency scans are mandatory
  baseline gates (SEC-4). Every agent commit carries the contract's trailer (NFR-6). Issues and Checks show the stage
  and disposition (PIP-1).
  From WI-12b: this item owns the production call sites of `activation.PublishPlan` (publish on each protected proposal's head) and `switches.CheckOutput`. `lightsout/contract-activation` is informational and its neutral conclusion satisfies a required check, so an install check should refuse a ruleset that requires it.
  From WI-12b: WI-12q (#47) must land before the first `activation.PublishPlan` call site: today the plan check can cut distinct paths to the same text and publish an area's approval command while hiding its paths. Decide with the first `UpdateCheckRun` caller whether update takes an expected head (WI-12o).
  From WI-08: BranchRules(default) must be Complete, require the merge queue, require the factory verdict by the factory App ID, and have no agent bypass actors. Empty rules mean a failing install. Read NFR-6 trailers from DiffReader.Commits. Add check output fields for PIP-1.
  From WI-13:
    - **Target and evidence.** Build gate.Target from the PR's own queue member (Members[i].CandidateSHA), never the group tip. Any fetch error means Evidence{Complete:false}.
    - **Before publishing:** check PolicyRevision and InstallRevision against the current trusted revisions, recheck gate registration, re-evaluate right before publishing, and publish on the CandidateSHA.
    - **Dispositions.** pending means retry; blocked means repair or rerun; error means retry, then audit. Unvouched running records hold a change at pending indefinitely, so add a pending-timeout policy with escalation and an audit entry.
    - **Merge** requires the gate plus WI-14 (CON-6 also stops caller-workflow tampering for reusable gates), WI-15 and WI-16. Audit the Decision; escape gate names and reasons in check output. SEC-4 scans are registered factory-owned baseline gates.
  Open decision ([#25](https://github.com/elliott-davis/lightsout/issues/25)): how the install check reads ruleset bypass actors, which GitHub shows only to a token with write access to the ruleset. Until it is decided, BranchRules is incomplete on real GitHub and the install check cannot pass. Testbed (6f22e35): `cd testbeds && go run ./cmd/rulesets tour` against the disposable repo elliott-davis/lightsout-testbed-rulesets shows each option live.
  From WI-23d ([#11](https://github.com/elliott-davis/lightsout/issues/11)): a `needs-authorization` switch outcome merges only like lights-on (CON-8): every mandatory gate plus a current code owner of the switch definition file approving the exact head revision, checked at merge time (SEC-10).
  From WI-33 (0f6a125; design/quota.md): add `quota.ReleaseCIRun`, fenced by the pushed head SHA, and per-run CI slot accounting (WI-33d [#115](https://github.com/elliott-davis/lightsout/issues/115)); take a `merge_group` CI slot at `MergeQueue.Enqueue` (with WI-12g). WI-30 waits for this.
  From WI-15:
    - **Dispatch.** Assignments use unguessable IDs. Each role gets its own session, never a coder session. Rounds have a monotonic Seq and a RoundID is never reused; a one-role follow-up is a new round. A round is superseded when the head changes. On Escalated, assign a contract owner exactly once.
    - **Context manifest.** Spec, diff, callers of changed interfaces, contracts, history and public tests, all read-only; never coder reasoning, transcripts or holdouts. Acceptance test: a changed interface yields a caller item for an unchanged caller.
    - **Signing.** The runtime signs the full assignment digest; key IDs are bound to the runtime's workload identity; review.Keys comes from install config with Kind set from that identity, never from the snapshot.
    - **Inputs.** Resolve Effective over new paths, the old paths of renames and deleted paths, so SensitivePaths and LightsOn see all of them. Fill ChangedPaths from DiffReader, set Complete only when everything was read, and fill Snapshot.Gate from WI-13 at the current candidate.
    - **Config.** Timers.ReviewRounds maps to Config.ReviewRounds and Baseline.PRReviewer to Config.PRReviewer. VerifyAttempts and VerifyTimeout need install-config fields. SizeGateID must equal WI-14's review-budget gate ID.
    - **Lights-on.** On NeedsAuthorization, authorize every RequiredApprovals target at execution time, in the merge transaction. Never cache a grant.
    - **Before publishing or merging,** check StateVersion, PolicyRevision, InstallRevision, HeadSHA and PR against the current queue candidate in the same transaction. Route the replan obligation to the spec writer with who asked and why (INT-15). Audit the Decision and its Rejected records; escape claim text and paths in check output.
  From WI-23: switches.Compare(...).Verdict at the merge-group base and candidate is a mandatory Verify gate; blocked and error both fail. Build records from the detected Switch and show the switch table in the PIP-1 output. How P2 applies to PRs that change an existing switch is undecided ([#11](https://github.com/elliott-davis/lightsout/issues/11)); until then Compare blocks them.
  From WI-16:
    - **Inputs.** Derive `BaselineSHA` from the previous queue member's candidate, or the group base for the first member; ejecting a member invalidates every later member's oracle evidence. Put both sides of renames and deleted paths in the Effective. Read each case manifest at `eff.Revision`. Fetch every artifact of the oracle job's run attempt and pass them all (Evaluate checks uniqueness). Pass `switches.Compare` of the sets detected at the exact baseline and candidate SHAs. `switches.Comparison` carries no SHAs, so the caller must bind them: compute it at exactly `BaselineSHA` and the candidate SHA.
    - **Merge.** `oracle.Decision` pass is a merge precondition for feature-dark, task and fix work. Persist and audit the whole Decision binding (both SHAs, requested and loaded configs, overrides, oracle revision, report and manifest digests, kind, issue, authorization ID) in the merge transaction (PIP-13 "Record").
    - **Fix.** Also require the visible reproducer from WI-22 to fail on the baseline and pass on the candidate (INT-10); Evaluate checks only the comparison.
    - **Sensitive paths.** An oracle pass never satisfies SEC-5: sensitive paths still need WI-15's security sign-off at merge.
    - **Known limit.** The forced-off run doesn't exercise a call site's code fallback when the key is absent ([#14](https://github.com/elliott-davis/lightsout/issues/14)).
  From WI-22 (a4a1878; docs/design/fixes.md, WI-22a [#78](https://github.com/elliott-davis/lightsout/issues/78)): for fix work, call `fix.Authorize`, then `oracle.Evaluate` with `KindFix` and that authorization, then `fix.EvaluateReproducer` and `fix.Reroute`, all bound to `Fix.Revision` in the merge transaction. Add merge-boundary denial tests: a reproducer that passed on the baseline means no merge; an unauthorized or unobserved delta means no merge plus `RouteReclassify`.
  From WI-17 (docs/design/nonswitch.md "For later items"):
    - **Order and preconditions.** Call oracle, then nonswitch, then review. For a declared change a nonswitch pass replaces the `oracle.Decision` pass precondition; for an undeclared change require both. Add a merge-boundary negative test: an undeclared change with `protected-path` or an unauthorized difference does not merge despite a nonswitch `Pass`.
    - **Inputs.** Supply `Detection` (WI-14b, WI-17c) and `IsolationEvidence` from an independent reviewer (WI-17b), authenticated before it is built, and pass `ContractTrain`. Without them nonswitch stays Pending, so for the WI-40 slice either schedule WI-14b (or a minimal detector) and WI-17b first, or accept a Pending verdict in the sandbox. Compute gate, oracle and nonswitch from one `Resolve` over one path set, and run `oracle.Evaluate` with the current release defaults in the same snapshot (WI-17d).
    - **Approval and output.** Put `Decision.Approval` in `review.Snapshot.NonSwitchable` only, never `LightsOn`, and pass `Declaration.Isolation()` to shape as `PlanItem.NonSwitchable`. Show the escaped declaration, rationale and per-path gaps to the owner (PIP-1) before the approval. Persist and audit `Decision.Record` in the merge transaction with its `Digest()` in the audit `Attrs`. Include rename old paths in `OwnerAreas`, and reconcile shape's subject ID (the change node) with review's (the PR number).
  From WI-14 (docs/design/shape.md):
    - **Inputs.** Map `activation.(*Activator).Active` onto `shape.Trusted` (Policy, Owners, OwnersErr). `ErrNoActivePolicy` (generation 0) blocks every product change. Pass the live merge group to `shape.Collect`; `ErrNotMember` means the candidate is not this member's two-parent merge, so never judge it. A `*BlockedError` from `Active` is a failing install, not a retry.
    - **Install check.** The merge queue must use the MERGE method (squash and rebase queues build single-parent candidates, so every PR fails `ErrNotMember`). Refuse a repo where a protected location is a symlink or a gitlink, or sits below one (`protected-location-indirect`).
    - **Approvals.** On `needs-authorization`, authorize every `Decision.RequiredApprovals` target (`OpApprovePathException`, path-owner role) at execution time, in the merge transaction, with `authz.AuthorizeAll`. Re-check the active policy revision against `Decision.PolicyRevision` in that transaction. Never cache a grant.
    - **Routing.** A PR that touches protected paths fails `factory/protected-path` even when it touches only protected paths. Only a separately identified owner-led proposal goes to `internal/activation`, by PR identity, never by content.
    - **Config and output.** Set `review.Config.SizeGateID` to `shape.GateReviewBudget` (INT-20). Build `shape.PlanItem` only from the approved plan revision of this PR (WI-20), never from a file the PR can edit: `CrossContracts`, `BudgetJustification` and `NonSwitchable` each relax a gate. Test: a plan revision other than the approved one gets no crossing, justification or isolation credit. Escape `Result.Paths` in check output.
  From WI-20 (26fbdfe; docs/design/specplan.md "What later items consume"): this item now owns the `activation.PublishPlan` and `switches.CheckOutput` call sites and the INT-1 Checks link (a production-path test that follows the link from the issue to a gate result), moved from WI-20. Build `specplan.Item` only from the recorded plan revision and run `specplan.CheckSwitchIntroduction` (the switch PR adds exactly the plan's key, default off; every other PR adds none). Test that no feature PR inherits another's dark-merge evidence (INT-14, WI-20g #71), that every feature PR references its key, and that a key already in the repo's flag definitions fails (WI-20f #70). Refuse agent PRs that edit `.lightsout/specs/**`.
  From WI-35 (ef5b6b4, WI-35a [#116](https://github.com/elliott-davis/lightsout/issues/116)): call `cost.Meter.RecordCIJobs` for every gate-of-record CI attempt, including failed and re-run ones (COST-5). Bind each job to the trusted producer and candidate SHA in `Attribution`, not the repo alone, with a denial test for a foreign-producer job on the same SHA (`ci-jobs-producer-unvetted`). A merge-group job shared by two features is charged to the first one until WI-35e ([#120](https://github.com/elliott-davis/lightsout/issues/120)) decides.
  From WI-36 (07fa89b, WI-36a [#121](https://github.com/elliott-davis/lightsout/issues/121); design/halt.md): call the halt `Gate.Check` on the merge and dequeue path, with a test that a halt prevents Enqueue and merge, and decide whether a halt dequeues PRs already in GitHub's merge queue, which the PRD leaves open (`merge-fence-wi18`). Do merge-side forge writes only from fenced work (`handler-forge-writes-outside-barrier`, WI-36b [#122](https://github.com/elliott-davis/lightsout/issues/122)). WI-36c ([#123](https://github.com/elliott-davis/lightsout/issues/123)) must land before activation verbs are wired (also WI-11b).
  WI-18 notes (7bc542a; [design/verify.md](design/verify.md)): lands `internal/verify` (the orchestrator, the `lightsout/verify` check of record on the merge group candidate, the admission check on the pull request head, lights-on approvals consumed once at the intent, `RevokeHalted`), the ruleset-auditor adapter `github.RulesAuditor` (#25), contract `provenance.trailers`, and store migration 0010 (verify subjects). It also relaxes switch changes to `needs-authorization` (WI-23d, #11) and touches SEC-6 (halt revoke), CON-7 and CON-8, and the #96, #115 and #120 consumers (`MergeObserver`, `RunObserver`, `CandidateFeatures`). PIP-2, SEC-2, SEC-4 and NFR-6 are built but not wired: nothing passes in production until WI-18a and WI-18b. PIP-1 is partial (the Verify stage only, WI-18q). Later parts named in verify.md without rows yet: WI-18c (`quota.ReleaseCIRun` and per-run CI slots through `RunObserver`, #115), WI-18d (fix merge wiring, `fix-merge-unwired`, with WI-22a), WI-18e (whether a resume re-queues human pull requests; `RequiredApprovals` for command targets). Follow-ups WI-18a, WI-18b and WI-18f–q ([#126](https://github.com/elliott-davis/lightsout/issues/126)–[#139](https://github.com/elliott-davis/lightsout/issues/139)) cover: serve wiring and the auditor (`auditor-credential-custody`, `lightson-bypass-unverified-messaging`, `halt-dequeue-window`, `wi18-backlog-handoffs`); reviews (`wi18-backlog-handoffs`, the `Review.ViaApp` part); drafts in a group (`draft-in-group-no-revoke`); approvals outside a group (`approvals-only-in-active-group`); the switch table (`switch-table-output`); self-approval, an owner decision (`self-approval-policy`); ruleset events (`ruleset-events-unrouted`); SEC-4 guards (`sec4-scan-purposes-guard`, `sec4-proposals-skipped`); install rules and admission (`verify-pin-foreign-app`, `admission-success-other-branches`, `admission-residual-window`, `sec2-direct-push-rules`, `classic-bypass-dead-branch`); approval fixes left at the round cap (`switch-approval-unbound-declaration`, `approvals-over-maxbatch`, `approval-target-hasrole-error`, `used-ring-shared-keys`); verdict fixes left at the round cap (`advisory-gate-digest`, `cold-start-pr-stall`, `newer-nontransitive`, `retrying-permanent-errors`, `features-quadratic-audited-read`); tests and docs (`sec11-foreign-verify-edited-approval-tests`, `switches-doc-stale-11`); and user questions (`pip1-scope-partial`, `sec4-cve-threshold`).
  From WI-18a: WI-18h owns the `switches.CheckOutput` call site. WI-18b replaces `noReviews` in `cmd/factory/verify.go`.

- **WI-40** A way to test the factory by hand through GitHub, its v1 UI. It is out of numeric order because the
  user prioritized a testable slice (2026-11-23). Build it on `testbeds/`: disposable `lightsout-testbed-*` repos,
  the read and write Apps, and restore on exit.
  - **Scope:** a `testbeds` command that creates or resets `lightsout-testbed-sandbox` with a seeded contract,
    CODEOWNERS and a gate workflow; forwards webhooks to a local `factory serve` (dev only, never in the install
    path); and a short runbook in `testbeds/README.md`.
  - **Acceptance:** opening a hand-written PR in the sandbox produces a factory check run with the Verify verdict
    and its reasons. A PR that touches a protected path is refused, and the check names the gate. A code-owner
    approval of the exact head moves it on. Teardown restores the repo, and the command refuses any repo not
    named `lightsout-testbed-*`.
  - **Boundaries:** this is contributor tooling, not the factory harness (SEC-9), and it is not part of the offline
    install or the BOM (NFR-8). No new third-party module without a justification.
  - **From WI-18 (7bc542a, WI-18m [#135](https://github.com/elliott-davis/lightsout/issues/135)):** confirm on real GitHub that the latest check run of a name wins, whether `lightsout/verify` is required on pull request heads (if not, the admission gets its own check name), whether a MERGE-method queue can fast-forward so the candidate equals the head, whether check runs satisfy a requirement on any branch by SHA, and how two required `lightsout/verify` entries pinned to different Apps combine.
  - **From WI-12b:** if the sandbox repo is owned by a user account, the exact-grant mint check may refuse to start (WI-12n, #44); check it first. Name the install repository and path so serve can load the install at the pinned revision (WI-12l, #42), and decide the dev flag surface for `--store memory`.
  - **From WI-18a:** run dark by passing the auditor flags (the testbed's admin:write App can serve as the auditor), because lights-on verbs wait on WI-36c. With no active policy every PR blocks (`no-active-policy`) until a first activation exists (WI-11b bootstrap). A cold-start PR stalls until another PR event (WI-18o), so push twice or land that fix first. Run the "To confirm live" list in [design/github.md](design/github.md).

## Phase 4: Intake and holdouts

| WI | Work item | Requirement IDs | Depends on | Status |
| --- | --- | --- | --- | --- |
| WI-19 | Intake state machine on issues | INT-1, INT-2, INT-3, INT-8, INT-11, INT-12 | WI-06, WI-10, WI-03 | done (d78bdf5) |
| WI-19a | Wire intake into `factory serve`, with bounded comment reads and re-read cost ([#54](https://github.com/elliott-davis/lightsout/issues/54)) | INT-1, INT-2, NFR-5 | WI-19, WI-12j, WI-32 | todo |
| WI-19b | Ideator binding and delegation for bot-opened and app-opened issues ([#55](https://github.com/elliott-davis/lightsout/issues/55)) | INT-1, SEC-10 | WI-19 | todo |
| WI-19c | `MinIdeatorPermission` in install config ([#56](https://github.com/elliott-davis/lightsout/issues/56)) | INT-1, RUN-6 | WI-19 | todo |
| WI-19d | `sub_issues` re-reads, human unlinking and the split lifecycle on close, transfer and forge errors ([#57](https://github.com/elliott-davis/lightsout/issues/57)) | INT-11, INT-1 | WI-19 | todo |
| WI-19e | Re-evaluate refused issues on policy activation ([#58](https://github.com/elliott-davis/lightsout/issues/58)) | INT-12 | WI-19 | todo |
| WI-19f | Loop re-read and command window: withdrawn commands and deleted replies ([#59](https://github.com/elliott-davis/lightsout/issues/59)) | INT-1, NFR-5 | WI-19 | todo |
| WI-19g | IssueWriter and Locator contract for intake: authoritative lookup, marker, parent link, type labels (with WI-12j) ([#60](https://github.com/elliott-davis/lightsout/issues/60)) | INT-3, INT-11, INTG-1 | WI-19, WI-12j | todo |
| WI-19h | Refiner contract: production refiner, counted input, Submit binding (with WI-32) ([#61](https://github.com/elliott-davis/lightsout/issues/61)) | INT-2, SEC-1 | WI-19, WI-32 | todo |
| WI-19i | Intake refusals: protected paths (user decision), Verify parity, hidden count, test gaps ([#62](https://github.com/elliott-davis/lightsout/issues/62)) | INT-12, INT-1, INT-3, INT-8 | WI-19 | todo |
| WI-19j | Bind an intake proposal to its lifecycle and install baseline ([#63](https://github.com/elliott-davis/lightsout/issues/63)) | INT-1, INT-2, SEC-10 | WI-19 | todo |
| WI-19k | Release and join the first transaction in the activation fence-race test ([#64](https://github.com/elliott-davis/lightsout/issues/64)) | NFR-5 | WI-19 | todo |
| WI-19l | A split draft typed fix is checked against fix classes its children never use ([#94](https://github.com/elliott-davis/lightsout/issues/94)) | INT-11, INT-17 | WI-19, WI-22 | todo |
| WI-20 | Scenarios, spec and PR plan | INT-4, INT-5, INT-14, INT-15, INT-16, INT-21, FLG-1, COST-1 (estimate) | WI-19 | done (26fbdfe) |
| WI-20a | Production `SpecCommitter` for the spec hand-off ([#65](https://github.com/elliott-davis/lightsout/issues/65)) | INT-5 | WI-20, WI-12j | todo |
| WI-20b | Escalation owner assignment, paging and resume; reset by edit (user decision) ([#66](https://github.com/elliott-davis/lightsout/issues/66)) | INT-15 | WI-20 | todo |
| WI-20c | Recheck INT-12 feasibility of the plan's paths before hand-off ([#67](https://github.com/elliott-davis/lightsout/issues/67)) | INT-12, INT-5 | WI-20 | todo |
| WI-20d | Bind `PlanView` consumers to the handed-off plan revision ([#68](https://github.com/elliott-davis/lightsout/issues/68)) | INT-5, INT-16 | WI-20, WI-20a | todo |
| WI-20e | Scope agent identities to the feature and audit agent-side denials (with WI-30) ([#69](https://github.com/elliott-davis/lightsout/issues/69)) | INT-15, SEC-10, NFR-5, AGT-6 | WI-20, WI-30 | todo |
| WI-20f | FLG-1 completion: PR key references, acceptance grouping, catalog race, PostgreSQL coverage ([#70](https://github.com/elliott-davis/lightsout/issues/70)) | FLG-1, NFR-4 | WI-20 | todo |
| WI-20g | INT-14, INT-21 and COST-1 clauses owned by later items ([#71](https://github.com/elliott-davis/lightsout/issues/71)) | INT-14, INT-21, COST-1, COST-2 | WI-20 | todo |
| WI-20h | PRD readings to confirm: INT-14 first PR (user decision), INT-15 cap, INT-5 committer ([#72](https://github.com/elliott-davis/lightsout/issues/72)) | INT-14, INT-15, INT-5, PIP-9 | WI-20 | todo |
| WI-20i | Plan validation, copied-approval denial test and hygiene ([#73](https://github.com/elliott-davis/lightsout/issues/73)) | INT-14, INT-4, SEC-1, SEC-11 | WI-20 | todo |
| WI-20j | A NUL in an ideator comment dead-letters reject-scenarios ([#74](https://github.com/elliott-davis/lightsout/issues/74)) | INT-4, SEC-1 | WI-20 | todo |
| WI-20k | A late concurrent hand-off reclaims a committed revision ([#75](https://github.com/elliott-davis/lightsout/issues/75)) | INT-5, NFR-4 | WI-20 | todo |
| WI-20l | featureTx wakes the subject it was given, not the feature row's ([#76](https://github.com/elliott-davis/lightsout/issues/76)) | INT-15, INT-5 | WI-20 | todo |
| WI-20m | BindPullRequest change token and repeated PR numbers ([#77](https://github.com/elliott-davis/lightsout/issues/77)) | FLG-1, PIP-9 | WI-20 | todo |
| WI-20n | Edit or reopen after a feature's switch PR merged resets it into an unmergeable plan (user decision) ([#96](https://github.com/elliott-davis/lightsout/issues/96)) | INT-14, INT-15, FLG-1 | WI-20 | todo |
| WI-21 | Holdout store | INT-6, INT-7, INT-9, AGT-2 | WI-06, WI-05 | done |
| WI-21a | Holdout store: durable PostgreSQL backend ([#18](https://github.com/elliott-davis/lightsout/issues/18)) | INT-6, INT-9, NFR-4 | WI-21, WI-10d | done (66e203d) |
| WI-21c | Holdout DB integrity: status-transition trigger, forged inserts and blob-set file count ([#83](https://github.com/elliott-davis/lightsout/issues/83)) | INT-6, INT-9, SEC-1, SEC-11 | WI-21a | todo |
| WI-21d | Holdout PG write path: chain lock held across readback, empty suite rows, go-cmp in production ([#84](https://github.com/elliott-davis/lightsout/issues/84)) | INT-6, NFR-4, NFR-5, SEC-1 | WI-21a | todo |
| WI-21e | Holdout durability wiring, read-path audit and connection budget docs ([#85](https://github.com/elliott-davis/lightsout/issues/85)) | INT-6, NFR-4, NFR-5 | WI-21a | todo |
| WI-21f | Run the holdout Store scenario suite on PostgreSQL ([#86](https://github.com/elliott-davis/lightsout/issues/86)) | INT-6, INT-9, SEC-11 | WI-21a | todo |
| WI-21g | A SuiteID repo that isn't valid UTF-8 makes its holdout denial unauditable ([#87](https://github.com/elliott-davis/lightsout/issues/87)) | NFR-4, SEC-11 | WI-21a | todo |
| WI-21h | Holdout audit records issue subjects by number, intake and loop by node ID ([#92](https://github.com/elliott-davis/lightsout/issues/92)) | NFR-4, AGT-6 | WI-21a | todo |
| WI-21i | Holdout Status hides intent-source failures as not-eligible ([#93](https://github.com/elliott-davis/lightsout/issues/93)) | INT-9, INT-5 | WI-21a, WI-20 | todo |
| WI-21j | holdouts.md: a stale revision does not revive on re-approval (docs) ([#95](https://github.com/elliott-davis/lightsout/issues/95)) | INT-9 | WI-21a | todo |
| WI-21b | Holdout store: scheduler starvation, pass finality, public-path rules ([#19](https://github.com/elliott-davis/lightsout/issues/19)) | PIP-15, INT-7, INT-9 | WI-21 | todo |
| WI-22 | Unflagged Fix authorization | INT-17, INT-10 | WI-03, WI-20 | done (a4a1878) |
| WI-22a | Enforce INT-10 at merge and model the Fix Acceptance skip ([#78](https://github.com/elliott-davis/lightsout/issues/78)) | INT-10, INT-17 | WI-22, WI-18, WI-12i | todo |
| WI-22b | Reproducer name and path grammar, and reproducer independence ([#79](https://github.com/elliott-davis/lightsout/issues/79)) | INT-10, SEC-1 | WI-22 | todo |
| WI-22c | Offer the PIP-9 owner-controlled route to broader fixes ([#80](https://github.com/elliott-davis/lightsout/issues/80)) | PIP-9, INT-10 | WI-22, WI-17 | todo |
| WI-22d | Fix token formats, stale FixReturn, recordFix retry and a stale comment ([#81](https://github.com/elliott-davis/lightsout/issues/81)) | INT-17, INT-10 | WI-22 | todo |
| WI-22e | Multi-PR fix plans and fix splits can never merge under the reproducer check (design decision) ([#98](https://github.com/elliott-davis/lightsout/issues/98)) | INT-10, INT-17, INT-20 | WI-22 | todo |
| WI-23 | Switch convention detection and records | FLG-2, FLG-3 | WI-08 | done |
| WI-23a | Switch detection residual limits ([#9](https://github.com/elliott-davis/lightsout/issues/9)) | FLG-2 | WI-23 | todo |
| WI-23b | Switch detection: Kubernetes delivery path and evaluator DoS ([#8](https://github.com/elliott-davis/lightsout/issues/8)) | FLG-2 | WI-23 | parked after round 5 (branch wi-23b, uncommitted to main; design decision needed, see #8; testbed e2ba426: `cd testbeds && go run ./cmd/switches-k8s`) |
| WI-23c | Switch detection: kyaml node-budget noise on large CRDs, slow tests ([#20](https://github.com/elliott-davis/lightsout/issues/20)) | FLG-2 | WI-23b | todo |
| WI-23d | Switch comparison: route changes to existing switches to code-owner approval ([#11](https://github.com/elliott-davis/lightsout/issues/11)) | FLG-2 (P2) | WI-23b | todo |
| WI-23e | CI: rebuild the differential recorders and check their corpora ([#10](https://github.com/elliott-davis/lightsout/issues/10)) | FLG-2, NFR-8 | WI-23b | todo |
| WI-23f | switches.Record persistence (FLG-3) has no owning work item ([#97](https://github.com/elliott-davis/lightsout/issues/97)) | FLG-3 | WI-23 | todo |

  From WI-11 ([#30](https://github.com/elliott-davis/lightsout/issues/30)): call `activation.Approve` right before enqueueing a protected proposal (alone in its merge group), with a production `GateEvidence` proving the previous policy's gates passed on that exact member. Call `activation.Observe` for its observed merge, and report a `*BlockedError` from it as a policy breach. The review-evidence path must refuse a review with `Review.ViaApp` set, with an audited denial ([#27](https://github.com/elliott-davis/lightsout/issues/27), WI-10h's second half).
- **WI-19** Intake state, versioned proposals and authenticated decisions recorded on the issue (INT-1). The refined idea's
  affected paths and duplicate or conflicting issues (INT-2). A proposed and confirmed type mapped to GitHub
  issue types or `type:` labels (INT-3). No owner gate at intake (INT-8). Splits become sub-issues (INT-11). Refusal reasons
  cover no covering contract, forbidden paths needed and multi-repo work (INT-12).
  From WI-06: implement the ideator `RoleSource`. The ideator must be a verified human who is eligible under the intake policy. A bot-opened issue has no ideator until one is bound, a transfer needs a fresh binding, and any delegation is audited. Proposal revisions are 40- or 64-hex digests, unique per subject and new on every edit, including reverts. The `decide-split` Choice is the digest of the kept set. Store the rejection comment with the state change. Decide whether submitting an idea is itself an audited decision.
  From WI-12b: this item also owns production call sites of `activation.PublishPlan` and `switches.CheckOutput` where intake publishes a plan or switch check on a head (see WI-18). *Moved to WI-20 (WI-19 notes, 2026-11-24).*
  From WI-08: SetIssueType reports native or label; define precedence when a stray type: label exists. A transfer (TransferredFrom set) needs a fresh ideator binding. Splits use AddSubIssue/ListSubIssues.
  From WI-12a: `forge.Issue.IsPullRequest` is set when the issue API returns a pull request. Intake must refuse it (a PR is not an idea), with a denial test.
  From WI-21: implement `holdout.IntentSource` for each suite: the current approved scenario (intent) revision, whether an unapproved edit is pending, and the approved public scenario IDs. A pending edit blocks every use of the previous approval. *Moved to WI-20 (WI-19 notes, 2026-11-24).*
  WI-19 notes (2026-11-24; [design/intake.md](design/intake.md)): INT-1's clause that GitHub Checks link gate results is open until a production-path test follows the link from the issue to a gate result. INT-11's per-child switch is WI-20's too. Follow-ups WI-19a–i (#54–#62) cover: wiring into serve, with bounded comment reads as an acceptance criterion (`int1-fake-only`, `comment-list-unbounded`, `pr-comment-reread`, `plain-comment-reread-cost`, `intake-precheck-cost`); bot and app binding (`issue-via-app-binding`); `MinIdeatorPermission` (WI-19c, no findings); the split lifecycle (`split-close-abandons`, `transfer-children-unreported`, `addsubissue-permanent-error`); refused re-evaluation (WI-19e, no findings); the loop's command window (`command-withdrawn-in-window`, `reply-delete-reread`); the IssueWriter and Locator contract for WI-12j (`split-create-locator-authoritative`, `locator-marker-contract`, `split-reparent-race`, `subissue-parent-number-only`, `fake-type-label-removal`, `declassified-type-stays`); the refiner contract for WI-32 (`int2-refiner-missing`, `refiner-input-contract`, `submit-capability-binding`); and refusals and test gaps, one a user decision on whether CON-6 protected paths are INT-12 forbidden paths (`protected-paths-intake`, `intake-verify-parity-doc`, `refusal-hidden-count`, `decide-split-receipt-test`, `int3-proposed-type-test`, `noowner-fixture-comment`). `int1-checks-link` and `int3-before-work-gate` are recorded on WI-20.
  From WI-36 (07fa89b, WI-36c [#123](https://github.com/elliott-davis/lightsout/issues/123)): do not register any non-control issue verb in serve until WI-36c lands: while halted, every deferred non-control command comment is re-read from GitHub every 30 s, uncharged (`halted-command-reread-polling`). Handlers make forge writes only from fenced work, or call `Gate.Check` immediately before each write (WI-36b [#122](https://github.com/elliott-davis/lightsout/issues/122), `handler-forge-writes-outside-barrier`).
  From WI-18a: WI-19a replaces `noPlans` in `cmd/factory/verify.go` with `*intake.Service` and wires `MergeObservers` (#96). A `lightsout/...` head with no binding blocks as `agent-branch-unbound` until then. WI-36c: once it lands, register `verifier.Verbs()` in serve (WI-18a held them back); until then lights-on approvals are unreachable.
- **WI-20** Ideator approval of the exact scenario revision before any spec (INT-4). Spec and plan committed under a
  factory path keyed by switch or issue ID (INT-5). The plan is a dependency graph whose first PR adds the switch, off (INT-14).
  Only the spec writer replans, every replan is logged, and replans are capped (INT-15). An explicit complete state (INT-16).
  Each scenario records its bound test layer (INT-21). Switch IDs are minted here (FLG-1). The cost estimate is recorded (COST-1).
  From WI-23: a minted switch ID must be a valid flagd and manifest key, unique per repo ignoring case. The plan's first PR (INT-14) must give exactly Compare.New == [{ID, default-off}], and every later PR references the ID.
  From WI-19 (INT-11): each kept split child gets its own switch (FLG-1), minted here. Test: after decide-split keeps 2 children, planning yields two distinct switch IDs, each bound to one child's node.
  From WI-19 (d78bdf5, `int3-before-work-gate`, INT-3): no spec or plan starts unless the issue's intake row is classified with `ApprovedRevision` equal to the confirmed revision; test it. INT-1's Checks clause (`int1-checks-link`) is open until this item's production-path test follows the link from the issue to a gate result.
  From WI-21: hand-off waits on `holdout.Store.Status` for the suite: an active revision bound to the current approved intent, or the public scenario IDs that block it (INT-9). QE chooses each binding's test layer (`Binding.Layer`, INT-21).
  From WI-19: implement `holdout.IntentSource` (see WI-21 above); `reject-scenarios` with the rejection comment stored in the same transaction as the state change; the production call sites of `activation.PublishPlan` and `switches.CheckOutput` (shared with WI-18; WI-12q must land before the first `PublishPlan` call); and the INT-1 Checks link (a production-path test that follows the link from the issue to a gate result).
  From WI-17: call `History.Observe` in the spec writer's plan-change transaction, and persist it, on every plan revision, including removals and malformed edits (INT-15). Parse non-switchable declarations strictly.
  WI-20 notes (26fbdfe; [design/specplan.md](design/specplan.md)): partial, not complete, for FLG-1 (PR references the key, acceptance grouping: WI-31, WI-24), INT-15 owner assignment (WI-20b), COST-1 actual and over-budget (WI-35), INT-21's tinker clause, INT-14 evidence isolation (WI-18) and COST-2 parallelism, and INT-5 "before coding" (WI-31). Also touches INT-9, INT-11, INT-20 and PIP-9. Moved out of WI-20 to WI-18: the `activation.PublishPlan` and `switches.CheckOutput` call sites and the INT-1 Checks link (`int1-checks-link`); `BindPullRequest` landed early here for WI-31 (`backlog-moved-work`). Follow-ups WI-20a–i (#65–#73) cover: the production committer (`int5-production-committer`); escalation owner and resume, with a user decision on reset by edit (`int15-owner-assignment`, `escalation-reset-by-edit`); the INT-12 recheck (WI-20c, no findings); binding consumers to the handed-off revision (`int5-bind-requires-committed`, `committed-stale-revision-visible`, `acceptance-ready-uncommitted`); agent identity scope and denial audit (`replan-unscoped-identity`, `agent-denials-unaudited`, `scenario-author-role`, `int15-first-plan-requester`); FLG-1 (`flg1-pr-references-key`, `flg1-acceptance-grouping`, `switch-catalog-toctou`, `pg-coverage-wi20`); clauses owned by later items (`int14-evidence-isolation-test`, `int14-parallel-cost2`, `cost1-actual-overbudget`, `int21-tinker-bindings`); PRD readings, one a user decision on whether every PR must depend on the switch PR (`prd-ambiguity-int14-int15`); and validation and hygiene (`budget-justification-unvalidated`, `copied-approval-denial-test`, `tracked-pr-cap-liveness`, `switchid-bounds-var`, `plan-test-dead-fmt`).
- **WI-21** Only QE and the scenario reviewer can read a suite. The Acceptance runner gets read-only access scoped to
  one run and suite revision. Coder, PR reviewer and customer CI identities are denied (INT-6, AGT-2). Suite revisions
  are versioned separately from intent, and a public regression PR leaks nothing (INT-7). Scenario review against the exact
  intent revision, with QE-only corrections (INT-9).
  WI-21a notes (66e203d; [design/holdouts.md](design/holdouts.md)): `pgstore` now backs `holdout.Store` durably, with success audit in the same transaction (INT-6, INT-9, NFR-4); tests are also tagged AGT-2 and SEC-11. Follow-ups WI-21c–f (#83–#86) cover: database-level integrity against a compromised runtime credential (`status-transition-db-trigger`, `holdout-files-count-unbounded`); the write path, including a medium availability finding that the security reviewer and Gemini rated a blocker and that was deferred at the round cap, so surface it to the user before WI-24 relies on the store (`chain-lock-held-across-readback`, `refused-write-creates-suite-row`, `gocmp-in-production`); production wiring, read-path audit and the connection budget docs (`require-durable-unwired`, `view-failure-unaudited`, `state-md-connection-budget`); and the PG port of the Store scenario suite (`pg-store-suite-port`).
- **WI-22** An owner-approved contract authorizes a narrow class of unflagged fixes, and QE records the report, callers,
  expected correction and the matching authorization. A visible reproducer must be red on the baseline and green on the
  candidate. Anything broader needs reclassification or a switch.
  From WI-16: produce `oracle.FixAuthorization`: `ID`, `Repo`, `Issue`, `Oracle` (contract.GateKey) and exact-scalar `Deltas` {Case, Boundary, Record, Operation, Field, Before, After}, each authorizing exactly one difference. Bind it with authz to the issue; the struct carries `ContractRevision` (must equal the Effective's), `OracleRevision` and `CaseManifest` (hex digest), so an authorization approved for one oracle pin cannot be replayed under another. Also owned here: INT-10's "a contract can require a switch" and PIP-4's reclassification of behavioural work as a Feature or authorized Fix.
  WI-22 notes (a4a1878; [design/fixes.md](design/fixes.md)): partial, not complete, for INT-10 until WI-18 and WI-12i wire the merge checks (WI-22a). `validatorVersion` is now 4, so every stored contract trust digest goes stale once; non-feature work no longer gets a holdout intent. Follow-ups WI-22a–d (#78–#81) cover: merge enforcement and the Acceptance skip (`int10-merge-enforcement-deferred`, `fix-acceptance-skip-unmodeled`); the reproducer as untrusted input for WI-12i and its independence from the coder (`reproducer-name-grammar`, `reproducer-author-independence`); the PIP-9 route (`pip9-route-missing`); and formats and hygiene (`fix-token-empty-unauthorizable`, `fixreturn-stale`, `recordfix-retry-commits-fence`, `reproducer-pin-test-comment-stale`).
- **WI-23** Detect OpenFeature manifests and flagd config, and make new switches default off (FLG-2). Record switch
  identity, owner, age, default and qualification status, and show them on GitHub (FLG-3).
  Done with follow-ups: WI-23b ([#8](https://github.com/elliott-davis/lightsout/issues/8), HIGH: Kubernetes ConfigMap and FeatureFlag delivery bypasses and an evaluator DoS) and WI-23a ([#9](https://github.com/elliott-davis/lightsout/issues/9), residual limits). Recorders, decided 2026-11-22 ([#10](https://github.com/elliott-davis/lightsout/issues/10)): `tools/fdump` and `tools/kdump` stay separate modules under `tools/`. A CI job re-records their corpora at pinned versions on relevant PRs, and weekly against the latest upstream (WI-23e).
  P2 and existing switches, decided 2026-11-22 ([#11](https://github.com/elliott-davis/lightsout/issues/11)): a changed runtime definition of an existing switch that isn't default-off at the head, and a removed switch, give `needs-authorization` rather than `blocked` (WI-23d). A new switch that isn't default-off stays `blocked`.
  WI-23b decision (2026-11-22): one more review round limited to the security items (empty-text keys, failures in our own re-decode become problems, list-depth and embedded-JSON budgets, the cancellation test). The noise and test-speed items moved to WI-23c ([#20](https://github.com/elliott-davis/lightsout/issues/20)).

## Phase 5: Acceptance, Union and recovery

| WI | Work item | Requirement IDs | Depends on | Status |
| --- | --- | --- | --- | --- |
| WI-24 | Acceptance runner and repair loop | PIP-3, PIP-15, SEC-11 (leak test) | WI-18, WI-20, WI-21 | todo |
| WI-25 | Candidate manifest | PIP-14 | WI-03, WI-23 | done (a924a00) |
| WI-25a | Union result recording and the Result model for WI-26 ([#88](https://github.com/elliott-davis/lightsout/issues/88)) | FLG-3, PIP-5, PIP-14, PIP-2, CON-4 | WI-25 | todo |
| WI-25b | Production ArtifactVerifier (user decision) ([#89](https://github.com/elliott-davis/lightsout/issues/89)) | PIP-14 | WI-25 | todo |
| WI-25c | Candidate fail-closed hardening deferred at the round cap ([#90](https://github.com/elliott-davis/lightsout/issues/90)) | CON-1, SEC-1, PIP-14 | WI-25 | todo |
| WI-25d | Manifest completeness, reason accuracy and rejection rendering ([#91](https://github.com/elliott-davis/lightsout/issues/91)) | PIP-14, FLG-3, SEC-1 | WI-25 | todo |
| WI-26 | Train scheduling and configuration matrix | PIP-5, PIP-11, PIP-10 | WI-25, WI-18 | todo |
| WI-27 | Recovery and line stop | REC-1, REC-2, REC-3, REC-4 | WI-26 | todo |

- **WI-24** Runs only on a complete plan with every PR merged through Verify. It records the candidate SHA, artifact
  digest, switch config, suite and intent revisions and per-scenario results (PIP-3). A failure keeps the feature dark,
  returns only redacted feedback, freezes the suite revision and caps repairs (PIP-15).
  From WI-21:
    - Mint grants with `holdout.Store.IssueGrant` from a run record pinning candidate SHA, artifact digest, switch config, intent and suite revisions; a replacement attempt fences the old one, and only the current attempt may `RecordOutcome`. Outcome recording and freeze-after-failure already exist in internal/holdout.
    - The private reader and driver run outside the candidate's sandbox; candidate code never sees the reader, its credentials or private runner output (AGT-2). Coders get only the four PIP-15 fields, built from `Outcome` with a fixed symptom vocabulary.
    - Own the public regression PR flow (INT-7): a fresh QE session with only public intent and repo context writes it; the scenario reviewer runs `LeakCheck` and reviews the exact diff before the first forge write; the disclosed cases are recorded, and a requalification run needs `AttestCoverage` for its revision.
    - Requires WI-21a (durable holdout backend) before the first real Acceptance run; no memory fallback.
    - From WI-21a (66e203d, WI-21e [#85](https://github.com/elliott-davis/lightsout/issues/85)): wire `pgstore` `Holdouts()` into `cmd/factory` with `holdout.Config.RequireDurable` set, plus a test that a factory built with memholdout fails; size the role's connection limit as MaxConns + ReservedConns + HoldoutConns. Resolve WI-21d's `chain-lock-held-across-readback` ([#84](https://github.com/elliott-davis/lightsout/issues/84)) first, or decide with the user to accept it.
    - A run is final only when every opened attempt has an outcome or is past its `ReportBy`: a fenced attempt may still record a failure after the current attempt passed ([#19](https://github.com/elliott-davis/lightsout/issues/19)). Set `holdout.Config.MaxRunDuration` from install config.
  From WI-18 (7bc542a, WI-18q [#139](https://github.com/elliott-davis/lightsout/issues/139)): add the PIP-1 `repairing` disposition with the repair loop, and show the Acceptance stage and manifest on the feature issue and in Checks. Verify reads only merges through `lightsout/verify`; a merge with no pass appends `merge-without-verdict`.
  From WI-20 (26fbdfe): gate on `PlanView.AcceptanceReady` only together with `Committed.PlanRevision == Revision` (WI-20d #68), with a test that an un-handed-off revision is not run; group the feature's PRs by switch ID (FLG-1, WI-20f #70).
  From WI-22 (a4a1878, WI-22a [#78](https://github.com/elliott-davis/lightsout/issues/78)): a Fix has no holdout intent, so branch on the kind wherever `AcceptanceReady` is consumed. An unflagged Fix skips Acceptance only with a passing authorization, oracle check and reproducer check bound to `Fix.Revision` (INT-10).
- **WI-25** An immutable manifest pins the source commit, verified artifact digest, policy revision, release defaults,
  complete flag values and dependencies. Changing any pinned input invalidates qualification.
  From WI-23: "complete resolved flag values" means every key in switches.Detect at the manifest's source commit has a value. Refuse when Detect reports problems. Pin a hash of the detector's canonical per-key view in the manifest; a change to the Set invalidates qualification.
  WI-25 notes (a924a00; [design/candidate.md](design/candidate.md)): completes PIP-14's v1 only, and not its "reject an unverified mapping" clause until a production `ArtifactVerifier` ships (WI-25b, a user decision between GitHub artifact attestations and trusted CI check output). It does not complete FLG-3, SEC-1 or SEC-11. Follow-ups WI-25a–d ([#88](https://github.com/elliott-davis/lightsout/issues/88)–[#91](https://github.com/elliott-davis/lightsout/issues/91)) cover: Union result recording and the Result model, owned by WI-26 (`flg3-manifestid-and-union-recording-wi26`, `qualify-attempt-authority-wi26`, `qualify-result-conclusion-binding-wi26`, `qualify-result-configuration-wi26`, `qualify-stale-malformed-wedge`); the production artifact verifier (`candidate-production-artifact-verifier`); fail-closed fixes still open at the round cap (`candidate-uncovered-policy`, `candidate-line-separator-chars`, `switches-digest-filesig-coupling`, `candidate-build-invalid-input-tree-untested`); and completeness, reason accuracy and rendering (`candidate-opaque-entries-incomplete`, `candidate-dep-reasons-after-dropped-proposal`, `reject-error-forge-rendering`).
- **WI-26** Release defaults, all-on, all-off and the exact proposed configuration, with shared evidence for identical
  configurations (PIP-5). Daily cadence, root-contract override, a floor of twice the last run time, and skipping empty
  trains (PIP-11). Serialize overlapping hand-written files and shared non-switchable artifacts, both at plan time and per diff (PIP-10).
  From WI-07: add a train cadence field to the install schema (PIP-11).
  From WI-17: the authoritative qualification lookup ties the expand record and its merge SHA to a qualified manifest, then fills `ExpandEvidence.Qualification` and `Qualified`. Assign the contract phase to a later, distinct train, pass it as `Input.ContractTrain`, and refuse a train that holds both phases.
  From WI-25 (a924a00, WI-25a [#88](https://github.com/elliott-davis/lightsout/issues/88)): set `switches.Qualification.ManifestID = Manifest.ID()` (FLG-3), store Union Results and provenance in an integrity envelope with a Decode, and own the P6 retry cap: the store assigns contiguous, monotonic attempt numbers and keeps earlier failures visible. Extend `candidate.Result` with a Conclusion where only explicit success passes (unknown is malformed) and bind each result to its executed SHA, artifact and configuration leg, or build a manifest per PIP-5 leg, so a neutral, skipped, wrong-leg or wrong-SHA run cannot qualify the exact configuration (PIP-2, PIP-5, CON-4); add those negative tests. Decide whether the recorder passes Qualify only results for `m.ID()` or Qualify ignores malformed results for another well-formed manifest ID, and test it. The first caller that posts a `RejectError` to GitHub escapes it for Markdown, mentions, autolinks and workflow commands (WI-25d [#91](https://github.com/elliott-davis/lightsout/issues/91)).
  From WI-35 (ef5b6b4, WI-35a [#116](https://github.com/elliott-davis/lightsout/issues/116)): charge train-wide CI records to the train, and render the per-train cost report COST-5 asks for (`Meter.Train`, `SumBy`); nothing renders it yet (`team-train-report-surface`).
- **WI-27** Qualify the replacement manifest before ejecting (REC-1). Unflagged work recovers through a verified
  inverse or an eligible source revision (REC-2). Inverse repairs are capped (REC-3). Stop the train and page the owner when
  recovery can't produce a passing candidate (REC-4).

## Phase 6: runtime and agents

| WI | Work item | Requirement IDs | Depends on | Status |
| --- | --- | --- | --- | --- |
| WI-28 | Runtime interface and kagent adapter | RUN-8, RUN-2, RUN-5, AGT-6 (partial); also NFR-2, RUN-6, RUN-1 (partial) | WI-07, WI-05 | done (4e220ed) |
| WI-28a | Production kagent transport and runtime attestation gates ([#99](https://github.com/elliott-davis/lightsout/issues/99)) | RUN-2, RUN-5, RUN-6, AGT-6, SEC-1, NFR-4 | WI-28 | todo |
| WI-28b | Durable session bindings, RequestID dedupe and orphan reaping ([#100](https://github.com/elliott-davis/lightsout/issues/100)) | RUN-5, AGT-6, NFR-4 | WI-28 | todo |
| WI-28c | Session pump ownership and Stop/Pump ordering ([#101](https://github.com/elliott-davis/lightsout/issues/101)) | AGT-6, NFR-4 | WI-28 | todo |
| WI-28d | Runtime test determinism and missing denial tests ([#102](https://github.com/elliott-davis/lightsout/issues/102)) | SEC-11, RUN-2, RUN-6 | WI-28 | todo |
| WI-28e | Open PRD questions and traceability for RUN-5, AGT-6 and RUN-2 (user decision) ([#103](https://github.com/elliott-davis/lightsout/issues/103)) | RUN-5, AGT-6, RUN-2 | WI-28 | todo |
| WI-28f | Session.Stop blocks past DetachTimeout behind an in-flight audit append ([#104](https://github.com/elliott-davis/lightsout/issues/104)) | RUN-2, NFR-4, SEC-6 | WI-28 | todo |
| WI-28g | Refuse an empty admitted image in kagent Adapter.Start ([#105](https://github.com/elliott-davis/lightsout/issues/105)) | RUN-6 | WI-28 | todo |
| WI-28h | Audit a mid-create config change as session-refused ([#106](https://github.com/elliott-davis/lightsout/issues/106)) | RUN-2, RUN-6, NFR-4 | WI-28 | todo |
| WI-29 | Install manifest, pinning, BOM and preflight | RUN-1, RUN-9, NFR-8, RUN-2 (all partial) | WI-07 | done (9c27d74) |
| WI-29a | Production preflight, install preflight command and serve gate ([#107](https://github.com/elliott-davis/lightsout/issues/107)) | RUN-9 | WI-29 | todo |
| WI-29b | Runtime-derived prerequisites and independent isolation evidence ([#108](https://github.com/elliott-davis/lightsout/issues/108)) | RUN-9, RUN-2 | WI-29 | todo |
| WI-29c | BOM provenance, Agent Substrate pinning and disconnected enforcement ([#109](https://github.com/elliott-davis/lightsout/issues/109)) | NFR-8, RUN-1 | WI-29 | todo |
| WI-29d | Deployment verification cleanups left at the round cap ([#110](https://github.com/elliott-davis/lightsout/issues/110)) | RUN-2, RUN-9 | WI-29 | todo |
| WI-29e | Open PRD questions for RUN-9, NFR-8 and NFR-2 (user decision) ([#111](https://github.com/elliott-davis/lightsout/issues/111)) | RUN-9, NFR-8, NFR-2, RUN-1 | WI-29 | todo |
| WI-30 | Egress, credentials and least privilege | RUN-3, RUN-4, SEC-1, SEC-2, SEC-3 | WI-28, WI-12 | todo |
| WI-31 | Coding harness launcher and inner loop | SEC-9, AGT-1, AGT-8, RUN-10 (headless) | WI-28 | todo |
| WI-32 | Agent catalog and role qualification suite | AGD-1, AGD-3, AGT-7, NFR-2, INT-2, CON-10 (drafting) | WI-28, WI-31 | todo |

- **WI-28** `internal/runtime` interface. Only `internal/runtime/kagent` imports kagent (RUN-8, enforced by depguard).
  Sessions run in Agent Substrate sandboxes, never in plain containers (RUN-2). Workload identity reaches the audit log (RUN-5).
  AGT-6 completeness lives here and in WI-30/31: every tool call (MCP via agentgateway), model call and repo write emits
  one audit entry with the session's workload identity and its change subject once the change exists. Test it with a fake
  session that makes one of each and asserts exactly three entries.
  From WI-07: call Config.Admit right before scheduling every session, and treat any non-nil result as a denial. Audit role, tuple digest, record digest and install revision. Launch exactly the Role() profile, and refuse a running image that differs from it. Build a content-addressed QualificationStore over the offline bundle.
  WI-28 notes (4e220ed; [design/runtime.md](design/runtime.md)): completes RUN-8, RUN-2 and RUN-5 for the adapter and Launcher, without cluster evidence (WI-28a). AGT-6 is partial: tool calls are audited, but `model_usage` and `repo_write` have no production source until WI-28a, WI-30 and WI-31. Also lands NFR-2 (`install.OpenQualificationDir`), RUN-6 (byte-for-byte image check) and part of RUN-1 (no-revision refusal) from the WI-07 handoff. Design decision: a cancelled `Pump` stops the session and `Pump` is single-use; revisit if WI-33 needs sessions to survive a factory restart. Follow-ups WI-28a–e ([#99](https://github.com/elliott-davis/lightsout/issues/99)–[#103](https://github.com/elliott-davis/lightsout/issues/103)) cover: production transport and attestation gates (`sandbox-class-by-name`, `kagent-placement-fields-unchecked`, `kagent-harness-image-spec-unchecked`, `kagent-pinned-revision-binding`, `run5-template-unattested`, `agt6-placeholder-kinds`, `kagent-identity-transport-credential`, `session-event-budget`); durable bindings and reaping (`kagent-create-orphan`, `request-id-reuse-force-delete`, `adapter-refusal-no-session-id`, `pump-failed-stop-unobserved`); pump ownership (`launcher-pump-ownership`, `stop-before-pump-drain`, `pump-godoc-unobserved-claim`); test fixes left at the round cap (`stop-timeout-test-flaky`, `kagent-findone-negative-tests`, `fake-runtime-importable`); and user questions (`prd-ambiguity-run5-agt6-kata`, `agt6-change-id-binding`, `scope-traceability`).
- **WI-29** Templates, harnesses and the install manifest live in git, pinned by digest. Validate against an
  offline mirror (RUN-1). Preflight names each unmet prerequisite (RUN-9). A BOM covers every component (NFR-8).
  From WI-07: resolve and verify deploymentManifest and every profile digest against the offline mirror. Preflight runs Admit for every enabled role (RUN-9). Put the install revision and qualification records in the BOM (NFR-8).
  From WI-28 (4e220ed, WI-28a [#99](https://github.com/elliott-davis/lightsout/issues/99)): preflight resolves each WorkerPool sandbox class to its RuntimeClass handler and refuses a mislabelled class (RUN-2); a class name alone is not evidence.
  WI-29 notes (9c27d74; [design/deployment.md](design/deployment.md)): lands `internal/deployment` (pinned manifest, offline OCI mirror verification, BOM) and `internal/preflight`, plus `factory install verify` and `install bom`. Every claimed ID is partial, although the commit subject lists RUN-1, RUN-9 and NFR-8 without saying so. RUN-9: nothing outside tests calls `preflight.Run` (no production `Cluster`, `install preflight` or serve gate), and identity is checked by shape only. RUN-2: the RuntimeClass check runs at preflight, not at launch (WI-28a [#99](https://github.com/elliott-davis/lightsout/issues/99)). NFR-8: BOM archiving is WI-39, local-only installs are not enforced, and Agent Substrate is not pinned. RUN-1: the install revision is asserted, not resolved from git. `CompleteServices` now includes kagent and agentgateway. Follow-ups WI-29a–e ([#107](https://github.com/elliott-davis/lightsout/issues/107)–[#111](https://github.com/elliott-davis/lightsout/issues/111)) cover: the production preflight path (`run9-no-production-preflight`, `preflight-cancel-drops-report`, `probe-runid-freshness`); runtime-derived evidence (`run2-launch-time-runtimeclass`, `probe-isolation-not-independent`, `run9-required-apis-not-tied-to-adapter`); BOM provenance and disconnected enforcement (`nfr8-local-only-unenforced`, `nfr8-bom-archive`, `agent-substrate-bom-pin`, `run1-revision-from-git`); fixes left at the round cap (`oci-toplevel-oversize-bare-image-name`, `package-level-mutable-tables`, `oci-mediatype-optional`); and user questions (`run9-identity-unverified`, `hosted-mode-nfr8-exemption`, plus tuple binding of the manifest digest, building versus verifying the mirror, and who owns the 'installation stops' gate).
- **WI-30** agentgateway deny-by-default egress per role, with blocked calls logged (RUN-3). Credentials are injected at egress,
  and a secret scan of a running sandbox finds none (RUN-4). No agent token can merge or push to protected branches (SEC-2).
  Reviewers are read-only (SEC-3).
  From WI-08: enforce PushPolicy on the real write path. Coder credentials never carry the `workflows` scope. Evaluate the deny paths over the diff from the trusted base, never over the listed paths, and require descent from that base. The trusted base must be the base branch head or reachable from it. Push-triggered workflows on `factory/*` with secrets need CI-side controls.
  From WI-07: enforce egress exactly as Role().Egress.Hosts. Inject gateway credentials only for their exact host and METHOD /path, and never percent-decode. Deny at the gateway any hostname that resolves to link-local, loopback or unspecified addresses. Define a closed tool-permission vocabulary and reject write or merge permissions on reviewer roles (SEC-3) and on protected branches (SEC-2).
  From WI-21: implement `holdout.Verifier`: a workload's role, repo, principal, session and assignment from the factory's own workload identity, never from caller input. QE and scenario-reviewer workloads carry an assignment naming their suite; runners carry their run's assignment.
  From WI-20 (26fbdfe): carry each agent session's scoped workload identity into intake (`ReplanRequest`, `SubmitPlan`, `SubmitScenarios`, `BindPullRequest`, `Handoff`), deny a session not bound to this feature's plan, and audit every denial through `authz.Auditor` (WI-20e #69).
  From WI-28 (4e220ed, WI-28a [#99](https://github.com/elliott-davis/lightsout/issues/99)): gateway model and MCP audit feed the `model_usage` and tool-call (`function_call`/`function_response`) wire events the Launcher already pumps (AGT-6 is partial until then), and build a `holdout.Verifier` from the runtime Session.
  From WI-29 (9c27d74): pin endpoint routes by `endpoint.digest`; WI-29 only checks that the digest names an endpoint component.
  From WI-33 (0f6a125, WI-33a [#112](https://github.com/elliott-davis/lightsout/issues/112)): route every agent push through `quota.CIPusher`, deriving its `CIRun` (repo ID, factory change) from the inner pusher's own binding or refusing a mismatch. Do not land this before WI-18: until `ReleaseCIRun` and per-run slot accounting exist, one change shares one CI-run slot (an interim COST-2 gap, WI-33d [#115](https://github.com/elliott-davis/lightsout/issues/115)).
  From WI-35 (ef5b6b4, WI-35a [#116](https://github.com/elliott-davis/lightsout/issues/116)): the gateway is the trusted meter for tokens and GPU time. Feed `cost.Meter.RecordSession`, and sweep gateway totals for sessions that never reach a clean end so failed attempts are still attributed (`orphaned-session-usage`).
- **WI-31** Bare-mode Claude Code and factory-supplied Codex config. A fixture checkout plants hooks, MCP config and
  settings, and the test asserts none of them load (SEC-9). Inner-loop results are never gate results (AGT-1). A recipe is
  accepted only after it reproduces a green CI result, with CI as the fallback (AGT-8).
  From WI-20 (26fbdfe): `intake.BindPullRequest` already exists (landed early in WI-20). Name branches with `specplan.BranchName` (`lightsout/<key>/pr/<id>`), and code only from `committed.ref` when `Committed.PlanRevision` equals the current plan revision; refuse otherwise, with a denial test (INT-5, WI-20d #68).
  From WI-28 (4e220ed, WI-28a [#99](https://github.com/elliott-davis/lightsout/issues/99)): emit `repo_write` events for every repo write so AGT-6 is complete; WI-28 only reserves the kind.
  From WI-33 (0f6a125, WI-33a [#112](https://github.com/elliott-davis/lightsout/issues/112)): start coder sessions only through `quota.Scheduler.Start`, never `Launcher.Start` directly, with a wiring test: a start over the team limit returns `ErrQueued` and the runtime sees no `Start`. Polling of queued starts waits for WI-10i ([#29](https://github.com/elliott-davis/lightsout/issues/29)).
  From WI-35 (ef5b6b4, WI-35a [#116](https://github.com/elliott-davis/lightsout/issues/116)): at every coder session end, record usage through `cost.Meter.RecordSession` and call `notify.Notifier.Notify` for the feature and its team charge, with a wiring test: a session end leaves a ledger record and posts a receipt (`cost-library-only-unwired`).
  From WI-36 (07fa89b, WI-36a [#121](https://github.com/elliott-davis/lightsout/issues/121)): add the session scheduler to `halt.Deps.Fencers` in serve and pass the halt gate as `quota.SchedulerDeps.Fence`, with a serve test that a halt stops a running session and queues new starts (`serve-session-fence-unwired`; also WI-33a).
- **WI-32** Templates for the v1 roles (AGD-1). Pinned profiles per role (AGT-7). A qualification suite with
  positive and negative fixtures per role (NFR-2). Rubber-duck refinement (INT-2) and the onboarder's draft (CON-10).
  From WI-09: CODEOWNERS parsing fails closed, so one bad line removes every owner. The onboarder must report CODEOWNERS parse errors as a blocker.
  From WI-19 (d78bdf5): the production intake refiner implements `intake.Refiner` under WI-19h (#61): its input is exactly the counted set (title, body, the bound ideator's comments), and `Submit` is bound to the refiner session or a stored nonce.
  From WI-07: decide whether qualification records expire and which suiteRevisions are acceptable. Write positive and negative fixtures per role. Use installtest.NewSigner. When the catalog names the coding role, require the two baseline reviewer roles to be distinct from it (AGD-3 independence, AGT-2).

## Phase 7: cost, operations and security regression

| WI | Work item | Requirement IDs | Depends on | Status |
| --- | --- | --- | --- | --- |
| WI-33 | Quotas and CI rate limits | COST-2, COST-3 (both partial, library only) | WI-07, WI-10 | done (0f6a125) |
| WI-33a | Wire COST-2/COST-3 into production and bind CIPusher to its push ([#112](https://github.com/elliott-davis/lightsout/issues/112)) | COST-2, COST-3 | WI-33 | todo |
| WI-33b | Quota queue and lease robustness ([#113](https://github.com/elliott-davis/lightsout/issues/113)) | COST-2 | WI-33 | todo |
| WI-33c | Quota scheduler and keeper fixes left at the round cap ([#114](https://github.com/elliott-davis/lightsout/issues/114)) | COST-2 | WI-33 | todo |
| WI-33d | Open PRD questions for COST-2 and COST-3 (user decision) ([#115](https://github.com/elliott-davis/lightsout/issues/115)) | COST-2, COST-3 | WI-33 | todo |
| WI-34 | Circuit and progress breakers | COST-4, COST-7 | WI-18 | todo |
| WI-35 | Cost accounting | COST-1, COST-5 (both partial, library only) | WI-20, WI-28 | done (ef5b6b4) |
| WI-35a | Wire COST-1 and COST-5 into production and vet CI job attribution ([#116](https://github.com/elliott-davis/lightsout/issues/116)) | COST-1, COST-5 | WI-35 | todo |
| WI-35b | Team cost notice surface and audience (user decision) ([#117](https://github.com/elliott-davis/lightsout/issues/117)) | COST-1, COST-5 | WI-35 | todo |
| WI-35c | Cost notifier fixes left at the round cap ([#118](https://github.com/elliott-davis/lightsout/issues/118)) | COST-1, SEC-1 | WI-35 | todo |
| WI-35d | Cost test gaps, a flaky anomaly-log test and test hygiene ([#119](https://github.com/elliott-davis/lightsout/issues/119)) | COST-1, COST-5, SEC-1 | WI-35 | todo |
| WI-35e | Open PRD questions for COST-1 and COST-5 (user decision) ([#120](https://github.com/elliott-davis/lightsout/issues/120)) | COST-1, COST-5 | WI-35 | todo |
| WI-36 | Halt and resume | SEC-6 (partial: session and merge fences library only) | WI-06, WI-10 | done (07fa89b) |
| WI-36a | Wire the halt fence into merge, sessions, install activation and preflight ([#121](https://github.com/elliott-davis/lightsout/issues/121)) | SEC-6 | WI-36 | todo |
| WI-36b | Halt state, control channel and fence hardening ([#122](https://github.com/elliott-davis/lightsout/issues/122)) | SEC-6, SEC-10 | WI-36 | todo |
| WI-36c | Halted deferrals re-read command comments from GitHub without bound ([#123](https://github.com/elliott-davis/lightsout/issues/123)) | SEC-6, NFR-5 | WI-36 | todo |
| WI-36d | Halt wiring test gaps in serve and optional loop fences ([#124](https://github.com/elliott-davis/lightsout/issues/124)) | SEC-6, SEC-11 | WI-36 | todo |
| WI-36e | Halt fixes left at the round cap ([#125](https://github.com/elliott-davis/lightsout/issues/125)) | SEC-6, SEC-1 | WI-36 | todo |
| WI-37 | Security regression suite | SEC-11 | WI-06, WI-13, WI-21, WI-24, WI-36 | todo |

- **WI-33** Over-quota work queues and doesn't start (COST-2). A per-PR hourly cap on gate-of-record runs (COST-3).
  From WI-07: charge quotas by stable team ID, with DefaultTeam for unlisted teams and CI runs counted per (repo ID, PR). Define which team a change charges. Queue work over quota, and use an injected clock. Test with non-default parsed values.
  From WI-28 (4e220ed, WI-28c [#101](https://github.com/elliott-davis/lightsout/issues/101)): wrap `runtime.Launcher.Start`, own `Session.Pump` for every session (an unpumped session runs unobserved), drain before `Stop`, and retry `Stop` until it returns nil. A cancelled `Pump` stops the session; raise it if sessions must survive a factory restart.
  WI-33 notes (0f6a125; [design/quota.md](design/quota.md)): lands `internal/quota` (per-team session and CI-run ledger with FIFO queues, a lease keeper, `Scheduler` over `runtime.Launcher`, and `CIPusher` with the per-PR hourly cap), the install `quotas` schema with maxima lowered to 1000, store migration 0007, and runtime session stop reasons (AGT-6). COST-2 and COST-3 are partial (library only): nothing in production calls `quota` until WI-31 (coder launch) and WI-30 (agent pushes). The CI-run slot is per change, not per run, until WI-18. Sessions still do not survive a factory restart: their slots are held until the lease ends. Follow-ups WI-33a–d ([#112](https://github.com/elliott-davis/lightsout/issues/112)–[#115](https://github.com/elliott-davis/lightsout/issues/115)) cover: production wiring and the push binding (`cost-not-wired`, `ci-rate-key-unbound`, `definitive-sentinel-contract`); queue and lease robustness (`queue-poll-durability`, `withdraw-after-remap`, `session-skew-fails-open`, `req-index-tombstones-unbounded`); fixes left at the round cap (`acquire-not-bound-to-shutdown`, `lease-cause-lost-in-err`, `watchdog-exits-after-post-trip-renew`, `acquire-refused-comment-wrong`); and user questions (`ci-slot-per-change`, `unlisted-repo-own-team`, `cost3-per-repo-ambiguity`).
- **WI-34** Stop after N consecutive failures of the same gate (COST-4). Stop after 5 iterations with no newly passing gate,
  or spend past 5× the estimate (COST-7).
  From WI-07 (applies to WI-15, WI-20, WI-24 and WI-27 too): read Timers() from a parsed config. Tests must use non-default values. SpendOverEstimateFactor is an integer.
- **WI-35** Estimated versus actual cost on the issue, notifying without pausing (COST-1). Tokens, GPU time and CI
  minutes per feature, including failed attempts. Team and train totals reconcile (COST-5).
  From WI-20 (26fbdfe): the estimate is recorded in the plan receipt and in the audit record of every plan; add actual cost and the over-budget notice (COST-1, WI-20g #71).
  WI-35 notes (ef5b6b4; [design/cost.md](design/cost.md)): lands `internal/runrecord` (run-record ledger, in-memory and PostgreSQL, migration 0008), `internal/cost` (per-feature, team and train totals that reconcile) and `internal/cost/notify` (one over-budget notice per feature or team per month on the feature issue, cc'ing the ideator and code owners), plus monthly team budgets in the install file. COST-1 and COST-5 are partial (library only): nothing in production records usage or posts a notice until WI-30, WI-31/WI-33a, WI-18 and WI-26 wire it, and no team or train report surface exists. Follow-ups WI-35a–e ([#116](https://github.com/elliott-davis/lightsout/issues/116)–[#120](https://github.com/elliott-davis/lightsout/issues/120)) cover: production wiring and CI attribution (`cost-library-only-unwired`, `orphaned-session-usage`, `ci-jobs-producer-unvetted`, `team-train-report-surface`); the team notice surface and audience, a user decision (`team-notice-audience`, `team-notice-cross-repo-totals`, `train-only-team-breach`); notifier fixes left at the round cap (`team-notice-repo-not-in-team`, `uncharged-team-check-after-budget`, `ideator-actor-forge-unchecked`, `takeover-stale-mentions`, `locked-issue-notice-stuck`); test gaps and hygiene (`anomaly-log-flaky-timestamp`, `team-notice-mentions-untested`, `owner-mention-filter-denial-test`, `notify-test-file-named-by-round`); and user questions (`merge-group-ci-first-feature`, `cost-prd-ambiguities`).
- **WI-36** Only a current admin halts or resumes. A halt fences sessions, queued actions and merges. A resume
  binds to the halt revision, and replays are denied and logged.
  From WI-06: use `OpHalt` and `OpResume` (role admin, install scope, subject = InstallID). The halt generation is a unique digest, so a resume for H1 that arrives after H2 is stale. Define what a halt binds to. Tests: a revoked former admin is denied for both halt and resume, and a replayed resume is denied and logged.
  From WI-07: admins come only from the active revision's RoleSource, built per execution. "Revoked" means removed in a newly activated revision. Test: an admin halts at revision 1, is removed at revision 2, and their resume is denied.
  From WI-28 (4e220ed, WI-28c [#101](https://github.com/elliott-davis/lightsout/issues/101)): a halt fences sessions through `runtime.Launcher`/`Session.Stop`, owns `Pump` for the sessions it resumes, and retries a failed `Stop` (WI-28b [#100](https://github.com/elliott-davis/lightsout/issues/100)).
  WI-36 notes (07fa89b; [design/halt.md](design/halt.md)): lands `internal/halt` (durable halt state, store migration 0009, halt and resume verbs on the configured `halt.controlIssue`, which serve now requires, and a notice on that issue), fences in the event loop (non-control commands defer while halted; every deferral now goes through `Txn.Defer` and counts no attempt) and in the quota scheduler, and a repository rate-limit bucket exemption for control verbs on the control issue. Fenced transactions share-lock the halt row (`FOR SHARE`) and the transition takes it `FOR UPDATE`, so a halt is a barrier. SEC-6 is partial: serve runs no scheduler and passes no Fencers, and no code merges yet, so the session and merge fences hold only at library level until WI-31/WI-33a and WI-18. Follow-ups WI-36a–e ([#121](https://github.com/elliott-davis/lightsout/issues/121)–[#125](https://github.com/elliott-davis/lightsout/issues/125)) cover: wiring into later items (`merge-fence-wi18`, `serve-session-fence-unwired`, `serve-static-install`, `preflight-probe-unfenced`); state, channel and fence hardening (`halt-row-recreated-running`, `halt-share-lock-starvation`, `halt-channel-github-only`, `limiter-maxbuckets-admin-lockout`, `handler-forge-writes-outside-barrier`); unbounded re-reads of deferred commands, which blocks wiring any non-control verb (`halted-command-reread-polling`); test gaps (`serve-halt-wiring-untested`, `loop-fence-optional-nil-unfenced`); and fixes left at the round cap (`control-exempt-all-principals`, `notice-read-error-delays-recheck`, `notice-record-failure-reposts`, `halt-lock-order-comment-false`, `halt-race-loser-denied-under-lock`).
- **WI-37** One integration suite on every control-plane change. It denies a forged approval, a stale owner
  approval, an unauthorized resume, a same-name foreign check and coder access to a private fixture, finds no leak
  in published Acceptance output, and lets a matching authorized approval succeed.
  From WI-06: lift the unit SEC-11 cases (forged approval, stale owner approval, unauthorized resume, matching approval succeeds) into this suite, run against the real forge fake, store and CODEOWNERS source.

## Phase 8: qualification

| WI | Work item | Requirement IDs | Depends on | Status |
| --- | --- | --- | --- | --- |
| WI-38 | Milestone A: hosted vertical slice on the OTel Demo fork | INTG-1, RUN-10, NFR-9, PIP-1 | all above | todo |
| WI-39 | Milestone B: `ghes-local-v1` disconnected qualification | NFR-1, NFR-3, NFR-8, RUN-10, NFR-2 | WI-38 | todo |
| —     | DCO and license | NFR-7 | — | done (56015e7) |

- **WI-38** The scripted scenarios from PRD "V1 scope", section A: flag-off guard, forced Acceptance failure and repair, a
  failed revert with a line stop, and the A-alone interaction refused and then repaired. Scale targets of 10 sessions and 20 PRs a day (NFR-9).
  Checkpoint from WI-16b ([#15](https://github.com/elliott-davis/lightsout/issues/15)): v1's oracle compares exactly, and the pinned harness removes nondeterminism. If the OTel Demo harness can't be made deterministic, build the `comparisonPolicy` pin with `tolerance-ms` only before closing Milestone A.
- **WI-39** A clean install with external routes denied, two full runs through Union, retained flow evidence and
  the BOM, and a role qualification record for each enabled role.
  From WI-29 (9c27d74, WI-29c [#109](https://github.com/elliott-davis/lightsout/issues/109)): archive the deployment manifest and the `factory install bom` output with both runs (NFR-8), run `install verify` and preflight (WI-29a [#107](https://github.com/elliott-davis/lightsout/issues/107)) against the disconnected install, and refuse a hosted-mode BOM.

## Notes

- **Owner decisions of 2026-11-26** (each recorded as an owner comment on its issue): #25 ruleset-auditor App with a lights-on fallback (WI-18); #72 strict INT-14; #96 an edit after the first merge becomes a replan, and a close leaves the switch off with a cleanup task (WI-18 needs a merge observation for intake); #98 a fix plan has exactly one PR, and a split reclassifies it as a Feature; #99 kagent identity from the Session record plus status-bound revisions (WI-28a); #66 only the owner clears an escalation; #62 refuse protected-path ideas now, offer a split later; #53 declared PIP-9 deltas authorize matching oracle differences, and callers must say "none" explicitly; #8 strict YAML subset (WI-23b); #89 artifact verification from gate-of-record check output first, attestations later; #103 RUN-5, AGT-6 and Kata readings; #111 manifest split into a tuple-bound role profile and an inventory, hosted BOMs dev-only, `install preflight` gates `serve`; #115 COST-2 counts per run after WI-18, unlisted repos share one pool, COST-3 per change with a repo override; #117 team-level budget notices; #120 split shared merge-group CI evenly; #97 a re-added switch gets a new linked record.

- **NFR-7** was satisfied by the tooling commit: Apache-2.0 `LICENSE`, the DCO commit-msg hook and the CI check.
- **Infrastructure-bound items** (WI-28 to WI-32, WI-38, WI-39) need a Kubernetes cluster with kagent, Agent
  Substrate and agentgateway. Their code and unit tests can be written against fakes. Their acceptance evidence
  cannot be produced offline in this repo's `make check`.
- **Known limitation (WI-02):** `contract.Load` gathers every problem before applying the 100-problem cap. The
  worst case is 1000 files of 64 KiB, so memory is bounded but generous. Contract files are protected paths that
  only trusted committers can add (CON-6). Revisit if loading ever runs on untrusted trees.
- **Later-phase IDs** (RUN-7, AGD-2/4/5, INT-13/22, PIP-6/7/8/12, FLG-4–7, REC-5, SEC-7/8, COST-6, POR-*,
  INTG-2–4, NFR-10) are out of scope. Where v1 types should leave room for them (such as release stages in the
  manifest), the item notes it rather than building it.
