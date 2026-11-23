// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge/fake"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

// Gate evidence has no permissive default: New fails without it, and without any other dependency. CON-6.
func TestNew_RequiresEveryDependency_CON6(t *testing.T) {
	t.Parallel()
	now := func() time.Time { return time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC) }
	st, err := memstore.New(now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	denials, err := audit.New(st.Denials(), now)
	if err != nil {
		t.Fatal(err)
	}
	parser, err := contract.NewParser()
	if err != nil {
		t.Fatal(err)
	}
	fg := fake.New(now)
	goodDeps := func() activation.Deps {
		return activation.Deps{
			Forge: fg, Identities: fg, State: st, Denials: denials, Clock: now,
			Parser: parser, Gates: &gates{ok: true},
		}
	}
	goodCfg := func() activation.Config {
		return activation.Config{
			Forge: forgeName, InstallID: installID, InstallRevision: installRev, BuildVersion: buildVer,
			Baseline: baseline(), Defaults: defaults(), Registry: registry{}, DefaultBranch: fg.DefaultBranch,
		}
	}
	if _, err = activation.New(goodDeps(), goodCfg()); err != nil {
		t.Fatalf("New with everything: %v", err)
	}
	deps := map[string]func(*activation.Deps){
		"gate evidence": func(d *activation.Deps) { d.Gates = nil },
		"forge":         func(d *activation.Deps) { d.Forge = nil },
		"identities":    func(d *activation.Deps) { d.Identities = nil },
		"state":         func(d *activation.Deps) { d.State = nil },
		"denials":       func(d *activation.Deps) { d.Denials = nil },
		"clock":         func(d *activation.Deps) { d.Clock = nil },
		"parser":        func(d *activation.Deps) { d.Parser = nil },
	}
	for name, mutate := range deps {
		d := goodDeps()
		mutate(&d)
		if _, err = activation.New(d, goodCfg()); err == nil {
			t.Errorf("New without %s succeeded", name)
		}
	}
	// The baseline must protect every place a CODEOWNERS file may live (CON-2).
	for _, loc := range codeowners.Locations() {
		c := goodCfg()
		c.Baseline.Protected = slices.DeleteFunc(slices.Clone(c.Baseline.Protected), func(p string) bool { return p == loc })
		if _, err = activation.New(goodDeps(), c); err == nil {
			t.Errorf("New with a baseline that leaves %s unprotected succeeded", loc)
		}
	}
	cfgs := map[string]func(*activation.Config){
		"registry":              func(c *activation.Config) { c.Registry = nil },
		"default branch":        func(c *activation.Config) { c.DefaultBranch = nil },
		"build version":         func(c *activation.Config) { c.BuildVersion = "" },
		"install revision":      func(c *activation.Config) { c.InstallRevision = "main" },
		"mismatched baseline":   func(c *activation.Config) { c.Baseline.InstallRevision = strings.Repeat("d", 40) },
		"forge":                 func(c *activation.Config) { c.Forge = "" },
		"authz forge differs":   func(c *activation.Config) { c.Authz = authz.Config{Forge: "other", InstallID: installID} },
		"authz install differs": func(c *activation.Config) { c.Authz = authz.Config{Forge: forgeName, InstallID: "other"} },
		"bad baseline":          func(c *activation.Config) { c.Baseline.Verify = nil; c.Baseline.PRReviewer = "ghost" },
		"bad defaults":          func(c *activation.Config) { c.Defaults.ReviewBudgetLines = 0 },
	}
	for name, mutate := range cfgs {
		c := goodCfg()
		mutate(&c)
		if _, err = activation.New(goodDeps(), c); err == nil {
			t.Errorf("New with a bad %s succeeded", name)
		}
	}
}

// The plan renders what an owner must review, and escapes everything that came from the repository. CON-10, CON-6.
func TestPlanRender_EscapesRepositoryText_CON10(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		yaml := contractYAML("gates:\n  verify:\n    - name: \"x ##[error] pwned\"\n      producerId: github-app:1\n      workflowId: 7\n" +
			"      workflowRevision: " + wfRevision + "\n      checkId: build\n      mandatory: true\n")
		pr, _ := r.pr(r.onboarder, r.edit(map[string]*string{"svc-a/.factory.yaml": &yaml}))
		plan := r.prepare(pr)
		var out strings.Builder
		if err := plan.Render(&out); err != nil {
			t.Fatal(err)
		}
		text := out.String()
		if strings.Contains(text, "##[") {
			t.Errorf("rendered plan carries raw repository control text:\n%q", text)
		}
		if !strings.Contains(text, "pwned") || !strings.Contains(text, "build") || !strings.Contains(text, plan.Digest()) {
			t.Errorf("rendered plan lacks the gate or the digest:\n%s", text)
		}
	})
}
