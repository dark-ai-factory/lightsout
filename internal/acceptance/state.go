// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/holdout"
	"github.com/elliott-davis/lightsout/internal/store"
)

// payloadVersion is the version of every acceptance row's payload and schema.
const payloadVersion = 1

// Bounds of the rows.
const (
	maxHistory = 8
	maxLedger  = 64
	maxOpen    = 256
	maxPaged   = 32
	maxRefunds = 32
)

// Feature states.
const (
	stateWaiting   = "waiting"
	stateRunning   = "running"
	stateRetrying  = "retrying"
	statePassed    = "passed"
	stateRepairing = "repairing"
	stateBlocked   = "blocked"
)

// Run bases.
const (
	basisInitial         = "initial"
	basisRepair          = "repair"
	basisSuiteCorrection = "suite-correction"
	basisPlanChange      = "plan-change"
	basisIntentChanged   = "intent-changed"
	basisFeatureMerge    = "feature-merge"
	basisSuperseded      = "suite-superseded"
)

// Run verdicts.
const (
	verdictRunning = "running"
	verdictPassed  = "passed"
	verdictFailed  = "failed"
	// verdictAbandoned is a run whose suite revision was superseded while its attempts died: it never finishes.
	verdictAbandoned = "abandoned"
)

// Wait reasons: fixed codes, never text from a run.
const (
	waitNotReady       = "plan-not-ready"
	waitSuiteNotElig   = "suite-not-eligible"
	waitCandidate      = "candidate-unavailable"
	waitNotAttested    = "not-attested"
	waitIntent         = "intent-not-approved"
	waitClosed         = "issue-closed"
	waitMergedNoPass   = "merged-without-pass"
	waitLedgerFull     = "merge-ledger-full"
	waitRepairCap      = "repair-cap"
	waitRunnerGone     = "runner-unavailable"
	waitAwaitingRepair = "awaiting-repair"
	waitAwaitingRunner = "awaiting-runner"
)

// featureRow is the payload of "f:<issue node ID>": a feature's acceptance state.
type featureRow struct {
	V                  int              `json:"v"`
	Node               string           `json:"node"`
	Repo               string           `json:"repo"`
	Issue              int              `json:"issue"`
	SwitchKey          string           `json:"switch_key"`
	State              string           `json:"state"`
	WaitReason         string           `json:"wait_reason"`
	Seq                int              `json:"seq"`
	Repairs            int              `json:"repairs"`
	Refunded           []string         `json:"refunded"`
	Pinned             holdout.Revision `json:"pinned"`
	IntentRevision     string           `json:"intent_revision"`
	PassedPlanRevision string           `json:"passed_plan_revision"`
	// Paged are the keys of the pages already sent for a merge without a pass, so a re-read does not send them again.
	Paged []string `json:"paged"`
	// Offenders are the pull requests whose merge without a Verify pass blocked the feature. The block is terminal in v1:
	// a new plan revision does not excuse them.
	Offenders []int    `json:"offenders"`
	Current   *runRow  `json:"current"`
	History   []runRow `json:"history"`
}

// runRow is one run of Acceptance.
type runRow struct {
	RunID        string           `json:"run_id"`
	Basis        string           `json:"basis"`
	Record       recordRow        `json:"record"`
	PlanRevision string           `json:"plan_revision"`
	Contains     []string         `json:"contains"`
	Attempt      int              `json:"attempt"`
	Assignment   string           `json:"assignment"`
	ExpiresAt    string           `json:"expires_at"`
	Dispatched   bool             `json:"dispatched"`
	Results      []ScenarioResult `json:"results"`
	Verdict      string           `json:"verdict"`
	Charged      bool             `json:"charged"`
}

// recordRow is the public pins of a run, as the holdout store holds them.
type recordRow struct {
	SuiteRevision      holdout.Revision `json:"suite_revision"`
	IntentRevision     string           `json:"intent_revision"`
	CandidateSHA       string           `json:"candidate_sha"`
	ArtifactDigest     string           `json:"artifact_digest"`
	SwitchConfigDigest string           `json:"switch_config_digest"`
}

func recordRowOf(rr holdout.RunRecord) recordRow {
	return recordRow{
		SuiteRevision: rr.SuiteRevision, IntentRevision: rr.IntentRevision, CandidateSHA: rr.CandidateSHA,
		ArtifactDigest: rr.ArtifactDigest, SwitchConfigDigest: rr.SwitchConfigDigest,
	}
}

// archive moves the current run to the history, keeping the last [maxHistory].
func (f *featureRow) archive() {
	if f.Current == nil {
		return
	}
	f.History = append(f.History, *f.Current)
	if n := len(f.History) - maxHistory; n > 0 {
		f.History = slices.Clone(f.History[n:])
	}
	f.Current = nil
}

// ledgerRow is the payload of "m:<issue node ID>": the merges attributed to the feature.
type ledgerRow struct {
	V int `json:"v"`
	// Overflow says a merge did not fit: the ledger is no longer complete, so the feature blocks (fail closed).
	Overflow bool          `json:"overflow"`
	Entries  []ledgerEntry `json:"entries"`
}

type ledgerEntry struct {
	PR      int    `json:"pr"`
	Commit  string `json:"commit"`
	At      string `json:"at"`
	HadPass bool   `json:"had_pass"`
	PlanPR  string `json:"plan_pr"`
}

// openRow is the payload of "open:<repo>": the features whose acceptance needs another look.
type openRow struct {
	V       int         `json:"v"`
	Entries []openEntry `json:"entries"`
}

