// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	fgh "github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

type setupRig struct {
	gh      *fakeGH
	factory *fakeApp
	auditor *fakeApp
	env     *dogfood.Env
	out     *bytes.Buffer
	// protection is what the branch protection read answers; rulesets is the list and details by ID.
	protection error
	rulesets   string
	detail     string
	labels     string // the labels answer; empty means one label, "bug"
	ci         string // main's ci.yml; empty means one with merge_group and the guard step
}

// factoryPerms is a copy of what the factory needs, so a test can change it.
func factoryPerms() map[string]string { return maps.Clone(fgh.FactoryNeeds().Permissions) }

func factoryEvents() []string { return slices.Clone(fgh.FactoryNeeds().Events) }

func auditorPerms() map[string]string {
	return map[string]string{"administration": "write", "metadata": "read"}
}

func newSetupRig(t *testing.T) *setupRig {
	t.Helper()
	r := &setupRig{
		factory: &fakeApp{
			app:     dogfood.AppInfo{ID: 5978872, Events: factoryEvents(), Permissions: factoryPerms()},
			insts:   map[int64]dogfood.InstallationInfo{187156627: {ID: 187156627, AppID: 5978872, Events: factoryEvents(), Permissions: factoryPerms()}},
			gqlBody: `{"data":{"repository":{"mergeQueue":null}}}`, gqlCode: 200,
		},
		auditor:    &fakeApp{app: dogfood.AppInfo{ID: 5978899, Permissions: auditorPerms()}, insts: map[int64]dogfood.InstallationInfo{187156483: {ID: 187156483, AppID: 5978899, Permissions: auditorPerms()}}},
		out:        &bytes.Buffer{},
		rulesets:   `[]`,
		protection: errors.New("gh api: HTTP 404: Branch not protected"),
	}
	ghm := okGH()
	base := ghm.rest
	ghm.rest = func(ctx context.Context, method, path string, body []byte) ([]byte, error) {
		if method != http.MethodGet {
			return base(ctx, method, path, body)
		}
		switch {
		case path == "repos/dark-ai-factory/lightsout":
			return []byte(`{"id":1467020095,"full_name":"dark-ai-factory/lightsout","owner":{"type":"Organization"},"allow_merge_commit":true,"default_branch":"main"}`), nil
		case strings.Contains(path, "/rulesets?"):
			return []byte(r.rulesets), nil
		case strings.Contains(path, "/rulesets/"):
			return []byte(r.detail), nil
		case strings.HasSuffix(path, "/branches/main/protection"):
			if r.protection != nil {
				return nil, r.protection
			}
			return []byte(`{}`), nil
		case strings.Contains(path, "/labels"):
			if r.labels != "" {
				return []byte(r.labels), nil
			}
			return []byte(`[{"name":"bug"}]`), nil
		case strings.Contains(path, "/git/ref/heads/main"):
			return []byte(`{"object":{"sha":"b87de65befc3adfc46f92ab09f56c685470f12d3"}}`), nil
		case strings.Contains(path, "/contents/.github/workflows/ci.yml"):
			if r.ci != "" {
				return contentsAnswer(r.ci), nil
			}
			return contentsAnswer(ciText(true)), nil
		}
		return nil, errors.New("unexpected GET " + path)
	}
	r.gh = ghm
	l, dir := newLedger(t)
	r.env = &dogfood.Env{
		Target: dogfood.DogfoodTarget(), GH: ghm, Guard: &dogfood.Guard{Target: dogfood.DogfoodTarget(), GH: ghm, Ledger: l},
		Factory: r.factory, Auditor: r.auditor, FactoryAppID: 5978872, FactoryInstallation: 187156627, AuditorAppID: 5978899, AuditorInstallation: 187156483,
		StateDir: dir, Now: fixedClock(), Out: r.out,
	}
	return r
}

