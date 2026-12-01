# Candidate manifest (WI-25)

Status: accepted, 2026-11-25. Covers WI-25: PIP-14 (v1). A candidate manifest pins the source commit, the customer CI artifact
digest, the effective policy revision, the release defaults, the complete resolved flag values and the dependencies. A change to
any of them is a new manifest, so it needs a fresh result.

`internal/candidate` is a pure package: no HTTP, storage, audit log or clock. It defines the interfaces it consumes and builds on
`internal/switches` (the flag view) and `internal/contract` (the policy).

## Package
- `TreeReader.Tree(ctx, repo, sha)` returns the source tree of a commit.
- `ArtifactVerifier.VerifyArtifact(ctx, ArtifactClaim) (Provenance, error)` says whether the digest was built from the source. A
  denial wraps `ErrUnverifiedArtifact`. The production verifier is a later item.
- `Build(ctx, trees, verifier, Input) (Manifest, error)` returns a `*RejectError` carrying every reason (sorted, capped at
  `MaxReasons`, with an `Omitted` count), or the manifest. A malformed input wraps `ErrInvalidInput` and consults neither
  interface. An error from the tree reader, from `switches.Detect`, or from a verifier that could not decide is returned wrapped,
  with no manifest.
- `Manifest` has unexported fields and accessors that return copies. `Diff` names the pinned inputs that differ.
- `Qualify(manifest, effective, results)` decides whether the mandatory Union gates passed for exactly this manifest.

Every repository-derived string in a `RejectError` is cut to 128 bytes (marked with `...`) and quoted with `strconv.QuoteToASCII`
(SEC-1), and at most 10 reasons are shown. Quoting keeps a string from breaking the line; it is not markup escaping, so forge
renderers must escape markup themselves. `Build` rejects a proposal key or variant, or a dependency field, over 1024 bytes as
invalid input, and a Union gate whose IDs are not clean text or whose workflow revision is not a commit.

## ID coverage
The ID is `sha256:` and the hex SHA-256 of the canonical form: a fixed-order JSON struct (`format`, `forge`, `repo`, `source`,
`artifact`, `policy`, `flagSet`, `releaseDefaults`, `flags`, `dependencies`) with sorted, non-nil slices.
**Provenance is not in it.** Verifying the same artifact again, by another builder or with other evidence, must not mint a new
candidate and orphan its results. The envelope stores provenance beside the manifest, under an integrity digest.

## The policy pin
An `Effective` is scoped to the paths a change touches, so the same two revisions can resolve to different Union gates for another
change. The manifest therefore pins the revisions **and** every Union obligation (mandatory and advisory) as a gate reference
(producer, workflow, workflow revision, check) plus a mandatory flag, sorted and deduplicated. A conflict in the policy is a
rejection. `Qualify` recomputes the pin from the policy it is given and returns an error if it differs.

## Flag modes and resolution
Every switch the tree defines gets a release default and a resolved value. There are three modes:
- **defined**: flagd evaluates the definition as written, so targeting may apply. The source commit and `flagSet` pin it. The value
  is the default variant's, or empty for an ENABLED flag with targeting and no default variant (targeting may serve any variant).
- **fixed**: the factory serves one variant unconditionally (ENABLED, `defaultVariant` set to it, no targeting).
- **code-default**: flagd serves no value, so the pinned artifact's call-site default applies. This is the release default of a
  DISABLED flag, a flag with no (or an empty) `defaultVariant` and no targeting, and a key that is only in the OpenFeature manifest. It is accepted,
  because the release defaults are the PIP-5 leg and `Compare` lets existing manifest-only keys pass (P1: do not reject what the
  tree already ships). Its value is unknown here, which matters for dependencies.

Rules:
- A key whose definitions conflict has no value: `missing-flag-value`, with or without a proposal.
- A proposal on a key with no flagd definition is `not-configurable`; a variant the flag lacks is `unknown-variant`; a key the tree
  does not define is `unknown-flag`.
- A proposal that equals the flag as defined (ENABLED, no targeting, the default variant) resolves to the defined release default,
  so identical configurations share an ID (PIP-5). A targeted flag proposed at its default variant is **fixed**, which removes
  the targeting and is a different configuration.
- Opaque entries (gitlinks, unresolvable symlinks) are **pinned, not rejected**: the ID pins `Source`, so a submodule bump changes
  it, and the set digest includes the entries. Flags behind a gitlink stay invisible to the scan, which is a documented limit of
  `internal/switches`.

