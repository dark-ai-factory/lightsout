// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	fgh "github.com/elliott-davis/lightsout/internal/forge/github"
)

// SnapshotFile is the setup snapshot inside the state directory.
const SnapshotFile = "snapshot.json"

// labelPageSize is the page size of the label reads. A page this full may be only the first of several.
const labelPageSize = 100

// The two reads `factory serve`'s repository pass makes of the queue, copied verbatim from mergeGroupsQuery and
// observedMergesQuery in internal/forge/github/queue.go (testbeds is a separate module and cannot import them). If the
// factory App cannot make either, serve refuses the whole install (internal/verify/repo.go). Keep them in step.
const (
	mergeGroupsRead = `query($o:String!,$n:String!,$b:String!){repository(owner:$o,name:$n){databaseId ` +
		`mergeQueue(branch:$b){entries(first:100){totalCount nodes{position state pullRequest{number headRefOid} ` +
		`baseCommit{oid} headCommit{oid parents(first:3){nodes{oid}}}}}}}}`
	observedMergesRead = `query($o:String!,$n:String!,$b:String!){repository(owner:$o,name:$n){databaseId ` +
		`pullRequests(states:MERGED,baseRefName:$b,first:100,orderBy:{field:UPDATED_AT,direction:DESC}){nodes{number headRefOid ` +
		`mergedAt mergeCommit{oid} mergedBy{__typename ... on User{databaseId} ... on Bot{databaseId}}}}}}`
	// queueBranch is the branch both reads and the ruleset are about.
	queueBranch = "main"
)

// AppAPI is what the preflight needs from one App.
type AppAPI interface {
	App(ctx context.Context) (AppInfo, error)
	Installation(ctx context.Context, id int64) (InstallationInfo, error)
	// GraphQL runs a query with the installation's token, which never leaves the implementation.
	GraphQL(ctx context.Context, installationID int64, query string, vars map[string]any) (int, []byte, error)
}

// StopError is a reason to stop before any change, with what the owner has to do about it.
type StopError struct {
	Reason      string
	OwnerAction string
}

func (e *StopError) Error() string {
	if e.OwnerAction == "" {
		return e.Reason
	}
	return e.Reason + " (owner action: " + e.OwnerAction + ")"
}

// joinStops is one StopError that carries every reason and every owner action, so the owner learns all of them at once.
func joinStops(stops []*StopError) error {
	if len(stops) == 1 {
		return stops[0]
	}
	var reasons, actions []string
	for _, s := range stops {
		reasons = append(reasons, s.Reason)
		if s.OwnerAction != "" && !slices.Contains(actions, s.OwnerAction) {
			actions = append(actions, s.OwnerAction)
		}
	}
	return &StopError{Reason: strings.Join(reasons, "; "), OwnerAction: strings.Join(actions, "; ")}
}

// Env is what the setup, status and undo commands work with.
type Env struct {
	Target              Target
	GH                  GH // the owner's credentials; reads only. Changes go through Guard.
	Guard               *Guard
	Factory, Auditor    AppAPI
	FactoryAppID        int64
	FactoryInstallation int64
	AuditorAppID        int64
	AuditorInstallation int64
	StateDir            string
	Now                 func() time.Time
	Out                 io.Writer
}

// Snapshot is what the preflight saw, saved before the first change.
type Snapshot struct {
	At                  time.Time `json:"at"`
	Repo                string    `json:"repo"`
	RepoID              int64     `json:"repo_id"`
	MainHead            string    `json:"main_head"`
	Labels              []string  `json:"labels"`
	RulesetIDs          []int64   `json:"ruleset_ids"`
	FactoryApp          AppView   `json:"factory_app"`
	FactoryInstallation AppView   `json:"factory_installation"`
	AuditorApp          AppView   `json:"auditor_app"`
	AuditorInstallation AppView   `json:"auditor_installation"`
	CIHasProbeGuard     bool      `json:"ci_has_probe_guard"`
	Warnings            []string  `json:"warnings,omitempty"`
	MergeQueueReadError string    `json:"merge_queue_read_error,omitempty"`
}

