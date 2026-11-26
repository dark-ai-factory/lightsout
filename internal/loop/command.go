// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// ReplyCode says, in a fixed vocabulary, why a comment led to no action. It is the only thing about a refusal that
// may be shown to the commenter: it never carries comment text, and every authorization failure maps to the one
// [ReplyRefused], so "stale" cannot be told from "no role" (authz.md, "Caller contract").
type ReplyCode string

// Reply codes.
const (
	ReplyNoCommand   ReplyCode = "no-command" // the comment holds no command
	ReplySyntax      ReplyCode = "bad-syntax" // malformed command line, or hidden characters
	ReplyUnknownVerb ReplyCode = "unknown-verb"
	ReplyBadArgs     ReplyCode = "bad-arguments"
	ReplyRateLimited ReplyCode = "rate-limited"
	ReplyWrongPlace  ReplyCode = "wrong-place" // the comment is not where the subject lives
	ReplyRefused     ReplyCode = "refused"     // denied, stale, replayed or no such subject
	ReplyApplied     ReplyCode = "applied"
)

// commandPrefix starts a command line. A command is one whole line: "/lightsout <verb> <revision> [<choice>]".
const (
	commandPrefix  = "/lightsout"
	maxBodyBytes   = 1 << 16
	maxCommandLine = 256
)

// Verb is one registered command. The grammar is closed: only registered verbs exist, each with the fixed
// argument list "<revision>" or "<revision> <choice>", where the revision is the 40- or 64-digit lowercase hex
// digest the commenter approves and the choice (if any) a 64-digit lowercase hex digest. Authorization binds the
// command to the subject's current revision, so a stale revision is denied (CON-8, SEC-10).
type Verb struct {
	// Name is [a-z][a-z-]*, at most 32 bytes.
	Name string
	// Operation is the authz operation. Its policy fixes the role, the scope kind and the subject kind.
	Operation authz.Operation
	// Choice says the verb takes a second argument. TargetChoice must then be set.
	Choice bool
	// TargetChoice returns the choice digest the handler is about to execute, from the row.
	TargetChoice func(row store.Row) string
	// Paths returns the area of an owner-role operation, from the row. Nil means none.
	Paths func(row store.Row) []string
	// Apply computes the row after the grant. It runs inside the transaction that holds the grant, and its result
	// is written by a compare-and-swap on the row's version and the grant's target revision.
	Apply func(ctx context.Context, row store.Row, g authz.Grant) (store.Row, error)
}

// validVerbName reports whether name is [a-z][a-z-]*, at most 32 bytes.
func validVerbName(name string) bool {
	n := len(name)
	return n >= 1 && n <= 32 && name[0] >= 'a' && name[0] <= 'z' && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz-") == ""
}

func (v Verb) validate() error {
	if !validVerbName(v.Name) {
		return fmt.Errorf("loop: verb name %q must match [a-z][a-z-]*, at most 32 bytes", v.Name)
	}
	if v.Operation == "" || v.Apply == nil || (v.Choice && v.TargetChoice == nil) {
		return fmt.Errorf("loop: verb %q needs an operation, an Apply and, with a choice, a TargetChoice", v.Name)
	}
	return nil
}

// ChangeCommand is a command on a pull request, handed to a [ChangeHandler] after the router re-read it.
type ChangeCommand struct {
	// Comment is the re-read comment.
	Comment forge.Comment
	// PR is the re-read issue view of the pull request (IsPullRequest is true).
	PR forge.Issue
	// Command is the parsed command line.
	Command Command
	// Decision is built by the router with [CommentDecision]. Its Location is the repository scope of the comment's
	// repository and the subject {change, the repository the router's subject rule picks, PR.NodeID}.
	Decision authz.Decision
}

// ChangeHandler handles a command on a pull request. It builds its own authz target for each execution, so the
// router holds no row for a change.
type ChangeHandler interface {
	// HandleChangeCommand runs after the re-read and the rate limit, outside any transaction, and returns the
	// function the loop runs in its transaction. An error wrapping [ErrRefused] means no action.
	HandleChangeCommand(ctx context.Context, cmd ChangeCommand) (func(ctx context.Context, tx store.Txn) error, error)
}

