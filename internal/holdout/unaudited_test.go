// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package holdout_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/holdout/holdouttest"
	"github.com/elliott-davis/lightsout/internal/holdout/memholdout"
)

// failingAudit fails every append with err.
type failingAudit struct{ err error }

func (f failingAudit) Append(context.Context, audit.Record) (audit.Entry, error) {
	return audit.Entry{}, f.err
}

func newLoggedStore(t *testing.T, a holdout.Auditor, logger *slog.Logger) *holdout.Store {
	t.Helper()
	s, err := holdout.New(holdout.Config{
		AllowNonDurable: true,
		LayerCaps:       holdouttest.LayerCaps(), Limits: holdouttest.FixedLimits(holdout.BaseRevisionLimit), Halt: running{}, Backend: memholdout.New(), Verifier: fakeVerifier{m: workloads}, Intents: &fakeIntents{}, Issues: &holdouttest.Issues{}, Audit: a,
		Clock: time.Now, MaxRunDuration: time.Minute, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func debugLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// logLines decodes every JSON log line in buf.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line %q: %v", l, err)
		}
		delete(m, "time")
		out = append(out, m)
	}
	return out
}

func TestStore_UnauditedDenialIsLogged(t *testing.T) { // NFR-4
	t.Parallel()
	hostile := holdout.SuiteID{Repo: "github:1-MARKER", Issue: 1}
	for _, tc := range []struct {
		name string
		err  error
		want map[string]any
	}{
		{
			"store error", errors.New("pq: detail Key (repo)=(SECRET-ROW) disk full"),
			map[string]any{"level": "ERROR", "msg": "holdout_audit_append_failed", "op": "holdout.read", "reason": "unverified", "audit_error": "store"},
		},
		{
			"invalid record", &audit.RecordError{Field: "subject.repo", Reason: "not valid UTF-8"},
			map[string]any{"level": "ERROR", "msg": "holdout_audit_append_failed", "op": "holdout.read", "reason": "unverified", "audit_error": "invalid-record", "field": "subject.repo"},
		},
		{
			"context", context.Canceled,
			map[string]any{"level": "ERROR", "msg": "holdout_audit_append_failed", "op": "holdout.read", "reason": "unverified", "audit_error": "context"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			s := newLoggedStore(t, failingAudit{tc.err}, debugLogger(&buf))
			_, err := s.Read(t.Context(), "cred-SECRET", hostile, "")
			if !errors.Is(err, holdout.ErrDenied) {
				t.Fatalf("got %v, want ErrDenied", err)
			}
			if diff := cmp.Diff([]map[string]any{tc.want}, logLines(t, &buf)); diff != "" {
				t.Errorf("log (-want +got):\n%s", diff)
			}
			for _, bad := range []string{"SECRET", "MARKER", "disk full"} {
				if strings.Contains(buf.String(), bad) {
					t.Errorf("log contains %q: %s", bad, buf.String())
				}
			}
		})
	}
}

func TestStore_UnauditedRefusalIsLogged(t *testing.T) { // NFR-4
	t.Parallel()
	var buf bytes.Buffer
	s := newLoggedStore(t, failingAudit{errors.New("disk full")}, debugLogger(&buf))
	_, err := s.Status(t.Context(), "qe-bad", holdout.SuiteID{Repo: repo, Issue: 0})
	if !errors.Is(err, holdout.ErrInvalid) {
		t.Fatalf("got %v, want ErrInvalid", err)
	}
	want := []map[string]any{{"level": "ERROR", "msg": "holdout_audit_append_failed", "op": "holdout.status", "reason": "invalid", "audit_error": "store"}}
	if diff := cmp.Diff(want, logLines(t, &buf)); diff != "" {
		t.Errorf("log (-want +got):\n%s", diff)
	}
}

func TestNew_NilLoggerAccepted(t *testing.T) { // NFR-4
	t.Parallel()
	s := newLoggedStore(t, failingAudit{errors.New("disk full")}, nil)
	if _, err := s.Read(t.Context(), "cred-unknown", suite, ""); !errors.Is(err, holdout.ErrDenied) {
		t.Fatalf("got %v, want ErrDenied", err)
	}
}
