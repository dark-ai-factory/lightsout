// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switches

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

const flagsPath = "src/flagd/flags.flagd.json"

func digestOf(t *testing.T, files map[string]string) string {
	t.Helper()
	d, err := detectFiles(t, files).Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	return d
}

func offWith(extra string) string {
	return `{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off"` + extra + `}`
}

func TestSetDigest_ZeroAndProblemSetsRefused(t *testing.T) { // PIP-14
	t.Parallel()
	if _, err := (Set{}).Digest(); !errors.Is(err, ErrUnusableSet) {
		t.Errorf("zero set: err = %v, want ErrUnusableSet", err)
	}
	set := detectFiles(t, map[string]string{flagsPath: flagdFile(map[string]string{"a": `{"state":"BOGUS","variants":{"on":true,"off":false},"defaultVariant":"off"}`})})
	if len(set.Problems) == 0 {
		t.Fatal("fixture has no problem")
	}
	if _, err := set.Digest(); !errors.Is(err, ErrUnusableSet) {
		t.Errorf("problem set: err = %v, want ErrUnusableSet", err)
	}
}

func TestSetDigest_DescriptionOnlyChangeKeepsDigest(t *testing.T) { // PIP-14
	t.Parallel()
	a := digestOf(t, map[string]string{flagsPath: flagdFile(map[string]string{"a": offWith(`,"description":"one"`)})})
	b := digestOf(t, map[string]string{flagsPath: flagdFile(map[string]string{"a": offWith(`,"description":"two"`)})})
	if a != b {
		t.Errorf("description change altered the digest: %s vs %s", a, b)
	}
}

func TestSetDigest_RuntimeChangesChangeDigest(t *testing.T) { // PIP-14
	t.Parallel()
	base := map[string]string{flagsPath: flagdFile(map[string]string{"a": offWith("")})}
	doc := func(flagBody, top string) map[string]string {
		return map[string]string{flagsPath: `{` + schema + top + `,"flags":{"a":` + flagBody + `}}`}
	}
	cases := []struct {
		name  string
		files map[string]string
		links map[string]string
		ents  []gittree.Entry
	}{
		{name: "state", files: map[string]string{flagsPath: flagdFile(map[string]string{"a": strings.Replace(offWith(""), "ENABLED", "DISABLED", 1)})}},
		{name: "default variant", files: map[string]string{flagsPath: flagdFile(map[string]string{"a": onFlag})}},
		{name: "variant value", files: map[string]string{flagsPath: flagdFile(map[string]string{"a": `{"state":"ENABLED","variants":{"on":true,"off":false,"x":true},"defaultVariant":"off"}`})}},
		{name: "targeting added", files: map[string]string{flagsPath: flagdFile(map[string]string{"a": offWith(`,"targeting":{"if":[true,"on","off"]}`)})}},
		{name: "targeting empty", files: map[string]string{flagsPath: flagdFile(map[string]string{"a": offWith(`,"targeting":{}`)})}},
		{name: "flag metadata", files: map[string]string{flagsPath: flagdFile(map[string]string{"a": offWith(`,"metadata":{"v":"1"}`)})}},
		{name: "evaluators", files: doc(offWith(""), `,"$evaluators":{"e":{"==":[1,1]}}`)},
		{name: "top-level metadata", files: doc(offWith(""), `,"metadata":{"v":"1"}`)},
		{name: "file moved", files: map[string]string{"src/flagd/other.flagd.json": base[flagsPath]}},
		{name: "new key", files: map[string]string{flagsPath: flagdFile(map[string]string{"a": offWith(""), "b": offWith("")})}},
		{name: "removed key", files: map[string]string{flagsPath: flagdFile(map[string]string{})}},
		{name: "new gitlink", files: base, ents: []gittree.Entry{gitlink("vendor/sub")}},
		{name: "symlink target", files: base, links: map[string]string{"link": "x"}},
		{name: "symlink other target", files: base, links: map[string]string{"link": "y"}},
	}
	digest := func(files, links map[string]string, ents []gittree.Entry) string {
		t.Helper()
		tree := mkTree(t, files, links)
		if len(ents) > 0 {
			all := []gittree.Entry{blob(flagsPath, files[flagsPath])}
			tree = mkEntries(t, append(all, ents...))
		}
		d, err := detectTree(t, tree).Digest()
		if err != nil {
			t.Fatalf("Digest: %v", err)
		}
		return d
	}
	baseDigest := digest(base, nil, nil)
	seen := map[string]string{baseDigest: "base"}
	for _, tc := range cases {
		d := digest(tc.files, tc.links, tc.ents)
		if prev, dup := seen[d]; dup {
			t.Errorf("%s: digest equals %s", tc.name, prev)
		}
		seen[d] = tc.name
	}
}

func TestSetDigest_NoHTMLEscaping(t *testing.T) { // PIP-14
	t.Parallel()
	set := detectFiles(t, map[string]string{flagsPath: flagdFile(map[string]string{"a": offWith(`,"targeting":{"if":[{"==":[{"var":"x"},"<a>&b"]},"on","off"]}`)})})
	b, err := set.digestBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("<a>&b")) {
		t.Errorf("pre-hash bytes escape HTML: %s", b)
	}
	if !bytes.HasPrefix(b, []byte("lightsout/switches/set/v1\n")) {
		t.Errorf("missing domain prefix: %.40s", b)
	}
}

