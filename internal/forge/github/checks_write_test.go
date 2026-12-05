// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

func runAnswer(id, app, name, sha, status, conclusion string) string {
	c := "null"
	if conclusion != "" {
		c = `"` + conclusion + `"`
	}
	return `{"id":` + id + `,"name":"` + name + `","head_sha":"` + sha + `","status":"` + status + `","conclusion":` + c +
		`,"started_at":"2026-06-01T12:00:00Z","app":{"id":` + app + `},"output":{"title":"T","summary":"S","text":null}}`
}

// capture records the decoded JSON body of every request that reaches a path.
type capture struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (c *capture) handler(status int, answer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		if len(b) > 0 {
			_ = json.Unmarshal(b, &m)
		}
		c.mu.Lock()
		c.bodies = append(c.bodies, m)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}
}

func (c *capture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies)
}

// outputOf is the "output" object of a captured request, or nil.
func outputOf(body map[string]any) map[string]any {
	out, _ := body["output"].(map[string]any)
	return out
}

// INTG-1: a check run is bound to the factory App, the head SHA and the name.
func TestCreateCheckRun_ProducerIsFactoryApp_CON4(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var captured capture
	f.on(repoAPI+"/check-runs", captured.handler(http.StatusCreated, runAnswer("9", "77", "lightsout/x", sha1a, "in_progress", "")))
	run, err := f.writer().CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "lightsout/x", Status: forge.CheckInProgress})
	if err != nil {
		t.Fatal(err)
	}
	if run.ProducerAppID != "77" || run.ProducerAppID == factoryID.BotID || run.ID != "9" || run.Status != forge.CheckInProgress {
		t.Errorf("run = %+v", run)
	}
	want := map[string]any{"name": "lightsout/x", "head_sha": sha1a, "status": "in_progress"}
	if diff := cmp.Diff(want, captured.bodies[0]); diff != "" {
		t.Errorf("request (-want +got):\n%s", diff)
	}
}

// INTG-1: a check run is bound to the factory App, the head SHA and the name.
func TestCreateCheckRun_InputsMatchSuite(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	c := f.writer()
	for _, sha := range []string{sha1a[:7], "main", "", strings.ToUpper(sha1a)} {
		_, err := c.CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha, Name: "x", Status: forge.CheckQueued})
		if !errors.Is(err, forge.ErrNotFound) {
			t.Errorf("sha %q: err = %v", sha, err)
		}
	}
	for name, in := range map[string]forge.CheckRunInput{
		"completed without a conclusion": {HeadSHA: sha1a, Name: "x", Status: forge.CheckCompleted},
		"conclusion while in progress":   {HeadSHA: sha1a, Name: "x", Status: forge.CheckInProgress, Conclusion: forge.ConclusionSuccess},
		"empty name":                     {HeadSHA: sha1a, Status: forge.CheckQueued},
		"unknown status":                 {HeadSHA: sha1a, Name: "x"},
		"unknown conclusion":             {HeadSHA: sha1a, Name: "x", Status: forge.CheckCompleted, Conclusion: forge.CheckConclusion(99)},
	} {
		if _, err := c.CreateCheckRun(t.Context(), repoID, in); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
	// A completed run carries its conclusion and the injected clock's time.
	var captured capture
	f.on(repoAPI+"/check-runs", captured.handler(http.StatusCreated, runAnswer("9", "77", "x", sha1a, "completed", "neutral")))
	run, err := c.CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckCompleted, Conclusion: forge.ConclusionNeutral})
	if err != nil || run.Conclusion != forge.ConclusionNeutral {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if captured.bodies[0]["conclusion"] != "neutral" || captured.bodies[0]["completed_at"] != "2026-06-01T12:00:00Z" {
		t.Errorf("request = %v", captured.bodies[0])
	}
}

// lookupRig is a write client whose commit lookup is a reader client with another token, so the fixture can tell
// which token reached an endpoint.
func lookupRig(t *testing.T, createStatus int) (f *fixtureServer, writer *github.Client, commitAuth *[]string) {
	t.Helper()
	f = newFixtureServer(t)
	f.status(repoAPI+"/check-runs", createStatus, `{"message":"Validation Failed"}`, nil)
	reader := f.client(func(c *github.Config) { c.Tokens = staticToken("read-token") })
	writer = f.client(func(c *github.Config) {
		c.Tokens = staticToken("write-token")
		c.Factory = factoryID
		c.CommitLookup = reader
	})
	return f, writer, &[]string{}
}

