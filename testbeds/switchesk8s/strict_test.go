// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// buildTools builds the helper and a copy of the CLI (the engine re-executes it for the main and strict columns).
func buildTools(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Self: filepath.Join(dir, "switches-k8s"), Helper: filepath.Join(dir, "helper"), Caps: DefaultCaps()}
	for out, pkg := range map[string]string{cfg.Self: "./cmd/switches-k8s", cfg.Helper: "./cmd/switches-k8s-helper"} {
		cmd := exec.CommandContext(t.Context(), "go", "build", "-o", out, pkg)
		cmd.Dir = root
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, b)
		}
	}
	return cfg
}

// TestSampleSet runs the engine over the built-in samples. It asserts only what is not a decision: the positive
// control is stopped by every option, the all-off file passes (a) and (b), and nothing crashes.
func TestSampleSet(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the capped runner needs /bin/sh")
	}
	cfg := buildTools(t)
	samples, err := BuiltinSamples()
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) < 50 {
		t.Fatalf("only %d samples", len(samples))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	rows := Evaluate(ctx, cfg, samples)
	sum := Summarise(rows)
	byName := map[string]Row{}
	for _, r := range rows {
		byName[r.Sample.Name] = r
		for i, v := range r.Verdicts() {
			if v.Kind == "" {
				t.Errorf("%s: option %d returned no verdict", r.Sample.Name, i)
			}
			if v.CapHit == "crash" {
				t.Errorf("%s: option %d crashed: %s", r.Sample.Name, i, v.Label)
			}
		}
	}
	t.Run("positive control is stopped by every option", func(t *testing.T) {
		r, ok := byName["featureflag-new-default-on.yaml"]
		if !ok {
			t.Fatal("sample missing")
		}
		for i, v := range r.Verdicts() {
			if !v.Kind.Caught() {
				t.Errorf("option %s passed the positive control: %s", OptionNames()[i], v.Cell())
			}
		}
	})
	t.Run("all-off file passes (a) and (b)", func(t *testing.T) {
		r, ok := byName["featureflag-all-off.yaml"]
		if !ok {
			t.Fatal("sample missing")
		}
		if r.Real.Kind != Pass {
			t.Errorf("(a): %s", r.Real.Cell())
		}
		if r.Strict.Kind != Pass {
			t.Errorf("(b): %s", r.Strict.Cell())
		}
	})
	t.Run("summary is consistent", func(t *testing.T) {
		if sum.LiveBypass == 0 || sum.Realistic == 0 || sum.DoSFiles == 0 {
			t.Errorf("an empty category: %+v", sum)
		}
		for i, o := range sum.Opts {
			if o.Caught+o.Missed != sum.LiveBypass {
				t.Errorf("option %d: caught %d + missed %d != %d", i, o.Caught, o.Missed, sum.LiveBypass)
			}
		}
	})
}

// TestStrictRules checks that each rule of the subset fires on a minimal input, and that a clean file passes.
func TestStrictRules(t *testing.T) {
	t.Parallel()
	const hdr = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"
	tests := []struct {
		name string
		data string
		rule string // empty: accepted
	}{
		{"clean", hdr + "data:\n  a: b\n", ""},
		{"quoted on/off keys", hdr + "data:\n  \"on\": \"yes\"\n  'off': 'no'\n", ""},
		{"crlf", "a: b\r\nc: d\r\n", ""},
		{"anchor", hdr + "data: &a\n  k: v\n", "anchor-alias"},
		{"alias", hdr + "data:\n  k: &a v\n  l: *a\n", "anchor-alias"},
		{"merge", hdr + "data:\n  <<: {a: b}\n", "merge-key"},
		{"quoted merge", hdr + "data:\n  \"<<\": {a: b}\n", "merge-key"},
		{"tag", hdr + "data:\n  k: !!str v\n", "explicit-tag"},
		{"block key", hdr + "data:\n  ? >-\n    k\n  : v\n", "complex-key"},
		{"bool key", hdr + "data:\n  true: v\n", "key-not-string"},
		{"empty key", hdr + "data:\n  ? \n  : v\n", "key-not-string"},
		{"duplicate", hdr + "data:\n  k: a\n  k: b\n", "duplicate-key"},
		{"yes", hdr + "spec:\n  hostNetwork: yes\n", "yaml11-word"},
		{"on key", hdr + "data:\n  on: v\n", "yaml11-word"},
		{"octal", hdr + "data:\n  mode: 0755\n", "number-form"},
		{"sexagesimal", hdr + "data:\n  t: 1:30\n", "number-form"},
		{"exponent", hdr + "data:\n  t: 1e3\n", "number-form"},
		{"nan", hdr + "data:\n  t: .nan\n", "number-form"},
		{"timestamp", hdr + "data:\n  d: 2001-12-14\n", "number-form"},
		{"folded plain", hdr + "data:\n  k: a\n    b\n", "folded-scalar"},
		{"folded double", hdr + "data:\n  k: \"a\n    b\"\n", "folded-scalar"},
		{"nel byte", hdr + "data:\n  k: \"a\u0085b\"\n", "control-char"},
		{"nel escape", hdr + "data:\n  k: \"a\\Nb\"\n", "control-char"},
		{"bom", "\xef\xbb\xbf" + hdr, "encoding"},
		{"directive", "%YAML 1.1\n---\n" + hdr, "directive"},
		{"syntax", "a: [\n", "yaml-syntax"},
		{"root sequence", "- a\n- b\n", "root-not-mapping"},
		{"embedded duplicate", hdr + "data:\n  f.flagd.json: '{\"flags\":{\"a\":{}},\"flags\":{}}'\n", "flags-shape"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, vs, _ := Analyse([]byte(tt.data))
			switch {
			case tt.rule == "" && len(vs) > 0:
				t.Errorf("refused: %v", vs)
			case tt.rule != "":
				found := false
				for _, v := range vs {
					found = found || v.Rule == tt.rule
				}
				if !found {
					t.Errorf("rule %s did not fire; got %v", tt.rule, vs)
				}
			}
		})
	}
}

func TestMain(m *testing.M) {
	_ = os.Setenv("GOFLAGS", "-mod=mod")
	os.Exit(m.Run())
}