func TestSetDigest_ObjectKeyOrderStable(t *testing.T) { // PIP-14
	t.Parallel()
	obj := func(v string) map[string]string {
		return map[string]string{flagsPath: flagdFile(map[string]string{"a": `{"state":"ENABLED","variants":{"x":` + v + `,"y":{"b":2,"a":1}},"defaultVariant":"x"}`})}
	}
	a := digestOf(t, obj(`{"a":1,"b":2}`))
	b := digestOf(t, obj(`{"b":2,"a":1}`))
	if a != b {
		t.Errorf("key order changed the digest: %s vs %s", a, b)
	}
}

func TestSetDigest_NumbersAreLexical(t *testing.T) { // PIP-14
	t.Parallel()
	num := func(v string) map[string]string {
		return map[string]string{flagsPath: flagdFile(map[string]string{"a": `{"state":"ENABLED","variants":{"x":` + v + `},"defaultVariant":"x"}`})}
	}
	if digestOf(t, num("1")) == digestOf(t, num("1.0")) {
		t.Error("1 and 1.0 share a digest; numbers are documented as lexical")
	}
}

// collisionFiles builds a tree where an embedded source and a real file share the path "cm.json#/b.json".
// embedded defines f1 with evaluator embEval; real defines f2 with evaluator realEval.
func collisionFiles(embEval, realEval string) map[string]string {
	emb := `{` + schema + `,"$evaluators":{"e":` + embEval + `},"flags":{"f1":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off","targeting":{"$ref":"e"}}}}`
	embJSON, err := json.Marshal(emb)
	if err != nil {
		panic(err)
	}
	file := `{` + schema + `,"$evaluators":{"e":` + realEval + `},"flags":{"f2":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off","targeting":{"$ref":"e"}}}}`
	return map[string]string{"cm.json": `{"b.json":` + string(embJSON) + `}`, "cm.json#/b.json": file}
}

func TestSetDigest_EmbeddedPathCollision(t *testing.T) { // PIP-14
	t.Parallel()
	const a, b = `{"==":[1,1]}`, `{"==":[2,2]}`
	set := detectFiles(t, collisionFiles(a, a))
	if len(set.Problems) != 0 || len(set.Switches) != 2 {
		t.Fatalf("fixture is not two switches: keys %v problems %+v", set.Keys(), set.Problems)
	}
	if got := set.Switches["f1"].Definitions[0].Path; got != "cm.json#/b.json" {
		t.Fatalf("embedded path = %q", got)
	}
	base := digestOf(t, collisionFiles(a, a))
	if got := digestOf(t, collisionFiles(a, b)); got == base {
		t.Error("changing the real file's evaluator left the digest unchanged")
	}
	if got := digestOf(t, collisionFiles(b, a)); got == base {
		t.Error("changing the embedded source's evaluator left the digest unchanged")
	}
	if digestOf(t, collisionFiles(a, b)) == digestOf(t, collisionFiles(b, a)) {
		t.Error("swapping the two sources' evaluators left the digest unchanged")
	}
}

func TestSetDigest_Golden(t *testing.T) { // PIP-14
	t.Parallel()
	data, err := os.ReadFile("testdata/otel-fc7f2a68dcf9/src/flagd/demo.flagd.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := detectFiles(t, map[string]string{"src/flagd/demo.flagd.json": string(data)}).Digest()
	if err != nil {
		t.Fatal(err)
	}
	const golden = "testdata/otel.setdigest.golden"
	if *update {
		if err = os.WriteFile(golden, []byte(got+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(strings.TrimSuffix(string(want), "\n"), got); diff != "" {
		t.Errorf("digest differs from %s (-want +got):\n%s", golden, diff)
	}
}

func TestSetDigest_PreimageLinearInInput(t *testing.T) { // PIP-14, SEC-1
	t.Parallel()
	flags := make(map[string]string, 1000)
	for i := range 1000 {
		flags[fmt.Sprintf("f%04d", i)] = offFlag
	}
	body := flagdFile(flags)
	input := strings.Replace(body, `,"flags"`, `,"metadata":{"big":"`+strings.Repeat("m", 100_000)+`"},"flags"`, 1)
	set := detectFiles(t, map[string]string{flagsPath: input})
	b, err := set.digestBytes()
	if err != nil {
		t.Fatal(err)
	}
	if limit := 2*len(input) + 64<<10; len(b) >= limit {
		t.Errorf("preimage is %d bytes for a %d byte input, want < %d", len(b), len(input), limit)
	}
}

func TestSetDigest_OpaqueInvalidBytesDistinct(t *testing.T) { // PIP-14
	t.Parallel()
	digest := func(target string) string {
		t.Helper()
		tree := mkTree(t, map[string]string{flagsPath: flagdFile(map[string]string{"a": offFlag})}, map[string]string{"link": target})
		d, err := detectTree(t, tree).Digest()
		if err != nil {
			t.Fatalf("Digest: %v", err)
		}
		return d
	}
	if digest("\x80") == digest("\x81") {
		t.Error("opaque targets differing only in invalid bytes share a digest")
	}
}
