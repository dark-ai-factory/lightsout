# Decision testbed: switch detection on Kubernetes manifests (WI-23b, issue #8)

This is **not product code**. It is a separate Go module (`github.com/elliott-davis/lightsout/testbeds`) so that its
heavy dependencies (kubectl's decoder, kyaml, kustomize) never enter the product module or its offline bill of
materials (NFR-8). It imports the product's `internal/switches` through a `replace` that lives only in
`testbeds/go.mod`; the product's `go.mod` stays replace-free, and the root `./...` does not include this module
(nested modules are excluded), so `make check` neither builds nor lints it.

The question it exists to answer: FLG-2 (P2) says every new switch must default to off. The factory has to read flag
configuration that reaches the cluster as flagd JSON in a ConfigMap, or as an OpenFeature `FeatureFlag` custom
resource, in plain YAML, multi-document files, `kind: List` and kustomize output. After five review rounds, each port
of a delivery tool's YAML handling leaked a new way (a switch that is ON passes as absent). Two ways forward:

- **(a) Run the real tools** (`sigs.k8s.io/yaml` as kubectl uses it, kio, krusty), pinned, in a separate helper
  process with memory, CPU, time and output caps. The factory reads the objects the tools actually produce.
- **(b) A strict fail-closed rule.** A YAML file on a Kubernetes delivery path is a problem unless it stays inside a
  conservative YAML subset, and every modelled reader agrees on its objects.

## Run it

```sh
cd testbeds
go run ./cmd/switches-k8s                  # the built-in sample set (about 25 s)
go run ./cmd/switches-k8s -v               # the detailed reason for every file and option
go run ./cmd/switches-k8s -only mergeinject -v
go run ./cmd/switches-k8s -dir ~/my-manifests   # your own files; subdirectories realistic/, known-bypass/, dos/ give the category
go test ./... && go vet ./...              # about 30 s
```

Flags: `-dir DIR`, `-only NAME` (substring), `-v`, `-helper PATH` (default: build `bin/switches-k8s-helper`),
`-wall DURATION` (default 10s, also the CPU limit) and `-rss-mib N` (default 512).

It must run from the `testbeds` directory unless you pass `-helper`.

### What each row shows

One row per file: its name, then three verdicts.

| Column | What it is |
| --- | --- |
| MAIN TODAY | The product's current `internal/switches` `Detect` on the file, then `Compare` against an empty base: what the factory does today. |
| (a) REAL TOOLS | The helper decodes the file with the real kubectl decoder, with kio, and with krusty (three runs, one per reader), extracts the flagd flags from the objects they produce, and the three views are merged. |
| (b) STRICT SUBSET | The subset check (rules below), then two modelled readers (yaml.v3 nodes and yaml.v2, which is YAML 1.1 as kubectl delivers it) must agree, then the product's `Detect` must see the same switches. Any failure is a refusal that names the rule. |

Verdicts are `PASS` (no switch that is not default-off), `BLOCKED` (a switch is on, or off cannot be shown: targeting,
disabled, no default, not boolean), `REFUSED` (the option declines: a problem, a decode error, a rule) and `LIMIT` (a
resource cap stopped it). Flags show as `name=ON`, `name=off` or `name=?reason`. Notes in brackets on (a) say
`[readers disagree]` (two readers that decoded the file deliver different flags) or `[kubectl refuse]` (that tool
refuses the file). All text that comes from a file is escaped to ASCII.

### How the summary scores

- **Friction**: realistic files an option refused or stopped. Those are false positives: the owner's repos would see
  them as `error`.
- **Bypasses**: of the known-bypass files, those where a real tool delivers a switch ON. An option **catches** the
  file if it blocks or refuses it, and **misses** it if it passes it. The real tools define the truth, so (a) is its
  own oracle and cannot be scored against itself: the table tests `main` and (b) against it. (a)'s own risk is whether
  the helper models every delivery path (below).
- **DoS**: time and peak RSS (from the kernel's rusage, not the watchdog's last sample), and cap hits. The `main` and
  (b) columns run in a capped child copy of the CLI, so the testbed itself is safe.

## Layout

| Path | What |
| --- | --- |
| `switchesk8s/` | The comparison engine: samples, capped runner, the three views, scoring and printing. |
| `switchesk8s/strict.go` | Option (b): the rule table `Rules`, one function per kind of rule, then extraction. |
| `cmd/switches-k8s/` | The CLI. It also runs itself with the hidden `-child` flag to run `main` and (b) under caps. |
| `cmd/switches-k8s-helper/` | The option (a) helper: reads one file on stdin and writes one JSON result. |
| `switchesk8s/testdata/realistic/` | 17 files of the kind real repos contain (INDEX.md). |
| `switchesk8s/testdata/known-bypass/` | The round-5 security repros, the four findings of issue #8, and the flag-bearing inputs of the WI-23b differential corpus (INDEX.md). Copied byte for byte. |
| `switchesk8s/testdata/dos/` | The bombs (INDEX.md). |

## Option (a): what the helper does and what it pins

`switches-k8s-helper -reader kubectl|kio|kustomize` reads one file from stdin and decodes it as each delivery path would:

| Reader | Real code path |
| --- | --- |
| `kubectl` | `kubectl apply -f`: `k8s.io/apimachinery` `NewYAMLOrJSONDecoder` (4096-byte look-ahead as `StreamVisitor`), which converts each document with `sigs.k8s.io/yaml` over `go.yaml.in/yaml/v2`. Objects before a failing document are kept, as kubectl applies them. |
| `kio` | `sigs.k8s.io/kustomize/kyaml/kio` `FromBytes` then `StringAll`, decoded as kubectl does. |
| `kustomize` | `krusty` `Run` on an in-memory kustomization that lists the file as a resource, then `ResMap.AsYaml`, decoded as kubectl does (`kubectl apply -k`, Flux, Argo CD). |

It then walks the objects it got (and the `items` of any list, which kubectl flattens) for ConfigMap data values that
hold flagd JSON (or YAML, for `.yaml`/`.yml` keys) and for `FeatureFlag` `spec.flagSpec.flags`, and prints for each
flag its state, default variant, the default variant's value and whether it has targeting. The CLI merges the three
readers: a file is blocked if any one reader delivers a switch that is not default-off, and a disagreement between
readers that decoded the file is shown, because that is itself information (the cluster serves one of them).
One invocation runs one reader, so a reader that dies (kyaml recurses without end on an alias cycle) takes nothing else down.

**Pinned versions**, taken from the `wi-23b` worktree's analysis (`tools/kdump/go.mod`, `internal/switches/testdata/kubectl-differential/README.md`):

| Module | Version |
| --- | --- |
| `k8s.io/apimachinery` | v0.37.1 |
| `sigs.k8s.io/kustomize/api` | v0.21.1 |
| `sigs.k8s.io/kustomize/kyaml` | v0.21.1 |
| `sigs.k8s.io/yaml` | v1.6.0 |
| `go.yaml.in/yaml/v2` | v2.4.4 |
| `go.yaml.in/yaml/v3` | v3.0.6 (the issue notes kyaml v0.21.1 itself resolves v3.0.3 or v3.0.4 in a wider build; here the module graph picks the version in `go.mod`) |

Helm's manifest split (v3.18.5, a regexp the wi-23b tools reimplement) is **not** modelled here, and neither are Flux's
or Argo CD's own pipelines (they use krusty, so the `kustomize` reader stands in for them).

### The caps, and what a production sandbox would add

Per child process the testbed sets: a wall-clock timeout, an output byte cap (stdout read through a limited writer; the
child is killed past it), `GOMEMLIMIT` (soft: it makes the GC work harder, it does not stop an allocation),
`GOMAXPROCS=1`, `ulimit -t` (RLIMIT_CPU, which works on macOS and Linux), an empty environment, and a **hard RSS
watchdog**: a goroutine polls the child's resident set every 15 ms (`/proc/PID/statm` on Linux, `ps` on macOS) and kills
it past the limit.

Be honest about the gaps:

- The watchdog polls, so a fast allocator overshoots before the kill: the DoS rows show peaks of 540 to 580 MiB against
  a 512 MiB limit. A real limit is a kernel one: a cgroup memory limit on Linux, or RLIMIT_AS.
- **macOS cannot enforce RLIMIT_AS** (`ulimit -v` is accepted and ignored), and on Linux RLIMIT_AS fits Go badly (the
  runtime reserves a large virtual range). So memory is bounded here by the watchdog and GOMEMLIMIT only.
- There is no isolation of the filesystem or the network. A production helper would add, in this order of value: a
  container or a cgroup with a memory limit and a pids limit; **no network namespace**; seccomp (Linux) or landlock to
  deny everything but read on stdin, write on stdout and memory management; dropping privileges; and a read-only root.
  The helper itself reads one file and opens nothing else, so a tight seccomp profile is feasible.
- The helper is a 23 MiB binary with about 30 modules in `go version -m`, and it joins the bill of materials (NFR-8).
  The kubectl, kustomize and kyaml trees move on their own schedule, so upgrading them is a recurring job that needs a
  re-run of the differential corpus.

## Option (b): the rules

`Rules` in `switchesk8s/strict.go` is the table; `-v` prints every rule that fired with its line. The subset:

| Rule | Refuses |
| --- | --- |
| `encoding` | invalid UTF-8, NUL, a byte-order mark |
| `control-char` | control characters except tab and newline (CRLF is allowed): C0, DEL, C1 including NEL U+0085, U+2028, U+2029. Checked in the raw bytes, in every decoded scalar (so `"\N"` is caught) and in embedded JSON strings |
| `directive` | `%YAML`, `%TAG` |
| `yaml-syntax`, `too-large`, `too-deep` | not parseable by yaml.v3; more than 200000 nodes or 1000 documents; nesting beyond 32 (the work budget) |
| `root-not-mapping` | a document that is not a mapping |
| `anchor-alias` | any anchor or alias |
| `merge-key` | `<<`, quoted or not |
| `explicit-tag` | any explicit tag |
| `complex-key` | a key that is not a scalar, or is a block scalar |
| `key-not-string` | a plain key that is not a string (`true`, `null`, `1`, empty) |
| `duplicate-key` | two equal keys in one mapping |
| `yaml11-word` | plain `y yes n no on off`, or a case variant of `true false null` |
| `number-form` | plain octal, hex, binary, sexagesimal, underscores, signs, exponents, `.inf`, `.nan`, dates; anything yaml.v2 and yaml.v3 type differently |
| `folded-scalar` | a plain or quoted scalar that spans lines |
| `flags-shape` | embedded flagd config whose `flags` is not an object, or embedded JSON with duplicate keys (compared case-insensitively), bad strings or trailing data |
| `readers-disagree` | yaml.v3 and yaml.v2 deliver different flags |
| `product-problem`, `product-disagrees` | the product's `Detect` reports a problem, or sees other switches than the strict reader |

Choices the owner may want to move, all visible in the code:

- **Scope.** The rules apply to the whole file, not only to flag-bearing paths. That is why an unrelated Deployment with
  `hostNetwork: no` is refused (`yes-no-unrelated.yaml`). Scoping them to the flag paths would remove that friction, and
  needs a way to say which paths those are, which is the reader-model problem again.
- **Keys.** "Non-plain keys" is read as: plain and quoted scalar keys are fine (flagd variants need `"on"`), block
  scalars and collections are not.
- **Lowercase only.** `True` and `NULL` are refused because YAML 1.1 and 1.2 readers type them differently.

## What the testbed does not cover

- The helper only extracts flags from ConfigMaps and FeatureFlags (and list items). A bare flagd JSON or YAML file on
  the file-delivered path is out of its scope: (a) and (b) report no switches for it, and `main` is the only column that
  analyses it. `h4b-evaluator-fanout.flagd.json` is such a file, there to show `main`'s own DoS.
- The "truth" is whatever these three readers deliver. A delivery path not modelled (Helm's own parser, Jsonnet, a
  controller with its own decoder) is not in it.
- The sample set is what review found, plus hand-written realistic files. It says nothing about the false-positive rate
  on a real corpus of repositories; point `-dir` at one to measure that.
- (b) is a prototype. It has one known miss, `own-kyaml-bareseq.yaml` (kio unwraps a `bareSeqNodeWrappingKey` key: a
  kyaml quirk that no YAML rule describes), and that is the point worth weighing: each such quirk is one more rule to
  discover, whereas (a) gets it for free.

## Known noise

- Files whose map keys collide after conversion (`own-kyaml-bangkey.yaml`, the `rev-in5-k*` files) are read at random by
  the real tools themselves (Go map order inside kyaml and krusty), so the (a) verdict for them can change between runs.
  The wi-23b `kdump` records the greatest of eight runs to stabilise its corpus; this testbed runs each reader once and
  shows what it got.
- Timings and peak RSS vary by machine. The RSS watchdog polls every 15 ms.

---

# Decision testbed: how the install check reads ruleset bypass actors (WI-18, issue #25)

Also **not product code**. GitHub returns a ruleset's `bypass_actors` only to a caller with write access to the
ruleset, so the factory's read token (`administration: read`) never sees it, and WI-12a's `BranchRules` fails closed
(`Complete=false`). Four options: (1) a dedicated `administration: write` token used only for the install check,
(2) a human attestation (a digest of the ruleset without its bypass list), (3) org-level rulesets managed outside the
repo, (4) accept partial evidence and hold every merge for lights-on (CON-8). This testbed runs all four against a
real repository.

## Setup facts

| Thing | Value |
| --- | --- |
| Repo | `elliott-davis/lightsout-testbed-rulesets` (public, ID 1468846672, default branch `main`) |
| Ruleset | `testbed-main`, ID 27904819, active, rules `deletion`, `non_fast_forward`, `pull_request`, bypass `RepositoryRole` 5 (admin) always |
| Read App | ID 5897061, installation 185215965, `administration:read contents:read metadata:read`, key `~/.config/lightsout-testbed/read.pem` |
| Write App | ID 5897067, installation 185216023, `administration:write contents:read metadata:read`, key `~/.config/lightsout-testbed/write.pem` |
| Local state | `~/.config/lightsout-testbed/original-ruleset.json` (snapshot, saved before the first mutation) and `attestation.json` |

Factory-side reads go through the product adapter (`internal/forge/github`: `ParsePrivateKey`, `NewTokenSources`,
`BranchRules`). Because `BranchRules` collapses any bypass entry into `BypassOther=true`, the testbed also fetches the
raw ruleset with a plain HTTP request using a token from the same source, to show who can bypass. The human-admin
actions (drift, attest, restore) go through the `gh` CLI with your own credentials. The tool refuses to mutate any
repository whose name does not start with `lightsout-testbed-`.

## Run it

```sh
cd testbeds
go run ./cmd/rulesets                      # show: the live state under all four options
go run ./cmd/rulesets -confirm -merges 5   # also hold 5 simulated merges, y/n on stdin for each (option 4)
go run ./cmd/rulesets attest               # a human export; writes attestation.json
go run ./cmd/rulesets drift agent-bypass   # org-owned repo: add the read App; user-owned (GitHub refuses App bypass actors there): add the write role (4)
go run ./cmd/rulesets drift rule-change    # remove the non_fast_forward rule
go run ./cmd/rulesets drift clean          # bypass_actors = []
go run ./cmd/rulesets restore              # put back the saved original
go run ./cmd/rulesets tour                 # the scripted run; -yes skips the Enter pauses; always restores at the end
go test ./... && go vet ./...              # no network
```

Flags: `-repo`, `-repo-id`, `-read-app`, `-read-inst`, `-write-app`, `-write-inst`, `-keys DIR` (keys, snapshot and
attestation), `-ruleset NAME`, `-merges N`, `-confirm`, `-yes`. The defaults are the values above. After each
mutation the tool polls the raw ruleset with the write token for up to 15 s until it reflects the change.

## What each option shows

| Option | What the factory knows | Install check | Agent bypass noticed? |
| --- | --- | --- | --- |
| 1 Admin token | `BranchRules` from the write token plus the raw bypass list | pass only if Complete, enforcement active, and no agent-reachable bypass actor (an App, deploy key, team, or any repository role other than 5/admin; unknown types fail closed). Admin role and org admin are an informational line | Yes, on every check, and it names the actor. Needs a WI-18 adapter change: `BranchRules` cannot say which actor bypasses |
| 2 Attestation | The read token's visible digest (name, target, enforcement, conditions, rules) against the admin's recorded digest and the agent-bypass verdict at export | pass when the digests match and the export had no agent bypass; needs human when there is no attestation or the digest moved | No. The bypass list is not in the digest, so a bypass-list change keeps the digests matching and goes unseen. Only a visible-rule change is noticed |
| 3 Org rulesets | The repo owner type from `GET /repos` | n/a: the repo is owned by a user. It would take an org plus org rulesets managed outside the repo | n/a |
| 4 Partial evidence | The read token's `BranchRules` is `Complete=false` | needs human for every merge (CON-8); `-confirm` makes you answer y/n for each one and reports the time spent | n/a: the list is never examined |

`tour` goes clean + attested, then adds an agent-reachable bypass (option 1 FAILs and names it, option 2 still passes: the
drift is unseen), then removes a rule (option 2 notices), restores the original, and prints a states by options table.

# Dogfood: factory serve against dark-ai-factory/lightsout (WI-40)

`testbeds/dogfood` and `testbeds/cmd/dogfood` run a local `factory serve` against `dark-ai-factory/lightsout` itself
(repository 1467020095, public, default branch `main`). The factory App is `dark-ai-factory-lightsout` (App 5978872,
installation 187156627); the ruleset auditor is `dark-ai-factory-auditor` (App 5978899, installation 187156483). The
factory App's webhook URL is a placeholder, so the tool pulls the App's deliveries from the App API
(`GET /app/hook/deliveries`) and posts them to the local receiver. The goal: turn on a merge queue for `main` with
`lightsout/verify` ADVISORY (not required), and see a hand-written pull request get the Verify verdict, "blocked, no
active policy" on the merge-queue candidate, with the check saying why.

## Runbook

```sh
cd testbeds
go run ./cmd/dogfood -repo-root .. preflight   # read only: repository, rulesets, Apps, merge queue read, ci.yml; writes snapshot.json
go run ./cmd/dogfood -repo-root .. setup       # control issue, then the merge-queue ruleset; put the issue number in dogfood/install.yaml
go run ./cmd/dogfood -repo-root .. run         # build and start factory serve (memory store, 127.0.0.1:8787) and forward deliveries; -allow-dirty if install.yaml is not committed
go run ./cmd/dogfood -repo-root .. probe       # in another terminal: a probe pull request, enqueued once, with captures
go run ./cmd/dogfood -repo-root .. status      # the ledger, the live ruleset, open or queued probe pull requests
go run ./cmd/dogfood -repo-root .. undo        # reverse the ledger, newest first
go test ./... && go vet ./...                  # no network
```

State (ledger, snapshot, forwarder state, the built `factory`, `serve.log`) is in `~/.config/lightsout/dogfood/` (`-state`,
mode 0700). Keys are in `~/.config/lightsout/` (`-keys`): `factory.pem`, `auditor.pem`, `webhook-secret`.

`preflight` stops, before any change, when a ruleset or branch protection other than the tool's own already targets
`main`, when merge commits are off, or when the factory App's installation (not only the App's settings) falls short. It
runs the same check `factory serve` runs at startup: the permissions, including `pull_requests: write` and
`merge_queues: read`, the seven events, no write on `contents` or `administration`, and no `workflows`. It also stops
with "accept the pending permission request on the installation" when an App's settings and its installation differ, for
the factory and the auditor, because GitHub applies a permission change to an installation only after the owner accepts
it. The factory App must also be able to read the merge queue (the owner action is "grant the factory App Merge queues:
read and accept the pending permission request on the installation": `factory serve`'s repository pass would otherwise
refuse the whole install). When an App's settings grant more than it needs (the factory: any permission beyond what
`factory serve` needs, or above its level; the auditor: anything beyond Administration and Metadata), the stop says to
lower the settings first and never to accept the pending request. Preflight also stops when either installation is
suspended. A stop is reported with the owner action; the tool never changes App permissions or settings.
`snapshot.json` records both views (`factory_app`, `factory_installation`, `auditor_app`, `auditor_installation`).

