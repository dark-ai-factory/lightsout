// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/acceptance"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/intake"
)

// factoryComments counts the comments of the factory on the feature issue.
func (r *rig) factoryComments() int {
	n := 0
	cs := r.comments()
	for i := range cs {
		if cs[i].Author.ID == r.fg.FactoryActor().ID {
			n++
		}
	}
	return n
}

func TestPostReceipt_MarkerDenials(t *testing.T) { // SEC-11, SEC-1
	t.Parallel()
	const scope, event, content = "s", "e", "hello\n"
	body := acceptance.MarkerLine(scope, event) + "\n" + content
	for _, tc := range []struct {
		name         string
		setup        func(t *testing.T, r *rig)
		wantPosted   int
		wantMismatch bool
	}{
		{
			"the factory's own unedited comment counts", func(t *testing.T, r *rig) {
				t.Helper()
				if _, err := r.fg.CreateComment(t.Context(), r.repo, r.issue.Number, body); err != nil {
					t.Fatal(err)
				}
			}, 0, false,
		},
		{
			"a user's copy of the body does not count", func(t *testing.T, r *rig) {
				t.Helper()
				mallory, err := r.fg.AddActor(t.Context(), "mallory", forge.ActorUser)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = r.fg.AddComment(t.Context(), r.repo, r.issue.Number, mallory, body); err != nil {
					t.Fatal(err)
				}
			}, 1, false,
		},
		{
			"an edit to the same body does not count", func(t *testing.T, r *rig) {
				t.Helper()
				c, err := r.fg.CreateComment(t.Context(), r.repo, r.issue.Number, body)
				if err != nil {
					t.Fatal(err)
				}
				if err = r.fg.EditComment(t.Context(), r.repo, c.ID, body); err != nil {
					t.Fatal(err)
				}
			}, 1, true,
		},
		{
			"an edit to another body with the marker does not count", func(t *testing.T, r *rig) {
				t.Helper()
				c, err := r.fg.CreateComment(t.Context(), r.repo, r.issue.Number, body)
				if err != nil {
					t.Fatal(err)
				}
				if err = r.fg.EditComment(t.Context(), r.repo, c.ID, acceptance.MarkerLine(scope, event)+"\nsomething else\n"); err != nil {
					t.Fatal(err)
				}
			}, 1, true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tc.setup(t, r)
			before := r.factoryComments()
			if err := r.svc.PostReceipt(t.Context(), r.repo, r.issue.Number, scope, event, content); err != nil {
				t.Fatal(err)
			}
			posted := r.factoryComments() - before
			if posted != tc.wantPosted {
				t.Errorf("PostReceipt posted %d factory comments, want %d", posted, tc.wantPosted)
			}
			if got := strings.Contains(r.logs.String(), "acceptance_receipt_mismatch"); got != tc.wantMismatch {
				t.Errorf("mismatch logged = %v, want %v", got, tc.wantMismatch)
			}
		})
	}
}

func TestReceipt_OversizedFailureDoesNotWedge(t *testing.T) { // PIP-15
	t.Parallel()
	r := newRig(t)
	long := make([]string, 500)
	for i := range long {
		long[i] = "the page is dark " + strconv.Itoa(i) + " " + strings.Repeat("x", 280)
	}
	r.plans.edit(func(v *intake.PlanView) {
		scs := goodScenarios()
		for i := range scs {
			scs[i].Then = long
		}
		v.Intent.Scenarios = scs
	})
	r.startedRun()
	r.finishRun(failing("toggle", "persist"))
	if v := r.wantState("repairing"); v.Repairs != 1 {
		t.Fatalf("repairs = %d", v.Repairs)
	}
	if n := len(r.repairs.all()); n != 1 {
		t.Fatalf("%d repair requests, want 1", n)
	}
	var failed string
	cs := r.comments()
	for i := range cs {
		c := &cs[i]
		if c.Author.ID != r.fg.FactoryActor().ID {
			continue
		}
		if len(c.Body) > acceptance.MaxReceiptBytes {
			t.Errorf("a receipt is %d bytes, over %d", len(c.Body), acceptance.MaxReceiptBytes)
		}
		if strings.Contains(c.Body, ":failed -->") {
			failed = c.Body
		}
	}
	mustContain(t, "the failed receipt", failed, "`toggle`")
	mustContain(t, "the failed receipt", failed, "`persist`")
}

func TestPostReceipt_RefusesOversizedBody(t *testing.T) { // PIP-15, SEC-1
	t.Parallel()
	t.Run("a body over the cap is refused before any forge call", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		posts, factory := r.fg.comments.Load(), r.factoryComments()
		lists := r.fg.lists.Load() // factoryComments lists too
		err := r.svc.PostReceipt(t.Context(), r.repo, r.issue.Number, "scope", "event", strings.Repeat("x", acceptance.MaxReceiptBytes))
		if err == nil {
			t.Fatal("an oversized receipt was accepted")
		}
		if n := r.fg.lists.Load(); n != lists {
			t.Errorf("%d ListComments calls, want %d", n, lists)
		}
		if n := r.fg.comments.Load(); n != posts {
			t.Errorf("%d CreateComment calls, want %d", n, posts)
		}
		if n := r.factoryComments(); n != factory {
			t.Errorf("%d factory comments, want %d", n, factory)
		}
	})
	t.Run("a body exactly at the cap is accepted", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		content := strings.Repeat("x", acceptance.MaxReceiptBytes-len(acceptance.MarkerLine("scope", "event"))-1)
		if err := r.svc.PostReceipt(t.Context(), r.repo, r.issue.Number, "scope", "event", content); err != nil {
			t.Fatalf("a body at the cap: %v", err)
		}
	})
}

func TestReceipt_LongMergedWithoutPassEventIsHashed(t *testing.T) { // PIP-15, SEC-1
	t.Parallel()
	r := newRig(t)
	r.startedRun()
	r.finishRun(failing("toggle"))
	for i := range 50 {
		r.observe(1000+i, "x", fmt.Sprintf("%040x", i+1), false)
	}
	r.mustReread()
	if v := r.wantState("blocked"); v.WaitReason != "merged-without-pass" {
		t.Fatalf("wait reason = %q", v.WaitReason)
	}
	cs := r.comments()
	found := false
	for i := range cs {
		if cs[i].Author.ID != r.fg.FactoryActor().ID || !strings.Contains(cs[i].Body, "merged-without-pass-") {
			continue
		}
		first, _, _ := strings.Cut(cs[i].Body, "\n")
		if !strings.HasPrefix(first, "<!-- lightsout:acceptance:") || !strings.Contains(first, ":merged-without-pass-h") {
			continue
		}
		found = true
		if len(first) > 300 {
			t.Errorf("marker line is %d bytes, want at most 300", len(first))
		}
	}
	if !found {
		t.Error("no factory comment has a hashed merged-without-pass marker")
	}
}
