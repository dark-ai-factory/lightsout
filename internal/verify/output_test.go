// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/shape"
	"github.com/elliott-davis/lightsout/internal/verify"
)

func TestRender_EscapesUntrusted(t *testing.T) { // PIP-1, SEC-1
	t.Parallel()
	in := good()
	evil := "@admin <script>[x](http://evil)|`code`\n::error::boom www.evil.example"
	target := lightsOnTarget(strings.Repeat("1", 64))
	target.Paths = []string{evil}
	in.Shape = &shape.Decision{Disposition: shape.NeedsAuthorization, RequiredApprovals: []authz.Target{target}}
	in.Features = []string{evil}
	out := verify.Render(verify.Decide(in))
	all := out.Title + out.Summary + out.Text
	for _, bad := range []string{"@admin", "<script>", "](http", "\n::error", "www.evil", "`code`"} {
		if strings.Contains(all, bad) {
			t.Errorf("the output holds %q unescaped:\n%s", bad, all)
		}
	}
	if !strings.Contains(out.Text, `\x40admin`) {
		t.Errorf("the escaped path is missing from the text:\n%s", out.Text)
	}
}

func TestRender_Bounded(t *testing.T) { // PIP-1
	t.Parallel()
	in := good()
	var targets []authz.Target
	for i := range 5000 {
		tg := lightsOnTarget(fmt.Sprintf("%064d", i))
		tg.Paths = []string{strings.Repeat("p", 150) + strconv.Itoa(i)}
		targets = append(targets, tg)
	}
	in.Shape = &shape.Decision{Disposition: shape.NeedsAuthorization, RequiredApprovals: targets}
	out := verify.Render(verify.Decide(in))
	for name, s := range map[string]string{"title": out.Title, "summary": out.Summary, "text": out.Text} {
		if n := len([]rune(s)); n > forge.MaxCheckOutputChars {
			t.Errorf("%s has %d characters", name, n)
		}
	}
	if !strings.Contains(out.Text, "more items not shown") {
		t.Errorf("the text must say how many items it left out:\n%.300s", out.Text[len(out.Text)-200:])
	}
}

func TestRender_ShowsStageAndDisposition(t *testing.T) { // PIP-1
	t.Parallel()
	in := good()
	in.InputsIncomplete = true
	v := verify.Decide(in)
	out := verify.Render(v)
	for _, want := range []string{"blocked", verify.StageInputs, verify.ReasonInputsIncomplete, verify.StageRules} {
		if !strings.Contains(out.Title+out.Summary, want) {
			t.Errorf("the output lacks %q:\n%s\n%s", want, out.Title, out.Summary)
		}
	}
	if o := verify.RevokedOutput("policy-moved"); !strings.Contains(o.Title, "revoked") || !strings.Contains(o.Summary, "policy-moved") {
		t.Errorf("RevokedOutput = %+v", o)
	}
	if o := verify.AdmissionOutput("Install rules refused", []string{"no-merge-queue"}); !strings.Contains(o.Summary, "no-merge-queue") {
		t.Errorf("AdmissionOutput = %+v", o)
	}
}

func TestRender_LightsOnStatesRemainingRisk_SEC2(t *testing.T) {
	t.Parallel()
	in := good()
	in.Rules = verify.RulesDecision{Mode: verify.RulesLightsOn, Reasons: []string{verify.ReasonListHidden, verify.ReasonDirectPushUnverified}, Digest: strings.Repeat("d", 64)}
	out := verify.Render(verify.Decide(in))
	for _, want := range []string{"bypass list was not shown to the factory", "not ruled out", "lights-on approval of the exact head"} {
		if !strings.Contains(out.Summary, want) {
			t.Errorf("the summary lacks %q:\n%s", want, out.Summary)
		}
	}
	if strings.Contains(out.Summary, "auditor") {
		t.Errorf("the summary blames the auditor:\n%s", out.Summary)
	}
	if dark := verify.Render(verify.Decide(good())); strings.Contains(dark.Summary, "not ruled out") {
		t.Errorf("a dark verdict states the lights-on risk:\n%s", dark.Summary)
	}
}
