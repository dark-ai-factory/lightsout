// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/elliott-davis/lightsout/internal/api"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// eventIssues is the forge event name of an issue's lifecycle.
const eventIssues = "issues"

// Work kinds this package handles. KindForgeEvent is what webhook ingest enqueues.
const (
	KindForgeEvent = api.WorkKind
	KindReread     = "reread"
)

// Subject types. Only comments act in v1.
const (
	subjectComment = "comment"
	subjectIssue   = "issue"
	typeMembership = "membership"
	// subjectRuleset is a repository ruleset or branch protection rule that changed. It only wakes the repository's
	// verify subject (SEC-2).
	subjectRuleset = "ruleset"
)

// EventsConfig configures [Events].
type EventsConfig struct {
	// Forge and InstallationID are this install's. A work item for another forge is dead-lettered.
	Forge          string
	InstallationID string
	// RepairBatch is how many dirty subjects one repair pass handles. Default 100.
	RepairBatch int
	// RepairEvery is how often the repair task runs. Default 30 seconds.
	RepairEvery time.Duration
	// FenceRecheck is how long a re-read deferred by a halt waits before it looks again. Default 30 seconds.
	FenceRecheck time.Duration
	// RefusalRepairPasses is how many repair passes skip a subject after its re-read was dead-lettered
	// forge-forbidden or forge-not-found. Default 10, about 5 minutes at the default RepairEvery.
	RefusalRepairPasses int
}

// maxCooling bounds the repair cooldown map. When it is full a new refusal records no cooldown.
const maxCooling = 4096

// EventsDeps are [Events]' dependencies. All are required.
type EventsDeps struct {
	// Store is used for the snapshot read of a subject's wanted count and by the repair scan. State changes go
	// through the loop's transaction (see [Outcome]), never through this.
	Store  store.Store
	Scope  Scope
	Reader Reader
	// Commands routes a comment's command to authorization and the state change.
	Commands *Router
	Logger   *slog.Logger
	// Issues re-reads issue subjects (the intake state machine, WI-19). It is optional: nil keeps the placeholder
	// that settles an issue re-read without reading it, so an install without intake behaves as before.
	Issues IssueRereader
	// Fence is the installation's halt state (SEC-6). It is optional: nil means unfenced. While halted, a re-read of
	// anything but a comment is deferred before it reads the forge, and re-checked inside the loop transaction.
	Fence Fence
	// Verify re-reads pull requests and the repository for the verify orchestrator (WI-18). It is optional: nil keeps
	// the placeholder that settles those re-reads without reading anything.
	Verify VerifyRereader
	// Acceptance re-reads feature acceptance subjects (WI-24, PIP-3). It is optional: nil keeps the placeholder that
	// settles those re-reads without reading anything.
	Acceptance AcceptanceRereader
	// Union re-reads a repository's Union schedule and trains (WI-26, PIP-11). It is optional: nil keeps the
	// placeholder that settles those re-reads without reading anything.
	Union TrainRereader
}

// Events handles webhook hints and the durable per-subject re-reads they coalesce into (NFR-5).
//
// A forge-event item says only "re-read X". It scope-checks every repository the hint names and, in one
// transaction, bumps the subject's wanted counter and, if no re-read is outstanding, enqueues one. A delivery that
// finds a re-read outstanding therefore still leaves its mark in the counter, so the re-read that is running
// cannot finish without noticing that another one is still needed (a deduplicated delivery never loses a re-read).
// The re-read item takes a snapshot of the counter before it reads, re-reads the authoritative objects, and when
// it finishes records done = snapshot and, if more was wanted meanwhile, enqueues its successor in the same
// transaction. Work keys are "reread/<subject>/<n>" and n only increases, so a key is never reused.
type Events struct {
	cfg EventsConfig
	d   EventsDeps // a private copy of the dependencies

	mu     sync.Mutex
	cursor store.SubjectKey // where the repair scan resumes, so it rotates through every dirty subject
	// cooling holds the repair passes still to skip for a subject whose re-read was refused. It lives in memory and
	// is best effort: a restart forgets it, which only brings the next re-read forward.
	cooling map[store.SubjectKey]int
}

