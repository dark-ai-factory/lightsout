// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

// ---- GraphQL field errors never read as "never edited" or "never transferred" ----

func TestGraphQLFieldErrorsFailTheBatch(t *testing.T) { // SEC-10
	t.Parallel()
	tests := map[string]string{
		"lastEditedAt": `{"data":{"nodes":[{"__typename":"Issue","id":"I_7","number":7,"repository":{"databaseId":1000},"lastEditedAt":null,"timelineItems":{"nodes":[]}}]},
		  "errors":[{"type":"FORBIDDEN","message":"Resource not accessible","path":["nodes",0,"lastEditedAt"]}]}`,
		"timelineItems": `{"data":{"nodes":[{"__typename":"Issue","id":"I_7","number":7,"repository":{"databaseId":1000},"lastEditedAt":null,"timelineItems":null}]},
		  "errors":[{"type":"INTERNAL","message":"boom","path":["nodes",0,"timelineItems"]}]}`,
		"error without a path": `{"data":{"nodes":[{"__typename":"Issue","id":"I_7","lastEditedAt":null}]},"errors":[{"type":"NOT_FOUND","message":"x"}]}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.json(repoAPI+"/issues/7", issue7)
			f.json("/graphql", body)
			got, err := f.client().GetIssue(t.Context(), repoID, 7)
			if !errors.Is(err, forge.ErrIncomplete) || got.Number != 0 {
				t.Fatalf("GetIssue = %+v, %v, want ErrIncomplete and no issue", got, err)
			}
		})
	}
	t.Run("a whole node that is gone is tolerated", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.json("/graphql", `{"data":{"nodes":[null]},"errors":[{"type":"NOT_FOUND","message":"Could not resolve","path":["nodes",0]}]}`)
		if _, err := f.client().GetIssueByNodeID(t.Context(), "I_7"); !errors.Is(err, forge.ErrNotFound) {
			t.Fatalf("error = %v, want ErrNotFound", err)
		}
	})
}

// ---- blob size and content verification ----

func TestBlobWithoutAUsableSizeIsNotTrusted(t *testing.T) { // SEC-1
	t.Parallel()
	content := "* @alice\n"
	good := gitBlobSHA(content)
	for name, size := range map[string]string{"size 0": `"size":0,`, "no size": ``} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.commit(sha1a, sha1b)
			f.json(repoAPI+"/git/trees/"+sha1b, `{"sha":"x","truncated":false,"tree":[{"path":"CODEOWNERS","mode":"100644","type":"blob",`+size+`"sha":"`+good+`"}]}`)
			f.blob(content)
			got, err := f.client().ReadFile(t.Context(), repoID, sha1a, "CODEOWNERS")
			if !errors.Is(err, forge.ErrIncomplete) || got != nil {
				t.Fatalf("ReadFile = %q, %v, want ErrIncomplete: an unverifiable listing must not read as an empty file", got, err)
			}
		})
	}
	t.Run("the empty blob may have size 0 and reads empty", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.commit(sha1a, sha1b)
		f.json(repoAPI+"/git/trees/"+sha1b, `{"sha":"x","truncated":false,"tree":[{"path":"empty","mode":"100644","type":"blob","size":0,"sha":"`+gittree.EmptyBlobSHA+`"}]}`)
		got, err := f.client().ReadFile(t.Context(), repoID, sha1a, "empty")
		if err != nil || len(got) != 0 {
			t.Fatalf("ReadFile = %q, %v", got, err)
		}
	})
}

func TestBlobTamperingIsRefused(t *testing.T) { // SEC-1
	t.Parallel()
	content := "* @alice\n"
	good := gitBlobSHA(content)
	serve := func(t *testing.T, blobBody string) error {
		t.Helper()
		f := newFixtureServer(t)
		f.commit(sha1a, sha1b)
		f.json(repoAPI+"/git/trees/"+sha1b, treeJSON(false, entry{"CODEOWNERS", "100644", "blob", good, len(content)}))
		f.json(repoAPI+"/git/blobs/"+good, blobBody)
		_, err := f.client().ReadFile(t.Context(), repoID, sha1a, "CODEOWNERS")
		return err
	}
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	t.Run("same length, other bytes", func(t *testing.T) {
		t.Parallel()
		forged := "* @bobby\n"
		if len(forged) != len(content) {
			t.Fatal("test bug: lengths differ")
		}
		err := serve(t, fmt.Sprintf(`{"sha":%q,"size":%d,"encoding":"base64","content":%q}`, good, len(content), enc(forged)))
		if !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("error = %v, want ErrIncomplete from the git object ID check", err)
		}
	})
	t.Run("an answer for another blob ID", func(t *testing.T) {
		t.Parallel()
		other := gitBlobSHA("* @mallory\n")
		err := serve(t, fmt.Sprintf(`{"sha":%q,"size":%d,"encoding":"base64","content":%q}`, other, len("* @mallory\n"), enc("* @mallory\n")))
		if !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("error = %v, want ErrIncomplete: the answer's own ID differs from the one asked", err)
		}
	})
	t.Run("a declared size that differs from the listing", func(t *testing.T) {
		t.Parallel()
		err := serve(t, fmt.Sprintf(`{"sha":%q,"size":3,"encoding":"base64","content":%q}`, good, enc(content)))
		if !errors.Is(err, forge.ErrIncomplete) {
			t.Fatalf("error = %v, want ErrIncomplete", err)
		}
	})
}

// ---- conclusions ----

func TestCheckConclusionMapping(t *testing.T) { // PIP-2
	t.Parallel()
	cases := map[string]forge.CheckConclusion{
		"success": forge.ConclusionSuccess, "failure": forge.ConclusionFailure, "neutral": forge.ConclusionNeutral,
		"cancelled": forge.ConclusionCancelled, "skipped": forge.ConclusionSkipped, "timed_out": forge.ConclusionTimedOut,
		// Not successes, and not "neutral", which GitHub counts as passing for a required check.
		"stale": forge.ConclusionFailure, "action_required": forge.ConclusionFailure, "startup_failure": forge.ConclusionFailure,
		"something_new": forge.ConclusionFailure,
	}
	var runs []string
	i := 0
	ids := map[int]string{}
	for concl := range cases {
		i++
		ids[i] = concl
		runs = append(runs, fmt.Sprintf(`{"id":%d,"name":"c%d","head_sha":%q,"status":"completed","conclusion":%q,"app":{"id":1}}`, i, i, sha1c, concl))
	}
	i++
	ids[i] = ""
	runs = append(runs, fmt.Sprintf(`{"id":%d,"name":"c%d","head_sha":%q,"status":"in_progress","conclusion":null,"app":{"id":1}}`, i, i, sha1c))
	f := newFixtureServer(t)
	f.json(repoAPI+"/commits/"+sha1c+"/check-runs", fmt.Sprintf(`{"total_count":%d,"check_runs":[%s]}`, len(runs), strings.Join(runs, ",")))
	got, err := f.client().ListCheckRuns(t.Context(), repoID, sha1c)
	if err != nil || len(got) != len(runs) {
		t.Fatalf("ListCheckRuns = %d, %v", len(got), err)
	}
	for _, c := range got {
		var n int
		_, _ = fmt.Sscan(c.ID, &n)
		concl := ids[n]
		want, ok := cases[concl]
		if !ok {
			want = forge.ConclusionNone // the run still in progress
		}
		if c.Conclusion != want {
			t.Errorf("conclusion %q = %v, want %v", concl, c.Conclusion, want)
		}
	}
}

// ---- job evidence ----

func runsAndJob(f *fixtureServer, run string) {
	f.json(repoAPI+"/commits/"+sha1c+"/check-runs", `{"total_count":1,"check_runs":[{"id":901,"name":"test","head_sha":"`+sha1c+`","status":"completed","conclusion":"success","app":{"id":15368}}]}`)
	f.json(repoAPI+"/actions/runs", `{"total_count":1,"workflow_runs":[`+run+`]}`)
	f.json(repoAPI+"/actions/runs/9/jobs", `{"total_count":1,"jobs":[{"id":901,"run_id":9,"run_attempt":1,"name":"test","status":"completed","conclusion":"success","head_sha":"`+sha1c+`"}]}`)
}

func runJSON(path, referenced string) string {
	return `{"id":9,"event":"merge_group","head_sha":"` + sha1c + `","run_attempt":1,"path":"` + path + `","repository":{"id":1000}` + referenced + `}`
}

func TestRunPathAndReferencedWorkflowsDecideCompleteness(t *testing.T) { // PIP-2, CON-4
	t.Parallel()
	tests := []struct {
		name, run    string
		wantComplete bool
		wantPath     string
	}{
		{"this repository's own workflow", runJSON(".github/workflows/ci.yml@refs/heads/main", `,"referenced_workflows":[]`), true, ".github/workflows/ci.yml"},
		{"a workflow of another repository", runJSON("evil/shared/.github/workflows/ci.yml@refs/heads/main", `,"referenced_workflows":[]`), false, ""},
		{"a path outside .github/workflows", runJSON("scripts/ci.yml", `,"referenced_workflows":[]`), false, ""},
		{"referenced_workflows absent", runJSON(".github/workflows/ci.yml", ``), false, ""},
		{"referenced_workflows null", runJSON(".github/workflows/ci.yml", `,"referenced_workflows":null`), false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			runsAndJob(f, tt.run)
			got, err := f.client().ListJobExecutions(t.Context(), repoID, sha1c)
			if err != nil || len(got) != 1 {
				t.Fatalf("ListJobExecutions = %+v, %v", got, err)
			}
			if complete := got[0].Provenance == forge.ProvenanceComplete; complete != tt.wantComplete || got[0].WorkflowPath != tt.wantPath {
				t.Fatalf("job = %+v, want complete %v and path %q", got[0], tt.wantComplete, tt.wantPath)
			}
			if !tt.wantComplete && got[0].WorkflowRepo != "" && tt.wantPath == "" {
				t.Fatalf("workflow repo %q filled in without a path", got[0].WorkflowRepo)
			}
		})
	}
}

// The job's check run is joined by ID, and its name and commit must agree as well.
func TestCheckRunJoinConfirmsNameAndCommit(t *testing.T) { // CON-4, SEC-11
	t.Parallel()
	good := runJSON(".github/workflows/ci.yml", `,"referenced_workflows":[]`)
	for name, check := range map[string]string{
		"same ID, other name":   `{"id":901,"name":"other","head_sha":"` + sha1c + `","status":"completed","conclusion":"success","app":{"id":4242}}`,
		"same ID, other commit": `{"id":901,"name":"test","head_sha":"` + sha1b + `","status":"completed","conclusion":"success","app":{"id":4242}}`,
		"same ID, no app":       `{"id":901,"name":"test","head_sha":"` + sha1c + `","status":"completed","conclusion":"success"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			runsAndJob(f, good)
			f.json(repoAPI+"/commits/"+sha1c+"/check-runs", `{"total_count":1,"check_runs":[`+check+`]}`)
			got, err := f.client().ListJobExecutions(t.Context(), repoID, sha1c)
			if err != nil || len(got) != 1 || got[0].Provenance != forge.ProvenanceIncomplete || got[0].ProducerAppID != "" {
				t.Fatalf("ListJobExecutions = %+v, %v, want an incomplete job with no producer", got, err)
			}
		})
	}
}