// commitHandler answers the git commit lookup. Live GitHub answers GET /commits/{unknown-sha} with 422 "No commit
// found for SHA" (checked 2026-11-23), which is not a not-found signal, so the client uses GET /git/commits/{sha},
// which answers 404 for an unknown commit.
func commitHandler(auth *[]string, readStatus int, mu *sync.Mutex) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*auth = append(*auth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(r.Header.Get("Authorization"), "read-token") {
			w.WriteHeader(http.StatusNotFound) // the write token has no contents grant
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		w.WriteHeader(readStatus)
		_, _ = io.WriteString(w, `{"sha":"`+sha1a+`","message":"x"}`)
	}
}

// INTG-1: a check run is bound to the factory App, the head SHA and the name.
func TestCreateCheckRun_422LookupUsesReadTokenOnly(t *testing.T) {
	t.Parallel()
	in := forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckQueued}
	var mu sync.Mutex

	t.Run("commit exists for the reader, so the input was refused", func(t *testing.T) {
		t.Parallel()
		f, w, auth := lookupRig(t, http.StatusUnprocessableEntity)
		f.on(repoAPI+"/git/commits/"+sha1a, commitHandler(auth, http.StatusOK, &mu))
		_, err := w.CreateCheckRun(t.Context(), repoID, in)
		if !errors.Is(err, forge.ErrInvalid) || errors.Is(err, forge.ErrNotFound) {
			t.Errorf("err = %v, want ErrInvalid only", err)
		}
		if len(*auth) != 1 || !strings.Contains((*auth)[0], "read-token") {
			t.Errorf("commit lookups used %v, want only the read token", *auth)
		}
	})
	t.Run("commit missing for the reader too", func(t *testing.T) {
		t.Parallel()
		f, w, _ := lookupRig(t, http.StatusUnprocessableEntity)
		_ = f // the git commits endpoint is unregistered and answers 404 to everyone
		if _, err := w.CreateCheckRun(t.Context(), repoID, in); !errors.Is(err, forge.ErrNotFound) {
			t.Errorf("err = %v, want ErrNotFound", err)
		}
	})
	for _, code := range []int{http.StatusInternalServerError, http.StatusForbidden} {
		t.Run("lookup fails with "+http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			f, w, auth := lookupRig(t, http.StatusUnprocessableEntity)
			f.on(repoAPI+"/git/commits/"+sha1a, commitHandler(auth, code, &mu))
			_, err := w.CreateCheckRun(t.Context(), repoID, in)
			if err == nil || errors.Is(err, forge.ErrNotFound) {
				t.Fatalf("err = %v, want a failure that is not ErrNotFound", err)
			}
			if !errors.Is(err, forge.ErrInvalid) {
				t.Errorf("the original error was dropped: %v", err)
			}
			if code == http.StatusForbidden && !errors.Is(err, forge.ErrForbidden) {
				t.Errorf("the lookup failure was dropped: %v", err)
			}
		})
	}
	t.Run("a 400 does no lookup", func(t *testing.T) {
		t.Parallel()
		f, w, auth := lookupRig(t, http.StatusBadRequest)
		f.on(repoAPI+"/git/commits/"+sha1a, commitHandler(auth, http.StatusOK, &mu))
		if _, err := w.CreateCheckRun(t.Context(), repoID, in); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("err = %v", err)
		}
		if len(*auth) != 0 {
			t.Errorf("a 400 caused %d lookups", len(*auth))
		}
	})
	t.Run("no lookup configured", func(t *testing.T) {
		t.Parallel()
		f := newFixtureServer(t)
		f.status(repoAPI+"/check-runs", http.StatusUnprocessableEntity, `{"message":"Validation Failed"}`, nil)
		_, err := f.writer().CreateCheckRun(t.Context(), repoID, in)
		if !errors.Is(err, forge.ErrInvalid) || errors.Is(err, forge.ErrNotFound) {
			t.Errorf("err = %v", err)
		}
		if n := len(f.requests()); n != 1 {
			t.Errorf("%d requests, want only the POST: %v", n, f.requests())
		}
	})
}

