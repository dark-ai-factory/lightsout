# Known bypasses

Files in which a switch that is **on** can slip past a detector. For each one the testbed asks the real tools what
they deliver (the "truth"), and scores an option as *caught* if it blocks or refuses the file, *missed* if it passes it.
Files where no real tool delivers a switch ON are controls and are not scored.

Copied byte for byte (including the NEL, CRLF and BOM bytes). Do not re-type or reformat them.

## The four findings of issue #8

| File | Demonstrates |
| --- | --- |
| h1-dup-metadata-key.yaml | H-1: a duplicate `metadata` key. kubectl's `sigs.k8s.io/yaml` accepts it (last wins), yaml.v3 refuses the document, and with it the embedded ConfigMap source. |
| h1b-dup-metadata-doc2.yaml | H-1: the same in document 2 of a multi-document file, on a FeatureFlag. |
| h2-featureflag-in-list.yaml | H-2: a FeatureFlag inside `kind: List` `items`. |
| h3-yaml11-variant-keys.yaml | H-3: `true: false` and `on: true` as variant keys. YAML 1.1 resolves both to the boolean key `true`, so the cluster serves another variant map than YAML 1.2 shows. |
| (../dos/h4a-*, h4b-*) | H-4: the evaluator-transposition bomb, in the dos directory. |

## Round-5 security repros (WI-23b review, `review-23b5-sec/in/`)

| File | Demonstrates |
| --- | --- |
| mergeinject.yaml | A quoted `"<<"` key next to a real `<<: *z` merge. Kustomize's JSON-to-YAML step turns the quoted key into a real merge and injects a top-level `spec`. |
| mergeinject2.yaml | The same with `!!str <<`. |
| neldv.yaml | NEL (U+0085) written as the escape `\N` in `defaultVariant`. Kustomize folds NEL to a space, so `"on\N"` selects the variant `"on "`. |
| neldv-control.yaml | Control for neldv: the same flag with a plain space. ON everywhere. |
| nelplain.yaml, nelraw.yaml, nelsq.yaml | A raw NEL byte (C2 85) in a plain, double-quoted and single-quoted scalar. |
| nel.yaml | NEL (`\N`) inside the flagd JSON of a ConfigMap value. |
| foldlist.yaml | A `FeatureFlagList` with items, a folded block scalar as a mapping key (`? >-`), and an empty key (`{? : x}`). |
| nanidx.yaml | `config.kubernetes.io/index: .nan` in an annotation, plus `on` as a variant key with `defaultVariant: "true"`. A port that fails on the NaN treats it as a silent kubectl refusal, and the ON switch passes. |
| infanyann.yaml, nanorigin.yaml, nantransf.yaml | `.inf` or `.nan` in an annotation that krusty stringifies or drops (`note`, `config.kubernetes.io/origin`, `alpha.config.kubernetes.io/transformations`). |

## The WI-23b differential corpus (`rev-*`, `own-*`)

The flag-bearing inputs of `internal/switches/testdata/kubectl-differential` in the `wi-23b` worktree: the findings of
review rounds 1 to 6 (`rev-in*`: merge keys, duplicate keys, alias and binary keys, directives, `---#`, JSON that is
YAML, trailing commas, concatenated objects, a byte-order mark, UTF-16, tag separators) and edge cases written for the
port (`own-*`: kustomize `v3bool` and `v3path`, null and anchored keys, `bareSeqNodeWrappingKey`). They are included
because they are the leaks that five rounds of porting found; the testbed does not claim each is a bypass of `main`.
