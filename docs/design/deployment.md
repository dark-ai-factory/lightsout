# Deployment manifest, mirror, bill of materials and preflight (RUN-1, RUN-9, NFR-8)

Status: WI-29. Lands the deployment manifest and its verifier (`internal/deployment`), the offline mirror, the bill of
materials, the preflight (`internal/preflight`), `Launcher.Probe`, the kagent adapter's `Placement`, and
`factory install verify` and `factory install bom`. The production Kubernetes client and a serve gate are follow-ups
(see "Open items").

The install config pins what each role runs (template, image, harness, model, endpoint, tools) and the digest of one
**deployment manifest**. The manifest says what the cluster must provide (Kubernetes range, served APIs, sandbox
classes and worker pools) and lists every artifact of the installation by digest and size. `deployment.Verify` checks
that all of it exists, is genuine and agrees with the install config. `preflight` adds the checks that need a cluster.

## The manifest

```yaml
apiVersion: factory/v1alpha1
kind: DeploymentManifest
mode: disconnected            # or hosted
prerequisites:
  kubernetes: { minVersion: "1.31", maxVersion: "1.33" }
  apis:
    - { group: kagent.dev, version: v1alpha3, resource: agents }
    - { group: "", version: v1, resource: serviceaccounts/token }
sandbox:
  classes:
    - { name: gvisor,  runtimeClassName: gvisor,  handler: runsc,   requiresKVM: false }
    - { name: microvm, runtimeClassName: kata-fc, handler: kata-fc, requiresKVM: true }
  workerPools: [agents]
components:
  - { kind: template, name: coder, version: "1.0.0", digest: "sha256:…", size: 1234 }
  - { kind: image, name: registry.internal/postgres, digest: "sha256:…", size: 900, service: postgresql }
  - { kind: model-weights, name: qwen, version: rev1, file: model-00001.safetensors, digest: "sha256:…", size: 123 }
```

It is parsed like the install config: `yamlsafe.Decode` (2 MiB, depth 8, 100,000 nodes), an embedded JSON schema in which
every object rejects unknown fields and nothing is loaded from outside, a strict decode, then the semantic rules. Problems
are a `*ValidationError` of `Problem{Field, Code, Message, Item}`: escaped JSON pointers, sorted, at most 100. A closed
enum or a pattern that the schema states is code `schema`. The rules the schema cannot state have their own codes.

- **Kubernetes.** `minVersion` and the optional `maxVersion` are `major.minor`, and min is at most max (`invalid`).
- **APIs.** At least one, unique (`duplicate`). The core group is `""`; the word `core` is `invalid`.
- **Sandbox classes.** The name is `gvisor` or `microvm`, each at most once, at least one class. A test asserts that these
  equal `runtime.IsolationGVisor` and `runtime.IsolationMicroVM`, without the package importing `runtime`. `requiresKVM` is
  required, and must be `true` for `microvm` (`invalid`): a microVM needs `/dev/kvm`, so the manifest cannot opt out of the
  check. `runtimeClassName` is a DNS-1123 subdomain and is used by at most one class (`duplicate`), so every pinned class's
  handler goes through the handler check.
- **Worker pools.** At least one, DNS-1123 labels, unique.
- **Components** (1 to 4096). `kind` is a closed set: forge, actions-runner, action, chart, image, git-dependency,
  model-weights, harness, tool, scanner-db, test-fixture, template, endpoint. `name` has no `@`. `digest` is
  `sha256:` and 64 lowercase hex digits and `size` is an integer from 0 to 2^50, both required.
  - `version` is required for harness, tool, model-weights, chart, action and git-dependency. For action and
    git-dependency it must be a full commit ID (`invalid` otherwise). Any other version that `install.Floating` calls
    floating (`latest`, `main`, a bare major) is `floating`. Model weights use the model rule, under which a bare number
    pins, so the 71-character `sha256:<hex>` revision of a model parses. The template example above says `1.0.0` for the
    same reason: `"1"` is a floating bare major.
  - `file` only on model-weights, with no empty, `.` or `..` segment. `service` only on image, one of factory, postgresql,
    registry, snapshot-store, kagent and agentgateway.
  - Uniqueness (`duplicate`): an exact repeat of (kind, name, version, file, digest) is refused. Outside image and
    model-weights, (kind, name, version) is unique, so one tool name and version cannot have two digests. Model-weights
    entries that share a name and version each need a distinct, non-empty `file` (shards). An image may appear with
    several digests.

