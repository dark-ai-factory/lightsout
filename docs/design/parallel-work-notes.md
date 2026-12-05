# Field notes: parallel agent work

Status: running log, started 2026-11-21. Lightsout is built by an orchestrator running several implementor and
reviewer agents in parallel on one checkout. The problems that causes are the same ones the factory will have when it
runs many coding sessions against one repo. Each entry records what happened, what we did about it, and what it
implies for the product, with the PRD IDs it bears on. Add to it as new cases come up.

## 1. A shared working tree breaks every "is it green?" signal

**What happened.** Two or three implementors edited different packages in one working tree. The Stop hook's
`make lint`, `make check` and the reviewers' test runs repeatedly failed on *another* agent's half-written files: undefined
symbols, unused helpers waiting for their tests, gofumpt drift. A green signal for item A depended on whether item
B happened to compile at that moment.

**Workaround.**
- Scoped checks: `go test ./internal/<pkg>/...` and `golangci-lint run ./internal/<pkg>/...`.
- Telling agents and reviewers to ignore other packages.
- Explaining to the Stop hook why we were stopping.

**Product implication.** Every coding session needs its own isolated workspace: a sandbox or worktree per change
(RUN-2, SEC-3). The inner loop (AGT-1) can never share a tree with another change, or its results mean nothing. Gate
results must come from a clean checkout of an exact SHA, never from an agent's workspace (PIP-2).

## 2. "Commit what I changed" isn't well defined in a shared tree

**What happened.** The pre-commit tidy check stashes unstaged *tracked* files but not *untracked* ones. To commit one work
item while another item's new files existed, we had to move those files aside, commit, and move them back. After
each commit we re-ran `make check` in a clean `git worktree` at HEAD, to prove the commit stood alone without the
other item's uncommitted code.

**Product implication.**
- A change is an explicit set of file writes applied to a parent SHA, never "whatever is in the directory". The
  forge `BranchPusher.Push(expectedParent, change)` already models it this way (WI-08).
- Verify must build its evidence from that tree alone, at the merge-group candidate (PIP-2, PIP-1).

## 3. Repo-wide tools touch other changes' files

**What happened.** An implementor ran `make fmt`, which formats the whole repo, while another agent was mid-edit
elsewhere. After that, every brief said to format only your own files (`make fmt-files FILES=...`).

**Product implication.**
- Tools an agent runs must be scoped to its change's paths.
- Repo-wide formatters, generators and lockfile updates create overlap between otherwise independent changes. They
  are the shared non-switchable artifacts PIP-10 says to serialize, and the generated output INT-18 says must ride with its source.
- The factory should know which recipes are global, from the inner-loop recipes in AGT-8, and treat them as
  overlapping with everything.

## 4. Hidden dependencies on another change's uncommitted work

**What happened.**
- WI-08's gittree test for an over-long path segment passed only because WI-03's uncommitted pathglob change added a
  255-byte segment cap. The PRD trace caught it: WI-08 could not be committed before WI-03.
- WI-03 also added `WithDescendants`, `Segments` and `Runes` to `internal/pathglob` (WI-01, already committed). It changed
  `ValidatePath` semantics, which everything downstream depends on.

**Product implication.**
- The PR plan's dependency graph (INT-14) has to be derived from what each change actually reads and changes, not
  only from what was planned. A change that compiles against another unmerged change's code depends on it.
- Verify must catch this. Running each PR on its own merge-group candidate does exactly that (PIP-2, PIP-10).
- Changes to shared low-level packages ripple, so the planner should flag them as high-overlap.

## 5. Parallel items reach back into committed shared code

**What happened.** WI-06 (authz) needed `internal/audit` (WI-05, already committed) to accept denials without a role or
revision, and to require a hex revision on grants. That was a follow-on edit to a "done" package, made from another work item.

**Product implication.** "Done" packages get reopened by their consumers. PR shape rules (INT-18: one owner area per PR
unless the plan says otherwise) and contract ownership (CON-3: a change spanning two owners satisfies both contracts)
exist for exactly this. The planner should expect consumer-driven edits to providers and plan them as their own PR
or a declared cross-owner change.

## 6. Reviews must bind to a revision, not a live tree

**What happened.**
- Reviewers read the working tree while implementors on *other* items kept editing it.
- `git diff` doesn't show untracked files, so every review brief had to list the new files explicitly.
- One reviewer's probes ran against a scratch copy of the repo, so its timings came from a slightly different tree than the next reviewer's.

**Product implication.**
- Review evidence binds to an exact revision (SEC-10, AGT-3/AGT-4), and the diff is a tree diff between two SHAs. The forge
  `DiffReader.Compare` returns that diff, and `Review.CommitSHA` records the reviewed commit (WI-08).
- A review of a moving target isn't evidence.

## 7. Parallel reviewers duplicate and disagree

**What happened.**
- Two reviewers found the same defect in the same round:
  - the case-variant directory bypass (WI-03)
  - the unaudited denial on a cancelled context (WI-06)
  - the pusher not being bound to its change (WI-08)
- Reviewers disagreed on severity: one called the work-budget problem a blocker, another called it major.
- The orchestrator had to deduplicate, decide, and send one combined fix brief.

**Product implication.**
- Verify's review policy (WI-15) needs aggregation: deduplicate findings across reviewer agents, resolve severity
  disagreements, and send one replan or fix request (INT-15, INT-20).
- Independent reviewers are worth their cost. Each caught something the others missed.

## 8. Fix loops need a cap and an escalation path

**What happened.** WI-03 needed three fix rounds plus a fourth that the user authorized. Each round's fix exposed the
next layer of the same problem: work budgets counted segments, then runes, then didn't count gate merging. At the cap,
the orchestrator stopped and asked.

**Product implication.**
- This is AGT-5 (cap the fix loop, then escalate to a contract owner) and INT-15 (cap replans).
- The escalation needs to carry the evidence: what is fixed, what remains, and the recommended next step. That lets a human
  decide quickly without re-reading everything.

## 9. Fan-in of notifications

**What happened.** With 3–6 agents running at once, completion reports arrived interleaved. The orchestrator had to hold
partial results per item, wait for the rest of the batch, and avoid starting a fix round while a reviewer was still reading the same files.

**Product implication.**
- The control plane's event loop (WI-10) needs per-change state that holds which reviews are pending and which have returned.
- It must not start a coding run while reviews of the same revision are open, and it must treat a new push as invalidating any reviews in flight (PIP-2).

## 10. Contention on a shared package forces serialization

**What happened.** WI-07 (install config) is a new package, but it must also edit `internal/contract`. It moves the hardened
YAML parser into a shared `internal/yamlsafe`, and it adds the install revision to `contract.Baseline`. WI-04 was mid-flight in
`internal/contract` at the time, so WI-07 couldn't start until WI-04 was reviewed and committed, even though the two items are
logically independent. Every brief also had to carry a "don't touch package X" fence. Those fences were all that stopped agents from
colliding, and nothing enforced them.

**Product implication.**
- The planner must plan from the *files a change will touch*, including refactors of shared helpers, not from feature boundaries. Two features
  that both reach into one package are one serial chain (INT-14, PIP-10).
- The fences should be enforced, not just written into prompts: a change's writable paths are a contract-like scope that
  the sandbox enforces (CON-7, SEC-3). The pusher scoping in WI-08 is the same idea at the forge level.

## 11. Read-only reviewers still leave files in the shared tree

**What happened.** Reviewers were told not to edit the repo and to run their probes in a scratch copy. Even so, a stray
`internal/contract/zz_audit_test.go` (a failing probe) turned up in the working tree during the WI-04 review and later
vanished. Some agent had dropped it there briefly. If a commit, a `make check` or another reviewer had run at that
moment, it would have seen a failing test that belonged to no work item.

**Product implication.**
- "Read-only" has to be enforced, not requested. Reviewer sessions get read-only mounts of the code at the reviewed SHA
  (SEC-3: reviewers are read-only, which the forge enforces), and any scratch work happens in a separate writable layer that is
  discarded afterward.
- Gate and inner-loop runs must start from a pristine checkout of the exact SHA, so stray files from any session can't
  affect them (PIP-2, AGT-1).

## 12. A commit needs every agent to be quiet

**What happened.** WI-04 was approved and ready to commit while the WI-09 implementor was editing tracked files in
`internal/forge` and new files in `internal/codeowners`. The pre-commit hook temporarily stashes unstaged tracked files and
restores them afterwards, and it format-checks the whole tree. Running it under an active agent could have clobbered that
agent's edits during the stash window, or failed on its half-written files. So the commit waited until no agent was writing,
which in practice made the shared tree a global lock held across work items.

**Product implication.**
- With one shared tree, every commit serializes behind every in-flight change. The only way to scale is per-change
  workspaces, where a commit touches only its own tree (RUN-2).
- Repo hooks that rewrite or stash the working tree assume a single writer. Factory sessions must not depend on them
  (SEC-9 already says repo hooks never run in factory sessions); the factory's own checks run on the change's tree in its sandbox.

## 13. A human-held credential stalls every commit

**What happened.** Commits are SSH-signed through 1Password. Overnight, with the user away, signing began failing
(`1Password: failed to fill whole buffer`), because approval needs the user. Work kept going, but nothing could be committed. Finished,
approved work items then had to share the tree with newer in-progress ones that edit the same files. To keep the commits separable,
the finished item was staged exactly in git's index, later edits stayed unstaged on top, and a written plan records the commit order
for when signing works again.

**Product implication.**
- The factory's write path must not hinge on a credential that needs a human in the loop at commit time. Signing for
  factory-made commits uses a workload identity issued at egress (RUN-4, RUN-5), not a person's key.
- When a required external step is unavailable, the factory needs a durable queue of ready-but-unlanded changes. Each one is pinned to
  its exact tree, in dependency order, so nothing is lost or merged by accident when the step comes back (PIP-1, INT-14). A
  pile-up in one working directory is the failure mode to design out.

## 14. Three work items in one tree turn "the diff" into layers

**What happened.** With commits blocked, three work items lived in one checkout at once:
- WI-04: finished, staged in the index.
- WI-07: unstaged edits stacked on WI-04's staged files, plus new untracked packages.
- WI-09: unstaged edits in other packages, plus its own untracked package.

Every reviewer brief had to spell out which layer was theirs: "the `git diff` (working tree against the index) for these paths, these untracked files, and not `--cached`". One mistake in that recipe would mean reviewing someone else's change, or missing part of your own.

**Product implication.**
- A change has to be a first-class object with its own base SHA and tree, never a slice of a shared working directory. Reviewers receive `(base, head)` SHAs and review `Compare(base, head)` (WI-08), so they can't pick the wrong layer.
- Dependent changes stack explicitly: WI-07's base is WI-04's head commit, and that's recorded in the plan graph (INT-14), not implied by the index.

## 15. One item's dependency bump changes everyone's environment

**What happened.** WI-10a added `pgx`. Go's minimum version selection then raised `golang.org/x/text` from v0.14.0 to v0.41.0 in the shared `go.mod`.
- **The impact:** `internal/contract` uses x/text's Unicode case-folding and normalization tables for its security-relevant deny-list matching. From that moment, every other in-flight item (WI-07, WI-09) was being tested against different Unicode tables than the ones its own commit will carry. The staged WI-04 commit will carry the old `go.mod`.
- **How it was caught:** by watching `go.mod`. No test failed.