// NewEvents returns the event handlers.
func NewEvents(d EventsDeps, cfg EventsConfig) (*Events, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("loop: nil store")
	case d.Scope == nil:
		return nil, errors.New("loop: nil scope")
	case d.Reader == nil:
		return nil, errors.New("loop: nil reader")
	case d.Commands == nil:
		return nil, errors.New("loop: nil command router")
	case d.Logger == nil:
		return nil, errors.New("loop: nil logger")
	case cfg.Forge == "" || cfg.InstallationID == "":
		return nil, errors.New("loop: events need a forge and an installation ID")
	case cfg.RepairBatch < 0 || cfg.RepairEvery < 0 || cfg.FenceRecheck < 0 || cfg.RefusalRepairPasses < 0:
		return nil, errors.New("loop: negative events configuration")
	}
	if cfg.RepairBatch == 0 {
		cfg.RepairBatch = 100
	}
	if cfg.RepairEvery == 0 {
		cfg.RepairEvery = 30 * time.Second
	}
	if cfg.FenceRecheck == 0 {
		cfg.FenceRecheck = defaultFenceRecheck
	}
	if cfg.RefusalRepairPasses == 0 {
		cfg.RefusalRepairPasses = 10
	}
	return &Events{cfg: cfg, d: d, cooling: make(map[store.SubjectKey]int)}, nil
}

// Handlers returns the handlers to register with the loop.
func (e *Events) Handlers() map[string]Handler {
	return map[string]Handler{
		KindForgeEvent: {Handle: e.handleEvent},
		KindReread:     {Handle: e.handleReread, Dead: e.deadReread},
	}
}

// Task returns the repair scan as a periodic task for [Deps.Tasks].
func (e *Events) Task() Task {
	return Task{Name: "repair-subjects", Every: e.cfg.RepairEvery, Run: func(ctx context.Context) error {
		_, err := e.Repair(ctx)
		return err
	}}
}

// eventPayload is the work item ingest enqueues (internal/api, workPayload). It is decoded strictly: an unknown
// or duplicate key is a malformed item, not something to guess at.
type eventPayload struct {
	Version    int             `json:"v"`
	Forge      string          `json:"forge"`
	DeliveryID string          `json:"delivery_id"`
	Hint       forge.EventHint `json:"hint"`
}

// rereadPayload names the subject to re-read. It carries no hint content: what to read is derived from the key,
// and everything read is re-checked against scope at execution.
type rereadPayload struct {
	Version int              `json:"v"`
	Subject store.SubjectKey `json:"subject"`
}

// parseReread decodes a re-read payload strictly and checks its subject.
func parseReread(raw []byte) (rereadPayload, bool) {
	var p rereadPayload
	if err := decodeStrict(raw, &p); err != nil {
		return rereadPayload{}, false
	}
	return p, p.Version == 1 && p.Subject.Validate() == nil
}

func decodeStrict(raw []byte, v any) error {
	return json.Unmarshal(raw, v, json.RejectUnknownMembers(true))
}

