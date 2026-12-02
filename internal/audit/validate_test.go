// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidateRecord_AgreesWithAppend(t *testing.T) { // NFR-4
	t.Parallel()
	toolCall := func() Record {
		return Record{
			Actor:           Actor{Kind: ActorAgent, ID: "agent-1"},
			TemplateVersion: "tpl@1",
			Subject:         Subject{Kind: SubjectIssue, Repo: "github:1", ID: "7"},
			Action:          ActionToolCall,
			Target:          "holdout.test",
			Outcome:         "ok",
			Attrs:           map[string]string{"k": "v"},
		}
	}
	granted := func() Record {
		return Record{
			Actor:   Actor{Kind: ActorHuman, ID: "github:9"},
			Subject: Subject{Kind: SubjectChange, Repo: "github:1", ID: "3"},
			Action:  ActionDecision,
			Decision: &Decision{
				Operation: "approve", Role: "owner", Revision: strings.Repeat("a", 40), Verdict: VerdictGranted,
			},
		}
	}
	mut := func(base func() Record, f func(*Record)) Record {
		r := base()
		f(&r)
		return r
	}
	tests := []struct {
		name string
		rec  Record
	}{
		{"agent tool call", toolCall()},
		{"human granted decision", granted()},
		{"zero record", Record{}},
		{"unknown action", mut(toolCall, func(r *Record) { r.Action = "bogus" })},
		{"external actor on a non-decision", mut(toolCall, func(r *Record) {
			r.Actor.Kind = ActorExternal
			r.TemplateVersion = ""
		})},
		{"oversized attr", mut(toolCall, func(r *Record) { r.Attrs = map[string]string{"k": strings.Repeat("x", MaxStringBytes+1)} })},
		{"granted decision by a non-human", mut(granted, func(r *Record) { r.Actor.Kind = ActorExternal })},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log, err := New(NewMemory(), func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) })
			if err != nil {
				t.Fatal(err)
			}
			verr := ValidateRecord(tc.rec)
			_, aerr := log.Append(t.Context(), tc.rec)
			if (verr == nil) != (aerr == nil) {
				t.Fatalf("ValidateRecord = %v, Append = %v; want both nil or both non-nil", verr, aerr)
			}
			if verr == nil {
				return
			}
			if !errors.Is(verr, ErrInvalidRecord) {
				t.Errorf("ValidateRecord error %v does not wrap ErrInvalidRecord", verr)
			}
			var ve, ae *RecordError
			if !errors.As(verr, &ve) || !errors.As(aerr, &ae) {
				t.Fatalf("want *RecordError from both, got %T and %T", verr, aerr)
			}
			if ve.Field != ae.Field {
				t.Errorf("field = %q from ValidateRecord, %q from Append", ve.Field, ae.Field)
			}
		})
	}
}