`Manifest` is immutable and every accessor returns a copy. `Components()` is sorted by kind, name, version, file and
digest, and each component keeps its `Index`, the position in the file, which is what the problem fields point at.

## The sandbox handler allowlist (RUN-2)

`deployment.SandboxHandler(class, handler)` is an allowlist: `gvisor` accepts `runsc` or `gvisor`, `microvm` accepts
exactly `kata`, `kata-fc`, `kata-qemu`, `kata-clh`, `kata-dragonball`, `kata-qemu-tdx`, `kata-qemu-snp`, `kata-qemu-sev` and `kata-qemu-se`. Everything else is false: `runc`, `crun`, `youki`,
`kata-runc`, `kata-crun`, `kata-plain-container`, `nvidia`, `sysbox-runc`, `io.containerd.runc.v2`, `runc-v2`, the empty string and a name with a dot. A pinned handler that
fails it is `unsafe-sandbox`, and so is a cluster RuntimeClass whose handler fails it.

It fails closed because the question is whether a session can end up in a plain container. A deny list names the handlers
someone thought of; the next container runtime, or a vendor shim that wraps runc, would pass it. With an allowlist a new
sandbox is refused until someone decides it is a sandbox, and the cost is one line.

## Modes (NFR-8)

- **disconnected** (the default for a real installation) must list at least one component of each of the 11 NFR-8 kinds
  (forge, actions-runner, action, chart, image, git-dependency, model-weights, harness, tool, scanner-db, test-fixture)
  and an image for each of the services factory, postgresql, registry, snapshot-store, kagent and agentgateway (the runtime images, which a disconnected cluster cannot pull). A missing one is `incomplete`
  at `/components`, with the kind or `image/<service>` as the Item. Model weights must also exist for every role's model.
- **hosted** is Milestone A only. It exempts all of that, including the model weights, and needs
  `installation.forge: github` with no `forgeHosts`, because the hosted mode uses public GitHub. Otherwise it is
  `mode-mismatch` at `/mode`.

Only a verified disconnected BOM supports Milestone B and NFR-8. A hosted BOM records the pins and says nothing about
completeness; consumers must read its `mode`.

## Tuple binding and the cost of editing the manifest

The manifest digest is part of every role's tuple digest (`install.RoleProfile.Manifest`). So **any** edit to the manifest,
such as a new test fixture, a bumped chart or a reordered comment, changes every role's tuple, and every role must be
requalified and its record re-signed. That is deliberate: the manifest pins templates, sandboxes, tools and permissions,
and a qualification must not survive their change. It is also expensive, because most of the manifest (the bundle
inventory: charts, runner, scanner database, fixtures) has no bearing on what a role does.

**Open question for the user:** split the bundle inventory out of the digest the tuple binds, so that adding a fixture
does not requalify the roles? The cost is a second digest to pin and verify, and a rule for which fields are inventory.
Until it is decided, the manifest is one document and one digest.

## Role-to-component matching

`Manifest.Check(cfg)` runs for each enabled role, in `cfg.Roles()` order, against fields `/roles/<role>/profile/...`:

| Pin | Must match | Fails with |
| --- | --- | --- |
| template digest | some template component's digest | `unpinned` |
| endpoint digest | some endpoint component's digest | `unpinned` |
| image `name@sha256:X` | an image component with that name and digest | `mismatch` if the name is listed with other digests, else `unpinned` |
| harness | a harness component with that name, version and digest | `mismatch` if the name exists, else `unpinned` |
| each tool (`.../tools/<i>`) | a tool component with that name and version | as harness |
| model (disconnected only) | a model-weights component named `model.name` at `model.revision` | as harness |

Templates and endpoints have no name in the install config, so they can be unpinned but not mismatched.

## The mirror (SEC-1)

`Mirror.Open(ctx, digest)` returns a blob or `ErrNotInMirror`. `MirrorDir` serves `<dir>/sha256/<hex>`, the layout of
`install.QualificationDir`, so one directory can be both, and has the same hardening: the digest pattern is checked first,
the directory is an `os.Root`, a symlinked `sha256` directory or blob, a directory or a FIFO in the blob's place is an
error, and the file is opened non-blocking and compared with the `Lstat` result.