// handleEvent turns one delivery's hint into a bump of its subject's wanted counter.
func (e *Events) handleEvent(ctx context.Context, item store.WorkItem) (Outcome, error) {
	var p eventPayload
	if err := decodeStrict(item.Payload, &p); err != nil || p.Version != 1 {
		return Outcome{}, Permanent(ReasonInvalid, nil)
	}
	if p.Forge != e.cfg.Forge {
		return Outcome{}, Permanent(ReasonWrongForge, nil)
	}
	// Every repository the hint names must be in scope, as at ingest: scope may have changed since, and the hint is
	// never authority. An installation-level event is checked by installation alone (empty repository ID).
	repos := p.Hint.ScopedRepositoryIDs()
	if len(repos) == 0 {
		repos = []string{""}
	}
	if err := e.checkScope(ctx, p.Hint.InstallationID, repos...); err != nil {
		return Outcome{}, err
	}
	key, err := subjectKey(p.Forge, p.Hint)
	if err != nil {
		return Outcome{}, err
	}
	// A review of a pull request keeps its own subject and also wakes the pull request's, which owns the verdict.
	var pr *store.SubjectKey
	if e.d.Verify != nil && p.Hint.Event == "pull_request_review" {
		if n, ok := canonicalNumber(p.Hint.Subject.Number); ok {
			k := PRSubject(p.Forge, forge.RepoID(p.Hint.RepositoryID), n)
			pr = &k
		}
	}
	// An issue event also wakes the issue's acceptance subject, so a close or reopen reaches the scheduler (PIP-3).
	var acc *store.SubjectKey
	if e.d.Acceptance != nil && p.Hint.Event == eventIssues {
		if n, ok := canonicalNumber(p.Hint.Subject.Number); ok {
			k := AcceptanceSubject(p.Forge, forge.RepoID(p.Hint.RepositoryID), n)
			acc = &k
		}
	}
	// The subjects are taken in the order the whole install uses (see [AcceptanceSubject]): the pull request's, then
	// the event's own (the issue's), then the acceptance subject (NFR-5, P6).
	return Apply(func(ctx context.Context, tx store.Txn) error {
		if pr != nil {
			if err := e.want(ctx, tx, *pr); err != nil {
				return err
			}
		}
		if err := e.want(ctx, tx, key); err != nil {
			return err
		}
		if acc != nil {
			return e.want(ctx, tx, *acc)
		}
		return nil
	}), nil
}

// checkScope returns a [PermanentError] with [ReasonOutOfScope] if any repo is out of scope, and the scope's own
// error (transient) if it cannot answer.
func (e *Events) checkScope(ctx context.Context, installation string, repos ...string) error {
	for _, r := range repos {
		ok, err := e.d.Scope.Allowed(ctx, e.cfg.Forge, installation, r)
		if err != nil {
			return fmt.Errorf("check scope: %w", err)
		}
		if !ok {
			return Permanent(ReasonOutOfScope, nil)
		}
	}
	return nil
}

// subjectKey derives the subject a hint is about. A closed table maps events to subject types.
//
// An issue is keyed by its number ("n<number>"), with the repository as part of the key: an issue number is immutable
// and never reused within a repository, a transfer gives the issue a new number in the new repository (so a new
// key), and intake re-reads by number. An issues hint that carries only an ID keeps the ID key (a legacy form, which
// the re-read settles without acting). Every other subject's ID is the forge's own object ID from the hint.
func subjectKey(forgeName string, h forge.EventHint) (store.SubjectKey, error) {
	typ, ok := map[string]string{
		"issue_comment":             subjectComment,
		eventIssues:                 "issue",
		"sub_issues":                "sub-issue", // a placeholder: sub-issue re-reads are WI-19d
		"pull_request":              "pr",
		"pull_request_review":       "review",
		"check_run":                 "check-run",
		"check_suite":               "check-suite",
		"workflow_job":              "job",
		"workflow_run":              "run",
		"merge_group":               "merge-group",
		"push":                      "ref",
		"installation":              "install",
		"installation_repositories": "install",
		"member":                    "member",
		"membership":                typeMembership,
		"repository":                "repo",
		"repository_ruleset":        subjectRuleset,
		"branch_protection_rule":    subjectRuleset,
		// Branch protection switched on or off for the repository: the same wake as a rule change.
		"branch_protection_configuration": subjectRuleset,
	}[h.Event]
	if !ok {
		return store.SubjectKey{}, Permanent(ReasonInvalid, nil)
	}
	s := h.Subject
	var id string
	switch {
	case h.Event == eventIssues && issueNumber(s.Number):
		id = "n" + s.Number
	case s.Ref != "" && (h.Event == "push" || h.Event == "merge_group"):
		sum := sha256.Sum256([]byte(s.Ref)) // a ref can be long and holds characters a key must not
		id = "ref-" + hex.EncodeToString(sum[:])
	case h.Event == "pull_request" && issueNumber(s.Number):
		id = "n" + s.Number
	case s.ID != "":
		id = s.ID
	case s.Number != "":
		id = "n" + s.Number
	case s.SHA != "":
		id = s.SHA
	default:
		id = h.InstallationID
	}
	if h.RepositoryID == "" && !repoless[h.Event] {
		return store.SubjectKey{}, Permanent(ReasonInvalid, nil) // a repository-bound event with no repository
	}
	key := store.SubjectKey{Forge: forgeName, Repo: h.RepositoryID, Type: typ, ID: id}
	if err := key.Validate(); err != nil {
		return store.SubjectKey{}, Permanent(ReasonInvalid, nil)
	}
	return key, nil
}