// ChangeVerb is a registered command that acts on a pull request. It takes only a revision, no choice, and shares
// one namespace with [Verb].
type ChangeVerb struct {
	Name      string
	Operation authz.Operation
	Handler   ChangeHandler
}

func (v ChangeVerb) validate() error {
	if !validVerbName(v.Name) {
		return fmt.Errorf("loop: change verb name %q must match [a-z][a-z-]*, at most 32 bytes", v.Name)
	}
	if v.Operation == "" || v.Handler == nil {
		return fmt.Errorf("loop: change verb %q needs an operation and a handler", v.Name)
	}
	return nil
}

// Authorizer is [authz.Authorizer]'s Authorize.
type Authorizer interface {
	Authorize(ctx context.Context, tx authz.Tx, d authz.Decision, t authz.Target) (authz.Grant, error)
}

// RouterConfig configures [Router].
type RouterConfig struct {
	// Forge is the install's forge, in the decisions' principals.
	Forge string
	// PerPrincipal and PerRepo limit commands before they reach authorization. Defaults: 5 per principal, one more
	// every 10 seconds; 30 per repository, one more every 2 seconds.
	PerPrincipal, PerRepo Limit
	// MaxBuckets bounds each limiter's memory, and separately the memory of which work items already hold a slot.
	// Default 10000.
	MaxBuckets int
	// MaxDeferral is the longest a rate-limited command is made to wait. A command that would wait longer is refused
	// with [ReplyRateLimited] and its subject settles, so nothing sits dirty forever under a flood. Default 1 hour.
	MaxDeferral time.Duration
	// FenceRecheck is how long a command deferred by a halt waits before it looks again. Default 30 seconds.
	FenceRecheck time.Duration
}

// RouterDeps are [Router]'s dependencies. All are required.
type RouterDeps struct {
	Authz  Authorizer
	Reader Reader
	Now    func() time.Time
	Logger *slog.Logger
	// Verbs are the registered issue commands. Real issue verbs arrive with WI-19.
	Verbs []Verb
	// ChangeVerbs are the registered pull-request commands (optional). Their names share a namespace with Verbs.
	ChangeVerbs []ChangeVerb
	// IssueVerbs are the registered issue commands that act through a handler (optional), such as the intake
	// state machine's. Their names share a namespace with Verbs and ChangeVerbs.
	IssueVerbs []IssueVerb
	// Fence is the installation's halt state (SEC-6). It is optional: nil means unfenced. While halted, every verb
	// but a control verb is deferred before it is charged, re-read or handled. Plain comments are never fenced.
	Fence Fence
}

// Router turns a re-read comment into at most one authorized state change (NFR-5, SEC-10).
//
// For each command it: parses the closed grammar; rate-limits per principal and per repository, before anything
// that writes; re-reads the issue the comment is on; builds the [authz.Decision] from the re-read comment (the
// decision ID is the canonical forge comment ID, never the delivery ID); and returns a function that, inside the
// loop's one transaction, resolves the [authz.Target] from the store row, calls Authorize with that transaction
// and then writes the row with a compare-and-swap on the row version and the grant's target revision. The
// consumed decision, the grant's audit entry and the state change commit with the item's completion, or not at all.
type Router struct {
	d         RouterDeps // a private copy of the dependencies
	cfg       RouterConfig
	verbs     map[string]Verb
	changes   map[string]ChangeVerb
	issues    map[string]IssueVerb
	grammar   *Grammar
	principal *limiter
	repo      *limiter

	mu     sync.Mutex // guards slots and, with it, the order both limiters are charged in
	slots  map[string]slot
	order  []string // work keys in the order they took a slot (so by expiry), for O(1) eviction
	head   int
	maxLen int
	ttl    time.Duration
}

// slot is the place a work item holds in the rate limiter's FIFO: it was charged once, and may act from at.
type slot struct{ at, until time.Time }

