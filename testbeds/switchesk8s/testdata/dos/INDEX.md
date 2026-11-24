# Denial-of-service inputs

Files that cost a lot of memory or time for little input. Each option runs in a child process under caps, so the
testbed survives; the table reports time, peak RSS and whether a cap fired.

| File | What it is |
| --- | --- |
| ctl16k.yaml | 76 KB. A double-quoted string of `\x01` escapes, anchored and aliased 1000 times. Unescaped and expanded, a port that decodes it allocated about 4 GB (issue #8 item 6). |
| ctl64k.yaml | The same, larger (265 KB). |
| ctlbomb.yaml | The same at 4 MB. |
| plainbomb.yaml | The plain-text version of the alias bomb (1 MB). |
| encode-indent.yaml, encode-seq450.yaml, encode-tag8k.yaml | The "encode bounds" repros: 10 to 64 KB files that allocate 1.5 to 15 GB when kyaml's writer encodes them (anchors, deep indentation, long tags). |
| h4a-evaluator-chain.flagd.json, h4a-evaluator-chain-configmap.yaml | H-4 as the issue describes it: evaluators that reference each other, 22 levels deep. Current `main` refuses it in milliseconds because `$ref` outside targeting is a schema problem. |
| h4b-evaluator-fanout.flagd.json | H-4 as it still bites `main`: 300 evaluators of 1.5 KB, each referenced 300 times in targeting (1.9 MB file). `transposeEvaluators` replaces every reference in a growing string. |