func TestSetup_RefusesExistingMainRulesetOrProtection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mut  func(r *setupRig)
	}{
		{"ruleset on the default branch", func(r *setupRig) {
			r.rulesets = `[{"id":5,"name":"theirs","target":"branch"}]`
			r.detail = `{"conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"]}}}`
		}},
		{"ruleset on main by name", func(r *setupRig) {
			r.rulesets = `[{"id":5,"name":"theirs","target":"branch"}]`
			r.detail = `{"conditions":{"ref_name":{"include":["refs/heads/main"]}}}`
		}},
		{"ruleset with a wildcard", func(r *setupRig) {
			r.rulesets = `[{"id":5,"name":"theirs","target":"branch"}]`
			r.detail = `{"conditions":{"ref_name":{"include":["refs/heads/*"]}}}`
		}},
		{"ruleset whose conditions are not shown", func(r *setupRig) {
			r.rulesets = `[{"id":5,"name":"theirs","target":"branch"}]`
			r.detail = `{}`
		}},
		{"branch protection", func(r *setupRig) { r.protection = nil }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			tc.mut(r)
			_, err := r.env.Setup(t.Context())
			var stop *dogfood.StopError
			if !errors.As(err, &stop) {
				t.Fatalf("Setup = %v, want a StopError", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made before the stop: %+v", got)
			}
			if n := len(r.env.Guard.Ledger.Entries()); n != 0 {
				t.Fatalf("%d ledger entries, want none", n)
			}
		})
	}
	t.Run("a ruleset the ledger owns is not a conflict", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		res, err := r.env.Setup(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if res.RulesetID != "4242" || res.ControlIssue != 7 {
			t.Fatalf("Setup = %+v, want ruleset 4242 and issue 7", res)
		}
		r.rulesets = `[{"id":4242,"name":"` + dogfood.RulesetName + `","target":"branch"}]`
		r.detail = `{"conditions":{"ref_name":{"include":["refs/heads/main"]}}}`
		if _, err = r.env.Preflight(t.Context()); err != nil {
			t.Fatalf("Preflight with the tool's own ruleset = %v", err)
		}
		// But a second setup is refused: the ledger already holds one.
		if _, err = r.env.Setup(t.Context()); err == nil {
			t.Fatal("a second Setup was accepted")
		}
	})
}

// setFactoryPerm sets one permission on the factory App and its installation.
func setFactoryPerm(r *setupRig, name, level string) {
	r.factory.app.Permissions[name] = level
	in := r.factory.insts[187156627]
	in.Permissions[name] = level
	r.factory.insts[187156627] = in
}

// mutateFactoryInstallation changes only the factory's installation.
func mutateFactoryInstallation(r *setupRig, f func(in *dogfood.InstallationInfo)) {
	in := r.factory.insts[187156627]
	f(&in)
	r.factory.insts[187156627] = in
}

// requireStop runs Preflight and demands a StopError and no changes.
func requireStop(t *testing.T, r *setupRig) *dogfood.StopError {
	t.Helper()
	_, err := r.env.Setup(t.Context())
	var stop *dogfood.StopError
	if !errors.As(err, &stop) {
		t.Fatalf("Setup = %v, want a StopError", err)
	}
	if got := r.gh.mutations(); len(got) != 0 {
		t.Fatalf("changes were made: %+v", got)
	}
	if n := len(r.env.Guard.Ledger.Entries()); n != 0 {
		t.Fatalf("%d ledger entries, want none", n)
	}
	return stop
}

func TestPreflight_StopsWhenFactoryInstallationCanWrite(t *testing.T) { // WI-40l, SEC-2
	t.Parallel()
	for _, tc := range []struct{ perm, level string }{
		{"contents", "write"}, {"administration", "write"}, {"workflows", "read"}, {"workflows", "write"},
	} {
		t.Run(tc.perm+" "+tc.level, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			setFactoryPerm(r, tc.perm, tc.level)
			stop := requireStop(t, r)
			if !strings.Contains(stop.Reason, tc.perm) || stop.OwnerAction == "" {
				t.Fatalf("stop = %v, want a reason naming %s with an owner action", stop, tc.perm)
			}
		})
	}
	t.Run("read is fine", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		setFactoryPerm(r, "contents", "read")
		setFactoryPerm(r, "administration", "read")
		if _, err := r.env.Preflight(t.Context()); err != nil {
			t.Fatalf("Preflight = %v", err)
		}
	})
}