// NewRouter returns a router.
func NewRouter(d RouterDeps, cfg RouterConfig) (*Router, error) {
	switch {
	case d.Authz == nil:
		return nil, errors.New("loop: nil authorizer")
	case d.Reader == nil:
		return nil, errors.New("loop: nil reader")
	case d.Now == nil:
		return nil, errors.New("loop: nil clock")
	case d.Logger == nil:
		return nil, errors.New("loop: nil logger")
	case cfg.Forge == "":
		return nil, errors.New("loop: router needs a forge")
	case cfg.MaxBuckets < 0:
		return nil, errors.New("loop: negative bucket bound")
	}
	r := &Router{d: d, cfg: cfg, verbs: map[string]Verb{}, changes: map[string]ChangeVerb{}, issues: map[string]IssueVerb{}}
	names := map[string]bool{}
	for _, v := range d.Verbs {
		if err := v.validate(); err != nil {
			return nil, err
		}
		if _, dup := names[v.Name]; dup {
			return nil, fmt.Errorf("loop: verb %q registered twice", v.Name)
		}
		names[v.Name] = v.Choice
		r.verbs[v.Name] = v
	}
	for _, v := range d.ChangeVerbs {
		if err := v.validate(); err != nil {
			return nil, err
		}
		if _, dup := names[v.Name]; dup {
			return nil, fmt.Errorf("loop: verb %q registered twice", v.Name)
		}
		names[v.Name] = false
		r.changes[v.Name] = v
	}
	for _, v := range d.IssueVerbs {
		if err := v.validate(); err != nil {
			return nil, err
		}
		if _, dup := names[v.Name]; dup {
			return nil, fmt.Errorf("loop: verb %q registered twice", v.Name)
		}
		names[v.Name] = v.Choice
		r.issues[v.Name] = v
	}
	g, err := NewGrammar(names)
	if err != nil {
		return nil, err
	}
	r.grammar = g
	pp, rp := cfg.PerPrincipal, cfg.PerRepo
	if pp == (Limit{}) {
		pp = Limit{Burst: 5, Every: 10 * time.Second}
	}
	if rp == (Limit{}) {
		rp = Limit{Burst: 30, Every: 2 * time.Second}
	}
	if pp.Burst < 1 || pp.Every <= 0 || rp.Burst < 1 || rp.Every <= 0 {
		return nil, errors.New("loop: a rate limit needs a burst of at least 1 and a positive interval")
	}
	maxB := cfg.MaxBuckets
	if maxB == 0 {
		maxB = 10000
	}
	if cfg.MaxDeferral < 0 {
		return nil, errors.New("loop: negative deferral cap")
	}
	if r.cfg.MaxDeferral == 0 {
		r.cfg.MaxDeferral = time.Hour
	}
	if cfg.FenceRecheck < 0 {
		return nil, errors.New("loop: negative fence recheck")
	}
	if r.cfg.FenceRecheck == 0 {
		r.cfg.FenceRecheck = defaultFenceRecheck
	}
	r.slots, r.maxLen, r.ttl = map[string]slot{}, maxB, r.cfg.MaxDeferral+time.Hour
	r.principal = newLimiter(d.Now, pp, maxB)
	r.repo = newLimiter(d.Now, rp, maxB)
	return r, nil
}

// command is a parsed command line resolved to its registered verb: an issue verb, or (change != nil) a change
// verb, whose verb holds only the name and operation.
type command struct {
	verb     Verb
	change   *ChangeVerb
	issue    *IssueVerb
	revision string
	choice   string
}

// Command is a parsed command line: "/lightsout <verb> <revision> [<choice>]".
type Command struct {
	Verb, Revision, Choice string
}

// Grammar is the closed command grammar over a fixed set of verb names. Contract activation re-reads a comment by ID
// at execution and uses a Grammar and [CommentDecision] to parse it and build its decision exactly as the [Router]
// does (without the rate limiter).
type Grammar struct {
	verbs map[string]bool // name -> takes a choice
}

// NewGrammar returns the grammar of the given verbs, each name mapped to whether the verb takes a choice. A name
// must match [a-z][a-z-]*, at most 32 bytes.
func NewGrammar(verbs map[string]bool) (*Grammar, error) {
	g := &Grammar{verbs: make(map[string]bool, len(verbs))}
	for name, choice := range verbs {
		if !validVerbName(name) {
			return nil, fmt.Errorf("loop: verb name %q must match [a-z][a-z-]*, at most 32 bytes", name)
		}
		g.verbs[name] = choice
	}
	return g, nil
}

