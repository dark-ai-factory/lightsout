// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation_test

import (
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
)

func TestPlanCheckRun_ThroughRigHostilePath_SEC1(t *testing.T) {
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		r.bootstrap()
		hostile := "svc-a/a@b `x`[y](z) www.e/.factory.yaml"
		pr, _ := r.pr(r.carol, r.edit(map[string]*string{hostile: lint()}))
		plan, err := r.act.Prepare(t.Context(), r.repo, pr)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		in, err := plan.CheckRun()
		if err != nil {
			t.Fatal(err)
		}
		for name, s := range map[string]string{"summary": in.Output.Summary, "text": in.Output.Text} {
			for _, raw := range []string{"@b", "`x`", "[y](z)", "www.e", "<"} {
				if strings.Contains(s, raw) {
					t.Errorf("%s contains raw %q:\n%s", name, raw, s)
				}
			}
		}
		if got, want := strings.Count(in.Output.Summary, "/lightsout "+activation.VerbName+" "), len(plan.Areas()); got != want || want == 0 {
			t.Errorf("summary has %d approval commands for %d areas", got, want)
		}
		for _, a := range plan.Areas() {
			if !strings.Contains(in.Output.Summary, "approve with `/lightsout "+activation.VerbName+" "+a.Revision+"`") {
				t.Errorf("no approval line for area revision %s", a.Revision)
			}
		}
	})
}

func TestPublishPlan_CreatesNeutralCompletedRunOnHead(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(t *testing.T, clock func() time.Time) store.Store {
		t.Helper()
		st, err := memstore.New(clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
	r.bootstrap()
	pr, head := r.pr(r.carol, r.edit(map[string]*string{"svc-a/.factory.yaml": lint()}))
	plan, err := r.act.Prepare(t.Context(), r.repo, pr)
	if err != nil {
		t.Fatal(err)
	}
	run, err := activation.PublishPlan(t.Context(), r.fg, plan)
	if err != nil {
		t.Fatal(err)
	}
	if run.HeadSHA != head || run.Name != activation.CheckName || run.Status != forge.CheckCompleted || run.Conclusion != forge.ConclusionNeutral {
		t.Errorf("run = %+v", run)
	}
	runs, err := r.fg.ListCheckRuns(t.Context(), r.repo, head)
	if err != nil || len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	if !strings.Contains(runs[0].Output.Summary, "approve with `/lightsout "+activation.VerbName+" ") {
		t.Errorf("summary = %q", runs[0].Output.Summary)
	}
}