func (e *Env) printf(format string, args ...any) {
	if e.Out != nil {
		fmt.Fprintf(e.Out, format, args...)
	}
}

func (e *Env) repoPath(rel string) string {
	return "repos/" + e.Target.Owner + "/" + e.Target.Name + rel
}

func (e *Env) get(ctx context.Context, rel string, into any) error {
	data, err := e.GH.Do(ctx, http.MethodGet, e.repoPath(rel), nil)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("parse %s: %w", rel, err)
	}
	return nil
}

// Preflight reads everything and changes nothing. It stops with a [StopError] when the repository is not as the tool
// expects, the factory App's installation cannot do what `factory serve` needs (the same check serve runs at startup),
// an App's settings and its installation differ, or the merge queue cannot be read. The installation is what counts:
// GitHub applies a permission change to it only after the owner accepts the request.
func (e *Env) Preflight(ctx context.Context) (*Snapshot, error) {
	snap := &Snapshot{At: e.Now().UTC(), Repo: e.Target.Slug(), RepoID: e.Target.ID}
	var repo struct {
		ID         int64  `json:"id"`
		FullName   string `json:"full_name"`
		Owner      struct{ Type string }
		AllowMerge bool   `json:"allow_merge_commit"`
		Default    string `json:"default_branch"`
	}
	if err := e.get(ctx, "", &repo); err != nil {
		return nil, fmt.Errorf("read the repository: %w", err)
	}
	switch {
	case repo.ID != e.Target.ID:
		return nil, &StopError{Reason: fmt.Sprintf("the repository %s has ID %d, not %d", e.Target.Slug(), repo.ID, e.Target.ID)}
	case repo.Owner.Type != "Organization":
		return nil, &StopError{Reason: fmt.Sprintf("the repository owner is a %q, not an Organization", repo.Owner.Type)}
	case !repo.AllowMerge:
		return nil, &StopError{
			Reason:      "the repository does not allow merge commits, which the merge queue's MERGE method needs",
			OwnerAction: "allow merge commits in the repository settings",
		}
	case repo.Default != "main":
		return nil, &StopError{Reason: fmt.Sprintf("the default branch is %q, not main", repo.Default)}
	}
	if err := e.checkMainFree(ctx, snap); err != nil {
		return nil, err
	}
	var labels []struct {
		Name string `json:"name"`
	}
	if err := e.get(ctx, "/labels?per_page=100", &labels); err != nil {
		return nil, fmt.Errorf("read the labels: %w", err)
	}
	// A full page may hide labels, and the snapshot decides which labels undo deletes: fail closed, never paginate
	// silently.
	if len(labels) >= labelPageSize {
		return nil, fmt.Errorf("the repository has %d or more labels, which is more than one page: the snapshot would be incomplete", labelPageSize)
	}
	for _, l := range labels {
		snap.Labels = append(snap.Labels, l.Name)
	}
	// Once the ledger holds changes, the existing snapshot is the record of what was there before them; the live list
	// now also holds labels the factory made, which undo must delete.
	if len(e.Guard.Ledger.Entries()) > 0 {
		if old, lerr := LoadSnapshot(e.StateDir); lerr == nil {
			snap.Labels = old.Labels
		}
	}
	var stops []*StopError
	factoryAppTooHigh, err := e.checkApps(ctx, snap, &stops)
	if err != nil {
		return nil, err
	}
	// serve's repository pass reads the merge queue with the factory App's token. If that fails the whole install is
	// refused, so find out before any change.
	if err := e.readMergeQueue(ctx); err != nil {
		snap.MergeQueueReadError = err.Error()
		var se *StopError
		if !errors.As(err, &se) {
			return nil, err
		}
		if factoryAppTooHigh {
			// Accepting the pending request would also raise the installation past what the factory needs (SEC-2).
			se.OwnerAction = "lower the factory App's settings first, then run again" + settingsReminder
		}
		stops = append(stops, se)
	}
	if len(stops) > 0 {
		return nil, joinStops(stops)
	}
	var ref struct {
		Object struct{ SHA string } `json:"object"`
	}
	if err := e.get(ctx, "/git/ref/heads/main", &ref); err != nil {
		return nil, fmt.Errorf("read main: %w", err)
	}
	snap.MainHead = ref.Object.SHA
	ci, err := readCI(ctx, e.GH, e.Target, "main")
	if err != nil {
		return nil, err
	}
	snap.CIHasProbeGuard = CIHasProbeGuard(ci)
	if !snap.CIHasProbeGuard {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("main's ci.yml has no %q step in the dco job: the probe will refuse to run until it lands", ProbeGuardStep))
	}
	if err = e.writeSnapshot(snap); err != nil {
		return nil, err
	}
	return snap, nil
}

