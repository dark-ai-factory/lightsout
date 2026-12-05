// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/forge"
)

const (
	// maxCommentBytes is GitHub's limit on a comment body, in bytes. A body over it is refused here, with no
	// request, and never cut.
	maxCommentBytes = 65536
	// maxLabelRunes is GitHub's limit on a label name.
	maxLabelRunes = 50
)

// CreateComment creates a conversation comment on an issue or a pull request, with the signature of
// [forge.IssueWriter]. The answer's author must be the factory's bot, compared by numeric account ID and never by
// login (SEC-10): a comment the factory believes it wrote must have been written by it.
func (c *Client) CreateComment(ctx context.Context, repo forge.RepoID, issue int, body string) (forge.Comment, error) {
	if err := c.requireFactory(); err != nil {
		return forge.Comment{}, err
	}
	if body == "" || len(body) > maxCommentBytes {
		return forge.Comment{}, fmt.Errorf("comment body of %d bytes, want 1 to %d: %w", len(body), maxCommentBytes, forge.ErrInvalid)
	}
	path, err := issueNumberPath(repo, issue)
	if err != nil {
		return forge.Comment{}, err
	}
	var d commentDTO
	if err := c.send(ctx, "create comment", http.MethodPost, path+"/comments", struct {
		Body string `json:"body"`
	}{body}, &d); err != nil {
		return forge.Comment{}, err
	}
	if n, ok := trailingNumber(d.IssueURL); d.ID <= 0 || !ok || n != issue || d.User == nil {
		return forge.Comment{}, fmt.Errorf("github: create comment: malformed answer: %w", forge.ErrIncomplete)
	}
	if strconv.FormatInt(d.User.ID, 10) != c.cfg.Factory.BotID {
		return forge.Comment{}, fmt.Errorf("github: create comment: the comment was not authored by the factory bot: %w", forge.ErrIncomplete)
	}
	cm := d.comment(repo, issue, nil)
	if d.Body == body {
		cm.Edit = forge.EditOriginal // the answer is the body that was sent, so it has not been edited
	} else {
		cm.Edit = forge.EditUnknown
	}
	return cm, nil
}

// validLabel reports whether a label name is one GitHub accepts and this client can send without ambiguity: 1 to
// 50 characters, no control character, no comma (which would split one name into two), no '%' or '\\' (which could
// smuggle an escaped separator into a path) and no '.' or '..' part between '/' separators (SEC-11).
func validLabel(l string) bool {
	n := utf8.RuneCountInString(l)
	if n < 1 || n > maxLabelRunes || !utf8.ValidString(l) || l == "." || l == ".." {
		return false
	}
	for _, r := range l {
		if r == ',' || r == '%' || r == '\\' || unicode.IsControl(r) {
			return false
		}
	}
	for _, part := range strings.Split(l, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// AddLabels adds labels to an issue or pull request, with the signature of [forge.IssueWriter]. No labels means no
// request. Adding a label an issue already has changes nothing.
func (c *Client) AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error {
	if err := c.requireFactory(); err != nil {
		return err
	}
	if len(labels) == 0 {
		return nil
	}
	for _, l := range labels {
		if !validLabel(l) {
			return fmt.Errorf("label of %d characters: %w", utf8.RuneCountInString(l), forge.ErrInvalid)
		}
	}
	path, err := issueNumberPath(repo, number)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if serr := c.send(ctx, "add labels", http.MethodPost, path+"/labels", struct {
		Labels []string `json:"labels"`
	}{labels}, &raw); serr != nil {
		return serr
	}
	var answer []struct {
		Name string `json:"name"`
	}
	if err = json.Unmarshal(raw, &answer); err != nil {
		return fmt.Errorf("github: add labels: malformed answer: %w", forge.ErrIncomplete)
	}
	// GitHub label names are case-insensitive, so the answer must list every requested label under any case.
	for _, want := range labels {
		found := false
		for _, a := range answer {
			if strings.EqualFold(a.Name, want) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("github: add labels: the answer does not list a requested label: %w", forge.ErrIncomplete)
		}
	}
	return nil
}

// RemoveLabel removes one label, with the signature of [forge.IssueWriter]. A label the issue does not have is no
// error (a label still on the issue after a 404 is ErrIncomplete), but an issue that does not exist is ErrNotFound: GitHub answers 404 for both, so a 404 is followed by a
// read of the issue.
func (c *Client) RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error {
	return removeLabel(ctx, c, c, repo, number, label)
}

// removeLabel is [Client.RemoveLabel] with the DELETE sent through write and the read-back of the issue after a 404
// made through read, so a writer that holds a narrow token never reads with it.
func removeLabel(ctx context.Context, write, read *Client, repo forge.RepoID, number int, label string) error {
	if err := write.requireFactory(); err != nil {
		return err
	}
	if !validLabel(label) {
		return fmt.Errorf("label of %d characters: %w", utf8.RuneCountInString(label), forge.ErrInvalid)
	}
	path, err := issueNumberPath(repo, number)
	if err != nil {
		return err
	}
	lp, err := esc(label)
	if err != nil {
		return err
	}
	err = write.send(ctx, "remove label", http.MethodDelete, path+"/labels/"+lp, nil, nil)
	if !isNotFound(err) {
		return err
	}
	var d issueDTO
	if _, gerr := read.get(ctx, "get issue", path, nil, &d); gerr != nil {
		return gerr
	}
	if d.Number != number {
		return fmt.Errorf("github: remove label: malformed issue answer: %w", forge.ErrIncomplete)
	}
	// A 404 or a redirect from the DELETE does not prove the label is gone: GitHub label names are case-insensitive.
	for _, l := range d.Labels {
		if strings.EqualFold(l.Name, label) {
			return fmt.Errorf("github: remove label: the issue still has the label after the delete answered not found: %w", forge.ErrIncomplete)
		}
	}
	return nil
}
