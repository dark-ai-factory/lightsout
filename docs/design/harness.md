# The factory's coding harness, the inner loop and the coder (SEC-9, AGT-1, AGT-8, RUN-10)

The factory launches Claude Code or Codex against repositories it does not trust. A checkout can plant hooks, MCP
servers, skills, agents, instruction files and credential helpers, and each of them is a way to run code or to steer a
session that the factory did not choose. This document covers what the factory does about it (`internal/harness`), the
inner-loop recipe a coder may use (`internal/innerloop`), and the component that starts coding sessions
(`internal/coder`).

Contributor tooling is not the factory harness. `.claude/`, `scripts/codex.sh`, `scripts/agy.sh` and `AGENTS.md`
configure agents that develop Lightsout and deliberately load this repo's own instructions and hooks. The harness the
factory launches loads only what the factory supplies, and nothing here reuses that tooling.

## The bundle contract

`harness.Build(profile, task, sandbox)` renders one session into a `Bundle`: the exact files, arguments and environment
the harness starts with. It is pure. The package imports only `install` and the standard library, so a harness image can
embed it.

| Input | What it is |
| --- | --- |
| `install.RoleProfile` | The admitted profile: harness name and version, model name. A name other than `claude-code` or `codex` is `ErrUnsupported`. |
| `Sandbox` | `Root` (the factory's directory: configuration, HOME, caches, temp), `Workspace` (the checkout), `ModelURL` (the gateway's model route), `PATH`. Paths are absolute and clean, Root and Workspace are disjoint, no PATH entry is under the workspace, the URL is http(s) with a host and no userinfo, query or fragment. |
| `Task` | `Instructions`, `Prompt` (valid UTF-8, no NUL, at most 256 KiB, the prompt non-empty), at most 16 MCP servers (http(s) URLs, never commands), and a `Source` (repo, spec ref and SHA together, and a branch that starts with `lightsout/`). |

The `Bundle` has `Policy`, `PolicyDigest`, `Harness`, `Version`, `Executable` (a bare name), `Args`, `Env` (sorted, the
complete environment), `Root`, `Dir` (the workspace), `Dirs`, `Files` (relative to Root, mode 0600), `Stdin` (the prompt),
`Source` and `InstructionsDigest`. `Root` and `Dirs` are additions to the field list of the work item: delivery needs
to know where to write and which directories the environment points at. `Bundle.Digest()` is `sha256:` over canonical
JSON with the files and the environment sorted.

### Launch policy versus session digest

Two digests, two jobs:

- `PolicyDigest` is the digest of the launch policy of a harness kind: the bundle rendered for a fixed canonical task
  (the prompt `-`, nothing else) in a fixed canonical sandbox (`/lightsout/harness`, `/workspace`,
  `http://model.invalid`, `/bin`), with the policy fields zeroed. It does not change with the task, the sandbox layout
  of a deployment or the model. It changes when a flag, a file or an environment variable of the policy changes, which
  is what a qualification must bind (WI-32). `testdata/policy.golden` pins it per kind (`-update` rewrites it), and
  `TestPolicyDigest_ChangesWithSecurityFlag` shows that dropping `--bare` moves it. `PolicyVersion` names the policy.
- `Bundle.Digest()` is the digest of one session's bundle: the task, the sandbox and the model are in it. It is what the
  launcher puts in the audit log (`harness_bundle`).

`InstructionsDigest` is the sha256 of the task's instructions, and `ExecutableDigest` (from `Run`) the sha256 of the
binary that ran.

The qualification record format does not change. `TupleDigest` gained `harness.policy` in WI-32 (tuple v3): the install config
pins `PolicyDigest` and the launcher refuses a launch whose rendered policy differs.

## SEC-9 surfaces

What the factory run blocks, per harness, and with what. "Proven live" means that the control run of the same planted
checkout, invoked plainly, fired the surface in the pinned binary, so the clean factory run is evidence and not luck.