// The gate orders records by their own RunAttempt, and skips an older attempt only when a newer one is vouched. So
// the adapter reports each job's own attempt, canonical, for complete and incomplete records alike.
func TestJobExecutionRunAttemptIsTheJobsOwn(t *testing.T) { // PIP-2
	t.Parallel()
	byID := jobsByID(t)
	for id, want := range map[string]string{"101": "1", "102": "1", "103": "2", "201": "1", "301": "1", "401": "1"} {
		if got := byID[id].RunAttempt; got != want {
			t.Errorf("job %s RunAttempt = %q, want %q", id, got, want)
		}
	}
}

// ---- comments and reviews made through an app ----

func TestViaAppIsReported(t *testing.T) { // SEC-10
	t.Parallel()
	f := newFixtureServer(t)
	botComment := strings.Replace(commentA, `"issue_url"`, `"performed_via_github_app":{"id":4242,"slug":"bot"},"issue_url"`, 1)
	f.json(repoAPI+"/issues/7/comments", "["+botComment+","+commentB+"]")
	f.graphql(`[{"__typename":"IssueComment","id":"IC_101","lastEditedAt":null},{"__typename":"IssueComment","id":"IC_102","lastEditedAt":null}]`)
	got, err := f.client().ListComments(t.Context(), repoID, 7)
	if err != nil || len(got) != 2 || got[0].ViaApp != "4242" || got[1].ViaApp != "" {
		t.Fatalf("ListComments = %+v, %v", got, err)
	}
	g := newFixtureServer(t)
	g.json(repoAPI+"/pulls/4/reviews/11", `{"id":11,"node_id":"R_11","user":`+userJSON+`,"body":"x","state":"APPROVED","commit_id":"`+sha1a+`","performed_via_github_app":{"id":77}}`)
	g.graphql(`[{"__typename":"PullRequestReview","id":"R_11","lastEditedAt":null}]`)
	if r, err := g.client().GetReview(t.Context(), repoID, 4, "11"); err != nil || r.ViaApp != "77" {
		t.Fatalf("GetReview = %+v, %v", r, err)
	}
}

