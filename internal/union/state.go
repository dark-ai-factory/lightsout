// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// payloadVersion is the version of every union row's payload.
const payloadVersion = 1

// ErrCorrupt means a stored row is damaged or inconsistent. The train is never judged on it.
var ErrCorrupt = errors.New("union: corrupt row")

// Train states.
const (
	stateRunning   = "running"
	stateQualified = "qualified"
	stateBlocked   = "blocked"
	stateAborted   = "aborted"
	stateSkipped   = "skipped"
)

// Reasons a train does not run or ends: fixed codes, never text from a repository.
const (
	reasonNothingNew      = "nothing-newly-accepted"
	reasonNotContaining   = "candidate-not-containing"
	reasonBothPhases      = "both-phases"
	reasonRejected        = "rejected"
	reasonUnverified      = "unverified-artifact"
	reasonManifestTooBig  = "manifest-too-large"
	reasonTooManyJobs     = "too-many-jobs"
	reasonPolicyChanged   = "policy-changed"
	reasonQualifyError    = "qualification-error"
	reasonLeftOutNoKey    = "no-switch-key"
	reasonLeftOutTrainMax = "train-full"
	// reasonLeftOutNotInTree and reasonLeftOutNotSwitchable leave a feature out of a train whose candidate has no
	// switch of its key, or one that is not a boolean on and off switch: the others still run.
	reasonLeftOutNotInTree     = "switch-not-in-candidate"
	reasonLeftOutNotSwitchable = "switch-not-switchable"
	// reasonLeftOutPlanMismatch leaves a feature out whose plan is not the plan of the issue it was accepted under.
	reasonLeftOutPlanMismatch = "plan-mismatch"
	// reasonLeftOutEjected leaves out a member whose latest Acceptance run is the one a recovery ejected for breaking a
	// train: it joins again only under a new run (REC-1).
	reasonLeftOutEjected = "ejected-by-recovery"
	// reasonProposalRejected is recorded on a train whose candidate rejected the proposal it was asked to carry:
	// the train ran without it, and the proposal is consumed.
	reasonProposalRejected = "proposal-rejected"
)

// scheduleRow is the payload of "sched:<repohex>": a repository's Union schedule. Its size is bounded by the limits
// in config.go, and a test fills every list to its limit and checks it fits a row.
type scheduleRow struct {
	V    int    `json:"v"`
	Repo string `json:"repo"`
	// Seq is the sequence number of the last train row written (skipped and aborted ones count).
	Seq int `json:"seq"`
	// Current is the ID of the running train, or "".
	Current string `json:"current"`
	// LastSlot is when the last train started, or was skipped. A zero time means never.
	LastSlot time.Time `json:"last_slot"`
	// LastRun is the last train that finished qualified or blocked. Aborted and skipped trains never set it.
	LastRun *lastRun `json:"last_run"`
	// LastAbort is the inputs of the last abort, so the same inputs are not tried again.
	LastAbort *lastAbort `json:"last_abort"`
	// After is when the repository needs another look. The poll wakes it then.
	After time.Time `json:"after"`
	// PendingFull is whether the pending queue was at its limit when last looked at, and FullEpoch counts how often
	// it filled: the page for a full queue is once per epoch, not once ever.
	PendingFull         bool            `json:"pending_full"`
	FullEpoch           int             `json:"full_epoch"`
	Pending             []pendingEntry  `json:"pending"`
	Proposals           []proposalEntry `json:"proposals"`
	ExpandPending       []expandEntry   `json:"expand_pending"`
	Finished            []finishedEntry `json:"finished"`
	ContractAssignments []assignment    `json:"contract_assignments"`
	// Recovery is the ID of the recovery in progress, or "" (REC-1, REC-2). While it is set no new train is started.
	Recovery string `json:"recovery,omitempty"`
	// Stop is why the line is stopped, or nil (REC-4). It stays until a train qualifies.
	Stop *lineStop `json:"stop,omitempty"`
	// LastEligible is the newest train that qualified (never a probe): the base of an unflagged recovery.
	LastEligible *eligible `json:"last_eligible,omitempty"`
	// Epoch is 32 lowercase hex digits drawn when the schedule was created: it is part of every external key of a train
	// started under it, so a schedule rebuilt after a lost store never repeats a key (REC-4).
	Epoch string `json:"epoch,omitempty"`
	// Owed are the recoveries whose ejections were decided but whose receipts and labels are not posted yet (REC-1,
	// REC-2): a later re-read posts them, after the decision is committed, and then clears the entry.
	Owed []string `json:"owed,omitempty"`
}