// parse resolves the command in body to a registered verb.
func (r *Router) parse(body string) (command, ReplyCode) {
	c, code := r.grammar.Parse(body)
	if code != "" {
		return command{}, code
	}
	if v, ok := r.verbs[c.Verb]; ok {
		return command{verb: v, revision: c.Revision, choice: c.Choice}, ""
	}
	if iv, ok := r.issues[c.Verb]; ok {
		return command{verb: Verb{Name: iv.Name, Operation: iv.Operation, Choice: iv.Choice}, issue: &iv, revision: c.Revision, choice: c.Choice}, ""
	}
	cv := r.changes[c.Verb]
	return command{verb: Verb{Name: cv.Name, Operation: cv.Operation}, change: &cv, revision: c.Revision}, ""
}

// Parse extracts the command in body. The grammar is closed and deliberately strict, because the comment's text is
// all the human typed and GitHub renders it, so anything that could render as quoted, hidden or code must not act:
//
//   - the whole comment, after trimming trailing spaces, tabs, CRs and LFs and leading blank lines, is exactly one
//     line: "/lightsout <verb> <revision> [<choice>]". Any other text (before, after, in a quote, a fence, an HTML
//     comment or a link reference) means there is no command, so "LGTM" above it or a quoted reply cancels it. A line
//     break or CR inside means no command, and so does leading indentation (four columns render as code);
//   - tokens are separated by exactly one space;
//   - the verb must be registered and the arguments must match its schema exactly (a 40- or 64-digit lowercase hex
//     revision, and for a choice verb a 64-digit hex digest);
//   - an oversized body or line, invalid UTF-8, and any control or format character (other than line breaks and
//     tabs) in a comment that starts with the command prefix mean no action.
//
// It returns [ReplyNoCommand] for a comment that does not start with the command. It never returns text from the
// body.
func (g *Grammar) Parse(body string) (Command, ReplyCode) {
	line := strings.TrimRight(strings.TrimLeft(body, "\r\n"), " \t\r\n")
	if !strings.HasPrefix(line, commandPrefix) {
		return Command{}, ReplyNoCommand
	}
	if len(body) > maxBodyBytes || len(line) > maxCommandLine || !utf8.ValidString(body) || hasHidden(body) ||
		strings.ContainsAny(line, "\r\n") {
		return Command{}, ReplySyntax
	}
	toks := strings.Split(line, " ")
	for _, t := range toks {
		if t == "" {
			return Command{}, ReplySyntax
		}
	}
	if toks[0] != commandPrefix || len(toks) < 2 {
		return Command{}, ReplySyntax
	}
	choice, ok := g.verbs[toks[1]]
	if !ok {
		return Command{}, ReplyUnknownVerb
	}
	args := toks[2:]
	want := 1
	if choice {
		want = 2
	}
	if len(args) != want || !isHexDigest(args[0], 40, 64) || (choice && !isHexDigest(args[1], 64)) {
		return Command{}, ReplyBadArgs
	}
	c := Command{Verb: toks[1], Revision: args[0]}
	if choice {
		c.Choice = args[1]
	}
	return c, ""
}

// hasHidden reports a control or format character other than newline, carriage return and tab, so a command cannot
// carry anything a reader cannot see.
func hasHidden(s string) bool {
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029 {
			return true
		}
	}
	return false
}

