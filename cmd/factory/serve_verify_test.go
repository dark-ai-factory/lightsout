// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

const (
	auditorAppID   = "777"
	auditorInstall = "55"
	// factoryInstallationID is the installation the serve rig's install config names.
	factoryInstallationID = "42"
	prHeadSHA             = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	prBaseSHA             = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	verifyCheckName       = "lightsout/verify"
	merge77Rules          = `[{"type":"merge_queue","ruleset_id":77,"parameters":{"merge_method":"MERGE","grouping_strategy":"ALLGREEN"}}]`
	goodRules             = `[{"type":"merge_queue","ruleset_id":77,"parameters":{"merge_method":"MERGE","grouping_strategy":"ALLGREEN"}},` +
		`{"type":"required_status_checks","ruleset_id":77,"parameters":{"required_status_checks":[{"context":"lightsout/verify","integration_id":12345}]}}]`
	queuedCandidate  = "cccccccccccccccccccccccccccccccccccccccc"
	deliveryTemplate = "00000000-0000-0000-0000-%012d"
)

// jwtIssuer is the iss claim of a Bearer JWT, or "".
func jwtIssuer(authorization string) string {
	parts := strings.Split(strings.TrimPrefix(authorization, "Bearer "), ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var c struct {
		Iss string `json:"iss"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return ""
	}
	return c.Iss
}

// verifyRoutes are the routes the verify orchestrator reads for pull request 9 of repository 7.
func (f *fakeGitHub) verifyRoutes(mux *http.ServeMux) {
	notFound := func(w http.ResponseWriter, msg string) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"`+msg+`"}`)
	}
	mux.HandleFunc("GET /repositories/7", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":7,"name":"app","owner":{"login":"acme"},"default_branch":"main"}`)
	})
	mux.HandleFunc("GET /repositories/7/branches/main", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"name":"main","protected":true}`)
	})
	mux.HandleFunc("GET /repositories/7/rules/branches/main", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		rules := f.rules
		f.mu.Unlock()
		_, _ = io.WriteString(w, rules)
	})
	mux.HandleFunc("GET /repositories/7/rulesets/{n}", func(w http.ResponseWriter, r *http.Request) {
		// Only the auditor's token sees the bypass list, as on GitHub, unless a test makes the fake show an empty list to
		// every token (what a reader that may not write the ruleset can get, which is not evidence of an empty list).
		f.mu.Lock()
		showEmpty := f.emptyBypassToAll
		f.mu.Unlock()
		if showEmpty || r.Header.Get("Authorization") == "Bearer "+installationToken(github.AuditorPermissions()) {
			fmt.Fprintf(w, `{"id":%s,"enforcement":"active","bypass_actors":[]}`, r.PathValue("n"))
			return
		}
		fmt.Fprintf(w, `{"id":%s,"enforcement":"active"}`, r.PathValue("n"))
	})
	mux.HandleFunc("GET /repositories/7/branches/main/protection", func(w http.ResponseWriter, _ *http.Request) {
		notFound(w, "Branch not protected")
	})
	mux.HandleFunc("GET /repositories/7/pulls/9", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"number":9,"state":"open","merged":false,"draft":false,"user":{"id":31,"login":"alice","type":"User"},`+
			`"head":{"ref":"feature","sha":%q,"repo":{"id":7}},"base":{"ref":"main","sha":%q,"repo":{"id":7}}}`, prHeadSHA, prBaseSHA)
	})
	mux.HandleFunc("GET /repositories/7/issues/comments/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		body := f.commentBody
		f.mu.Unlock()
		if body == "" {
			body = "/lightsout approve-lights-on " + prHeadSHA
		}
		fmt.Fprintf(w, `{"id":%s,"node_id":"I_9","user":{"id":31,"login":"alice","type":"User"},"body":%q,`+
			`"created_at":"2026-06-01T12:00:00Z","issue_url":"https://api.github.com/repos/acme/app/issues/9"}`, r.PathValue("id"), body)
	})
	mux.HandleFunc("GET /app/installations/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		perms, app := f.installPerms, f.auditorApp
		if r.PathValue("id") == factoryInstallationID {
			perms, app = f.factoryPerms, f.appID
		}
		events, suspended := f.factoryEvents, f.factorySuspended
		f.mu.Unlock()
		doc := map[string]any{"id": json.Number(r.PathValue("id")), "app_id": json.Number(app), "permissions": perms, "repository_selection": "selected"}
		if r.PathValue("id") == factoryInstallationID {
			doc["events"] = events
			if suspended != "" {
				doc["suspended_at"] = suspended
			}
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("GET /repositories/7/commits/{sha}/check-runs", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		var out []map[string]any
		for _, run := range f.runs {
			if run["head_sha"] == r.PathValue("sha") {
				out = append(out, run)
			}
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(out), "check_runs": out})
	})
	mux.HandleFunc("GET /repositories/7/actions/runs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"total_count":0,"workflow_runs":[]}`)
	})
	mux.HandleFunc("POST /repositories/7/issues/{n}/labels", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		gate := f.labelGate
		if gate != nil && f.labelArrived != nil {
			close(f.labelArrived)
			f.labelArrived = nil
		}
		f.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		f.record(r)
		n, _ := strconv.Atoi(r.PathValue("n"))
		var in struct {
			Labels []string `json:"labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.labels[n] = append(f.labels[n], in.Labels...)
		all := slices.Clone(f.labels[n])
		f.mu.Unlock()
		out := make([]map[string]string, len(all))
		for i, l := range all {
			out[i] = map[string]string{"name": l}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		notFound(w, "Not Found")
		f.mu.Lock()
		f.missed = append(f.missed, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
	})
}

func (f *fakeGitHub) allSeen() []seenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.all)
}

func (f *fakeGitHub) runsOn(sha string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, r := range f.runs {
		if r["head_sha"] == sha && r["name"] == verifyCheckName {
			out = append(out, r)
		}
	}
	return out
}

// withAuditor turns the auditor on in the rig: a second App and key, with its flags set.
func (r *serveRig) withAuditor() {
	r.t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		r.t.Fatal(err)
	}
	p := filepath.Join(r.t.TempDir(), "auditor.pem")
	if err = os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.opts.auditorAppID, r.opts.auditorInstallationID, r.opts.auditorKeyFile = auditorAppID, auditorInstall, p
	r.gh.mu.Lock()
	r.gh.auditorApp, r.gh.auditorReports = auditorAppID, auditorAppID
	r.gh.mu.Unlock()
}

// deliver sends one signed webhook under a fresh delivery ID.
func (r *serveRig) deliver(run *running, event, body string) {
	r.t.Helper()
	if got := post(r.t, run.base, event, fmt.Sprintf(deliveryTemplate, r.deliveries.Add(1)), body); got != http.StatusOK && got != http.StatusAccepted {
		r.t.Fatalf("%s delivery = %d", event, got)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// repoRowExists reports whether the verify repository row of repository 7 has been written.
func repoRowExists(t *testing.T, st store.Store) bool {
	t.Helper()
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		_, gerr := tx.Get(ctx, store.KindVerify, "7/repo")
		return gerr
	})
	return err == nil
}

// prRowLabel is the verify label the committed row of pull request 9 of repository 7 records, and whether the row
// exists. The label is "" until a pull request pass has recorded one, because a row can also exist with an empty label
// (a merge records one, internal/verify/repo.go recordMerge).
func prRowLabel(t *testing.T, st store.Store) (label string, exists bool) {
	t.Helper()
	var row store.Row
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindVerify, "7/n9")
		return gerr
	})
	if errors.Is(err, store.ErrNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Label string `json:"label"`
	}
	if err = json.Unmarshal(row.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p.Label, true
}

// waitPRPass waits until a pull request pass of pull request 9 has recorded a label in its row. That happens only after
// the label write returns, which is after the admission check write of the same re-read, so a test that reads the fake
// GitHub after this sees both, which waiting for the first check run does not guarantee (WI-18ae).
func (r *serveRig) waitPRPass(run *running) {
	r.t.Helper()
	eventually(r.t, "the pull request pass to record a label", func() bool {
		label, _ := prRowLabel(r.t, run.app.st)
		return label != ""
	})
}

// warmAndDeliverOpen runs the repository pass and delivers the pull request opened hint: a push hint first (a cold
// start stalls, WI-18o), then a pull_request hint. It does not wait for the pull request pass.
func (r *serveRig) warmAndDeliverOpen(run *running) {
	r.t.Helper()
	r.gh.mu.Lock()
	r.gh.issues[9] = fakeIssue{pr: true}
	r.gh.mu.Unlock()
	r.deliver(run, "push", `{"installation":{"id":42},"repository":{"id":7},"ref":"refs/heads/main","after":"`+prBaseSHA+`"}`)
	eventually(r.t, "the repository pass", func() bool { return repoRowExists(r.t, run.app.st) })
	r.deliver(run, "pull_request", `{"action":"opened","installation":{"id":42},"repository":{"id":7},"pull_request":{"id":9000,"number":9}}`)
}

// warmAndOpen runs the repository pass and a pull request pass, and waits for the pull request pass to commit, so the
// admission check and the label are both written.
func (r *serveRig) warmAndOpen(run *running) []map[string]any {
	r.t.Helper()
	r.warmAndDeliverOpen(run)
	r.waitPRPass(run)
	return r.gh.runsOn(prHeadSHA)
}

func TestServe_VerifyWritesAdmissionCheckWithWriterToken_PIP2(t *testing.T) { // PIP-2, WI-18ae
	t.Parallel()
	r := newServeRig(t)
	run := r.start(listen(t))
	runs := r.warmAndOpen(run)
	if len(runs) == 0 {
		t.Fatal("no admission check on the head")
	}
	out, _ := runs[0]["output"].(map[string]any)
	if runs[0]["conclusion"] != "failure" || !strings.Contains(fmt.Sprint(out["title"]), "Install rules refused") {
		t.Errorf("check = %v, want a failure naming the refused install rules", runs[0])
	}
	writeTok := "Bearer " + installationToken(github.WritePermissions())
	labelTok := "Bearer " + installationToken(github.LabelPermissions())
	checkWrites, labelWrites := 0, 0
	for _, q := range r.gh.allSeen() {
		if q.Method != http.MethodPost {
			continue
		}
		want := writeTok
		switch q.Path {
		case "/repositories/7/check-runs":
			checkWrites++
		case "/repositories/7/issues/9/labels":
			labelWrites++
			want = labelTok // pull_requests:write lives on the label token only (SEC-3)
		default:
			continue
		}
		if q.Auth != want {
			t.Errorf("%s %s carried %q, want %q", q.Method, q.Path, q.Auth, want)
		}
	}
	if got := r.gh.unexpectedRequests(); len(got) > 0 {
		t.Logf("requests no fake route answered: %v", got)
	}
	if checkWrites < 1 {
		t.Errorf("%d check run writes seen, want at least one with the write token", checkWrites)
	}
	if labelWrites < 1 {
		t.Errorf("%d label writes seen, want at least one with the write token", labelWrites)
	}
	r.gh.mu.Lock()
	labels := slices.Clone(r.gh.labels[9])
	r.gh.mu.Unlock()
	if !slices.Contains(labels, verify.LabelPrefix+"blocked") {
		t.Errorf("labels on pull request 9 = %v, want %q", labels, verify.LabelPrefix+"blocked")
	}
}

// TestServe_PRRowCommitsAfterLabelWrite_PIP2 guards the production ordering that waitPRPass relies on: the pull request
// row commits only after the label write returns (internal/verify/member.go labelFor, then applyWork).
func TestServe_PRRowCommitsAfterLabelWrite_PIP2(t *testing.T) { // PIP-2, NFR-5, WI-18ae
	t.Parallel()
	r := newServeRig(t)
	gate := make(chan struct{})
	arrived := make(chan struct{})
	r.gh.mu.Lock()
	r.gh.labelGate = gate
	r.gh.labelArrived = arrived
	r.gh.mu.Unlock()
	run := r.start(listen(t))
	// Registered after start so it runs before the server's cleanup (LIFO): shutdown never waits on a held handler.
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	r.warmAndDeliverOpen(run)
	select {
	case <-arrived:
	case <-time.After(15 * time.Second):
		t.Fatal("the label write never reached the fake GitHub")
	}
	// The label write is now in flight and held. This rig has no candidates, so only the pull request pass writes the row.
	if label, exists := prRowLabel(t, run.app.st); exists {
		t.Fatalf("pull request row exists (label %q) while its label write is held: the row committed while its label write was still in flight, so waitPRPass does not cover the label", label)
	}
	release()
	r.waitPRPass(run)
	if got, _ := prRowLabel(t, run.app.st); got != "blocked" {
		t.Errorf("row label = %q, want blocked", got)
	}
	r.gh.mu.Lock()
	labels := slices.Clone(r.gh.labels[9])
	r.gh.mu.Unlock()
	if !slices.Contains(labels, verify.LabelPrefix+"blocked") {
		t.Errorf("labels on pull request 9 = %v, want %q", labels, verify.LabelPrefix+"blocked")
	}
}

func (f *fakeGitHub) unexpectedRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.missed)
}

// stop stops the server and waits for the loop to end, so a test can read what it did without a race.
func (r *serveRig) stop(run *running) {
	r.t.Helper()
	run.cancel()
	if err := <-run.done; err != nil {
		r.t.Fatalf("Run after cancel = %v", err)
	}
	run.done <- nil // the cleanup waits on the channel too
}

func (f *fakeGitHub) auditorRequests() []tokenBody {
	var out []tokenBody
	for _, q := range f.tokenRequests() {
		if cmp.Equal(q.Permissions, github.AuditorPermissions()) {
			out = append(out, q)
		}
	}
	return out
}

func TestServe_AuditorTokenIsPerRepoAndAdminOnly_SEC2(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	r.withAuditor()
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	reqs := r.gh.auditorRequests()
	if len(reqs) != 2 {
		t.Fatalf("%d auditor token requests, want one per repository: %+v", len(reqs), reqs)
	}
	var repos []int64
	for _, q := range reqs {
		if len(q.RepositoryIDs) != 1 || q.Installation != auditorInstall {
			t.Errorf("auditor token request = %+v, want one repository of installation %s", q, auditorInstall)
		}
		want := map[string]string{"metadata": "read", "administration": "write"}
		if diff := cmp.Diff(want, q.Permissions); diff != "" {
			t.Errorf("permissions (-want +got):\n%s", diff)
		}
		repos = append(repos, q.RepositoryIDs...)
	}
	slices.Sort(repos)
	if diff := cmp.Diff([]int64{7, 8}, repos); diff != "" {
		t.Errorf("repositories (-want +got):\n%s", diff)
	}
	// The factory's own two tokens are unchanged, and none of them is administration:write.
	for _, q := range r.gh.tokenRequests() {
		if q.Installation == "42" && q.Permissions["administration"] == "write" {
			t.Errorf("the factory installation asked for administration:write: %+v", q)
		}
	}
	if !strings.Contains(r.logs.String(), `"repository_selection":"selected"`) {
		t.Error("the auditor installation's repository selection was not logged")
	}
}

func TestServe_AuditorTokenUsedOnlyForRulesetGETs_SEC2(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	r.withAuditor()
	r.gh.mu.Lock()
	r.gh.rules = merge77Rules
	r.gh.mu.Unlock()
	run := r.start(listen(t))
	r.warmAndOpen(run)
	r.stop(run)
	auditorTok := "Bearer " + installationToken(github.AuditorPermissions())
	if auditorTok == "Bearer "+installationToken(github.WritePermissions()) || auditorTok == "Bearer "+installationToken(github.ReadPermissions()) {
		t.Fatal("the token sets give the same token: this test cannot tell them apart")
	}
	rulesetGETs, branchGETs := 0, 0
	for _, q := range r.gh.allSeen() {
		if q.Auth == auditorTok {
			if q.Method != http.MethodGet || q.Path != "/repositories/7/rulesets/77" {
				t.Errorf("the auditor token went with %s %s", q.Method, q.Path)
			}
			rulesetGETs++
		}
		if q.Method == http.MethodGet && q.Path == "/repositories/7/branches/main" {
			branchGETs++
		}
	}
	if rulesetGETs == 0 {
		t.Fatal("the auditor token was never used: the ruleset was read without bypass_actors")
	}
	es, err := run.app.st.Decisions().Read(t.Context(), 1, 10000)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	for i := range es {
		if es[i].Action == audit.ActionPrivilegedRead && es[i].Target == "ruleset-auditor:branch-rules" {
			reads++
		}
	}
	if reads == 0 || reads != branchGETs {
		t.Errorf("%d privileged-read records for %d BranchRules reads, want one each", reads, branchGETs)
	}
}

func TestServe_AuditorSameAppOrKeyAsFactoryRefused_SEC2(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(r *serveRig)
	}{
		{"the same key", func(r *serveRig) { r.opts.auditorKeyFile = r.opts.privateKeyFile }},
		{"GET /app answers the factory's ID", func(r *serveRig) {
			r.gh.mu.Lock()
			r.gh.auditorReports = serveAppID
			r.gh.mu.Unlock()
		}},
		{"GET /app answers another ID than the flag", func(r *serveRig) {
			r.gh.mu.Lock()
			r.gh.auditorReports = "888"
			r.gh.mu.Unlock()
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newServeRig(t)
			r.withAuditor()
			tc.setup(r)
			app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
			if err == nil {
				_ = app.close()
				t.Fatal("buildServe accepted the auditor")
			}
			if n := len(r.gh.auditorRequests()); n != 0 {
				t.Errorf("%d auditor tokens were minted", n)
			}
		})
	}
}

func TestServe_AuditorInstallationExtraPermissionsRefused_SEC2(t *testing.T) {
	t.Parallel()
	tests := map[string]map[string]string{
		"contents write":       {"metadata": "read", "administration": "write", "contents": "write"},
		"checks write":         {"metadata": "read", "administration": "write", "checks": "write"},
		"metadata write":       {"metadata": "write", "administration": "write"},
		"no administration":    {"metadata": "read"},
		"administration admin": {"metadata": "read", "administration": "admin"},
	}
	for name, perms := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newServeRig(t)
			r.withAuditor()
			r.gh.mu.Lock()
			r.gh.installPerms = perms
			r.gh.mu.Unlock()
			app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
			if err == nil {
				_ = app.close()
				t.Fatal("buildServe accepted the installation")
			}
			if !strings.Contains(err.Error(), "auditor") {
				t.Errorf("error %q does not name the auditor", err)
			}
			if n := len(r.gh.auditorRequests()); n != 0 {
				t.Errorf("%d auditor tokens were minted", n)
			}
		})
	}
}

func TestServe_PartialAuditorFlagsAreUsageErrors(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(o *serveOptions){
		"only the app":          func(o *serveOptions) { o.auditorAppID = auditorAppID },
		"only the installation": func(o *serveOptions) { o.auditorInstallationID = auditorInstall },
		"only the key":          func(o *serveOptions) { o.auditorKeyFile = "k.pem" },
		"app and key":           func(o *serveOptions) { o.auditorAppID, o.auditorKeyFile = auditorAppID, "k.pem" },
		"installation and key":  func(o *serveOptions) { o.auditorInstallationID, o.auditorKeyFile = auditorInstall, "k.pem" },
		"a non-numeric app": func(o *serveOptions) {
			o.auditorAppID, o.auditorInstallationID, o.auditorKeyFile = "x", auditorInstall, "k.pem"
		},
		"a non-numeric installation": func(o *serveOptions) {
			o.auditorAppID, o.auditorInstallationID, o.auditorKeyFile = auditorAppID, "0", "k.pem"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newServeRig(t)
			set(&r.opts)
			if msg := r.opts.problem(); !strings.Contains(msg, "auditor") {
				t.Errorf("problem() = %q, want a usage error about the auditor flags", msg)
			}
		})
	}
	r := newServeRig(t)
	r.withAuditor()
	if msg := r.opts.problem(); msg != "" {
		t.Errorf("a full set of auditor flags: problem() = %q", msg)
	}
}

func TestServe_NoAuditorWarnsLightsOn_SEC2(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	if !strings.Contains(r.logs.String(), "rules_auditor_not_configured") {
		t.Errorf("no warning that the auditor is missing:\n%s", r.logs.String())
	}
	if n := len(r.gh.auditorRequests()); n != 0 {
		t.Errorf("%d auditor tokens were minted without an auditor", n)
	}
}

func TestServe_TasksIncludeRevokeHalted_SEC6(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	var names []string
	for _, task := range app.tasks {
		names = append(names, task.Name)
	}
	if !slices.Contains(names, "verify-revoke-halted") || !slices.Contains(names, "repair-subjects") {
		t.Errorf("tasks = %v, want verify-revoke-halted among them", names)
	}
}

func TestServe_NoVerifyVerbsUntilWI36c(t *testing.T) {
	t.Parallel()
	// Every change verb of the verifier and of the activator stays an unknown verb until WI-36c wires them.
	var verbs []string
	for _, v := range (&verify.Verifier{}).Verbs() {
		verbs = append(verbs, v.Name)
	}
	verbs = append(verbs, activation.VerbName)
	if len(verbs) != 3 {
		t.Fatalf("verbs = %v, want the two verify verbs and the activation verb", verbs)
	}
	for _, verb := range verbs {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()
			r := newServeRig(t)
			r.gh.mu.Lock()
			r.gh.issues[9] = fakeIssue{pr: true}
			r.gh.commentBody = "/lightsout " + verb + " " + prHeadSHA
			r.gh.mu.Unlock()
			run := r.start(listen(t))
			r.deliver(run, "issue_comment", `{"action":"created","installation":{"id":42},"repository":{"id":7},"issue":{"id":1009,"number":9},"comment":{"id":77}}`)
			eventually(t, "the comment to be routed", func() bool { return strings.Contains(r.logs.String(), `"comment_no_action"`) })
			if !strings.Contains(r.logs.String(), `"reply":"unknown-verb"`) {
				t.Errorf("%s was not an unknown verb:\n%s", verb, r.logs.String())
			}
		})
	}
}

func TestRulesByRepo_MissingRepoRefused_SEC2(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	t.Cleanup(srv.Close)
	tok := staticTokens("token")
	reader, err := github.New(github.Config{BaseURL: srv.URL + "/", Tokens: tok, Clock: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	a, err := github.NewRulesAuditor(github.AuditorConfig{BaseURL: srv.URL + "/", TokenProvider: tok, Reader: reader, Clock: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	rules := rulesByRepo{"8": a} // an auditor for repository 8 only
	if got, err := rules.BranchRules(t.Context(), "7", "main"); err == nil {
		t.Errorf("BranchRules = %+v, want an error for a repository with no auditor", got)
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("%d requests reached the forge: a repository with no auditor must not fall back to another token", n)
	}
}

// TestServe_VerifyWatchesFromServeStart_SEC2 starts serve on a clock whose first reading (the one buildServe takes at
// its start) is a day old. The repository row's watched-since time must then be a day old too: serve passed that start
// as the verifier's WatchFrom, so a merge that landed while the factory was starting is not history.
func TestServe_VerifyWatchesFromServeStart_SEC2(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	began := time.Now().Add(-24 * time.Hour)
	var first atomic.Bool
	r.now = func() time.Time {
		if first.CompareAndSwap(false, true) {
			return began
		}
		return time.Now()
	}
	run := r.start(listen(t))
	r.gh.mu.Lock()
	r.gh.issues[9] = fakeIssue{pr: true}
	r.gh.mu.Unlock()
	r.deliver(run, "push", `{"installation":{"id":42},"repository":{"id":7},"ref":"refs/heads/main","after":"`+prBaseSHA+`"}`)
	eventually(t, "the repository pass", func() bool { return repoRowExists(t, run.app.st) })
	var row store.Row
	err := run.app.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindVerify, "7/repo")
		return gerr
	})
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		WatchedSince string `json:"watched_since"`
	}
	if err = json.Unmarshal(row.Payload, &p); err != nil {
		t.Fatal(err)
	}
	since, err := time.Parse(time.RFC3339Nano, p.WatchedSince)
	if err != nil {
		t.Fatalf("watched_since %q: %v", p.WatchedSince, err)
	}
	if since.After(began) {
		t.Errorf("watched since %s, want at or before the serve start %s: serve passed no WatchFrom", since, began)
	}
}

type staticTokens string

func (s staticTokens) Token(context.Context) (string, error) { return string(s), nil }

// repoRowMode is the rules mode and reasons the verify repository row of repository 7 records.
func repoRowMode(t *testing.T, st store.Store) (mode string, reasons []string) {
	t.Helper()
	var row store.Row
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		var gerr error
		row, gerr = tx.Get(ctx, store.KindVerify, "7/repo")
		return gerr
	})
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Mode    string   `json:"rules_mode"`
		Reasons []string `json:"rules_reasons"`
	}
	if err = json.Unmarshal(row.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p.Mode, p.Reasons
}

func TestServe_NoAuditorEmptyBypassListIsLightsOn_SEC2(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	r.gh.mu.Lock()
	r.gh.rules, r.gh.emptyBypassToAll = goodRules, true // the read token is shown "bypass_actors":[]
	r.gh.mu.Unlock()
	run := r.start(listen(t))
	r.gh.mu.Lock()
	r.gh.issues[9] = fakeIssue{pr: true}
	r.gh.mu.Unlock()
	r.deliver(run, "push", `{"installation":{"id":42},"repository":{"id":7},"ref":"refs/heads/main","after":"`+prBaseSHA+`"}`)
	eventually(t, "the repository pass", func() bool { return repoRowExists(t, run.app.st) })
	mode, reasons := repoRowMode(t, run.app.st)
	if mode != "lights-on" || !slices.Contains(reasons, "bypass-list-unknown") {
		t.Errorf("rules = %s %v, want lights-on with bypass-list-unknown: with no auditor an empty list is not evidence", mode, reasons)
	}
}

// seedPublishedPass writes the verify rows of pull request 9: a published pass on the candidate, and the repository row
// remembering its group.
func seedPublishedPass(t *testing.T, st store.Store, cand string) {
	t.Helper()
	prRow := `{"v":1,"pr":9,"node":"I_9","head":"` + prHeadSHA + `","candidates":[{"sha":"` + cand + `","state":"published","head":"` + prHeadSHA + `"}]}`
	repoRow := `{"v":1,"rules_mode":"dark","groups":[{"candidate":"` + cand + `","base":"` + prBaseSHA + `","members":[{"pr":9,"head":"` + prHeadSHA + `","candidate":"` + cand + `"}]}]}`
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		for id, payload := range map[string]string{"7/n9": prRow, "7/repo": repoRow} {
			row := store.Row{Kind: store.KindVerify, ID: id, Repo: "7", SchemaVersion: 1, Payload: []byte(payload)}
			if id == "7/n9" {
				row.CurrentRevision = prHeadSHA
			}
			if _, perr := tx.Put(ctx, row, 0, ""); perr != nil {
				return perr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// haltInstall moves the installation's halt state to halted (generation 1), as the control-issue halt does.
func haltInstall(t *testing.T, st store.Store) {
	t.Helper()
	err := st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		s, prev, lerr := halt.Load(ctx, tx, "42")
		if lerr != nil {
			return lerr
		}
		rev, rerr := halt.Revision("42", s.Epoch, 1)
		if rerr != nil {
			return rerr
		}
		payload, merr := json.Marshal(map[string]any{
			"v": 1, "epoch": s.Epoch, "generation": 1, "halted": true, "by": "github:1", "decision": "d1",
			"at": time.Now().UTC(), "installRevision": s.InstallRevision, "notice": map[string]string{"revision": "", "comment": ""},
		})
		if merr != nil {
			return merr
		}
		row := prev
		row.CurrentRevision, row.Payload = rev, payload
		_, perr := tx.Put(ctx, row, prev.Version, prev.CurrentRevision)
		return perr
	})
	if err != nil {
		t.Fatalf("halting: %v", err)
	}
}

func TestServe_RevokeHaltedTaskRevokesPublishedPass_SEC6(t *testing.T) {
	t.Parallel()
	const cand = queuedCandidate
	r := newServeRig(t)
	r.opts.repositories = stringList{"7"}
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.close() })
	var task loop.Task
	for _, tk := range app.tasks {
		if tk.Name == "verify-revoke-halted" {
			task = tk
		}
	}
	if task.Run == nil || task.Every != 2*time.Second {
		t.Fatalf("task = %q every %v, want verify-revoke-halted every 2s", task.Name, task.Every)
	}
	seedPublishedPass(t, app.st, cand)
	r.gh.mu.Lock()
	r.gh.runs = append(r.gh.runs, map[string]any{
		"id": 1, "name": verifyCheckName, "head_sha": cand, "status": "completed", "conclusion": "success",
		"started_at": "2026-06-01T12:00:00Z", "completed_at": "2026-06-01T12:00:00Z", "app": map[string]any{"id": 12345},
		"output": map[string]any{"title": "Lightsout verify: pass", "summary": "pass"},
	})
	r.gh.mu.Unlock()
	checkWrites := func() int {
		n := 0
		for _, q := range r.gh.requestsSeen() {
			if q.Method == http.MethodPost && q.Path == "/repositories/7/check-runs" {
				n++
			}
		}
		return n
	}
	// Not halted: the task writes nothing.
	if err = task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := checkWrites(); n != 0 {
		t.Fatalf("%d check runs written while running, want none", n)
	}
	// Halted: the published pass is superseded by a failure that says halted.
	haltInstall(t, app.st)
	if err = task.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeTok := "Bearer " + installationToken(github.WritePermissions())
	var found bool
	for _, q := range r.gh.requestsSeen() {
		if q.Method == http.MethodPost && q.Path == "/repositories/7/check-runs" {
			found = true
			if q.Auth != writeTok {
				t.Errorf("the revocation carried %q, want the write token", q.Auth)
			}
		}
	}
	if !found {
		t.Fatal("no check run was written after the halt")
	}
	runs := r.gh.runsOn(cand)
	last := runs[len(runs)-1]
	out, _ := last["output"].(map[string]any)
	if last["conclusion"] != "failure" || !strings.Contains(fmt.Sprint(out["summary"]), "halted") {
		t.Errorf("latest run on the candidate = %v, want a failure that says halted", last)
	}
}

func TestServe_GoodRulesStillBlockOnUnwiredStages_PIP2(t *testing.T) {
	t.Parallel()
	r := newServeRig(t)
	r.withAuditor()
	r.gh.mu.Lock()
	r.gh.rules, r.gh.queued = goodRules, queuedCandidate
	r.gh.mu.Unlock()
	run := r.start(listen(t))
	r.warmAndOpen(run)
	eventually(t, "the verdict on the candidate", func() bool { return len(r.gh.runsOn(queuedCandidate)) > 0 })
	runs := r.gh.runsOn(queuedCandidate)
	mode, reasons := repoRowMode(t, run.app.st)
	if mode == "refused" {
		t.Fatalf("setup: the rules are refused (%v): this test is about the stages after them", reasons)
	}
	last := runs[len(runs)-1]
	out, _ := last["output"].(map[string]any)
	if last["conclusion"] != "failure" || strings.Contains(fmt.Sprint(out["title"]), "Install rules refused") {
		t.Fatalf("check = %v, want a failure that is not the refused install", last)
	}
	text := fmt.Sprint(out["summary"])
	if !strings.Contains(text, "no-active-policy") && !strings.Contains(text, "reviewers-not-dispatched") {
		t.Errorf("summary does not name a later-stage reason:\n%s", text)
	}
	for _, c := range runs {
		if c["conclusion"] == "success" {
			t.Errorf("a success was written on the candidate: %v", c)
		}
	}
}

func TestServe_AdvisoryCandidateBlockedNoActivePolicy(t *testing.T) { // PIP-1, INTG-1, SEC-2
	t.Parallel()
	r := newServeRig(t)
	r.withAuditor()
	r.editInstall(func(doc string) string {
		return strings.Replace(doc, "contractDefaults:", `verify: { advisoryRepos: ["7"] }`+"\ncontractDefaults:", 1)
	})
	r.gh.mu.Lock()
	r.gh.rules, r.gh.queued = merge77Rules, queuedCandidate // a merge queue, and lightsout/verify not required
	r.gh.mu.Unlock()
	run := r.start(listen(t))
	r.warmAndOpen(run)
	eventually(t, "the verdict on the candidate", func() bool { return len(r.gh.runsOn(queuedCandidate)) > 0 })
	mode, reasons := repoRowMode(t, run.app.st)
	if mode != "advisory" {
		t.Fatalf("setup: rules = %s %v, want advisory", mode, reasons)
	}
	runs := r.gh.runsOn(queuedCandidate)
	last := runs[len(runs)-1]
	out, _ := last["output"].(map[string]any)
	text := fmt.Sprint(out["summary"])
	if last["conclusion"] != "failure" || !strings.Contains(text, "no-active-policy") || !strings.Contains(text, "this verdict does not gate the merge") {
		t.Fatalf("check = %v, want a failure naming no-active-policy and carrying the advisory note:\n%s", last, text)
	}
	for _, c := range runs {
		if c["conclusion"] == "success" {
			t.Errorf("a success was written on the candidate: %v", c)
		}
	}
	// serve wires noPlans until WI-19a, so no pull request here is a factory pull request and nothing would enqueue
	// under any mode: this loop is not the coverage. The enqueue gate is covered by TestVerify_AdvisoryNeverEnqueues
	// (with a control that does enqueue) and TestRulesMode_Enqueues.
	for _, q := range r.gh.graphqlSeen() {
		if strings.Contains(q.Query, "enqueuePullRequest") {
			t.Errorf("an enqueue request reached GitHub: %q", q.Query)
		}
	}
}

func TestServe_AdvisoryWithoutAuditorRefusesStart(t *testing.T) { // SEC-2, SEC-11
	t.Parallel()
	r := newServeRig(t) // no auditor flags
	r.editInstall(func(doc string) string {
		return strings.Replace(doc, "contractDefaults:", `verify: { advisoryRepos: ["7"] }`+"\ncontractDefaults:", 1)
	})
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err == nil {
		_ = app.close()
		t.Fatal("buildServe succeeded with an advisory repository and no ruleset auditor")
	}
	if !strings.Contains(err.Error(), "--github-auditor-") || !strings.Contains(err.Error(), "verify.advisoryRepos") {
		t.Errorf("error %q does not name verify.advisoryRepos and the --github-auditor-* flags", err)
	}
}

func TestServe_AdvisoryRepoMustBeInScope(t *testing.T) { // SEC-2
	t.Parallel()
	r := newServeRig(t)
	r.editInstall(func(doc string) string {
		return strings.Replace(doc, "contractDefaults:", `verify: { advisoryRepos: ["9"] }`+"\ncontractDefaults:", 1)
	})
	app, err := buildServe(t.Context(), r.opts, r.env(listen(t)))
	if err == nil {
		_ = app.close()
		t.Fatal("buildServe succeeded with an advisory repository that is not served")
	}
	if !strings.Contains(err.Error(), "verify.advisoryRepos") || !strings.Contains(err.Error(), "--repository") {
		t.Errorf("error %q does not name verify.advisoryRepos and --repository", err)
	}
}

func TestServe_AdvisoryWiredIntoVerify(t *testing.T) { // SEC-2
	t.Parallel()
	for name, advisory := range map[string]bool{"listed": true, "not listed": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newServeRig(t)
			r.withAuditor()
			if advisory {
				r.editInstall(func(doc string) string {
					return strings.Replace(doc, "contractDefaults:", `verify: { advisoryRepos: ["7"] }`+"\ncontractDefaults:", 1)
				})
			}
			r.gh.mu.Lock()
			r.gh.rules = merge77Rules // a merge queue, and lightsout/verify not required
			r.gh.mu.Unlock()
			run := r.start(listen(t))
			r.deliver(run, "push", `{"installation":{"id":42},"repository":{"id":7},"ref":"refs/heads/main","after":"`+prBaseSHA+`"}`)
			eventually(t, "the repository pass", func() bool { return repoRowExists(t, run.app.st) })
			mode, reasons := repoRowMode(t, run.app.st)
			want := "refused"
			if advisory {
				want = "advisory"
			}
			if mode != want {
				t.Errorf("rules = %s %v, want %s", mode, reasons, want)
			}
			if advisory && !strings.Contains(r.logs.String(), "verify_advisory_repos") {
				t.Error("serve did not log verify_advisory_repos")
			}
		})
	}
}

func TestServe_MemoryStoreNeedsLoopbackListen(t *testing.T) { // WI-12l memory-store-dev-guard
	t.Parallel()
	for _, listen := range []string{":8080", "0.0.0.0:8787", "[::]:8787", "localhost:8787", "8787", ""} {
		r := newServeRig(t)
		r.opts.listen = listen
		if msg := r.opts.problem(); msg == "" {
			t.Errorf("--listen %q was accepted with the memory store", listen)
		}
	}
	for _, listen := range []string{"127.0.0.1:0", "[::1]:0"} {
		r := newServeRig(t)
		r.opts.listen = listen
		if msg := r.opts.problem(); msg != "" {
			t.Errorf("--listen %q was refused: %s", listen, msg)
		}
	}
	// PostgreSQL keeps the audit chain, so it may listen anywhere.
	r := newServeRig(t)
	r.opts.store, r.opts.postgresURLFile, r.opts.listen = storePostgres, "pg-url", ":8080"
	if msg := r.opts.problem(); msg != "" {
		t.Errorf("--store postgres with --listen :8080 was refused: %s", msg)
	}
}