// TestPreflight_StopsWhenInstallationLagsTheApp is the 2026-12-05 case: the App's settings were changed, the owner has
// not accepted the request, and the installation still lacks them.
func TestPreflight_StopsWhenInstallationLagsTheApp(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) {
		delete(in.Permissions, "merge_queues")
		in.Events = slices.DeleteFunc(in.Events, func(e string) bool { return e == "merge_group" })
	})
	stop := requireStop(t, r)
	for _, want := range []string{"permission-missing merge_queues", "event-missing merge_group", "differ"} {
		if !strings.Contains(stop.Reason, want) {
			t.Errorf("Reason = %q, want it to contain %q", stop.Reason, want)
		}
	}
	if !strings.Contains(stop.OwnerAction, "accept the pending permission request") {
		t.Errorf("OwnerAction = %q", stop.OwnerAction)
	}
	if _, err := dogfood.LoadSnapshot(r.env.StateDir); err == nil {
		t.Error("a snapshot was written on a stop")
	}
}

func TestPreflight_StopsWhenOnlyEventsDiffer(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	r.factory.app.Events = append(r.factory.app.Events, "push")
	stop := requireStop(t, r)
	if !strings.Contains(stop.Reason, "differ") || !strings.Contains(stop.Reason, "push") {
		t.Errorf("Reason = %q, want the differ stop naming push", stop.Reason)
	}
	if !strings.Contains(stop.OwnerAction, "accept the pending permission request") {
		t.Errorf("OwnerAction = %q", stop.OwnerAction)
	}
}

// A factory App whose settings are above what it needs must be lowered, not accepted: accepting would escalate the
// installation.
func TestPreflight_FactoryAppSettingsTooHigh(t *testing.T) { // WI-40l, SEC-2
	t.Parallel()
	for _, tc := range []struct{ perm, level string }{
		{"contents", "write"},
		{"secrets", "read"},
		{"secrets", "write"},
		{"actions", "write"},
		{"members", "write"},
		{"organization_administration", "write"},
		{"contents", "superuser"},
	} {
		t.Run(tc.perm+":"+tc.level, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			r.factory.app.Permissions[tc.perm] = tc.level
			stop := requireStop(t, r)
			if !strings.Contains(stop.OwnerAction, "lower the factory App's") {
				t.Errorf("OwnerAction = %q, want the lower action", stop.OwnerAction)
			}
			if strings.Contains(stop.OwnerAction, "accept the pending permission request") {
				t.Errorf("OwnerAction = %q, must not tell the owner to accept the request", stop.OwnerAction)
			}
			if !strings.Contains(stop.Reason, strconv.Quote(tc.perm)) {
				t.Errorf("Reason = %q, want it to name %q", stop.Reason, tc.perm)
			}
		})
	}
}

func TestPreflight_StopsWhenAppAndInstallationBothHaveAnExtraPermission(t *testing.T) { // WI-40l, SEC-2
	t.Parallel()
	r := newSetupRig(t)
	setFactoryPerm(r, "secrets", "write")
	stop := requireStop(t, r)
	if !strings.Contains(stop.OwnerAction, "lower the factory App's") || strings.Contains(stop.OwnerAction, "accept the pending permission request") {
		t.Errorf("OwnerAction = %q, want a lower action and no accept", stop.OwnerAction)
	}
}

func TestPreflight_LowerStopsComeBeforeGrantStops(t *testing.T) { // WI-40l, SEC-2
	t.Parallel()
	r := newSetupRig(t)
	r.factory.app.Permissions["contents"] = "write"
	mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) { delete(in.Permissions, "merge_queues") })
	r.factory.gqlCode = 403
	stop := requireStop(t, r)
	if strings.Contains(stop.OwnerAction, "accept the pending permission request") {
		t.Errorf("OwnerAction = %q, must not tell the owner to accept the request", stop.OwnerAction)
	}
	if !strings.HasPrefix(stop.OwnerAction, `lower the factory App's "contents" permission`) {
		t.Errorf("OwnerAction = %q, want the contents lower action first", stop.OwnerAction)
	}
	if !strings.HasPrefix(stop.Reason, "the factory App's settings have") {
		t.Errorf("Reason = %q, want the App settings stop first", stop.Reason)
	}
}