// issueNumber reports whether s is a canonical positive decimal number: digits only, no leading zero.
func issueNumber(s string) bool {
	if s == "" || len(s) > 18 || s[0] == '0' {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// repoless are the events that name no repository of their own: they are scope-checked by installation alone. Any
// other event must carry its repository.
var repoless = map[string]bool{"installation": true, "installation_repositories": true, "membership": true}

func rereadKey(key store.SubjectKey, n int64) string {
	return "reread/" + key.String() + "/" + strconv.FormatInt(n, 10)
}

// next makes s's next re-read outstanding and returns its work item. n never repeats for a subject, so the key is
// fresh. The caller must write s with [commit] before the item is enqueued.
func next(s *store.Subject) (store.WorkItem, error) {
	s.Allocated++
	s.Outstanding = rereadKey(s.Key, s.Allocated)
	payload, err := json.Marshal(rereadPayload{Version: 1, Subject: s.Key})
	if err != nil {
		return store.WorkItem{}, fmt.Errorf("marshal reread payload: %w", err)
	}
	return store.WorkItem{Key: s.Outstanding, Kind: KindReread, Payload: payload}, nil
}

// commit writes s with the version it was read at, and only then enqueues w if there is one. The order matters on
// PostgreSQL: two transactions that both mean to allocate the same key must lose on the subject's compare-and-swap
// ([store.ErrConflict], a retry), not on the work item's unique key (which would look like a producer collision and
// dead-letter the delivery).
func commit(ctx context.Context, tx store.Txn, s store.Subject, w *store.WorkItem) error {
	if _, err := tx.PutSubject(ctx, s, s.Version); err != nil {
		return fmt.Errorf("write subject: %w", err)
	}
	if w == nil {
		return nil
	}
	if err := tx.Enqueue(ctx, *w); err != nil {
		return fmt.Errorf("enqueue reread: %w", err)
	}
	return nil
}

// want records one more request for the subject and makes sure a re-read is outstanding.
func (e *Events) want(ctx context.Context, tx store.Txn, key store.SubjectKey) error {
	return WantReread(ctx, tx, key)
}

// rereadError carries the failing run's snapshot of the subject's wanted counter to the dead-letter hook, so a
// permanent failure settles only what that run covered.
type rereadError struct {
	Snapshot int64
	Err      error
}

func (f *rereadError) Error() string { return f.Err.Error() }
func (f *rereadError) Unwrap() error { return f.Err }

// handleReread re-reads the subject's authoritative objects. NFR-5.
func (e *Events) handleReread(ctx context.Context, item store.WorkItem) (out Outcome, err error) {
	p, ok := parseReread(item.Payload)
	if !ok {
		return Outcome{}, Permanent(ReasonInvalid, nil)
	}
	key := p.Subject
	if key.Forge != e.cfg.Forge {
		return Outcome{}, Permanent(ReasonWrongForge, nil)
	}
	// The snapshot is taken before anything is read: every request counted in it is reflected in what is read next,
	// and a request that arrives later stays counted as wanted.
	var snap int64
	serr := e.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		s, gerr := tx.GetSubject(ctx, key)
		snap = s.Wanted
		return gerr
	})
	if errors.Is(serr, store.ErrNotFound) {
		return Outcome{}, Permanent(ReasonNoSubject, nil)
	}
	if serr != nil {
		return Outcome{}, fmt.Errorf("snapshot subject: %w", serr)
	}
	fail := func(err error) error { return &rereadError{Snapshot: snap, Err: err} }
	defer func() {
		if r := recover(); r != nil {
			e.d.Logger.ErrorContext(ctx, "reread_panicked", "panic_type", fmt.Sprintf("%T", r))
			out, err = Outcome{}, fail(Permanent(ReasonPanic, nil))
		}
	}()
	if cerr := e.checkScope(ctx, e.cfg.InstallationID, key.Repo); cerr != nil {
		return Outcome{}, fail(cerr)
	}

	// While the installation is halted, nothing but a comment (which may be the resume) is re-read (SEC-6): the check
	// comes before any forge read, and is repeated inside the loop's transaction below.
	if derr := e.fenceNow(ctx, key); derr != nil {
		return Outcome{}, fail(derr)
	}
	act := noAction
	switch key.Type {
	case subjectComment:
		var cerr error
		if act, cerr = e.comment(ctx, key, item.Key); cerr != nil {
			return Outcome{}, fail(cerr)
		}
	case subjectIssue:
		var ierr error
		if act, ierr = e.rereadIssue(ctx, key); ierr != nil {
			return Outcome{}, fail(ierr)
		}
	case subjectAcceptance:
		var aerr error
		if act, aerr = e.rereadAcceptance(ctx, key); aerr != nil {
			return Outcome{}, fail(aerr)
		}
	case subjectTrain:
		var terr error
		if act, terr = e.rereadTrain(ctx, key); terr != nil {
			return Outcome{}, fail(terr)
		}
	case subjectPR, subjectVerify, subjectRuleset, "check-run", "check-suite", "job", "run", "merge-group", "ref":
		var verr error
		if act, verr = e.rereadVerify(ctx, key); verr != nil {
			return Outcome{}, fail(verr)
		}
	default:
		// Placeholder: pull requests, reviews, checks and the rest are re-read by the intake state machine
		// (WI-19) and the verify orchestrator (WI-18). Until they land, the re-read is recorded as handled so the
		// subject settles instead of re-queueing forever.
		e.d.Logger.DebugContext(ctx, "reread_not_implemented", "subject_type", key.Type)
	}
	act = e.fenceAct(key, act)
	// Every callback is guarded here as well as by the loop, so a panic or error carries the snapshot.
	guarded := func(fn func(context.Context, store.Txn) error) func(context.Context, store.Txn) error {
		return func(ctx context.Context, tx store.Txn) (gerr error) {
			defer func() {
				if r := recover(); r != nil {
					e.d.Logger.ErrorContext(ctx, "reread_panicked", "panic_type", fmt.Sprintf("%T", r))
					gerr = fail(Permanent(ReasonPanic, nil))
				}
			}()
			if gerr = fn(ctx, tx); gerr != nil {
				return fail(gerr)
			}
			return nil
		}
	}
	settle := func(ctx context.Context, tx store.Txn) error { return e.settle(ctx, tx, item.Key, key, snap) }
	apply := func(ctx context.Context, tx store.Txn) error {
		if err := settle(ctx, tx); err != nil {
			return err
		}
		return act(ctx, tx)
	}
	return Apply(guarded(apply)).WithFallback(guarded(settle)), nil
}