## Dependencies
`{Switch, When, Requires, Is}` means: if `Switch` resolves to variant `When`, `Requires` must resolve to variant `Is`. A dependency
naming an unknown key, a variant the key's flagd definition lacks (a manifest-only key has none), itself, or repeating another is
`invalid-dependency`. The check **fails closed on unknown values**. A value is known only when it is fixed, or defined by a flag with no
targeting; code-default values and targeted values are unknown. An unknown trigger is `unsatisfied` (we cannot tell whether it
fires), and so is an unknown required switch when the trigger is met. A trigger that is known and not met is
vacuously satisfied. More than `MaxDependencies` is `too-many-dependencies`, and more than `MaxProposal` proposed values is
`too-many-proposals`. Cross-service dependencies (PIP-10) are not covered.

## Results and Qualify
A `Result` is `{Manifest, Gate, Attempt, Conclusion, Source, Artifact, Configuration, Evidence}`. `Conclusion` is `success`,
`failure`, `neutral`, `skipped`, `cancelled`, `timed-out`, `stale` or `mismatch`; the factory records the last three itself.
`Retryable()` is true for `cancelled`, `timed-out`, `stale` and `mismatch`: the infrastructure failed, not the candidate (P6).
`Manifest.Configuration()` is `sha256:` and the hex SHA-256 of `lightsout/candidate/configuration/v1\n` and the canonical JSON of
`Flags()`: the identity of the switch values, shared by the legs of the matrix that resolve the same ones.

1. A zero manifest, a nil or conflicting policy, or a policy that differs from the pin is an **error**, never a verdict.
2. A result whose manifest reference is well formed (`sha256:` and 64 hex digits) and is not this manifest's is `Stale` and
   skipped, **before** any other check: a result for another manifest never fails this one, however malformed it is.
3. Any other malformed result (a bad manifest reference, gate, attempt below 1, unknown conclusion, a source that is not a commit,
   an artifact or configuration that is not a `sha256:` reference, bad evidence) is an **error**: a forged or truncated record
   fails loudly, even beside valid passes.
4. For each gate the distinct attempts must be exactly 1 to the highest. A gap is malformed, so a deleted failure cannot hide.
5. A result whose source, artifact or configuration differs from the manifest's is counted in `Mismatched` and ignored: a run
   against another commit, another artifact or another leg never qualifies (PIP-5, PIP-14, CON-4).
6. No mandatory Union gate: blocked.
7. Per mandatory gate only results for the exact `GateRef` count. Results with the same check as a mandatory gate, from a gate the
   policy does not declare (mandatory or advisory), are `Foreign` and never satisfy it. Only the **newest attempt** is judged,
   **only `success` passes**, any other conclusion at that attempt fails the gate, and a failure beats a pass in the same attempt.
8. Any failing gate blocks; otherwise a gate with no pass is pending; otherwise qualified. Advisory gates never block.

Retries are the caller's: Qualify judges what was recorded. A retried gate shows every attempt, and only the newest decides.

## The PIP-5 matrix
`BuildMatrix(ctx, trees, verifier, MatrixInput{Input, Accepted, Exact})` builds four manifests from **one** read of the tree and
**one** artifact verification (`Build` and `BuildMatrix` share an internal builder): the legs `release-defaults`, `all-on`, `all-off`
and `exact`, in that order. `Input.Proposal` must be nil; `Accepted` (non-nil, distinct keys, possibly empty) are the keys of the
accepted features' switches; `Exact` is the proposed configuration (`*Proposal{Values}`). **nil and empty are different**: a nil
`Exact` is the factory default, the all-on configuration; a non-nil `Exact` with no values is the release defaults.

- **Switchable.** An accepted key is set on and off by the variants of its first flagd definition: exactly one variant whose
  *value* is JSON `true` and exactly one whose value is `false`. Variant names never decide (`enabled`/`disabled` and an inverted
  `on: false` both work). Any other key is rejected with `not-switchable` (`unknown-flag` for a key the tree does not have), on
  every leg that sets it.
- **Only accepted switches may be turned on in `Exact`.** Every value of `Exact` for a key that is not in `Accepted` must be that key's
  release default variant, **resolved and untargeted** (a flag with targeting, or one whose default is not defined, serves any variant and
  never exempts), or the off variant of a boolean switch. **A dependency never exempts a key**, firing or dormant: the caller supplies every
  dependency today, and a dependency that could turn on a switch no feature earned is how a proposal would qualify it (WI-26a re-adds an
  exemption only for dependencies that come from the plan). Any other value is a `*RejectError` on the exact leg with the code
  `unaccepted-switch` (PIP-3, PIP-5, SEC-11): a proposal cannot qualify a switch no feature earned. A key or variant the tree lacks keeps
  its own code.
- **`Matrix.SwitchVariants()`** returns the resolved on and off variant names of each accepted switch, for a matrix made by `BuildMatrix`;
  a matrix rebuilt by `MatrixOf` has none.