func TestPreflight_QueueStopSaysLowerWhenAppTooHigh(t *testing.T) { // WI-40l, SEC-2
	t.Parallel()
	r := newSetupRig(t)
	r.factory.app.Permissions["secrets"] = "write"
	mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) { delete(in.Permissions, "merge_queues") })
	r.factory.gqlCode = 403
	stop := requireStop(t, r)
	if strings.Contains(stop.OwnerAction, "accept the pending permission request") {
		t.Errorf("OwnerAction = %q, must not tell the owner to accept the request", stop.OwnerAction)
	}
	if !strings.Contains(stop.Reason, "merge queue") {
		t.Errorf("Reason = %q, want the merge queue read stop kept", stop.Reason)
	}
}

func TestPreflight_OwnerActionsAreNotRepeated(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	setFactoryPerm(r, "contents", "write")
	stop := requireStop(t, r)
	if n := strings.Count(stop.OwnerAction, `lower the factory App's "contents" permission`); n != 1 {
		t.Errorf("OwnerAction = %q, want the contents action once, got %d", stop.OwnerAction, n)
	}
	if n := strings.Count(stop.OwnerAction, "contents"); n != 1 {
		t.Errorf("OwnerAction = %q, want contents named once, got %d", stop.OwnerAction, n)
	}
}

func TestPreflight_DefaultRigPasses(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	if _, err := r.env.Setup(t.Context()); err != nil {
		t.Fatalf("Setup = %v", err)
	}
}

func TestPreflight_StopReasonOmitsNeedsNoneForEvents(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	ev := r.factory.app.Events[0]
	r.factory.app.Events = slices.DeleteFunc(r.factory.app.Events, func(e string) bool { return e == ev })
	mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) {
		in.Events = slices.DeleteFunc(in.Events, func(e string) bool { return e == ev })
	})
	stop := requireStop(t, r)
	if !strings.Contains(stop.Reason, "event-missing "+ev) || strings.Contains(stop.Reason, "needs none") {
		t.Errorf("Reason = %q", stop.Reason)
	}
}

func TestPreflight_StopsWhenInstallationExceedsTheApp(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	r.factory.app.Permissions["contents"] = "read"
	mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) { in.Permissions["contents"] = "write" })
	stop := requireStop(t, r)
	if n := strings.Count(stop.Reason, "contents"); n < 2 {
		t.Fatalf("Reason = %q, want the too-high stop and the differ stop, both naming contents", stop.Reason)
	}
	if !strings.Contains(stop.Reason, "permission-too-high") || !strings.Contains(stop.Reason, "differ") {
		t.Fatalf("Reason = %q, want both reasons", stop.Reason)
	}
}

func TestPreflight_RequiresPullRequestsWrite(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	setFactoryPerm(r, "pull_requests", "read")
	stop := requireStop(t, r)
	if !strings.Contains(stop.Reason, "pull_requests") || !strings.Contains(stop.OwnerAction, "pull_requests: write") {
		t.Fatalf("stop = %v, want pull_requests and the pull_requests: write owner action", stop)
	}
	if !strings.Contains(stop.OwnerAction, "(the tool never changes App settings)") {
		t.Errorf("OwnerAction = %q, want the settings reminder", stop.OwnerAction)
	}
}

func TestPreflight_StopsOnEveryInstallationShortfall(t *testing.T) { // WI-40l
	t.Parallel()
	dropEvent := func(ev string) func(r *setupRig) {
		return func(r *setupRig) {
			r.factory.app.Events = slices.DeleteFunc(r.factory.app.Events, func(e string) bool { return e == ev })
			mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) {
				in.Events = slices.DeleteFunc(in.Events, func(e string) bool { return e == ev })
			})
		}
	}
	for name, mut := range map[string]func(r *setupRig){
		"merge_queues missing": func(r *setupRig) {
			delete(r.factory.app.Permissions, "merge_queues")
			mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) { delete(in.Permissions, "merge_queues") })
		},
		"check_run event missing":     dropEvent("check_run"),
		"issue_comment event missing": dropEvent("issue_comment"),
		"suspended": func(r *setupRig) {
			mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) {
				ts := "2026-12-05T10:00:00Z"
				in.SuspendedAt = &ts
			})
		},
		"administration write": func(r *setupRig) { setFactoryPerm(r, "administration", "write") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			mut(r)
			if stop := requireStop(t, r); stop.OwnerAction == "" {
				t.Fatalf("stop = %v, want an owner action", stop)
			}
		})
	}
}