The mirror is untrusted. `Verify` re-hashes every blob it reads, streams non-image blobs through a size bound (`size+1` bytes at most)
and reads each image manifest or index blob once, bounded by min(size, 4 MiB)+1 bytes, and hashes and decodes those same bytes. It checks the context on every read, so a hostile or broken mirror can only make verification fail.
It can never make an unverified blob look verified.

## OCI image closure

An `image` component is the blob of an image manifest or index. `Verify` reads it once (at most
4 MiB), checks its hash on those bytes, decodes the same bytes and requires one of the four accepted media types (OCI and Docker manifest, OCI index and Docker manifest list),
else `image-invalid`. An index with no manifests and an image manifest with no layers are `image-invalid` too. For a manifest the config and every layer must have a sha256 digest, no `urls` (the closure must be
in the mirror), and a size from 0 to 2^50, and must stream-hash to their descriptors (`image-blob-missing`,
`image-blob-mismatch`). For an index every child is resolved the same way, recursively, nested at most 2 deep, with at most
1024 descriptors per image. An index child whose descriptor declares a `mediaType` must find that type in the child's own
document, else `image-invalid` with the child digest as Item (an empty descriptor type is not compared). A member of the
image document or of a descriptor whose name is a case variant of a field the check reads (`mediaType`, `config`, `layers`,
`manifests`; `mediaType`, `digest`, `size`, `urls`) without being that exact name, such as `LAYERS`, `Layers`, `layerſ` or
`DIGEST`, is `image-invalid` too: the verifier decodes names case-sensitively, but the runtime's `encoding/json` v1 decoder
honours case variants (Unicode simple folding, last member wins), so such a member would be invisible to the check and used
by the runtime. The comparison is `strings.EqualFold`. Unrelated unknown members are accepted. The problem field is `/components/<Index>` and the Item is the descriptor digest.

## Verify