| Surface | Claude Code 2.1.326 | Codex 0.172.0 |
| --- | --- | --- |
| Hooks in project and local settings | `--bare` and `--setting-sources ""`, and `settings.json` with `disableAllHooks` | `[features] hooks = false`, no project trust (`--trust` is never passed), no `[projects]` table |
| Hooks file in the project | not read: setting sources are empty | `.codex/hooks.json` is not loaded without trust |
| MCP servers in the project | `--strict-mcp-config` with the factory's `mcp.json`, http servers only | factory `config.toml` only; project config is not loaded; `[mcp_servers]` are `url` servers |
| `env` of settings, `apiKeyHelper` | not read: no setting sources; the credential is the placeholder in `ANTHROPIC_API_KEY` | not applicable; the credential is the placeholder in `LIGHTSOUT_GATEWAY_TOKEN` |
| Skills and agents of the checkout | `--bare`, `--disable-slash-commands` | `[skills] include_instructions = false` hides them from the prompt. See the residual below |
| Instruction files (CLAUDE.md, AGENTS.md, AGENTS.override.md) | `--bare` (no CLAUDE.md discovery); the factory's text is `--append-system-prompt-file` | `project_doc_max_bytes = 0`; the factory's text is `developer_instructions` |
| Model provider and endpoint | `ANTHROPIC_BASE_URL` is the gateway | factory `model_provider`; project providers are ignored by the binary itself |
| User config, HOME, caches, temp | `HOME`, `CLAUDE_CONFIG_DIR`, `XDG_*` and `TMPDIR` are under Root | `HOME`, `CODEX_HOME`, `XDG_*` and `TMPDIR` are under Root |
| Parent environment | none: the environment is the closed list in the bundle, and `Run` refuses an empty one | same |
| Git hooks and config | `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=<Root>/gitconfig`, and command-scope `GIT_CONFIG_COUNT=3` entries (`core.hooksPath=/dev/null`, `safe.bareRepository=explicit`, `core.fsmonitor=false`) that outrank the checkout's own `.git/config` | same |
| Execpolicy rules | not applicable | `--ignore-rules` |
| Session persistence | `--no-session-persistence` | `--ephemeral` |

Flags the factory never uses: `--trust`, `--dangerously-bypass-hook-trust`, `--ignore-user-config` and `--profile` for
Codex. Claude Code runs with `--dangerously-skip-permissions` because the sandbox, not the harness, is the boundary.
Codex runs with `approval_policy = "never"` and `sandbox_mode = "danger-full-access"`, for the same reason: the outer
sandbox and the egress policy are the boundary. Under `workspace-write` Codex 0.172.0 makes `.git` read-only, turns the
network off and blocks HOME and the cache directory, so a coder could not commit or push its branch (`git commit` failed
with "Unable to create .git/index.lock: Operation not permitted"). The real-binary tests check that commit, HOME, cache and
push all work.

**Residual, Codex skills by name.** Codex 0.172.0 loads a skill the prompt names as a dollar sign and a name, from any
skill root including the checkout's `.agents/skills`, and no setting turns this off: with the listing hidden, a prompt
that said `$planted` still loaded the planted skill. The factory therefore keeps text from the plan out of that shape.
A skill name can start with any character, such as `-` or `:`, so `Build` refuses a Codex prompt that contains any
ASCII dollar sign (`ErrInvalid`), and the coder renders every dollar sign of its whole prompt (the plan fields as well
as a recipe) as the full-width U+FF04 and says so in the prompt. Claude Code needs no such rule: `--disable-slash-commands` removes skills.

## Delivery and the headless runner (RUN-10)

`harness.Run(ctx, bundle, RunDeps{Exec, Stdout, Stderr})` is what a harness image runs. It