func TestPreflight_InstallationIdentity(t *testing.T) { // WI-40l
	t.Parallel()
	for _, app := range []struct {
		name string
		get  func(r *setupRig) *fakeApp
		id   int64
	}{
		{"factory", func(r *setupRig) *fakeApp { return r.factory }, 187156627},
		{"auditor", func(r *setupRig) *fakeApp { return r.auditor }, 187156483},
	} {
		for name, mut := range map[string]func(in *dogfood.InstallationInfo){
			"another installation's answer": func(in *dogfood.InstallationInfo) { in.ID = 1 },
			"another App's installation":    func(in *dogfood.InstallationInfo) { in.AppID = 1 },
		} {
			t.Run(app.name+" "+name, func(t *testing.T) {
				t.Parallel()
				r := newSetupRig(t)
				fa := app.get(r)
				in := fa.insts[app.id]
				mut(&in)
				fa.insts[app.id] = in
				requireStop(t, r)
			})
		}
	}
}

func TestPreflight_AuditorInstallationLimited(t *testing.T) { // WI-40l, SEC-2
	t.Parallel()
	t.Run("installation has more than the App", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		in := r.auditor.insts[187156483]
		in.Permissions = map[string]string{"administration": "write", "metadata": "read", "contents": "read"}
		r.auditor.insts[187156483] = in
		stop := requireStop(t, r)
		if !strings.Contains(stop.Reason, "contents") || !strings.Contains(stop.Reason, "auditor installation") {
			t.Fatalf("Reason = %q, want contents on the auditor installation", stop.Reason)
		}
	})
	t.Run("suspended", func(t *testing.T) { // WI-40l
		t.Parallel()
		r := newSetupRig(t)
		in := r.auditor.insts[187156483]
		ts := "2026-12-05T10:00:00Z"
		in.SuspendedAt = &ts
		r.auditor.insts[187156483] = in
		stop := requireStop(t, r)
		if !strings.Contains(stop.Reason, "auditor installation 187156483") || !strings.Contains(stop.Reason, "suspended") {
			t.Fatalf("Reason = %q", stop.Reason)
		}
	})
	t.Run("App settings gain a permission the installation lacks", func(t *testing.T) { // WI-40l
		t.Parallel()
		r := newSetupRig(t)
		r.auditor.app.Permissions["contents"] = "read"
		stop := requireStop(t, r)
		if !strings.Contains(stop.OwnerAction, "lower the auditor App") || strings.Contains(stop.OwnerAction, "accept the pending permission request") {
			t.Fatalf("OwnerAction = %q, want lower and no accept", stop.OwnerAction)
		}
	})
	t.Run("a hostile permission name is quoted", func(t *testing.T) { // WI-40l
		t.Parallel()
		r := newSetupRig(t)
		in := r.auditor.insts[187156483]
		in.Permissions = map[string]string{"administration": "write", "metadata": "read", "\x1b[31m": "read"}
		r.auditor.insts[187156483] = in
		stop := requireStop(t, r)
		if strings.ContainsRune(stop.Reason, 0x1b) || !strings.Contains(stop.Reason, `\x1b[31m`) {
			t.Fatalf("Reason = %q, want the escape byte quoted", stop.Reason)
		}
	})
	t.Run("App and installation differ", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		in := r.auditor.insts[187156483]
		in.Permissions = map[string]string{"administration": "read", "metadata": "read"}
		r.auditor.insts[187156483] = in
		stop := requireStop(t, r)
		if !strings.Contains(stop.Reason, "auditor App's settings") || !strings.Contains(stop.OwnerAction, "accept the pending permission request") {
			t.Fatalf("stop = %v, want the auditor differ stop", stop)
		}
	})
}

