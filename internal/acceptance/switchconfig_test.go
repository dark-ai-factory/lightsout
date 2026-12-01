// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/acceptance"
)

func validSwitchConfig() acceptance.SwitchConfig {
	return acceptance.SwitchConfig{
		V: acceptance.SwitchConfigVersion, SHA: strings.Repeat("a", 40), FlagSet: "sha256:" + strings.Repeat("d", 64),
		Feature: "checkout-v2", Overrides: []acceptance.Override{{Key: "checkout-v2", Variant: "on"}},
	}
}

// The literals below were computed once, outside the test, and are not recomputed here: a change to the field order,
// the domain or the encoding must fail this test, not follow it.
const (
	goldenSwitchConfig = `{"v":2,"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","flag_set":"sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd","feature":"checkout-v2","overrides":[{"key":"checkout-v2","variant":"on"}]}`
	goldenDigest       = "sha256:568d4d723ae7d7f77e9cd203a96e7c3c6be4f0ae4840ad31c216b0532ba26b7b"
)

func TestSwitchConfig_V2GoldenBytesAndDigest(t *testing.T) { // PIP-3
	t.Parallel()
	c := validSwitchConfig()
	got, err := c.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if got != goldenSwitchConfig {
		t.Errorf("canonical = %s\nwant      %s", got, goldenSwitchConfig)
	}
	d, err := c.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if d != goldenDigest {
		t.Errorf("digest = %s, want %s", d, goldenDigest)
	}
	if acceptance.SwitchConfigDigest(goldenSwitchConfig) != goldenDigest {
		t.Error("SwitchConfigDigest disagrees with Digest")
	}
}

func TestSwitchConfig_CanonicalKeepsHTMLCharacters(t *testing.T) { // PIP-3
	t.Parallel()
	c := validSwitchConfig()
	c.Feature, c.Overrides = "a<b>&c", []acceptance.Override{{Key: "a<b>&c", Variant: "x"}}
	got, err := c.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `"feature":"a<b>&c"`) || strings.Contains(got, `\u003c`) {
		t.Errorf("canonical escapes HTML: %s", got)
	}
}

func TestSwitchConfig_InvalidHasNoCanonicalOrDigest(t *testing.T) { // PIP-3
	t.Parallel()
	cases := map[string]func(c *acceptance.SwitchConfig){
		"version 1":      func(c *acceptance.SwitchConfig) { c.V = 1 },
		"short sha":      func(c *acceptance.SwitchConfig) { c.SHA = "abc" },
		"upper sha":      func(c *acceptance.SwitchConfig) { c.SHA = strings.Repeat("A", 40) },
		"flag set":       func(c *acceptance.SwitchConfig) { c.FlagSet = "md5:" + strings.Repeat("d", 32) },
		"no overrides":   func(c *acceptance.SwitchConfig) { c.Overrides = nil },
		"feature absent": func(c *acceptance.SwitchConfig) { c.Feature = "other" },
		"two overrides": func(c *acceptance.SwitchConfig) {
			c.Overrides = []acceptance.Override{{Key: "checkout-v2", Variant: "on"}, {Key: "z", Variant: "on"}}
		},
		"empty variant": func(c *acceptance.SwitchConfig) { c.Overrides[0].Variant = "" },
		"U+2028 key": func(c *acceptance.SwitchConfig) {
			c.Feature, c.Overrides[0].Key = "a\u2028b", "a\u2028b"
		},
		"0x7f variant": func(c *acceptance.SwitchConfig) { c.Overrides[0].Variant = "o\x7fn" },
		"257 byte key": func(c *acceptance.SwitchConfig) {
			k := strings.Repeat("k", 257)
			c.Feature, c.Overrides[0].Key = k, k
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := validSwitchConfig()
			mut(&c)
			if _, err := c.Canonical(); !errors.Is(err, acceptance.ErrInvalidSwitchConfig) {
				t.Errorf("Canonical error = %v, want ErrInvalidSwitchConfig", err)
			}
			if _, err := c.Digest(); !errors.Is(err, acceptance.ErrInvalidSwitchConfig) {
				t.Errorf("Digest error = %v, want ErrInvalidSwitchConfig", err)
			}
		})
	}
	t.Run("256 byte key is valid", func(t *testing.T) {
		t.Parallel()
		c := validSwitchConfig()
		k := strings.Repeat("k", 256)
		c.Feature, c.Overrides[0].Key = k, k
		if _, err := c.Canonical(); err != nil {
			t.Error(err)
		}
	})
}