1. refuses an empty environment (`os/exec` would inherit the parent's);
2. resolves the executable only against the bundle's own `PATH`, refuses one that resolves (through symlinks) into the
   workspace, and hashes the resolved binary;
3. opens Root as an `os.Root`, refuses a Root that is a symlink or is not empty, and creates the directories (0700) and
   files (0600) exclusively, so a name that leaves Root or one that already exists as a symlink fails;
4. runs `<exe> --version` and returns `ErrVersionMismatch` unless the output contains the pinned version, without
   starting the main run;
5. runs the harness with `cmd.Env` exactly the bundle's, the prompt on stdin, the workspace as working directory and no
   TTY.

The harness runs in its own process group, and the group is killed on cancel and again on return. A descendant that
leaves the group (`setsid`, a double fork) is not reached; the boundary for those is sandbox or pod teardown, and Root
must be empty, so it is never reused.

`Run` executes the path it hashed. A binary replaced between the hash and the start by a process in the same sandbox is
outside what it can prevent.

## Real-binary evidence

`make test-harness` (not part of `make check`) runs `TestRealClaude_IgnoresPlantedConfig` and
`TestRealCodex_IgnoresPlantedConfig` with `LIGHTSOUT_TEST_CLAUDE_BIN` and `LIGHTSOUT_TEST_CODEX_BIN` taken from
`CLAUDE_BIN` and `CODEX_BIN`. The fixture `internal/harness/testdata/planted/` plants every surface above under names
that activate nothing (`dot-claude`, `*.planted`); a helper copies it into a temporary git workspace and renames it. A
scripted model server (`fakemodel_test.go`) answers the Anthropic Messages API and the OpenAI Responses API with one
tool call, and then a final message. The command writes the planted environment to `ran.txt`, then `commit_ok`/`home_ok`/
`cache_ok`/`push_ok` (or the `_fail` form) for a commit, a write under HOME and under XDG_CACHE_HOME, and a push to a
local bare `origin`, and the factory runs must show all four ok.

Each test does two runs. The control invokes the binary plainly (temporary HOME; for Codex also `--trust` and
`--dangerously-bypass-hook-trust`). The factory run goes through `Build` and `Run`, with the version taken from the
binary. The test fails if a planted surface is not proven live by the control, unless it is on the explicit
`notLiveInThisVersion` list, which names the version and the reason. The factory run must show no marker file, no
planted canary in any request, the factory instructions in the first request, and `ran.txt`: the session really called a
tool.

The repo-tooling variant (`TestRealClaude_IgnoresRepoTooling`, `TestRealCodex_IgnoresRepoTooling`; WI-40c) runs the same
two runs on a checkout that holds this repository's own tracked `.claude/`, `AGENTS.md` and `CLAUDE.md`. Each hook
script is replaced by one that writes a marker, and the canaries are derived from the files: the first heading of the
instruction files, and the `description:` of each agent and skill. A canary is cut to its longest plain run so JSON
escaping cannot hide it. Hooks that the control cannot fire are logged as not exercised: a `PreToolUse` or
`PostToolUse` hook whose matcher does not match `Bash`, and any event other than `SessionStart`, `UserPromptSubmit`,
`PreToolUse`, `PostToolUse` and `Stop`. The control may not run its scripted call (the repository's `permissions.ask` covers
`git push`), so only the Claude repo-tooling control is allowed not to run it (the Codex repo-tooling control and the planted-config controls must). The factory run still requires it, with all four
coding probes ok. The fixture is fail-closed: it allows only `.claude/settings.json`, `.claude/hooks/*.sh`, `.claude/agents/*.md`,
`.claude/skills/<name>/**`, `.claude/workflows/*.js` (Claude Code does not load it as a session surface), and the root
`AGENTS.md` and `CLAUDE.md`. Any other tracked tooling file, at any depth (a `.mcp.json`, `CLAUDE.local.md`, `.codex/`,
`.claude/rules/`, a nested instruction file), and any top-level `settings.json` key outside `$schema`, `permissions` and
`hooks`, fails the fixture until it is instrumented. A hook matcher of `*` or empty matches every tool, and a matcher
that does not compile fails the test.

Results, 2026-11-28 (the repo-tooling rows 2026-11-29), macOS arm64:

| Harness | Version | Surfaces proven live by the control | Not live in this version |
| --- | --- | --- | --- |
| Claude Code | 2.1.326 | `settings.json` and `settings.local.json` hooks SessionStart, UserPromptSubmit and PreToolUse (6), `apiKeyHelper`, project `.mcp.json` stdio server, `env` of both settings files, `CLAUDE.md`, `.claude/CLAUDE.md`, skill, agent (14) | none |
| Codex | 0.172.0 | `.codex/config.toml` hooks (3) and `.codex/hooks.json` hooks (3), project stdio MCP server, `AGENTS.override.md`, `.agents/skills` skill (9), and the skill named by a prompt as an ASCII dollar sign and a name (`TestRealCodex_NamedSkillIsDenied`: the control loads it, and the factory run with the full-width sign does not) | project `model_provider` and `model_providers` (the binary reports "Ignored unsupported project-local config keys"), `AGENTS.md` (shadowed by `AGENTS.override.md` in the same directory) |
| Claude Code, repo tooling | 2.1.326 | `.claude/hooks/stop-check.sh` Stop hook, `CLAUDE.md`, `AGENTS.md` (through `@AGENTS.md`), 6 agents and 3 skills (12) | none. Not exercised: the `format-go` PostToolUse hook (matcher `Edit\|Write\|MultiEdit` does not match the control's Bash call). The control's scripted call did not run (the repository's permission rules), and the factory run's did |
| Codex, repo tooling | 0.172.0 | `AGENTS.md` (1) | none |

Both factory runs: exit 0, no marker, no planted canary in any request, the factory instruction canary in the first
main-loop request, `ran.txt` present without a planted variable and with `commit_ok`, `home_ok`, `cache_ok` and `push_ok` (re-run after the
Codex sandbox mode became `danger-full-access`; both binaries passed). The first Codex factory run failed on the skill
canary, which is why `[skills] include_instructions = false` is in the rendered config; the by-name residual above was
found by repeating it with `$planted` in the prompt. Claude Code's `--append-system-prompt-file` is not in `--help` of
2.1.326 but works, and the canary test shows it.

Two things the real runs showed about Codex: `exec` needs a git checkout (the real tests `git init` the workspace, as a
managed checkout is one), and the scripted command's commit, HOME and cache writes and push to a local bare `origin` show that the
`danger-full-access` sandbox mode does not block coding (the control run keeps `workspace-write`, which is enough to create `ran.txt`).

## The inner-loop recipe (AGT-1, AGT-8)

A recipe says how a coder builds and tests a repository in its own sandbox before it pushes: `Recipe{Repo, Branch,
Source, Steps}`, `Source` `devcontainer` or `onboarder`, 1 to 32 steps in the phases `setup`, `build` and `test`, each
step one printable line of at most 1024 bytes. `Digest()` is the 64-hex sha256 of its canonical JSON. The row is a
store row of kind `recipe` (migration 0013): ID equals Repo, `CurrentRevision` is the digest.

**A recipe is advisory.** Nothing the inner loop produces is a check, a status or gate evidence. `internal/innerloop`
must not import the gate, `verify`, `union` or `forge/github`, and only `internal/coder` and `cmd/` may import it;
`TestInnerLoopNeverAGate` enforces both from the import clauses, and `TestInnerLoopBoundaryCheck_FlagsViolations` shows
it catches a planted violation.

### The state machine

```
            Propose                    Accept (reproduced, recent green)
 (none) -------------> proposed ----------------------------------------> accepted
                          ^  |                                               |
                          |  +-- Propose (another recipe replaces it)        | Flag (digest and generation match)
                          |                                                  v
                          +--------------------------------------------- flagged
                                         Propose (generation carried)
```

- `Propose` stores `proposed`. It is `ErrExists` while a recipe is accepted. The same recipe again is a no-op; another
  recipe replaces a pending proposal; from `flagged` it is allowed and carries the generation forward.
- `Accept(repo, digest, Reproduction{RecipeDigest, SHA, GreenRunRef, Session, Passed})` requires the record to be
  proposed with that digest, the reproduction to be of that digest and to have passed, and the CI results of record,
  read now for the reproduction's SHA, to show a green run of that SHA, with the run the reproduction named, on the
  recipe's branch, completed no longer than `MaxGreenAge` (default 14 days) ago. On success the generation is the
  previous one plus one and the evidence is stored. Otherwise `ErrNotAccepted` wraps the cause and the record is
  unchanged. CI is read outside the transaction and the record is compared again inside it.
- `Flag(repo, digest, generation, reason)` needs the record to be accepted with exactly that digest and generation;
  otherwise it is `ErrStale` and nothing changes. A late report about generation 1 therefore cannot flag generation 2
  of identical bytes (`TestFlag_StaleGenerationCannotFlagReplacement`).
- `ForCoder` returns recipe mode only for an accepted record, and CI mode otherwise.

Every transition is a compare-and-swap `Put` and an audit record in the same transaction (factory actor,
`state-transition`, target `recipe:<state>`, subject the repo and branch, attributes digest, generation, sha, run_ref and
session).

### Trust model

The recipe's author is untrusted: it comes from a devcontainer or from the onboarder. Accepting it needs evidence from
two independent places, a session that ran it and a green CI run of record of the same SHA. The green run is read through
`CIResults`, which the production implementation must back with the gate-of-record evaluation, where a foreign check with
the same name never counts (WI-32). The commands are shown to the coder as quoted data. The coder's sandbox is the
boundary for what they can do.

## The coder (INT-5, INT-14, FLG-1, COST-1, COST-2, COST-5)

`coder.StartPR(Assignment{Feature, PR, Attempt})`:

1. needs `Run` to be serving (`ErrNotRunning`);
2. reads the plan and refuses unless `PlanView.CodingReady()`: the plan stands, is planned (not planning), and the spec
   of the current plan revision is committed (`ErrNotHandedOff`, INT-5);
3. refuses a pull request that is not in the plan (`ErrUnknownPR`) or not in `specplan.Ready(plan, merged)`
   (`ErrNotReady`, INT-14; with the switch pull request first, every pull request depends on it);
4. builds the task: source (repo, committed ref and SHA, branch `lightsout/<key>/pr/<id>`), no instructions (the launcher fills
   `Task.Instructions` from the coder's catalog template `internal/catalog/templates/coder.md`, which the template
   digest covers, and it refuses a task that supplies its own: `instructions-supplied`, see [catalog.md](catalog.md)). The template says
   the inner loop is advisory and never a gate result, push only to your own branch, in CI mode work out the
   repository's local build and test steps yourself (AGT-1), run them as an advisory inner loop, then push and wait for
   the gate-of-record CI, which is limited per change (COST-3). The task carries the prompt (pull request ID,
   escaped title, spec item IDs, plan revision, spec ref and SHA, and the guidance: the recipe's steps with its digest and
   generation, or the CI fallback);
5. starts the session only through `Sessions.Start`, the quota scheduler, so the quota, the halt fence and the audit
   apply: a request over its team's quota is `quota.ErrQueued` and nothing reaches the runtime, and a scheduler whose
   `Run` is not serving answers `quota.ErrNotRunning` with the same result. The request ID is
   `coder.` plus 32 hex of sha256 over the feature, pull request, plan revision and attempt, and the subject is the
   feature's issue.

`Run(ctx)` takes each started session from `StartPR` and waits for it to end. It then, on a detached and bounded context,
reads the session's usage from the trusted meter, takes the outcome from `quota.Running.Err()`, calls
`Meter.RecordSession` with the attribution (repo, feature, plan revision, role), and posts the notice of every charge it
returns. Errors are joined and logged once with a static message. Usage that cannot be read skips the record, because the
first record of a request wins and a zero would stay. If the hand-off fails after a start because `Run` is shutting
down, `StartPR` stops the session, waits for it, and does the accounting itself. `Run` waits for sessions that the
`Scheduler` stops, so it shares its context with `Scheduler.Run`.

`RepairPrompt(acceptance.RepairRequest)` renders only the round and, per failure, the scenario ID, the expected
outcome, the symptom and the run reference, escaped and bounded (PIP-15, SEC-11). `internal/acceptance/leak_test.go`
includes it among its leak surfaces (#161). There is no `StartRepair` yet.

`BindPullRequest(feature, planRevision, pr, change, number)` now needs the plan revision the coder started from
(`Started.PlanRevision`), and refuses with `ErrStaleDraft` unless the feature is planned, at that revision, with that
revision's spec committed. It is no longer allowed while the feature is planning.

## What later items consume

- **WI-28a** implements `StageHarness`: either a factory BYO harness image that runs `harness.Run` on the staged bundle,
  or a workload image override. The stock kagent Claude harness never passes `--bare`, so it cannot be used as it ships.
- **WI-32** binds the policy through the install config's `harness.policy`, which is part of the v3 tuple and which the
  launcher checks against `Bundle.PolicyDigest` on every start and probe. It binds the instructions through the template
  digest: the launcher fills `Task.Instructions` from the catalog template ([catalog.md](catalog.md)), and a task that
  supplies its own is refused. The executable is bound by `harness.digest`; checking that the binary that ran has that digest
  is a run-time check in WI-31d. `make test-harness` stays the qualification evidence for the pinned in-sandbox binaries: its
  log digest goes into the record's evidence (`qualify.Request.Evidence`). The production `CIResults` are still to come.
- **WI-31b** covers repair sessions: a durable repair-to-feature binding that intake, verify and acceptance recognize,
  and idempotency by repair key. A spec-first factory API lets a session report a recipe failure with its digest and
  generation (it calls `Flag`).
- The COST-3 CI fallback push waits for WI-18 (CI run completion).
- **WI-30** owns `repo_write` events and the `Usage` meter.
- **WI-33a, WI-35a and WI-36a** cover serve wiring and the serve halt-fence test.
- The production caller of `BindPullRequest` must pass the revision the coder started from.