func TestPreflight_JoinsAllStops(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) { delete(in.Permissions, "merge_queues") })
	r.factory.gqlBody = `{"errors":[{"type":"FORBIDDEN","message":"x"}]}`
	stop := requireStop(t, r)
	for _, want := range []string{"permission-missing merge_queues", "differ", "FORBIDDEN"} {
		if !strings.Contains(stop.Reason, want) {
			t.Errorf("Reason = %q, want %q", stop.Reason, want)
		}
	}
	for _, want := range []string{"accept the pending permission request", "Merge queues: read"} {
		if !strings.Contains(stop.OwnerAction, want) {
			t.Errorf("OwnerAction = %q, want %q", stop.OwnerAction, want)
		}
	}
}

func TestPreflight_SnapshotRecordsBothViews(t *testing.T) { // WI-40l
	t.Parallel()
	r := newSetupRig(t)
	for _, fa := range []*fakeApp{r.factory, r.auditor} {
		for id, in := range fa.insts {
			in.Events = slices.Clone(fa.app.Events)
			slices.Reverse(in.Events)
			fa.insts[id] = in
		}
	}
	r.auditor.app.Events = []string{"push", "ping"}
	ai := r.auditor.insts[187156483]
	ai.Events = []string{"ping", "push"}
	r.auditor.insts[187156483] = ai
	if _, err := r.env.Preflight(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := dogfood.LoadSnapshot(r.env.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	f, a := r.factory, r.auditor
	for name, c := range map[string]struct{ got, want dogfood.AppView }{
		"factory app":          {got.FactoryApp, dogfood.AppView{Permissions: f.app.Permissions, Events: f.app.Events}},
		"factory installation": {got.FactoryInstallation, dogfood.AppView{Permissions: f.insts[187156627].Permissions, Events: f.insts[187156627].Events}},
		"auditor app":          {got.AuditorApp, dogfood.AppView{Permissions: a.app.Permissions, Events: a.app.Events}},
		"auditor installation": {got.AuditorInstallation, dogfood.AppView{Permissions: a.insts[187156483].Permissions, Events: a.insts[187156483].Events}},
	} {
		if d := cmp.Diff(c.want, c.got); d != "" {
			t.Errorf("%s mismatch (-want +got):\n%s", name, d)
		}
	}
}

func TestPreflight_WarnsWhenProbeGuardMissing(t *testing.T) { // SEC-2
	t.Parallel()
	r := newSetupRig(t)
	r.ci = ciText(false)
	snap, err := r.env.Preflight(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if snap.CIHasProbeGuard || len(snap.Warnings) == 0 || !strings.Contains(snap.Warnings[0], dogfood.ProbeGuardStep) {
		t.Fatalf("snapshot = %+v, want a warning naming the guard step", snap)
	}
}

// TestSetup_StopsWithoutMergeGroupCI: with no merge_group trigger and guard on main, a merge queue would time out every
// entry, so Setup stops before it changes anything.
func TestSetup_StopsWithoutMergeGroupCI(t *testing.T) { // SEC-2
	t.Parallel()
	for name, ci := range map[string]string{
		"no merge_group trigger": strings.Replace(ciText(true), "  merge_group:\n", "", 1),
		"no guard step":          ciText(false),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			r.ci = ci
			_, err := r.env.Setup(t.Context())
			var stop *dogfood.StopError
			if !errors.As(err, &stop) || !strings.Contains(stop.Reason, "ci.yml") || !strings.Contains(stop.OwnerAction, "merge_group") {
				t.Fatalf("Setup = %v, want a StopError naming ci.yml and the merge_group trigger", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made: %+v", got)
			}
			if n := len(r.env.Guard.Ledger.Entries()); n != 0 {
				t.Fatalf("%d ledger entries, want none", n)
			}
		})
	}
}

// TestPreflight_StopsWhenAuditorHasMorePermissions: the ruleset auditor is limited to Administration and Metadata.
func TestPreflight_StopsWhenAuditorHasMorePermissions(t *testing.T) { // SEC-2
	t.Parallel()
	r := newSetupRig(t)
	r.auditor.app.Permissions = map[string]string{"administration": "write", "metadata": "read", "contents": "write"}
	_, err := r.env.Setup(t.Context())
	var stop *dogfood.StopError
	if !errors.As(err, &stop) || !strings.Contains(stop.Reason, "contents") || !strings.Contains(stop.OwnerAction, "Administration and Metadata only") {
		t.Fatalf("Setup = %v, want a StopError naming contents and the owner action", err)
	}
	if got := r.gh.mutations(); len(got) != 0 {
		t.Fatalf("changes were made: %+v", got)
	}
	t.Run("another App's key", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.auditor.app.ID = 1
		var stop *dogfood.StopError
		if _, err := r.env.Setup(t.Context()); !errors.As(err, &stop) {
			t.Fatalf("Setup = %v, want a StopError", err)
		}
	})
}

func TestPreflight_FailsClosedOnAFullLabelPage(t *testing.T) { // WI-40 dogfood undo
	t.Parallel()
	var names []string
	for i := range 100 {
		names = append(names, fmt.Sprintf(`{"name":"l%d"}`, i))
	}
	r := newSetupRig(t)
	r.labels = "[" + strings.Join(names, ",") + "]"
	if _, err := r.env.Preflight(t.Context()); err == nil || !strings.Contains(err.Error(), "more than one page") {
		t.Fatalf("Preflight = %v, want a failure about a full page", err)
	}
	if got := r.gh.mutations(); len(got) != 0 {
		t.Fatalf("changes were made: %+v", got)
	}
	// CleanLabels refuses too, and deletes nothing.
	g := r.env.Guard
	g.SnapshotLabels = map[string]bool{}
	var verify []string
	for i := range 99 {
		verify = append(verify, fmt.Sprintf(`{"name":"lightsout:verify-%d"}`, i))
	}
	r.labels = "[" + strings.Join(append(verify, `{"name":"lightsout:verify-last"}`), ",") + "]"
	if err := g.CleanLabels(t.Context()); err == nil {
		t.Fatal("CleanLabels accepted a full page")
	}
	if got := r.gh.mutations(); len(got) != 0 {
		t.Fatalf("labels were deleted: %+v", got)
	}
}

func TestUndo_DeletesLabelsCreatedBetweenPreflights(t *testing.T) { // WI-40 dogfood undo
	t.Parallel()
	r := newSetupRig(t)
	ctx := t.Context()
	if _, err := r.env.Preflight(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	r.labels = `[{"name":"bug"},{"name":"lightsout:verify-blocked"}]`
	snap, err := r.env.Preflight(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(snap.Labels, "lightsout:verify-blocked") {
		t.Fatalf("the snapshot adopted the factory's label: %v", snap.Labels)
	}
	if err = r.env.Undo(ctx); err != nil {
		t.Fatalf("Undo = %v", err)
	}
	var deleted bool
	for _, c := range r.gh.mutations() {
		deleted = deleted || (c.Method == http.MethodDelete && strings.HasSuffix(c.Path, "/labels/lightsout:verify-blocked"))
	}
	if !deleted {
		t.Fatalf("the verify label was not deleted: %+v", r.gh.mutations())
	}
}

func TestSetup_RetryReusesTheControlIssue(t *testing.T) { // WI-40 dogfood undo
	t.Parallel()
	r := newSetupRig(t)
	base := r.gh.rest
	failed := false
	r.gh.rest = func(ctx context.Context, method, path string, body []byte) ([]byte, error) {
		if method == http.MethodPost && strings.HasSuffix(path, "/rulesets") && !failed {
			failed = true
			return nil, errors.New("gh api: HTTP 500")
		}
		return base(ctx, method, path, body)
	}
	if _, err := r.env.Setup(t.Context()); err == nil {
		t.Fatal("the first Setup should fail at the ruleset")
	}
	res, err := r.env.Setup(t.Context())
	if err != nil {
		t.Fatalf("second Setup = %v", err)
	}
	var issues int
	for _, c := range r.gh.mutations() {
		if c.Method == http.MethodPost && strings.HasSuffix(c.Path, "/issues") {
			issues++
		}
	}
	if issues != 1 || res.ControlIssue != 7 || res.RulesetID != "4242" {
		t.Fatalf("issue POSTs = %d, result %+v, want one POST, issue 7, ruleset 4242", issues, res)
	}
}

func TestPreflight_RunsServesTwoQueueReads(t *testing.T) {
	t.Parallel()
	r := newSetupRig(t)
	if _, err := r.env.Preflight(t.Context()); err != nil {
		t.Fatal(err)
	}
	q := r.factory.gqlQueries
	if len(q) != 2 || !strings.Contains(q[0], "mergeQueue(branch:$b)") || !strings.Contains(q[1], "pullRequests(states:MERGED,baseRefName:$b") {
		t.Fatalf("queries = %q, want serve's merge group read and observed merges read", q)
	}
	r2 := newSetupRig(t)
	r2.factory.gqlErrAfter = 1 // the second query answers a GraphQL error
	_, err := r2.env.Preflight(t.Context())
	var stop *dogfood.StopError
	if !errors.As(err, &stop) || !strings.Contains(err.Error(), "merged pull requests") || !strings.Contains(err.Error(), "FORBIDDEN") {
		t.Fatalf("Preflight = %v, want a StopError about the merged pull requests read", err)
	}
}

func TestPreflight_StopsWhenMergeQueueUnreadable(t *testing.T) {
	t.Parallel()
	for name, mut := range map[string]func(a *fakeApp){
		"graphql error": func(a *fakeApp) {
			a.gqlBody = `{"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}],"data":null}`
		},
		"not 200": func(a *fakeApp) { a.gqlCode, a.gqlBody = 403, `{"message":"forbidden"}` },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSetupRig(t)
			mut(r.factory)
			_, err := r.env.Setup(t.Context())
			var stop *dogfood.StopError
			if !errors.As(err, &stop) || !strings.Contains(stop.OwnerAction, "Merge queues: read") {
				t.Fatalf("Setup = %v, want a StopError naming Merge queues: read", err)
			}
			if got := r.gh.mutations(); len(got) != 0 {
				t.Fatalf("changes were made: %+v", got)
			}
			if n := len(r.env.Guard.Ledger.Entries()); n != 0 {
				t.Fatalf("%d ledger entries, want none", n)
			}
		})
	}
	t.Run("the error type is named", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.factory.gqlBody = `{"errors":[{"type":"FORBIDDEN","message":"x"}]}`
		_, err := r.env.Preflight(t.Context())
		if err == nil || !strings.Contains(err.Error(), "FORBIDDEN") {
			t.Fatalf("Preflight = %v, want the error type FORBIDDEN", err)
		}
	})
	t.Run("events", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.factory.app.Events = []string{"pull_request"}
		mutateFactoryInstallation(r, func(in *dogfood.InstallationInfo) { in.Events = []string{"pull_request"} })
		if _, err := r.env.Preflight(t.Context()); err == nil || !strings.Contains(err.Error(), "merge_group") {
			t.Fatalf("Preflight = %v, want a stop naming merge_group", err)
		}
	})
	t.Run("unreadable after setup keeps the ledger", func(t *testing.T) {
		t.Parallel()
		r := newSetupRig(t)
		r.factory.gqlBody = `{"data":{}}`
		calls := 0
		r.env.Factory = flipApp{fakeApp: r.factory, after: &calls}
		_, err := r.env.Setup(t.Context())
		if err == nil || !strings.Contains(err.Error(), "ledger is kept") {
			t.Fatalf("Setup = %v, want a failure that keeps the ledger", err)
		}
		if n := len(r.env.Guard.Ledger.Entries()); n != 2 {
			t.Fatalf("%d ledger entries, want the issue and the ruleset", n)
		}
		for _, c := range r.gh.mutations() {
			if c.Method == http.MethodDelete || c.Method == http.MethodPatch {
				t.Fatalf("setup undid something automatically: %+v", c)
			}
		}
	})
}

// flipApp answers the first merge queue read (two queries) well and every later one with a GraphQL error.
type flipApp struct {
	*fakeApp
	after *int
}

func (f flipApp) GraphQL(ctx context.Context, id int64, q string, v map[string]any) (int, []byte, error) {
	*f.after++
	if *f.after > 2 { // the first read is two queries
		return 200, []byte(`{"errors":[{"type":"FORBIDDEN"}]}`), nil
	}
	return f.fakeApp.GraphQL(ctx, id, q, v)
}
