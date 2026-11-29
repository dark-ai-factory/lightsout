// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package coder

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/markdown"

	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/harness/harnesstest"
	"github.com/elliott-davis/lightsout/internal/innerloop"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

func TestRenderPRPrompt_NoDollarSignReachesCodex(t *testing.T) { // SEC-9
	t.Parallel()
	prompt := renderPRPrompt(promptInput{
		PR:       &specplan.PR{ID: "pr$1", Title: "Respect $HOME, see $-planted", SpecItems: []string{"s$-1", "$:x"}},
		Branch:   "lightsout/dark-mode/pr/pr1",
		Revision: "rev-1",
		Spec:     intake.CommittedSpec{Ref: "lightsout/dark-mode/spec/r1", SHA: strings.Repeat("a", 40)},
	})
	if strings.Contains(prompt, "$") {
		t.Fatalf("the prompt has an ASCII dollar sign:\n%s", prompt)
	}
	var p install.RoleProfile
	p.Profile.Harness = install.Harness{Name: "codex", Version: "1.0.0", Digest: "sha256:" + strings.Repeat("3", 64)}
	p.Profile.Model = install.Model{Name: "model-a", Revision: "r"}
	task := harnesstest.Task()
	task.Prompt = []byte(prompt)
	if _, err := harness.Build(p, task, harnesstest.Sandbox(t)); err != nil {
		t.Fatalf("Build = %v", err)
	}
}

func TestRenderPRPrompt_RecipeCommandIsShownWhole(t *testing.T) { // AGT-8
	t.Parallel()
	cmd := "make #x `y` $Z " + strings.Repeat("a", 1024-len("make #x `y` $Z "))
	if len(cmd) != 1024 {
		t.Fatalf("command is %d bytes", len(cmd))
	}
	r := innerloop.Recipe{Source: innerloop.SourceDevcontainer, Steps: []innerloop.Step{{Phase: innerloop.PhaseTest, Command: cmd}}}
	prompt := renderPRPrompt(promptInput{
		PR:       &specplan.PR{ID: "pr1", Title: "t"},
		Branch:   "lightsout/dark-mode/pr/pr1",
		Revision: "rev-1",
		Spec:     intake.CommittedSpec{Ref: "lightsout/dark-mode/spec/r1", SHA: strings.Repeat("a", 40)},
		Guidance: innerloop.Guidance{Mode: innerloop.ModeRecipe, Recipe: &r, Digest: r.Digest(), Generation: 1},
	})
	want := strings.ReplaceAll(markdown.CodeWhole(cmd), "$", "＄")
	if !strings.Contains(prompt, ": "+want+"\n") {
		t.Errorf("the prompt lacks the whole escaped command %q:\n%s", want, prompt)
	}
	if strings.Contains(prompt, "...") || strings.Contains(prompt, "…") {
		t.Errorf("the prompt has a truncation marker:\n%s", prompt)
	}
	if strings.Contains(prompt, "$") {
		t.Error("the prompt has an ASCII dollar sign")
	}
	if strings.Contains(want, "#") {
		t.Errorf("the escaped command still has a raw #: %s", want)
	}
}