// checkMainFree refuses when a ruleset or branch protection other than the ledger's own already targets main.
func (e *Env) checkMainFree(ctx context.Context, snap *Snapshot) error {
	var list []struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		Target string `json:"target"`
	}
	data, err := e.GH.Do(ctx, http.MethodGet, e.repoPath("/rulesets?includes_parents=true&per_page=100"), nil)
	if err != nil {
		return fmt.Errorf("list rulesets: %w", err)
	}
	if err = json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("parse rulesets: %w", err)
	}
	for _, r := range list {
		snap.RulesetIDs = append(snap.RulesetIDs, r.ID)
		if e.Guard.Ledger.Owns(ActCreateRuleset, strconv.FormatInt(r.ID, 10)) {
			continue
		}
		if r.Target != "branch" {
			continue
		}
		var detail struct {
			Conditions *struct {
				RefName *struct {
					Include []string `json:"include"`
				} `json:"ref_name"`
			} `json:"conditions"`
		}
		if err = e.get(ctx, "/rulesets/"+strconv.FormatInt(r.ID, 10), &detail); err != nil {
			return fmt.Errorf("read ruleset %d: %w", r.ID, err)
		}
		if detail.Conditions == nil || detail.Conditions.RefName == nil || targetsMain(detail.Conditions.RefName.Include) {
			return &StopError{
				Reason:      fmt.Sprintf("the ruleset %q (%d) already targets main, or its conditions cannot be read", r.Name, r.ID),
				OwnerAction: "decide what to do with that ruleset; the tool changes nothing else on the repository",
			}
		}
	}
	_, err = e.GH.Do(ctx, http.MethodGet, e.repoPath("/branches/main/protection"), nil)
	switch {
	case err == nil:
		return &StopError{Reason: "main already has branch protection", OwnerAction: "decide what to do with the branch protection; the tool changes nothing else on the repository"}
	case strings.Contains(err.Error(), "HTTP 404") || strings.Contains(err.Error(), "Branch not protected"):
		return nil
	}
	return fmt.Errorf("read branch protection: %w", err)
}

func targetsMain(include []string) bool {
	for _, p := range include {
		if p == "~DEFAULT_BRANCH" || p == "~ALL" || p == "refs/heads/main" || strings.Contains(p, "*") {
			return true
		}
	}
	return false
}