- **Prerequisite closure.** For the all-on and all-off legs, for each dependency whose trigger has the value it names in the leg
  (the leg's value, else the release default when known), the switch it requires is set, repeatedly, each key at most once. A leg
  that needs an accepted key at its other value, or one key at two values, is **unsatisfiable**, and the codes
  `conflicts-with-accepted-switch` or `conflicts-with-prerequisite` say why. The closure may not turn on a switch no accepted feature owns
  either: a key it adds that is not in the leg's values, not accepted and not exempt (as above) makes the leg unsatisfiable with
  `unaccepted-prerequisite`, so the all-on and all-off legs never turn on a switch no feature earned. No recovery target can hold such a key.
  Every dependency is caller-supplied in v1, so an unsatisfiable extreme is a **rejection** of that leg (below), not a leg left without a
  manifest: otherwise a proposer could drop an extreme PIP-5 requires on purpose (PIP-5, SEC-11). WI-26a may make it informational again,
  only for dependencies that come from the plan.
- **Rejection.** The legs share the dependencies and `checkDependencies` stays the authority. If any leg is rejected, the result is a
  `*MatrixRejectError{Legs}` (`errors.As`). An unsatisfiable all-on or all-off leg is rejected with `unsatisfiable-extreme` (an empty key,
  the closure codes joined by commas in `Detail`). A default `Exact` whose all-on leg is unsatisfiable is built from the raw all-on values,
  so the broken dependency rejects it too. Infrastructure errors are returned wrapped.
- **Shared IDs.** Legs with the same resolved values have the same manifest ID: the gates run once for them. `Matrix.Manifests()`
  is distinct and sorted by ID, `LegsOf(id)` names the legs of one. `MatrixOf` rebuilds a matrix from storage and checks what
  `BuildMatrix` guarantees (both required legs, each extreme built xor unsatisfiable, one forge, repo, source, artifact, policy,
  flag set, release defaults and dependencies, and release-defaults' values equal to its release defaults). An unsatisfiable extreme only comes from stored rows: `BuildMatrix` rejects one.

`QualifyMatrix(matrix, effective, results)` qualifies each distinct manifest once against the same results. The verdict is an error
if any leg is an error, else blocked if any leg is blocked or unsatisfiable, else pending if any is pending, else qualified. An unsatisfiable leg
(only from `MatrixOf`, on stored rows) is neither green nor pending: it blocks, even when every built leg is green or pending. `Failing` lists each failing configuration with the legs that share it. Reasons: `failing-exact-configuration`
(the exact manifest failed), `failing-configuration` (another did), `mixed-proposal-failed` (exact failed while all-on and all-off
are both built and qualified: the proposed mix is what breaks), `unsatisfiable-extreme` (blocks), `no-union-gates`. A matrix with no release-defaults or no exact manifest (a zero `Matrix`) is a `VerdictError` with `invalid-manifest`, never qualified (PIP-5).

## Envelope (FLG-3)
`Manifest.Envelope()` is `{format "lightsout.candidate.envelope/v1", id, canonical (std base64), provenance{forge, repo, source,
digest, builder, evidence}, digest}`; the digest is `sha256:` and the hex SHA-256 of `lightsout/candidate/envelope/v1` and the ID, the
canonical bytes and the six provenance fields, each preceded by its length as a uvarint. `Decode(Envelope)` returns
`ErrInvalidEnvelope` unless the format, the base64 (exactly what the encoder writes), the ID against the bytes, the strict decoding
of the canonical document (no unknown field, no trailing data, the right format, sorted and distinct lists), the re-sealing to the
same bytes, the provenance against the manifest (and builder and evidence as clean text) and the digest all hold. A provenance
change keeps the ID and changes the digest. The digest is **unkeyed**: it detects damage and a partial edit, not someone who can
rewrite the whole row (union.md, residuals).

## Encoders
Both the set digest and the canonical form use `json.Encoder` with HTML escaping off, so `<`, `>` and `&` appear literally and
cannot be confused with an escape. Object keys are sorted. Numbers are encoded as their source text (`1` and `1.0` differ), which
is deliberate and conservative. A variant's value digest is `sha256` of `lightsout/candidate/value/v1\n` and its JSON.

## Owned elsewhere
- The production `ArtifactVerifier`: the user chose the gate-of-record CI check output first, with GitHub attestations later as an
  opt-in (#89).
- Storage of manifests and trains, the P6 retry cap and the receipts: `internal/union` (WI-26, union.md).
- Cross-service dependencies and the overlap checks: PIP-10 (`internal/overlap`, WI-26a).
- FLG-3 `switches.Qualification.ManifestID` holds the exact manifest's `ID()`: `union.Service.SwitchQualification`.
- Multi-instance forge identity (GHES): `Forge` is a kind token today, and `Repo` is only unique within one instance.
