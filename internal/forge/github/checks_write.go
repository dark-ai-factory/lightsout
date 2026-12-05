// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// statusName maps a status the factory may set to GitHub's name for it.
func statusName(s forge.CheckStatus) (string, error) {
	switch s {
	case forge.CheckQueued:
		return "queued", nil
	case forge.CheckInProgress:
		return "in_progress", nil
	case forge.CheckCompleted:
		return "completed", nil
	case forge.CheckStatusUnknown:
	}
	return "", fmt.Errorf("check status %d: %w", int(s), forge.ErrInvalid)
}

// conclusionName maps a conclusion to GitHub's name for it. ConclusionNone is "".
func conclusionName(c forge.CheckConclusion) (string, error) {
	switch c {
	case forge.ConclusionNone:
		return "", nil
	case forge.ConclusionSuccess:
		return "success", nil
	case forge.ConclusionFailure:
		return "failure", nil
	case forge.ConclusionNeutral:
		return "neutral", nil
	case forge.ConclusionCancelled:
		return "cancelled", nil
	case forge.ConclusionSkipped:
		return "skipped", nil
	case forge.ConclusionTimedOut:
		return "timed_out", nil
	}
	return "", fmt.Errorf("check conclusion %d: %w", int(c), forge.ErrInvalid)
}

// checkState validates a status and conclusion and returns their GitHub names. A conclusion exists exactly when the
// run is completed.
func checkState(s forge.CheckStatus, c forge.CheckConclusion) (status, conclusion string, err error) {
	if status, err = statusName(s); err != nil {
		return "", "", err
	}
	if conclusion, err = conclusionName(c); err != nil {
		return "", "", err
	}
	if (s == forge.CheckCompleted) != (c != forge.ConclusionNone) {
		return "", "", fmt.Errorf("a check run has a conclusion exactly when it is completed (status %s, conclusion %s): %w", s, c, forge.ErrInvalid)
	}
	return status, conclusion, nil
}

type checkOutputBody struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Text    string `json:"text,omitempty"`
}

type createCheckBody struct {
	Name        string           `json:"name"`
	HeadSHA     string           `json:"head_sha"`
	Status      string           `json:"status"`
	Conclusion  string           `json:"conclusion,omitempty"`
	CompletedAt string           `json:"completed_at,omitempty"`
	Output      *checkOutputBody `json:"output,omitempty"`
}

type updateCheckBody struct {
	Status      string           `json:"status"`
	Conclusion  string           `json:"conclusion,omitempty"`
	CompletedAt string           `json:"completed_at,omitempty"`
	Output      *checkOutputBody `json:"output,omitempty"`
}

// checkOutputLimits validates an output against GitHub's size limit. It never truncates: an over-limit field is
// ErrTooLarge and no request is made.
func checkOutputLimits(out forge.CheckOutput) error {
	fields := [...]struct{ name, v string }{{"title", out.Title}, {"summary", out.Summary}, {"text", out.Text}}
	for _, f := range fields {
		if n := utf8.RuneCountInString(f.v); n > forge.MaxCheckOutputChars {
			return fmt.Errorf("check run output %s has %d characters, over the limit of %d: %w", f.name, n, forge.MaxCheckOutputChars, forge.ErrTooLarge)
		}
	}
	return nil
}

// checkOutputFor is the body of an output, or nil for an empty one.
func checkOutputFor(out forge.CheckOutput) *checkOutputBody {
	if out == (forge.CheckOutput{}) {
		return nil
	}
	return &checkOutputBody{Title: out.Title, Summary: out.Summary, Text: out.Text}
}

// CreateCheckRun implements [forge.CheckWriter]. The output is sent exactly as given: an output field over
// [forge.MaxCheckOutputChars] characters is ErrTooLarge with no request, and nothing is truncated, rewritten or
// sent as annotations, images or actions. The producer is the App whose token is used, and the answer is refused
// unless it says so (CON-4).
func (c *Client) CreateCheckRun(ctx context.Context, repo forge.RepoID, in forge.CheckRunInput) (forge.CheckRun, error) {
	if err := c.requireFactory(); err != nil {
		return forge.CheckRun{}, err
	}
	rp, err := repoPath(repo)
	if err != nil {
		return forge.CheckRun{}, err
	}
	if !isFullSHA(in.HeadSHA) {
		return forge.CheckRun{}, fmt.Errorf("check run head %q is not a full commit SHA: %w", in.HeadSHA, forge.ErrNotFound)
	}
	if in.Name == "" {
		return forge.CheckRun{}, fmt.Errorf("check run name is empty: %w", forge.ErrInvalid)
	}
	status, conclusion, err := checkState(in.Status, in.Conclusion)
	if err != nil {
		return forge.CheckRun{}, err
	}
	if oerr := checkOutputLimits(in.Output); oerr != nil {
		return forge.CheckRun{}, oerr
	}
	body := createCheckBody{Name: in.Name, HeadSHA: in.HeadSHA, Status: status, Conclusion: conclusion, Output: checkOutputFor(in.Output)}
	if in.Status == forge.CheckCompleted {
		body.CompletedAt = c.cfg.Clock().UTC().Format(time.RFC3339)
	}
	var d checkRunDTO
	if err = c.send(ctx, "create check run", http.MethodPost, rp+"/check-runs", body, &d); err != nil {
		return forge.CheckRun{}, c.disambiguateCreate(ctx, repo, in.HeadSHA, err)
	}
	if d.ID <= 0 || d.App == nil || strconv.FormatInt(d.App.ID, 10) != c.cfg.Factory.AppID || d.Name != in.Name || d.HeadSHA != in.HeadSHA {
		return forge.CheckRun{}, fmt.Errorf("github: create check run: the answer is not the run that was asked for: %w", forge.ErrIncomplete)
	}
	if d.Status != status || conclusionString(d.Conclusion) != conclusion {
		return forge.CheckRun{}, fmt.Errorf("github: create check run: the answer's state is not the one asked for: %w", forge.ErrIncomplete)
	}
	return d.checkRun(repo), nil
}