// rereadIssue re-reads an issue for the intake state machine. With none configured the re-read is recorded as handled
// without reading it, and so is one whose ID is not a canonical issue number (a legacy key).
func (e *Events) rereadIssue(ctx context.Context, key store.SubjectKey) (func(context.Context, store.Txn) error, error) {
	if e.d.Issues == nil {
		e.d.Logger.DebugContext(ctx, "reread_not_implemented", "subject_type", key.Type)
		return noAction, nil
	}
	number, ok := issueNumberOf(key.ID)
	if !ok {
		// A legacy key (a database ID from before intake, or a placeholder): there is nothing to read by it.
		e.d.Logger.DebugContext(ctx, "issue_reread_legacy_key")
		return noAction, nil
	}
	act, err := e.d.Issues.RereadIssue(ctx, forge.RepoID(key.Repo), number)
	if err != nil {
		return nil, err
	}
	if act == nil {
		act = noAction
	}
	return act, nil
}

// rereadAcceptance re-reads a feature's acceptance for the acceptance scheduler. With none configured the re-read is
// recorded as handled, as before, and so is one whose ID is not a canonical issue number.
func (e *Events) rereadAcceptance(ctx context.Context, key store.SubjectKey) (func(context.Context, store.Txn) error, error) {
	if e.d.Acceptance == nil {
		e.d.Logger.DebugContext(ctx, "reread_not_implemented", "subject_type", key.Type)
		return noAction, nil
	}
	number, ok := issueNumberOf(key.ID) // "n<number>", the same form as an issue's
	if !ok {
		e.d.Logger.DebugContext(ctx, "acceptance_reread_legacy_key")
		return noAction, nil
	}
	act, err := e.d.Acceptance.RereadAcceptance(ctx, forge.RepoID(key.Repo), number)
	if err != nil {
		return nil, err
	}
	if act == nil {
		act = noAction
	}
	return act, nil
}