// checkApps reads both Apps and both installations. The installation is what grants access, so it is what is checked:
// the factory's with [fgh.CheckInstallation], the same check `factory serve` runs at startup. Each App's settings must
// also equal its installation, because a change to the settings reaches the installation only when the owner accepts
// it. Identity mismatches return a hard stop at once; every other shortfall is added to stops.
func (e *Env) checkApps(ctx context.Context, snap *Snapshot, stops *[]*StopError) (factoryAppTooHigh bool, err error) {
	app, err := e.Factory.App(ctx)
	if err != nil {
		return false, fmt.Errorf("read the factory App: %w", err)
	}
	if app.ID != e.FactoryAppID {
		return false, &StopError{Reason: fmt.Sprintf("the factory key belongs to App %d, not %d", app.ID, e.FactoryAppID)}
	}
	in, err := e.readInstallation(ctx, e.Factory, "factory", e.FactoryInstallation, e.FactoryAppID)
	if err != nil {
		return false, err
	}
	snap.FactoryApp, snap.FactoryInstallation = appView(app), installationView(in)
	// The App's own settings are an allowlist: a permission the factory does not need, or one above its level, would
	// reach the installation when the owner accepts the pending request (SEC-2). An unknown level fails closed. Names
	// and levels come from the GET /app answer, so they are quoted (SEC-1). This runs first so its stops lead.
	needs := fgh.FactoryNeeds().Permissions
	appTooHigh := false
	for _, name := range slices.Sorted(maps.Keys(app.Permissions)) {
		have, want := app.Permissions[name], needs[name]
		if want != "" && permRank(have) <= permRank(want) {
			continue
		}
		appTooHigh = true
		*stops = append(*stops, &StopError{
			Reason:      fmt.Sprintf("the factory App's settings have %q (%q), more than the factory needs", name, have),
			OwnerAction: fmt.Sprintf("lower the factory App's %q permission to %s%s", name, levelName(want), settingsReminder),
		})
	}
	if cerr := fgh.CheckInstallation(in.toForge(), fgh.FactoryNeeds()); cerr != nil {
		var ie *fgh.InstallationError
		if !errors.As(cerr, &ie) {
			return false, cerr
		}
		for _, p := range ie.Problems {
			reason := fmt.Sprintf("the factory installation %d: %s %s", e.FactoryInstallation, p.Kind, p.Name)
			switch p.Kind {
			case fgh.ProblemPermissionMissing, fgh.ProblemPermissionTooLow, fgh.ProblemPermissionTooHigh:
				reason += fmt.Sprintf(" (has %s, needs %s)", levelName(p.Have), levelName(p.Want))
			}
			action := p.OwnerAction() + settingsReminder
			if p.Kind == fgh.ProblemPermissionTooHigh {
				// The same quoted form as the App-allowlist stop, so joinStops collapses the two.
				action = fmt.Sprintf("lower the factory App's %q permission to %s%s", p.Name, levelName(p.Want), settingsReminder)
			}
			switch p.Kind {
			case fgh.ProblemPermissionMissing, fgh.ProblemPermissionTooLow, fgh.ProblemEventMissing:
				if appTooHigh {
					// Accepting the pending request would also raise the installation past what the factory needs.
					action = "lower the factory App's settings first, then run again" + settingsReminder
				}
			}
			*stops = append(*stops, &StopError{Reason: reason, OwnerAction: action})
		}
	}
	e.stopOnDiffer(stops, "factory", e.FactoryInstallation, snap.FactoryApp, snap.FactoryInstallation, appTooHigh)

	// The auditor App holds Administration for the ruleset reads. Anything beyond Administration and Metadata is more
	// than the testbed needs (SEC-2), on the App and on its installation.
	aud, err := e.Auditor.App(ctx)
	if err != nil {
		return false, fmt.Errorf("read the auditor App: %w", err)
	}
	if aud.ID != e.AuditorAppID {
		return false, &StopError{Reason: fmt.Sprintf("the auditor key belongs to App %d, not %d", aud.ID, e.AuditorAppID)}
	}
	ain, err := e.readInstallation(ctx, e.Auditor, "auditor", e.AuditorInstallation, e.AuditorAppID)
	if err != nil {
		return false, err
	}
	snap.AuditorApp, snap.AuditorInstallation = appView(aud), installationView(ain)
	if ain.SuspendedAt != nil {
		*stops = append(*stops, &StopError{
			Reason:      fmt.Sprintf("the auditor installation %d is suspended", e.AuditorInstallation),
			OwnerAction: "unsuspend the auditor App's installation",
		})
	}
	appForbidden := false
	for _, v := range []struct {
		what  string
		perms map[string]string
	}{{"App", aud.Permissions}, {"installation", ain.Permissions}} {
		for _, perm := range slices.Sorted(maps.Keys(v.perms)) {
			if perm != "administration" && perm != "metadata" {
				if v.what == "App" {
					appForbidden = true
				}
				*stops = append(*stops, &StopError{
					Reason:      fmt.Sprintf("the auditor %s has the %q permission (%q), which the ruleset auditor must not hold", v.what, perm, v.perms[perm]),
					OwnerAction: "lower the auditor App to Administration and Metadata only (the tool never changes App settings)",
				})
			}
		}
	}
	e.stopOnDiffer(stops, "auditor", e.AuditorInstallation, snap.AuditorApp, snap.AuditorInstallation, appForbidden)
	return appTooHigh, nil
}