// UpdateCheckRun implements [forge.CheckWriter]. The run is read first, and a run another app produced is
// ErrForbidden with no write (SEC-11). The answer must be the same run. A nil out leaves the output as it is; an
// output is validated like CreateCheckRun's, and an over-limit field is ErrTooLarge with no request.
func (c *Client) UpdateCheckRun(ctx context.Context, repo forge.RepoID, id string, status forge.CheckStatus, conclusion forge.CheckConclusion, out *forge.CheckOutput) (forge.CheckRun, error) {
	if out != nil && *out == (forge.CheckOutput{}) {
		return forge.CheckRun{}, fmt.Errorf("update check run %q: an empty output would blank the run's output: %w", id, forge.ErrInvalid)
	}
	if err := c.requireFactory(); err != nil {
		return forge.CheckRun{}, err
	}
	rp, err := repoPath(repo)
	if err != nil {
		return forge.CheckRun{}, err
	}
	if !numeric.MatchString(id) {
		return forge.CheckRun{}, fmt.Errorf("check run %q: %w", id, forge.ErrNotFound)
	}
	sName, cName, err := checkState(status, conclusion)
	if err != nil {
		return forge.CheckRun{}, err
	}
	var outBody *checkOutputBody
	if out != nil {
		if oerr := checkOutputLimits(*out); oerr != nil {
			return forge.CheckRun{}, oerr
		}
		outBody = checkOutputFor(*out)
	}
	path := rp + "/check-runs/" + id
	var pre checkRunDTO
	if _, err = c.get(ctx, "get check run", path, nil, &pre); err != nil {
		return forge.CheckRun{}, err
	}
	if strconv.FormatInt(pre.ID, 10) != id || pre.App == nil || pre.Name == "" || pre.HeadSHA == "" {
		return forge.CheckRun{}, fmt.Errorf("github: update check run: malformed answer for run %s: %w", id, forge.ErrIncomplete)
	}
	if strconv.FormatInt(pre.App.ID, 10) != c.cfg.Factory.AppID {
		return forge.CheckRun{}, fmt.Errorf("check run %s was produced by app %d: %w", id, pre.App.ID, forge.ErrForbidden)
	}
	body := updateCheckBody{Status: sName, Conclusion: cName, Output: outBody}
	if status == forge.CheckCompleted {
		body.CompletedAt = c.cfg.Clock().UTC().Format(time.RFC3339)
	}
	var d checkRunDTO
	if err := c.send(ctx, "update check run", http.MethodPatch, path, body, &d); err != nil {
		return forge.CheckRun{}, err
	}
	if strconv.FormatInt(d.ID, 10) != id || d.App == nil || d.App.ID != pre.App.ID || d.Name != pre.Name || d.HeadSHA != pre.HeadSHA {
		return forge.CheckRun{}, fmt.Errorf("github: update check run: the answer is not run %s: %w", id, forge.ErrIncomplete)
	}
	if d.Status != sName || conclusionString(d.Conclusion) != cName {
		return forge.CheckRun{}, fmt.Errorf("github: update check run: the answer's state is not the one asked for: %w", forge.ErrIncomplete)
	}
	return d.checkRun(repo), nil
}

func conclusionString(c *string) string {
	if c == nil {
		return ""
	}
	return *c
}

// disambiguateCreate maps a failed create. GitHub answers 422 for a commit it does not have and for input it
// refuses. Only an actual 422 with a configured lookup is followed by a read, which runs on the lookup's own token
// because the write token has no contents grant. A lookup that fails is joined to the original error, never dropped.
func (c *Client) disambiguateCreate(ctx context.Context, repo forge.RepoID, sha string, err error) error {
	var st statusCodeError
	if c.cfg.CommitLookup == nil || !errors.Is(err, forge.ErrInvalid) || !errors.As(err, &st) || int(st) != http.StatusUnprocessableEntity {
		return err
	}
	exists, lerr := c.cfg.CommitLookup.CommitExists(ctx, repo, sha)
	switch {
	case lerr != nil:
		return errors.Join(err, fmt.Errorf("look up commit %s: %w", sha, lerr))
	case !exists:
		return fmt.Errorf("check run head %s: %w", sha, forge.ErrNotFound)
	}
	return err
}