// INTG-1: a check run is bound to the factory App, the head SHA and the name.
func TestCreateCheckRun_422LookupUnknownCommitAndOddAnswers(t *testing.T) {
	t.Parallel()
	in := forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckQueued}
	t.Run("real GitHub: /commits/ answers 422 and /git/commits/ answers 404", func(t *testing.T) {
		t.Parallel()
		f, w, _ := lookupRig(t, http.StatusUnprocessableEntity)
		f.status(repoAPI+"/commits/"+sha1a, http.StatusUnprocessableEntity, `{"message":"No commit found for SHA: `+sha1a+`"}`, nil)
		f.status(repoAPI+"/git/commits/"+sha1a, http.StatusNotFound, `{"message":"Not Found"}`, nil)
		if _, err := w.CreateCheckRun(t.Context(), repoID, in); !errors.Is(err, forge.ErrNotFound) {
			t.Errorf("err = %v, want ErrNotFound", err)
		}
	})
	t.Run("lookup answers another sha", func(t *testing.T) {
		t.Parallel()
		f, w, _ := lookupRig(t, http.StatusUnprocessableEntity)
		f.status(repoAPI+"/git/commits/"+sha1a, http.StatusOK, `{"sha":"`+sha1b+`"}`, nil)
		_, err := w.CreateCheckRun(t.Context(), repoID, in)
		if err == nil || errors.Is(err, forge.ErrNotFound) || !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("err = %v, want a failure that wraps ErrInvalid and is not ErrNotFound", err)
		}
	})
}

// INTG-1: a check run is bound to the factory App, the head SHA and the name.
func TestCreateCheckRun_AnswerStateMismatchIncomplete(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.on(repoAPI+"/check-runs", (&capture{}).handler(http.StatusCreated, runAnswer("9", "77", "x", sha1a, "completed", "success")))
	_, err := f.writer().CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckCompleted, Conclusion: forge.ConclusionNeutral})
	if !errors.Is(err, forge.ErrIncomplete) {
		t.Errorf("neutral asked, success answered: err = %v", err)
	}
	f.on(repoAPI+"/check-runs", (&capture{}).handler(http.StatusCreated, runAnswer("9", "77", "x", sha1a, "completed", "bogus")))
	_, err = f.writer().CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckCompleted, Conclusion: forge.ConclusionFailure})
	if !errors.Is(err, forge.ErrIncomplete) {
		t.Errorf("failure asked, bogus answered: err = %v", err)
	}
}

func TestUpdateCheckRun_AnswerStateMismatchIncomplete(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.on(repoAPI+"/check-runs/5", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			_, _ = io.WriteString(w, runAnswer("5", "77", "x", sha1a, "in_progress", ""))
			return
		}
		_, _ = io.WriteString(w, runAnswer("5", "77", "x", sha1a, "queued", ""))
	})
	_, err := f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckCompleted, forge.ConclusionSuccess, nil)
	if !errors.Is(err, forge.ErrIncomplete) {
		t.Errorf("completed asked, in_progress answered: err = %v", err)
	}
}

// INTG-1: a check run is bound to the factory App, the head SHA and the name.
func TestCreateCheckRun_OverLimitOutputTooLargeNoRequest(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	over := strings.Repeat("é", forge.MaxCheckOutputChars+1)
	atLimit := strings.Repeat("é", forge.MaxCheckOutputChars)
	for name, out := range map[string]forge.CheckOutput{
		"title": {Title: over, Summary: "s"}, "summary": {Title: "t", Summary: over}, "text": {Title: "t", Summary: "s", Text: over},
	} {
		_, err := f.writer().CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckQueued, Output: out})
		if !errors.Is(err, forge.ErrTooLarge) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
	// Exactly at the limit, in characters, is sent whole.
	var captured capture
	f.on(repoAPI+"/check-runs", captured.handler(http.StatusCreated, runAnswer("9", "77", "x", sha1a, "queued", "")))
	_, err := f.writer().CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckQueued, Output: forge.CheckOutput{Title: "t", Summary: "s", Text: atLimit}})
	if err != nil || outputOf(captured.bodies[0])["text"] != atLimit {
		t.Errorf("at the limit: %v", err)
	}
}

