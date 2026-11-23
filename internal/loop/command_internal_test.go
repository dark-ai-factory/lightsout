// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

type noAuthz struct{}

func (noAuthz) Authorize(context.Context, authz.Tx, authz.Decision, authz.Target) (authz.Grant, error) {
	return authz.Grant{}, nil
}

type noReader struct{}

func (noReader) GetComment(context.Context, forge.RepoID, string) (forge.Comment, error) {
	return forge.Comment{}, nil
}

func (noReader) GetIssue(context.Context, forge.RepoID, int) (forge.Issue, error) {
	return forge.Issue{}, nil
}

// Hidden characters are built from code points, so no tool can normalize them away or hide them in this file.
var (
	rlo  = string(rune(0x202e)) // right-to-left override
	zwsp = string(rune(0x200b)) // zero-width space
	zwj  = string(rune(0x200d)) // zero-width joiner
	lsep = string(rune(0x2028)) // line separator
)

func testRouter(t *testing.T) *Router {
	t.Helper()
	apply := func(_ context.Context, row store.Row, _ authz.Grant) (store.Row, error) { return row, nil }
	r, err := NewRouter(RouterDeps{
		Authz: noAuthz{}, Reader: noReader{}, Now: time.Now, Logger: slog.New(slog.DiscardHandler),
		Verbs: []Verb{
			{Name: "approve", Operation: authz.OpConfirmClassification, Apply: apply},
			{Name: "split", Operation: authz.OpDecideSplit, Choice: true, TargetChoice: func(store.Row) string { return "" }, Apply: apply},
		},
	}, RouterConfig{Forge: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestParse_ClosedGrammar covers the closed command grammar (SEC-10, NFR-5): only registered verbs with their exact
// argument schema, one command per comment, and nothing hidden.
func TestParse_ClosedGrammar(t *testing.T) {
	t.Parallel()
	r := testRouter(t)
	rev := strings.Repeat("a1", 20)
	rev64 := strings.Repeat("b2", 32)
	choice := strings.Repeat("c3", 32)
	for name, tc := range map[string]struct {
		body   string
		reply  ReplyCode
		verb   string
		choice string
	}{
		"plain comment":             {body: "looks good to me", reply: ReplyNoCommand},
		"command":                   {body: "/lightsout approve " + rev, verb: "approve"},
		"command with 64-digit rev": {body: "/lightsout approve " + rev64, verb: "approve"},
		"surrounding blank lines":   {body: "\n\r\n/lightsout approve " + rev + " \t\r\n\n", verb: "approve"},
		"prose above":               {body: "LGTM\n/lightsout approve " + rev, reply: ReplyNoCommand},
		"prose below":               {body: "/lightsout approve " + rev + "\nthanks", reply: ReplySyntax},
		"command amid prose":        {body: "thanks\n/lightsout approve " + rev + "\nbye", reply: ReplyNoCommand},
		"CRLF after the command":    {body: "/lightsout approve " + rev + "\r\nbye", reply: ReplySyntax},
		"bare CR inside":            {body: "/lightsout approve " + rev + "\rbye", reply: ReplySyntax},
		"choice verb":               {body: "/lightsout split " + rev + " " + choice, verb: "split", choice: choice},
		"choice missing":            {body: "/lightsout split " + rev, reply: ReplyBadArgs},
		"extra arg":                 {body: "/lightsout approve " + rev + " now", reply: ReplyBadArgs},
		"extra arg on choice verb":  {body: "/lightsout split " + rev + " " + choice + " x", reply: ReplyBadArgs},
		"no arg":                    {body: "/lightsout approve", reply: ReplyBadArgs},
		"no verb":                   {body: "/lightsout", reply: ReplySyntax},
		"unknown verb":              {body: "/lightsout nuke " + rev, reply: ReplyUnknownVerb},
		"verb case":                 {body: "/lightsout Approve " + rev, reply: ReplyUnknownVerb},
		"upper-case revision":       {body: "/lightsout approve " + strings.ToUpper(rev), reply: ReplyBadArgs},
		"short revision":            {body: "/lightsout approve " + rev[:39], reply: ReplyBadArgs},
		"non-hex revision":          {body: "/lightsout approve " + strings.Repeat("g", 40), reply: ReplyBadArgs},
		"choice is not 64 digits":   {body: "/lightsout split " + rev + " " + rev, reply: ReplyBadArgs},
		"double space":              {body: "/lightsout  approve " + rev, reply: ReplySyntax},
		"trailing space is trimmed": {body: "/lightsout approve " + rev + " ", verb: "approve"},
		"tab separator":             {body: "/lightsout\tapprove " + rev, reply: ReplySyntax},
		"prefix glued to the verb":  {body: "/lightsoutapprove " + rev, reply: ReplySyntax},
		"two commands":              {body: "/lightsout approve " + rev + "\n/lightsout approve " + rev, reply: ReplySyntax},
		"two commands, one unknown": {body: "/lightsout approve " + rev + "\n/lightsout nuke", reply: ReplySyntax},
		"indented is not a command": {body: "  /lightsout approve " + rev, reply: ReplyNoCommand},
		"quoted is not a command":   {body: "> /lightsout approve " + rev, reply: ReplyNoCommand},
		"mid-line is not a command": {body: "please run /lightsout approve " + rev, reply: ReplyNoCommand},
		"fenced block is ignored":   {body: "```\n/lightsout approve " + rev + "\n```", reply: ReplyNoCommand},
		"tilde fence is ignored":    {body: "~~~\n/lightsout approve " + rev + "\n~~~", reply: ReplyNoCommand},
		"command after a fence":     {body: "```\nx\n```\n/lightsout approve " + rev, reply: ReplyNoCommand},
		"quoted reply":              {body: "> /lightsout approve " + rev + "\n\nI agree", reply: ReplyNoCommand},
		// Each of these renders on GitHub as quoted, hidden or code, so none may act (security review).
		"html comment hides it":          {body: "LGTM\n<!--\n/lightsout approve " + rev + "\n-->", reply: ReplyNoCommand},
		"fence indented by 1-3 spaces":   {body: "   ```\n/lightsout approve " + rev + "\n   ```", reply: ReplyNoCommand},
		"4-backtick fence, inner 3":      {body: "````\n```\n/lightsout approve " + rev + "\n````", reply: ReplyNoCommand},
		"tilde fence closed by backtick": {body: "~~~\n```\n/lightsout approve " + rev + "\n~~~", reply: ReplyNoCommand},
		"lazy blockquote continuation":   {body: "> Someone wrote:\n/lightsout approve " + rev, reply: ReplyNoCommand},
		"lone CR before fence":           {body: "note\r```\n/lightsout approve " + rev + "\n```", reply: ReplyNoCommand},
		"html block details hidden":      {body: "<details>\n\n/lightsout approve " + rev + "\n\n</details>", reply: ReplyNoCommand},
		"link reference title hides it":  {body: "[x]: /u \"\n/lightsout approve " + rev + "\n\"", reply: ReplyNoCommand},
		"four-space indent is code":      {body: "    /lightsout approve " + rev, reply: ReplyNoCommand},
		"bidi override":                  {body: "/lightsout approve " + rev + rlo, reply: ReplySyntax},
		"zero-width space":               {body: "/lightsout" + zwsp + " approve " + rev, reply: ReplySyntax},
		"zero-width joiner elsewhere":    {body: "family \U0001F468" + zwj + "\U0001F469\n/lightsout approve " + rev, reply: ReplyNoCommand},
		"NUL":                            {body: "/lightsout approve " + rev + "\x00", reply: ReplySyntax},
		"C1 control":                     {body: "/lightsout approve " + rev + "\u0085", reply: ReplySyntax},
		"line separator":                 {body: "/lightsout approve " + rev + lsep, reply: ReplySyntax},
		"invalid UTF-8":                  {body: "/lightsout approve " + rev + "\xff", reply: ReplySyntax},
		"oversized body":                 {body: "/lightsout approve " + rev + "\n" + strings.Repeat("x", maxBodyBytes), reply: ReplySyntax},
		"hidden char, no command":        {body: "emoji " + zwj + " only", reply: ReplyNoCommand},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, reply := r.parse(tc.body)
			if reply != tc.reply {
				t.Fatalf("Parse reply = %q, want %q", reply, tc.reply)
			}
			if tc.reply == "" && (c.verb.Name != tc.verb || c.choice != tc.choice) {
				t.Fatalf("Parse = verb %q choice %q, want %q %q", c.verb.Name, c.choice, tc.verb, tc.choice)
			}
		})
	}
}

// TestParse_ReplyNeverEchoesInput: every reply code is one of a fixed set.
func TestParse_ReplyNeverEchoesInput(t *testing.T) {
	t.Parallel()
	r := testRouter(t)
	secret := "S3CRET"
	fixed := map[ReplyCode]bool{ReplyNoCommand: true, ReplySyntax: true, ReplyUnknownVerb: true, ReplyBadArgs: true, "": true}
	for _, body := range []string{"/lightsout " + secret, "/lightsout approve " + secret, "/lightsout" + zwsp + secret, "/lightsout approve x\n/lightsout " + secret} {
		if _, reply := r.parse(body); !fixed[reply] || strings.Contains(string(reply), secret) {
			t.Errorf("Parse(%q) reply %q is not a fixed code", body, reply)
		}
	}
}

func TestLimiter_ReservesPlacesInAFIFOOnTheInjectedClock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLimiter(func() time.Time { return now }, Limit{Burst: 2, Every: 10 * time.Second}, 2)
	wait := func(k string) time.Duration { w, ok := l.projected(k); _ = ok; return w }
	if wait("a") != 0 {
		t.Fatal("a fresh key must have a token")
	}
	l.take("a")
	l.take("a")
	// Each further reservation waits behind the ones before it: 10s, 20s, 30s.
	for i, want := range []time.Duration{10 * time.Second, 20 * time.Second, 30 * time.Second} {
		if got := wait("a"); got != want {
			t.Fatalf("reservation %d waits %v, want %v", i, got, want)
		}
		l.take("a")
	}
	now = now.Add(25 * time.Second) // 2.5 tokens refilled: the debt (-3) shrinks to -0.5, it is not forgotten
	if got := wait("a"); got != 15*time.Second {
		t.Fatalf("after 25s the next place waits %v, want 15s", got)
	}
	// Memory is bounded: with the map full of busy keys a new key cannot be tracked, and idle buckets are reclaimed.
	l.take("b")
	if _, ok := l.projected("c"); ok {
		t.Fatal("a third key was admitted over the bound")
	}
	now = now.Add(time.Hour) // both buckets refill completely and are dropped
	if w, ok := l.projected("c"); !ok || w != 0 {
		t.Fatalf("a new key was refused after idle buckets could be reclaimed (%v, %v)", w, ok)
	}
}

// A push or merge-group subject is keyed by the full SHA-256 of its ref: two refs cannot share a key by a short
// prefix collision, and the key stays inside the store's bounds.
func TestSubjectKey_RefIsHashedInFull(t *testing.T) {
	t.Parallel()
	long := "refs/heads/" + strings.Repeat("x", 200)
	k, err := subjectKey("fake", forge.EventHint{Event: "push", InstallationID: "1", RepositoryID: "2", Subject: forge.EventSubject{Ref: long}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(long))
	if want := "ref-" + hex.EncodeToString(sum[:]); k.ID != want {
		t.Fatalf("ref subject ID %q, want %q", k.ID, want)
	}
}