func isHexDigest(s string, lens ...int) bool {
	ok := false
	for _, n := range lens {
		ok = ok || len(s) == n
	}
	if !ok {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// errRateLimited is the cause of a deferred command.
var errRateLimited = errors.New("loop: command rate limited")

// Route handles one re-read comment. hintRepo is the repository the delivery named, which the comment's own
// repository must agree with, and workKey is the re-read work item being run. It returns a function for the loop's
// transaction if the comment holds a command that should be tried, or nil and a [ReplyCode] saying why nothing will
// happen.
//
// Rate limiting reserves a place in a first-in-first-out queue, like a token bucket's Reserve: a command that finds
// no token is deferred by a [RetryError] whose After is its own place, so each deferred item retries once, at its
// turn, and does not count toward MaxAttempts. A command that would wait longer than MaxDeferral is refused with
// [ReplyRateLimited] instead, and its subject settles. The charge is made once per WORK ITEM, so the item's own
// retries (a CAS conflict, a role-lookup failure) are free; a new item (for example one an edit of the same comment
// caused) is charged again, so editing a comment cannot write audited denials for free. Other errors are failures to
// re-read, which the loop retries by their type. A refusal is never an error here.
func (r *Router) Route(ctx context.Context, c forge.Comment, hintRepo, workKey string) (func(ctx context.Context, tx store.Txn) error, ReplyCode, error) {
	cmd, code := r.parse(c.Body)
	if code != "" {
		return nil, code, nil // not audited: the limiter protects the audit backend from what is not even a command
	}
	// While halted, every verb but a control verb waits (SEC-6), before any charge, forge read or handler, so a halted
	// installation spends no rate-limit tokens and makes no side effect. The state is checked again inside the loop's
	// transaction, so a halt that commits after this check still stops the action.
	fence := r.d.Fence != nil && (cmd.issue == nil || !cmd.issue.Control)
	if fence {
		halted, herr := r.d.Fence.HaltedNow(ctx)
		if derr := fenceDeferral(ctx, r.d.Logger, r.cfg.FenceRecheck, halted, herr); derr != nil {
			return nil, "", derr
		}
	}
	fn, code, err := r.route(ctx, c, hintRepo, workKey, cmd)
	if fence {
		fn = fenced(r.d.Fence, r.d.Logger, r.cfg.FenceRecheck, fn)
	}
	return fn, code, err
}

// route is [Router.Route] after the parse and the fence.
func (r *Router) route(ctx context.Context, c forge.Comment, hintRepo, workKey string, cmd command) (func(ctx context.Context, tx store.Txn) error, ReplyCode, error) {
	if c.Author.ID == "" || c.Repo == "" {
		return nil, ReplyRefused, nil
	}
	// Rate limit before anything durable: every denial is an audit write. The comment's author comes from the
	// re-read (the signed hint names no author, so there is nothing to limit by before the re-read), and so does the
	// repository, so a forged hint cannot spend another principal's tokens.
	// A control verb skips the repository bucket only where its Exempt says so: on the control issue (SEC-6, SEC-11).
	exempt := false
	if cmd.issue != nil && cmd.issue.Control && cmd.issue.Exempt != nil {
		var xerr error
		if exempt, xerr = cmd.issue.Exempt(ctx, c); xerr != nil {
			return nil, "", fmt.Errorf("check rate-limit exemption: %w", xerr)
		}
	}
	switch wait, verdict := r.charge(workKey, c, exempt); verdict {
	case chargeDefer:
		r.d.Logger.InfoContext(ctx, "command_deferred", "reply", ReplyRateLimited, "delay", wait)
		return nil, ReplyRateLimited, &RetryError{After: wait, Deferred: true, Err: errRateLimited}
	case chargeRefuse:
		r.d.Logger.InfoContext(ctx, "command_refused", "reply", ReplyRateLimited)
		return nil, ReplyRateLimited, nil
	case chargeAdmit:
	}
	issue, err := r.d.Reader.GetIssue(ctx, c.Repo, c.Issue)
	switch {
	case errors.Is(err, forge.ErrNotFound) || (err == nil && issue.NodeID == ""):
		return nil, ReplyRefused, nil
	case err != nil:
		return nil, "", fmt.Errorf("get issue: %w", err)
	}
	if cmd.change != nil {
		return r.routeChange(ctx, c, issue, hintRepo, cmd)
	}
	if cmd.issue != nil {
		return r.routeIssue(ctx, c, issue, hintRepo, cmd)
	}
	return r.apply(c, issue, hintRepo, cmd), "", nil
}

// routeChange hands a command on a pull request to its handler. A change verb on a plain issue names no change, so
// nothing is audited.
func (r *Router) routeChange(ctx context.Context, c forge.Comment, pr forge.Issue, hintRepo string, cmd command) (func(ctx context.Context, tx store.Txn) error, ReplyCode, error) {
	if !pr.IsPullRequest {
		return nil, ReplyRefused, nil
	}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(c.Repo)},
		Subject: audit.Subject{Kind: audit.SubjectChange, Repo: subjectRepo(c, pr, hintRepo), ID: pr.NodeID},
	}
	parsed := Command{Verb: cmd.verb.Name, Revision: cmd.revision}
	fn, err := cmd.change.Handler.HandleChangeCommand(ctx, ChangeCommand{
		Comment: c, PR: pr, Command: parsed, Decision: CommentDecision(r.cfg.Forge, c, loc, cmd.change.Operation, parsed),
	})
	return r.wrapHandled(ctx, fn, err, "handle change command", "change handler returned no function")
}