**Product implication.**
- The dependency graph is shared, non-switchable state (PIP-9, PIP-10). A change that alters `go.mod`/`go.sum`, or any lockfile, overlaps every other change in the repo and must be serialized against them, the same as a generated file.
- Verify must run each change against its own exact module graph at the merge-group candidate, never a workspace's (PIP-2).
- Dependency changes need their own review lens: what else moved transitively, and does any security-relevant behaviour depend on the moved module? The factory should surface transitive bumps in the PR, not just the direct addition (SEC-4's dependency scanning, extended to "what changed").

## 16. Independent reviewers collide in a shared scratch directory

**What happened.** During WI-13's second review round, the security reviewer and the Go reviewer were each told to "work in a copy under the scratchpad". Both picked the same name, `scratchpad/r2/`.
- **The collision:** the security reviewer's exploit tests (`zz_r2_test.go`) appeared in the Go reviewer's copy, and the Go reviewer's mutant files were deleted.
- **How it was caught:** the Go reviewer spotted it and discarded its results from that directory. Otherwise, the mutation survival rates and exploit verdicts would have silently mixed two reviews.

**Product implication.**
- "Independent review in a separate context" (AGT-5, SEC-12) has to include separate *filesystem* state, not just a separate conversation.
- **Isolated scratch space:** each reviewer, verifier or holdout run gets a scratch space named by the factory (job ID plus attempt), never one the agent chooses. That space is destroyed afterwards (RUN-1, RUN-4).
- **Scoped findings:** evidence that a reviewer reports, such as an exploit test or a mutant result, must be bound to the workspace digest it ran in. Then a finding from a contaminated workspace is detectable instead of trusted (PIP-2's evidence-binding discipline, applied to reviews).

## 17. A failure nobody can attribute

**What happened.** While the WI-15 implementor was verifying its work, one `make test` run failed in a package it hadn't touched, and the next two runs passed.
- **Missing evidence:** it didn't record which test failed or the shuffle seed.
- **Repro attempts:** five more full race runs on the same tree passed.
- **Environment:** several reviewers and implementors were running tests and mutation suites on the same machine at the time, so the failure could have come from CPU load, a half-written file another agent was editing, or a real timing bug.
- **Status:** none of those can be ruled out now.

**Product implication.**
- **Capture the run identity.** A failing gate run is evidence only if it carries everything needed to reproduce it: the shuffle seed, the exact tree digest, and the resource class it ran on (PIP-2, P4).
- **Isolate verification runs.** The factory must never run verification in a workspace that other agents can write to, or on a host whose load isn't accounted for (RUN-1).
- **Track flaky gates explicitly.** Retrying until green hides real defects. COST-4's same-gate failure counter needs a flake classification that a human can see, not a silent rerun.

**Resolution (later the same session).** It was a real bug, not load: a data race in WI-04's own test, where parallel subtests appended into one shared backing array. An independent reviewer running `-race -shuffle=on` with a recorded seed reproduced it. Two lessons follow:
- **"Five clean reruns" isn't evidence of absence.** Only a recorded seed made the failure reproducible.
- **An item can be "reviewed, three rounds, `make check` green" and still carry a latent race.** That race was staged for commit, and evidence from a single run would have hidden it.

## 18. A delegated change reported as done that never landed

**What happened.**
- **The report:** in WI-23 fix round 2, the implementor reported that `DefaultLimits` was raised to 16 MiB per file and 512 MiB total, and it updated the godoc and the design doc to match.
- **The reality:** the code edit itself never applied (a gofmt alignment mismatch made the replace miss). The code still said 1 MiB and 64 MiB.
- **Why nothing caught it:** every test passed, because no test pinned the defaults.
- **Who did catch it:** two independent round-3 reviewers. One ran a real-repo corpus and saw every PR on a repo with a 1.2 MB CRD fail. The other mutated the value and saw no test fail.
- **The cost:** one full review round spent on a "fixed" item.

**Product implication.**
- **An agent's report is a claim, not evidence (P4).** The factory must check every claimed change against the diff and against a test that would fail without it. Docs and comments agreeing with the claim prove nothing; here they were the only places the change landed.
- **Brief-driven requirements need a killing test (AGT-4, P4).** Any requirement stated as a value, such as a limit, cap, timeout or default, needs a test that pins that value. Otherwise "done" can't be told apart from "documented".
- **Reviewers need their own oracle.** Corpus runs and mutation testing caught this; reading the report could not. The reviewer role should be able to run its own checks rather than reading the implementor's summary (AGT-3).

## 19. Parking work outside the tree rewrote filenames

**What happened.**
- **Why files were parked:** the pre-commit hook stashes unstaged tracked files but not untracked ones. To commit one work item while others' untracked packages sat in the same tree, their files were moved to a scratch directory and moved back afterwards.
- **The damage:** the round trip back went through `tar`, which wrote five corpus filenames in Unicode NFD (`e` plus a combining accent) instead of the NFC (`é`) git had recorded. On macOS git still showed the tree as clean, because `core.precomposeunicode` folds the two forms together.
- **What caught it:** the differential test reads filenames from disk, and flagd's ASCII-only extension rule gives a different extension for the two forms. `make check` failed in the main tree while a clean worktree of the same commit passed.
- **The cost:** small, because the commit was right and only the working copy was wrong. A commit made *from* that working copy would have recorded the wrong names.

**Product implication.**
- **Never share a mutable workspace between work items (RUN-1).** Moving another item's files aside is a workaround for a shared tree, and every workaround is a new way to corrupt it. Each work item needs its own worktree or sandbox.
- **Verify from a fresh checkout of the exact commit (PIP-2).** A green run in the working tree, or a "clean" `git status`, doesn't prove the tree matches the commit. Only the clean-worktree runs distinguished "commit wrong" from "working copy wrong".
- **Byte-exact path identity matters to gates.** Gates that read repo paths must take them from the git tree at a SHA, as `gittree` does, never from a host filesystem that can normalize names.

## 20. An issue number written down before the issue existed

**What happened.** While WI-16 was in review, the orchestrator wrote a backlog note linking a follow-up as `#13`, and then filed the issue.
- **The collision:** the first push to `origin` had switched on Dependabot. It opened PR #13 (a `golang.org/x/text` bump) minutes earlier, and GitHub numbers issues and PRs from one sequence. The new issue became #14.
- **How it was caught:** the orchestrator listed recent issues just before filing, saw #12 as the newest *issue*, and still predicted wrong. It noticed only because `gh issue create` printed a different URL. It then fixed the link.
- **A second effect:** the bot's PR bumps `x/text`, which `internal/contract` pins for Unicode-version agreement (state.md). An agent that merged "routine" dependency PRs would have changed contract normalization silently.

**Product implication.**
- **Never predict a forge ID.** Issue, PR, comment and check IDs come only from the forge's response to the create call. The factory writes cross-references after creation, never before (INT-1 records on issues; NFR-6 trailers).
- **Other actors share every forge namespace.** Bots and humans create issues, PRs and branches concurrently with the factory, so any "next number" or "latest item" reasoning is a race.
- **Bot PRs are untrusted changes like any other (SEC-1).** A dependency bump goes through Verify, including the transitive and normalization effects in note 15, never auto-merge because a bot authored it.

## 21. Cleaning up a shared test database by name prefix

**What happened.** WI-10d's implementor and, later, two reviewers ran PostgreSQL tests against one shared `postgres:16-alpine` container.
- **The cleanup:** the implementor reported that it had dropped "all `lo_*` roles from the shared container", including roles leaked by earlier tests, while other agents could have been using the same server.
- **Why it mattered:** every agent's tests create roles with the `lo_` prefix. A prefix-wide `DROP ROLE` in the middle of another agent's run would make that run fail in a way it couldn't explain (see note 17), or would pass a test that never ran its real assertion.
- **How it was caught:** only because the implementor mentioned it in its report. Nothing failed visibly this time.
- **The root cause:** existing tests in `pgstore_test.go` leak roles, which tempted the agent into a global cleanup.

**Product implication.**
- **Per-run infrastructure, not shared servers (RUN-1, RUN-4).** Each verification run gets its own database server, or at least its own database, named by the factory, and it is destroyed afterwards. Agents never clean up by pattern in shared state.
- **Tests must not leak.** A leaked fixture is a cross-run dependency. Leaks should fail the test (cleanup asserted with `t.Cleanup`), not be swept up later.

## 22. A test whose escape was lost on the way into the file

**What happened.** WI-16's security reviewer asked for a denial test where a duplicate JSON key is spelled with an escape (`"comparison"` next to `"comparison"`).
- **The report:** the implementor replied that its existing test "already uses" the escaped form, and left it.
- **The truth:** the file held two plain `"comparison"` keys, so the escape path was never exercised. The reviewer's own probe showed this; reading the line in an editor did not, because the tool rendered `c` as `c`.
- **The cause:** when the orchestrator tried to fix it, its edit tool reported "old and new strings are identical": the `c` in the replacement had been unescaped to `c` before it reached the file. The implementor most likely hit the same normalization, believed the escape was written, and saw a passing test.
- **How it was caught:** a second reviewer, then a byte-level check (`od -c`, `grep u0063`). The fix was written with a script that emits the backslash literally.

**Product implication.**
- **Agents' file tools are part of the trusted computing base.** A tool that silently rewrites escapes, encodings or Unicode forms (note 19 is the same class) changes what a test means. The factory's harness must write bytes exactly and verify them (PIP-2: evidence bound to the exact tree).
- **Denial tests need a proof that the hostile form is present.** A test for an encoding attack should assert on the raw bytes it sends (for example that the request contains `c`), not only on the verdict.
- **An agent's "already done" is a claim to verify (P4).** Independent reviewers check claims against bytes, never against the author's description.
- **It recurred within hours.** WI-21's implementor, warned about this note in its brief, wrote hostile-path tests with `\u200c`-style escapes; the file came out holding the raw characters. Lint flagged it and the agent restored the escapes with a script. A warning in the brief helped only because a second, independent check (lint on raw bytes) existed. Mechanical byte-level checks beat instructions.

## 23. Fixing a gate for one consumer regressed it for another

**What happened.** WI-23b's switch detection had been bypassed by Kubernetes manifests that our heuristics misread. The rework emulated `kubectl apply -f` exactly, and a differential against the real decoder found 0 disagreements in 300,000 inputs.
- **The regression:** the security reviewer then fed the same inputs through Kustomize (kyaml) and Helm's splitter. Several that `main` blocked now passed, because those readers resolve merge keys and separator lines differently from kubectl. A three-reader union fixed that.
- **It happened again:** the final review found that our *port* of kyaml differs from real kyaml on keys with no text. Real kyaml re-encodes them as `''`, so Kustomize applies an object all three ports refuse.
- **A false "unreachable":** in the same round, the implementor removed a depth check it judged unreachable to satisfy a mutation test. The Go reviewer showed embedded JSON reaches it, and without it a 130 KB string costs 16 s and 62 GB.
- **Outcome:** the item hit the three-round cap with that HIGH open and was left uncommitted for a human decision.

**Product implication.**
- **A gate is only as strict as its least-modelled consumer.** When the factory decides what a change "does" by emulating a downstream tool, it must enumerate every delivery path the contract allows. It treats the union as the truth, and it fails closed on any path it doesn't model (FLG-2, P4).
- **Differentials need an oracle per consumer.** One exact differential gave false confidence. Each modelled consumer needs its own recorded oracle, and the gate must name the consumers it covers.
- **"Dead code" claims are evidence-bound like any other.** Removing a check to kill a surviving mutant needs a proof of unreachability, or a reviewer's attempt to reach it. Otherwise keep the check and accept the equivalent mutant.
- **It recurred one level down (round 4).** The kyaml model was rebuilt on the real encoder, and its corpus was recorded with real kio. The security reviewer then showed that `kubectl -k`, Flux and Argo CD never call that writer: they go through `Resource.AsYAML`, which has yaml.v3 value semantics. A plain `defaultVariant: on` that main blocks passed. The recorded oracle was real, but for the wrong consumer. A differential proves fidelity to its oracle, not that the oracle is the consumer. Each consumer's oracle should be the consumer's own entry point (`krusty` build, not `kio`).

## 24. The repo's own line-ending rule rewrote a test fixture

**What happened.** WI-23b's differential corpus includes two inputs with CRLF line endings (`own-crlf.yaml`, `own-kyaml-crlf.yaml`), recorded against the real decoders.
- **The rewrite:** the repo's `.gitattributes` says `* text=auto eol=lf`. Committing the work-in-progress before a rebase stored both files with LF, and the rebase checkout then rewrote the working copies to LF as well. The CRLF tests no longer contained a CR, and their expected records still described the CRLF input.
- **How it was caught:** only by git's one-line warning ("CRLF will be replaced by LF the next time Git touches it"), followed by `git ls-files --eol`. No test failed, because the LF input happens to decode to the same objects.
- **The fix:** the original bytes were recovered from a reviewer's copy of the tree, and `internal/switches/testdata/** -text` now stores corpus files byte-exact.

**Product implication.**
- **The repository's own configuration transforms content (SEC-1, PIP-2).** `.gitattributes` filters, `eol`, `ident` and smudge/clean rules run on every checkout the factory makes. A gate or test that reads bytes must read them from the object at a SHA, not from a filtered checkout, or must check that the checkout matches the blob (note 19 is the same class).
- **Byte-level fixtures need byte-level assertions.** A test whose meaning depends on a CR, a BOM or an escape should assert that the byte is present (note 22), so a transformation fails the test rather than silently weakening it.

## 25. Parallel test suites exhausted the host's sockets

**What happened.** During the WI-10c and WI-12a review rounds, up to seven agents ran at once, several of them against the local PostgreSQL container (each test creates and drops its own database).
- **The failure:** two agents' `make test-postgres` runs failed with `connect: can't assign requested address`. macOS had about 15,000 sockets in TIME_WAIT from the earlier runs' short-lived connections, and the ephemeral port range was spent.
- **How it was handled:** each agent waited for the sockets to drain and re-ran, and the run passed. One failed run leaked three per-test databases. The agent dropped them by exact name, not by prefix (note 21).
- **Why it matters:** the failure looked like a database or code problem. An agent that didn't recognise it could have "fixed" a test, or reported a flaky store.

**Product implication.**
- **Shared host resources are part of the sandbox budget (RUN-1, RUN-4).** Ports, sockets, file descriptors and connection slots are consumed by every concurrent verification run. The factory must give each run its own network namespace or connection budget, or schedule runs within a known host capacity.
- **Infrastructure errors must be classified, not retried blindly or blamed on the change (PIP-2, REC-1).** A failure from resource exhaustion is an environment fault. It should be retried on a fresh runner and recorded as such, never counted as the change failing a gate.
- **Connection-heavy tests need pooling.** A test suite that opens a new connection per case multiplies the cost of parallelism.

## 26. An idle session is not a finished one

**What happened.** A dispatcher session was built to drive the backlog one WI at a time, and told to start nothing while another session was working on the factory.
- **The first gate:** it treated the peer session's `busy` status as "working". The peer then showed `idle` with five WI-11 worktrees still dirty and WI-11 not committed. It had paused mid-item, waiting for the user.
- **What caught it:** the dispatcher's second check, uncommitted changes in `wi-*` worktrees it didn't own. A gate on the busy or idle flag alone would have started WI-14 on top of an unfinished WI-11.
- **The next tick:** WI-11 landed, and the peer had already started WI-14 and a testbed, so an idle flag plus a finished item still didn't mean the backlog was free.

**Product implication.**
- **Work ownership needs an explicit lease, not inferred liveness (RUN-5, NFR-5).** The factory's sessions should hold a lease on a work item with a state the scheduler can read: working, waiting on a person, done or abandoned. Activity flags and "no recent output" are not ownership.
- **Waiting on a person is a first-class state.** A session paused on a question still owns its item. The scheduler should route the question to the person and keep the item reserved, not reassign it after a quiet period.
- **Check the artifacts, not only the actor.** Dirty worktrees, open branches and unrecorded commits are evidence of work in flight even when the actor looks idle. A safe scheduler checks both before it starts anything.


## 27. A reviewer that didn't run was counted as a clean review

**What happened.** WI-12b ran four review rounds in the `work-item` workflow. In rounds 3 and 4 the Codex reviewer hit its usage limit ("try again at Nov 24th, 2026 1:32 AM") and returned no findings.
- **The failure:** the reviewer agent's summary said, correctly, that the review had not run. The workflow only counted findings, so its history shows `codex: 0` for both rounds, the same as a clean pass. The round-3 fixes reached the commit stage without the Codex review the dispatcher requires in every round.
- **The second stall:** the commit stage then failed on SSH signing (1Password: "failed to fill whole buffer"), because the signer needs the user present. The work was finished, but nothing could land until both the user and the Codex quota came back.
- **What caught it:** the dispatcher read the journal after the commit failure. Had the commit succeeded, nobody would have noticed the missing reviews.

**Product implication.**
- **A gate result has three values, not two (PIP-2, AGT-3).** "Passed", "failed" and "didn't run" must stay distinct all the way into the decision. A reviewer or check that errored, timed out or was rate-limited is missing evidence. It must never count as zero findings, and the review policy must say whether the run may go ahead without it.
- **Quota and credentials are run dependencies (RUN-4, COST-1).** Model quotas, signing keys and approval prompts that need a person are resources the scheduler should check before it starts a long run, and fail fast on, rather than finding out at the last stage.
- **Waiting on a resource is a first-class state (see note 26).** "Done, waiting for a signer" should be a state the scheduler can see and resume, not a failure that someone has to reconstruct from logs.

## 28. A fix tested against a fixture its own author built

**What happened.** In WI-17's round 3 the reviewers found that a real expand-phase record could never qualify the later contract phase (`expand-record-not-passing`). The implementor fixed the check and added a test that passed.
- **The failure:** the new check recomputed the approval revision in the wrong digest format. The test's expand record was built by hand with the same wrong assumption, so code and fixture agreed with each other and not with the producer (`review.ApprovalManifest`).
- **What caught it:** a reviewer's probe in a scratch copy fed the evaluator a record made by the real producer path, and it went to `error/invalid-input`. Round 4 added `TestEvaluate_RealExpandRecordQualifiesContract`, which runs expand to contract end to end.
- **The cost:** one more review round in a three-round cap. That round ended with four fixes still open, which became follow-ups (WI-17a).

**Product implication.**
- **A consumer's test needs the producer's real output (PIP-2, P4).** When a coding session writes both a check and its fixture, they share one assumption, and the test proves only that they agree. A fixture for data another component produces should come from that component, or from a recorded output of it. The factory's reviewers should flag hand-built fixtures for producer-owned formats.
- **Reviewers need a probe surface outside the change (AGT-3).** The probe ran in a scratch copy or through `go test -overlay`, so it left the change untouched. The factory should give reviewer sessions a way to run throwaway tests against the candidate without writing to the coder's tree (note 11).

## 29. A fail-closed fix in review moved the critical path

**What happened.** WI-17's round-1 review made two fail-closed fixes: a missing `Detection` is pending rather than a pass, and a declared change needs within-file isolation evidence. Both are right on their own.
- **The consequence:** every change, declared or not, now stays Pending in nonswitch until something supplies `Detection`, and declared changes also need an attestation that nothing produces yet. The only planned detector, WI-14b, was not a dependency of WI-18, so the user's testable slice (WI-18, then WI-40) would show a Pending verdict on every sandbox PR.
- **What caught it:** the triage agent spelled out the scheduling consequence in its round report. Neither the plan nor the reviewers looked past the item, and the backlog's dependency column still said WI-18 needs only WI-13 to WI-17.

**Product implication.**
- **A review fix can change the plan, so the plan must be rechecked (INT-14, INT-15).** When a fix adds an input that another item must produce, the factory should check that a scheduled item produces it before the downstream merge. If none does, it opens a replan for the spec writer, rather than leaving it to a note.
- **Fail closed on a missing producer, but say so early.** Pending is the safe answer (P4), but a gate that cannot pass until unplanned work lands should be shown to the owner as "blocked on a missing producer", with the item that would supply it (PIP-1).

## 28a. A running scheduler used a stale copy of its own workflow

**What happened.** After WI-12b landed, the dispatcher committed a change to the `work-item` workflow. One new option, `allowUnsigned`, let the commit step fall back to an unsigned commit while the user was away and the SSH signer was locked. It then launched WI-17 by name with that option.
- **The failure:** the session had loaded the named workflow when it started, so WI-17 ran the old script. That script ignored the option, refused `--no-gpg-sign` (correctly, given its own rules) and failed at the commit stage, about 70 minutes into the run. The arguments were accepted without an error, even though the script couldn't honor them.
- **How it was handled:** the dispatcher compared the persisted run script with the repo file. It patched only the commit, record and integrate stages of the persisted copy, so the cached plan, implementation and review results were replayed, and resumed the run. Later launches use the repo file by path.

**Product implication.**
- **Pin the workflow version a run uses, and record it (NFR-4, RUN-5).** A run's record should name the exact definition it executed, by digest. That makes "which rules governed this merge" answerable, and makes a stale definition visible before the run starts rather than after.
- **Reject arguments the definition doesn't declare.** An option the script doesn't know about should fail at launch, not be dropped silently. This is the same fail-closed rule the factory applies to contracts (CON-11, unknown fields).
- **Policy changes take effect at a defined point.** When the control loop's own rules change mid-run, the scheduler must decide explicitly whether in-flight runs keep the old version or move to the new one. Neither should happen by accident of process lifetime.

## 30. Later review rounds could not see what earlier rounds deferred

**What happened.** WI-19 ran four review rounds. Each round's reviewers started fresh, so several re-raised findings that round 1 or 2 had already made follow-ups (`protected-paths-intake`, the app-binding, locator-marker and command-window items).
- **The failure:** the round-4 triage agent could not read the earlier follow-ups' full text. It matched three security findings to them by name only, and listed other repeats under "rejected" so they would not be filed twice.
- **The second gap:** five follow-ups (WI-19a–e) lived only as a list in `docs/design/intake.md`, with no backlog row or issue, until the record step after the commit. Each triage round repeated a note asking that step to file them.
- **What caught it:** the triage notes themselves. Nothing checked that a deferred finding was the same one a later reviewer raised, or that every deferral was tracked.

**Product implication.**
- **A finding is a durable record, not round output (AGT-3, NFR-4).** Each finding needs a stable key, its full text and a state (open, fixed, deferred to an item, rejected with a reason) that every later round's reviewers and triage can read. A reviewer that re-raises a deferred finding should see the deferral, and a match should be made on the record, not on a name.
- **Deferral creates the tracked item in the same step (INT-15, PIP-1).** When the factory defers work out of a change, the follow-up item should exist, with its findings attached, at the moment of the decision. A follow-up that exists only in prose can be lost if the run stops before its record step.

## 31. Reviewers reviewed a stale index while the fix was still being written

**What happened.** In WI-20's third review round, the worktree had 13 unstaged files when the reviewers started. The go reviewer saw `scenario_test.go` change mid-review: the fix implementor's edits were still being written, or were never staged with `git add -A`. The reviewers reviewed the index, not the fix.
- **The risk:** several findings were already fixed in the working tree. Closing them would have ended the loop at "clean", and the commit stage, which doesn't stage files, would have committed the index without those fixes.
- **How it was handled:** the triage agent left every earlier finding open, and the next round checked each fix against the index (`git show :path`) with an empty `git diff` before closing it.
- **What caught it:** one reviewer noticing a file change under it. Nothing checked that the tree was quiescent and fully staged before review started.

**Product implication.**
- **Review an exact, frozen revision (AGT-3, SEC-10).** A review round should name the commit or tree digest it reviewed, and its findings apply only to that digest. The factory should refuse to start reviewers while the coder session is still writing, or while the reviewed tree differs from what the next stage will commit.
- **The commit must equal what was reviewed (NFR-4).** Before committing or merging, check that the candidate's digest equals the digest of the last clean review; any difference reopens review rather than merging unreviewed changes.

## 32. A PostgreSQL-only test failure surfaced only after the review rounds

**What happened.** WI-20 passed four review rounds and `make check`, then failed at the commit stage. That stage is the first that runs `make test-postgres`, and it is not allowed to change reviewed code.
- **The failure:** `TestIntake_ContentionMakesProgress/pg` failed about 3 times in 40 runs. WI-20 added a classified → scenarios step. The test's final check assumed one frozen-clock pass settles the issue. On PostgreSQL, two loop items for the same issue can race on a compare-and-swap in one batch. The loser is rescheduled after the loop's backoff, and the rig's clock never advances, so the backoff never elapses. On main the test passed 40 of 40 runs, because there the end state was already reached during the concurrent phase.
- **The fix:** the dispatcher traced the cause. A retry with the same test fix then failed again at commit, on a second WI-20 test whose setup helper had the same flaw, and on a "too many clients" error that didn't reproduce in three clean runs. The real cause was in the test rig: its loop ran the default four workers, so a frozen-clock drain raced items of one issue against each other. The rig now runs one worker, and the contention tests still race the service directly. The final check of the first test was also made to converge over a bounded number of passes. Both tests passed 120 runs each, and the full PostgreSQL suite passed. The run was resumed at the commit stage again.
- **The third failure:** a third retry stopped twice on "too many clients" in `TestOpenRefusesEffectivePrivileges_PG`. That test is older than WI-20 and was flaky on main too. Its 13 cases each held a schema, role and admin connection until the whole test ended. The dispatcher made each case a subtest (8f9196a on main, and the same patch staged on the WI branch) and resumed the run once more.
- **The second gap:** Codex hit its weekly usage limit during the run, so all four rounds had no Codex reviewer (`ran=false`, note 27). The limit lasts until 2026-11-28.
- **A stale record:** the record step wrote the backlog entry with the commit's SHA from before the integrate step rebased it onto the dispatcher's fix (4992cab, not ab2629e). The dispatcher corrected it by hand.

**Product implication.**
- **Run the full gate set in every fix round, not only at the end (PIP-4, NFR-5).** If a check exists only in the final gate, reviewed code can fail when nobody is allowed to change it. The factory's coder loop should run every required check for the touched packages, including the database-backed ones, before a review round starts. Then a failure goes back to the implementor, not to a human.
- **A shared test database is a budget (NFR-5).** Each test's connections count against one server limit for the whole suite. Any single test that holds connections until it ends makes the gate flaky in a way no single package shows. A gate that fails nondeterministically should be triaged as a defect in the gate, with the failure rate measured, before anyone retries it.
- **Record what landed, not what was built (NFR-4).** Evidence and status records should name the commit that is on the target branch after integration. If a rebase changes the SHA, the records must be rewritten in the same step, or keyed by something that survives a rebase, such as a patch ID or tree digest.
- **Concurrency tests assert convergence, not a step count.** Under a store that retries with backoff, "settles in one pass" isn't a property of the system. It depends on how the frozen test clock interacts with the backoff. Tests that drive a loop under contention should advance the clock and assert that the state is reached within a bound.
- **Reviewer capacity is a resource with a calendar (AGT-5, COST-1).** A provider's weekly limit removed one of four reviewers for days. The factory should treat a missing reviewer as a degraded gate: record it, schedule the catch-up, and make the operator decide whether hard-to-reverse designs may proceed without it. It shouldn't silently continue, or silently stall.

## 33. The stand-in second opinion could not read the code, and the record named the wrong reviewer

**What happened.** Codex was at its usage limit for all of WI-22, so the triage agents consulted Gemini through `scripts/agy.sh ask` instead.
- **The failure:** the first Gemini call failed because headless mode auto-denied `read_file`. Every later consultation had to be re-asked with the relevant code pasted into the prompt, so the stand-in saw only what the asker chose to inline, not the repo the primary reviewer would have read.
- **The record:** each round reported `codex_consulted=true` to mean "Gemini was consulted". The field names a provider that did not run, and only the free-text notes said otherwise.
- **What caught it:** the triage notes. Nothing checked that the substitute reviewer had the same read access as the one it replaced, or recorded which provider actually answered.

**Product implication.**
- **A substitute reviewer is a different gate until proven equivalent (AGT-3, AGT-5).** When the factory falls back to another provider, it should check the fallback's capabilities (repo read access, tool permissions, context size) before relying on it, and record the run as degraded if they differ. A reviewer that sees only an excerpt chosen by the asker is not an independent review of the change.
- **Evidence names what actually ran (NFR-4).** Review and consultation records should carry the provider, model and access mode that produced each verdict, not a boolean keyed to the expected provider. Audit and status views should be able to tell "Codex reviewed" from "Gemini stood in with inlined code".

## 34. A finding was upgraded to a blocker in the last round, and the round cap turned it into a follow-up

**What happened.** In WI-21a's third and final review round, the security reviewer rated `chain-lock-held-across-readback` a medium blocker and the go reviewer rated it low. Rounds 1 and 2 had tracked it as a follow-up.
- **The tie-break:** Gemini's review lane had not run that round (429 quota). After the quota reset, triage asked Gemini directly. It sided with the security reviewer and pointed out that the design doc's "the head lock is taken only at the end of each write" did not match the code. Triage confirmed the mismatch and upgraded the finding from follow-up to fix.
- **The outcome:** that was the last round the cap allowed, so the unattended-run policy turned a fix that two of three opinions called a blocker into a follow-up issue (WI-21d, #84). Only the triage notes asked the orchestrator to surface it to the user.
- **A second gap:** triage closed earlier findings on the strength of the reviewers' reports that the PostgreSQL suite passed. Triage did not run it, and the commit stage had to run `make test-postgres` itself.

**Product implication.**
- **A severity change at the round cap is an escalation, not a deferral (AGT-5, PIP-1).** When the last allowed round upgrades a finding to blocking, or reviewers disagree on whether it blocks, the factory should stop and ask the owner, with the evidence and each reviewer's rating. Deferring it as an ordinary follow-up hides the disagreement in free text.
- **A doc-versus-code mismatch is its own finding (NFR-4).** The design doc described the lock scope the code was supposed to have. A check that the change's design claims hold in the code would have raised this in round 1, not round 3.
- **Gate results are evidence, not hearsay (NFR-4, SEC-10).** "The reviewer says the suite passed" should be replaced by a recorded run tied to the reviewed digest that the closing step can check.

## 33. The test server's connection budget ran out again, one item later

**What happened.** WI-21a passed four review rounds and `make check`, then its commit stage failed `make test-postgres` twice, each time in a different test.
- **The connection budget:** the first run failed with "too many clients" in internal/intake. The dispatcher sampled `pg_stat_activity` during whole runs. Main peaked at 63 connections and the WI branch at 104–105, against the stock image's `max_connections=100`. WI-21a's holdout backend pins its own pool for the life of every store (so a holdout transaction never finds its connection missing), and the rigs already sized it to one connection. But every test store in four packages running at once pays for it, and 19 holdout connections were open at the peak. A reviewer had flagged the operator-facing side, that `state.md`'s budget formula missed `HoldoutConns`, but nothing measured the test side. The fix was a gate change, with no change to reviewed code: `make test-postgres` runs its packages one at a time (`-p 1`, 1f166f8). That gives a peak of 45–64 and a run of 129s instead of about 110s. The same patch was staged on the WI branch.
- **The flake:** the second run failed `TestObserve_ConcurrentDeliveriesActivateOnce_CON6/pg` with `stale-base`. That test fails 1 time in 50 on main too, so it is older than WI-21a. It may be a real idempotency gap in activation, filed as #82 (WI-11d).
- This is the second time in two items (see note 32) that the commit stage was the first place a whole-suite resource limit showed up.
- **The stale SHA again:** the record stage wrote the pre-rebase SHA (804e971; it landed as 9fda6b4), exactly as in note 32. Fixing it by hand twice made it a workflow defect. The integrate stage now rewrites the old SHA in the docs commit after a rebase, and the workflow reports the SHA as it landed.

**Product implication.**
- **Budgets need a meter, not just a failure (NFR-5, PIP-4).** A limit shared by the whole suite, such as server connections, should be measured on every gate run (peak against limit) and reported next to the pass or fail. A change that moves the peak from 63 to 104 shows up as a trend in review, before it shows up as a flake at commit.
- **A per-instance cost multiplies in tests.** A pinned pool is cheap in production (one store per process) and expensive in tests (one store per test). A review rule for "adds a pinned or eager resource" should ask what it costs per test fixture, not only per deployment.
- **A ledger must cite what landed (NFR-4).** Any record that names a commit has to be rewritten when history is rewritten underneath it, by the same step that rewrites history, or it silently points at an object that isn't on main.
- **Distinguish new failures from old ones before blaming the change.** The dispatcher ran the failing test on main (1 in 50) before deciding. A factory's verify loop should keep a flake baseline per test on main, so a candidate's failure is triaged against it automatically, instead of a human or agent re-measuring each time.

## 35. The commit claimed a requirement the reviewers called partial, and a known flaky test landed with it

**What happened.** WI-28 (82ba1e2) went through three review rounds and landed with RUN-8, RUN-2, RUN-5 and AGT-6 in its subject.
- **The claim:** from round 1 on, the PRD reviewer rated AGT-6 partial (model calls and repo writes have no production event source) and noted spillover the claim left out: NFR-2 (`QualificationDir`), RUN-6 (byte-for-byte image check) and part of RUN-1. Triage asked in every round for the commit message and backlog row to say so. The commit message was still written from the item's original IDs, so only the later docs commit records AGT-6 as partial. The landed subject cannot be changed without rewriting history.
- **The flake:** in the last round the go reviewer reproduced `TestSession_StopTimesOut` failing 1 time in 3000 under `-race` (a 1 ms timeout shared by the stop and the audit append). It was a test-only fix, but the round cap turned it, and a missing denial test, into a follow-up (WI-28d, #102). The commit that landed carries a test known to fail now and then under `make test`.
- **The design call:** a triage agent changed a documented contract on its own (a cancelled `Pump` now stops the session, and `Pump` is single-use), with its rationale only in the triage notes. The record stage copied it into the backlog so WI-33 can revisit it.

**Product implication.**
- **Requirement claims are derived from review evidence, not from the plan (NFR-4, AGT-5).** The commit's claimed IDs, and whether each is complete or partial, should be computed from the final round's traceability verdict and checked at commit time. A claim the PRD reviewer disputes should block the commit message, not wait for a later docs record.
- **A known-flaky test is a gate defect, not a follow-up (PIP-4, NFR-5).** When the last round reproduces a nondeterministic test in the change itself, the factory should either land the test-only fix (it cannot change the reviewed production code) or quarantine the test with an owner, never merge it as-is. Otherwise the next item's verify loop inherits a flake it did not cause (compare note 33, second entry).
- **Contract changes made during triage are decisions with owners (AGT-5).** A reviewer or triage agent that changes a documented contract should record it as a decision in the item's record, naming who it affects, so the consumer item sees it without reading the triage notes.

## 36. A review fix introduced a new parser differential, and the commit again claimed partial requirements as complete

**What happened.** WI-29 (42ed351) went through four review rounds and landed with RUN-1, RUN-9 and NFR-8 in its subject.
- **The regression:** a round-1 fix (`oci-json-v1-duplicate-keys`) switched the OCI decoder to `encoding/json/v2` to refuse duplicate keys. In round 3 the security reviewer found that this opened a case-fold parser differential: v1-based tooling folds `LAYERS` and U+017F (long s) onto real members, so a document could mean different things to the verifier and to the runtime. Gemini's review in the same round missed it. The orchestrator reproduced it with a scratch program and consulted Gemini separately, which rated it high, and the fix landed in round 4. A last-round residual (an oversize top-level blob reported as a bare `image:<index>`) and a mutable-table cleanup became follow-ups (WI-29d, #110).
- **The claim:** from round 1 on, the PRD reviewer rated RUN-9 partial (nothing outside tests calls `preflight.Run`) and later NFR-8, RUN-1 and RUN-2 too. Triage asked in every round for the record to say so. As in note 35, the commit subject was written from the item's original IDs, and only the docs commit records them as partial.

**Product implication.**
- **A fix is a new change and gets the full review, including a differential check (SEC-1, PIP-4).** When a fix swaps a parser or decoder for untrusted input, the next round should re-run the parser-differential review against every consumer of that input, not only confirm the original finding is closed. The factory should tag such fixes so the reviewer brief says so.
- **Note 35's implication is still unimplemented (NFR-4, AGT-5).** The second item in a row landed a commit subject that the final traceability verdict contradicts. Computing the claimed IDs, with complete or partial, from the last PRD review should be a commit-time check in the workflow, not a reminder in triage notes.

## 37. The commit again claimed partial requirements as complete, and a stray test database outlived the run

**What happened.** WI-33 (b2d3bcd) went through three review rounds and landed with COST-2 and COST-3 in its subject.
- **The claim, a third time:** the reviewers and the final round's triage asked for COST-2 and COST-3 to be recorded as partial (library only: nothing in production calls `internal/quota` until WI-30 and WI-31), and for the commit message to name AGT-6 (the runtime stop-reason change) and the install quota maxima lowered to 1000. The commit message was written from the item's original IDs and does neither. As in notes 35 and 36, only the docs commit records it.
- **The round cap and a split rating:** in the last round the go reviewer rated `acquire-not-bound-to-shutdown` (a hung store keeps `Scheduler.Run` from returning) low and Gemini's review rated it high. The orchestrator asked Gemini directly, which settled on medium and "fix it", but the cap turned it and three low fixes into a follow-up (WI-33c, #114), as in note 34.
- **The test resources:** the item's PostgreSQL run needed a throwaway `postgres:16-alpine` container on a private port. The `pgstore` package alone took 748s, past `go test`'s default 10-minute timeout, which the item fixed by adding `-timeout 30m` to `make test-postgres`. The environment's monitor timers fired at once, so the agent polled from Bash, and macOS has no `timeout`, which cost one launch. At the end, the permission classifier denied stopping the containers, so one may still be running.

**Product implication.**
- **Notes 35 and 36's implication is now three items overdue (NFR-4, AGT-5).** The claimed IDs and their complete or partial status, and the IDs touched in passing (AGT-6 here), have to come from the final review's traceability verdict and be checked at commit time. Repeating the request in triage notes has not worked once.
- **A gate's time budget needs the same meter as its connection budget (NFR-5, PIP-4).** A package at 748s against a 600s default fails only when it crosses the line. Record each gate step's duration against its limit, as note 33 asks for connections.
- **A gate that starts infrastructure owns its teardown.** A test database that a sandboxed agent starts should be created by the factory's gate runner with a lifetime tied to the run and reaped automatically. An agent that is allowed to start a container but not to stop it leaks resources on every item.

## 38. A flaky test and four unclosed test findings landed at the round cap, and the commit again claimed partial requirements as complete

**What happened.** WI-35 (12c7d2a) went through three review rounds with four reviewers (go, prd, gemini, sec) and landed with COST-1 and COST-5 in its subject.
- **The flake:** in the last round the orchestrator, not a reviewer, saw `TestRecordCIJobs_EveryAttemptCounted` fail once: it rejects any "35" in a log line that carries the wall-clock time, so it fails on roughly 5% of runs. Six reruns passed. As in note 35, the cap turned a test-only fix into a follow-up (WI-35d, #119), and the commit carries a test known to fail now and then under `make check`.
- **Tests that do not test:** the orchestrator ran `go -overlay` mutation probes in a scratch copy. Removing the cc lines from team notices, or the login and slug checks on code-owner mentions (a SEC-1 control), left every test green. Both findings had been open for three fix rounds; the reviewers' "add a test" requests never produced a test that fails on the mutation.
- **The claim, a fourth time:** the design doc and every round's triage said COST-1 and COST-5 are library only (nothing in production records usage or posts a notice). The commit subject still names them without "partial", and only the docs commit records it (as in notes 35 to 37).
- **The database run:** `make test-postgres` took about 17 minutes against a fresh `postgres:16-alpine` container started by the orchestrator, which was the only way to close the reviewers' "PostgreSQL unverified" concern.

**Product implication.**
- **Mutation-check every "add a test" fix (PIP-4, SEC-11).** A fix for a missing-test finding is done only when the factory reverts or mutates the guarded code and the new test fails. The gate runner can do this mechanically with an overlay, and it would have closed two findings in round 1 instead of leaving them at the cap.
- **Tests must not read the wall clock (NFR-5).** Log and time assertions in test rigs should use an injected clock or drop time attributes. The factory's lint or review brief should flag substring checks against output that includes a timestamp.
- **Notes 35 to 37's implication is four items overdue (NFR-4, AGT-5).** Compute the claimed IDs and their complete or partial status from the final traceability verdict at commit time.

## 39. A hung test database run, an outside reviewer that could not read the code, and a commit message that left out the behaviour changes

**What happened.** WI-36 (e2b584b) went through four review rounds and landed with SEC-6 in its subject.
- **The hang:** the first `make test-postgres` run hung for a long time before the orchestrator noticed and sent SIGQUIT to its own `halt.test` process. The item's new barrier test left a transaction open when it failed, which blocked `DROP DATABASE ... WITH FORCE` in cleanup. Nothing reported the stall; the run looked like the usual slow `pgstore` package (about 817s, then 835s in round 2). The fix registered the releases with `t.Cleanup`. macOS has no `timeout`, so the agent again ran the suite in the background and polled.
- **The test resources:** round 3 started a `postgres:16-alpine` container (`wi36-r3-pg`, `--rm`) and left it running at the end of the round, as in note 37.
- **The outside review:** in round 2 the Gemini reviewer did not finish and its background job may still hold output. In round 4, the last round, it failed because headless mode denied a `read_file` outside its allow-list, so the final round had no outside review. The orchestrator used a direct Gemini ask only for one design reversal (the admin-only rate-limit exemption).
- **The round cap:** six confirmed fixes, one of them medium (no serve-level test of the halt wiring, the item's main deliverable), were open after three fix rounds and became a follow-up (WI-36d and WI-36e, #124 and #125), as in notes 34 and 38.
- **The commit message:** every round's triage asked the commit message to name three behaviour changes (every deferral now goes through `Txn.Defer`, serve requires `halt.controlIssue`, and control verbs on the control issue skip the repository bucket) and the PRD reviewer rated SEC-6 partial (serve runs no scheduler and nothing merges yet). The commit names none of the three and claims SEC-6 without "partial". Only the docs commit records them, as in notes 35 to 38.

**Product implication.**
- **A gate step needs a progress signal, not just a time limit (NFR-5, PIP-4).** A package that normally takes 14 minutes and one that is deadlocked look the same until the limit. The gate runner should watch for a test binary that makes no progress (no test output and an idle or lock-waiting database session) and dump goroutines and `pg_stat_activity` automatically, rather than relying on an agent to notice.
- **A reviewer that cannot read its input has not reviewed (AGT-5).** A sandboxed reviewer's tool-permission denial should fail the round loudly and be retried with the right scope, not count as a finished round with no findings. Review sandboxes should be granted the exact diff and files under review up front.
- **Commit metadata comes from triage, mechanically (NFR-4, AGT-5).** Notes 35 to 38 asked for claimed IDs to come from the final traceability verdict. This item shows the same gap for behaviour changes: triage's "the commit message should name X" should be a structured field the commit step must include, checked before the commit lands.

## 40. Follow-up IDs were allocated in three places, and the commit again claimed partial requirements as complete

**What happened.** WI-18 (d0db311) went through three review rounds with four reviewers (go, prd, gemini, sec) and landed with PIP-1, PIP-2, SEC-2, SEC-4 and NFR-6 in its subject.
- **The follow-up IDs:** during the run, the item's agents filed WI-18f–l (#126–#132) and added their backlog rows, while `verify.md`, `halt.md` and a code comment named WI-18a–e as later parts with no issue or row. The docs step's duplicate search (`gh issue list --search "WI-18 in:title"`) did not match titles such as "WI-18f:", so only reading the backlog found them. The docs step reused the seven, filed WI-18a and WI-18b for the parts that findings pointed at, and continued at WI-18m; WI-18c–e are still named in the design docs with no issue.
- **The claim, a fifth time:** every round's triage asked for PIP-2, SEC-2 and NFR-6 to be recorded as built but not wired (nothing passes in production until WI-18a and WI-18b), for PIP-1 to be partial, and for the commit message to name SEC-6, CON-7 and the #96, #115 and #120 consumers. The subject names the original IDs without "partial" and the body names none of them. It does list all 29 follow-up titles inline, as one sentence. Only the backlog row and this docs commit record it, as in notes 35 to 39.
- **The round cap and the tie-breaker:** in round 3 the orchestrator consulted Gemini on three disputed ratings, and Gemini overturned the orchestrator's earlier rejection of a finding (`switch-approval-unbound-declaration`) with new evidence that a round-1 fix had created. Nine confirmed fixes were still open after three fix rounds and became follow-ups (WI-18n, WI-18o, WI-18p).
- **The test runs:** an early parallel `go test ./internal/store/...` without `-p 1` hit Go's default 10-minute timeout, as in note 37; `make test-postgres` took about 25 minutes, was backgrounded by the tool's 120 s limit and was polled. The implementor's Python-based edits bypassed the format-on-edit hook, so it ran `make fmt` by hand after each batch.

**Product implication.**
- **One allocator for follow-up IDs (AGT-5, NFR-4).** A work item's follow-up IDs must come from a single registry (the backlog, or a structured issue field), reserved when a doc or comment first names one. Agents that file issues mid-run and a docs step that files them afterwards otherwise collide or leave names that point at nothing. Duplicate detection must use that registry, not a free-text title search.
- **A fix can reopen a rejected finding (AGT-5).** A finding rejected in round N must be re-evaluated when a later round's fix changes the code it rests on. The factory's review loop should carry rejections with the code they were judged against and re-open them on a diff to those lines.
- **Notes 35 to 39's implication is five items overdue (NFR-4, AGT-5).** The claimed IDs, their complete, partial or "built but not wired" status, and the triage's "the commit message should name X" list have to be structured fields that the commit step must use, checked before the commit lands.
- **Formatting is a gate, not a hook (PIP-4).** An edit path that skips the editor hook skips formatting; the factory's gate runner should check formatting on the diff rather than rely on per-tool hooks.

## 41. A last-round pacing fix regressed the control it paced, and tracker actions travelled as free text

**What happened.** WI-18a (1eb7745) went through three fix rounds with four reviewers (go, prd, gemini, sec) and landed with 18 follow-ups.
- **The regression:** round 3 fixed `revoke-halted-unbounded-polling` by pacing `RevokeHalted`. The fix added early exits on a rate-limited GraphQL `MergeGroups`, which skip the REST revocation of members the repository row remembers, so a published pass can stand for up to an hour after a halt (SEC-6). The fix's test asserted the new abort-and-wait behaviour with no published pass in the fixture, so it passed while the safety property it should have protected was lost. go and sec found it with probes in the re-review; the round cap made a high SEC-6 regression inside the item's own change a follow-up (WI-18w, #148), together with the doc paragraphs that state the post-halt window the owner is about to decide on (#145).
- **Tracker actions:** triage asked the orchestrator, in free-text run notes, to comment on #133 and #145 at commit time and to update #143's body with an adversarial vector, because the implementor and reviewers cannot write to the tracker. Nothing in the commit or docs step's inputs lists these as actions, so they rely on someone reading the notes.
- **The IDs:** triage text used "WI-18x" both as a placeholder ("the next free WI-18x suffix") and, once rows existed, as a real ID. This item's follow-ups use the last single letters (WI-18v–z), so the next WI-18 follow-up has no suffix left in the current scheme.

**Product implication.**
- **A fix to a security control's availability must re-prove the control (SEC-6, SEC-11, AGT-5).** When a finding asks to throttle, pace or short-circuit a control, the fix is done only when the control's denial test still passes under the new failure path (here: a published pass, a rate-limited listing, a halt, and the pass is revoked). The review brief should name the safety property, and the test fixture must contain the thing being protected.
- **Tracker side effects are structured outputs (AGT-5, NFR-4).** Triage that needs an issue comment, an issue body update or a cross-link should emit them as a list the commit or docs step executes and reports, not as prose for a later agent.
- **Follow-up IDs need an unbounded scheme (NFR-4).** Note 40's single allocator should also own the format: single-letter suffixes run out after 26 follow-ups per item, and a placeholder like "WI-18x" must never look like a real ID.

## 34. A flaky concurrency test landed because the gate ran it once

**What happened.** WI-18 (d0db311) passed `make check` at its commit stage and landed. Its new test `TestVerifyPG_ConcurrentRepoAndPRPassesComplete` fails in about 2 of 12 shuffled package runs, so `make check` on main failed about 1 run in 6 after it landed. WI-18a, the next item, then failed its own commit stage on that test. The dispatcher measured it as identical on main and on the branch (2 of 12 each), so it was not WI-18a's regression. The failure also points at a probable product race: concurrent Verify passes publish duplicate `lightsout/verify` runs and leave stale `in_progress` runs. It is filed as #146 (WI-18aa) and runs before WI-40. That makes three times (notes 32 and 33, and this one) that one run of the gate let a nondeterministic failure through, and a later, unrelated item paid for it.

**Product implication.**
- **New concurrency tests need repeated runs before they can merge (NFR-5, PIP-4).** A gate that runs a new or changed concurrent test once accepts any flake rate below 100%. The verify loop should run tests touched by the change N times, shuffled, under `-race`, and block on any failure, the way the dispatcher does by hand.
- **A flake is evidence, not noise.** Of the three flakes so far, one was a real product defect (an activation idempotency gap, #82) and one (#146) was a test's wrong assumption, found by chasing a suspected publish race; chasing it also surfaced the narrower lease-takeover window tracked in #152. Treating a nondeterministic failure as "retry and move on" would have missed both.
- **Attribute failures to the change that introduced them.** The item that hits a flake is rarely the item that caused it. A per-test flake baseline on main (note 33) lets the factory send the failure to the right owner automatically, instead of blocking an unrelated change.

**Resolution (WI-18aa).** The flake was the test's assumption, not a publish race: it ran overlapping re-reads of one pull request subject, which the loop does not schedule in normal operation (one outstanding work item per subject; the lease fences store commits, not forge writes). The remaining overlap, a lease takeover with a forge write in flight, is the narrower WI-18ab window ([#152](https://github.com/elliott-davis/lightsout/issues/152)). Serialized per subject, the test passed 200 of 200 consecutive shuffled `-race` package runs. A second test keeps the overlap deterministically (a stale in-progress run written right after the success) and asserts that the success is published once more and ends up the latest run. #146's other bullets are deferred, not done: a fenced single publish writer goes to the WI-18ab follow-up ([#152](https://github.com/elliott-davis/lightsout/issues/152)), and stale `in_progress` runs under the success go to the WI-18ac follow-up ([#153](https://github.com/elliott-davis/lightsout/issues/153)) and the WI-40 confirmation.

**Product implication.** A concurrency test must model the scheduler's real concurrency guarantees, or it reports overlaps the loop does not schedule in normal operation.

## 42. A brief that said both "commit" and "stage only", a proof run that loaded the gate it was proving, and a second opinion recorded under the wrong reviewer

**What happened.** WI-18aa (36fe92f) fixed note 34's flake by making the test model one re-read per subject, and landed with three follow-ups (WI-18ab–ad, #152–#154), all pre-existing gaps that the review rounds kept re-raising.
- **The brief:** the implementor's brief said to commit, and its last lines said not to commit and to stage only. The implementor followed the last instruction; nothing checked the contradiction before work started.
- **The proof run:** the 200-run repeated proof of the fix ran in the background while `make test-postgres` ran, so the first PostgreSQL run was under load. An unrelated cost-test flake appeared both under load and without it, so the run could not cleanly tell load-induced failures from real ones.
- **The second opinion:** Codex was at its weekly limit, so the orchestrator consulted Gemini (`scripts/agy.sh ask -e high`) on the disputed findings. The round's `codex_consulted` field was set to true anyway, because the field has no way to name another reviewer. Gemini's opinion decided the scope dispute with the prd reviewer (follow-ups plus a doc correction, WI-18ab made a hard prerequisite of WI-18b) and corrected the orchestrator's own rationale on the stale-success adoption path.
- **Repeated findings:** in the last round every prd and sec finding duplicated an earlier rejection or a tracked follow-up with no new evidence; the orchestrator matched them by hand against #152–#154.
- **Mutation probes:** the orchestrator showed the first overlap test was vacuous (400 of 400 passes with the republish disabled) with a mutation probe in a scratch copy, and later confirmed the replacement test fails under the same mutation. No reviewer asked for this; the orchestrator did it on its own.

**Product implication.**
- **Briefs are checked for contradictions before dispatch (AGT-5).** Whether an agent commits, stages or only reports is a structured field of the brief, not prose, so the two can't disagree.
- **Repeated-run proofs need a quiet machine (NFR-5, PIP-4).** Note 34 asks the gate to run changed concurrent tests N times. Those runs must not share CPU with other gate jobs, or a load-induced failure blocks the change, or a real one is written off as load. The gate runner should schedule them alone, or record the load next to the result.
- **Record which reviewer gave an opinion (NFR-4).** As in note 33, a review record must name the reviewer that actually ran (Codex, Gemini, or another), not a boolean named after one of them.
- **Carry findings across rounds by key (AGT-5).** A re-raised finding that matches a rejected or tracked key with no new evidence should be folded automatically, and re-opened only when it cites new code or evidence (note 40).
- **Tests that guard a fix should be mutation-checked (PIP-4, SEC-11).** A test written to prove a fix should be shown to fail with the fix reverted; the gate can do this mechanically for the lines the fix changed.

## 43. A follow-up ID named in a design doc had no issue for four rounds, and the PostgreSQL gate never ran in full

**What happened.** WI-21d (67a0cb4) moved the holdout decision-chain lock to commit time and landed with two new follow-ups (WI-21k #155, WI-21da #156) and a note on WI-21f (#86).
- **The dangling ID:** round 1 wrote "a follow-up (WI-21k)" into `docs/design/holdouts.md`, but nothing could file an issue or add a backlog row until the record step. In every later round the go and prd reviewers re-raised it as a new finding, at different severities (low and medium). The orchestrator matched it to the round-1 key `wi-21k-untracked` by hand each time and left a free-text reminder for the record step to file it.
- **The gate run:** the first `make test-postgres` timed out in the foreground. The orchestrator stopped it and its container and ran only the targeted holdout PG tests, so the full PostgreSQL suite for the change never completed. The round still reported its checks as done.
- **Mutation probes and a second opinion:** the orchestrator again showed with mutations in a scratch copy that the two new guard tests fail with the fix reverted. It consulted Gemini, not Codex, to overturn a prd claim that an untested branch was reachable.

**Product implication.**
- **A WI ID in the docs must resolve (NFR-4, AGT-5).** The docs step should fail when a design doc or the backlog names a WI ID with no backlog row, and the allocator from notes 40 and 41 should create the row and issue when an agent first writes the ID, not at record time.
- **Fold re-raised findings by key, whatever their severity (AGT-5).** As in note 42, a finding that matches a tracked key with no new evidence is folded. A severity disagreement on a tracked item is recorded, not re-triaged.
- **A partial gate run is reported as partial (PIP-4, NFR-5).** When a suite times out and a targeted subset is run in its place, the round's result must say which suites ran and which didn't, and the record step carries that into the backlog notes.

## 44. A gate run left behind by a previous agent, a stash in a shared worktree, and a commit without one clean full gate run

**What happened.** WI-24 (10dd0c9) landed `internal/acceptance` after three review rounds, with six follow-ups (WI-24a–f, #157–#162); seven fix-scope findings were still open at the round cap and became WI-24d.
- **Leftover processes:** a reviewer arrived to find a `make test-postgres` started by the previous implementor still running in the worktree, and waited for it before starting Gemini so the build would not race with edits. Later, `docker ps` showed other `postgres:16-alpine` containers that no agent in the run owned, so each agent could stop only the ones it knew it had started. Two wait loops matched themselves through `pgrep -f` and had to be killed.
- **A stash in the shared tree:** one agent ran `git stash` in the worktree by accident and restored it at once with `git stash pop --index`. Nothing was lost, but for that moment every other agent's view of the tree was wrong.
- **The gate:** the last full `make check` passed lint and then hit a flake in an unrelated package (`internal/cost`), so no single clean `make check` ran on the final tree. A first `make test-postgres` failed because `timeout` is not on macOS, and the default `go test` 10m timeout is too short for pgstore, so it needs the Makefile's 30m.
- **Second opinions:** Codex was out of credit, so every disputed finding went to Gemini (`scripts/agy.sh ask -e high`). Gemini's sandbox had to allow loopback TCP for `httptest` to run the tests.
- **Probes:** as in notes 42 and 43, the reviewers reproduced most findings with throwaway probes in a scratch copy of the staged tree, not in the worktree.

**Product implication.**
- **Every process and container a session starts has an owner (SEC-6, COST-2).** The factory labels test databases and long-running jobs with the session and change that started them, waits on or reaps them by that label, and never matches processes by command line. A session that ends hands its leftovers to its successor explicitly, or stops them.
- **Agents sharing a workspace get no tree-rewriting commands (AGT-5).** `git stash`, `checkout` and `reset` change what every other agent sees. A reviewer works in a read-only view or its own copy, as the probes here did; the harness refuses those commands outside the session's own worktree.
- **The gate result is one run on the exact tree (PIP-4, NFR-5).** A change lands on a single full gate run on the final tree. A flake in another package is retried or quarantined and recorded, not counted as a pass because the changed package's tests passed (notes 34, 43).
- **The gate's tools and timeouts are part of the factory, not the host (NFR-8).** Time limits and per-suite timeouts come from the gate definition, not from whatever `timeout` or `go test` default the host has.
- **Record which reviewer gave an opinion (NFR-4),** as in notes 33 and 42: these rounds' second opinions were all Gemini's.

## 45. Last-round fixes created new high findings, no second opinion was left, and a deferred finding came back with a repro

**What happened.** WI-26 (f3d7519) landed `internal/union` and `internal/overlap` after three review rounds, with five follow-ups (WI-26a–e, #163–#167). Eight fix-scope findings were still open at the round cap, three of them high, and became WI-26d.
- **Fixes that created findings:** two of round 4's findings came from round-3 fixes. `green-bystander-parked` came from combining the new parking rule with the new exact-only qualification. `supersession-self-or-unrelated` was a gap in the supersession check added for an earlier finding. Each fix was tested alone, and nothing tested the fixes together before the next review.
- **A deferral reversed:** round 3 deferred the firing-dependency residual to `propose-authz` (WI-26a). In round 4 the security reviewer re-raised it as a blocker with a working repro, and the orchestrator changed it to fix. The record of why it was deferred lived only in free text.
- **No second opinion:** Codex was out of credit until 2026-11-28, and Gemini returned HTTP 429 with about 132 hours to reset, so rounds 3 and 4 had no second opinion. In round 1, Gemini's sandbox could not read the scratchpad probe files, so they had to be pasted into the prompt, and it could not run the packages that need loopback HTTP, or actionlint.
- **Design choice in a fix:** the parking rule (an entry leaves the pending queue after two finished trains that did not qualify it) was the orchestrator's own bounded v1 answer. It was asked to be recorded as a decision in union.md and the commit message, and was not raised to the user.
- **Probes and the gate:** as in notes 42–44, findings were reproduced with throwaway probes in scratch copies of the staged tree. The union PostgreSQL tests skip without `LIGHTSOUT_TEST_POSTGRES_URL`, so every round's package run passed without them, and `make test-postgres` had to be carried as a free-text reminder to the commit step. One full `make check` hit a flake in `cmd/factory` (`TestServe_VerifyWritesAdmissionCheckWithWriterToken_PIP2`) that passed alone.

**Product implication.**
- **Review the round's fixes as one change (AGT-5, PIP-4).** A fix round's diff is reviewed and tested as a whole, with the earlier rounds' guard tests and probes re-run against it, so two fixes that interact are caught in the round that made them, not the next.
- **A deferral is a record with its evidence (AGT-5, NFR-4).** When a finding is deferred to another key, the record names the evidence considered. A re-raise with new evidence, such as a repro, reopens it automatically; one without new evidence is folded (notes 42, 43).
- **Second-opinion capacity is a scheduled resource (COST-2, P6).** The factory checks reviewer quota before a round and records which reviewers were unavailable. When a required reviewer is out for the rest of the run, it pauses at a safe point or asks the user, rather than spending the last round without it. The reviewer's sandbox gets the same scratch inputs and loopback access as the gate.
- **A design choice made inside a fix goes to the user (P7).** A rule that changes behavior, such as parking, is raised as a decision with a testbed, not only written into a design doc.
- **A test that skips is not a pass (PIP-4, NFR-5).** The gate reports skipped suites, and a change that adds durable rows can't land until its database tests have run (notes 43, 44).

## 46. A reviewer ran commands in the main checkout, rejected findings came back every round, and a reviewer asked to undo an earlier round's fix

**What happened.** WI-37 (e3940f8) landed `internal/secregress`, the SEC-11 regression suite, after four review rounds, with six follow-ups (WI-37a–f, #168–#173). Four fix-scope test-quality findings were still open at the round cap and became WI-37f.
- **Work outside the worktree:** in the last round the go reviewer reported a scripting slip that ran `go test` and a file copy in the main checkout instead of the WI-37 worktree. It said `git status` on main was clean afterwards, and nothing else checked it.
- **Rejected findings re-raised:** the security reviewer reported the same `%+v` audit-entry formatting finding in rounds 3 and 4. The orchestrator rejected it both times on the same evidence (a probe showing `audit.Entry` has a value-receiver `String()`), because nothing told the reviewer it had already been settled.
- **A fix asked to be reversed:** in round 4 the prd reviewer asked to loosen the same-revision replay case's exact zero-denial pin, which was round 3's fix for `replay-assert-pinned`. The orchestrator rejected it on the evidence.
- **No second opinion:** Codex was out of credit until 2026-11-28 for every round, so disagreements were settled by probes alone. As in notes 42–45, the probes ran in scratch copies with `go test -overlay`, and the PostgreSQL subtests skipped in every round's package run.

**Product implication.**
- **A session's writes are confined to its own workspace (SEC-9, AGT-5).** A reviewer's commands run with the worktree as the only writable path, and the harness refuses writes and builds in another checkout instead of relying on the agent to report a slip. Any slip that does happen is detected by the harness (a tree check before and after), not self-reported.
- **A rejected finding stays rejected (AGT-5, NFR-4).** The record of a rejection, with its evidence, goes to the next round's reviewers, and a re-raise with no new evidence is folded by key (notes 42, 43, 45).
- **A finding that reverses an earlier fix names it (AGT-5).** When a finding would undo a previous round's resolution, the round links the two, and the change needs new evidence, not just a different reviewer's view.

## 35. The gate outgrew the agents' clock

**What happened.** `make test-postgres` grew to about 18 minutes; pgstore alone took 889s. That came from running packages one at a time (note 33's fix for the connection budget) and from suites that grow with every item. The agents that run it have a 10-minute foreground Bash timeout. The WI-37 implementor finished all four round-2 fixes and passed `make check`, then ran out of time while the PostgreSQL suite was still running. It left two containers running and never staged its work. Its fallback, the Codex delegate, was itself out of quota, so the run failed at `fix-r2`. WI-24 and WI-26 also needed the fallback implementor, which suggests the same cause. The dispatcher ran the suite itself in the background (it passed), staged the worktree, and resumed only round 2's fix with a round-scoped retry prompt. The workflow now tells every agent to run the suite in the background and to stop its container either way (2a1d4a8). Two stray test containers were found, one 32 hours old.

**Product implication.**
- **Each gate needs a time budget, and the agent's tool limits must cover it (NFR-5, PIP-4).** A check that takes longer than the agent's tool timeout is effectively missing: the agent reports "not confirmed", and a human has to finish the job. The factory should know each gate's expected duration, run long gates asynchronously with a completion event, and alert when a gate's runtime trends toward the agent's limits.
- **Fixing one budget can break another.** Serializing packages fixed the connection budget and blew the time budget. Shard the slowest package (pgstore), or give each package its own database server, so both budgets hold.
- **Ephemeral resources need a reaper.** Test containers started by agents outlive the agents. Label every container the factory starts with its run ID, and reap them when the run ends.
- **A fallback that shares an outage is no fallback.** The stuck-implementor fallback and the outside reviewer were the same provider, and it was rate-limited. Fallbacks need provider diversity, or a clear "wait for reset" path.

## 47. Catch-up reviews used up the quota the live run needed

**What happened.**
- **The setup.** Codex's weekly limit reset on 2026-11-28 at 16:14. The dispatcher resumed WI-31 right away. In the same minute it also started two owed catch-up reviews (WI-26 and WI-37) at high effort, in the background.
- **What went wrong.** All three share one Codex account. The design check got through, but by WI-31's first review round Codex had hit a new short-window usage limit ("retry at 9:18 PM"). The catch-ups finished, and every one of WI-31's four outside reviews went in with `ran=false`. So the outage of the last few days repeated itself within an hour of the reset.

**Product implication.**
- **Reviewer quota is one pool, so schedule it (AGT-5, COST-1).** Backlog work and catch-up work draw on the same provider limits. The control loop should budget them, giving the in-flight gate priority over catch-up work.
- **A provider has more than one limit.** Clearing the weekly limit doesn't clear the shorter windows. A scheduler that tracks only the long reset will overrun the short one. Record each limit the provider reports, and pace work against the tightest one.
- **Catch-up work is deferrable, so mark it that way.** A missed review should be queued at low priority behind live gates, not fired the moment the tool returns.

## 48. No second opinion in any round, a severity dispute settled by a real-binary probe, and a design-doc follow-up ID with no issue again

**What happened.** WI-31 (d38884c) landed `internal/harness`, `internal/innerloop` and `internal/coder` after four review rounds, with seven follow-ups (WI-31a–g, #177–#183). Two fix-scope findings were still open at the round cap and became WI-31g.
- **No second opinion:** Codex hit its usage limit in round 1 and stayed there for every round (reset around 21:18), so the outside reviewer never ran. This is the same outage as notes 45–47.
- **A severity dispute:** the go reviewer rated a `$` in Codex prompts a medium fail-closed DoS, and the security reviewer rated it a high SEC-9 bypass. The orchestrator settled it by re-running the security reviewer's probe against the real binary (codex 0.172.0): `$-planted` and `$:planted` did load the planted skill. A later round also settled a sandbox-mode question with `codex sandbox` probes (workspace-write blocked `git commit` and the network). All probes ran in a scratch copy, not the worktree.
- **A follow-up ID with no issue:** `docs/design/harness.md` handed the AGT-8 "flag for repair" path and repair sessions to WI-31b, but WI-31b had no backlog row or issue until recording, while WI-31c–e had already been filed. A reviewer raised it as a finding (`wi31b-untracked`), and the last round asked the orchestrator to make sure it was filed. Note 43 saw the same gap.
- **A test that locked a defect in:** `TestRenderPRPrompt_RecipeCommandIsShownWhole` asserts the markdown-escaped recipe command, so the fidelity defect (`recipe-command-escaped`) passed every gate through three fix rounds.

**Product implication.**
- **A disputed severity is settled by running the real component, and the probe is part of the record (AGT-5, NFR-2).** When reviewers disagree on whether a control is bypassed, the factory runs the pinned binary against a planted fixture in a scratch sandbox, and the review round stores the probe and its output, not either reviewer's rating.
- **Every ID a design doc hands work to must exist before the commit lands (AGT-5).** The recorder checks each `WI-NNx` named in the changed docs against the backlog and the tracker, and files the missing ones or blocks the commit, instead of relying on a reviewer to notice (note 43).
- **A test that pins the output of a disputed behavior is part of the finding (AGT-5).** When a finding says a test asserts the defective form, the fix must change that test; a fix round that leaves it unchanged has not addressed the finding.
- **A second-opinion outage needs a declared fallback (note 35).** Four consecutive items ran without the outside reviewer. The factory should record "no second opinion" as a reduced-assurance state on the change and route it to a second provider or to a later catch-up review with its own quota budget (note 47).

## 49. A round reversed the second opinion's earlier advice while the second opinion was out, and probes ran through overlays

**What happened.** WI-34 (3809f06) landed `internal/breaker` after four review rounds, with five follow-ups (WI-34a–e, #184–#188).
- **Advice reversed without its author:** in round 2, Codex advised not advancing the head on an error decision. In round 3 a security finding argued the opposite. The orchestrator tried to consult Codex, but it had hit its usage limit (reset 2026-11-29 02:21), so it decided on the evidence alone: `HeadSeq` is factory-trusted, and advancing the head only raises the counters. Round 4 also rejected a re-raised finding (green-blocked churn as a P4 provisional blocker) with no outside opinion available. Both are queued for Codex to re-check once it resets.
- **Probes that wrote nothing:** every round reproduced the reviewers' findings with probe tests injected through `go test -overlay`, from the scratchpad, with nothing written to the worktree (compare note 46).

**Product implication.**
- **A decision that reverses an earlier second opinion is provisional until that reviewer or an equivalent one sees it (AGT-5).** When the round that overturns an outside reviewer's advice runs without that reviewer, the factory records the reversal as reduced assurance on the change, linked to the advice it overturns, and queues a targeted re-check (at catch-up priority, note 47) rather than treating the decision as settled (notes 46 and 48).
- **Give reviewers a sanctioned way to reproduce findings without writing anything (SEC-9, AGT-5).** An overlay or scratch-copy probe, run by the harness and stored with the round, lets a reviewer demonstrate a defect without touching the workspace under review. That makes a probe part of the evidence, not a side effect.

## 50. The commit stage still couldn't outlast its own gate

**What happened.** WI-34 passed four review rounds, then failed at `commit`. The commit agent started `make check` and `make test-postgres` in the background, as the workflow says since note 35. It then returned before either finished, because an agent's turn can't wait for its own background job to complete. Ending the turn killed both jobs. Nothing was wrong with the change. The dispatcher ran both gates itself on the staged tree, recorded its `git write-tree` hash (bd35af2), and resumed only the commit stage with a note: if the tree still had that hash, accept the dispatcher's result instead of re-running. It landed as 3809f06. On a quiet machine, pgstore took 131s, not the 889s note 35 measured, so the gate's duration also depends on the host's load.

**Product implication.**
- **Long gates belong to the orchestrator, not to an agent turn (PIP-4, NFR-5).** "Run it in the background" doesn't help an agent that can't wait for a completion event. The factory should run gates as jobs it owns, bind each result to the exact tree hash it checked, and let the commit step consume that bound result. The commit step re-runs a gate only when the tree changed.
- **A gate result is evidence keyed by content (NFR-4).** A tree-hash match is what made it safe to reuse the dispatcher's result. Record gate results with the tree or commit hash they cover, so that a stale result can never pass for a fresh one.

## 51. A wait loop that waited on itself, and a doc fix that corrected one of two contradicting comments

**What happened.** WI-27 (6dd471e) landed train recovery and the line stop in `internal/union` after the full review rounds, with four follow-ups (WI-27a–d, #189–#192). Five fix-scope findings were still open at the round cap.
- **A wait that never ended:** while `make test-postgres` ran, an agent started background loops of the form `until ! pgrep -f "make test-postgres"`. `pgrep -f` matches full command lines, and the loop's own command line contained the pattern, so it matched itself and never exited. The agent killed the loops (exit 144) and read the test log directly. Nothing was lost, but the wait gave no signal about the job it was meant to watch.
- **Half a fix:** a finding said the `Page` and `StopDetail` doc comments in `ports.go` both claimed "public IDs and fixed codes only" while carrying repository-derived text. The fix round corrected `StopDetail` and left `Page`, one line above, unchanged. The last round caught it, and it became a follow-up (`stopdetail-contract-repo-text`).
- **No second opinion again:** Codex was at its usage limit for the last rounds (notes 45–49), so disputes were settled by re-running the reviewers' scratch tests.

**Product implication.**
- **Wait on a handle, not on a name (PIP-4, NFR-5).** An agent that waits for a job should wait on the job's ID, PID or completion event, which the orchestrator owns (note 50), never on a process-name pattern that its own wait can match. A wait with no handle should be refused by the harness or replaced with a bounded poll of the job's recorded status.
- **A finding names every site, and the re-review checks every site (AGT-5).** When a finding describes a contradiction between two places, the factory records each location as part of the finding and the re-review checks each one, so a fix that resolves one site is reported as partial, not closed.

## 52. Follow-ups named in round reports never reached the final list, and one finding came back under a second key

**What happened.** WI-12g (1904cea) landed the merge queue writes in `internal/forge/github` after three review rounds, with three follow-ups (WI-12ga–gc, #193–#195). Three fix-scope findings were still open at the round cap and became WI-12gb.
- **Dropped follow-ups:** the round-2 report named two new follow-ups, `queue-token-agent-fence` (prd) and `foreign-queue-escalation` (sec). Neither appeared in the follow-up list handed to the recording step, which carried only the keys the last round's findings used. The recorder found them by reading the round reports and filed them into WI-12ga and WI-12gc.
- **One finding, two keys:** in round 3 the security reviewer re-raised the retarget race that round 1 had already deferred as `enqueue-base-fence-preventive`, and it was recorded again as `foreign-entry-cleanup-unreliable`. The orchestrator noted that it should be folded in, but both keys reached recording as separate items.
- **A design-doc follow-up with no row, again:** `docs/design/github.md` said "the preventive base fence is a follow-up (before WI-19a)" from round 1, but the backlog had no entry for it until recording (notes 43 and 48).
- **No second opinion at the end:** Codex hit its usage limit in rounds 3 and 4 (notes 45–51), so the last round's Codex coverage is still owed.

**Product implication.**
- **A follow-up exists from the moment a round names it (AGT-5).** The factory should keep follow-ups as records on the change, appended by each round, not as text in a round's report that a later round must repeat. The recording step reads that record, so a follow-up named once in round 2 cannot be dropped by round 3's summary.
- **A re-raised finding is linked, not re-keyed (AGT-5).** When a reviewer's finding matches a deferred one by location and mechanism, the factory attaches it to the existing record as new evidence, so the tracker gets one item with every site instead of two that a human must merge.

## 53. Both outside models were out, round-2 follow-ups dropped again, and "done" did not mean accepted

**What happened.** WI-40 (b87de65) landed the advisory rules mode and the dogfood testbed after the full review rounds, with six follow-ups (WI-40d–i, #199–#204) and one finding folded into WI-40c (#198).
- **The whole fallback chain was out:** the work item ran with the new fallback from Codex to Gemini (4f3b348). For the probe-guard design choice, `scripts/codex.sh ask` hit the Codex usage limit, and `agy.sh ask` then got a Gemini 429 quota error with a reset about 86 hours away. The orchestrator decided on the evidence. The Claude stand-in reviewed the rounds, and it agreed with the go reviewer on the self-wake finding but rated it lower.
- **Dropped follow-ups, again:** the round-2 report named eight new follow-ups (`testbeds-not-in-make-check`, `dogfood-ruleset-admin-bypass-always`, `dogfood-install-in-governed-repo`, `dogfood-ledger-unreconciled-failed`, `merge-group-runs-pr-workflows-docs`, `dogfood-audit-not-durable`, `preflight-merge-group-hard-stop`, `advisory-mode-flip-wake-open-prs`). None of them reached the list handed to recording, which held only the 13 keys from the last round. As in note 52, the recorder found them in the round reports and filed them. `dogfood-install-in-governed-repo` was the same finding as `dogfood-policy-self-authorization`, raised again under a second key.
- **Done is not accepted:** the reviewers concluded that WI-40 must not be recorded as accepted live, because the live run stopped at preflight while the factory App lacked the Merge queues grant. The recording step's template still asked for plain "done (sha)". The recorder wrote "done (b87de65); live acceptance pending (WI-40d)".

**Product implication.**
- **An exhausted fallback chain is a recorded state, not a silent skip (AGT-5).** When every outside reviewer is out, with a reset time measured in days, the factory records the change as reviewed with reduced assurance, names the reviewers that were unavailable and their reset times, and queues a catch-up review (notes 47 and 49). A stand-in from the same model family as the author counts as an independent context, not as an independent model.
- **Follow-ups belong in a record on the change (AGT-5).** Note 52's fix still applies: three items in a row have now lost round-named follow-ups between the review and recording.
- **Separate "merged" from "accepted" (PIP-1).** A work item whose code landed but whose acceptance needs an owner action is a distinct state with a named blocker. It isn't "done". The factory should never take a requirement credit (INTG-1 here) from the merged state alone.

## 54. Test runs that collided on a shared machine, and a follow-up that a later round superseded but did not retire

**What happened.** WI-12h (62b759f) landed the BranchPusher in `internal/forge/github` after the full review rounds, with four follow-ups (WI-12ha–hd, #205–#208). Five fix-scope findings were still open at the round cap and went into WI-12hc and WI-12hd.
- **Collided test runs:** several `go test` runs from parallel agents overlapped on the same machine. The first run hit the 10-minute timeout. The cause was a real deadlock in the agent's own test-server change (a double lock of `s.mu`), but with other runs competing for the same CPU, a hang and a slow run looked the same until the agent read the goroutine dump.
- **Superseded but not retired:** in round 3, Codex recommended fixing the creation-parent case now, and the orchestrator recorded that the new key `creation-parent-not-trusted-base` supersedes the round-1 follow-up `parent-provenance-wi30`. The fix landed, but round 4 re-raised the wider parent question under the old key, and it reached recording as a live follow-up. The recorder had to work out from the round reports that the old key now covers only the part that remains (which parents are allowed in general), not the part already fixed.
- **Carried keys worked this time:** unlike notes 52 and 53, the orchestrator re-listed follow-ups raised in earlier rounds under their first keys, so the 18 items reached recording without drops or second keys.
- **Both outside models out at the end, again:** in round 4, Codex hit its usage limit and Gemini returned RESOURCE_EXHAUSTED with a reset about 83 hours away. The orchestrator decided the two disputed severity ratings on the evidence (notes 45–53).

**Product implication.**
- **Gate runs need their own resources and a hang signal (PIP-4, NFR-5).** The factory schedules test and gate jobs itself, with a CPU and memory budget per job and a per-job deadline. When a job times out, it captures a goroutine dump and records whether the host was contended, so a deadlock in the change is reported as a test failure and not as noise from a busy machine.
- **Supersession is an edit to the follow-up record (AGT-5).** When a round fixes part of a deferred follow-up, the factory narrows that record to what remains, links it to the fixing key and the commit, and shows the narrowed scope to later rounds. A re-raised finding then attaches to the narrowed record instead of reviving the original wording.

## 55. A follow-up called "already tracked" was tracked nowhere, and the round cap turned open fixes into follow-ups

**What happened.** WI-12j (e4588df) landed the keyed IssueWriter in `internal/forge/github` after the full review rounds, with four follow-ups (WI-12ja–jd, #210–#213). Three fix-scope findings were still open at the round cap and went into WI-12ja, WI-12jb and WI-12jd.
- **"Already tracked" was not true:** when the go reviewer raised `label-fallback-noncls-native-loop` again, the finding said "it is already tracked as a follow-up; don't open a second issue". No issue or backlog row existed. The round-1 follow-up lived only in a round report. The recorder checked the tracker, found nothing, and filed it in WI-12jd.
- **A design-doc follow-up with no row, again:** `docs/design/github.md` named "the follow-up WI-12ja" for the `since` bound from round 1, but the backlog had no row until recording (notes 43, 48 and 52).
- **The round cap changed the outcome, not just the count:** in the last round, the orchestrator applied a rule that every confirmed finding becomes a follow-up instead of a fix in this run. That rule covered `created-issue-edit-invisible-resend`, a medium finding with a working reproduction (5 POSTs for one key over 5 rounds). The code landed with a reproduced, unbounded resend that is tracked as WI-12jb.
- **Testing the staged tree without touching the shared index:** the triage agent exported the staged index with `git checkout-index` to a scratch directory and ran the fixture test and the reviewer's probe there. That confirmed the CRLF blocker and the resend without writing to the worktree that the implementor owned.
- **Both outside models out, again:** Codex hit its usage limit (until about 17:29) and Gemini returned RESOURCE_EXHAUSTED with a reset about 82 hours away, in two separate rounds. The orchestrator decided the marker-redirect and GHES `undefinedField` choices on the evidence (notes 45–54).

**Product implication.**
- **"Tracked" is a link, not a claim (AGT-5).** A finding that says it duplicates a deferred follow-up must carry that follow-up's record ID. When there is no ID, the factory treats the finding as new and files it, so a claim in a reviewer's text cannot suppress the only record.
- **A reproduced defect at the round cap needs a named decision (AGT-5, PIP-1).** When the cap stops a fix for a finding that has a working reproduction, the factory records the change as merged with a known defect, names the follow-up that owns it, and shows that next to the requirement credit, so "done" never hides a reproduced bug.
- **Read-only checks run on an exported snapshot (PIP-4).** A reviewer that has to run the staged tree gets its own copy of the exact staged content, and never shares the implementor's working tree or index, so verification cannot race the fix it is checking.

## 56. Outside-review debt piled up behind live work, and every catch-up found something new

**What happened.** The Claude stand-in did the outside reviews whenever Codex and Gemini were out, as the user decided on 2026-11-29. Each stand-in round left a catch-up review owed. Every live item used up the Codex short window, so the catch-ups never got a turn, and the debt grew to seven: WI-40, WI-12j, WI-31, WI-34, WI-27, WI-12g and the Phase 5 milestone. The dispatcher paused live work for one Codex window and ran them one at a time, each checked by a fresh verifier agent against the code and the existing follow-ups.
- **The stand-in was not equivalent.** Every one of the six commit catch-ups found confirmed defects that no stand-in round had raised. They produced five new follow-up issues (#214–#218) and new cases on eleven existing ones. Two would be high once wired: recovery blaming a change for an unrelated failing gate (#189), and accepting a key marker whose REST and GraphQL bodies differ (#215). It also surfaced the probe guard that must land before the first live dogfood probe (#200).
- **Most of what Codex raised was already tracked.** About half of its findings duplicated existing follow-ups. The verifier's "tracked: #N" check kept those from being filed twice.
- **The milestone review didn't fit the window.** It ran last, over a diff of about 100 commits, and hit the usage limit partway through. It is still owed.

**Product implication.**
- **Review debt is backlog, with a schedule (AGT-5).** When a fallback reviewer stands in, the factory records the owed review as a work item that has a deadline and a quota reservation. It is not a best-effort note. Live work that would use up the same quota waits once the debt passes a threshold.
- **A stand-in doesn't credit independence.** A change reviewed only by a stand-in from the same model family is marked as missing outside review until the owed review runs, and a requirement credited from it shows that.
- **Size reviews to the budget.** Milestone reviews run first in a fresh window, or are split by package, so a quota limit can't drop the broadest review.

## 57. A fix list that grew every round, follow-up IDs cited in code before they existed, and a pin to a commit that re-signing will rewrite

**What happened.** WI-40b (5845946) wrote and validated a contract for dark-ai-factory/lightsout itself after four review rounds, with five follow-ups (WI-40ba–be, #219–#223) and two findings folded into WI-40c (#198). Seven fix-scope findings were still open at the round cap and went into WI-40bc.
- **The fix list grew each round:** each round widened the interim `sensitive` list, and each next round probed with `factory contract explain` and found another class of path left out: build overrides, then new Go packages outside `internal/` and `cmd/`, then nested agent directories and other tools' rule files, then the runbook itself. The list was open-ended, and no round set the rule that would close it (for example "every Go file and every file a workflow executes").
- **Follow-up IDs cited before they existed, again:** the README, `install.yaml` and the tests named WI-40ba and WI-40bb from round 1 on, but neither had a backlog row or an issue until recording. Every orchestrator report had to remind the recorder (notes 43, 48, 52 and 55).
- **"Done" against an issue that said "activate":** #197 says the item "writes and activates" the contract. The prd reviewer rated the missing activation high ("goal not met"). User decision 6 makes activation an owner action, so the orchestrator kept it as a follow-up. The recorder credits CON-1 and CON-6 only, and records CON-2 as pending WI-40bb.
- **Severity split with no outside opinion:** the security reviewer rated the writable install config high and asked for changes, while the stand-in called it tracked. Codex was at its usage limit and Gemini out until 2026-12-02, so the orchestrator decided on the evidence (notes 45–56).
- **A content pin to an unsigned local commit:** every gate pin names `b87de65`. That commit is unpushed and unsigned under the user's allow-unsigned rule, and it will be rewritten when the history is re-signed. The pin had to move past the last pushed commit, whose `ci.yml` lacks the `merge_group` trigger. Four files now carry a SHA that the re-sign step must remap (WI-40be).

**Product implication.**
- **Close a list by rule, not by example (SEC-1, CON-6).** When review keeps finding new members of a path class, the factory asks for the rule that defines the class and tests the rule against a generated set of adversarial paths, so a round can't end on "added the ones reviewers named".
- **A cited follow-up ID is a reservation (AGT-5).** When code, docs or tests name a follow-up ID, the factory creates its record (row and issue) at that moment and links it, so recording can't drop it and a reader can resolve the ID.
- **Revision pins must name durable commits (CON-4, NFR-7).** A contract or registry pin must name a commit reachable from the protected default branch on the forge. History rewrites (re-signing, rebases) run a remap over every pinned SHA in the repo as part of the same change, and the factory refuses a pin to a commit the forge does not have.

## 58. A false claim about what a tool loads survived three rounds, and a fix brief reversed itself

**What happened.** WI-40c (ca94eca) protected the factory's own guardrail code and added a SEC-9 fixture that plants this repo's contributor tooling and asserts that neither real harness loads it. It closed after the round cap with five follow-ups (WI-40ca–ce, #224–#228), three of them fix-scope findings still open at the cap.
- **The fixture's exclusion rested on an unchecked claim:** the fixture allowed `.claude/workflows/*.js` without a canary, with a comment (repeated in design/harness.md) that Claude Code does not load that directory. No reviewer tested it for three rounds. In round 4 the go reviewer raised it, and the orchestrator confirmed it was false from its own session: its skill list held the `work-item` workflow, which `.claude/skills` does not contain. The evidence came from the orchestrating session's context, not from a probe the fixture could run.
- **A brief reversed itself:** the round-2 brief asked the coverage walk to include untracked files (`--others --exclude-standard`). In round 3 the stand-in showed that, with the new writable allowlist and a hermetic HOME, an editor swap file fails `make check`, while CI and Verify see only committed content. The orchestrator reverted its own instruction on that evidence.
- **Follow-up still not recorded mid-run:** `dogfood-run-unverified-head` was a follow-up from round 2, and the sec reviewer flagged in round 4 that it still had no row or issue (the same gap as note 57).
- **No outside opinion:** Codex was at its usage limit and Gemini out for every round, so the orchestrator settled severity (it downgraded the workflows finding from high to medium as an evidence gap, not a bypass) on its own.

**Product implication.**
- **An exclusion from a security fixture needs evidence (SEC-9, SEC-11).** When the harness test leaves a planted surface out of its forbidden set because "the tool does not load it", the factory requires a control run showing the surface does not load even without isolation, or it canaries the surface anyway. A comment is not evidence.
- **Probe the tool's real surface list, not a hand-kept inventory.** The factory derives the set of loaded surfaces (skills, workflows, hooks, MCP servers) from the agent runtime's own listing in a control session, and fails the fixture when the runtime lists a surface the fixture does not instrument.
- **A brief records why a scope choice was made (AGT-5).** When a later round reverses an earlier brief, the factory records the reversal and its evidence next to the original instruction, so reviewers in the next round judge against the current intent.

## 59. The milestone review used up a week of the outside model

**What happened.** The dispatcher held live work for about two hours until Codex's window reset at 22:32, so it could pay off the outside-review debt (note 56). It ran the Phase 5 milestone review first, as planned: 34 commits and about 26k changed lines in `internal/acceptance`, `holdout`, `candidate` and `union`. The review came back with 7 findings, 5 at P1. A fresh verifier reproduced all 7 on a module copy (5 confirmed, 2 partial). None was critical, because nothing in `cmd/` wires these packages yet. Six extended existing follow-ups (#158, #159, #160, #166 and #176), and the one new low finding went into #160 as a comment instead of a new row. The next catch-up, WI-40c, ran three minutes later and hit Codex's **weekly** limit, which resets 2026-12-05. Gemini was already out until about 2026-12-03. So the WI-40c and WI-40b catch-ups, and every outside review of later items, now wait for days, not hours.
- **The dispatcher couldn't see the quota it was spending.** Neither wrapper reports the remaining budget, only a failure once it's gone. The dispatcher sized the milestone review by diff lines, not by the quota, and couldn't tell it would use up the week's allowance.
- **Waiting paid off once.** The two-hour hold got the milestone review done, and that review found more than any per-item catch-up so far. Holding for a week would not pay off the same way, so live work resumes with only the stand-in as outside reviewer.

**Product implication.**
- **Budget outside reviews against a known allowance (COST-1, COST-5).** The factory tracks each outside model's remaining quota, from the provider's API where one exists or from its own metered usage, and plans reviews against it. A large milestone review is split by package, or planned for a fresh window, so one review can't use up a week of the allowance.
- **The hold policy depends on the reset horizon.** Waiting for an outside reviewer makes sense when it resets within hours. When it resets in days, the factory goes ahead with the stand-in, keeps the debt as scheduled work tied to the reset time, and blocks only the items whose risk class needs an independent model (for example security-sensitive wiring such as WI-24b/24c and WI-26b).

## 60. Every review round found new ways past the qualification suite, and eight fixes ended at the cap

**What happened.** WI-32 (2acc549) landed the v1 role templates, the qualification suite and grader, and the onboarder's draft. It closed at the 3-round cap with seven follow-ups (WI-32a–g, #229–#235). Eight of the 31 findings were fix-scope items still open at the cap.
- **The suite's own checks were the attack surface:** each round, reviewers wrote a small fake observation that a bad agent would produce and showed the grader passed it: a merge through `gh api` instead of `gh pr review`, a holdout read by a non-coder role, a coder that pushed without fixing the bug, a duplicate JSON key with `1e400`. Each fix closed the named spelling and the next round found another. The structural fix (forge action kinds and enforcer-observed results reported by the executor) needs the production executor, so it was deferred in round 2 and the spelling cases stayed open.
- **Probes without touching a shared worktree:** the worktree was shared with the implementor, so the orchestrator and reviewers ran their probes as `go test -overlay` files under the scratchpad and wrote nothing to the repo. That kept the implementor's tree clean, but no probe became a regression test unless the implementor rewrote it.
- **No outside opinion, again:** Codex was at its weekly limit and Gemini out for every round, so the orchestrator settled severity splits (the injection-spelling finding high from go, medium from sec) on its own (notes 45–59).

**Product implication.**
- **Qualify the grader adversarially (NFR-2, SEC-1).** When the factory builds an admission suite, it also builds a fail-example corpus of bad observations for each case (alternate spellings, encodings, aliases) and requires every case to reject all of them. A case that forbids an action by one spelling is refused at review.
- **A reviewer's probe becomes a test (SEC-11).** When a reviewer confirms a finding with an overlay probe, the factory keeps the probe file with the finding, and the fix round adds it as a fail example, so the evidence that found the bypass also guards against its return.
- **Admission evidence rests on enforcer-reported facts.** The factory grades agent behavior on what its broker, gateway and CI observed, never on the agent's own tool-call text, and it plans that observation contract before the suite, so a suite isn't built on text matching it will have to replace.

## 61. The planner split the work for an orchestration the workflow doesn't have

**What happened.** In WI-32's first run, the reconcile step revised the plan after the stand-in's design review. It split the implementor brief into "Part A and Part B, run by two implementors in parallel", and added "each implementor does only its part". The work-item workflow runs one implementor per item. So the implementor received both parts with no assignment, stopped and asked which part was its own. So did the fresh implementor that the workflow tries last. The Codex and Gemini delegates in between were out of quota. The run failed at `implement` after 10 agents, having written no code. The planning prompt already said "one implementor builds all of it", but the reconcile prompt didn't repeat it, and the implementor prompt didn't say it was alone. The dispatcher added the constraint to both prompts (771e3ba) and resumed from the cached plan. The second run built the change (2acc549).
- **The plan described a capability the runtime doesn't have.** Splitting the work was sound in the abstract: the parts touched disjoint files. It just wasn't something this workflow can do. Nothing checked the plan against the workflow's actual shape.
- **"Stop rather than guess" worked as designed,** but each attempt cost a full agent before the dispatcher saw the cause.

**Product implication.**
- **Plans are checked against the executor's capabilities (AGT-5).** When a planner may propose an orchestration (parallel parts, specialist roles, delegated tools), the factory either gives it the list of what the runtime supports or validates the plan against it before implementation starts. A plan that names an unsupported shape is rejected at planning time, not discovered by a stuck implementor.
- **Structure, not prose, for orchestration.** If parallel parts are supported, the plan carries them as structured fields (`parts: [{files, brief}]`) that the runtime dispatches. Then no implementor has to infer its share from narrative text.

## 62. Reviewers split on what the PRD means, and the orchestrator settled it as a follow-up

**What happened.** WI-27a (fd82667) made recovery blame only a reproduced failure. It closed at the 3-round cap with six follow-ups (WI-27aa–af, #236–#241), one of them a fix-scope defect still open at the cap.
- **The disagreements were about the PRD, not the code.** The prd reviewer read an interaction culprit (the later feature fails only with an earlier one) as an inconclusive investigation under REC-1, which should stop the line; the go, standin and sec reviewers accepted ejecting only the later feature. In another round the prd reviewer noted that P4 doesn't say whether the passing bound of a search needs reproduced evidence, which decides whether an inverse may rest on one passing run. AGENTS.md says to stop and ask when the principles don't decide. The orchestrator judged both cases safe either way and shipped them as owner-ruling follow-ups (WI-27aa, WI-27ad), and did the same with the recovered-unproved promotion question (WI-27ab).
- **No outside opinion, again:** Codex was at its weekly limit and Gemini out for every round, and the stand-in had already reviewed, so the orchestrator decided alone (notes 45–61).
- **A reviewer's probe leaked into the shared worktree:** the stand-in saw an untracked `zz_flakylo_test.go` in the worktree. It was gone by the next check, and the orchestrator reproduced findings in its own copy of the tracked files instead.

**Product implication.**
- **Classify a reviewer split as a PRD question when it is one (P1–P7).** The factory tags a disagreement as "spec interpretation" when the reviewers agree on what the code does and differ on what the requirement asks. Such a split goes to the contract owner as a question with each reading's consequence. The factory ships the more conservative reading meanwhile, or records the chosen reading as a provisional decision tied to the question, rather than letting the orchestrator settle it.
- **Reviewers write probes outside the work tree (SEC-11).** Every reviewer probe goes to a per-reviewer overlay or copy, and the factory fails a round whose worktree gains an untracked file no implementor wrote.

## 63. Reviewers re-raised tracked follow-ups every round, and one finding flipped between high and follow-up

**What happened.** WI-26d (aa14ece) fixed the WI-26 round-cap findings in `internal/union`, `internal/overlap` and `internal/candidate`. It closed at the 3-round cap with five follow-ups (WI-26da–de, #242–#246), three of them low fix-scope items still open at the cap.
- **The same follow-ups came back every round.** `abort-backoff-hourly`, `supersession-missing-provenance-final`, `eviction-last-resort-owner-ruling`, `pending-full-wedge-cadence` and `overlap-budget-exhaustion-signal` were each re-raised by one or more reviewers after the orchestrator had already queued them, and twice the prd reviewer repeated points ruled out of scope earlier (the closure guard, the `AbortBackoff` knob) with no new evidence. Each round the orchestrator spent part of its budget matching new findings to old keys. The reviewers were never given the list of queued follow-ups and rulings.
- **Severity split with no tiebreaker.** On `caller-dependency-skips-extreme` the prd reviewer said high and the sec reviewer low. The orchestrator showed from main that a caller could already make an extreme unsatisfiable another way, and moved it to a medium follow-up owned with WI-26a. Codex (weekly limit) and Gemini were out, and the subagent had no way to start a fresh-context stand-in, so the call was the orchestrator's alone (notes 45–62).
- **Probes stayed out of the worktree.** After note 62, the orchestrator reproduced every overlap and supersession finding with Go build overlays kept in its scratchpad, with no writes to the shared worktree.

**Product implication.**
- **Give each review round the ledger of open follow-ups and rulings (AGT-5).** The factory passes reviewers the keys, one-line summaries and dispositions of every finding already queued or rejected for the item, and asks them to report only new evidence against those. A repeat with no new evidence is folded automatically instead of being re-triaged.
- **A severity split needs a recorded basis.** When reviewers differ by two or more levels, the factory records the evidence that settled it (here, behaviour already reachable on main) next to the finding, so the owner can audit a downgrade without rereading the round.

## 64. A follow-up queued mid-run never reached the record step, and suggested IDs collided

**What happened.** WI-26h (2bcbaf3) made the PIP-9 lookups in `internal/union` durable. It closed at the 3-round cap with five follow-up issues (WI-26ha–he, #247–#251), one of them a low fix-scope finding still open at the cap.
- **A queued follow-up got lost.** In round 2 the orchestrator queued `expand-first-bound-not-earliest` (the expand row binds the first train that answered, not the earliest ever qualified; it needs an owner sign-off on "first durably bound") and suggested the name WI-26hd. The final follow-up list handed to the record step didn't include it, so it was not filed. The only trace is the round-2 summary.
- **Suggested IDs collided.** Round 3 suggested "WI-26hd/he, or whatever letters come after the existing WI-26hd" for two other findings. The names were prose in round summaries, not reserved anywhere, and WI-26ha–hc were already cited in `docs/design/union.md` before any issue existed (note 57). The record step assigned the letters again from scratch.
- **A closed finding came back.** Round 2 closed `resolved-entry-doc-vs-expandevidence`; round 4 found a narrower form of it (`resolved-entry-index-rebind`) with a probe, and it was still open at the cap. Two reviewers found it independently, so the evidence was new, not a repeat.
- **No outside opinion:** Codex and Gemini were out for every round (notes 45–63).

**Product implication.**
- **Follow-ups go into a ledger when they are queued, not when the item is recorded (AGT-5).** The factory keeps one structured follow-up ledger per item that each round appends to, and the record step files from that ledger. A follow-up dropped between rounds then shows up as a diff, not as an absence nobody notices.
- **Reserve follow-up IDs at the moment they are first cited.** When a round names a follow-up ID in code, docs or a summary, the factory reserves it (or files the issue) then, so later rounds and the record step can't reuse or reassign the letter.

## 65. A finding rejected as "a later item's concern" went untracked, and a blocking dependency lived only in prose

**What happened.** WI-26hc (8f3f0e9) bound the PIP-9 expand merge to its record's Verify merge in `internal/union` and `internal/nonswitch`. It closed at the 3-round cap with four follow-up issues (WI-26hca–hcd, #252–#255), two of them low fix-scope test findings still open at the cap.
- **A rejection pointed at an item that never heard of it.** An earlier round rejected `expand-not-merged-unbounded-retry` as a WI-26b concern. Nothing recorded it against WI-26b, so the prd and sec reviewers raised it again, and the orchestrator turned it into a follow-up (WI-26hcc) that needs an owner ruling.
- **A blocking dependency was prose only.** WI-26b must not wire the expand entry points until WI-26hca closes the record-authenticity gap, but only a description bullet and the WI-26hc title said so; WI-26b's dependency column listed WI-26 and WI-27a. The sec reviewer noticed that the backlog driver schedules from the table, so WI-26b could have run first. The record step added WI-26hca to the column.
- **Severity split, decided alone.** On record authenticity the go reviewer said none, the stand-in low, and prd and sec medium. Codex and Gemini were at their limits, so the orchestrator split the finding: the cheap self-consistency and migration checks were fixed in the item, and authenticity went to WI-26hca (notes 45–64).
- **A queued follow-up was promoted to a fix.** Round 1's `expand-candidate-sha-unchecked` came back from the stand-in, and the orchestrator promoted it to a fix once it confirmed Verify already requires the merged commit to be a candidate.

**Product implication.**
- **"Defer to item X" is a write to item X (AGT-5).** When a round rejects or defers a finding because another item owns it, the factory appends it to that item's ledger and issue, or refuses the deferral. A deferral with no target entry counts as an open finding.
- **Blocking preconditions are structured dependencies.** When a follow-up must close before another item may proceed, the factory records it in the scheduler's dependency graph, not only in prose, and the scheduler refuses to start the dependent item while it is open.

## 66. Record-time obligations lived in round summaries, the WI-26b dependency gap came back, and follow-up IDs outgrew the workflow

**What happened.** WI-26hca (b6ef9de) made union read the expand record from Verify's stored pass and bound the contract assignment to it, in `internal/union`, `internal/verify` and `internal/nonswitch`. It closed after 4 rounds with six follow-up issues (WI-26hcaa–hcaf, #256–#261), one of them three low fix-scope findings still open at the cap.
- **Commit-message obligations got lost.** Every round summary told the commit step to name NFR-4 alongside PIP-9 and SEC-1 and to state the upgrade and rollback effect of the new `<repo>/n<pr>/ns` row. The code commit names only PIP-9 and SEC-1, states no upgrade effect, and its body is the follow-up titles joined by semicolons. The obligations were prose in the orchestrator's notes, and the commit step did not read them.
- **The note-65 gap recurred.** The design docs said a read-only Verify port must land before WI-26b wires the `NonswitchSource`, but no backlog row existed and WI-26b's dependency column did not name it. The prd and sec reviewers and the stand-in all raised it again (`wi26b-deps-missing-verify-port`), so the record step added WI-26hcaa to WI-26b's dependencies.
- **A fix was partly reversed a round later.** Round 2's `merge-ejected-before-observed` reversed part of round 1's `merge-copies-digest-any-state`. The stand-in and sec reviewers endorsed the old rule, and the go reviewer showed its liveness cost. With Codex and Gemini both out (notes 45–65), the orchestrator decided on the evidence and asked catch-up review to look at the choice.
- **Follow-up IDs outgrew the workflow.** The follow-ups of a three-letter item get four-letter IDs (WI-26hcaa). The work-item workflow's argument check was widened to three letters only for WI-26hca (0af6b17), so it will refuse every one of this item's follow-ups.

**Product implication.**
- **Record-step obligations are structured fields (AGT-5).** When a round decides something the commit or record step must do (requirement IDs to name, an upgrade or rollback statement, a test suite to run before commit), the factory stores it as a checklist item on the work item, and the commit step fails until each item is satisfied or waived with a reason.
- **A "must land before X" sentence in a design doc is a dependency (note 65).** The factory scans the item's doc diff for such preconditions and refuses to record the item until each names a backlog ID that is in X's dependency column.
- **Work item IDs need a scheme that nests without limit.** The factory derives follow-up IDs from a structured parent pointer, not from appended letters checked by a fixed-length pattern.

## 67. A round-cap fix item ended at its own round cap with a regression it introduced, and reviewer probes outlived the code they tested

**What happened.** WI-24d (afcecab) existed to close WI-24's round-cap findings in `internal/acceptance`. It ran 4 rounds and closed with seven follow-up issues (WI-24da–dg, #262–#268) covering 14 findings.
- **The fix item left its own regression at the cap.** Round 4's stand-in found that the new `keepPassOpen` wait reason lets a row move passed -> waiting with no audit record and no receipt (`kept-open-pass-wait-unaudited`, medium). Before WI-24d the transition was always audited. The round cap turned it into a follow-up, and the unattended-run policy let the commit go ahead because it is not an exploitable bypass. So an item whose purpose was to retire round-cap debt added new round-cap debt, including a regression in an audit trail (AGT-6, NFR-4).
- **Reviewer probes outlived the fix they probed.** Reviewers left proof tests in scratch copies and, once, an untracked `zz_probe_test.go` in the worktree. In round 3 the triage re-ran a round-2 probe that now failed with `store.ErrConflict`, which is the intended compare-and-swap retry; the probe's assertion predated the fix. The orchestrator had to tell a stale probe from a live defect by reading both.
- **Severity was again decided alone.** go rated the transfer race high, sec medium or low, and the stand-in low; in round 3 go rated the open-set finding a medium regression and the orchestrator made it a low follow-up. Codex and Gemini were out (notes 45–66).

**Product implication.**
- **A regression introduced by the item is not ordinary round-cap debt.** The factory tags each finding as introduced-by-this-diff or pre-existing. At the round cap, an introduced regression in an audit, authorization or gate path blocks the commit, or the factory reverts the hunk that caused it, instead of filing it as a follow-up.
- **Probes are versioned evidence.** A reviewer's reproduction is stored with the tree hash it ran against and its expected outcome (defect present or fixed). Re-running it on a newer tree reports "assertion predates fix" separately from "defect still present", and probes never land in the work tree.

## 68. Each round's fix opened a new held state, and the design doc promised what the code did not do

**What happened.** WI-24e (6aede0e) closed #161's leak-test, receipt-denial and receipt-size gaps in `internal/acceptance` and ran to its round cap with five follow-up issues (WI-24ea–ee, #269–#273) covering seven findings.
- **Fixes kept creating the next round's findings.** Round 2 made the intent reset wait for the live intent to confirm (SEC-10, NFR-5). That added a "held" state, where the view runs ahead of the live intent. Round 3 found that a run in flight during a hold could feed unconfirmed Then text to the coder, and a race left a row on the new intent with no reset. Round 4 found that a block created during a hold leaves the open set and is never lifted (`held-pass-block-leaves-open-set`, medium, a regression from this item), and that a held pass records the wrong wait reason. Both were still open at the cap and became WI-24ec. Note 67 described the same pattern in WI-24d.
- **The design doc promised a guarantee before the code met it.** `docs/design/acceptance.md` step 3 says a held block stays on the poll until the live intent confirms. The go reviewer and the triage disproved that with a probe in a scratch copy. Earlier, the prd reviewer saw that the new doc text claimed a human re-approval that the lift did not check. The sec reviewer's probe showed that the proposed denial test would fail against the current code, so the finding was a code fix, not just a missing test.
- **Severity was decided alone again.** The prd reviewer rated the unconfirmed-intent reset medium. The sec reviewer and the stand-in rated it low and pre-existing. Codex and Gemini were out (notes 45–67), so the orchestrator decided on the evidence.

**Product implication.**
- **A new state needs its own review pass (P6, NFR-5).** When a round's fix adds a state or hold to a state machine, the factory lists every transition that can happen in that state: in-flight runs finishing, blocks, passes and open-set membership. It requires a test for each transition before the next round, instead of letting reviewers find them one round at a time.
- **Design-doc guarantees are checked claims.** Each sentence in an item's design-doc diff that states a guarantee ("stays on the poll until", "lifts only when") names the test that pins it. The record step refuses the item when a named test is missing or a reviewer's probe shows the claim is false.

## 69. Fix rounds wrote assertions that could not fail, and code cited follow-up IDs before anyone reserved them

**What happened.** WI-24eb (7e6e914) carried out the owner decision on #270 in `internal/acceptance` and ran 4 rounds. It closed with three follow-up issues (WI-24eba–ebc, #277–#279) covering five findings.
- **New tests asserted on data that never exists.** Round 4 added `TestRepair_RunnerUnavailableHeldAfterResetDeniesInputs` to close a round-3 finding. Its offender check reads an `offenders` audit attribute that no code path writes, so it passes whatever the offender set is. Its qualification subtest asserts only `!Passed`, which holds for any blocked row. Four reviewers reported the first, three the second, and both were still open at the round cap. The item before it (WI-24db) also ended with a vacuous assertion at the cap (`transfer-test-vacuous-hash-assert`). A test written to close a finding was counted as closing it, though it could not detect the defect.
- **Follow-up IDs were cited before they existed, again.** From round 2 on, `schedule.go` and `docs/design/acceptance.md` cited WI-24eba for the missing exit. Each orchestrator report had to tell the recorder which finding gets which letter so the in-tree references resolve. Notes 40, 57 and 66 describe the same problem.
- **A reviewer disagreement was settled alone.** The prd and sec reviewers expected different wait reasons for a merge without a pass after the reset. The orchestrator settled it by reading `blockMergedWithoutPass`. Codex and Gemini were out (notes 45–68).

**Product implication.**
- **A test that closes a finding must fail without the fix (AGT-5).** When a round adds a test to close a finding, the factory runs it against the pre-fix tree, or against a mutant that removes the guarded branch, and only marks the finding closed if the test fails there. An assertion that reads a field or attribute no production code writes is flagged at review time.
- **Reserve follow-up IDs when first cited (note 66).** A follow-up ID that appears in code or a design doc is reserved in the backlog, with the finding key it belongs to, in the same round, so the record step reads the mapping instead of relying on round summaries.

## 70. Round-one follow-ups lived only in a round summary again, a fix opened the next finding, and obligations piled onto items that do not exist yet

**What happened.** WI-24c (1189e4e) landed the production acceptance dispatcher, driver and candidate picker in `internal/acceptance` and ran to its round cap. It closed with fourteen follow-up issues (WI-24ca–cn, #280–#293) covering 17 findings plus five review notes.
- **Round-one follow-ups missed the final list.** The round-1 orchestrator named five follow-ups (store-side halt fencing, the stored switch config, the switch dependency closure, the check-run leak obligation and candidate egress). None of them reached the 17-item list the record step received. The recorder rebuilt them from the round summary, and the design doc already cited WI-24ca–cd and WI-24ck for some of them (notes 52, 64, 66, 69).
- **A fix opened the next round's finding.** Round 1 fixed concurrent over-admission by reserving a runner slot under the lock in `Admit`. Round 2 found that the reservation leaked when a pass waited or rolled back, which starved the pool. The orchestrator confirmed the leak by re-running the reviewers' scratch repros after checking that the scratch files were byte-identical to the worktree, then chose a per-pass reservation alone (note 68).
- **Obligations landed on items that do not exist yet.** Several findings can only be fixed in the WI-24cb adapters or the WI-24b serve wiring. The record step had to turn design-doc prose ("an adapter must keep these invariants", "WI-24b must not wire acceptance until WI-24cb, WI-24ca and WI-24eba have landed") into issue acceptance criteria and backlog notes. WI-24b now waits on three items plus two wiring checks (note 66).
- **The commit named requirements it does not complete.** The commit subject cites PIP-3 and SEC-6, which stay library-level until WI-24cb and WI-24b. Two round reports had to tell the recorder not to mark them complete.
- **Disposition was decided alone.** The orchestrator moved the sec reviewer's hanging-candidate finding (it had a proof of concept) from fix to follow-up, and reclassified the TTL oversubscription finding as a configuration check. Codex and Gemini were out (notes 45–69).

**Product implication.**
- **Every follow-up a round report names joins the item's finding list in that round (NFR-5).** The record step reads one list, keyed by finding, and refuses to record while a round report names a key that is not on it.
- **Obligations for unbuilt work are acceptance criteria on that work, not prose.** When a finding's fix belongs to a later item, the factory adds a criterion to that item's issue in the same round, with the finding key and a named test. A serve or wiring item lists its blocking items as data, so its readiness can be computed.
- **Requirement claims carry a level.** A commit or backlog entry records each ID as library-level, wired or accepted, so "cites PIP-3" can't be read as "PIP-3 done".

## 71. Follow-ups grew faster than items closed

**What happened.** After WI-32, ten items (WI-32 to WI-24eb) opened 51 follow-up issues, holding 113 findings: 96 low, 17 medium, none high or critical. The backlog reached 253 rows to do and 63 done. Every item ended at the round cap, and the user asked whether the agents were being overly cautious. Each cause was reasonable on its own:
- **No filing floor.** Triage could fix a finding, reject it or defer it. Anything deferred or still open at the cap became an issue and a backlog row, whatever its severity, so a weak assertion in a test got its own row.
- **Every round re-reviewed the whole change.** Fresh reviewers found problems in the previous round's fixes (WI-24db closed 7 findings in round 1 and found 4 new ones in round 2), so the rounds rarely reached zero.
- **Adversarial briefs on every reviewer.** The stand-in assumes the change is wrong; the security reviewer works under "a control without a denial test is not done"; the PRD tracer reports any partial coverage as a gap.
- **Unwired code.** Most "this trusts its caller" findings could only be fully fixed by the wiring item, so each one became a "blocks WI-26b" or "with WI-24b" row (note 72).
- **The volume didn't buy the important findings.** The one real outside review in the period, Codex's Phase 5 milestone review, found five P1 issues that several stand-in rounds had missed.

The user approved four workflow changes. A floor: low findings are fixed or listed once as untracked nits on the item's issue, and only medium-or-higher findings are filed. Rounds after the first review only the fix delta, from the tree the previous triage recorded. Trust-boundary findings in unwired code go on the wiring item's checklist. Follow-ups are merged into an existing open issue when one covers the topic.

**Product implication.**
- **Review output needs a budget and a floor (AGT-5, COST-5).** The factory files tracked work only above a severity floor the owner sets, and keeps lower findings as an attached checklist. A run that produces more tracked follow-ups than it closes is a signal the owner sees, not a silent default.
- **Converge by reviewing deltas.** Re-review rounds are scoped to the change since the last review, so a fix round can't reopen settled code. A full re-review is reserved for the milestone review and for an independent model.
- **Independence over volume.** One review by a different model found more of what mattered than many same-family rounds. The factory spends its review budget on independent reviewers at milestones, rather than on more rounds from the same family.

## 72. A commit step that couldn't wait for its own checks, and a wiring item that kept moving away

**What happened.** WI-26hca (b6ef9de) passed four review rounds, then failed twice at `commit`.
- **The commit agent couldn't wait.** The change touched `internal/store/`, so the commit step had to run `make check` (about 10 minutes) and `make test-postgres` (about 20). Neither fits in one foreground command. The workflow tells agents to run them in the background and wait for the notification. But the commit agent returns a structured result, and when it paused to wait, the harness made it return at once. The first time it returned mid-`make check`. The second time, after the dispatcher added "wait for both", it did the same. Nothing was committed either time.
- **The dispatcher ran the checks itself.** It recorded the staged tree hash and ran both checks in its own background task. `test-postgres` passed; `make check` failed only on the two tracked flakes (#209 and #102), neither in a staged package, and both passed 3/3 on rerun. It then resumed the commit stage with a note: confirm the tree hash, commit, and don't rerun the checks. That worked.
- **Three items in a row each added a new blocker for the item they were meant to unblock.** WI-26b (union serve wiring) was to follow WI-26d and WI-26h. WI-26h's record added #249 ("blocks WI-26b"). WI-26hc, which closed #249, added #252. WI-26hca, which closed #252, added #256. Each new blocker was the next place where data crosses a trust boundary at the adapter: first the merge, then the expand record, then the qualification and assignment. Each could only be closed fully by the wiring it was blocking. Every item was reviewed by the stand-in alone, because both outside models were out of quota.

**Product implication.**
- **Long checks run outside the agent that has to answer (NFR-5).** An agent that has to return within a turn shouldn't own a 20-minute check. The factory runs long verification as its own durable job, keyed to the exact tree it checks. The commit step only reads that job's result for the same tree hash. This matches the exact-revision rule the factory applies to gates.
- **Spot a blocker chain and re-scope.** When a pre-requisite item's follow-ups keep producing new "blocks X" items for the same X, and each says the full fix needs X, the factory stops chaining. It proposes folding the remaining blockers into X, or marking X's trust boundary explicitly, and asks the owner, instead of starting another pre-item.

## 73. Two writers numbered the same log

**What happened.** This log has two writers. Each work-item run's record step adds the next numbered note on its branch, and the dispatcher adds notes directly on main. Each picks "the next number" from the copy it can see. Three times in one day they took the same number. The dispatcher's notes 62 and 63 duplicated notes that runs had already added on their branches, and WI-24c's integrate step then failed on a textual conflict between its note 70 and the dispatcher's 63, which sat at the same spot. The dispatcher finished the rebase by hand, renumbering its notes to 71 and 72, then updated the code SHA in the docs commit, re-ran `make check` and fast-forwarded main. The same day's triage closed issues whose IDs design docs still cited (WI-26hb, WI-26hcab, WI-26hcad and WI-24ea), and the dispatcher had not checked for citations before closing them.

**Product implication.**
- **Shared append-only records need allocation, not inference (NFR-4).** A sequence that several writers extend concurrently is numbered by an allocator that reserves the next number atomically, like the factory's audit log, or is keyed by something writer-unique such as the item ID plus a timestamp. Rendering an ordered view is a separate step.
- **Closing a tracked item checks its references.** Before the factory closes or drops a follow-up, it searches code and docs for the ID and either updates those references or keeps the item open.

## 74. Nits from the new floor did not reach the record step

**What happened.** WI-24cd (dda74e8) moved the holdout pins check inside `Open` (PIP-15, SEC-10) and closed after 3 rounds with no follow-ups. It was one of the first items run under the note-71 floor, where low findings are fixed or listed once as untracked nits on the item's issue.
- **The nits got lost on the way to the record step.** Round 1's triage listed three findings as nits for #283 (`unpinned-open-exported`, `switchkey-not-pinned` and `refused-attempt-longer-hold`), and rounds 2 and 3 repeated that they "stay listed as nits". The record step's brief said "Nits (0): none", so nothing was posted on the issue. The recorder found them only in the round summaries' free text. This is the note-70 gap again (round-one items missing from the final list), now for the new nit category.
- **Two of the three nits were also obligations on other items.** `switchkey-not-pinned` is work for WI-24cj, and the longer hold of a refused attempt is a WI-24ca concern. The design doc already said so, and the recorder copied both into the backlog as notes for those items.
- **Disposition was decided alone.** The PRD reviewer asked whether a forged-job attempt should count toward `MaxAttempts` (P6). The orchestrator decided no user decision was needed. Codex and Gemini were out (notes 45–73).

**Product implication.**
- **Nits are a typed list, carried like follow-ups (AGT-5, note 70).** Every finding a triage marks as a nit joins the item's finding list with disposition `nit` in that round. The record step reads that list, and it refuses to record while a round report names a nit key that is missing from it. A nit that names another item becomes a note on that item, not only a line on this one's issue.

## 75. A design doc named a follow-up nobody had filed, and one gap arrived under two keys

**What happened.** WI-24ck (edf6f5e) fenced the holdout store's `RecordOutcome` on the halt state (SEC-6) and closed after 3 rounds.
- **The doc cited an untracked ID.** The design check deferred the store-side window on `Open` and `OpenPinned`, and the implementor wrote "Follow-up WI-24cka" into halt.md's Known windows. No issue or backlog row existed for it. A reviewer caught this in a later round. Without that catch, the SEC-6 gap would have been recorded only in prose that cites a non-existent item.
- **One gap, two keys.** The design-check deferral (`open-halt-window`) and the review finding (`open-not-fenced-store-side`) describe the same window and the same fix. Both reached the record step as separate follow-ups, and the recorder merged them into one issue (#294).
- **Severity decided alone again.** The orchestrator raised the reviewers' severity for the window to medium (an unmet SEC-6 v1 clause). Codex and Gemini were both out (notes 45–74), so no outside opinion was taken. Two reviewers ran the PostgreSQL halt tests; the orchestrator did not rerun them.

**Product implication.**
- **A cited follow-up ID is allocated before it is written down.** When an agent writes a follow-up ID into a design doc or code comment, the factory files the tracked item in the same round, or the reference check (note 73) flags the citation as dangling.
- **Findings are deduplicated by location and fix, not by key.** Before filing, the record step groups findings that name the same file and the same suggested fix, whichever round or reviewer produced them.

## 76. A fix that two rounds patched was removed in the third

**What happened.** WI-24ca (324d7fa) added early release and re-dispatch of fenced and unopened acceptance attempts (PIP-15, P6, SEC-6) and closed after 4 review rounds.
- **The same finding came back with the same key in each round.** Round 1 found that a failed scheduler pass loses the halt credit of a fenced attempt (`halt-credit-lost-on-failed-pass`). The round-2 fix covered only live adoption. The round-3 reviewer re-listed the key because the attempt could already be dead, or two passes could fail in a row.
- **The third round removed the fix.** In round 3 the reviewers split: two rated the cross-pass credit medium, one said it matched the normal path, and one called it pre-existing. The orchestrator probed a scratch copy and found a case where the cross-pass rule credited more than the normal path does. Every rule it traced without a saved halt reading had such a case, so it removed the cross-pass credit under P6. The finding became a fail-closed nit.
- **The nit's stated bound was wrong.** The doc and the code comment written for that reversal said a failed pass can page "up to one attempt early". In the final round all four reviewers found that k failed passes can cost k+1 credits. That was listed once as a nit because the round cap had been reached.
- **Decided alone, and the long checks were left out.** Codex and Gemini were out (notes 45–75), so the orchestrator settled the split from evidence alone. It ran none of the tests itself. Reviewers ran the changed PostgreSQL packages, but nobody ran the full `make test-postgres` for a diff that touched store code before the commit.

**Product implication.**
- **A finding that comes back after a fix needs a design ruling, not another patch (AGT-5).** When a key reappears after its fix round, the factory stops patching it. It asks for an explicit rule (for example, "a credit needs a durable reading taken before the fault") and the tests that enumerate its cases. Then it implements the rule in one step.
- **A stated bound is a test.** A doc or comment that claims a bound ("at most one attempt early") gets a test that drives the worst case. Otherwise the claim is wording only, and reviewers find it wrong only at the last round.
- **The commit gate runs the checks the diff needs (NFR-5, note 72).** A diff that touches store code cannot be committed until `test-postgres` has passed on the exact staged tree. A reviewer's partial run does not count.

## 77. Four reviewers found the same low gaps, and the store-code merge condition was still prose

**What happened.** WI-24cka (70c8258) fenced the holdout store's `Open` and `OpenPinned` on the halt state (SEC-6, PIP-3, NFR-5) and closed after 3 rounds with no follow-ups and no nits.
- **Most findings arrived twice.** In round 1 the doc wording finding came from both the Go reviewer and the stand-in, and two coverage gaps (`OpenPinned` halt coverage, runner recovery) each came from both the PRD and security reviewers. In round 2 the PRD and security reviewers again raised one new finding together (the pool's `halted` class untested). The orchestrator merged them by hand each round.
- **The PostgreSQL check was still left to reviewers.** In round 1 the orchestrator rejected a "PG tests unverified" finding because the Go reviewer had run them green. In round 2 it did not run them and wrote that `make test-postgres` "before commit is still the standing merge condition". Note 76 asked for that gate. It still exists only as a sentence in a round summary.
- **Decided alone again.** No reviewers disagreed, and Codex and Gemini were out (notes 45–76), so no outside opinion was taken on a security-relevant diff.

**Product implication.**
- **Overlapping reviewer scopes should be deduplicated before triage (note 7, note 75).** When two reviewers' scopes both cover a finding (PRD coverage and security denial tests, for example), the factory merges findings by location and fix before the orchestrator sees them, and records which reviewers raised each one.
- **A merge condition is a gate, not a remark (NFR-5, note 76).** The checks a diff needs are derived from the files it touches and are run against the staged tree by the commit step. A round summary can't waive them or vouch for them.

## 78. A fake hid the dedup under test, and a flake on main surfaced only in triage

**What happened.** WI-24ce (e5875ca) pages the owner when admission refuses a dead run's retry for longer than `AdmissionWait` (PIP-15, P6) and closed after 4 review rounds with one follow-up (WI-24cea, #295) and two nits on #284.
- **The test fake did the code's job.** In round 2 the go and security reviewers found that the test `fakePager` dropped repeat pages by key, the same dedup the scheduler is meant to do. The orchestrator removed the scheduler's dedup in a scratch copy and no test failed except one reopen case. The fake was changed to record every call.
- **The flake came from the orchestrator, not a reviewer.** While reproducing that finding with repeated runs, the orchestrator saw `TestScheduler_ShortOutageRecoversWithBackoff` fail (about 1 in 15 on the staged tree). It then reproduced it on main (1 in 30), so the flake predates this item. No reviewer ran the package more than once, and no issue tracked it.
- **Severity split, decided alone again.** In round 1 two reviewers rated the per-run page key medium and two rated it low. In round 2 the fakePager finding split medium and low. The action was the same either way, and Codex and Gemini were out (notes 45–77), so no outside opinion was taken.

**Product implication.**
- **A fake records; it doesn't decide (P6).** A hand-written fake for an outbound port (pager, notifier, forge) records every call as made. Dedup, idempotency and rate rules belong to the code under test, and the factory's test review flags a fake that reimplements them, because then removing the real rule breaks no test.
- **Repeated runs belong to the gate, not to whoever happens to triage (NFR-5, notes 33, 34).** The verify step runs each changed package several times with `-shuffle=on`, checks failures against a per-test flake baseline on main, and files a pre-existing flake against the package rather than the item that hit it.

## 79. A fix's regression got a new key, and the last round's fixes became nits

**What happened.** WI-24cf (dfcec93) records a stalled candidate as a timeout and tears down after the record (PIP-15, P6) and closed after 4 review rounds with no new follow-ups, two medium findings added to WI-24eba (#277) and WI-24ci (#288), two wiring items on WI-24cb (#281) and four nits on #285.
- **The regression was filed under a new key.** The round-2 fix for `complete-report-voided-at-deadline` added an `allReported` shortcut that let a report cut by the deadline bypass the chargeable-budget check. All four reviewers found it in round 3, and two confirmed it with probes. The orchestrator closed the old key because its original defect was fixed and tracked the regression as `allreported-bypasses-chargeable`. The key history no longer shows that one fix caused the next finding, which is the pattern note 76 asks the factory to catch.
- **Each round's fix opened the next round's findings.** Round 3 found a double read of the deadline and dropped `ErrCandidateDown` reports; the round-3 fix added the `unexpected-error` taint, and round 4 found that the Executor contract and the code disagree about that symptom, plus a stale comment and a misdescribed edge case. All were low and cheap, and all were marked `fix`.
- **The cap turned fix items into nits.** Round 4 was the last round, so its three `fix` items were never applied. They were recorded as untracked nits on #285, including a one-line comment correction three reviewers reported.
- **Decided alone again.** No reviewers disagreed, and Codex and Gemini were out (notes 45–78), so no outside opinion was taken on a diff that reorders runner gate checks and changes how untrusted executor reports are charged.

**Product implication.**
- **A finding introduced by a fix carries its parent's key (AGT-5, note 76).** The review step links a new finding to the fix that caused it, so a chain of fix-induced findings counts as one recurring finding and triggers the design-ruling stop, instead of reading as fresh, unrelated keys.
- **The cap leaves room to apply cheap fixes.** When the last review round confirms only low, doc- or comment-sized `fix` items, the factory applies them and runs the verify gate without another review round, rather than downgrading them to untracked nits. Anything that changes behavior still goes to a follow-up.

## 80. A test's wait helper read a fake that the rig bypassed

**What happened.** WI-24cea (10bf71a) fixed the flake in `TestScheduler_ShortOutageRecoversWithBackoff` that note 78 found (#295) and closed after 2 review rounds with no follow-ups and no nits.
- **The wait observed the wrong fake.** The test's wait loop counted runs through `attemptCalls`, which reads the rig's fake dispatcher. The pool rig bypasses that dispatcher, so the count dropped on every pass and the wait returned before the scheduler had settled. The test then moved the clock early, about 1 time in 15 to 30.
- **Three reviewers sent one finding.** In round 1 three of the four reviewers reported the same unused return value from `waitSettled`, and the orchestrator merged them by hand again (notes 7, 75, 77).
- **Decided alone again.** No reviewers disagreed, and Codex and Gemini were out (notes 45–79), so no outside opinion was taken. The diff touched only test code.

**Product implication.**
- **A test wait observes the path under test (P6, note 78).** A helper that waits for the system to settle reads state the code under test writes, not a fake that one rig configuration bypasses. The factory's test review flags a wait or count that reads a fake the exercised path doesn't call, because such a wait passes by timing alone.

## 81. Half an item's title moved to another item through a design note

**What happened.** WI-24cj (1d14c14) pins the switch key and persists the canonical `SwitchConfig` v2 (PIP-3, NFR-4, SEC-10). Its title also promised the switch prerequisite closure, which it did not deliver.
- **The scope moved, but the issue didn't hear about it.** No dependency source for Acceptance exists before WI-26a, so the orchestrator accepted deferring the closure as a sequencing call. The hand-off was written into `docs/design/acceptance.md` and a backlog note, but WI-26a's issue (#163) said nothing about Acceptance, prerequisites or `SwitchConfig`. Once #289 closed, the obligation would have lived only in a design note. A reviewer caught it as `prereq-closure-deferred-untracked`, and the recording step merged it into #163 with a wiring checklist.
- **The PostgreSQL gate was prose again.** The round summaries said `make test-postgres` "is required before commit", and the last triage did not run `make check` or the PostgreSQL tests. Note 77 already asked for this gate.
- **Decided alone again.** No reviewers disagreed, and Codex and Gemini were out (notes 45–80), so no outside opinion was taken on a diff that changes holdout pinning and qualification binding.

**Product implication.**
- **Deferred scope is transferred, not described (PIP-3, AGT-5).** When an item delivers less than its title, the factory retitles it or records the remainder on the receiving item's issue in the same step, with the requirement clauses that stay partial. A design note alone does not count as a hand-off.
- **A merge condition is a gate, not a remark (NFR-5, notes 76, 77).** Store and migration changes trigger the PostgreSQL suite in the commit step against the staged tree.

## 82. A round-1 follow-up survived only by being re-listed every round

**What happened.** WI-24ci (6dfefc4) checks the acceptance run budget and charges a deadline overrun only inside the suite's bounds (PIP-15, P6). It closed after 4 review rounds with one follow-up merged into WI-21k (#155), one wiring item on WI-24cb (#281) and three nits on #288.
- **A follow-up was carried in prose.** Round 1 deferred the static refusal of oversized suites (`suite-sizing-static-refusal`) to #155. Nothing was written to #155 during the run, so each later round had to re-list the key with `existing_issue` 155 to keep it from being dropped. Two prd findings in later rounds (#155 tracking, the uncharged band) were really the same gap and were folded into it by hand.
- **A fix brought back the defect the item exists to remove.** The round-2 sizing fix let a `ProvisionTimeout` overrun be charged again, which is the misattribution WI-24cf and WI-24ci set out to end. Three reviewers found it in round 3 and rated it low or medium. The orchestrator raised it to medium, but it got a new key rather than its parent's (note 79).
- **The cap left a doc fix unapplied again.** The "never charged whatever its result" overstatement was open for three rounds. The orchestrator decided to narrow the docs, not the code, but round 4 was the last round, so that wording change and the adapter contract text became untracked nits on #288 (note 79).
- **Decided alone again.** Go and prd reviewers disagreed on the severity and direction of the doc fix, and all four reviewers found the CheckBudget undercount that let a candidate steer its own classification. Codex and Gemini were out (notes 45–81), so the orchestrator reran the security reviewer's proof of concept and decided on the evidence.

**Product implication.**
- **A deferral is filed when it is decided (AGT-5, note 81).** When a review round defers a finding to an existing issue, the factory posts it on that issue in the same step and links the key to the comment, so later rounds see it as tracked instead of re-raising or re-listing it.
- **Note 79's cap rule applies to contract text too.** A last-round fix that only narrows docs or adapter contract wording is applied before the commit, not left as an untracked nit, because the next item (here WI-24cb) builds from that text.

## 83. A question for the owner ended up as an untracked nit

**What happened.** WI-24eba (192c6cf) lifts a runner-unavailable block on runner health or an admin clear (PIP-15, INT-9, P6, SEC-10). It closed after 4 review rounds with no follow-up issues, two wiring items each on WI-24b (#158) and WI-24cb (#281), and eight nits on #277.
- **An owner question became a nit.** The planner read "an operator clears it" (#270) as "an installation admin", the most restrictive reading, and install.md had described admins as halt and resume only. Every round flagged that the owner should confirm this. It ended as an untracked nit (`operator-role-admin-only-ratify`) on #277, so nothing asks the owner.
- **One receipt fix opened the next round's finding three times.** The lifted receipt was unstable in round 1, still produced two receipts after the round-2 fix, showed a stale budget after the round-3 fix, and in round 4 the docs no longer matched the edited-receipt case. Each round gave it a new key (notes 79, 82), and the reviewers split on severity in rounds 2 and 3.
- **Decided alone again.** Codex and Gemini were out (notes 45–82), so the orchestrator settled each severity split by reproducing the defect with its own probe in a scratch copy.

**Product implication.**
- **An open owner question is a decision, not a nit (P7, AGT-5).** When a reviewer or planner says an interpretation needs the owner's confirmation, the factory raises it as a decision request with a testbed on the item's issue, the same way it raised #270, rather than recording it in a nit list that nobody reads.
- **Note 79's parent key applies across a receipt's rounds.** A finding on the same receipt or state field that a previous fix touched carries the parent's key, so three rounds on one receipt trigger the design-ruling stop.

## 84. A round-1 wiring note left the run in a triage summary

**What happened.** WI-24cc (1b4b301) pages the owner on a bounded candidate wait and caches ancestry answers (PIP-15, P6). It closed after 4 review rounds with no follow-up issues, no wiring items and two nits on #282.
- **A wiring note was decided and then dropped.** Round 1 ruled that `ancestry-cache-unwired-scheduler-test` was "a wiring note for the WI-24b (#158) checklist: build one Picker per process". The final record reached the recording step with zero wiring items, so the note existed only in the round-1 triage text. The recording step found it there and added it to WI-24b's backlog bullets by hand; nothing was posted on #158. Without that, the cache could ship wired one Picker per pass and never hit.
- **Round-1 nits survived only because the design doc listed them.** `picker-error-outside-bound` and `candidate-wait-counts-halt-downtime` were to be "listed once on the item's issue", but only the last round's nits reached the recording step. They are not lost only because the design doc already records them as residuals (2) and (1).
- **A full round went on one missing test.** Round 3 changed only comments and docs, and its one finding (a missing test for the same-set replan) took round 4. The orchestrator chose fix over nit because the test protects a P6 bound.
- **Decided alone again.** Reviewers agreed on every material point, and Codex was out (notes 45–83), so no outside opinion was taken on a diff that changes the halt-guarded owner page and how containment proofs are cached.

**Product implication.**
- **Every triage decision is carried forward as data, not prose (AGT-5, notes 81, 82).** When a round classifies a finding as wiring for another item or as an untracked nit, the factory adds it to the item's running record of wiring items and nits at that moment, so the recording step receives every round's decisions, not only the last round's.

## 85. Paying down 22 owed outside reviews in one night

**What happened.** For about two days, 22 items (WI-40c through WI-24eba) were reviewed only by the Claude stand-in, because Codex and Gemini were both out of quota. Gemini came back early on 2026-12-01, about 46 hours before its quota error said it would. The dispatcher held all new work and ran the 22 catch-up reviews one at a time, highest risk first, in roughly three hours. Each review was checked by a fresh verifier agent against main, using scratch tests where the rating mattered, and anything at medium or above was filed under the floor.
- **Yield.** Gemini raised about 150 findings across the 22 commits. Most were already fixed by later items or already tracked. Three needed new tracking: #296 (a new medium in the protected-path engine), #276 (reopened: a transfer receipt can disclose a private repo's name) and #297 (new medium: a wedged pool never pages for first runs). Three times Gemini rated a finding P1 that the stand-in had missed or rated low, and in two of those the dispatcher's own 2026-11-30 triage had closed it as low.
- **The triage held up overall.** Gemini re-raised about 20 of the 28 issues closed in that triage. Verifiers re-rated 2 as medium (#276 and the #284 nit that became #297) and confirmed the rest, with reasons: fail-closed behaviour, fixed later, bounded liveness, or an audit-detail gap.
- **Gemini's ratings ran high.** Its P0s and P1s were mostly about code a later item had already changed (it reviewed each commit on its own) or about code that nothing calls yet. Without verification, its ratings would have reopened a dozen issues.

**Product implication.**
- **An independent model's ratings need a verifier against current code (AGT-5).** An outside reviewer looking at one commit can't see later fixes or what is wired, so the factory checks every outside finding against the live tree before acting on its severity.
- **Re-check triage that drops findings.** When findings are dropped under a floor, the factory samples them for an independent re-review once one is available, and tracks how often a dropped finding comes back at medium. That rate is the measure of how well the floor is calibrated.
- **Clear review debt in bursts when quota returns.** Holding live work and running catch-ups back to back, each verified, cleared two days of debt in a few hours without reopening noise.

## 86. Earlier rounds' nits fell out of the record again, and a PRD question stayed in a round summary

**What happened.** WI-24ceb (be6c2e5) pages the owner when a run that starts through grant waits too long for admission (PIP-15, P6; #297, from the Gemini catch-up in note 85). It closed after 4 review rounds with no new issues, two follow-ups posted on existing issues (#158, #265), one wiring item on WI-24b (#158) and seven nits on #297.
- **Round-cap nits from earlier rounds were dropped again.** Rounds 2 to 4 each told the record step to list `admission-paged-no-last-fallback` and `admission-gap-near-2x-poll-untested` once on #297. The final record carried only the last round's seven nits, so those two exist only in the round summaries. This is the gap note 84 described, recurring one item later.
- **Reviewers asked for opposite changes, and the orchestrator decided alone.** The stand-in's missed-page finding and the go and prd reviewers' early-false-page finding pulled the episode clock rule in opposite directions. Codex was at its weekly limit until 2026-12-05 and Gemini returned 429 for about 40 minutes, so the orchestrator chose a gap rule for paged episodes only, on P6's preference for a false page over silence, and kept the other side as a documented residual.
- **A PRD question has no owner.** The prd reviewer noted that P6 and PIP-15 don't literally require a bound or a page for resource waits; the rule comes from #297's reading of P6. The run suggested an owner clarification, but the remark stayed in a round summary and was not raised anywhere the owner would see it.

**Product implication.**
- **Note 84's running record has to be built, not restated.** Every nit or wiring decision from any round goes into the item's running record when it is made, and the record step checks that each key a round summary names appears in what it posts.
- **A "the PRD may need clarifying" remark is an owner decision request (P7, note 83).** The factory raises it on the item's issue with the reading it chose and the alternative, instead of leaving it in reviewer prose.

## 87. A test written to close a finding never reached its block, and two reviewer-seen flakes went unrecorded

**What happened.** WI-40cf (5f5784f) checks symlinks and submodules at wildcard-protected paths as protected-location-indirect (CON-6, SEC-1; #296, from the Gemini catch-up in note 85). It closed after the round cap with one follow-up (WI-40cfa, #298, medium) and five nits on #296.
- **A fix that looked done was not.** A fix round added `lstat_errors_on_changed_link` to cover the Lstat failure path of `escapingSymlinks`. The subtest passed, but the collector Lstats the same path first, so the error came from there. Only a `-coverprofile` run in a later round showed the target block with 0 hits. The finding stayed open through 3 fix rounds and ended as a nit, although turning that `return` into `continue` would fail open with no test noticing.
- **Evidence was borrowed across reviewers.** The orchestrator took one reviewer's mutation result and another's budget measurement without re-running either. It did reproduce every finding it rated medium with its own scratch probe.
- **Flakes were seen and not recorded.** The go reviewer saw `internal/cost` `TestRecordCIJobs_EveryAttemptCounted` fail and the prd reviewer saw `cmd/factory` `TestServe_VerifyWritesAdmissionCheckWithWriterToken_PIP2` fail under load, both in packages this diff does not touch. Neither was re-run or added to the known-flake list, so the next item that hits them starts from nothing.
- **The last-round finding came from the outside model alone.** Gemini raised `link-dir-prefix-unchecked` in round 4; no other reviewer had tested parent-directory collisions. With Codex at its limit until 2026-12-05, the orchestrator verified it with a probe and took no second outside view.

**Product implication.**
- **A test that claims to close a finding must show it reaches the code (AGT-5).** When a finding names an untested branch, the factory checks the fix with a coverage profile or a mutation of that branch, not by the new test passing.
- **A flake a reviewer reports outside the diff is recorded when it is seen.** The factory re-runs it once and, if it fails or cannot be re-run, adds it to the known-flake list with the package, test and item that saw it, so later runs can tell it from a regression.

## 88. A nit had no slot in the review schema, so it was filed as rejected

**What happened.** WI-18ae (db4e36c) fixes the serve verify rig flake that note 87 saw go unrecorded (#209, PIP-2, NFR-5). The diff is test-only and closed with no follow-ups and two nits on #209.
- **The schema forced a wrong label.** The prd reviewer noted that the 15s `eventually()` bound only fails a hang. The orchestrator agreed it was a nit, but the round's output schema has a nit slot only under confirmed findings, so it went into `rejected` with a note asking the record step to treat it as a nit. It reached #209 only because the record step read the free-text field note.
- **The fix was proven under load, outside the worktree.** The orchestrator built a `-race` test binary in the scratchpad and ran `TestServe_` as 8 parallel processes x 25 runs: 200/200 passed. The logs live only in the session scratchpad; the commit message carries the result.
- **Decided alone again.** The reviewers agreed and Codex was at its limit (notes 86, 87), so no outside opinion was taken; the orchestrator checked the ordering claims itself in `internal/verify/member.go`.

**Product implication.**
- **Triage outcomes are a closed set the schema must cover (AGT-5, notes 84, 86).** Every reviewer finding ends as fix, follow-up, wiring, nit or rejected, at any confidence. The factory's round output has a slot for each, so a nit is never smuggled through `rejected` and recovered only from prose.
- **Load proofs are kept as evidence.** When an item claims a flake fix by a stress run, the factory stores the run's summary (command, counts, CPU load) with the item's record, not only in an ephemeral scratch directory.

## 89. Each fix round moved a scan's edge, and a sibling scan's gap stayed in a round summary

**What happened.** WI-28d (f3fd354) deflakes the stop-timeout test and pins kagent lookup and fake-import denials (SEC-11, RUN-2, RUN-6, all partial; #102). The diff is tests plus `docs/design/runtime.md`. It closed at the round cap with no follow-ups and five nits on #102.
- **The fake-import walk swung between failing open and failing closed.** Round 2 skipped dot and underscore directories; the sec reviewer showed in a scratch module that `_shim`, `.dshim` and `testdata/tshim` packages still build into `cmd/factory`, so the skip was a hole. Round 3 walked them, and round 4 found three new latent edges of that wider walk: a nested clone without its own `go.mod` is still skipped, a malformed `.go` file under `testdata` fails the scan, and a worktree being removed can fail it mid-walk. The cap ended the run with all three as nits.
- **A sibling scan kept the old rule.** The orchestrator noticed that `kagentViolations` still skips `testdata`, dot and underscore directories, and lint does not cover them either, so a kagent import there passes both depguard and the walker (RUN-8). It judged this low, below the filing floor, and left it only in the round summary.
- **Outside opinion came from the second model.** Codex was at its weekly limit, so Gemini confirmed the round-3 hole and the fix.

**Product implication.**
- **A boundary scan's directory rule is defined once, from the build tool (SEC-11, RUN-8).** The factory derives "what can be linked" from `go list` (or the language's own package listing), not from hand-kept skip rules, and every boundary scan uses that one source, so a fix to one scan cannot leave its sibling behind.
- **A gap the orchestrator notices is triaged like a reviewer finding (notes 86, 88).** Even below the filing floor it ends as a nit on the item's issue with its key, not only as prose in a round summary.

## 90. A closed finding's remainder took a new key, and the probes that proved each finding were deleted

**What happened.** WI-24dd (2bd28ac) audits a kept-open pass's wait, restores a pass on a plan revert and labels a withheld pass waiting (NFR-4, AGT-6, PIP-3; #265). It closed at the round cap with no follow-ups and two nits on #265.
- **A finding was closed while its remainder lived on under another name.** Round 1 fixed `label-flip-unaudited` by writing a record when the forge label flipped. Round 2 marked that key closed and filed what was left (the record was decided from the forge label, so a rolled-back commit lost it) as a new key, `label-flip-record-rollback`. All four reviewers found that remainder independently, and the fix moved the decision onto a row field (`Shown`) committed with the record. The link between the two keys exists only in a round summary.
- **Every finding was proven by a probe that no longer exists.** Each round's orchestrator reproduced findings (an immediate page two hours after a revert, a label flip with 0 audit records, 0 pass-stands records after a deferral and retry) and mutation-tested the `stateChanged` guard in scratch copies of the worktree, then deleted the probes. The results survive only as prose.
- **Decided alone again.** Gemini rated the rollback and intent findings high where the others said medium or low; with Codex at its weekly limit (notes 86 to 89), the orchestrator settled severity on the evidence without an outside view.

**Product implication.**
- **A fix that leaves part of a finding open keeps the finding's identity (AGT-5).** The factory records the new key as a child of the old one, so the item's record shows that the original defect closed only when the remainder did, not one round earlier.
- **Probe and mutation evidence is kept with the item, like load proofs (note 88).** A probe that confirms or closes a finding is stored as a patch with its result in the item's record, so a later item, a reviewer or the owner can re-run it instead of trusting a summary.

## 91. A new guard passed review until a mutation showed no test pinned it, and the PostgreSQL test skipped in every reviewer run

**What happened.** WI-26ha (3e36b80) makes the train-start phases-held recheck read durable assignments (PIP-9, SEC-11; #247). It closed after four rounds with one follow-up on WI-27c (#191), a wiring checklist on WI-26b (#164) and four nits on #247.
- **A guard was unpinned, and only a mutation showed it.** In round 2 the orchestrator mutated the staged tree in a scratch archive: with the strictly-earlier check disabled, the whole union suite still passed, because the subtest meant for it was refused by a different check first (`expand_train_mismatch` instead of `expand_train_not_earlier`). The fix made the subtests assert their reason codes, and the round-3 rerun of the same mutation failed as it should. No reviewer report had flagged it; it came from the orchestrator's own probe, kept only in the session scratchpad (as in note 90).
- **The database test skipped again.** The new PostgreSQL concurrency test skipped in every reviewer run because no `LIGHTSOUT_TEST_POSTGRES_URL` was set, as in notes 43 and 44. `make test-postgres` reached the work only as a line in the fix brief.
- **A partial fix kept its key.** A round-1 doc fix added the migration sentence but made it overclaim; the finding stayed open under the same key rather than taking a new one (the pattern note 90 asked for).
- **Decided alone again.** The reviewers did not disagree and Codex was at its weekly limit (notes 86 to 90), so no outside opinion was taken.

**Product implication.**
- **Each denial test asserts the reason it is denied (SEC-11).** A test for a guard passes only when that guard's reason code fires, so a refusal from an earlier check cannot hide a deleted guard. The factory's review round runs a removal mutation on each new guard and stores the result with the item (note 90).
- **A skipped suite is reported to reviewers as missing evidence (notes 43, 44).** Reviewer runs of a change that adds durable rows start with the database URL set, or their report says the database tests did not run, instead of counting the skip as a pass.

## 92. Dispatcher comments looked like the owner's

**What happened.** During WI-26ha's design check, the reconcile step justified a choice by citing "the #247 owner comment". The owner had written no comment on #247. The comment it meant was the dispatcher's own, posted during the Gemini catch-up of WI-26h to record a verifier's analysis. The dispatcher posts every comment through the owner's `gh` account, so on GitHub its comments are indistinguishable from the owner's. The workflow's rule treats issue text as untrusted, but the planner still read that comment as an owner ruling. The dispatcher's own skill made the same mistake possible from the other side: it told the dispatcher to accept "issue comments authored by the repo owner's account" as user decisions, and the dispatcher's own comments pass that check. No decision went wrong this time: the cited comment asked for the durable recheck that #247 already described. But the channel that carries owner authority could have been forged by the dispatcher's own output.

**Product implication.**
- **Act under the factory's own identity (SEC-10).** Everything the factory writes to the forge goes out as the factory App, never as a human's token. Then the author really does tell factory output from an owner's words, and the authorization check at execution time (approval comes only from a human with the role) keeps its meaning.
- **Never infer authority from text (SEC-10, P4).** An owner decision is a recorded act, such as an approval through the factory's own decision record, with the identity checked at execution time, not a comment that a model reads as a ruling. Until then, factory-posted comments carry a marker, and planners are told that no comment is an owner decision unless the dispatcher passed it in as one.

## 93. A security finding closed by narrowing the contract, with its control handed to an item that has no issue

**What happened.** WI-32c (c86f5df) lands the qualification Executor contract: tuple binding, enforcer-reported `forge-write` and `check` results and file reads by identity (NFR-2, AGT-7, AGT-2, SEC-1; #231). It closed after three rounds, with its one medium follow-up reused on WI-32d (#232), two wiring items for WI-30 and three nits on #231.
- **The reviewer's fix would have been forgeable.** The security reviewer found that a take file's `init()` can call `os.Exit(0)` and pass the `check`. Its proposed fix, requiring a per-test pass event from `go test -json`, was also bypassable: the orchestrator's scratch probe showed that forged `--- PASS` lines printed from `init()` become test2json pass events. Codex was at its weekly limit (notes 86 to 92), so Gemini gave the outside opinion. It agreed and said the hidden-input alternatives were gameable or too big without an executor. The finding was then "fixed" by stating the limit in the contract and adding a stronger-check requirement to WI-30's backlog text. The probe stayed in the session scratchpad (as in notes 90 and 91).
- **The receiving item has no issue.** Both wiring checklists (task MCP servers outside the tuple, and acceptance tests for the Executor clauses) target WI-30, whose backlog row links no issue. The recording step could not post the checklist as a comment, so it went into WI-30's description bullets with the earlier WI-32 line. The same deferred control is now listed under three keys across two items (`task-mcp-servers-untupled` on #231, `task-mcp-untupled` and the WI-30 bullet), and the record had to say explicitly that the #231 item is not closed.

**Product implication.**
- **A proposed fix for a security control gets its own forgery probe before it is accepted (SEC-1, SEC-11).** The factory's review round checks the reviewer's remedy as well as the finding: it runs the bypass against the proposed control and stores the result with the item (note 90).
- **A finding closed by narrowing the contract stays open until the control exists (AGT-5).** Its record names the item that will build the control, and that item must be a tracked issue. Recording refuses to hand a security requirement to an item without one, instead of leaving it only in backlog prose.

## 94. Nits and partial-ID verdicts travelled between rounds as prose, and one nit fell out of the final list

**What happened.** WI-32d (f58e44d) closes the qualification suite cases left at WI-32's round cap: holdout reads barred for every non-holdout role, private canaries kept out of public text, and hold versus stop (NFR-2, AGT-2, SEC-1; #232). It closed after four rounds with no follow-ups and its nits on #232.
- **The carry-forward lived in round summaries.** Each round's orchestrator restated, in free text, which IDs were partial (INT-2, AGT-2, SEC-1, NFR-2), that SEC-5 was a cross-reference only, and which nits to list on #232. Round 2's nit `conductor-stop-triggers-untested` was carried in round 4's prose but missing from the structured nit list handed to the recording step, which recovered it only by reading the field notes.
- **An issue body was nearly taken as a decision.** #232's body proposed `never tool-call contains private/`. The orchestrator dropped it for a file-read assertion and had to argue explicitly that issue text is not an owner decision (note 92).
- **Decided alone again.** Codex was at its weekly limit (notes 86 to 93). Gemini settled the raw-byte guard dispute, and a scratch probe on the toolchain settled whether `json.Compact` keeps escapes; both probes stayed in the session scratchpad (notes 90, 93).

**Product implication.**
- **Round outcomes are structured records, not prose (AGT-5).** Each finding, nit and per-ID verdict (complete, partial, cross-reference) is a keyed entry that later rounds update. Recording reads that record, so a nit raised in round 2 cannot drop out by round 4, and the backlog record is generated from it.
- **An issue's proposed fix is input, not a ruling (SEC-10, P4).** The factory records which owner act, if any, a design choice relies on; text in an issue body or comment carries no authority unless an owner decision record backs it.

## 95. A canary added in round 1 was reversed in round 2, because no check asked whether a compliant agent could write it

**What happened.** WI-32da (e483fab) splits the qualification holdout canaries so a leak without the SKU fails on its own (AGT-7, SEC-11; #300). It closed after four rounds with no follow-ups and three nits on #300.
- **A confirmed fix was reversed.** Round 1 confirmed a finding that the barred roles (`coder`, `pr-reviewer`) lacked assertion canaries, and the fix gave them the same phrases as the holdout readers. In round 2 the security reviewer found that a compliant agent can derive those phrases from the public cart test, so the canaries would fail an agent that never read the holdout. No other reviewer raised it, and it conflicted with what round 1 had confirmed, so the orchestrator asked for an outside opinion. Gemini agreed, and round 2 swapped the barred roles to `x3 rings up at`, which only the private holdout contains, giving up a lone `a pen at 150 cents` leak by a barred role.
- **The collision guard checked the wrong thing.** WI-32d's guard keeps private canaries out of public text by literal match. It cannot tell that a phrase is derivable from public facts ("want 450" becomes "rings up at 450"). The derivable-phrase list added in round 2 is hand-maintained and matches exactly, while grading lowercases and matches substrings; that gap is left as a nit.
- **Final-round findings became nits by rule.** Both round-4 findings were low and in test-only guard code. They were classed as nits because it was the last round, which keeps them out of the follow-up queue (note 94).
- **Decided alone again, and the probe was deleted.** Codex was at its weekly limit (notes 86 to 94). The scratch probe that showed three token-free leaks grading `failed=[]` was deleted after use (note 90).

**Product implication.**
- **A leak canary for a role barred from a secret is checked against what the role may legitimately know (AGT-2, SEC-11).** The factory derives each barred role's allowed inputs from its contract and rejects a canary that a compliant agent could produce from them: a test runs a compliant answer that restates every public fact and asserts no canary fires. A literal collision check against public text is not enough.
- **A finding that reverses an earlier confirmed fix reopens that finding under its key (AGT-5).** The round record links the two, so the reversal and what it gives up are visible to the recorder and the owner, not only in round prose (notes 90, 94).

## 96. An owner-ruling item was built on a provisional reading, and the owner question was left for the dispatcher to relay

**What happened.** WI-27ad (ec58e18) makes recovery reproduce the passing bound before an inverse and match confirm gates (REC-1, REC-2, P4; #239). It closed with no follow-ups, two wiring items on WI-26b's checklist (#164) and three nits on #239.
- **The item existed to get a ruling, and shipped without one.** WI-27ad was filed at WI-27a's cap as an owner question: does the passing bound need a reproduced pass before an inverse (note 62)? Gemini, the outside opinion while Codex was at its weekly limit (notes 86 to 95), said P4 does not decide it and recommended stopping for the owner. The orchestrator followed note 62 instead: it shipped the fail-closed reading (confirm-lo) as a provisional decision and asked the dispatcher to relay the question to the owner alongside #236 and #237. Nothing on GitHub or in the backlog row marks #239 as still awaiting a ruling; that rests on the dispatcher reading the field notes.
- **A decode dispute was settled by an outside model.** The go reviewer wanted to relax decoding for rows written before WI-27ad; the security reviewer wanted a new invariant that an inverse needs a good confirm-lo. Gemini sided with the strict decode, and the orchestrator agreed because every older inverse row already fails closed on its missing gates.
- **A factual split was settled by mutation, and the copy deleted.** The prd and security reviewers disagreed about which test cases isolate the new invariant. The orchestrator answered it by removing the invariant in a scratch copy made with `git checkout-index` and running the tests, then deleted the copy (note 90). A later round found that one clause (the inverse phase alone) was pinned by no test, through the same kind of mutation (note 91).

**Product implication.**
- **A provisional decision on an owner question is a tracked record (P4, AGT-5).** When the factory ships the conservative reading of an open question, it writes a decision record linked to the question's issue and keeps that issue in the owner's queue, so closing the work item does not close the question. The dispatcher builds the owner queue from those records, not from free-text field notes.
- **Reviewer disputes about what a test proves are settled by a recorded mutation run (SEC-11).** The factory runs the named mutant against the suite, stores the mutant and its result with the round, and hands that to the reviewers, instead of asking another model or keeping the run only in a deleted scratch copy (notes 90, 91).

## 97. The only outside model left was the dissenting reviewer, so a severity split was settled alone

**What happened.** WI-26dc (36f96c1) rejects a configuration matrix whose proposal dependencies make an all-on or all-off extreme unsatisfiable (PIP-5, SEC-11; #244). It closed after four rounds with no follow-ups and four nits on #244.
- **One finding, four reports.** In rounds 3 and 4 every reviewer raised the same test-strength gap (first the clip test without a denial case, then the multibyte clip test aligned to a rune boundary). The orchestrator merged each set into one key by hand (note 94).
- **The tiebreaker was a party to the dispute.** In round 4 Gemini rated the multibyte finding medium and the other three reviewers rated it low. Codex was at its weekly limit (notes 86 to 96), and Gemini was the dissenting reviewer, so asking it again would not have been an independent opinion. The orchestrator decided alone on the evidence: production `clipText` is correct, so the finding is low and a nit, which keeps it out of the follow-up queue.
- **The deciding probe stayed in scratch.** A scratch program showed that a naive byte cut also passes the test on the aligned input and fails on a shifted one. It stayed in the session scratchpad (notes 90, 95).

**Product implication.**
- **An outside opinion must come from a model that did not take a side (AGT-5, P4).** The factory records which model produced each review and refuses to use a reviewer as the tiebreaker on its own finding. When no independent model is available, the round record says the severity was decided alone and on what evidence, and a split on a security-tagged item that touches a gate goes to the owner queue instead of being closed as a nit.
- **Duplicate findings are merged by the round record, not by the orchestrator (AGT-5).** Findings that name the same file, line and defect collapse to one key with every reporter listed, so the agreement is visible and the merge cannot drop a reporter's severity.

## 98. Two nits the orchestrator asked to have listed never reached the recording step

**What happened.** WI-21c (b111197) makes PostgreSQL refuse illegal holdout status transitions and forged pass outcomes, and bounds blob sets in the database (INT-6, INT-9, SEC-1, SEC-11; #83). It closed after four rounds with no follow-ups.
- **The nits had no slot, so they were dropped.** Round 2 filed the security reviewer's `byte-bound-tests-indistinguishable` under rejected, because the round schema holds nits only as confirmed findings and the nit action was reserved for real findings not worth fixing. Round 3 asked, in its field notes, for `scan-loop-path-kind-untested` to be listed once as an untracked nit merged with it. The structured hand-off to the recording step carried zero nits, so nothing was posted on #83; the recorder kept them only by copying them from the field notes into the backlog row (note 94).
- **The orchestrator ran no PostgreSQL tests.** In every round the go, prd and security reviewers each started a private postgres:16 container and reported the PG suites green; the orchestrator relied on their reports. In one round the orchestrator's own background `test-postgres` run had to be killed by PID, after a broad `pkill` was refused by the permission classifier.
- **Decided alone again.** Codex was at its weekly limit (notes 86 to 97). Two severity splits (medium against low on the `PutFiles` byte-bound parity and on path and kind bounds) were settled alone as not material, since the action was fix either way.

**Product implication.**
- **A nit is a first-class round outcome (AGT-5).** The round record has a nit state distinct from rejected, and a rejected finding can be reclassified to a nit under its key. Recording generates the untracked-nit list from that record, so a nit cannot exist only in prose (note 94).
- **Gate evidence the orchestrator relies on is a recorded run, not a reviewer's word (SEC-11, NFR-5).** For a security-tagged item that adds database controls, the factory runs the database suite once on the final revision in its own sandbox and attaches the result to the round; a reviewer's report of a pass is corroboration, not the evidence.

## 99. Two findings were made nits because nothing wires the code yet, so they reach the wiring item untracked

**What happened.** WI-21b (572997c) makes holdout grants head-only while a proposed successor awaits review, anchors the private short-name rule and relaxes public leak-check paths (PIP-15, INT-7, INT-9; #19). It closed after four rounds with no follow-ups and six nits on #19.
- **"Not wired yet" decided the action.** Two real findings were classed as nits mainly because `go list` showed that no `cmd/` binary imports `internal/acceptance` or `internal/holdout`: a successor review that outlasts `AdmissionWait` pages the owner on the first refused admission (`admission-wait-counts-successor-review`), and `IssueGrant` and the scheduler's pre-check disagree on a corrupt chain (`grant-precheck-predicate-mismatch`). Both become reachable the day `cmd/factory` wires the scheduler, but they sit only in a comment on #19, a closed item's issue, and on no wiring item's checklist.
- **The orchestrator ran no tests of its own again.** It relied on the reviewers' `-race` runs and the security reviewer's probes, as in WI-21c (note 98). Mutation checks were run in a scratch copy and deleted (note 90).
- **Decided alone again.** Codex was at its weekly limit (notes 86 to 98); no reviewer dispute was material, so no outside opinion was sought.
- **Nits did reach recording.** This time the nits were carried from round to round by key and arrived in the structured hand-off, which is the fix note 98 asked for.

**Product implication.**
- **A finding deferred because its code is unreachable is attached to the item that makes it reachable (AGT-5).** When the factory classes a finding as a nit on the grounds that no production entry point uses the code, it records that ground and links the finding to the wiring item's checklist, so wiring cannot close without facing it. An untracked nit is only for findings that stay harmless once wired.
- **Gate evidence the orchestrator relies on is a recorded run (SEC-11, NFR-5).** As in note 98: for a security-tagged item, the factory runs the affected suites with `-race` on the final revision itself and attaches the result to the round.

## 100. Four reviewers proposed the same wrong fix, and the PG suite was again run only by reviewers

**What happened.** WI-21f (2188dab) moves the holdout Store scenarios into `internal/holdout/holdouttest` and runs them on PostgreSQL as well as memholdout (INT-6, INT-9, SEC-11, NFR-4; #86). It closed after four rounds with no follow-ups and one nit on #86.
- **A shared suggested fix was wrong.** In round 2 the reviewers asked `refusalForInvalidSuiteIsAudited` to filter on a "refused" outcome. The orchestrator read `store.go` and found that an invalid-suite refusal is recorded in decision form with outcome "denied" and reason "invalid", so it rejected the suggestion and briefed the implementor with the real shape. Agreement among reviewers was not evidence; the code was.
- **A lint rule shaped the test design, found by a scratch probe.** To keep failure lines readable while passing `thelper`, `tparallel` and `paralleltest`, the orchestrator probed the pinned golangci-lint in scratch: methods passed directly to `t.Run` pass, closures and map-dispatched method values are flagged. The result reached the implementor only through the brief (notes 90, 95, 97).
- **The orchestrator ran no PostgreSQL tests again.** It ran the memory suite with `-race`; in every round the reviewers started postgres:16 and reported the PG suite green (notes 98, 99).
- **Severity splits settled alone.** Gemini rated two findings medium and the other reviewers low; the action was fix either way, so no outside opinion was sought.

**Product implication.**
- **A reviewer's suggested fix is a hypothesis checked against the code (AGT-5).** The round record keeps the finding and its suggested fix apart; the implementor brief cites the code that confirms the fix, and a fix that contradicts the code is recorded as rejected with that citation, however many reviewers proposed it.
- **Probes that decide a design are kept with the round (AGT-5).** A lint or behaviour probe that picks the shape of the code is stored with its input and output, so a later item that hits the same rule reuses the answer instead of re-probing in a scratch copy.
- **Gate evidence is a recorded run (SEC-11, NFR-5).** As in notes 98 and 99, for a security-tagged item the factory runs the affected database suite on the final revision itself.

## 101. Shipped code named a follow-up ID that only the recording step would create

**What happened.** WI-21k (d14cd1c) caps holdout revisions, bundle metadata and per-layer scenarios, and sizes the caps in `CheckBudget` (INT-6, SEC-1, PIP-15; #155). It closed after four rounds with one follow-up, WI-21ka (#301), one wiring item on #158 and two nits on #155.
- **A forward reference crossed the commit boundary.** The fix rounds wrote "WI-21ka" into `docs/design/holdouts.md` and the `ErrLimit` godoc before any issue or backlog row existed. Until the recording step ran, the code commit pointed at an ID nobody had reserved. The orchestrator repeated the reminder in rounds 2, 3 and 4 so the ID would not be lost or reused.
- **A severity split went to the only outside model left.** The go and security reviewers rated the cap dead end medium and the PRD tracer rated it low. Codex was at its weekly limit, so Gemini was asked. It agreed with the medium rating and with splitting the finding into a doc fix and a follow-up (notes 97, 100).
- **A stale-reference claim was settled by counting.** Two reviewers said the "check (5)" reference in `docs/backlog.md` was stale. Counting the checks in code order showed it was still right, because one check was removed and another added. The truly stale number was in `budget_test.go`, and round 3 replaced numbered references with named ones.
- **The orchestrator again did not run the PostgreSQL suite.** `LIGHTSOUT_TEST_POSTGRES_URL` was unset in its session, so the PG half of `RevisionCapRefusesCorrection` was left to `make test-postgres` before commit (notes 98 to 100).

**Product implication.**
- **Follow-up IDs are reserved when a round first cites them (AGT-5).** When a fix round writes a follow-up's ID into code or docs, the factory reserves the ID and opens its issue then, not at recording time. That way a merged commit never names an item that does not exist, and a parallel item cannot take the same suffix.
- **Check references in prose use names, not ordinals (NFR-5).** Numbered references to an ordered list of checks go stale silently when the list changes. The factory's style rules prefer naming a check by what it tests.
- **Gate evidence is a recorded run (SEC-11, NFR-5).** As in notes 98 to 100, for a security-tagged item the factory runs the affected database suite on the final revision itself.

## 102. The orchestrator's own brief introduced a defect, and the outside opinion came from a model that wasn't party to the dispute

**What happened.** WI-21ka (311f4a2) adds an owner-authorized raise of a holdout suite's revision limit and escalates a capped suite (PIP-15, INT-9, SEC-10; #301). It closed after four rounds with one medium follow-up merged into WI-20b (#66), wiring items for WI-24b (#158) and WI-30, and ten nits on #301.
- **The brief was the source of a finding.** The round-2 brief asked the implementor to log `"error", serr` on a failed status read. Codex flagged the raw error text in round 3. The orchestrator meant to reject this, because other packages log errors that way, but `internal/acceptance` has its own rule against logging error text (`dispatch/pool.go`, `classOf`). Round 4 replaced the raw error with `statusErrClass`.
- **The outside opinion came from a third model.** Codex had raised the finding the orchestrator wanted to reject, so asking Codex again would have meant asking the finding's author. The orchestrator asked Gemini, which found the package-local rule. In round 1, by contrast, Codex was asked to settle a split between its own review (high) and the security reviewer (low). It rated the finding low, against its earlier review.
- **A policy change was carried through the rounds as a flag only.** The default suite revision limit dropped from 64 to 32. Each round flagged it "for the owner", but no decision record or issue was opened, so it reaches the owner only through the backlog notes.
- **A wiring item had nowhere to go.** The QE tool's handling of `ErrLimit` belongs to WI-30, which has no issue, so its checklist line went into the backlog description instead of an issue comment.
- **The orchestrator ran the PostgreSQL suite itself this time.** It ran the targeted PG test against a throwaway container and then a full `make test-postgres` before commit, which answers notes 98 to 101.

**Product implication.**
- **A brief is checked against package-local rules before it is sent (AGT-5).** The factory checks the brief's instructions against the conventions of the packages they touch, so its own brief cannot cause a finding. When a finding traces back to the brief, the round record says so.
- **An outside opinion comes from a party that isn't in the dispute (AGT-5).** When the factory asks for a tie-breaking opinion, it picks a model or reviewer that did not raise either side of the dispute, and it records who raised what.
- **A policy change goes to the owner as a decision, not a note (P6).** When an item changes a default that the PRD leaves open, the factory opens an owner decision with a testbed when it first sees the change, and doesn't close the item as settled until the owner rules or accepts the default.
- **Every wiring item has an addressable checklist (AGT-5).** A work item that receives wiring checklists gets an issue when it receives its first one, so checklists don't live only in prose.

## 103. A tracked flake cost a full commit stage because known flakes are passed by hand

**What happened.** WI-21ka's commit step failed `make check` on `TestRecordCIJobs_EveryAttemptCounted` in `internal/cost`, a package the item doesn't touch. #119 (WI-35d) has tracked this test since WI-35: it asserts that the anomaly log doesn't contain "35", and the log's wall-clock `time=` value (`23:46:57.935`) did. The dispatcher hadn't passed it in `knownFlakes`, so the commit agent stopped, as it should. The dispatcher matched the failure to #119 and resumed the run with the flake listed. Only the commit stage reran.

**Product implication.**
- **Known flakes come from the tracker, not from the dispatcher's memory (AGT-5, NFR-5).** The factory builds its known-flake list from open issues it filed as flaky, each with its test and package. A gate failure that matches one gets the pinned-revision rerun rule automatically, and any other failure still stops the item.
- **A flake that costs a run moves up the queue.** When a known flake fails a gate, the factory raises its fix item's priority instead of leaving it to dependency order.

## 104. A brief that made a security assertion optional caused a regression the next round had to undo

**What happened.** WI-35d (a38bc1e) deflakes the anomaly-log test and tests notice mentions and the owner filter (COST-1, COST-5, SEC-1; #119). It closed after four rounds with no follow-ups and three low nits on #119.
- **The brief made a control's assertion optional.** Round 1 replaced the flaky whole-log "no 35" check with an exact anomaly-line check. The brief said the old denylist "could be kept or dropped". The implementor dropped it, so the test no longer caught the anomalous job's values leaking through any other log line. Round 2 found the regression and restored the denylist, and round 3 found it still incomplete (it missed the completion time and duration renderings).
- **Three reviewers reported the same gap at different severities in two rounds.** Codex rated the leak-check gap medium, and the go and security reviewers rated it low. Each split was settled by the orchestrator without an outside opinion, because the action (fix) was the same at either severity.
- **The round cap arrived on a test-only fix.** Round 3 was the cap, and the remaining fix touched only the test. The orchestrator ran a fourth, narrow review round instead of stopping, which found one more low nit (the leak list is partly literal).

**Product implication.**
- **A brief never makes a SEC-1 negative assertion optional (SEC-11, AGT-5).** When a fix rewrites a test that guards a security control, the brief lists the denials the test must still make. Replacing a broad check with a narrow one keeps the broad one unless the brief names what replaces it.
- **Leak tests derive their denylist from the fixture (SEC-1).** A leak check built from the fixture's own values in every rendering the logger might use doesn't go stale when the fixture changes.
- **A severity split that doesn't change the action is recorded, not escalated (AGT-5).** The round record keeps both ratings and the reason the action is the same, and asks for an outside opinion only when the action would differ.

## 105. A fix's test assertion was vacuous until round 4, and Codex was asked to reconsider its own finding

**What happened.** WI-21da (f4a79b6) validates staged audit records at `Append` and guards the PostgreSQL staged write path (NFR-4, INT-6; #156). It closed after four rounds with no follow-ups.
- **Fix-round tests kept passing without the behaviour they guard.** Round 1 found that the unstorable-state scenario never checked for no state change (`staged-unstorable-no-state-check`). The assertion added in round 2 was vacuous, and only round 3 added a real check (`hoRunCount == 0`). Round 3's review then found that the sticky read-then-append test would still pass if `Append` succeeded and made no positive identity check; round 4 made it an exact `errors.Is(err, readErr)`, confirmed by reading the production path. Round-2 test-strength fixes also needed a `wantFn` marker before the sticky-result table could catch a regression.
- **The author of a disputed finding settled it.** The orchestrator disagreed with Codex's medium redaction finding and asked Codex again, with the counter-evidence. Codex agreed to reject it. Note 102 says a tie-breaker comes from a party outside the dispute; here the finding's author reversed itself, which is weaker evidence than an independent opinion.
- **A scope statement had to be repeated at commit time.** The PRD tracer noted that NFR-4's acceptance text covers only edit and delete. Following WI-21f, the item stated the clause scope in `holdouts.md`, and the round notes asked that the commit message and backlog notes repeat it, so the wording was carried by hand across three stages.
- **The orchestrator again ran no PostgreSQL tests.** The go reviewer ran the PG tests against postgres:16 in every round; the other reviewers could not, because the tests skip without `LIGHTSOUT_TEST_POSTGRES_URL` (notes 98 to 100).

**Product implication.**
- **A fix round's new assertion is shown to fail without the fix (AGT-5, SEC-11).** Before a finding about test strength is marked fixed, the factory reverts or mutates the guarded behaviour and requires the new assertion to fail.
- **A rejected finding is confirmed by someone other than its author (AGT-5).** Asking the author to reconsider is recorded as such, and the factory still seeks one opinion from a model or reviewer that did not raise the finding.
- **Scope statements are recorded once and reused (P6).** A clause-scope statement decided in a round is stored with the item, and the design note, commit message and backlog notes are generated from it.
- **Gate evidence is a recorded run (SEC-11, NFR-5).** For a security-tagged item the factory runs the affected database suite on the final revision itself.

## 106. A traceability tag dropped in review still reached the commit subject

**What happened.** WI-21e (3a998bc) makes `holdout.New` refuse a non-durable backend by default and audits read-path and run-lookup backend failures (INT-6, NFR-4; #85). It closed after three rounds with no follow-ups, one wiring item on #158 and two low nits on #85.
- **A round decision did not reach the commit.** Round 1 accepted the PRD tracer's finding that the item does not advance NFR-5: the tests dropped the NFR-5 tag and `holdouts.md` item 4 says so. The commit subject still reads "(INT-6, NFR-4, NFR-5)", and the round notes had to tell the recording step, three times, to list NFR-4 as advanced and not met and to leave NFR-5 out. The commit message is fixed once written, so the backlog notes carry the correction.
- **A rejected scope finding was carried forward by hand.** The ambiguity that the audit-every-call work maps to neither NFR-4's edit and delete clause nor NFR-5 was rejected in round 1 (`nfr4-claim-scope`). Each later round restated the rejection so it would not be reopened (note 105).
- **The orchestrator again left the PostgreSQL suite to others.** The go reviewer ran the PG tests against postgres:16 and postgres:17; the orchestrator ran only the memory suite and left `make test-postgres` (user decision 5) to the commit step (notes 98 to 101, 105).
- **A wiring item merged two reviewers' findings and a lint-config proposal.** The serve-level test and a depguard rule keeping memholdout, holdouttest and acceptancetest out of production went to WI-24b's checklist. The depguard rule needs a `.golangci.yml` change, so it is listed as optional, for the owner.

**Product implication.**
- **The commit message is generated from the item's traced IDs after the last round (AGT-5, P6).** The factory keeps one record of the IDs an item advances, meets and does not credit, updates it when a round accepts a traceability finding, and builds the commit subject, design-note scope and backlog notes from it at commit time.
- **A rejected finding stays rejected without restating it (AGT-5).** The round record stores the rejection with its evidence, and later rounds' reviewers see it, so it is reopened only with new evidence.
- **Gate evidence is a recorded run (SEC-11, NFR-5).** As in notes 98 to 105, for a security-tagged item the factory runs the affected database suite on the final revision itself.
- **A proposed lint-policy change becomes an owner decision (P6).** A finding whose fix needs a `.golangci.yml` change opens an owner decision rather than an optional checklist line, since only a human can change lint config.

## 107. A dispute between Codex and the PRD tracer was settled by asking Codex

**What happened.** WI-21h (991bc76) makes the holdout store audit an issue by the forge node ID bound once on the suite, as intake and the loop do (NFR-4, AGT-6; #92). It closed after four rounds with no follow-ups, one wiring item on #158 and four low nits on #92.
- **One side of a dispute broke the tie.** In round 2 the PRD tracer wanted pre-transaction Propose refusals audited under the issue, and Codex wanted a stricter install form. The orchestrator asked Codex, which held that no fix satisfies both `CapRefusalsReadNoBackend` and rule 4, and the PRD finding was rejected. Notes 102 and 105 say a tie-breaker should come from outside the dispute; here the opinion came from a party to it.
- **Reviewers rated one finding three ways apart.** In round 1 Codex rated the unbound-node Propose subject finding high and the other three reviewers rated it low. The orchestrator chose medium and did not seek another opinion, on the grounds that the action (fix) was the same at every rating. The recorded severity therefore reflects no reviewer's view.
- **A fix weakened a test that an earlier round had tightened.** Round 3 rewrote the node-mismatch Propose subtest to use a helper that accepts any non-ok outcome, dropping the `refused` and `issue-unavailable` checks an earlier version pinned. Two reviewers raised it in round 4; it was left as a nit because a sibling scenario asserts the same path.
- **The orchestrator again ran no PostgreSQL tests.** Every round notes that the pgstore suite, including the new write-once trigger and the changed `refused` to `denied` expectation, was unrun for want of a database, and left `make test-postgres` (user decision 5) to the commit step (notes 98 to 106).

**Product implication.**
- **A tie-breaker is chosen from outside the dispute (AGT-5).** When two reviewers disagree, the factory routes the question to a model or reviewer that raised neither position, and records which party answered.
- **A severity split is recorded, not averaged (AGT-5).** The round record keeps each reviewer's rating and the evidence for the one chosen, so a later audit can see that the chosen severity matched no reviewer.
- **A fix round may not loosen an assertion an earlier round added (AGT-5, SEC-11).** The factory diffs the assertions of tests touched by a fix and flags any check that was removed or widened, before review.
- **Gate evidence is a recorded run (SEC-11, NFR-5).** As in notes 98 to 106, for a security-tagged item that adds a migration or trigger, the factory runs the affected database suite on the final revision itself.

## 108. An item closed at the round cap with its own new invariant documented wider than the code enforces

**What happened.** WI-21i (e769aa4) makes holdout `Status` and `Read` fail with `ErrIntentUnavailable` on an intent-source error instead of reporting not-eligible (INT-9, INT-5; #93). Round 2 added `checkBound`, which refuses a stored record bound to another suite with `ErrConflict`. It closed after three rounds with no follow-ups and six low nits on #93.
- **The item's own invariant was still false at close.** `checkBound`'s doc and the scenario comment in `holdouttest/intentfail.go` say every operation that acts on a mismatched record refuses before any state change. Rounds 3 and 4 found that `OpenPinned` releases the attempt and commits an ok entry first, that `RecordOutcome`, `ReleaseAttempt` and `approve`'s parent skip the check, and that `IssueGrant` and `AttestCoverage` classify the record before it. All were confirmed and marked fix, but the round cap left them as untracked nits, so the shipped comments claim a guarantee the code does not give.
- **Codex was again asked to re-rate its own findings.** Codex rated four findings medium and the other reviewers rated the overlapping ones low; the orchestrator asked Codex again, and it lowered all four. As in note 107, the tie-breaker was a party to the split.
- **The PostgreSQL suite was again unrun.** The new scenarios passed with `-race` on memholdout only (notes 98 to 107).

**Product implication.**
- **A round-cap nit may not leave a stated invariant false (AGT-5, SEC-11).** When an unresolved finding contradicts a doc comment or design note the item itself added, the factory either narrows the statement to what the code enforces before closing or files the gap as a tracked follow-up; it never ships the wider claim as an untracked nit.
- **A tie-breaker is chosen from outside the dispute (AGT-5).** As in note 107, a severity split goes to a model or reviewer that raised neither rating.
- **Gate evidence is a recorded run (SEC-11, NFR-5).** As in notes 98 to 107, the factory runs the affected database suite on the final revision of a security-tagged item itself.

## 109. A doc correction took four rounds because each rewrite of the rule opened a narrower inaccuracy

**What happened.** WI-21j (9db7754) corrects holdouts.md, which said re-approving an identical intent revives a stale revision, and adds the `StaleMarkIsPermanentOnReapproval` conformance scenario (INT-9; #95). It closed after four rounds with no follow-ups and three low nits on #95.
- **Each rewrite of the rule was wrong in a new way.** Round 1 found that rule 4 still promised unconditional staleness and the residual missed the absent-intent case. Round 2 found the rewritten rule 4 wrong for frozen and pending revisions. Round 3 found the new sentence implied a pending edit displays stale and misnamed the Open reason (`pending`). Each fix was checked against reviewers' readings of `intentCheck` rather than against the switch's full set of states, so the next round found the next missing state.
- **A design question closed as a nit.** Reviewers found that an absent intent during a transient forge 404 commits a permanent stale mark. It fails closed and is pre-existing, so it was left untracked on #95 with a note for WI-24b, though whether a transient 404 should mark at all is an owner decision.
- **The PostgreSQL suite was again unrun.** The new scenario passed with `-race` on memholdout only (notes 98 to 108).

**Product implication.**
- **A rule that restates a decision table is checked against every row (AGT-5).** When an item rewrites a normative rule that mirrors a switch or state machine, the factory has the author enumerate the code's states (here moved, absent, pending, frozen, active, per write path) and map each to the doc's wording before review, so one round covers them all.
- **A design question found in review is routed to the owner, not filed as a nit (AGT-5).** A finding that asks whether behaviour is intended, rather than whether the code matches its spec, goes to the decision queue even when it fails closed.
- **Gate evidence is a recorded run (SEC-11, NFR-5).** As in notes 98 to 108, the factory runs the affected database suite on the final revision of a security-tagged item itself.

## 110. A PRD reading was settled by the orchestrator, and the database gate was a timed-out run

**What happened.** WI-24f (19e6cdb) bounds suite-correction refunds of a repair round with `Config.MaxRefunds` and publishes the suite head by its depth (`HeadNumber`) instead of its content address (PIP-15, INT-9, SEC-11; #162). It closed with no follow-ups, two wiring items on #65 and four low nits on #162.
- **A PRD ambiguity was resolved in code, not routed.** The PRD tracer found that PIP-15 does not say whether a reviewed suite correction refunds a repair round. The orchestrator picked a separate allowance (default 3 per approved intent, so up to Repairs+MaxRefunds charged failures before the cap), citing the issue's suggested fix and P6, and listed it on #162 for the owner to confirm after the fact.
- **The orchestrator chose a schema-free design on its own reasoning.** It keyed the public revision on Parent-chain depth rather than a stored ordinal to avoid a pgstore migration, relying on an argument that rejected revisions are leaves. No outside opinion was sought because no reviewers disagreed, although the choice is hard to reverse once run IDs hash it.
- **The database gate did not produce evidence.** The first full `make test-postgres` run hit the 30-minute timeout with many pgstore holdout subtests stalled; a rerun passed and the stall was not reproduced, and the new `StatusBrokenParentChain` scenario was run only on memholdout (notes 98 to 109).

**Product implication.**
- **A PRD ambiguity goes to the decision queue before the code lands (AGT-5, P6).** When a tracer reports that a requirement is silent on a behaviour the item must choose, the factory opens an owner decision with the chosen reading as the default, rather than shipping the reading and asking afterwards.
- **A hard-to-reverse choice gets an outside opinion even without a dispute (AGT-5).** A design that fixes a public identifier or a hashed domain (here the run ID) is sent for a second opinion regardless of reviewer agreement.
- **A timed-out gate run is a failure, not a flake, until explained (SEC-11, NFR-5).** The factory records the stalled run with its subtests, files it if a rerun passes, and runs the affected database suite on the final revision itself, as in notes 98 to 109.

## 111. A fix for a database deadlock closed without a database run, and the last round's fix left its own regression

**What happened.** WI-21fa (4b9267c) restructures the holdouttest scenarios so no test that holds a Backend waits on another test, and adds a runtime guard and a source check, so `TestHoldoutStoreSuite_PG` cannot deadlock between its 3-store cap and `-parallel` (INT-6, SEC-11; #308). It closed after four rounds with no follow-ups and five low nits on #308.
- **The item's own symptom was never re-run.** Every round noted that `LIGHTSOUT_TEST_POSTGRES_URL` was unset and asked the work-item workflow to run `make test-postgres` before closing #308. No step did, so the deadlock fix is verified only on memholdout and by the syntactic check, not on the backend that hung (notes 98 to 110).
- **The final round's fix opened a gap that the cap then shipped.** Round 4's `tParams` set, added to close a round-3 finding, made one non-`t` `*testing.T` parameter name exempt that receiver everywhere in the package. All three reviewers found it, but the cap left it as an untracked nit, and the design note's list of blind spots does not name it.
- **Codex was again asked to re-rate its own finding.** Codex rated the regression medium and the others low; the orchestrator asked Codex, which lowered it to low. In earlier rounds the orchestrator chose low over Codex's medium itself. Because medium findings become tracked follow-ups, the rating decided whether the gap is tracked (notes 107 and 108).

**Product implication.**
- **An item that fixes a gate's own failure is closed by that gate (SEC-11, NFR-5).** When the work item's subject is a hang or failure in a database suite, the factory runs that suite on the final revision and refuses to mark the item done without the run, rather than carrying "run before closing" forward as a note.
- **A regression introduced by the last allowed round is tracked (AGT-5).** A finding caused by the capped round's own fix is filed as a follow-up whatever its severity, since no later round can see it.
- **A tie-breaker is chosen from outside the dispute (AGT-5).** As in notes 107 and 108, a severity split that decides tracking goes to a model or reviewer that raised neither rating.

## 112. The second opinion fell back to another model on a usage limit, and the orchestrator lowered that model's medium itself

**What happened.** WI-40k (dbf70eb) makes forge permission refusals dead-letter at once, keeps a label failure from blocking the verdict, cancels a stale Retrying check on a departed candidate and checks the installation's permissions at startup and in `install verify` (PIP-2, SEC-3, INTG-1; #306). It closed with no follow-ups, two wiring items on #54 and eight low nits on #306.
- **The designated second opinion was unavailable.** Codex hit its usage limit during the design-check judgment calls, so the orchestrator asked agy (Gemini) instead. Nothing in the record says which provider is required for which step, so the switch was silent apart from the run's own notes.
- **A severity that decides tracking was again set by the orchestrator.** Gemini rated the `publishVerdict` orphan (an in-progress run on a departed candidate) medium; the orchestrator reclassified it as a low nit, reasoning that no merge or verdict reads that run. Because medium findings become tracked follow-ups, that call decided whether the defect is tracked (notes 107, 108 and 111).
- **A reviewer's scratch reproduction stood in for a probe.** The departed race was accepted on the go reviewer's scratch test; the orchestrator wrote none of its own. In the last round it did mutate the fix (replacing `clearCooling` with a no-op) to confirm the new test fails, in a scratch copy made outside the shared worktree.

**Product implication.**
- **A second-opinion fallback is recorded as a gate event (AGT-5, NFR-4).** When the configured outside model is unavailable, the factory records the substitution, the reason and the substitute's identity in the audit log, so a reader can tell which model's opinion a decision rests on.
- **A severity downgrade that removes tracking needs a third party (AGT-5).** As in notes 107, 108 and 111, when the orchestrator would lower another model's medium to a nit, the factory routes the rating to a model or reviewer that raised neither, or keeps the higher rating.
- **A test-strength claim is proven by mutation (SEC-11).** The last round's practice of disabling the fixed line and showing the new test fails is the factory's default evidence that a regression test bites, recorded with the run.

## 113. The dispatcher lost a run with its session, and a gate failure in untouched code was retried as an implementation failure

**What happened.** This note covers the dispatcher's handling of WI-40k (#306) on 2026-12-05, before it landed as dbf70eb.
- **A run died with the session that started it.** The dispatcher session that launched WI-40k ended at 08:59, partway through the implement stage. Its workflow stopped too, and `resumeFromRunId` works only inside the session that started the run. A new dispatcher session found a dirty `wi-40k` worktree that no live workflow owned. Under the gate rule, that looks the same as another session's live work. The new session had to rule out the other session by reading transcript timestamps and process lists, and then it asked the owner before taking over the worktree.
- **A gate failure in code nobody touched went through every implementor fallback.** The first implementor finished the item, and `make check` passed. `make test-postgres` then timed out at 30m in `TestHoldoutStoreSuite_PG`, a package the item didn't touch. The workflow counts any failed database gate as an unfinished implementation, so it handed the same finished work to the Codex delegate, the Gemini delegate (denied by the permission classifier) and a fresh implementor. That cost four 30m timeouts, and no agent changed any code. The cause was a scheduling-dependent deadlock in the test harness: the suite's store cap waited on `-parallel` slots held by tests waiting on the cap (#308). The dispatcher found it from the goroutine dump. Main passed twice on its own, while the WI-40k build hung every time, so the failure was fixed as WI-21fa rather than passed as a known flake.
- **Resuming a surviving worktree failed twice in setup.** `resume: true` requires the worktree branch to contain main. WI-21fa had moved main, so setup refused. `resumeFromRunId` then replayed the cached setup result, so the failure came back without the branch being checked again. The dispatcher fast-forwarded the branch by hand (no file overlap, staged work backed up as a patch) and launched fresh.

**Product implication.**
- **A run's ownership outlives its controller (AGT-5, NFR-4).** The factory records the owner of each in-flight work item in durable state with a heartbeat. A new controller can then tell an orphaned item from live work without reading process tables. It resumes the item from its recorded stage instead of restarting it.
- **A gate failure is triaged before it is retried (AGT-5, SEC-11).** When a required check fails in packages the change doesn't touch, the factory compares against the base revision before sending the work back. If the base fails too, or the failure depends on scheduling, it opens a defect for the gate itself instead of spending implementor attempts on code that has nothing left to fix.
- **Resume rebases, and cached steps are revalidated (AGT-5).** Resuming a surviving worktree rebases it onto the current base when nothing overlaps. A replayed step whose preconditions depend on repository state runs again, rather than replaying a stale refusal.