type openEntry struct {
	Number int    `json:"number"`
	After  string `json:"after"`
}

func (o *openRow) find(number int) int {
	return slices.IndexFunc(o.Entries, func(e openEntry) bool { return e.Number == number })
}

// set puts the entry in order. It reports false when the set is full and the number is new.
func (o *openRow) set(number int, after time.Time) bool {
	e := openEntry{Number: number, After: after.UTC().Format(time.RFC3339Nano)}
	if i := o.find(number); i >= 0 {
		o.Entries[i] = e
		return true
	}
	if len(o.Entries) >= maxOpen {
		return false
	}
	o.Entries = append(o.Entries, e)
	slices.SortFunc(o.Entries, func(a, b openEntry) int { return a.Number - b.Number })
	return true
}

func (o *openRow) remove(number int) {
	if i := o.find(number); i >= 0 {
		o.Entries = slices.Delete(o.Entries, i, i+1)
	}
}

// validate checks the set's invariants: sorted, distinct, bounded, with parseable times.
func (o *openRow) validate() error {
	if len(o.Entries) > maxOpen {
		return errors.New("acceptance: open set too large")
	}
	for i, e := range o.Entries {
		if e.Number < 1 || i > 0 && e.Number <= o.Entries[i-1].Number {
			return errors.New("acceptance: open set is not sorted and distinct")
		}
		if _, err := time.Parse(time.RFC3339Nano, e.After); err != nil {
			return errors.New("acceptance: open set has a malformed time")
		}
	}
	return nil
}

// Row IDs.
func featureRowID(node string) string    { return "f:" + node }
func ledgerRowID(node string) string     { return "m:" + node }
func openRowID(repo forge.RepoID) string { return "open:" + string(repo) }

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

// rowOf is a stored row with its decoded payload's version, or the zero row when there is none.
type heldRow struct {
	row    store.Row
	exists bool
}

func getRow(ctx context.Context, tx store.Txn, id string) (heldRow, error) {
	row, err := tx.Get(ctx, store.KindAcceptance, id)
	if errors.Is(err, store.ErrNotFound) {
		return heldRow{}, nil
	}
	if err != nil {
		return heldRow{}, fmt.Errorf("get acceptance row: %w", err)
	}
	if row.SchemaVersion != payloadVersion {
		return heldRow{}, fmt.Errorf("acceptance row %s: unsupported schema version %d", id, row.SchemaVersion)
	}
	return heldRow{row: row, exists: true}, nil
}

func (h heldRow) version() store.Version {
	if !h.exists {
		return 0
	}
	return h.row.Version
}

func putRow(ctx context.Context, tx store.Txn, id string, repo forge.RepoID, payload any, held heldRow) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode acceptance row: %w", err)
	}
	row := store.Row{Kind: store.KindAcceptance, ID: id, Repo: string(repo), SchemaVersion: payloadVersion, Payload: raw}
	if _, err = tx.Put(ctx, row, held.version(), ""); err != nil {
		return fmt.Errorf("put acceptance row: %w", err)
	}
	return nil
}

// decodeFeature reads a feature row, or returns a fresh one when the row does not exist.
func decodeFeature(h heldRow, repo forge.RepoID, node string, number int) (featureRow, error) {
	if !h.exists {
		return featureRow{V: payloadVersion, Node: node, Repo: string(repo), Issue: number, State: stateWaiting}, nil
	}
	var f featureRow
	if err := decodeStrict(h.row.Payload, &f); err != nil {
		return featureRow{}, fmt.Errorf("acceptance row %s payload: %w", h.row.ID, err)
	}
	switch {
	case f.V != payloadVersion:
		return featureRow{}, fmt.Errorf("acceptance row %s: payload version %d", h.row.ID, f.V)
	case f.Node != node || f.Repo != string(repo) || f.Issue != number:
		return featureRow{}, fmt.Errorf("acceptance row %s names another feature", h.row.ID)
	case !validState(f.State):
		return featureRow{}, fmt.Errorf("acceptance row %s: unknown state", h.row.ID)
	}
	return f, nil
}

func validState(s string) bool {
	switch s {
	case stateWaiting, stateRunning, stateRetrying, statePassed, stateRepairing, stateBlocked:
		return true
	}
	return false
}

func decodeLedger(h heldRow) (ledgerRow, error) {
	if !h.exists {
		return ledgerRow{V: payloadVersion}, nil
	}
	var l ledgerRow
	if err := decodeStrict(h.row.Payload, &l); err != nil {
		return ledgerRow{}, fmt.Errorf("acceptance row %s payload: %w", h.row.ID, err)
	}
	if l.V != payloadVersion {
		return ledgerRow{}, fmt.Errorf("acceptance row %s: payload version %d", h.row.ID, l.V)
	}
	if len(l.Entries) > maxLedger {
		return ledgerRow{}, fmt.Errorf("acceptance row %s: too many entries", h.row.ID)
	}
	return l, nil
}

func decodeOpen(h heldRow) (openRow, error) {
	if !h.exists {
		return openRow{V: payloadVersion}, nil
	}
	var o openRow
	if err := decodeStrict(h.row.Payload, &o); err != nil {
		return openRow{}, fmt.Errorf("acceptance row %s payload: %w", h.row.ID, err)
	}
	if o.V != payloadVersion {
		return openRow{}, fmt.Errorf("acceptance row %s: payload version %d", h.row.ID, o.V)
	}
	if err := o.validate(); err != nil {
		return openRow{}, fmt.Errorf("acceptance row %s: %w", h.row.ID, err)
	}
	return o, nil
}