## Boundaries

- Development only. It is never the install path and never the factory harness (SEC-9): it loads this repository's own
  tooling on purpose. It is in the `testbeds` module, which is outside the offline bill of materials (NFR-8).
- What it reads: `factory.pem` (the App JWT and an in-memory installation token for the merge-queue read), `webhook-secret`
  (to re-sign forwarded deliveries) and the path of `auditor.pem` (the JWT that proves the auditor installation, and the
  path passed to `serve`). It never prints or writes a key, the secret or a token, and a capture holds response bodies only,
  redacted of anything that looks like a token or a key. Captures go to `<state>/captures/<date>` by default (the state
  directory is mode 0700; directories are created 0700 and files 0600), never into the repository; `-captures` overrides it.
- Forwarding: the body is `json.Compact` of GitHub's payload and is never re-marshaled (the receiver keys receipts by the
  body digest). The forwarder refuses a non-loopback target, forwards each GUID once, skips other installations and
  repositories, stops on a 401 or 403 (wrong secret or scope), and retries a 5xx on the next pass.
- Changes go through a guard that refuses any other repository and allows only: the ruleset named
  `lightsout-dogfood-merge-queue` (deleted only by the ledger's ID), the control issue, refs under
  `refs/heads/dogfood-probe/` (never `lightsout/`, which verify treats as a factory branch, and never `main`), pull
  requests from a probe branch (enqueued and dequeued, only those), and verify labels that were not in the setup snapshot.
  Every change is written to the ledger as "intended" before it is sent.
- The probe's no-merge guard: the probe's commit adds `testbeds/dogfood/PROBE_DO_NOT_MERGE`, and the `dco` job in `ci.yml`
  has a step, "Refuse dogfood probe in merge group", that fails when that file exists in a merge group. A queued probe's
  merge group therefore fails the required `dco` job, so GitHub removes it from the queue, and a PR queued behind a probe
  is regrouped. The probe refuses to run unless main's `ci.yml` has that step in the `dco` job and the live ruleset on
  main requires `dco`. There is no override. Cleanup (dequeue, close, delete the ref) always runs, on a context that
  survives cancellation.
- The ruleset requires `lint`, `test`, `postgres`, `actionlint` and `dco` from GitHub Actions (15368). It leaves out `vuln`
  (it needs the network, and a new CVE would block every merge) and `lightsout/verify`, which stays advisory until the
  owner says otherwise. The repository admin role may bypass.

## What advisory looks like on hand-written pull requests

`lightsout/verify` is not required, so a failing `lightsout/verify` on the merge-queue candidate does not stop the merge.
The factory never enqueues (`verify.advisoryRepos` makes the rules mode `advisory`). Every check ends with the line
"lightsout/verify is not a required check on this branch (advisory: verify.advisoryRepos in the install config), so this
verdict does not gate the merge." A failing, non-required `lightsout/verify` and a `lightsout:verify-blocked` label show
on a pull request once it is queued, and a merge from the queue without a published pass is recorded as a
`merge-without-verdict` breach with `rules_mode: advisory`, one per queue merge.

## Changes made to dark-ai-factory/lightsout

| Change | Value | How to undo |
| --- | --- | --- |
| Ruleset `lightsout-dogfood-merge-queue` (merge queue on `main`, five required checks) | not made in the WI-40 run: the preflight stopped (see below) | `dogfood undo`, or delete the ruleset by ID in Settings, Rules |
| Control issue "Lightsout halt control (dogfood)" | not made | `dogfood undo` closes it |
| `lightsout:verify-*` labels | none created | `dogfood undo` deletes the ones not in the snapshot |
| Probe pull requests and `dogfood-probe/*` branches | none opened | the probe closes and deletes them itself; `dogfood undo` does too |

The WI-40 live run stopped at `preflight`: the factory App does not subscribe to `merge_group`, and GitHub offers that event
to an App only with the Merge queues permission, which the App does not have (see docs/design/github.md, "Confirmed live
(WI-40, 2026-11-29)"). The owner has to grant the permission and subscribe the event; the tool changed nothing.

## The lightsout contract (WI-40b)

`.factory.yaml` at the repository root is the contract Verify applies to dark-ai-factory/lightsout. Nothing is
activated yet: activation is an owner action whose code is not wired (follow-up WI-40bb), so until then Verify answers
no-active-policy.

What it declares, and why:

- Writable is an allowlist: `README.md`, `.editorconfig` and Markdown files under `docs/` (`docs/**/*.md`). The contract covers the whole
  repository (CON-1), but a path that is neither writable nor protected resolves to no access and fails Verify, so a
  new file anywhere else is blocked. Adding one takes two steps. First an owner proposal makes the path writable
  (`.factory.yaml`) or protected (the install baseline). Then a separate change adds the file. A proposal that adds an
  uncovered file beside protected paths is rejected as `mixed`, and the file alone as `not-a-proposal`. `TestRepoContract_CoversEveryPath` asserts that
  every file in the repository is writable or protected. The install baseline's protected paths
  (`baseline.protected` in `testbeds/dogfood/install.yaml`) and the contract file itself are forbidden to a change
  that is not a contract proposal (CON-6), and a protected entry inside `docs/**` still wins. WI-40c made the
  guardrail code and everything that judges, builds or steers it protected, in these groups:
  - CI definitions, actions and ownership: `.github/**` (which also covers `dependabot.yml` and
    `copilot-instructions.md`), `.github/workflows/**`, `.github/actions/**` and the CODEOWNERS files. A change there
    can edit the job that judges it.
  - The factory's own code and API: `internal/**`, `cmd/**`, `api/**` and `**/*.go`. Any Go file compiles into the test
    gate's `go test ./...` and runs in `make check` on contributor hosts.
  - What the CI gates execute: `**/Makefile` and `**/GNUmakefile` (protected matching folds case, so `makefile` is
    covered), `scripts/**`, `tools/**`, `**/.golangci.*` (the pinned golangci-lint prefers `.golangci.json`, `.toml`
    and `.yaml` over `.golangci.yml`, and the Makefile also passes `--config .golangci.yml`), `go.mod`, `go.sum`,
    `go.work`, `go.work.sum` and `vendor/**` at any depth, `.gitattributes` and `.gitignore` at any depth, `.gitmodules`
    and `.lfsconfig`. GNU make prefers `GNUmakefile`, a `vendor/` directory switches Go to `-mod=vendor` without a
    `go.sum` check, and `go.work` redirects modules.
  - The product documents `PRD.md`, `docs/backlog.md` and `docs/design/**`: `.claude/skills/drive-backlog` and
    `.claude/workflows/work-item.js` take work items and plans from them.
  - `testbeds/**`: the testbeds run on hosts that hold the App keys, and this file is the owner's activation runbook.
  - Contributor agent tooling and what runs on contributor hosts (SEC-9): `.claude/**`, `CLAUDE.md`, `CLAUDE.local.md`,
    `AGENTS.md`, `AGENTS.override.md`, `GEMINI.md`, `.mcp.json`, `.codex/**`, `.gemini/**`, `.agents/**`, `.agent/**`,
    `.cursor/**`, `.vscode/**`, `.envrc`, `.devcontainer/**`, `*.code-workspace`, `.idea/**`, `mise.toml`,
    `.mise.toml`, `.tool-versions`, `.cursorrules`, `.windsurfrules`, `.windsurf/**`, `.clinerules`, `.junie/**`,
    `.kiro/**`, `.roo/**`, `.husky/**`, `lefthook.yml`, `WARP.md`, `CRUSH.md` and `QWEN.md` at any depth, `AGENT.md` at any depth, and `.pre-commit-config.yaml`.
  - Under `docs/`: dot-paths (`docs/**/.*` and `docs/**/.*/**`, which are tool configs such as `docs/.mise/config.toml`)
    and the community files GitHub reads from `docs/` (`SECURITY.md`, `CONTRIBUTING.md`, `SUPPORT.md`,
    `CODE_OF_CONDUCT.md`, `GOVERNANCE.md`, `ISSUE_TEMPLATE.md`, `pull_request_template.md`, `PULL_REQUEST_TEMPLATE/**` and `ISSUE_TEMPLATE/**`).
  - The project licence: `LICENSE` and `NOTICE` (Apache-2.0, NFR-7; the licence is an owner decision).

  So product PRs can now change only `README.md`, `.editorconfig` and the Markdown files under `docs/` that are not
  protected (everything except `docs/CODEOWNERS`, `docs/backlog.md`, `docs/design/**`, the community files and dot-paths
  listed above). A non-Markdown file under `docs/` resolves to no access and fails `path-access`. Every other change is an
  owner-led protected proposal. A protected proposal that also touches a still-writable path (`README.md`,
  `.editorconfig` or other `docs/**/*.md`) is rejected as `mixed` and must be split. A proposal that touches only protected
  paths, for example code plus `docs/design/x.md` and `docs/backlog.md`, is a valid protected proposal.
- The sensitive list in `.factory.yaml` keeps SEC-5 review on the guardrails as defence in depth. No entry is
  sensitive-only today. `TestRepoContract_SensitiveListIsProtectedOrRecorded` fails when a sensitive entry is not
  contained in a protected pattern and is not recorded in `sensitiveOnly`, so the next entry cannot slip through.
- The protected set guards the PR and Verify path: a product PR to any of these paths fails Verify, and only an
  owner-led protected proposal can change them. It does not by itself stop a deployed factory from running a merged
  change. `dogfood run` (`testbeds/dogfood/run.go`) builds `./cmd/factory` and serves `install.yaml` from the local
  checkout's HEAD with both App keys, so the operator must run it from a reviewed commit of the default branch.
  Follow-up: the launcher does not yet enforce that check.
- The probe files under `testbeds/dogfood` are protected, so a probe PR also fails protected-path once a policy is
  active. That is harmless.
- SEC-9 for this repository: a factory coding harness launched on a checkout of it loads none of its contributor
  tooling. `TestRun_RepoToolingCheckout_FakeHarness` shows that the bundle, argv and
  environment stay bare over the real repo tooling (`assertSEC9`), and `TestRepoTooling_FixturePlantsHooksAndInstructions`
  checks the fixture. The evidence that hooks and instructions do not load is the real-binary
  `TestRealClaude_IgnoresRepoTooling` and `TestRealCodex_IgnoresRepoTooling` (`make test-harness`). Only the generated Go file `internal/api/gen/api.gen.go` counts as generated code.
- The mandatory verify gates are the `lint`, `test`, `postgres`, `actionlint` and `dco` jobs of
  `.github/workflows/ci.yml`. The install baseline adds `secret-scan` and `vuln`. The pins in the contract must agree
  with the `gateRegistry` of `testbeds/dogfood/install.yaml`, or the gate is not registered (CON-4).
- Commits must carry a `Signed-off-by` trailer, as the DCO job requires.

`.github/CODEOWNERS` gives every path to `@elliott-davis`. The factory reads it only at the trusted revision (CON-2),
and the install baseline protects it (CON-6).

Why every in-repo gate is blocked `missing`, with `unpinned` in its evidence: the gates name jobs of a workflow that
lives in this repository and runs at the candidate commit, so a change can edit the job that judges it. The run never
matches the pinned workflow revision, so each obligation is blocked with reason `missing` and its evidence contains
`unpinned`. Until the gates move to a pinned reusable workflow (docs/design/gates.md "Pinning"; WI-13a), no
obligation can do better.

`secret-scan` stays missing, and so blocks every verdict, until follow-up WI-40ba adds the CI job. The test
`TestRepoContract_MandatoryGatesNameRealCIJobs` asserts that the job is absent and fails when it appears, so that
change must update the test too.

`cmd/factory/repo_contract_test.go` checks the real files: the contract validates under the dogfood install, covers
every file, names real CI jobs, and the bootstrap proposal plans as expected against a fake forge.

Validate and explain locally:

```sh
go run ./cmd/factory contract validate --install testbeds/dogfood/install.yaml \
  --install-revision $(git rev-parse HEAD) --revision $(git rev-parse HEAD)
go run ./cmd/factory contract explain --install testbeds/dogfood/install.yaml \
  --install-revision $(git rev-parse HEAD) --revision $(git rev-parse HEAD) internal/verify/verify.go
```

### Activating it (owner steps)

Activation is blocked until all of these land:

- WI-11b (merge wiring and production proposal gate evidence) and the call site for Prepare and PublishPlan.
- WI-36c.
- WI-13a: the gates, including the baseline's `secret-scan` and `vuln`, must run from a pinned reusable workflow. At
  generation 0 the trusted policy is the install baseline alone (`trustedPolicy` in `internal/activation/plan.go`),
  so approval requires `secret-scan` and `vuln` to pass, and an in-repo `ci.yml` job is always unpinned, which blocks
  it.
- WI-40ba: a `secret-scan` job exists in that pinned workflow.

The steps:

1. Open a PR that touches only protected paths, for example a one-line edit to `.factory.yaml`. An empty change or a
   product change is not a proposal.
2. Read the neutral `lightsout/contract-activation` check. It must never be made a required check. Compare its CI
   mappings with `ci.yml` and the install `gateRegistry`.
3. Post `/lightsout activate-contract <area revision>`.
4. Enqueue the PR. The observed merge activates generation 1.
5. `lightsout/verify` stays advisory (`verify.advisoryRepos`) until the owner decides otherwise.

Warnings:

- After activation, any protected-path change that lands on main outside a proposal (an admin bypass, or the
  dispatcher fast-forwarding main) is drift and blocks further activations.
- To change a gate pin, repin the install config first, then propose the contract change. A contract that names a
  pin the registry lacks does not validate.
- The default review budget is 300 lines, so large hand-written PRs will be marked over budget.