// rereadTrain re-reads a repository's Union schedule. With none configured the re-read is recorded as handled, and so
// is one whose ID is not the repository's train subject. Like every re-read but a comment's, it runs under the halt
// fence (see fenceAct).
func (e *Events) rereadTrain(ctx context.Context, key store.SubjectKey) (func(context.Context, store.Txn) error, error) {
	if e.d.Union == nil {
		e.d.Logger.DebugContext(ctx, "reread_not_implemented", "subject_type", key.Type)
		return noAction, nil
	}
	if key.ID != trainSubjectID {
		e.d.Logger.DebugContext(ctx, "train_reread_legacy_key")
		return noAction, nil
	}
	act, err := e.d.Union.RereadTrain(ctx, forge.RepoID(key.Repo))
	if err != nil {
		return nil, err
	}
	if act == nil {
		act = noAction
	}
	return act, nil
}

// rereadVerify re-reads a pull request or a repository for the verify orchestrator. With none configured the re-read is
// recorded as handled, as before.
func (e *Events) rereadVerify(ctx context.Context, key store.SubjectKey) (func(context.Context, store.Txn) error, error) {
	if e.d.Verify == nil {
		e.d.Logger.DebugContext(ctx, "reread_not_implemented", "subject_type", key.Type)
		return noAction, nil
	}
	var act func(context.Context, store.Txn) error
	var err error
	switch key.Type {
	case subjectPR:
		number, ok := issueNumberOf(key.ID) // "n<number>", the same form as an issue's
		if !ok {
			e.d.Logger.DebugContext(ctx, "pr_reread_legacy_key")
			return noAction, nil
		}
		act, err = e.d.Verify.RereadPullRequest(ctx, forge.RepoID(key.Repo), number)
	case subjectVerify:
		act, err = e.d.Verify.RereadRepo(ctx, forge.RepoID(key.Repo))
	default:
		// Every check, job, run, merge-group, ref and ruleset event is a reason to look at the repository again. The wake is
		// recorded in the transaction that settles this subject.
		act = func(ctx context.Context, tx store.Txn) error {
			return WantReread(ctx, tx, VerifySubject(key.Forge, forge.RepoID(key.Repo)))
		}
	}
	if err != nil {
		return nil, err
	}
	if act == nil {
		act = noAction
	}
	return act, nil
}