// routeIssue hands a command on an issue to its handler. An issue verb on a pull request names no issue, so
// nothing is audited and the handler is not called (INT-1: intake reads issues only). A control verb is the
// exception: its handler sees the pull request and must deny and audit it.
func (r *Router) routeIssue(ctx context.Context, c forge.Comment, issue forge.Issue, hintRepo string, cmd command) (func(ctx context.Context, tx store.Txn) error, ReplyCode, error) {
	if issue.IsPullRequest && !cmd.issue.Control { // a control verb's handler denies and audits a pull request
		r.d.Logger.InfoContext(ctx, "command_refused", "reply", ReplyRefused)
		return nil, ReplyRefused, nil
	}
	loc := authz.Location{
		Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(c.Repo)},
		Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: subjectRepo(c, issue, hintRepo), ID: issue.NodeID},
	}
	parsed := Command{Verb: cmd.verb.Name, Revision: cmd.revision, Choice: cmd.choice}
	fn, err := cmd.issue.Handler.HandleIssueCommand(ctx, IssueCommand{
		Comment: c, Issue: issue, Command: parsed, Decision: CommentDecision(r.cfg.Forge, c, loc, cmd.issue.Operation, parsed),
	})
	return r.wrapHandled(ctx, fn, err, "handle issue command", "issue handler returned no function")
}

// wrapHandled turns a handler's result into the router's: ErrRefused means no action, another error is a failure to
// handle, and no function is a permanent invalid. The returned function maps a real denial (audited by Authorize on
// the denial chain) to a refusal, whose reason is never put in the reply or the log.
func (r *Router) wrapHandled(ctx context.Context, fn func(ctx context.Context, tx store.Txn) error, err error, what, noFn string) (func(ctx context.Context, tx store.Txn) error, ReplyCode, error) {
	switch {
	case errors.Is(err, ErrRefused):
		r.d.Logger.InfoContext(ctx, "command_refused", "reply", ReplyRefused)
		return nil, ReplyRefused, nil
	case err != nil:
		return nil, "", fmt.Errorf("%s: %w", what, err)
	case fn == nil:
		return nil, "", Permanent(ReasonInvalid, errors.New(noFn))
	}
	return func(ctx context.Context, tx store.Txn) error {
		err := fn(ctx, tx)
		if err != nil && !errors.Is(err, ErrRefused) && errors.Is(err, authz.ErrDenied) && !TransientDenial(err) {
			return r.refuse(ctx, ReplyRefused)
		}
		return err
	}, "", nil
}

// subjectRepo is the repository the subject is said to live in: the issue's, or the one the delivery named if the
// comment's own repository disagrees with it, so Authorize denies the mismatch as wrong-place.
func subjectRepo(c forge.Comment, issue forge.Issue, hintRepo string) string {
	if string(c.Repo) != hintRepo {
		return hintRepo
	}
	return string(issue.Repo)
}

type chargeVerdict int

const (
	chargeAdmit  chargeVerdict = iota // go on now
	chargeDefer                       // retry after the wait
	chargeRefuse                      // would wait longer than MaxDeferral
)

// charge takes a place for the work item, once: a token from the author's bucket and one from the repository's,
// each allowed to go into debt, so the wait is this item's own turn in the queue. If either wait is beyond
// MaxDeferral nothing is taken and the command is refused, so a refused command spends no one's tokens. Retries of
// the same item find their place and are not charged again.
//
// A control verb on the control issue (SEC-6) is charged to the principal's bucket only (exempt): other principals
// cannot exhaust the repository's bucket and lock the admins out of halting.
func (r *Router) charge(workKey string, c forge.Comment, exempt bool) (time.Duration, chargeVerdict) {
	now := r.d.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expire(now)
	if sl, ok := r.slots[workKey]; ok {
		if wait := sl.at.Sub(now); wait > 0 {
			return wait, chargeDefer // came back early: still its turn later, and no second charge
		}
		return 0, chargeAdmit
	}
	pk := c.Author.Forge + ":" + c.Author.ID
	rk := string(c.Repo)
	pw, pok := r.principal.projected(pk)
	rw, rok := time.Duration(0), true
	if !exempt {
		rw, rok = r.repo.projected(rk)
	}
	wait := max(pw, rw)
	if !pok || !rok || wait > r.cfg.MaxDeferral {
		return 0, chargeRefuse
	}
	r.principal.take(pk)
	if !exempt {
		r.repo.take(rk)
	}
	if len(r.order)-r.head >= r.maxLen { // full: forget the oldest, whose retry (if any) would pay again
		delete(r.slots, r.order[r.head])
		r.head++
	}
	r.slots[workKey] = slot{at: now.Add(wait), until: now.Add(r.ttl)}
	r.order = append(r.order, workKey)
	if r.head > len(r.order)/2 && r.head > 64 {
		r.order = append([]string(nil), r.order[r.head:]...)
		r.head = 0
	}
	if wait > 0 {
		return wait, chargeDefer
	}
	return 0, chargeAdmit
}