// INTG-1: a check run is bound to the factory App, the head SHA and the name.
func TestCreateCheckRun_OutputSentVerbatimNoAnnotations(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var captured capture
	f.on(repoAPI+"/check-runs", captured.handler(http.StatusCreated, runAnswer("9", "77", "lightsout/contract-activation", sha1a, "completed", "neutral")))
	out := forge.CheckOutput{
		Title:   "Contract activation plan",
		Summary: "### Plan\n\n- Area `a\\x40b` (1 paths): approve with `/lightsout activate-contract " + strings.Repeat("a", 64) + "`\n",
		Text:    "::error::not escaped here on purpose @org/team <b>x</b> [l](https://e) www.e.com\r\n\u202e\n",
	}
	_, err := f.writer().CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{
		HeadSHA: sha1a, Name: "lightsout/contract-activation", Status: forge.CheckCompleted, Conclusion: forge.ConclusionNeutral, Output: out,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := captured.bodies[0]
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if diff := cmp.Diff([]string{"completed_at", "conclusion", "head_sha", "name", "output", "status"}, keys); diff != "" {
		t.Errorf("request keys (-want +got):\n%s", diff)
	}
	gotOut := outputOf(got)
	if diff := cmp.Diff(map[string]any{"title": out.Title, "summary": out.Summary, "text": out.Text}, gotOut); diff != "" {
		t.Errorf("output was changed (-want +got):\n%s", diff)
	}
	// No output at all sends no output key.
	captured.bodies = nil
	// The fixture answers with a completed run, which the client accepts or not: only the request matters here.
	_, _ = f.writer().CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "lightsout/contract-activation", Status: forge.CheckQueued})
	if _, ok := captured.bodies[0]["output"]; ok {
		t.Error("an empty output was sent")
	}
}

