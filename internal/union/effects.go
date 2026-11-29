// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/runrecord"
)

// labelPrefix starts the labels the factory owns on a feature issue for its trains: exactly one of them.
const labelPrefix = "lightsout:union-"

// Labels a train sets. labelClear removes them all and sets none.
const (
	labelRunning   = "running"
	labelQualified = "qualified"
	labelBlocked   = "blocked"
	// labelEjected marks a feature (or change) a recovery left out of the train that qualified (REC-1, REC-2).
	labelEjected = "ejected"
	labelClear   = "-"
)

// markerLine is the first line of a receipt. train is a train ID and event a fixed word.
func markerLine(train, event string) string {
	return "<!-- lightsout:union:" + train + ":" + event + " -->"
}

// markerID is the train as a receipt marker names it: the train ID, and for a train drafted under an epoch the epoch
// after an @ (REC-4), so a rebuilt schedule that reuses a train ID never finds the old receipt.
func (t *trainRow) markerID() string {
	if t.Epoch == "" {
		return t.ID
	}
	return t.ID + "@" + t.Epoch
}

// uniformLabel gives every feature of the train the same label.
func uniformLabel(t *trainRow, label string) map[string]string {
	out := make(map[string]string, len(t.Features))
	for _, f := range t.Features {
		out[f.Node] = label
	}
	return out
}

// announce posts the receipt of a train event to the issue of each feature of the train and sets the one train label
// there, the one the labels map gives for the feature's node (none when it has no entry). Every effect is idempotent (a receipt that is already there is not posted again, a label that is right is
// not written), and every write is behind the halt rule. A feature whose issue is gone, or is now another node's, is
// skipped.
func (r *reread) announce(ctx context.Context, t *trainRow, event string, labels map[string]string, mq *candidate.MatrixQualification, totals *runrecord.Totals) error {
	if len(t.Features) == 0 {
		return nil
	}
	body := r.s.render(t, event, mq, totals, r.releaseDefaults(t), r.notes[t.ID])
	for _, f := range t.Features {
		issue, err := r.s.d.Forge.GetIssue(ctx, r.repo, f.Number)
		if errors.Is(err, forge.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("get a member issue: %w", err)
		}
		if issue.IsPullRequest || issue.NodeID != f.Node {
			continue
		}
		if perr := r.s.postReceipt(ctx, r.repo, f.Number, markerLine(t.markerID(), event), body); perr != nil {
			return perr
		}
		if label := labels[f.Node]; label != "" {
			if lerr := r.s.setLabel(ctx, r.repo, issue, label); lerr != nil {
				return lerr
			}
		}
	}
	return nil
}

// releaseDefaults is the variant each switch has at release defaults, from the release-defaults manifest of the train,
// when the re-read holds it: a train that never built a matrix has none.
func (r *reread) releaseDefaults(t *trainRow) map[string]string {
	if r.cur == nil || r.cur.row.ID != t.ID {
		return nil
	}
	m, ok := r.cur.manifests[t.Legs[string(candidate.LegReleaseDefaults)]]
	if !ok {
		return nil
	}
	out := map[string]string{}
	for _, fv := range m.Flags() {
		if fv.Variant != "" {
			out[fv.Key] = fv.Variant
		}
	}
	return out
}

// postReceipt posts a receipt unless a comment of the factory that starts with the marker line and equals the body
// is there already. A marked comment that differs (edited by someone else) is posted again. Only the factory's own
// comments count: anyone may write a marker.
func (s *Service) postReceipt(ctx context.Context, repo forge.RepoID, issue int, marker, content string) error {
	body := marker + "\n" + content
	comments, err := s.d.Forge.ListComments(ctx, repo, issue)
	if err != nil {
		return fmt.Errorf("list comments: %w", err)
	}
	for i := range comments {
		c := &comments[i]
		if c.Author.ID == s.cfg.FactoryActorID && strings.HasPrefix(c.Body, marker) && c.Body == body && c.Edit == forge.EditOriginal {
			return nil
		}
	}
	if gerr := s.guard(ctx); gerr != nil {
		return gerr
	}
	if _, err = s.d.Forge.CreateComment(ctx, repo, issue, body); err != nil {
		return fmt.Errorf("post receipt: %w", err)
	}
	return nil
}

// setLabel makes the one union label of the issue "lightsout:union-<state>", writing only the differences. The label
// labelClear removes them all.
func (s *Service) setLabel(ctx context.Context, repo forge.RepoID, issue forge.Issue, state string) error {
	want := labelPrefix + state
	have := false
	for _, l := range issue.Labels {
		if !strings.HasPrefix(l, labelPrefix) {
			continue
		}
		if l == want {
			have = true
			continue
		}
		if err := s.guard(ctx); err != nil {
			return err
		}
		if err := s.d.Forge.RemoveLabel(ctx, repo, issue.Number, l); err != nil && !errors.Is(err, forge.ErrNotFound) {
			return fmt.Errorf("remove label: %w", err)
		}
	}
	if !have && state != labelClear {
		if err := s.guard(ctx); err != nil {
			return err
		}
		if err := s.d.Forge.AddLabels(ctx, repo, issue.Number, want); err != nil {
			return fmt.Errorf("add label: %w", err)
		}
	}
	return nil
}