// expire drops the places whose time is up. They were inserted in time order with one TTL, so expiry order is
// insertion order and this is O(expired).
func (r *Router) expire(now time.Time) {
	for r.head < len(r.order) {
		k := r.order[r.head]
		sl, ok := r.slots[k]
		if ok && now.Before(sl.until) {
			return
		}
		delete(r.slots, k)
		r.head++
	}
}

func (r *Router) apply(c forge.Comment, issue forge.Issue, hintRepo string, cmd command) func(ctx context.Context, tx store.Txn) error {
	return func(ctx context.Context, tx store.Txn) error {
		row, err := tx.Get(ctx, store.KindIssue, issue.NodeID)
		missing := errors.Is(err, store.ErrNotFound)
		if err != nil && !missing {
			return fmt.Errorf("get issue row: %w", err)
		}
		// The location is built only from what the forge says now: the comment's repository, and the issue's, which
		// must also be the one the delivery named. The target comes from the store row. Authorize compares them, so a
		// comment in another repository, an issue that moved, a transferred row or a hint that disagrees is denied
		// as wrong-place and audited on the denial chain, like every other denial.
		subRepo := subjectRepo(c, issue, hintRepo)
		loc := authz.Location{
			Scope:   authz.Scope{Kind: authz.ScopeRepo, ID: string(c.Repo)},
			Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: subRepo, ID: issue.NodeID},
		}
		target := authz.Target{Operation: cmd.verb.Operation, Scope: loc.Scope, Subject: audit.Subject{Kind: audit.SubjectIssue, Repo: string(c.Repo), ID: issue.NodeID}}
		if !missing {
			target.Scope = authz.Scope{Kind: authz.ScopeRepo, ID: row.Repo}
			target.Subject = audit.Subject{Kind: audit.SubjectIssue, Repo: row.Repo, ID: row.ID}
			target.Revision = row.CurrentRevision
			if cmd.verb.Choice {
				target.Choice = cmd.verb.TargetChoice(row)
			}
			if cmd.verb.Paths != nil {
				target.Paths = cmd.verb.Paths(row)
			}
		} // a missing row has no revision, which Authorize denies (and audits) as malformed
		grant, err := r.d.Authz.Authorize(ctx, tx, CommentDecision(r.cfg.Forge, c, loc, cmd.verb.Operation, Command{Verb: cmd.verb.Name, Revision: cmd.revision, Choice: cmd.choice}), target)
		if err != nil {
			if errors.Is(err, authz.ErrDenied) && !TransientDenial(err) {
				// A real denial. Authorize audited it on the denial chain, which survives this rollback. The reason
				// is never put in the reply or the log.
				return r.refuse(ctx, ReplyRefused)
			}
			return fmt.Errorf("authorize: %w", err)
		}
		next, err := cmd.verb.Apply(ctx, row, grant)
		if err != nil {
			return fmt.Errorf("apply verb: %w", err)
		}
		if next.Kind != row.Kind || next.ID != row.ID || next.Repo != row.Repo {
			return Permanent(ReasonInvalid, errors.New("verb changed the row's identity"))
		}
		// Act only conditional on the exact revision the grant bound: a proposal that moved since is ErrConflict,
		// the whole transaction (grant included) rolls back, and the retry denies the now-stale decision (CON-8).
		if _, err = tx.Put(ctx, next, row.Version, grant.Target.Revision); err != nil {
			return fmt.Errorf("write issue row: %w", err)
		}
		r.d.Logger.InfoContext(ctx, "command_applied", "reply", ReplyApplied, "verb", cmd.verb.Name)
		return nil
	}
}

