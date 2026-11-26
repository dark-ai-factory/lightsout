// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
)

var update = flag.Bool("update", false, "rewrite testdata/bom.golden")

func verified(t *testing.T, b deploymenttest.Bundle) *deployment.Verified {
	t.Helper()
	out := verifyBundle(t, b)
	if out.Verified == nil {
		t.Fatalf("not verified:\n%s", joinProblems(out.Problems))
	}
	return out.Verified
}

func mustBOM(t *testing.T, v *deployment.Verified, version string) deployment.BOM {
	t.Helper()
	bom, err := v.BOM(version)
	if err != nil {
		t.Fatalf("BOM: %v", err)
	}
	return bom
}

func TestBOM_Golden(t *testing.T) { // NFR-8
	t.Parallel()
	got := mustBOM(t, verified(t, newBundle(t)), "devel").Marshal()
	if bytes.Contains(got, []byte(`<`)) || bytes.Contains(got, []byte(`&`)) {
		t.Error("the BOM escapes HTML characters")
	}
	if !bytes.HasSuffix(got, []byte("}\n")) || bytes.HasSuffix(got, []byte("\n\n")) {
		t.Error("the BOM must end with exactly one newline")
	}
	if bytes.Count(got, []byte("\n")) != 1 {
		t.Error("the BOM must be one compact line")
	}
	path := filepath.Join("testdata", "bom.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/deployment -run BOM_Golden -update)", err)
	}
	if diff := cmp.Diff(string(want), string(got)); diff != "" {
		t.Errorf("BOM differs from the golden file (-want +got):\n%s", diff)
	}
}

func TestBOM_Deterministic(t *testing.T) { // NFR-8
	t.Parallel()
	a := mustBOM(t, verified(t, newBundle(t)), "1.2.3")
	b := mustBOM(t, verified(t, newBundle(t)), "1.2.3")
	if a.Digest() != b.Digest() || !bytes.Equal(a.Marshal(), b.Marshal()) {
		t.Error("two builds of the same inputs differ")
	}
}

func TestBOM_RequiresInstallRevision(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t)
	cfg, err := install.Parse(b.InstallYAML) // no revision
	if err != nil {
		t.Fatal(err)
	}
	m, q := b.Open(t)
	out, err := deployment.Verify(t.Context(), cfg, m, q)
	if err != nil || out.Verified == nil {
		t.Fatalf("Verify = %v, %v", err, out.Problems)
	}
	if _, err := out.Verified.BOM("devel"); err == nil || !strings.Contains(err.Error(), install.ErrNoRevision.Error()) {
		t.Errorf("err = %v, want ErrNoRevision", err)
	}
}

func TestBOM_RejectsBadFactoryVersion(t *testing.T) { // NFR-8
	t.Parallel()
	v := verified(t, newBundle(t))
	for _, bad := range []string{"", "1.0\n", "-1", "a b", strings.Repeat("a", 129), "1.0\x00"} {
		if _, err := v.BOM(bad); err == nil {
			t.Errorf("BOM(%q) succeeded", bad)
		}
	}
	for _, ok := range []string{"devel", "1.2.3", "v1.2.3-rc.1+build.5"} {
		if _, err := v.BOM(ok); err != nil {
			t.Errorf("BOM(%q) = %v", ok, err)
		}
	}
}

