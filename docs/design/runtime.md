# The session runtime and its kagent adapter (RUN-2, RUN-5, RUN-8, AGT-6)

Status: WI-28. Lands the factory-side session interface, an in-memory fake, the kagent adapter over a narrow API
seam, and a directory-backed qualification store. The production transport and the cluster evidence are follow-ups
(see "Open items").

## The boundary (RUN-8)

`internal/runtime` defines `Runtime` (`Start`, `Stop`, `Events`), `EventStream`, the `Launcher` and the `Session`.
Everything else in the factory talks to those. Only `internal/runtime/kagent` knows kagent, and it knows it through
`kagent.API`, a hand-written mirror of the few `kagent.api.v1` messages it uses. It does not import the kagent module:
the module is large, needs `replace` directives, and would put every kagent type in reach of the rest of the factory.

Two checks hold the line. depguard rejects a kagent import outside the adapter (`.golangci.yml`).
`TestKagentOnlyInAdapter` walks the module, reads only the import clauses, and fails on a kagent import outside
`internal/runtime/kagent` or an import of the adapter outside it and `cmd/`. Its checker is a function over an `fs.FS`,
and `TestKagentBoundaryCheck_FlagsViolations` plants both kinds of violation in a `MapFS` so the check cannot rot into
a no-op.

The in-memory fakes (`internal/runtime/fake`, `internal/forge/fake`) are test-only. The runtime fake's zero value
reports gVisor and echoes the admitted image, so production must never link it. The forge fake fabricates forge
state, reviews and checks, so production must never link that either. `TestFakesOnlyInTests` fails on any non-test file
that imports a package with a `fake` path segment, repo-wide (`cmd/` and helper packages included). Only tests and
other fakes may import a fake, so no production import chain reaches one. The check also covers main packages, even
under a `fake` directory, and nested modules such as `testbeds`, which import this module's internal packages and
build binaries. `TestFakeBoundaryCheck_FlagsViolations` keeps the check honest.

## The wire fixture

A hand-written mirror can drift from the real API. `kagent/testdata/kagent-v1-fields.golden` lists every
`Message.field_name` from the protobuf struct tags of the pinned generated code (sessions, agent_identity, agents,
harnesses, system and common `.pb.go` of `github.com/kagent-dev/kagent/go@v0.0.0-20261120214327-dedcef228d06`).
`TestAPIMirror_MatchesPinnedKagentWire` asserts that every field in the hand-maintained `mirrored` table in
`wire_test.go` is in it. It does not parse `api.go`: adding a field to `api.go` requires adding it to that table. Regenerate the golden with
`-update -kagent-src=<module>/api/gen/kagent/api/v1` when the pin moves, never by hand. A field the factory relies on
that a bump removes or renames then fails a test instead of reading as an empty string in production.

## The launch order

`Launcher.Start` is the only way a session starts. The order is fixed, and every step fails closed:

1. Validate the request (request ID, role, change or issue subject, and the harness task). Nothing else runs on a bad
   request. A launcher built without a harness sandbox refuses every start and probe here (`ErrInvalidRequest`).
2. Take the current install config. A config without a revision is refused with `install.ErrNoRevision`: no `Admit`,
   no start (RUN-1).
3. `Config.Admit` the role against the qualification store (NFR-2). A denial is audited (`session-admission`, outcome
   `denied`, with the reason) and the session does not start.