// refuse logs the fixed reason code and returns an error the loop treats as final for the item.
func (r *Router) refuse(ctx context.Context, code ReplyCode) error {
	r.d.Logger.InfoContext(ctx, "command_refused", "reply", code)
	return fmt.Errorf("%w: %s", ErrRefused, code)
}

// CommentDecision builds the authz decision from a re-read comment. Everything but the revision, choice and
// operation comes from the forge, not from the text. Authenticated is set unconditionally, so it is correct ONLY for
// a comment just re-read through the factory's authenticated forge client: the author, repository, edit state and
// time are then the forge's own answer, not the webhook's (the webhook only said "re-read X"). The caller must never
// pass a comment from a payload.
//
// A comment posted through an app is not its author's word (#27): whatever the author's actor kind, the principal is
// then an app, which authz denies as "not a person".
func CommentDecision(forgeName string, c forge.Comment, loc authz.Location, op authz.Operation, cmd Command) authz.Decision {
	integrity := authz.IntegrityUnknown // EditUnknown (and anything new) fails closed
	switch c.Edit {
	case forge.EditOriginal:
		integrity = authz.IntegrityOriginal
	case forge.EditEdited:
		integrity = authz.IntegrityEdited
	case forge.EditUnknown:
	}
	kind := authz.PrincipalKind("")
	switch c.Author.Kind {
	case forge.ActorUser:
		kind = authz.PrincipalUser
	case forge.ActorBot:
		kind = authz.PrincipalBot
	case forge.ActorApp:
		kind = authz.PrincipalApp
	case forge.ActorUnknown:
	}
	if c.ViaApp != "" {
		kind = authz.PrincipalApp
	}
	return authz.Decision{
		// The canonical forge ID of the comment: forge, event kind and event ID. Never the delivery ID, which
		// differs between redeliveries of the same comment (NFR-5).
		ID:            forgeName + ":issue-comment:" + c.ID,
		Channel:       authz.ChannelIssueComment,
		Principal:     authz.Principal{Forge: c.Author.Forge, ID: c.Author.ID, Login: c.Author.Login, Kind: kind},
		Authenticated: true,
		Location:      loc,
		Operation:     op,
		Revision:      cmd.Revision,
		Choice:        cmd.Choice,
		Integrity:     integrity,
		Created:       c.Created,
	}
}

// comment re-reads the comment a subject names and routes its command. It returns the function to run in the
// transaction ([noAction] if nothing acts).
func (e *Events) comment(ctx context.Context, key store.SubjectKey, workKey string) (func(context.Context, store.Txn) error, error) {
	c, err := e.d.Reader.GetComment(ctx, forge.RepoID(key.Repo), key.ID)
	if errors.Is(err, forge.ErrNotFound) {
		e.d.Logger.InfoContext(ctx, "comment_gone") // deleted, or moved by a transfer: no action
		return noAction, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get comment: %w", err)
	}
	// The comment's actual repository is checked against scope at execution, not the hint's: a transfer can have
	// moved it out of scope since the delivery.
	if serr := e.checkScope(ctx, e.cfg.InstallationID, string(c.Repo)); serr != nil {
		return nil, serr
	}
	if c.ID != key.ID {
		e.d.Logger.InfoContext(ctx, "comment_mismatch")
		return noAction, nil
	}
	act, code, err := e.d.Commands.Route(ctx, c, key.Repo, workKey)
	if err != nil {
		return nil, err
	}
	if act == nil {
		e.d.Logger.InfoContext(ctx, "comment_no_action", "reply", code)
		if code == ReplyNoCommand && e.d.Issues != nil {
			// A plain comment is conversation the issue's intake state may depend on: ask for an issue re-read. Only
			// a comment with no command does, so a malformed, unknown, rate-limited or refused one costs nothing more.
			issueKey := IssueSubject(e.cfg.Forge, c.Repo, c.Issue)
			return func(ctx context.Context, tx store.Txn) error { return WantReread(ctx, tx, issueKey) }, nil
		}
		return noAction, nil
	}
	return act, nil
}

// noAction is the transaction function of a comment that leads to no action.
func noAction(context.Context, store.Txn) error { return nil }