// INTG-1: a check run is bound to the factory App, the head SHA and the name.
func TestCreateCheckRun_AnswerFromAnotherAppOrOtherNameShaRejected(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]string{
		"another app": runAnswer("9", "99", "x", sha1a, "queued", ""),
		"other name":  runAnswer("9", "77", "y", sha1a, "queued", ""),
		"other sha":   runAnswer("9", "77", "x", sha1b, "queued", ""),
		"no app":      `{"id":9,"name":"x","head_sha":"` + sha1a + `","status":"queued"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.on(repoAPI+"/check-runs", (&capture{}).handler(http.StatusCreated, answer))
			_, err := f.writer().CreateCheckRun(t.Context(), repoID, forge.CheckRunInput{HeadSHA: sha1a, Name: "x", Status: forge.CheckQueued})
			if !errors.Is(err, forge.ErrIncomplete) {
				t.Errorf("err = %v, want ErrIncomplete", err)
			}
		})
	}
}

func TestUpdateCheckRun_ForeignRunForbiddenNoPatch_SEC11(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var patches capture
	f.on(repoAPI+"/check-runs/5", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patches.handler(http.StatusOK, runAnswer("5", "99", "x", sha1a, "completed", "success"))(w, r)
			return
		}
		_, _ = io.WriteString(w, runAnswer("5", "99", "x", sha1a, "queued", ""))
	})
	_, err := f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckCompleted, forge.ConclusionSuccess, nil)
	if !errors.Is(err, forge.ErrForbidden) {
		t.Errorf("err = %v", err)
	}
	if n := patches.count(); n != 0 {
		t.Errorf("%d PATCH requests to a foreign run", n)
	}
}

func TestUpdateCheckRun_OwnRunAndInputs(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	var patches capture
	f.on(repoAPI+"/check-runs/5", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patches.handler(http.StatusOK, runAnswer("5", "77", "x", sha1a, "completed", "failure"))(w, r)
			return
		}
		_, _ = io.WriteString(w, runAnswer("5", "77", "x", sha1a, "queued", ""))
	})
	run, err := f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckCompleted, forge.ConclusionFailure, nil)
	if err != nil || run.Conclusion != forge.ConclusionFailure || run.ProducerAppID != "77" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if diff := cmp.Diff(map[string]any{"status": "completed", "conclusion": "failure", "completed_at": "2026-06-01T12:00:00Z"}, patches.bodies[0]); diff != "" {
		t.Errorf("patch (-want +got):\n%s", diff)
	}
	n := len(f.requests())
	if _, err = f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckCompleted, forge.ConclusionNone, nil); !errors.Is(err, forge.ErrInvalid) {
		t.Errorf("completed without conclusion: %v", err)
	}
	if _, err = f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckInProgress, forge.ConclusionFailure, nil); !errors.Is(err, forge.ErrInvalid) {
		t.Errorf("conclusion while in progress: %v", err)
	}
	if _, err = f.writer().UpdateCheckRun(t.Context(), repoID, "x/y", forge.CheckQueued, forge.ConclusionNone, nil); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("non-numeric ID: %v", err)
	}
	if len(f.requests()) != n {
		t.Error("invalid updates sent requests")
	}
	if _, err = f.writer().UpdateCheckRun(t.Context(), repoID, "6", forge.CheckQueued, forge.ConclusionNone, nil); !errors.Is(err, forge.ErrNotFound) {
		t.Errorf("unknown run: %v", err)
	}
}

func TestUpdateCheckRun_EmptyOutputInvalidNoRequest(t *testing.T) { // PIP-2
	t.Parallel()
	f := newFixtureServer(t)
	n := len(f.requests())
	_, err := f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckCompleted, forge.ConclusionCancelled, &forge.CheckOutput{})
	if !errors.Is(err, forge.ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
	if len(f.requests()) != n {
		t.Error("an empty output sent a request")
	}
}

func TestUpdateCheckRun_AnswerForOtherRunIDRejected(t *testing.T) {
	t.Parallel()
	for name, patched := range map[string]string{
		"other id":   runAnswer("6", "77", "x", sha1a, "completed", "success"),
		"other app":  runAnswer("5", "99", "x", sha1a, "completed", "success"),
		"other name": runAnswer("5", "77", "y", sha1a, "completed", "success"),
		"other sha":  runAnswer("5", "77", "x", sha1b, "completed", "success"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureServer(t)
			f.on(repoAPI+"/check-runs/5", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					_, _ = io.WriteString(w, patched)
					return
				}
				_, _ = io.WriteString(w, runAnswer("5", "77", "x", sha1a, "queued", ""))
			})
			_, err := f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckCompleted, forge.ConclusionSuccess, nil)
			if !errors.Is(err, forge.ErrIncomplete) {
				t.Errorf("err = %v, want ErrIncomplete", err)
			}
		})
	}
}

func TestUpdateCheckRun_OutputSentAndBounded(t *testing.T) { // PIP-2
	t.Parallel()
	f := newFixtureServer(t)
	var patches capture
	f.on(repoAPI+"/check-runs/5", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patches.handler(http.StatusOK, runAnswer("5", "77", "x", sha1a, "completed", "cancelled"))(w, r)
			return
		}
		_, _ = io.WriteString(w, runAnswer("5", "77", "x", sha1a, "in_progress", ""))
	})
	out := forge.CheckOutput{Title: "t", Summary: "s"}
	if _, err := f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckCompleted, forge.ConclusionCancelled, &out); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"status": "completed", "conclusion": "cancelled", "completed_at": "2026-06-01T12:00:00Z",
		"output": map[string]any{"title": "t", "summary": "s"},
	}
	if diff := cmp.Diff(want, patches.bodies[0]); diff != "" {
		t.Errorf("patch (-want +got):\n%s", diff)
	}
	n := len(f.requests())
	huge := forge.CheckOutput{Title: "t", Summary: strings.Repeat("x", forge.MaxCheckOutputChars+1)}
	if _, err := f.writer().UpdateCheckRun(t.Context(), repoID, "5", forge.CheckCompleted, forge.ConclusionCancelled, &huge); !errors.Is(err, forge.ErrTooLarge) {
		t.Errorf("over-limit output: %v", err)
	}
	if len(f.requests()) != n {
		t.Error("an over-limit output sent a request")
	}
}