// A performed_via_github_app object that is present but invalid (no usable ID) still counts as via an app, for
// comments and reviews alike: it must never read as "not via an app" (#27, SEC-10).
func TestViaAppPresentButInvalidCountsAsViaApp(t *testing.T) {
	t.Parallel()
	for name, obj := range map[string]string{
		"zero id": `{"id":0}`, "negative id": `{"id":-5}`, "no id": `{"slug":"bot"}`, "empty object": `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			comment := strings.Replace(commentA, `"issue_url"`, `"performed_via_github_app":`+obj+`,"issue_url"`, 1)
			f.json(repoAPI+"/issues/7/comments", "["+comment+"]")
			f.graphql(`[{"__typename":"IssueComment","id":"IC_101","lastEditedAt":null}]`)
			got, err := f.client().ListComments(t.Context(), repoID, 7)
			if err != nil || len(got) != 1 || got[0].ViaApp == "" {
				t.Fatalf("ListComments = %+v, %v: an invalid app object read as not via an app", got, err)
			}
			g := newFixtureServer(t)
			g.json(repoAPI+"/pulls/4/reviews/11", `{"id":11,"node_id":"R_11","user":`+userJSON+`,"body":"x","state":"APPROVED","commit_id":"`+sha1a+`","performed_via_github_app":`+obj+`}`)
			g.graphql(`[{"__typename":"PullRequestReview","id":"R_11","lastEditedAt":null}]`)
			if r, err := g.client().GetReview(t.Context(), repoID, 4, "11"); err != nil || r.ViaApp == "" {
				t.Fatalf("GetReview = %+v, %v: an invalid app object read as not via an app", r, err)
			}
		})
	}
}

// ---- pagination ----

func TestUnfollowableLinksAreIncomplete(t *testing.T) { // INTG-1
	t.Parallel()
	path := repoAPI + "/issues/3/comments"
	one := "[" + commentA + "]"
	tests := map[string]func(w http.ResponseWriter, r *http.Request){
		"a cursor link": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `<http://x.invalid/?cursor=abc>; rel="next"`)
		},
		"an after token": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `<http://x.invalid/?after=abc>; rel="next"`)
		},
		"a non-numeric page": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `<http://x.invalid/?page=abc>; rel="next"`)
		},
		"a repeated page": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `<http://x.invalid/?page=1>; rel="next"`)
		},
		"a skipped page": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `<http://x.invalid/?page=3>; rel="next"`)
		},
		"two Link headers": func(w http.ResponseWriter, _ *http.Request) {
			// The first header says nothing about a next page, the second does: a reader of the first alone
			// would end the list here.
			w.Header().Add("Link", `<http://x.invalid/?page=1>; rel="last"`)
			w.Header().Add("Link", `<http://x.invalid/?page=2>; rel="next"`)
		},
	}
	for name, setHeader := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.on(path, func(w http.ResponseWriter, r *http.Request) {
				setHeader(w, r)
				_, _ = w.Write([]byte(one))
			})
			got, err := f.client().ListComments(t.Context(), repoID, 3)
			if !errors.Is(err, forge.ErrIncomplete) || got != nil {
				t.Fatalf("ListComments = %+v, %v, want ErrIncomplete", got, err)
			}
		})
	}
}