4. Check the role against its catalog template and fill the task's instructions ([catalog.md](catalog.md)). The role must fit
   the template its profile pins (`catalog.CheckRole`): otherwise `session-refused` with reason `catalog-invalid` (the
   `detail` is the first problem's code) and `ErrNotCatalogAgent`. A `Start` task that already has instructions is refused
   with reason `instructions-supplied` (`ErrInvalidRequest`); otherwise the launcher sets them to the template's. A probe
   keeps the instructions of `harness.ProbeTask`. `Config.Templates` is required.
5. Render the harness bundle of the admitted profile with `harness.Build` (SEC-9, [harness.md](harness.md)). A harness
   name the factory cannot confine is `ErrHarnessUnsupported`: `session-refused` with reason `harness-unsupported` is
   audited and the runtime is never called. If the bundle's `PolicyDigest` is not the profile's pinned `harness.policy`
   (start and probe alike), `session-refused` with reason `harness-policy-mismatch` and `ErrHarnessPolicyMismatch`.
6. Audit the admission (`admitted`, with the tuple digest, qualification digest, install revision, deployment manifest,
   the template (`template` as `name@version` and `template_digest`), the `model` (`name@revision`) and the harness attributes `harness` (name@version), `harness_policy`, `harness_bundle` and `harness_instructions`).
   If the append fails, nothing starts: an unaudited session is not allowed to run (NFR-4).
7. `Runtime.Start` with the admitted profile and the bundle in `Spec.Harness`. The kagent adapter inspects the Agent,
   its Harness and the Harness's WorkerPool, stages the bundle (`API.StageHarness`, below), creates the session,
   resolves its identity, and inspects again. A runtime that cannot deliver the bundle returns
   `ErrHarnessUndeliverable`, audited as `session-refused` with reason `harness-undeliverable`.
8. Validate what the runtime reports: a well-formed ID, principal and revision, a sandbox class (RUN-2) and the exact
   admitted image (RUN-6). On failure the session is stopped on a context detached from the caller, and
   `session-refused` is audited with every runtime-supplied value escaped and cut to 256 bytes.
9. Audit `session-started`, with the same harness attributes. If the append fails, the session is stopped.

### Staging the harness before the session exists (SEC-9)

`kagent.API.StageHarness(ctx, StageHarnessRequest{Agent, RequestID, Bundle})` is not a kagent RPC. Like `StreamEvents`
it is a seam for the transport (WI-28a) and is provisional until WI-28a settles how a session gets its harness. The
adapter calls it after the first inspection and before `CreateSession`, so a refusal leaves nothing to delete:

- the session a later `CreateSession` with this `RequestID` creates must run exactly this bundle, in force before the
  harness's first process starts, or the hook returns `runtime.ErrHarnessUndeliverable`;
- it is idempotent for the same `RequestID` and bundle digest, and a different bundle under an already staged
  `RequestID` is refused;
- `Adapter.Start` refuses a spec without a bundle (`ErrHarnessUndeliverable`) before it calls anything.

It is not in the wire `mirrored` table, because it mirrors no proto message.

### The probe bundle (RUN-9)

`Launcher.Probe` carries a bundle too: `harness.ProbeTask()`, a fixed, inert task (a short benign prompt, no MCP
servers, no source), rendered for the admitted profile and delivered through the same path. A runtime that cannot
deliver a harness bundle therefore fails the preflight probe, not the first real session.

## Sandbox class (RUN-2)

No session runs in a plain container. `Isolation.Sandboxed()` is true only for exactly `gvisor` and `microvm`. kagent
does not report the class on the session, so the adapter reads it from the Substrate WorkerPool the Harness
references (`spec.sandboxClasses[].name`, the first being the pool's default) at launch, and refuses an empty list, an
empty class or any class that is not a sandbox, before `CreateSession`. kagent itself would treat an empty class as
gVisor. The factory does not rely on that default. The deployment manifest pins an explicit class, RuntimeClass and handler
for each sandbox class, and WI-29's preflight compares them with the pool's classes (`Adapter.Placement`) and the
cluster's RuntimeClasses, which turns this launch-time read into a configuration check too. See
[deployment.md](deployment.md).

## Workload identity (RUN-5)

The adapter's principal is `kagent:<namespace>/<agent>/<uid>`, where the UID must equal the Agent's `metadata.uid`
read before the session, the UID in the session's provenance and the UID `ResolveAgentIdentity` returns. The whole
string is at most 128 bytes (the intake identity cap), and `New` rejects a configuration whose longest identity would
not fit. Each role has its own Agent, so the coder and the holdout reviewer never share an identity.

Identity is fixed at launch. A runtime `Event` has no identity, subject or template field, so text from inside the
sandbox cannot make an entry claim to be another actor, change or template. The actor of every agent entry is the
principal the Launcher validated, and its template version is the admitted profile's template digest.

## Audit shapes (AGT-6)

- Tool call: a `tool-call` entry with outcome `started` when the call goes out and another with the same `call_id`
  and outcome `ok` or `error` for its result. A call the runtime reports as a single event is one entry.
- Model call and repo write: one entry each, with the closed outcomes `started`, `ok`, `error` and `denied`.
- Every entry carries the session ID, the session's current subject, and the target stored through
  `yamlsafe.Escape(target, 256)`. If escaping or cutting changed the target, `target_sha256` holds the hash of the
  original bytes.
- A session starts on an issue. When its work produces a change, `BindChange` appends one `link` entry (subject the
  change, link the issue, target `session-subject`) and only then swaps the subject. The append and the swap happen
  under one lock, so an entry after the link never carries the issue. A different change afterwards is
  `ErrSubjectBound`.

## The Events contract

`Runtime.Events` yields every event since the session was created, then live events. A consumer that connects late,
or after a restart, misses nothing and sees the order. `Session.Pump` audits what the stream yields until `io.EOF`, and the end of the stream stops the session with reason
`stream-ended` (a no-op when the session was already stopped).
The fake replays events emitted before `Events` is called, so the contract is testable. `Pump` is single-use and
restarts from the beginning of the stream; a resumable, cursor-based pump is later work (WI-28b).

## Fail-closed rules

`Pump` stops the session when it cannot trust or record what it sees: a
malformed event (`malformed-event`), an event that cannot be audited (`audit-failure`), a broken stream
(`stream-error`) or a cancelled context (`cancelled`, returned as the context's error joined with any stop error).
Errors are classified in this order: a malformed event first (even when the context is also cancelled), then a
cancelled context, then the stream or audit failure. `Pump` is single-use: a second call returns `ErrPumpStarted`
without opening a stream or stopping anything, so it cannot replay events into the log. The end of the stream
(`io.EOF`) also stops the session, with reason `stream-ended`; `Stop` is idempotent, so a session the caller already
stopped adds no runtime stop and no entry.

The adapter's inspection refuses a Harness or WorkerPool name that lists more or fewer than one match, and an Agent
whose returned ref differs from the requested one. It does so both before `CreateSession` and at re-inspection (which
deletes the session), and tests pin both.

That is all the code guarantees. Known gaps, with their owners:

- A `CreateSession` error after kagent created the session leaves an orphan. WI-28b reaps by `request_id`, and WI-28a
  is gated on it for production.
- A session the caller never pumps runs unobserved. `quota.Scheduler` (WI-33, `quota.md`) owns `Pump` and retries `Stop`
  until it returns nil for the sessions it starts. A direct `Launcher` caller still gets neither, and WI-36 must own
  `Pump` for its own sessions.
- A failed stop after `Pump` has exited is not retried by the code. The owner must retry `Stop` until it returns nil.
- `Stop` before `Pump` has drained loses events in kagent, because `Stop` deletes the session. The fake keeps them.

`StartRequest.Validate` runs the same checks as `Start` without launching, so a caller can refuse a bad request before it
takes a resource. The `ok` `session-stopped` entry carries the first reason a stop was attempted with: a fail-closed
stop (say `malformed-event`) whose runtime stop failed keeps that reason when a later `Stop` succeeds.

`Stop` keeps two latches. A failed runtime stop appends a `session-stopped` entry with outcome `error` and latches
nothing, so the next stop calls the runtime again. After a successful runtime stop, the `ok` entry is appended; if that
append fails, the error is returned and a later stop retries only the append, never the runtime.

Every stop, and every denial or refusal append, runs on `context.WithTimeout(context.WithoutCancel(ctx),
DetachTimeout)` (default 5 seconds), so a caller that went away cannot leave a session running or erase an entry, and
a runtime that does not answer cannot hang the caller. This includes `Session.Stop`.

`Session.Halt` (WI-36, SEC-6) is `Stop` with the reason `halted`, recorded on the `session-stopped` entry like the other reasons. The
first reason a stop was attempted with is kept (except a bare `requested`), so a `Halt` whose runtime stop failed and was retried
by a later `Stop`, a fail-closed stop or a pump cancellation still records `halted`; a `Halt` that succeeded first is never
re-recorded as `cancelled`.

`Session.Stop` appends one `session-stopped` entry per runtime attempt: outcome `error` with the reason when the
runtime fails, `ok` when it succeeds. A failed stop is retryable: it is not latched, so the next `Stop` or fail-closed
stop calls the runtime again. After a successful stop, calls return the cached result without calling the runtime, and
concurrent callers produce a single successful runtime stop (`stopMu` is held across the attempt). The entry is
appended under the subject lock, so it carries the change if and only if the link entry precedes it.

## QualificationDir

`install.OpenQualificationDir(path)` is a `QualificationStore` over `<path>/sha256/<hex>`. It is opened as an
`os.Root`, refuses a symlink at `sha256` or at the record and anything that is not a regular file, opens without
blocking, and reads at most 64 KiB + 1 byte so `Admit` reports an oversize record as malformed. It is untrusted by
design: `Admit` re-hashes every record, so the directory can only deny a role.

## What WI-28 verifies, and what it does not

Against the admitted profile it verifies the image (byte for byte) and the sandbox class. It hands the harness bundle
to the runtime and audits its digests, but it does not verify that the running session started exactly that bundle
(WI-28a), nor the model, tools or egress of the running session.

## Open items

- **WI-28a:** the production transport (gRPC from these protos, or the kagent module once it needs no `replace`), the
  mapping of A2A task activity to events (`model_usage` and `repo_write` are placeholders until then and WI-30),
  attestation of the full runtime tuple (harness, model, tools, egress) against the admitted profile, and cluster
  evidence for RUN-2 and RUN-8. The WorkerPool `spec.sandboxClasses[].name` path comes from the Go field names of the
  upstream `ate.dev/v1` type, whose module is not in the pinned dependency set, so WI-28a must confirm it against a
  real cluster. The namespace semantics of `spec.harnessRef` and `spec.substrate.workerPoolRef` must be confirmed too:
  the adapter refuses a `namespace` that is present and differs from its own, and treats an absent one as its own.
  The adapter also reads `metadata.resourceVersion` of the Agent, Harness and WorkerPool before and after
  `CreateSession`, fails closed when one is missing, and refuses any change between the inspections, including a
  change that is reverted. Still open:
  - The sandbox class is trusted by its WorkerPool name, not by its RuntimeClass handler. WI-29's preflight now checks
    the pool's `runtimeClassName` against the manifest pin and the cluster's handler against the allowlist, but only
    before launch ([deployment.md](deployment.md)). The adapter's own launch-time RuntimeClass check, or an attestation
    from the pod, is still open (WI-28a, #99).
  - The image is read from the denormalised `Harness.workload_image` and is not cross-checked against
    `spec.workload.image`.
  - The inspections are bound by `resourceVersion` but not yet to the session's `PreparedRevision` or
    `ResolvedIdentity.RuntimeRevision`.
- **WI-28b:** the runtime audit backend (not `Store.Denials()`, whose reserved two-connection pool must stay free for
  authz denials, and not the read-only `Decisions()`), durable session bindings, and reaping orphan sessions after a
  restart. A reused or retried `RequestID` can produce a second `Session` over one runtime session, or force-delete a
  running one, so durable bindings must dedupe by `RequestID` or session ID.
- **WI-30:** gateway model and MCP audit, and a `holdout.Verifier` built from the session.
- **WI-33 and WI-36** wrap `Launcher.Start`.