// fenceNow is the pre-check of a re-read: a deferral while the installation is halted or the fence unreadable. A comment
// subject, or an install with no fence, is never fenced.
func (e *Events) fenceNow(ctx context.Context, key store.SubjectKey) error {
	if e.d.Fence == nil || key.Type == subjectComment {
		return nil
	}
	halted, err := e.d.Fence.HaltedNow(ctx)
	return fenceDeferral(ctx, e.d.Logger, e.cfg.FenceRecheck, halted, err)
}

// fenceAct wraps a re-read's transaction function so it checks the fence first, inside the loop's transaction.
func (e *Events) fenceAct(key store.SubjectKey, act func(context.Context, store.Txn) error) func(context.Context, store.Txn) error {
	if key.Type == subjectComment {
		return act
	}
	return fenced(e.d.Fence, e.d.Logger, e.cfg.FenceRecheck, act)
}

// settle records that a re-read covered the snapshot, and enqueues the successor if more was wanted since, in the
// same transaction. Increments that arrived after the snapshot are preserved: only Done moves.
func (e *Events) settle(ctx context.Context, tx store.Txn, itemKey string, key store.SubjectKey, snap int64) error {
	s, err := tx.GetSubject(ctx, key)
	if err != nil {
		return fmt.Errorf("get subject: %w", err)
	}
	s.Done = max(s.Done, min(snap, s.Wanted))
	e.clearCooling(key) // a re-read that settled the subject ends any refusal cooldown
	if s.Outstanding == itemKey {
		s.Outstanding = ""
	}
	var w *store.WorkItem
	if s.Dirty() && s.Outstanding == "" {
		it, nerr := next(&s)
		if nerr != nil {
			return nerr
		}
		w = &it
	}
	return commit(ctx, tx, s, w)
}

// deadReread clears the outstanding re-read of a dead-lettered item, atomically with the dead letter. Whether the
// subject stays dirty depends on why. After a transient failure that used every attempt ([ReasonMaxAttempts]) it
// stays dirty, so the repair scan allocates a fresh re-read without another webhook. So it does after a forbidden
// or not-found refusal ([keepsDirty]): a 401 maps to ErrForbidden, the auth transport returns 401s without a fresh
// mint for 30 s after a double refusal, and an owner may accept a pending permission grant without restarting the
// factory, so the same re-read can succeed later. After a permanent one (out of
// scope, malformed, a panic) re-reading cannot help until something changes, so the subject is settled, but only up
// to the failing run's snapshot of wanted: a delivery that was coalesced into the run after that snapshot is still
// owed a re-read, and its successor is enqueued here. A run whose snapshot is unknown settles everything, since a
// successor could only fail the same way.
//
// A [keepsDirty] dead letter normally leaves the repair scan to retry, but a delivery that was coalesced into the
// failing run (its snapshot is below wanted) is owed a re-read just like a webhook that arrives after the dead
// letter, so its successor is allocated at once, in this transaction, with no cooldown. Otherwise a forbidden or
// not-found refusal starts a cooldown of [EventsConfig.RefusalRepairPasses] repair passes, so a refused subject is
// not re-read on every pass; a webhook still wakes it at once.
func (e *Events) deadReread(ctx context.Context, tx store.Txn, item store.WorkItem, reason string, cause error) error {
	p, ok := parseReread(item.Payload)
	if !ok {
		return nil // nothing was ever outstanding for a payload that names no subject
	}
	s, err := tx.GetSubject(ctx, p.Subject)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get subject: %w", err)
	}
	if s.Outstanding != item.Key {
		return nil
	}
	s.Outstanding = ""
	var w *store.WorkItem
	var rf *rereadError
	if reason != ReasonForgeForbidden && reason != ReasonForgeNotFound {
		e.clearCooling(p.Subject) // only a refusal starts or keeps a cooldown
	}
	switch {
	case keepsDirty(reason) && errors.As(cause, &rf) && rf.Snapshot < s.Wanted:
		it, nerr := next(&s)
		if nerr != nil {
			return nerr
		}
		w = &it
	case keepsDirty(reason):
		if reason == ReasonForgeForbidden || reason == ReasonForgeNotFound {
			// If this transaction rolls back, the dead letter is retried and the cooldown only delays repair a
			// little. The cooldown is in memory and best effort.
			e.mu.Lock()
			if _, has := e.cooling[p.Subject]; has || len(e.cooling) < maxCooling {
				e.cooling[p.Subject] = e.cfg.RefusalRepairPasses
			}
			e.mu.Unlock()
		}
	default:
		if errors.As(cause, &rf) {
			s.Done = max(s.Done, min(rf.Snapshot, s.Wanted))
		} else {
			s.Done = s.Wanted
		}
		if s.Dirty() {
			it, nerr := next(&s)
			if nerr != nil {
				return nerr
			}
			w = &it
		}
	}
	return commit(ctx, tx, s, w)
}

