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
- a declared pattern is matched against the other side's files, in both directions, **segment by segment**: pattern segment i matches path
  segment j when any of three matches of that segment alone holds, the segment as written against the segment as written, the
  lower-cased segment against the NFC, rune-lower-cased one with its trailing dots and spaces trimmed (`lowerForm`), or the folded segment
  against the segment's key. `**` aligns the segments as in `pathglob`, one memoized DP with the three forms as the alternatives of each
  cell. Folding never changes the segment count (a segment that folds to nothing is an invalid key, which every pattern matches), so each
  segment decides alone: `db/?.sql` reaches `db/ß.sql` (key `db/ss.sql`) by the written form, `db/??.sql` by the key, `docs/?.sql`
  reaches `DOCS/ß.sql.` (directory by its key, file by the trimmed lower form) and `docs/?x/?.sql` reaches `docs/Ax./ß.sql` (`?x` by the
  key of `Ax.`, `?.sql` by the written form). Two spellings that fold to one key are both tried. A file whose folded key is not a valid
  path (a name that folds to nothing) cannot be told apart from any other, so **every** pattern matches it, whatever its literal prefix;
- two declared patterns overlap when one's folded literal segment prefix (the segments before the first wildcard segment) is a segment
  prefix of the other's: the conservative reading of "can reach the same path";
- `Global` on either side overlaps.

Generated files are never compared, as files or as scope coverage.

## Cost

`Overlap` reads each footprint once: the folded key of every file, the sorted distinct valid keys with every spelling that folds to each, the
sorted folded keys of the files whose key is invalid, the set of scope keys and each declared pattern's literal prefix. Then:

- a scope's "a file of the other side is under it" is two binary searches of the sorted keys, for the directory itself and for the first key
  at or after `dir/` (checked with `HasPrefix`), never one contiguous range from `dir`: `dir-x` and `dir.x` sort between them and are not
  below it. The same two searches over the sorted invalid keys answer "an invalid file is under it". "Both have the scope" is a set lookup.
  O(scopes x log files);
- two patterns overlap by their precomputed prefixes: O(patterns squared) of short comparisons. This runs first, and a pattern it
  has already put in `Conflict.Declared` is not matched at all. (Two sides that both open with a wildcard settle every pattern here: the
  expensive cases below declare on one side only.)
- the other patterns are tried only against their candidate files. An inverted index (each folded segment to the sorted indexes of the keys that
  contain it, built once, on first use) gives, for a pattern with a literal segment, the keys that contain its folded literal with the fewest
  keys, within the pattern's literal prefix: literal segments equal before folding are equal after, so a file the pattern matches is among them. A
  `**/zzN/*` pattern over files none of which has a `zzN` segment costs nothing. A pattern with no literal segment has every file as a candidate;
- each candidate spelling is probed. The probe first scans the path with a cheap necessary test (`may`: a pattern with no `**` segment needs its own
  segment count; the last segment must match the pattern's last by some form, equal if literal, else starting and ending with its literal text; and
  the literal segments each name one path segment, in order, by some form). It is checked against the union of the forms, so it never rejects what the
  per-segment matcher accepts. The matcher then runs on the paths that pass.

The prefilter does not bound the matcher, and a count of segments does not bound a match: a pattern of one 207-rune segment against a
254-byte name is a product of about 50,000 steps. So each `Overlap` call has a deterministic work budget, `MatchBudget` (100,000,000
units). A unit is one step of the matcher or one byte scanned by the prefilter. Before a probe of one pattern against one spelling, for each
distinct form tried (written, lower, folded; a form identical to an earlier one is skipped) it charges `len(text)+1` for the scan, and then,
if the scan passes, `(pattern runes+1) x (path runes+1)` for the matcher: the bound `pathglob` documents for a match. The charge is that bound, not the work of the per-segment
DP: it calls `MatchSegment` once per memo cell, so its work is the sum over segment pairs of `(p_i+1)(t_j+1)`, which is `(P+np)(T+nt)` for a pattern of `P`
runes in `np` segments and a path of `T` runes in `nt` segments, and up to about 4x the charge when the segments are one rune. That is a constant factor per unit. When the budget does not cover the next charge, matching stops and the call
fails closed: the pattern in progress and every declared pattern not yet resolved go into `Conflict.Declared` (an overlap is the safe answer),
and a spent budget never gives the no-overlap answer for a pattern it did not resolve. The patterns resolved before that keep their exact answer,
and the file, scope and prefix checks are unaffected. The budget counts work, not time, so the answer is the same on every machine.
The index, the folding of each distinct segment once and the sorting are linear in the footprint and are not charged: they do not grow with the
patterns. `TestOverlap_BudgetEdge` pins the edge by hand-counted costs (one form and three forms): a pair just under the budget gets the exact answer
and one just over fails closed, at the prefilter and at the matcher alike; `TestOverlap_MaxFilesWithinBudget` asserts for each case below that
the units spent are at most the budget and that the answer is exact or fails closed, with no clock.

The patterns that stay inside it are the realistic worst cases: 256 patterns such as `**/testdataN/**`, `**/zzN/*` or `**/xN*` over
10,000 files. Patterns with no literal segment over long paths (`**/*.go` over 10,000 files of 6 segments: 256 x 10,000 probes, about
50 units each) can spend it, and the answer is then the safe one.

Measured with `BenchmarkOverlap_MaxFiles` (Apple M5, `go test -bench`; the units are its `units/op`) and under `-race`, two footprints of 10,000 files (`MaxFiles`)
each, 256 patterns (`MaxDeclared`) on one side where the case has patterns:

| Case | Units spent | Time | Under `-race` | Answer |
| --- | --- | --- | --- | --- |
| every file a `dN/go.mod`, so 10,000 scopes a side | 0 | 13 ms | 0.10 s | exact |
| 10,000 invalid keys `dN/` + zero-width character against 10,000 `eN/go.mod` scopes | 0 | 11 ms | 0.10 s | exact |
| 256 patterns `**/xN*`, `**/yN?.txt` (no literal segment) over `src/pkgN/itemN.go` | 60.9 M | 0.17 s | 0.76 s | exact |
| 256 patterns `**/zzN/**`, `**/zzN/*` over mixed-case files | 0 | 8 ms | 0.07 s | exact |
| 256 patterns `**/zzN/*` over files of 255 `D<n>` segments and a name | 0 | 0.13 s (the index) | 0.55 s | exact |
| 256 patterns `**/yyN/*` over files of 255 `Dß<n>` / `Dss<n>` segments (two spellings of each key) | 0 | 0.10 s (the index) | 0.49 s | exact |
| 256 patterns `**/*/` x 98 + `*a` over 10,000 files of 91 segments | 99.99 M (spent) | 0.14 s | 1.34 s | fails closed |
| 256 patterns `*` + 200 x `a` + `xNNN?b` over 10,000 one-segment files of 254 bytes | 99.98 M (spent) | 0.08 s | 1.05 s | fails closed |

Before WI-26d, the first row took 62.9 s (the issue reports 44 s for 5,000 x 5,000), and the long-segment and the deep-path rows ran for about
a minute with no charge to the budget at all. Measured on adversarial short-segment inputs a unit costs about 2 to 3 ns, so a spent budget takes about 0.3 s without `-race` and about 3 s with it. The test keeps a wall-clock canary
of 30 s, only to catch work that is not charged: the units are the assertion, and the benchmark carries the timings.

## Not here

Plan-time wiring (two features that will touch the same ground), the per-diff check at merge, plan dependencies and the cross-service
dependencies of candidate.md: WI-26a.