// lineStop is a stopped line: the failed train, the recovery that gave up, the fixed reason code and the inputs the
// stop was made on, so that a changed candidate or policy starts a new train (REC-4).
type lineStop struct {
	Train        string       `json:"train,omitempty"`
	Recovery     string       `json:"recovery,omitempty"`
	Reason       string       `json:"reason,omitempty"`
	Since        time.Time    `json:"since,omitempty"`
	Candidate    candidateRow `json:"candidate,omitempty"`
	Policy       policyRow    `json:"policy,omitempty"`
	LastEligible string       `json:"last_eligible,omitempty"`
	Paged        bool         `json:"paged,omitempty"`
	// FailingChecks are the check IDs of the train that caused the stop, fixed when it was made: the page names them
	// whatever later happens to the recovery row (REC-4).
	FailingChecks []string `json:"failing_checks,omitempty"`
	// Resumed are the inputs of the last train started while stopped that ended blocked: the same inputs are not tried
	// again (REC-4).
	Resumed *resumeInputs `json:"resumed,omitempty"`
}

// resumeInputs are the candidate and policy a train ran on.
type resumeInputs struct {
	Candidate candidateRow `json:"candidate"`
	Policy    policyRow    `json:"policy"`
}

// sameInputs reports whether the candidate and policy are the ones the stop was made on, or the last a resume tried.
func (st *lineStop) sameInputs(c candidateRow, p policyRow) bool {
	if c == st.Candidate && p == st.Policy {
		return true
	}
	return st.Resumed != nil && c == st.Resumed.Candidate && p == st.Resumed.Policy
}

// eligible is a train that qualified: what a later recovery takes as its known good base.
type eligible struct {
	Train     string       `json:"train,omitempty"`
	Seq       int          `json:"seq,omitempty"`
	Candidate candidateRow `json:"candidate,omitempty"`
	Policy    policyRow    `json:"policy,omitempty"`
	Exact     string       `json:"exact,omitempty"`
}