func TestBOM_CoversEveryComponentAndRole(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t)
	got := mustBOM(t, verified(t, b), "devel").Marshal()
	var doc struct {
		Installation       string `json:"installation"`
		InstallRevision    string `json:"installRevision"`
		InstallConfig      string `json:"installConfig"`
		DeploymentManifest string `json:"deploymentManifest"`
		Mode               string `json:"mode"`
		Components         []struct {
			Kind   string `json:"kind"`
			Name   string `json:"name"`
			Digest string `json:"digest"`
		} `json:"components"`
		Roles []struct {
			Role          string `json:"role"`
			TupleDigest   string `json:"tupleDigest"`
			Qualification struct {
				Record string `json:"record"`
			} `json:"qualification"`
		} `json:"roles"`
	}
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.InstallRevision != deploymenttest.Revision || doc.InstallConfig != b.Config.Digest() || doc.DeploymentManifest != b.ManifestDigest || doc.Mode != "disconnected" || doc.Installation != "inst-1" {
		t.Errorf("header = %+v", doc)
	}
	if want := len(b.Manifest.Components()); len(doc.Components) != want {
		t.Errorf("%d components, want %d", len(doc.Components), want)
	}
	roles := b.Config.Roles()
	if len(doc.Roles) != len(roles) {
		t.Fatalf("%d roles, want %d", len(doc.Roles), len(roles))
	}
	for i, name := range roles {
		r, _ := b.Config.Role(name)
		if doc.Roles[i].Role != name || doc.Roles[i].TupleDigest != r.TupleDigest() || doc.Roles[i].Qualification.Record != r.Qualification {
			t.Errorf("role %d = %+v, want %s", i, doc.Roles[i], name)
		}
	}
}

func TestBOM_DigestChangesWithEachInput(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t)
	base := mustBOM(t, verified(t, b), "devel").Digest()
	m, q := b.Open(t)
	verifyCfg := func(t *testing.T, cfg *install.Config) *deployment.Verified {
		t.Helper()
		out, err := deployment.Verify(t.Context(), cfg, m, q)
		if err != nil || out.Verified == nil {
			t.Fatalf("Verify = %v, %v", err, out.Problems)
		}
		return out.Verified
	}
	variants := map[string]func(t *testing.T) string{
		"revision": func(t *testing.T) string {
			t.Helper()
			cfg, err := b.Config.WithRevision(strings.Repeat("d", 40))
			if err != nil {
				t.Fatal(err)
			}
			return mustBOM(t, verifyCfg(t, cfg), "devel").Digest()
		},
		"install config bytes": func(t *testing.T) string {
			t.Helper()
			cfg, err := install.Parse(append(bytes.Clone(b.InstallYAML), []byte("# note\n")...))
			if err != nil {
				t.Fatal(err)
			}
			if cfg, err = cfg.WithRevision(deploymenttest.Revision); err != nil {
				t.Fatal(err)
			}
			return mustBOM(t, verifyCfg(t, cfg), "devel").Digest()
		},
		"factory version": func(t *testing.T) string {
			t.Helper()
			return mustBOM(t, verified(t, b), "1.0.0").Digest()
		},
		"component": func(t *testing.T) string {
			t.Helper()
			f := componentOf(t, b.Manifest, deployment.KindTestFixture)
			// An extra entry that reuses a blob already in the mirror.
			other := newBundle(t, deploymenttest.MutateManifest(func(s string) string {
				return editLines(s, `"kind":"test-fixture"`, func(l string) string {
					return l + "\n" + strings.Replace(l, `"name":"`+f.Name+`"`, `"name":"fixtures-2"`, 1)
				})
			}))
			return mustBOM(t, verified(t, other), "devel").Digest()
		},
		"qualification record": func(t *testing.T) string {
			t.Helper()
			coder, _ := b.Config.Role("coder")
			rec := installtest.NewSigner("q1", "fixture").Record(coder.TupleDigest(), install.ResultPass)
			rec.Evidence = []string{hexd("1")}
			rec = installtest.NewSigner("q1", "fixture").Sign(rec)
			data, digest := installtest.Encode(rec)
			overwriteBlob(t, b.Dir, digest, data)
			cfg, err := install.Parse([]byte(strings.Replace(string(b.InstallYAML), coder.Qualification, digest, 1)))
			if err != nil {
				t.Fatal(err)
			}
			if cfg, err = cfg.WithRevision(deploymenttest.Revision); err != nil {
				t.Fatal(err)
			}
			return mustBOM(t, verifyCfg(t, cfg), "devel").Digest()
		},
	}
	for name, f := range variants {
		if got := f(t); got == base {
			t.Errorf("changing the %s did not change the BOM digest", name)
		}
	}
}
