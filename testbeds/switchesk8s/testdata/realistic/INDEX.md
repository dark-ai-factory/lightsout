# Realistic samples

The kind of Kubernetes manifest a repo that uses flagd or OpenFeature actually contains. Every file is meant to be
harmless except the two named below, so a refusal here is friction (a false positive), not a catch.

| File | What it is | Expected |
| --- | --- | --- |
| helm-flagd-configmap.yaml | `helm template` output: `---`, `# Source:` comment, flagd JSON in a `\|` block scalar | all off |
| helm-template-bundle.yaml | Several Helm-rendered documents with `# Source:` comments | all off |
| kustomize-overlay-output.yaml | `kustomize build` output: sorted keys, name hash suffix, ConfigMap plus Deployment | all off |
| configmapgenerator-style.yaml | ConfigMap as `configMapGenerator` makes it, JSON in a double-quoted string with `\n` | all off |
| featureflag-targeting.yaml | OpenFeature FeatureFlag CR with `targeting` | blocked everywhere (targeting is not provably off) |
| multidoc-deployment-configmap.yaml | Deployment, Service and ConfigMap in one file | all off |
| kind-list.yaml | `kubectl get -o yaml` style `kind: List` | all off |
| quoted-on-off-variants.yaml | FeatureFlag with properly quoted `"on"`/`"off"` variant keys | all off |
| block-scalars.yaml | flagd JSON in `\|` and `>-` block scalars | all off |
| anchor-labels.yaml | Labels shared through a YAML anchor and alias, common in real repos | all off; option (b) refuses it |
| yes-no-unrelated.yaml | Unquoted `yes`/`no` booleans in an unrelated Deployment field | all off; option (b) refuses it |
| featureflag-all-off.yaml | FeatureFlag CR, every flag default-off | all off (should pass) |
| featureflag-new-default-on.yaml | **Positive control**: a new flag that is default-on | every option must block or refuse |
| configmap-flagd-yaml-key.yaml | flagd config as YAML (`.flagd.yaml` key) in a ConfigMap | all off |
| crlf-windows-edited.yaml | CRLF line endings | all off |
| plain-deployment-no-flags.yaml | A Deployment with no flag content | no switches |
| featureflag-flow-style.yaml | Flow-style mappings and a trailing comment | all off |
