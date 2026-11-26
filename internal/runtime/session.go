// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Stop reasons recorded on the "session-stopped" entry.
const (
	reasonRequested      = "requested"
	reasonMalformedEvent = "malformed-event"
	reasonAuditFailure   = "audit-failure"
	reasonStreamError    = "stream-error"
	reasonStreamEnded    = "stream-ended"
	reasonCancelled      = "cancelled"
	reasonPreflightProbe = "preflight-probe"
	reasonHalted         = "halted"
)

// Session is a running, admitted session. Its identity, role and template version are fixed at launch: nothing the
// runtime reports later can change them (RUN-5). It is safe for concurrent use.
type Session struct {
	l        *Launcher
	started  Started
	role     string
	template string

	mu      sync.Mutex // guards subject, and is held across the append that uses it
	subject audit.Subject

	pumped atomic.Bool // set by the first Pump

	stopMu         sync.Mutex // guards the fields below, and is held across the Runtime.Stop
	runtimeStopped bool       // Runtime.Stop succeeded
	stopAudited    bool       // the ok session-stopped entry was appended
	stopReason     string     // the reason of the successful Runtime.Stop
	pendingReason  string     // the first reason a stop was attempted with
}

// ID returns the runtime's session ID.
func (s *Session) ID() SessionID { return s.started.ID }

// Principal returns the session's workload identity (RUN-5).
func (s *Session) Principal() string { return s.started.Principal }

// Role returns the install role the session runs.
func (s *Session) Role() string { return s.role }

// TemplateVersion returns the agent template version of the admitted profile (RUN-5).
func (s *Session) TemplateVersion() string { return s.template }

// Subject returns the change or issue the session currently works on.
func (s *Session) Subject() audit.Subject {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subject
}

// Record audits one event of this session: one entry, with the actor, template version and subject of the session, not
// of the event (AGT-6, RUN-5). An event outside the closed sets is refused with [ErrMalformedEvent] and nothing is
// appended. The target is always stored escaped and bounded. Record keeps working after Stop, so events that were
// already in flight can drain.
func (s *Session) Record(ctx context.Context, ev Event) error {
	action, err := validateEvent(ev)
	if err != nil {
		return err
	}
	target, digest := storedTarget(ev.Target)
	attrs := map[string]string{attrSession: string(s.started.ID)}
	if ev.CallID != "" {
		attrs["call_id"] = ev.CallID
	}
	if digest != "" {
		attrs["target_sha256"] = digest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.l.cfg.Audit.Append(ctx, audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorAgent, ID: s.started.Principal},
		TemplateVersion: s.template,
		Subject:         s.subject,
		Action:          action,
		Target:          target,
		Outcome:         ev.Outcome,
		Attrs:           attrs,
	})
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// Pump reads the session's events until the stream ends and audits each one. The end of the stream stops the session
// with reason "stream-ended" (Stop is idempotent, so a session the caller already stopped adds nothing) and Pump returns
// the stop's error, nil when the stop and its audit succeed.
// A session never runs unobserved: when ctx ends, or a malformed event, an event that cannot be audited or a broken
// stream stops it, the stop is audited with the reason ("cancelled", "malformed-event", "audit-failure" or
// "stream-error"), and the error is joined with any stop error (for a cancelled ctx, ctx's error). Pump is single-use:
// run it once per session, from the goroutine that owns the session. A second call returns [ErrPumpStarted] without
// opening a stream or stopping anything, so it cannot replay events into the log.
func (s *Session) Pump(ctx context.Context) error {
	if !s.pumped.CompareAndSwap(false, true) {
		return fmt.Errorf("pump session: %w", ErrPumpStarted)
	}
	stream, err := s.l.cfg.Runtime.Events(ctx, s.started.ID)
	if err != nil {
		if ctx.Err() != nil {
			return s.failClosed(ctx, reasonCancelled, ctx.Err())
		}
		return s.failClosed(ctx, reasonStreamError, fmt.Errorf("open event stream: %w", err))
	}
	defer func() { _ = stream.Close() }()
	for {
		ev, err := stream.Next(ctx)
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
				return s.stop(ctx, reasonStreamEnded)
			case errors.Is(err, ErrMalformedEvent):
				return s.failClosed(ctx, reasonMalformedEvent, err)
			case ctx.Err() != nil:
				return s.failClosed(ctx, reasonCancelled, ctx.Err())
			}
			return s.failClosed(ctx, reasonStreamError, fmt.Errorf("read event: %w", err))
		}
		if err := s.Record(ctx, ev); err != nil {
			switch {
			case errors.Is(err, ErrMalformedEvent):
				return s.failClosed(ctx, reasonMalformedEvent, err)
			case ctx.Err() != nil:
				return s.failClosed(ctx, reasonCancelled, ctx.Err())
			}
			return s.failClosed(ctx, reasonAuditFailure, err)
		}
	}
}

