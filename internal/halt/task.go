// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package halt

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// taskName is the name of the notice task. The fence task has its own.
const taskName = "halt"

// Ensure creates the halt row, running at generation 0 with a fresh random epoch, if there is none. Creating it is a
// compare-and-swap with expect 0: of several factories that start together one wins and the rest find its row. A
// row that exists is not touched, so a restart never resets a halt.
func (s *Service) Ensure(ctx context.Context) error {
	err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		_, _, err := Load(ctx, tx, s.cfg.InstallID)
		if !errors.Is(err, ErrNoState) {
			return err // nil: it exists; or the row is corrupt, which must surface
		}
		var b [32]byte
		if _, err = io.ReadFull(s.d.Rand, b[:]); err != nil {
			return fmt.Errorf("read epoch: %w", err)
		}
		r, err := row(s.cfg.InstallID, State{Epoch: hex.EncodeToString(b[:]), At: s.d.Now()}, "", 0)
		if err != nil {
			return err
		}
		_, err = tx.Put(ctx, r, 0, "")
		return err
	})
	if errors.Is(err, store.ErrConflict) {
		return nil // another factory created it first
	}
	return err
}

// fence runs every fencer once and returns their joined errors.
func (s *Service) fence(ctx context.Context) error {
	var errs []error
	for _, f := range s.d.Fencers {
		if err := f.Fence(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// FenceTask is the periodic task that stops what runs on its own while the installation is halted. It reads the
// state in a transaction of its own and makes no forge call, so a slow forge cannot delay it. A fencer's failure is
// logged by type and tried again on the next tick.
func (s *Service) FenceTask() loop.Task {
	return loop.Task{Name: "halt-fence", Every: s.cfg.FenceEvery, Run: func(ctx context.Context) error {
		halted, err := s.d.Gate.HaltedNow(ctx)
		if err != nil {
			// A row that is missing or corrupt is a definitive bad state, and the fence fails closed: it stops what
			// runs on its own, as if halted. A read that failed for another reason (the store is briefly
			// unreachable) is unknown, and stopping everything for it would turn an outage into a halt: try again.
			if errors.Is(err, ErrState) || errors.Is(err, ErrNoState) {
				if ferr := s.fence(ctx); ferr != nil {
					s.d.Logger.WarnContext(ctx, "halt_fence_failed", "error_type", fmt.Sprintf("%T", ferr))
				}
			}
			return err
		}
		if !halted {
			return nil
		}
		if ferr := s.fence(ctx); ferr != nil {
			s.d.Logger.WarnContext(ctx, "halt_fence_failed", "error_type", fmt.Sprintf("%T", ferr))
		}
		return nil
	}}
}

// Task is the periodic task that makes sure the halt row exists and that the control issue carries the factory's own,
// unedited notice of the current state, with the exact command that moves it on.
func (s *Service) Task() loop.Task {
	return loop.Task{Name: taskName, Every: s.cfg.WatchEvery, Run: s.watch}
}

func (s *Service) watch(ctx context.Context) error {
	if err := s.Ensure(ctx); err != nil {
		return err
	}
	var st State
	var r store.Row
	if err := s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var err error
		st, r, err = Load(ctx, tx, s.cfg.InstallID)
		return err
	}); err != nil {
		return err
	}
	cfg, err := s.currentConfig(ctx)
	if err != nil {
		return err
	}
	ctl, ok := cfg.ControlIssue()
	if !ok {
		s.d.Logger.DebugContext(ctx, "halt_no_control_issue")
		return nil
	}
	body := renderNotice(st, r.CurrentRevision)
	if st.Notice.Revision == r.CurrentRevision {
		// The state has not moved. The forge read (a REST and a GraphQL call on GitHub) is rate-limited to once per
		// NoticeCheckEvery, so a deleted, edited or foreign notice is re-posted within that time (SEC-6).
		if !s.noticeCheckDue() {
			return nil
		}
		if s.noticeIntact(ctx, ctl, st.Notice.Comment, body) {
			return nil
		}
	}
	c, err := s.d.Poster.CreateComment(ctx, forge.RepoID(ctl.Repo), ctl.Number, body)
	if err != nil {
		s.d.Logger.WarnContext(ctx, "halt_notice_post_failed", "error_type", fmt.Sprintf("%T", err))
		return nil
	}
	s.markNoticeChecked() // the first intact check comes NoticeCheckEvery after this post
	next := st
	next.Notice = Notice{Revision: r.CurrentRevision, Comment: c.ID}
	nrow, err := row(s.cfg.InstallID, next, r.ApprovedRevision, r.Version)
	if err != nil {
		return err
	}
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		_, perr := tx.Put(ctx, nrow, r.Version, r.CurrentRevision)
		return perr
	})
	if errors.Is(err, store.ErrConflict) {
		return nil // the state moved on: the next tick posts the notice of the new state
	}
	return err
}

// noticeCheckDue reports whether the notice has not been checked for NoticeCheckEvery, and if so records that it is
// being checked now. A check that finds the notice gone leads to a post, which resets the time again.
func (s *Service) noticeCheckDue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.d.Now()
	if !s.noticeChecked.IsZero() && now.Sub(s.noticeChecked) < s.cfg.NoticeCheckEvery {
		return false
	}
	s.noticeChecked = now
	return true
}

// markNoticeChecked records that the notice was just posted.
func (s *Service) markNoticeChecked() {
	s.mu.Lock()
	s.noticeChecked = s.d.Now()
	s.mu.Unlock()
}

// noticeIntact reports whether the recorded notice comment is still the factory's own, unedited, with exactly body,
// and on the control issue as configured now: a control issue that moved needs a new notice. An unreadable comment is
// not intact, but only a comment that is gone or wrong is re-posted: another error is logged by type and the check
// repeats on the next tick, so a forge outage does not post duplicates.
func (s *Service) noticeIntact(ctx context.Context, ctl install.ControlIssue, id, body string) bool {
	c, err := s.d.Comments.GetComment(ctx, forge.RepoID(ctl.Repo), id)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return false
	case err != nil:
		s.d.Logger.WarnContext(ctx, "halt_notice_read_failed", "error_type", fmt.Sprintf("%T", err))
		return true // unknown: leave it for the next tick
	}
	return string(c.Repo) == ctl.Repo && c.Issue == ctl.Number &&
		c.Author.ID == s.cfg.FactoryActorID && c.Edit == forge.EditOriginal && c.Body == body
}