// readInstallation reads one installation and refuses an answer that is for another installation or another App.
func (e *Env) readInstallation(ctx context.Context, api AppAPI, name string, id, appID int64) (InstallationInfo, error) {
	in, err := api.Installation(ctx, id)
	if err != nil {
		return in, &StopError{Reason: fmt.Sprintf("the %s installation %d cannot be read: %v", name, id, err)}
	}
	if in.ID != id {
		return in, &StopError{Reason: fmt.Sprintf("the answer for the %s installation %d is for installation %d", name, id, in.ID)}
	}
	if in.AppID != appID {
		return in, &StopError{Reason: fmt.Sprintf("installation %d belongs to App %d, not the %s App %d", id, in.AppID, name, appID)}
	}
	return in, nil
}

// settingsReminder ends every owner action that points at App settings: the tool only reads them.
const settingsReminder = " (the tool never changes App settings)"

// stopOnDiffer adds a stop when an App's settings and its installation grant different things, in either direction.
// When the App's settings are themselves forbidden (settingsForbidden), accepting the pending request would raise the
// installation, so the owner is told to lower the settings first. Names come from API answers and are quoted.
func (e *Env) stopOnDiffer(stops *[]*StopError, name string, inst int64, app, in AppView, settingsForbidden bool) {
	perms, events := diffViews(app, in)
	if len(perms) == 0 && len(events) == 0 {
		return
	}
	action := fmt.Sprintf("accept the pending permission request on the %s App's installation%s", name, settingsReminder)
	if settingsForbidden {
		action = fmt.Sprintf("lower the %s App's settings first, then run again%s", name, settingsReminder)
	}
	*stops = append(*stops, &StopError{
		Reason:      fmt.Sprintf("the %s App's settings and its installation %d differ: permissions [%s], events [%s]", name, inst, quoteAll(perms), quoteAll(events)),
		OwnerAction: action,
	})
}

func quoteAll(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = strconv.Quote(n)
	}
	return strings.Join(q, " ")
}

// diffViews returns the sorted permission names whose level differs between the two views (a name on one side only
// counts) and the sorted, de-duplicated events that only one view lists.
func diffViews(a, b AppView) (perms, events []string) {
	for name, level := range a.Permissions {
		if other, ok := b.Permissions[name]; !ok || other != level {
			perms = append(perms, name)
		}
	}
	for name := range b.Permissions {
		if _, ok := a.Permissions[name]; !ok {
			perms = append(perms, name)
		}
	}
	as, bs := eventSet(a.Events), eventSet(b.Events)
	for ev := range as {
		if _, ok := bs[ev]; !ok {
			events = append(events, ev)
		}
	}
	for ev := range bs {
		if _, ok := as[ev]; !ok {
			events = append(events, ev)
		}
	}
	slices.Sort(perms)
	slices.Sort(events)
	return slices.Compact(perms), slices.Compact(events)
}

func eventSet(events []string) map[string]struct{} {
	m := make(map[string]struct{}, len(events))
	for _, ev := range events {
		m[ev] = struct{}{}
	}
	return m
}

// permRank orders permission levels; any level the tool does not know ranks above admin, so it fails closed.
func permRank(level string) int {
	switch level {
	case "read":
		return 1
	case "write":
		return 2
	case "admin":
		return 3
	}
	return 4
}

func levelName(level string) string {
	if level == "" {
		return "none"
	}
	return level
}