type lastRun struct {
	Train    string    `json:"train"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
}

// lastAbort is the train that could not start and the inputs it had. At is when a new train was aborted: the next
// is not tried sooner than min(interval, [Config.AbortBackoff]) after it. A row from before it was recorded, and one
// of an aborted running train, has none and no backoff applies.
type lastAbort struct {
	Fingerprint string    `json:"fingerprint"`
	Train       string    `json:"train"`
	At          time.Time `json:"at,omitzero"`
}

// pendingEntry is an accepted feature that has not qualified in a train. Train is "" while the feature is newly
// accepted, and the ID of the blocked train that carried it afterwards. Finished counts the finished trains, qualified
// or blocked, that carried it under its current run without qualifying it: at [maxCarried] it is parked (P6).
type pendingEntry struct {
	Node       string    `json:"node"`
	Number     int       `json:"number"`
	RunID      string    `json:"run_id"`
	Train      string    `json:"train"`
	AcceptedAt time.Time `json:"accepted_at"`
	Finished   int       `json:"finished,omitempty"`
}

type memberRef struct {
	Node   string `json:"node"`
	Number int    `json:"number"`
}

type depRow struct {
	Switch   string `json:"switch"`
	When     string `json:"when"`
	Requires string `json:"requires"`
	Is       string `json:"is"`
}

type proposalEntry struct {
	Ref          string            `json:"ref"`
	Members      []memberRef       `json:"members"`
	Values       map[string]string `json:"values"`
	Dependencies []depRow          `json:"dependencies"`
	QueuedAt     time.Time         `json:"queued_at"`
}

// expandEntry is an expand merge waiting for a qualified train. Train is "" until one qualified that contains it.
type expandEntry struct {
	Change      string `json:"change"`
	ExpandMerge string `json:"expand_merge"`
	Train       string `json:"train"`
	Manifest    string `json:"manifest"`
}

// finishedEntry is a finished train in the index, which is only a cache of the train rows: lookups that miss it read
// the durable rows ([qualRow], [featureRow]) and the train row by sequence number.
type finishedEntry struct {
	ID        string   `json:"id"`
	Seq       int      `json:"seq"`
	Candidate string   `json:"candidate"`
	Verdict   string   `json:"verdict"`
	Exact     string   `json:"exact"`
	Features  []string `json:"features"`
	// Qualified are the positions in Features of the features the train qualified.
	Qualified []int `json:"qualified"`
	// Kind is "" for a normal train and kindReplacement for a replacement: a replacement is no evidence of an expand.
	Kind string `json:"kind,omitempty"`
}

// qualRow is the durable row of an exact manifest of a qualified train. It is written once, by the earliest train.
type qualRow struct {
	V        int    `json:"v"`
	Manifest string `json:"manifest"`
	Seq      int    `json:"seq"`
}

// expandRow is the durable row of an expand merge: the first qualified train bound to it, written once and never
// moved (PIP-9). The train and manifest are read again, and the ancestry proven again, on every use.
type expandRow struct {
	V        int    `json:"v"`
	Merge    string `json:"merge"`
	Seq      int    `json:"seq"`
	Train    string `json:"train"`
	Manifest string `json:"manifest"`
}

// assignRow is the durable row of a change's contract train (PIP-9). The schedule's list of assignments is a cache.
type assignRow struct {
	V           int    `json:"v"`
	Change      string `json:"change"`
	ExpandMerge string `json:"expand_merge"`
	ExpandTrain string `json:"expand_train"`
	Train       string `json:"train"`
}

// trainAssignRow is the durable index of the contract-phase changes assigned to one train, sorted. It is written in
// the transaction of each assign row, and phasesHold reads it instead of the capped schedule cache (PIP-9).
type trainAssignRow struct {
	V       int      `json:"v"`
	Train   string   `json:"train"`
	Changes []string `json:"changes"`
}

// readTrainAssignRow reads and validates the assignment index of the train with the sequence number. A row that does
// not decode strictly, or is not a sorted, duplicate-free list of 1 to [MaxTrainAssignments] valid changes of that
// train, is [ErrCorrupt]. The message never carries the payload.
func (s *Service) readTrainAssignRow(ctx context.Context, tx store.Txn, repo forge.RepoID, seq int) (trainAssignRow, heldRow, bool, error) {
	id := trainAssignRowID(repo, seq)
	h, err := getRow(ctx, tx, id)
	if err != nil || !h.exists {
		return trainAssignRow{}, h, false, err
	}
	var row trainAssignRow
	derr := decodeStrict(h.row.Payload, &row)
	if derr != nil || row.V != payloadVersion || row.Train != trainName(repo, seq) ||
		len(row.Changes) < 1 || len(row.Changes) > MaxTrainAssignments ||
		!slices.IsSortedFunc(row.Changes, strings.Compare) || slices.ContainsFunc(row.Changes, func(c string) bool { return !validID(c) }) ||
		len(slices.Compact(slices.Clone(row.Changes))) != len(row.Changes) {
		return trainAssignRow{}, h, false, fmt.Errorf("%w: row %s is damaged", ErrCorrupt, id)
	}
	return row, h, true, nil
}

// featureRow is the durable row of a feature node: the latest finished train that carried it, its verdict, and
// whether the feature itself was qualified by it.
type featureRow struct {
	V         int    `json:"v"`
	Node      string `json:"node"`
	Seq       int    `json:"seq"`
	Verdict   string `json:"verdict"`
	RunID     string `json:"run_id"`
	Qualified bool   `json:"qualified"`
	// Ejected says a recovery left the feature out of the train that qualified, because it broke the failed one.
	Ejected bool `json:"ejected,omitempty"`
}

type assignment struct {
	Change      string `json:"change"`
	ExpandMerge string `json:"expand_merge"`
	ExpandTrain string `json:"expand_train"`
	Train       string `json:"train"`
}

// trainRow is the payload of "train:<repohex>:<seq>".
type trainRow struct {
	V           int       `json:"v"`
	ID          string    `json:"id"`
	Seq         int       `json:"seq"`
	State       string    `json:"state"`
	Reason      string    `json:"reason"`
	Fingerprint string    `json:"fingerprint"`
	Created     time.Time `json:"created"`
	Started     time.Time `json:"started"`
	Finished    time.Time `json:"finished"`
	// PrevSlot is the schedule's last slot before this train took it: an abort gives it back.
	PrevSlot time.Time      `json:"prev_slot"`
	Features []trainFeature `json:"features"`
	LeftOut  []leftOut      `json:"left_out"`
	// Candidate and Policy are what the train pinned.
	Candidate     candidateRow        `json:"candidate"`
	Policy        policyRow           `json:"policy"`
	Legs          map[string]string   `json:"legs"`
	Unsatisfiable map[string][]string `json:"unsatisfiable"`
	Manifests     []trainManifest     `json:"manifests"`
	Rejections    []rejection         `json:"rejections"`
	ProposalRef   string              `json:"proposal_ref"`
	ExpandMerges  []string            `json:"expand_merges"`
	Jobs          []trainJob          `json:"jobs"`
	Failing       []failingRow        `json:"failing"`
	Reasons       []string            `json:"reasons"`
	// QualifiedFeatures are the nodes of the features a qualified train qualified: those whose switch some qualified
	// leg set on and whose Acceptance still passed, under the same run, when the train finished (PIP-5, PIP-14).
	QualifiedFeatures []string `json:"qualified_features"`
	CostRecorded      bool     `json:"cost_recorded"`
	// Kind is "" for a normal train, kindProbe or kindReplacement for a train of a recovery (REC-1, REC-2).
	Kind string `json:"kind,omitempty"`
	// Recovery is the ID of the recovery a probe or replacement belongs to, and the failed train's own once it began one.
	Recovery string `json:"recovery,omitempty"`
	// Ejects are the nodes of the features a replacement leaves out because they broke the failed train.
	Ejects []string `json:"ejects,omitempty"`
	// RecoveryStarted says this train blocked and began a recovery.
	RecoveryStarted bool `json:"recovery_started,omitempty"`
	// Epoch is the schedule's epoch when the train was drafted: it is in the train's job keys and receipt markers.
	Epoch string `json:"epoch,omitempty"`
}

// Kinds of train.
const (
	kindProbe       = "probe"
	kindReplacement = "replacement"
)

type trainFeature struct {
	Node                string `json:"node"`
	Number              int    `json:"number"`
	RunID               string `json:"run_id"`
	SwitchKey           string `json:"switch_key"`
	AcceptanceCandidate string `json:"acceptance_candidate"`
	// OnVariant and OffVariant are the variants that switch the key on and off, as the matrix of the train resolved
	// them. A matrix read back from storage does not have them, so they are kept here.
	OnVariant  string `json:"on_variant,omitempty"`
	OffVariant string `json:"off_variant,omitempty"`
}

type leftOut struct {
	Node   string `json:"node"`
	Number int    `json:"number"`
	Reason string `json:"reason"`
}

type candidateRow struct {
	SHA      string `json:"sha"`
	Artifact string `json:"artifact"`
}

type policyRow struct {
	Revision        string `json:"revision"`
	InstallRevision string `json:"install_revision"`
}

type trainManifest struct {
	ID             string `json:"id"`
	EnvelopeDigest string `json:"envelope_digest"`
}

type rejection struct {
	Leg  string `json:"leg"`
	Code string `json:"code"`
	Key  string `json:"key"`
	// Detail is set only for an unsatisfiable extreme: the static closure codes, never repository text.
	Detail string `json:"detail,omitempty"`
}

// trainJob is one attempt of one gate for one manifest. Recorded is nil until a result is.
type trainJob struct {
	Manifest     string           `json:"manifest"`
	Gate         contract.GateRef `json:"gate"`
	Attempt      int              `json:"attempt"`
	DispatchedAt time.Time        `json:"dispatched_at"`
	Recorded     *recordedResult  `json:"recorded"`
	Note         string           `json:"note"`
}

type recordedResult struct {
	Conclusion candidate.Conclusion `json:"conclusion"`
	Evidence   string               `json:"evidence"`
}

type failingRow struct {
	Legs     []string           `json:"legs"`
	Manifest string             `json:"manifest"`
	Gates    []contract.GateRef `json:"gates"`
}

func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

// heldRow is a stored row, or the absence of one.
type heldRow struct {
	row    store.Row
	exists bool
}

func (h heldRow) version() store.Version {
	if !h.exists {
		return 0
	}
	return h.row.Version
}

func getRow(ctx context.Context, tx store.Txn, id string) (heldRow, error) {
	row, err := tx.Get(ctx, store.KindTrain, id)
	if errors.Is(err, store.ErrNotFound) {
		return heldRow{}, nil
	}
	if err != nil {
		return heldRow{}, fmt.Errorf("get union row: %w", err)
	}
	if row.SchemaVersion != payloadVersion {
		return heldRow{}, fmt.Errorf("%w: row %s has schema version %d", ErrCorrupt, id, row.SchemaVersion)
	}
	return heldRow{row: row, exists: true}, nil
}

func putRaw(ctx context.Context, tx store.Txn, id string, repo forge.RepoID, raw []byte, held heldRow) error {
	row := store.Row{Kind: store.KindTrain, ID: id, Repo: string(repo), SchemaVersion: payloadVersion, Payload: raw}
	if _, err := tx.Put(ctx, row, held.version(), ""); err != nil {
		return fmt.Errorf("put union row: %w", err)
	}
	return nil
}

func putRow(ctx context.Context, tx store.Txn, id string, repo forge.RepoID, payload any, held heldRow) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode union row: %w", err)
	}
	return putRaw(ctx, tx, id, repo, raw, held)
}

// normalize makes every list non-nil, so a row never holds a JSON null.
func (r *scheduleRow) normalize() {
	r.Pending = nonNilOf(r.Pending)
	r.Proposals = nonNilOf(r.Proposals)
	r.ExpandPending = nonNilOf(r.ExpandPending)
	r.Finished = nonNilOf(r.Finished)
	r.ContractAssignments = nonNilOf(r.ContractAssignments)
}

func nonNilOf[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// errRebuild marks an [ErrCorrupt] schedule row that is genuinely damaged (it is not JSON, has a field of the wrong
// type, or breaks a shape or limit of the version it claims): the re-read rebuilds it and stops the line (REC-4). A row
// that is well formed but unknown to this version fails closed instead, and is never rebuilt.
var errRebuild = errors.New("union: damaged schedule row")

// decodeSchedule reads the schedule row, or returns a fresh one when there is none. It draws no randomness for a row
// that exists: a schedule written before epochs keeps its old key formats until a re-read that writes gives it one
// (see [reread.ensureEpoch]).
func (s *Service) decodeSchedule(h heldRow, repo forge.RepoID) (scheduleRow, error) {
	if !h.exists {
		return s.freshSchedule(repo)
	}
	broken := func(format string, args ...any) (scheduleRow, error) {
		return scheduleRow{}, fmt.Errorf("%w: %w: row %s: %s", ErrCorrupt, errRebuild, h.row.ID, fmt.Sprintf(format, args...))
	}
	// A lax decode first tells a row that is well formed but not this version's (a field or a version this code does
	// not know) from one that is broken. Only the second is rebuilt.
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(h.row.Payload, &probe); err != nil {
		return broken("%v", err)
	}
	// A row with no version, a null one or one that is not an integer is broken, and is rebuilt. An explicit integer that
	// is not this version's is a row of another version, which fails closed and is never overwritten.
	var version int
	raw, ok := probe["v"]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return broken("no version")
	}
	if err := json.Unmarshal(raw, &version); err != nil {
		return broken("%v", err)
	}
	if version != payloadVersion {
		return scheduleRow{}, fmt.Errorf("%w: row %s has schema version %d, not %d", ErrCorrupt, h.row.ID, version, payloadVersion)
	}
	var r scheduleRow
	if err := json.Unmarshal(h.row.Payload, &r); err != nil {
		return broken("%v", err)
	}
	var known scheduleRow
	if err := decodeStrict(h.row.Payload, &known); err != nil {
		return scheduleRow{}, fmt.Errorf("%w: row %s has a field this version does not know: %w", ErrCorrupt, h.row.ID, err)
	}
	switch {
	case r.Repo != string(repo):
		return broken("names another repository")
	case r.Seq < 0 || len(r.Pending) > DefaultMaxPending || len(r.Proposals) > DefaultMaxProposals ||
		r.unresolvedExpand() > DefaultMaxExpand || len(r.ExpandPending)-r.unresolvedExpand() > MaxResolvedExpand ||
		len(r.Finished) > MaxFinished || len(r.ContractAssignments) > MaxAssignments:
		return broken("over a limit")
	}
	seen := map[string]bool{}
	for _, e := range r.Pending {
		if seen[e.Node] {
			return broken("lists a feature twice")
		}
		seen[e.Node] = true
	}
	if err := r.checkRecoveryFields(h.row.ID); err != nil {
		if errors.Is(err, errFutureStop) {
			// As with an unknown field or version, the row is never overwritten (REC-4): no rebuild.
			return scheduleRow{}, err
		}
		return scheduleRow{}, fmt.Errorf("%w: %w", errRebuild, err)
	}
	r.normalize()
	return r, nil
}

// freshSchedule is a schedule with nothing in it and a new epoch.
func (s *Service) freshSchedule(repo forge.RepoID) (scheduleRow, error) {
	fresh := scheduleRow{V: payloadVersion, Repo: string(repo)}
	var err error
	if fresh.Epoch, err = s.newEpoch(); err != nil {
		return scheduleRow{}, err
	}
	fresh.normalize()
	return fresh, nil
}

// newEpoch draws 16 bytes from the injected source: 32 lowercase hex digits.
func (s *Service) newEpoch() (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(s.d.Rand, b[:]); err != nil {
		return "", fmt.Errorf("draw an epoch: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

var epochPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// errFutureStop marks a stop with a well-formed reason this version does not know. It is returned wrapping [ErrCorrupt]
// and never [errRebuild].
var errFutureStop = errors.New("stop reason unknown to this version")

// checkRecoveryFields validates the fields recovery added to the schedule row.
func (r *scheduleRow) checkRecoveryFields(id string) error {
	bad := func(what string) error { return fmt.Errorf("%w: row %s has a bad %s", ErrCorrupt, id, what) }
	switch {
	case r.Epoch != "" && !epochPattern.MatchString(r.Epoch):
		return bad("epoch")
	case r.Stop != nil && r.Stop.Reason != "" && !stopReasonOK(r.Stop.Reason) && outcomeText.MatchString(r.Stop.Reason):
		// A stop from a newer version fails closed: this version cannot tell what it means, so it never rebuilds the row.
		return fmt.Errorf("%w: row %s has a stop from a newer version (%w)", ErrCorrupt, id, errFutureStop)
	case r.Stop != nil && (!stopReasonOK(r.Stop.Reason) || len(r.Stop.Train) > store.MaxKeyBytes || len(r.Stop.Recovery) > store.MaxKeyBytes ||
		len(r.Stop.LastEligible) > store.MaxKeyBytes):
		return bad("stop")
	case r.Stop != nil && (len(r.Stop.FailingChecks) > maxFailingChecks || slices.ContainsFunc(r.Stop.FailingChecks, func(c string) bool { return len(c) > maxCheckText })):
		return bad("stop")
	case len(r.Owed) > MaxOwed || slices.ContainsFunc(r.Owed, func(id string) bool { return len(id) > store.MaxKeyBytes }):
		return bad("owed list")
	case r.LastEligible != nil && (r.LastEligible.Seq < 1 || len(r.LastEligible.Train) > store.MaxKeyBytes || len(r.LastEligible.Exact) > store.MaxKeyBytes):
		return bad("last eligible train")
	case len(r.Recovery) > store.MaxKeyBytes:
		return bad("recovery")
	}
	return nil
}

func (r *scheduleRow) pendingIndex(node string) int {
	return slices.IndexFunc(r.Pending, func(e pendingEntry) bool { return e.Node == node })
}

// unresolvedExpand counts the expand merges still waiting for a qualified train.
func (r *scheduleRow) unresolvedExpand() int {
	n := 0
	for i := range r.ExpandPending {
		if r.ExpandPending[i].Train == "" {
			n++
		}
	}
	return n
}

// capResolved drops the oldest resolved expand entries beyond [MaxResolvedExpand].
func (r *scheduleRow) capResolved() {
	over := len(r.ExpandPending) - r.unresolvedExpand() - MaxResolvedExpand
	if over <= 0 {
		return
	}
	r.ExpandPending = slices.DeleteFunc(r.ExpandPending, func(e expandEntry) bool {
		if e.Train == "" || over == 0 {
			return false
		}
		over--
		return true
	})
}

func (r *scheduleRow) lastRunDuration() time.Duration {
	if r.LastRun == nil {
		return 0
	}
	return r.LastRun.Finished.Sub(r.LastRun.Started)
}

// loadedTrain is a train row with its manifests decoded and its matrix rebuilt.
type loadedTrain struct {
	row       trainRow
	held      heldRow
	manifests map[string]candidate.Manifest
	matrix    candidate.Matrix
	// hasMatrix is false for a train that never built one (skipped, or aborted before it).
	hasMatrix bool
}

func (s *Service) decodeTrain(h heldRow, repo forge.RepoID, seq int) (trainRow, error) {
	var r trainRow
	if err := decodeStrict(h.row.Payload, &r); err != nil {
		return trainRow{}, fmt.Errorf("%w: row %s: %w", ErrCorrupt, h.row.ID, err)
	}
	if r.V != payloadVersion || r.Seq != seq || r.ID != trainName(repo, seq) {
		return trainRow{}, fmt.Errorf("%w: row %s names another train", ErrCorrupt, h.row.ID)
	}
	switch r.State {
	case stateRunning, stateQualified, stateBlocked, stateAborted, stateSkipped:
	default:
		return trainRow{}, fmt.Errorf("%w: row %s has an unknown state", ErrCorrupt, h.row.ID)
	}
	switch r.Kind {
	case "", kindProbe, kindReplacement:
	default:
		return trainRow{}, fmt.Errorf("%w: row %s has an unknown kind", ErrCorrupt, h.row.ID)
	}
	if (r.Epoch != "" && !epochPattern.MatchString(r.Epoch)) || len(r.Ejects) > MaxTrainFeatures || len(r.Recovery) > store.MaxKeyBytes ||
		(r.Kind == "" && len(r.Ejects) > 0) || (r.Kind != "" && r.Recovery == "") {
		return trainRow{}, fmt.Errorf("%w: row %s has bad recovery fields", ErrCorrupt, h.row.ID)
	}
	// A train that ran, or finished judged, always has a matrix with its release-defaults and exact manifests: a row
	// without them must never read as qualified (PIP-5).
	switch r.State {
	case stateRunning, stateQualified, stateBlocked:
		if len(r.Manifests) == 0 || r.Legs[string(candidate.LegReleaseDefaults)] == "" || r.Legs[string(candidate.LegExact)] == "" {
			return trainRow{}, fmt.Errorf("%w: row %s has no matrix", ErrCorrupt, h.row.ID)
		}
	}
	return r, nil
}

// loadTrain reads the train of the sequence number. Every load reads the manifest rows, decodes them, checks each
// envelope digest against the train's and rebuilds the matrix, so a damaged row is an error and a train is never
// judged on one.
func (s *Service) loadTrain(ctx context.Context, tx store.Txn, repo forge.RepoID, seq int) (loadedTrain, error) {
	h, err := getRow(ctx, tx, trainRowID(repo, seq))
	if err != nil {
		return loadedTrain{}, err
	}
	if !h.exists {
		return loadedTrain{}, fmt.Errorf("%w: train %d has no row", ErrCorrupt, seq)
	}
	row, err := s.decodeTrain(h, repo, seq)
	if err != nil {
		return loadedTrain{}, err
	}
	lt := loadedTrain{row: row, held: h, manifests: map[string]candidate.Manifest{}}
	if len(row.Manifests) == 0 {
		return lt, nil
	}
	for _, tm := range row.Manifests {
		m, merr := readManifest(ctx, tx, repo, tm.ID)
		if merr != nil {
			return loadedTrain{}, merr
		}
		env, eerr := m.Envelope()
		if eerr != nil || env.Digest != tm.EnvelopeDigest {
			return loadedTrain{}, fmt.Errorf("%w: manifest %s does not match the train's envelope digest", ErrCorrupt, tm.ID)
		}
		lt.manifests[tm.ID] = m
	}
	legs := map[candidate.Leg]candidate.Manifest{}
	for name, id := range row.Legs {
		m, ok := lt.manifests[id]
		if !ok {
			return loadedTrain{}, fmt.Errorf("%w: a leg names a manifest the train does not list", ErrCorrupt)
		}
		legs[candidate.Leg(name)] = m
	}
	unsat := map[candidate.Leg][]string{}
	for name, codes := range row.Unsatisfiable {
		unsat[candidate.Leg(name)] = codes
	}
	if lt.matrix, err = candidate.MatrixOf(legs, unsat); err != nil {
		return loadedTrain{}, fmt.Errorf("%w: the matrix does not rebuild: %w", ErrCorrupt, err)
	}
	// Every manifest must pin what the train row pinned, so a row's candidate and policy are the ones that were run.
	for _, tm := range row.Manifests {
		m := lt.manifests[tm.ID]
		if m.Forge() != s.cfg.Forge || m.Repo() != repo || m.Source() != row.Candidate.SHA || m.ArtifactDigest() != row.Candidate.Artifact ||
			m.Policy().Revision != row.Policy.Revision || m.Policy().InstallRevision != row.Policy.InstallRevision {
			return loadedTrain{}, fmt.Errorf("%w: train %d does not pin the candidate and policy of its manifests", ErrCorrupt, seq)
		}
	}
	lt.hasMatrix = true
	return lt, nil
}

// readManifest reads, decodes and checks a manifest row.
func readManifest(ctx context.Context, tx store.Txn, repo forge.RepoID, id string) (candidate.Manifest, error) {
	h, err := getRow(ctx, tx, manifestRowID(repo, id))
	if err != nil {
		return candidate.Manifest{}, err
	}
	if !h.exists {
		return candidate.Manifest{}, fmt.Errorf("%w: manifest %s has no row", ErrCorrupt, id)
	}
	return decodeManifestRow(h, id)
}

func decodeManifestRow(h heldRow, id string) (candidate.Manifest, error) {
	var env candidate.Envelope
	if err := decodeStrict(h.row.Payload, &env); err != nil {
		return candidate.Manifest{}, fmt.Errorf("%w: manifest row %s: %w", ErrCorrupt, h.row.ID, err)
	}
	m, err := candidate.Decode(env)
	if err != nil || m.ID() != id {
		return candidate.Manifest{}, fmt.Errorf("%w: manifest row %s does not decode to %s", ErrCorrupt, h.row.ID, id)
	}
	return m, nil
}
