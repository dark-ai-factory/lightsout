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
candidate and orphan its results. WI-26 stores provenance beside the manifest in an integrity-checked envelope.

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

## Qualify
1. A zero manifest, a nil or conflicting policy, or a policy that differs from the pin is an **error**, never a verdict.
2. A malformed result (bad manifest reference, empty gate field, attempt below 1, empty, blank, long or control-character evidence)
   is an **error**: a forged or truncated record fails loudly, even beside valid passes.
3. A result for another manifest is counted as `Stale` and ignored.
4. No mandatory Union gate: blocked.
5. Per mandatory gate only results for the exact `GateRef` count. Results with the same check as a mandatory gate, from a gate the policy does not declare (mandatory or advisory), are
   `Foreign` and never satisfy it. Only the **newest attempt** is judged, and **a failure beats a pass in the same attempt**.
6. Any failing gate blocks; otherwise a gate with no pass is pending; otherwise qualified. Advisory gates never block.

This covers the exact proposed configuration only.

## Encoders
Both the set digest and the canonical form use `json.Encoder` with HTML escaping off, so `<`, `>` and `&` appear literally and
cannot be confused with an escape. Object keys are sorted. Numbers are encoded as their source text (`1` and `1.0` differ), which
is deliberate and conservative. A variant's value digest is `sha256` of `lightsout/candidate/value/v1\n` and its JSON.

## Owned elsewhere
- The production `ArtifactVerifier`: the user decides between GitHub artifact attestations and trusted CI check output.
- Storage, `Decode` and the provenance integrity envelope: WI-26.
- The PIP-5 matrix of other configurations and the P6 retry cap: WI-26.
- Cross-service dependencies: PIP-10.
- FLG-3 `switches.Qualification.ManifestID` holds `ID()`: WI-26.
- Multi-instance forge identity (GHES): `Forge` is a kind token today, and `Repo` is only unique within one instance.