// ---- transport ----

func TestBaseURLMustBeHTTPSOrLoopback(t *testing.T) { // SEC-9
	t.Parallel()
	clock := func() time.Time { return testNow }
	for _, ok := range []string{"https://api.github.com/", "https://ghe.example.com/api/v3/", "http://127.0.0.1:8080/", "http://localhost/", "http://[::1]:1/"} {
		if _, err := github.New(github.Config{BaseURL: ok, Tokens: staticToken("t"), Clock: clock}); err != nil {
			t.Errorf("New(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"http://api.github.com/", "http://10.0.0.5/api/v3/", "ftp://x/", "http://localhost.evil.example/"} {
		if _, err := github.New(github.Config{BaseURL: bad, Tokens: staticToken("t"), Clock: clock}); err == nil {
			t.Errorf("New(%q) succeeded", bad)
		}
	}
	if _, err := github.NewTokenSources(github.TokenConfig{AppID: "1", Key: appKey(), BaseURL: "http://api.github.com/", Clock: clock}); err == nil {
		t.Error("NewTokenSources accepted a plain http base URL")
	}
}

func TestOversizedAnswerIsAnError(t *testing.T) { // INTG-1
	t.Parallel()
	f := newFixtureServer(t)
	f.on("/user/5", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":5,"login":"` + strings.Repeat("a", 4096) + `","type":"User"}`))
	})
	c := f.client(func(c *github.Config) { c.MaxBodyBytes = 1024 })
	if a, err := c.GetActor(t.Context(), "5"); err == nil || a.ID != "" {
		t.Fatalf("GetActor = %+v, %v, want an error for an answer over the cap", a, err)
	}
	g := newFixtureServer(t)
	g.json("/user/5", userJSON)
	if _, err := g.client(func(c *github.Config) { c.MaxBodyBytes = 1024 }).GetActor(t.Context(), "5"); err != nil {
		t.Fatalf("an answer under the cap failed: %v", err)
	}
}

func TestMoreErrorMappings(t *testing.T) { // INTG-1
	t.Parallel()
	tests := []struct {
		name string
		code int
		body string
		want error
	}{
		{"401", 401, `{"message":"Bad credentials"}`, forge.ErrForbidden},
		{"409", 409, `{"message":"conflict"}`, forge.ErrConflict},
		{"400", 400, `{"message":"bad"}`, forge.ErrInvalid},
		{"422", 422, `{"message":"invalid"}`, forge.ErrInvalid},
		{"202 still computing", 202, `{}`, forge.ErrIncomplete},
		{"403 that only says rate limit", 403, `{"message":"You have exceeded a rate limit."}`, forge.ErrRateLimited},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.status("/user/5", tt.code, tt.body, nil)
			if _, err := f.client().GetActor(t.Context(), "5"); !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
		})
	}
}