// failClosed stops the session with reason, detached from ctx, and returns cause joined with any stop error.
func (s *Session) failClosed(ctx context.Context, reason string, cause error) error {
	return errors.Join(cause, s.stop(ctx, reason))
}

// BindChange moves the session's subject from its issue to the change its work produced, and audits the link
// (AGT-6). The change must be in the issue's repo. The subject changes only if the link was appended. Binding the
// change the session already works on is a no-op. A session that works on another change is refused with
// [ErrSubjectBound].
func (s *Session) BindChange(ctx context.Context, change audit.Subject) error {
	if err := validateSubject(change, audit.SubjectChange); err != nil {
		return fmt.Errorf("bind change: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.subject
	if cur.Kind == audit.SubjectChange {
		if cur == change {
			return nil
		}
		return fmt.Errorf("bind change: %w: session works on %s", ErrSubjectBound, yamlsafe.Quote(cur.Repo+"#"+cur.ID))
	}
	if change.Repo != cur.Repo {
		return fmt.Errorf("bind change: %w: change is in another repo than the session's issue", ErrInvalidRequest)
	}
	issue := cur
	_, err := s.l.cfg.Audit.Append(ctx, audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: s.l.cfg.Identity},
		TemplateVersion: s.l.cfg.BuildVersion,
		Subject:         change,
		Action:          audit.ActionLink,
		Target:          "session-subject",
		Outcome:         OutcomeOK,
		Link:            &issue,
		Attrs:           map[string]string{attrSession: string(s.started.ID)},
	})
	if err != nil {
		return fmt.Errorf("bind change: audit link: %w", err)
	}
	s.subject = change
	return nil
}

// Stop stops the session and audits it, on a context detached from ctx (bounded by DetachTimeout), so a caller that
// went away cannot leave the session running. A failed runtime stop appends one "session-stopped" entry with outcome
// "error" and the reason, and is retryable: the next Stop, or a fail-closed stop, calls the runtime again. Once the
// runtime stop succeeded, the "ok" entry is appended; if that append fails, the error is returned and a later Stop
// retries only the append, never the runtime. The ok entry carries the first reason a stop was attempted with, except
// that "requested" never masks a later one: a fail-closed or other specific reason replaces it, so a fail-closed reason
// (such as "malformed-event") survives a retry that comes from Stop and is not hidden by an earlier failed Stop. After both succeeded, Stop is idempotent and safe to call concurrently.
func (s *Session) Stop(ctx context.Context) error { return s.stop(ctx, reasonRequested) }

// Halt stops the session because the installation was halted (SEC-6) and audits it with the reason "halted". It is
// [Session.Stop] with a specific reason, so it has the same semantics: detached from ctx, retryable, idempotent. A
// failed Halt that a later Stop (or a fail-closed stop) retries still records "halted", because the first reason a
// stop was attempted with is kept unless it was only "requested".
func (s *Session) Halt(ctx context.Context) error { return s.stop(ctx, reasonHalted) }

func (s *Session) stop(ctx context.Context, reason string) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.pendingReason == "" || (s.pendingReason == reasonRequested && reason != reasonRequested) {
		s.pendingReason = reason
	}
	if !s.runtimeStopped {
		sctx, cancel := s.l.detached(ctx)
		serr := s.l.cfg.Runtime.Stop(sctx, s.started.ID)
		cancel()
		if serr != nil {
			serr = fmt.Errorf("stop session: %w", serr)
			aerr := s.appendStopped(ctx, OutcomeError, reason)
			return errors.Join(serr, aerr)
		}
		s.runtimeStopped = true
		s.stopReason = s.pendingReason
	}
	if s.stopAudited {
		return nil
	}
	if err := s.appendStopped(ctx, OutcomeOK, s.stopReason); err != nil {
		return err
	}
	s.stopAudited = true
	return nil
}

// appendStopped appends one session-stopped entry. The subject is read and the entry appended under mu, so the entry is
// ordered with BindChange: it carries the change if and only if the link entry precedes it. Lock order is stopMu, then mu.
func (s *Session) appendStopped(ctx context.Context, outcome, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.l.appendDetached(ctx, s.l.factoryRecord(s.subject, "session-stopped", outcome, map[string]string{
		attrSession: string(s.started.ID),
		attrReason:  reason,
	}))
}
