// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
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
}

type lastRun struct {
	Train    string    `json:"train"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
}

type lastAbort struct {
	Fingerprint string `json:"fingerprint"`
	Train       string `json:"train"`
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
}

// qualRow is the durable row of an exact manifest of a qualified train. It is written once, by the earliest train.
type qualRow struct {
	V        int    `json:"v"`
	Manifest string `json:"manifest"`
	Seq      int    `json:"seq"`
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
}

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

// decodeSchedule reads the schedule row, or returns a fresh one when there is none.
func (s *Service) decodeSchedule(h heldRow, repo forge.RepoID) (scheduleRow, error) {
	if !h.exists {
		fresh := scheduleRow{V: payloadVersion, Repo: string(repo)}
		fresh.normalize()
		return fresh, nil
	}
	var r scheduleRow
	if err := decodeStrict(h.row.Payload, &r); err != nil {
		return scheduleRow{}, fmt.Errorf("%w: row %s: %w", ErrCorrupt, h.row.ID, err)
	}
	switch {
	case r.V != payloadVersion || r.Repo != string(repo):
		return scheduleRow{}, fmt.Errorf("%w: row %s names another repository or version", ErrCorrupt, h.row.ID)
	case r.Seq < 0 || len(r.Pending) > DefaultMaxPending || len(r.Proposals) > DefaultMaxProposals ||
		r.unresolvedExpand() > DefaultMaxExpand || len(r.ExpandPending)-r.unresolvedExpand() > MaxResolvedExpand ||
		len(r.Finished) > MaxFinished || len(r.ContractAssignments) > MaxAssignments:
		return scheduleRow{}, fmt.Errorf("%w: row %s is over a limit", ErrCorrupt, h.row.ID)
	}
	seen := map[string]bool{}
	for _, e := range r.Pending {
		if seen[e.Node] {
			return scheduleRow{}, fmt.Errorf("%w: row %s lists a feature twice", ErrCorrupt, h.row.ID)
		}
		seen[e.Node] = true
	}
	r.normalize()
	return r, nil
}

func (r *scheduleRow) pendingIndex(node string) int {
	return slices.IndexFunc(r.Pending, func(e pendingEntry) bool { return e.Node == node })
}

func (r *scheduleRow) finishedIndex(id string) int {
	return slices.IndexFunc(r.Finished, func(e finishedEntry) bool { return e.ID == id })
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
