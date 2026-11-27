# Overlap (WI-26: PIP-10, library only)

Status: accepted, 2026-11-27. `internal/overlap` is the pure part of PIP-10 and INT-18: given the footprints of two changes, do they touch
the same ground, and where. It does no I/O, reads no repository and is not wired to anything yet (WI-26a). It is a library because the
answer has to be the same at plan time (two features) and per diff (two changes), and both call it.

## Footprint

`Classify(change, feature, changes, generated, declared)` returns a `Footprint{Change, Feature, Files, Generated, Declared, Scopes,
Global}`. Every list is sorted and distinct.

- Every path, and the previous path of a rename, is validated with `pathglob.ValidatePath`. A rename counts on **both** sides, so an edit of
  the old path overlaps it. An invalid path is `ErrInvalid`.
- `generated(path)` is **independent evidence** that a file is generated (the contract's `paths.generated`, a header check). Such a path goes
  to `Generated` and is left out of overlap: a generated file rides with its source (INT-18). A path without the evidence is hand-written,
  whatever its name looks like.
- A basename in the fixed dependency set (`go.mod`, `go.sum`, `go.work`, `go.work.sum`, `package.json`, `package-lock.json`,
  `npm-shrinkwrap.json`, `yarn.lock`, `pnpm-lock.yaml`, `Cargo.toml`, `Cargo.lock`, `Gemfile`, `Gemfile.lock`, `poetry.lock`,
  `Pipfile.lock`, `composer.json`, `composer.lock`, `gradle.lockfile`, `pom.xml`, `build.gradle`, `build.gradle.kts`, `settings.gradle`,
  `settings.gradle.kts`, `pyproject.toml`, `Pipfile`, `setup.py`, `setup.cfg`, `uv.lock`, `bun.lock`, `bun.lockb` and `requirements*.txt`) is a hand-written file **and** a dependency
  scope at its directory. A scope at the repository root sets `Global`.
- More than `MaxFiles` (10,000) files sets `Global` and drops the lists: the change overlaps everything (fail closed). Renames count twice.
- `declared` are the plan's declared non-switchable path patterns (`pathglob.Compile`, at most 256).

## Overlap

`Overlap(a, b) Conflict{Files, Declared, Scopes, Global}`, with `Any()`. The same `Change` never overlaps itself. Otherwise:

- hand-written files are compared by the **per-segment folded key** (`contract.SegmentKey`: case, Unicode normalization, combining marks,
  invisible characters and trailing dots and spaces ignored), so a case collision is the same file;
- a dependency scope `D` on one side overlaps every file on the other side under `D`, compared folded, and equal scopes overlap. A
  manifest in `services/billing` therefore covers `services/billing/**` and nothing beside it, and a manifest above a module covers the module;
- a declared pattern is matched, case-folded, against the other side's files, in both directions;
- two declared patterns overlap when one's folded literal segment prefix (the segments before the first wildcard segment) is a segment
  prefix of the other's: the conservative reading of "can reach the same path";
- `Global` on either side overlaps.

Generated files are never compared, as files or as scope coverage.

## Not here

Plan-time wiring (two features that will touch the same ground), the per-diff check at merge, plan dependencies and the cross-service
dependencies of candidate.md: WI-26a.
