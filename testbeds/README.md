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