func TestParseSwitchConfig_StrictCanonical(t *testing.T) { // PIP-3, SEC-10
	t.Parallel()
	t.Run("round trip", func(t *testing.T) {
		t.Parallel()
		got, err := acceptance.ParseSwitchConfig(goldenSwitchConfig)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(validSwitchConfig(), got); diff != "" {
			t.Errorf("parsed (-want +got):\n%s", diff)
		}
		if text, _ := got.Canonical(); text != goldenSwitchConfig {
			t.Errorf("re-encoded = %s", text)
		}
	})
	sha, fs := strings.Repeat("a", 40), "sha256:"+strings.Repeat("d", 64)
	ov := `"overrides":[{"key":"checkout-v2","variant":"on"}]`
	cases := map[string]string{
		"unknown field":      strings.Replace(goldenSwitchConfig, `"v":2,`, `"v":2,"extra":1,`, 1),
		"trailing data":      goldenSwitchConfig + "{}",
		"trailing garbage":   goldenSwitchConfig + "x",
		"trailing newline":   goldenSwitchConfig + "\n",
		"leading space":      " " + goldenSwitchConfig,
		"whitespace":         strings.Replace(goldenSwitchConfig, `"v":2`, `"v": 2`, 1),
		"reordered fields":   `{"sha":"` + sha + `","v":2,"flag_set":"` + fs + `","feature":"checkout-v2",` + ov + `}`,
		"duplicate key":      `{"v":2,"v":2,"sha":"` + sha + `","flag_set":"` + fs + `","feature":"checkout-v2",` + ov + `}`,
		"v missing":          `{"sha":"` + sha + `","flag_set":"` + fs + `","feature":"checkout-v2",` + ov + `}`,
		"v is 1":             strings.Replace(goldenSwitchConfig, `"v":2`, `"v":1`, 1),
		"v is 3":             strings.Replace(goldenSwitchConfig, `"v":2`, `"v":3`, 1),
		"feature not in":     strings.Replace(goldenSwitchConfig, `"feature":"checkout-v2"`, `"feature":"other"`, 1),
		"second override":    strings.Replace(goldenSwitchConfig, `]}`, `,{"key":"z","variant":"on"}]}`, 1),
		"unsorted overrides": `{"v":2,"sha":"` + sha + `","flag_set":"` + fs + `","feature":"b","overrides":[{"key":"b","variant":"on"},{"key":"a","variant":"on"}]}`,
		"duplicate override": `{"v":2,"sha":"` + sha + `","flag_set":"` + fs + `","feature":"b","overrides":[{"key":"b","variant":"on"},{"key":"b","variant":"on"}]}`,
		"U+2028 in key":      strings.ReplaceAll(goldenSwitchConfig, "checkout-v2", "a\u2028b"),
		"0x7f in variant":    strings.Replace(goldenSwitchConfig, `"variant":"on"`, "\"variant\":\"o\x7fn\"", 1),
		"257 byte key":       strings.ReplaceAll(goldenSwitchConfig, "checkout-v2", strings.Repeat("k", 257)),
		"oversize text":      goldenSwitchConfig + strings.Repeat(" ", 16<<10),
		"empty":              "",
		"null":               "null",
		"escaped key":        strings.Replace(goldenSwitchConfig, `"feature"`, `"featur\u0065"`, 1),
		"case-folded field":  strings.Replace(goldenSwitchConfig, `"sha":`, `"SHA":`, 1),
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := acceptance.ParseSwitchConfig(text); !errors.Is(err, acceptance.ErrInvalidSwitchConfig) {
				t.Errorf("error = %v, want ErrInvalidSwitchConfig", err)
			}
		})
	}
}

func FuzzParseSwitchConfig(f *testing.F) { // PIP-3
	f.Add(goldenSwitchConfig)
	f.Add(goldenSwitchConfig + "\n")
	f.Add(`{"v":2}`)
	f.Add(strings.ReplaceAll(goldenSwitchConfig, "checkout-v2", "a\u2028b"))
	f.Fuzz(func(t *testing.T, text string) {
		c, err := acceptance.ParseSwitchConfig(text)
		if err != nil {
			return
		}
		again, err := c.Canonical()
		if err != nil || again != text {
			t.Errorf("parsed text re-encodes to %q (%v), want %q", again, err, text)
		}
	})
}