// clearCooling drops a subject's refusal cooldown. It is in memory and best effort, like the cooldown.
func (e *Events) clearCooling(key store.SubjectKey) {
	e.mu.Lock()
	delete(e.cooling, key)
	e.mu.Unlock()
}

// keepsDirty reports whether a dead letter for this reason leaves its subject dirty, for the repair scan to re-read.
func keepsDirty(reason string) bool {
	switch reason {
	case ReasonMaxAttempts, ReasonForgeForbidden, ReasonForgeNotFound:
		return true
	}
	return false
}

// Repair finds subjects that need a re-read but have none that can run (none outstanding, or the outstanding item
// is dead) and allocates a fresh one for each, without needing another webhook. It returns how many it scheduled.
// Each subject is repaired in its own transaction, and one subject's failure is logged and skipped: it never stops
// the pass.
//
// The scan pages through the subjects in key order with a cursor that persists between passes (when it reaches the
// end it starts over), so a subject behind a full batch of ones that keep failing is still reached in a bounded
// number of passes: the failing ones cannot hold the front of the line.
//
// A subject whose re-read was just refused (forbidden or not found) is skipped for [EventsConfig.RefusalRepairPasses]
// passes. Each pass counts the cooldowns down, including the pass that skips them.
func (e *Events) Repair(ctx context.Context) (int, error) {
	e.mu.Lock()
	after := e.cursor
	skip := make(map[store.SubjectKey]struct{}, len(e.cooling))
	for k, n := range e.cooling {
		if n > 0 {
			skip[k] = struct{}{}
		}
		if n <= 1 {
			delete(e.cooling, k)
		} else {
			e.cooling[k] = n - 1
		}
	}
	e.mu.Unlock()
	var dirty []store.Subject
	if err := e.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		var err error
		dirty, err = tx.DirtySubjects(ctx, after, e.cfg.RepairBatch)
		return err
	}); err != nil {
		return 0, fmt.Errorf("scan dirty subjects: %w", err)
	}
	e.mu.Lock()
	if len(dirty) < e.cfg.RepairBatch {
		e.cursor = store.SubjectKey{} // reached the end: the next pass starts over
	} else {
		e.cursor = dirty[len(dirty)-1].Key
	}
	e.mu.Unlock()
	n := 0
	for _, d := range dirty {
		if _, cooling := skip[d.Key]; cooling {
			continue
		}
		repaired := false
		err := e.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
			repaired = false
			s, err := tx.GetSubject(ctx, d.Key)
			if err != nil {
				return err
			}
			if s.Version != d.Version || !s.Dirty() {
				return nil // changed since the scan: someone else has it
			}
			it, nerr := next(&s)
			if nerr != nil {
				return nerr
			}
			repaired = true
			return commit(ctx, tx, s, &it)
		})
		switch {
		case err == nil && repaired:
			n++
		case err == nil, errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrRetry):
			// done, or lost a race: the next pass sees the new state
		default:
			e.d.Logger.WarnContext(ctx, "repair_subject_failed", "subject_type", d.Key.Type, "error_type", fmt.Sprintf("%T", err))
		}
	}
	return n, nil
}