// readMergeQueue runs serve's two merge-queue reads with the factory App's installation token. A non-200 or a GraphQL
// error on either one stops the setup.
func (e *Env) readMergeQueue(ctx context.Context) error {
	owner := "grant the factory App Merge queues: read and accept the pending permission request on the installation"
	for _, q := range []struct{ name, text string }{{"merge queue", mergeGroupsRead}, {"merged pull requests", observedMergesRead}} {
		status, body, err := e.Factory.GraphQL(ctx, e.FactoryInstallation, q.text, map[string]any{"o": e.Target.Owner, "n": e.Target.Name, "b": queueBranch})
		if err != nil {
			return &StopError{Reason: "the " + q.name + " read could not be made: " + err.Error(), OwnerAction: owner}
		}
		if status != http.StatusOK {
			return &StopError{Reason: fmt.Sprintf("the %s read answered HTTP %d", q.name, status), OwnerAction: owner}
		}
		var r struct {
			Errors []struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err = json.Unmarshal(body, &r); err != nil {
			return &StopError{Reason: "the " + q.name + " read answered something that is not JSON", OwnerAction: owner}
		}
		if len(r.Errors) > 0 {
			return &StopError{Reason: "the " + q.name + " read answered a GraphQL error of type " + strings.TrimSpace(r.Errors[0].Type), OwnerAction: owner}
		}
	}
	return nil
}

func (e *Env) writeSnapshot(s *Snapshot) error {
	if err := os.MkdirAll(e.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encode snapshot: %w", err)
	}
	if err = os.WriteFile(filepath.Join(e.StateDir, SnapshotFile), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	return nil
}

// LoadSnapshot reads the saved snapshot.
func LoadSnapshot(dir string) (*Snapshot, error) {
	data, err := os.ReadFile(filepath.Join(dir, SnapshotFile))
	if err != nil {
		return nil, fmt.Errorf("read snapshot: %w", err)
	}
	var s Snapshot
	if err = json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse snapshot: %w", err)
	}
	return &s, nil
}

// LabelSet is the snapshot's labels as a set, never nil.
func (s *Snapshot) LabelSet() map[string]bool {
	m := make(map[string]bool, len(s.Labels))
	for _, l := range s.Labels {
		m[l] = true
	}
	return m
}

// SetupResult is what Setup made.
type SetupResult struct {
	ControlIssue int
	RulesetID    string
}

// Setup runs the preflight, then makes the control issue and the ruleset through the Guard, then reads the merge queue
// again. If that read now fails it stops, keeps the ledger and does not undo anything.
func (e *Env) Setup(ctx context.Context) (SetupResult, error) {
	var res SetupResult
	if hasDone(e.Guard.Ledger, ActCreateRuleset) {
		return res, errors.New("the ledger already holds a ruleset: run undo first")
	}
	snap, err := e.Preflight(ctx)
	if err != nil {
		return res, err
	}
	// With no merge_group trigger and guard step on main, a queued probe or a hand-made PR could not get its required
	// checks on the merge group commit and would time out of the queue. Preflight only warns; Setup must not change
	// anything until the ci.yml has landed.
	if !snap.CIHasProbeGuard {
		return res, &StopError{
			Reason:      fmt.Sprintf("main's ci.yml has no merge_group trigger or no %q step in the dco job", ProbeGuardStep),
			OwnerAction: "land the ci.yml merge_group trigger and the dogfood probe guard step on main first, then run setup again",
		}
	}
	e.Guard.SnapshotLabels = snap.LabelSet()
	for _, w := range snap.Warnings {
		e.printf("warning: %s\n", w)
	}
	// A retry after a failed ruleset create must not open a second control issue.
	if latestID(e.Guard.Ledger, ActCreateIssue) == "" {
		issue := map[string]string{
			"title": ControlIssueTitle,
			"body":  "Admins post `/lightsout halt` and `/lightsout resume` here. Made by testbeds/dogfood (WI-40); `dogfood undo` closes it.",
		}
		body, merr := json.Marshal(issue)
		if merr != nil {
			return res, fmt.Errorf("encode issue: %w", merr)
		}
		if _, err = e.Guard.Do(ctx, http.MethodPost, e.repoPath("/issues"), body); err != nil {
			return res, fmt.Errorf("create the control issue: %w", err)
		}
	}
	res.ControlIssue, _ = strconv.Atoi(latestID(e.Guard.Ledger, ActCreateIssue))
	rs, err := RulesetBody()
	if err != nil {
		return res, err
	}
	if _, err = e.Guard.Do(ctx, http.MethodPost, e.repoPath("/rulesets"), rs); err != nil {
		return res, fmt.Errorf("create the ruleset: %w", err)
	}
	res.RulesetID = latestID(e.Guard.Ledger, ActCreateRuleset)
	e.printf("control issue #%d, ruleset %s\n", res.ControlIssue, res.RulesetID)
	if err = e.readMergeQueue(ctx); err != nil {
		return res, fmt.Errorf("the merge queue cannot be read now that the queue is on; the ledger is kept and nothing was undone: %w", err)
	}
	return res, nil
}

// latestID is the ID of the newest done entry of the action.
func latestID(l *Ledger, action string) string {
	es := l.Entries()
	for i := len(es) - 1; i >= 0; i-- {
		if es[i].Action == action && es[i].Status == StatusDone {
			return es[i].ID
		}
	}
	return ""
}

func hasDone(l *Ledger, action string) bool {
	for _, e := range l.Entries() {
		if e.Action == action && e.Status == StatusDone {
			return true
		}
	}
	return false
}

// Undo reverses the ledger, newest first, and deletes the verify labels made since setup.
func (e *Env) Undo(ctx context.Context) error {
	if snap, err := LoadSnapshot(e.StateDir); err == nil {
		e.Guard.SnapshotLabels = snap.LabelSet()
	}
	err := e.Guard.UndoAll(ctx)
	e.printf("undo finished; ledger:\n")
	e.printLedger()
	return err
}

func (e *Env) printLedger() {
	if e.Out == nil {
		return
	}
	w := tabwriter.NewWriter(e.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SEQ\tAT\tACTION\tTARGET\tID\tSTATUS")
	for _, en := range e.Guard.Ledger.Entries() {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", en.Seq, en.At.Format(time.RFC3339), en.Action, en.Target, en.ID, en.Status)
	}
	_ = w.Flush()
}

// Status prints the ledger, the live ruleset and any open or queued probe pull requests.
func (e *Env) Status(ctx context.Context) error {
	e.printLedger()
	for _, en := range e.Guard.Ledger.Entries() {
		if en.Action != ActCreateRuleset || en.Status != StatusDone {
			continue
		}
		data, err := e.GH.Do(ctx, http.MethodGet, e.repoPath("/rulesets/"+en.ID), nil)
		if err != nil {
			e.printf("ruleset %s: %v\n", en.ID, err)
			continue
		}
		e.printf("live ruleset %s:\n%s\n", en.ID, strings.TrimSpace(string(data)))
	}
	var prs []struct {
		Number int `json:"number"`
		Head   struct {
			Ref string `json:"ref"`
		} `json:"head"`
	}
	if err := e.get(ctx, "/pulls?state=open&per_page=100", &prs); err != nil {
		return fmt.Errorf("list pull requests: %w", err)
	}
	open := 0
	for _, p := range prs {
		if strings.HasPrefix(p.Head.Ref, ProbePrefix) {
			open++
			e.printf("open probe pull request #%d (%s)\n", p.Number, p.Head.Ref)
		}
	}
	data, err := e.GH.GraphQL(ctx, queueQuery, map[string]any{"o": e.Target.Owner, "n": e.Target.Name})
	if err != nil {
		return fmt.Errorf("read the merge queue: %w", err)
	}
	e.printf("open probe pull requests: %d\nmerge queue: %s\n", open, strings.TrimSpace(string(data)))
	return nil
}