`Verify(ctx, cfg, mirror, quals)` returns an `Outcome{Manifest, Problems, Verified}`. A nil argument and a cancelled context
(including one a mirror wraps, while the caller's context is done) are errors, never Problems. A context error from the mirror or the store while the caller's context is live (a registry client's own timeout) is a `mirror-error` or `qualification-error` Problem (SEC-1). Steps and codes:

1. **Resolve** the manifest, field `/deploymentManifest`: `manifest-missing`, `mirror-error`, `manifest-digest-mismatch`,
   `manifest-invalid` (with the first 3 problems). On failure the Manifest is nil and nothing else runs.
2. **Check** the pins and the mode (above): `unpinned`, `mismatch`, `mode-mismatch`, `incomplete`.
3. **Admission** of every enabled role with `Config.AdmitRecord`: `not-admitted` at `/roles/<role>/qualification` with the
   reason as Item, or `qualification-error` for a store failure. The records are kept for the BOM.
4. **Components**, at `/components/<Index>`: `not-in-mirror`, `size-mismatch`, `digest-mismatch`, `mirror-error`.
5. **Images**: `image-invalid`, `image-blob-missing`, `image-blob-mismatch`.

Every step runs and reports everything, so the Manifest is returned whenever it resolved, even if a component fails (the
preflight's cluster checks need it). `Verified` is non-nil only with no problems, and has unexported fields, so nothing can
make one by hand.

### The GitHub installation check (WI-40k, SEC-3)

`factory install verify` also checks the factory's GitHub installation when it is given the App's credentials:

```
factory install verify --mirror DIR --install-revision SHA \
    --github-app-id ID --github-private-key-file FILE [--github-api-url URL] <file>
```

`--github-app-id` and `--github-private-key-file` go together (one alone, or an ID that is not a positive number, is a
usage error), and `--github-api-url` defaults to `https://api.github.com/`. The API host must be a public GitHub host or one
listed in `installation.forgeHosts`, as for `factory serve`, and is checked before any request. The command reads the
installation the install config names, as the App, and checks it against `github.FactoryNeeds()`. It prints `ok github-installation`
or one `fail github-installation: <kind> <name>: <what the owner does>` line per problem, which counts with the offline
failures. Without the flags the output is unchanged. With them, the last line is `ok (offline checks and GitHub installation
grants and subscriptions; webhook delivery and cluster preflight not checked)`. A green result is not a webhook delivery probe.
`factory serve` runs the same check at startup and refuses to start on a problem.

What the App's installation must have:

- Permissions: `metadata: read`, `contents: read`, `issues: write`, `pull_requests: write` (for the verify labels),
  `checks: write`, `actions: read`, `administration: read`, `members: read` and `merge_queues: read` (until WI-19a wires the merge-queue token, which needs `write`). `contents`,
  `administration` and `workflows` are refused above these levels (`workflows` at any level).
- Events: `branch_protection_configuration`, `branch_protection_rule`, `check_run`, `issue_comment`, `merge_group`,
  `pull_request` and `repository_ruleset`.
- Not suspended. After changing the App's permissions or events, the owner must accept the pending request on the installation.

## The bill of materials (NFR-8)

`Verified.BOM(factoryVersion)` returns `install.ErrNoRevision` for a config without an install revision, and refuses a
factory version that is not `^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$` (`devel` is allowed). `Marshal()` is compact JSON from
ordered structs, with no HTML escaping and exactly one trailing newline, and `Digest()` is the SHA-256 of it. There is no
timestamp of its own: the same inputs give the same bytes. The fields, in order: `apiVersion`, `kind`, `installation`,
`installRevision`, `installConfig` (the SHA-256 of the exact install file), `factoryVersion`, `deploymentManifest`, `mode`,
`prerequisites`, `components` (sorted), and `roles` (sorted), each with its tuple digest, pins, tools and the qualification
record's digest, suite revision, key, `qualifiedAt` (UTC RFC 3339) and evidence. `testdata/bom.golden` is the reference,
rewritten only with `go test ./internal/deployment -run BOM_Golden -update`.

## Preflight (RUN-9)

`preflight.Offline` is `Verify` mapped to named checks. `preflight.Run` adds the cluster and the session probes. Both report
every check, not only the first failure. A check is `pass`, `fail` or `skip`; `OK()` needs every check to pass, so a skip is
not OK. `WriteText` prints `ok <name>`, `fail <name>: <reason>: <detail>` or `skip <name>: <reason>`. Check names are
unique (a repeated name keeps the worst result), a name a cluster or runtime supplied (pool, class, RuntimeClass, namespace)
is used in a check name only if it is a DNS-1123 subdomain and is otherwise `_invalid-<n>` (the underscore means no real name can equal an alias), and every detail is escaped
(`yamlsafe.Escape`, 256 bytes; a check name longer than that is cut and ends in `~` and 16 hex characters of the SHA-256 of the raw name, so two long names with a common prefix stay two checks), so cluster text cannot forge a line or a `##[` command.

Order and names:

1. `install-revision` (`missing`), `deployment-manifest`, `admission:<role>`, `mode`, `pin:<field>`, `incomplete:<item>`,
   `component:<index>` (a missing, resized or tampered top-level image blob is also `component:<index>`, with `not-in-mirror`,
   `size-mismatch` or `digest-mismatch`), `image:<index>/<digest>` for a malformed blob, the top-level one included, and for each
   missing, tampered or malformed child of an image (there is no bare `image:<index>`; so a missing config and two missing layers are three checks), and the passes `pins`, `completeness` and `components`. If the manifest did not
   resolve, `admission:<role>` and `mode` are skipped (`deployment-manifest-unavailable`).
2. Cluster checks, which need only the manifest and are all skipped (`cluster-prerequisites`,
   `deployment-manifest-unavailable`) without it:
   - `kubernetes-version` (`too-old`, `too-new`, `error`)
   - `api:<group or core>/<version>/<resource>` (`not-served`, `error`)
   - per enabled role `placement:<role>` (`error`) and `worker-pool:<role>` (`not-pinned`; skipped as
     `placement-unavailable` after a placement error)
   - per distinct pool (namespace and name) `sandbox-class:<namespace>/<pool>` (`no-class`, `duplicate`, and `inconsistent-placement` when
     two roles in one pool report different classes) and per class listed
     `sandbox-class:<namespace>/<pool>/<class>` (each part escaped; `unpinned`, and `mislabelled` when the pool's `runtimeClassName` for the class is not the
     manifest's, such as `{gvisor, runc}`)
   - `runtime-class:<name>` once per pinned RuntimeClass in use (`missing`, `unsafe-sandbox` when the handler is not on the
     allowlist, `mismatch` when it differs from the pin, `error`)
   - `kvm:<namespace>/<pool>/<name>` (each part escaped) for a class in use with `requiresKVM`, and always for `microvm`
     (`unavailable`, `error`, and `invalid-pool`, without a call, when the namespace or pool is not a DNS-1123 label). Only a
     pool the manifest pins reaches the host checks, so untrusted placement text never goes to the cluster
   - `identity-issuance:<namespace>` per distinct namespace (`failed`, and `invalid-namespace`, without a call, when the
     namespace is not a DNS-1123 label)
3. `session-probe:<role>` for every enabled role, only if everything above passed (else `skip`, `earlier-check-failed`). It
   passes only if the prober returned no error, the isolation is a sandbox, is a class the manifest pins, is the placement's
   default (first) class, the principal is non-empty and the install revision and tuple digest are the role's. Failure
   reasons: `no-session` (the prober returned no session ID), `not-sandboxed`, `isolation-not-pinned`, `isolation-not-default`, `no-principal`, `revision-mismatch`,
   `tuple-mismatch`, `probe-error`. A session ID that came with an error is in the Detail, so an operator can find a probe
   session whose stop failed.

`Run` starts no goroutine and returns the context's error on cancellation (a cluster error that wraps one is an error too).

## Launcher.Probe (RUN-9)

`Launcher.Probe(ctx, ProbeRequest{RequestID, Role, InstallRevision, InstallDigest})` runs the same admitted, sandboxed, audited launch as
`Start` and stops the session at once with reason `preflight-probe`. It runs against the **active** revision only: if the
install source's current config has not `InstallRevision` and `InstallDigest` (both required) it returns
`ErrRevisionMismatch` before any admission entry or runtime call. The revision is asserted by the operator and not checked
against git (resolving it from git is follow-up work); the digest of the install config is what binds the bytes. The runtime
sees the request ID as `runtime.ProbeRequestPrefix` (`preflight-probe.`) plus `RequestID`, and `Start` refuses a request ID
with that prefix, so a probe never shares an ID with a change's session. `preflight.Input.RunID` (at most 47 characters, so the
prefixed ID fits 128 with a 64-character role) must be fresh for each run. A context error from a `Cluster` or the prober
while the caller's context is live (such as the probe's own stop timeout) is a failed check, not a cancellation. Its entries carry the **installation** as subject (`audit.SubjectInstall`, no repo), because no change or
issue exists yet. `Start` still refuses an install subject. The subject is built from the same config the probe admits
against, not a second read. Probe never returns the `*Session`. If the stop fails it still returns the filled
`ProbeResult`, joined with the error.

## Adapter Placement

`kagent.Adapter.Placement(ctx, role)` returns the adapter's namespace, the WorkerPool of the role's Agent and its
`spec.sandboxClasses[]` as `{name, runtimeClassName}` in the pool's order. It walks Agent, Harness and WorkerPool with the
same code as `Start` (same lookups, same-namespace refusals, `resourceVersion` requirements) but judges nothing: an empty
list or a bad class name is reported, and preflight compares it with the manifest. The adapter does not import preflight; it
satisfies `preflight.Placements` structurally, which a test in `cmd/factory` asserts.

## Open items

- A production Kubernetes `Cluster` (stdlib `net/http`, in-cluster config) and `factory install preflight`, which
  needs it. Today `install verify` and `install bom` run the offline checks.
- A serve gate: `factory serve` does not yet refuse to start when preflight fails.
- An OCI-registry `Mirror` for a connected on-prem registry.
- A verification cache for large blobs. Every run re-hashes everything, which is right for a bundle of a few gigabytes and
  slow for model weights.
- The adapter's launch-time RuntimeClass check (WI-28a, #99): preflight checks it before launch only.
- `endpoint.digest` route pinning (WI-30): WI-29 only checks that the digest is an endpoint component.
- BOM archiving (WI-39).
- Refusing `devel` builds for release BOMs.
- The open user question under "Tuple binding".
