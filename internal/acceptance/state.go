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
	"strconv"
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
	basisTransferred     = "transferred"
	// basisPassRestored is the transition that returns a waiting row to passed when the plan is back at the revision its
	// current run passed for (PIP-3, AGT-6).
	basisPassRestored = "pass-restored"
	// basisPassWithheld and basisPassStands are the records of a label that moves between passed and waiting while the
	// row stays passed (PIP-3, AGT-6).
	basisPassWithheld = "pass-withheld"
	basisPassStands   = "pass-stands"
	// basisCandidateWaitPaged is the basis of the record that notes the owner was paged for a candidate wait (PIP-15, P6).
	basisCandidateWaitPaged = "candidate-wait-paged"
	// basisAdmissionWedged is the basis of the record that notes the owner was paged for an admission wait (PIP-15, P6).
	basisAdmissionWedged = "admission-wedged"
	// basisRunnerLifted is the basis of the transition that lifts a runner-unavailable block (PIP-15, P6).
	basisRunnerLifted = "runner-lifted"
	// basisSuiteCapped is the basis of the record that notes the owner was paged because the holdout suite holds its
	// revision limit (PIP-15, INT-9, P6).
	basisSuiteCapped = "suite-capped"
	// basisSuiteCapRaised is the basis of the record of an installation admin's raise of a suite's revision limit.
	basisSuiteCapRaised = "suite-cap-raised"
)

// Kinds of a lift of a runner-unavailable block.
const (
	liftRunnerHealthy = "runner-healthy"
	liftOperatorClear = "operator-clear"
)

// eventLifted is the event of the receipt a lift posts.
const eventLifted = "lifted"

// eventTransferred is the event of the receipt a transfer posts at the new place.
const eventTransferred = "transferred"

// eventCandidatePagedPrefix starts the event of the receipt a candidate-wait page posts; the wait's start in Unix
// nanoseconds follows, so each wait episode has its own receipt.
const eventCandidatePagedPrefix = "candidate-paged-"

// eventAdmissionPagedPrefix starts the event of the receipt an admission-wait page posts; the episode's start in Unix
// nanoseconds follows, so each episode has its own receipt.
const eventAdmissionPagedPrefix = "admission-paged-"

// Audit names shared by the records the scheduler, the Clearer and the Raiser write.
const (
	auditActorID     = "lightsout-acceptance"
	attrBasis        = "basis"
	attrPlanRevision = "plan_revision"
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
	waitNotReady     = "plan-not-ready"
	waitSuiteNotElig = "suite-not-eligible"
	// waitSuiteCapped: no revision can be added and none awaits review, because the suite holds its revision limit;
	// only an installation admin's raise moves it (PIP-15, INT-9).
	waitSuiteCapped    = "suite-capped"
	waitCandidate      = "candidate-unavailable"
	waitNotAttested    = "not-attested"
	waitIntent         = "intent-not-approved"
	waitClosed         = "issue-closed"
	waitMergedNoPass   = "merged-without-pass"
	waitLedgerFull     = "merge-ledger-full"
	waitRepairCap      = "repair-cap"
	waitRunnerGone     = "runner-unavailable"
	waitAwaitingRepair = "awaiting-repair"
	// waitAwaitingRunner: a dead run's retry, or a run waiting to start, has waited past AdmissionWait for a runner; the
	// owner was paged and the retry or the start happens when one is free.
	waitAwaitingRunner = "awaiting-runner"
)

// candidateWait is one episode of waiting for a candidate (P6).
type candidateWait struct {
	// Since is the start of the episode, RFC3339Nano in UTC.
	Since string `json:"since"`
	// Set is the digest of the merge set the candidate had to contain when the episode started. A change in the
	// merge set starts a fresh episode.
	Set string `json:"set"`
	// Paged says the owner was paged for this episode.
	Paged bool `json:"paged,omitempty"`
}

// admissionWait is one episode of a run that waits to be admitted before its grant (PIP-15, P6).
type admissionWait struct {
	Since string `json:"since"`          // RFC3339Nano UTC: when the episode's clock started
	Halt  string `json:"halt,omitempty"` // the halt revision read at the last refusal
	Paged bool   `json:"paged,omitempty"`
	// LastRefused is the latest non-halt refusal, RFC3339Nano UTC, kept only while the episode is paged (an unpaged
	// refused pass that continues the episode (same halt revision) leaves the row unchanged; a paged one rewrites it once per pass). A paged episode with none for
	// more than AdmissionWait is over, and the next refusal starts a fresh episode.
	LastRefused string `json:"last_refused,omitempty"`
}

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
	// Shown is the acceptance label state the factory last decided for the issue (passed, waiting, ...). It commits
	// with the audit record that explains a change. Rows without it decode as before.
	Shown string `json:"shown,omitempty"`
	// Paged are the keys of the pages already sent for a merge without a pass, so a re-read does not send them again.
	Paged []string `json:"paged"`
	// Offenders are the pull requests whose merge without a Verify pass blocked the feature. The block is terminal in v1:
	// a new plan revision does not excuse them.
	Offenders []int `json:"offenders"`
	// Carried are the merged-without-pass offenders of the places the feature was transferred away from, as
	// (repository, pull request). Only those of the repository the feature is in now count. CarriedOverflow says the
	// list did not fit, so it is no longer complete and the feature blocks (fail closed).
	Carried         []carriedPR `json:"carried"`
	CarriedOverflow bool        `json:"carried_overflow"`
	// ObservedRun is the run whose pass the pass observers were told of, so a run is observed once (PIP-3).
	ObservedRun string `json:"observed_run"`
	// CandidateWait is set at the first ErrCandidateUnavailable. It is cleared when a valid candidate is found, when a
	// run starts, when the issue closes, and by a transfer (a fresh row); other waits do not touch it. When the merge
	// set it is bound to (Set) changes, it is replaced with a fresh episode (new Since, Paged cleared). Rows without it
	// decode as before.
	CandidateWait *candidateWait `json:"candidate_wait,omitempty"`
	// AdmissionWait is set at the first non-halt refusal of a grant-path admission. It survives other waits and blocks,
	// as CandidateWait does. It is cleared when Admit succeeds, when a run starts or is adopted, on a closed issue, and
	// by a transfer (a fresh row). A different halt revision restarts the clock of an unpaged episode; a paged episode
	// stays paged until it has had no refusal for more than AdmissionWait, when the next refusal starts a fresh one.
	// Its last_refused is kept only while paged, so an unpaged refused pass that continues the episode (same halt revision) does not rewrite the row.
	// Rows without it decode as before.
	AdmissionWait *admissionWait `json:"admission_wait,omitempty"`
	Current       *runRow        `json:"current"`
	History       []runRow       `json:"history"`
	// Transferred is the frozen note of a reset the transferred receipt has not been posted for yet. The reset commits it,
	// and the next pass posts the receipt from it alone and clears it in the commit that follows, so a retry renders the
	// same bytes. Rows without it decode as before.
	Transferred *transferNote `json:"transferred,omitempty"`
	// RunnerBlock is the snapshot taken when the runner-unavailable block was set: the run, the attempt, when the last
	// attempt died and the repairs charged then. The automatic lift looks for evidence after At, and the operator's
	// clear is bound to a digest of it. Rows without it decode as before; a blocked row without it never lifts by
	// itself (fail closed).
	RunnerBlock *runnerBlock `json:"runner_block,omitempty"`
	// RunnerLifts is how many times the block lifted by itself in this incident. A clear, a finalized run of the
	// feature or a transfer resets it; an intent reset does not.
	RunnerLifts int `json:"runner_lifts,omitempty"`
	// Lifted is the frozen note of a lift the lifted receipt has not been posted for yet (see Transferred).
	Lifted *liftNote `json:"lifted,omitempty"`
}

// runnerBlock is what the feature row remembers of a runner-unavailable block (PIP-15, P6).
type runnerBlock struct {
	RunID   string `json:"run_id"`
	Attempt int    `json:"attempt"`
	At      string `json:"at"` // RFC3339Nano: when the last attempt died
	Repairs int    `json:"repairs"`
}

// liftNote is what the lifted receipt says (PIP-15). It holds fixed codes and counts only. Kind, BlockRun and Attempted
// are frozen when the lift commits; Repairs and Limit are filled when the note settles, in the first pass after the
// intent reset has decided, which commits alone. Limit == 0 means not settled yet (safe: New rejects Config.Repairs < 1).
// A settled note that no longer matches the row or the configuration settles again before the receipt is posted, so the
// receipt shows the budget the run starts with; the one exception is a receipt already public (posted by a pass that
// rolled back), which is never rewritten. The receipt is rendered from the settled note alone.
type liftNote struct {
	Kind      string `json:"kind"`
	BlockRun  string `json:"block_run"`
	Attempted int    `json:"attempted"` // the repairs charged before the block
	Repairs   int    `json:"repairs"`   // the repairs charged now (the budget the new run starts with); set on settling
	Limit     int    `json:"limit"`     // the configured budget; set on settling, 0 until then
}

// transferNote is what the transferred receipt says, frozen when the reset commits (PIP-15).
type transferNote struct {
	FromRepo     string `json:"from_repo"`
	FromName     string `json:"from_name"` // owner/name of the old repository, or "" when it could not be read
	FromIssue    int    `json:"from_issue"`
	PriorState   string `json:"prior_state"`
	PriorWait    string `json:"prior_wait"`
	PriorRepairs int    `json:"prior_repairs"`
	Limit        int    `json:"limit"` // the repair budget at the reset
	Carried      bool   `json:"carried"`
	Overflow     bool   `json:"overflow"`
	// BlockedHere says a carried offender merged in this repository, so the feature blocks here at once.
	BlockedHere bool `json:"blocked_here"`
}

// carriedPR is one offender carried across a transfer.
type carriedPR struct {
	Repo string `json:"repo"`
	PR   int    `json:"pr"`
}

// place is where a feature row says its issue is.
type place struct {
	Repo  string
	Issue int
}

// runRow is one run of Acceptance.
type runRow struct {
	RunID string `json:"run_id"`
	// Seq and Head are two of the inputs the run ID hashes: Qualification recomputes the ID from them (SEC-10, PIP-3).
	Seq          int              `json:"seq"`
	Head         holdout.Revision `json:"head"`
	Basis        string           `json:"basis"`
	Record       recordRow        `json:"record"`
	PlanRevision string           `json:"plan_revision"`
	Contains     []string         `json:"contains"`
	Attempt      int              `json:"attempt"`
	Assignment   string           `json:"assignment"`
	ExpiresAt    string           `json:"expires_at"`
	Dispatched   bool             `json:"dispatched"`
	// WedgePaged is the attempt number whose admission wedge the owner was paged for. It survives a close and reopen,
	// which reset the wait reason, so the page, the receipt and the audit record happen once per attempt (PIP-15, P6).
	WedgePaged int `json:"wedge_paged,omitempty"`
	// GrantHalt is the halt revision read just before the current attempt was granted. A later read that differs
	// means a halt overlapped the attempt (PIP-15, SEC-6). A row without it fails closed: nothing is credited.
	GrantHalt string `json:"grant_halt,omitempty"`
	// HaltFenced are the attempt numbers a halt overlapped, which do not count toward MaxAttempts (bounded by
	// MaxFencedAttempts).
	HaltFenced []int            `json:"halt_fenced,omitempty"`
	Results    []ScenarioResult `json:"results"`
	Verdict    string           `json:"verdict"`
	Charged    bool             `json:"charged"`
}

// recordRow is the public pins of a run, as the holdout store holds them.
type recordRow struct {
	SuiteRevision      holdout.Revision `json:"suite_revision"`
	IntentRevision     string           `json:"intent_revision"`
	CandidateSHA       string           `json:"candidate_sha"`
	ArtifactDigest     string           `json:"artifact_digest"`
	SwitchConfigDigest string           `json:"switch_config_digest"`
	// SwitchKey is the feature key the run was granted for, as the holdout store pinned it. The job carries it, so a
	// later change of the plan's key cannot change what a redispatched job claims (PIP-15). The config text is not
	// kept here: the holdout store holds it.
	SwitchKey string `json:"switch_key,omitempty"`
}

func recordRowOf(rr holdout.RunRecord) recordRow {
	return recordRow{
		SuiteRevision: rr.SuiteRevision, IntentRevision: rr.IntentRevision, CandidateSHA: rr.CandidateSHA,
		ArtifactDigest: rr.ArtifactDigest, SwitchConfigDigest: rr.SwitchConfigDigest,
		SwitchKey: rr.SwitchKey,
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

// ledgerRow is the payload of "m:<issue node ID>@<repo>#<number>": the merges attributed to the feature at that place.
type ledgerRow struct {
	V     int    `json:"v"`
	Repo  string `json:"repo"`
	Issue int    `json:"issue"`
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
func featureRowID(node string) string { return "f:" + node }

// ledgerRowID names the merge ledger of a feature at one place: a transfer starts a new ledger, and a late merge
// observation for the old place cannot touch it (SEC-10, PIP-3). It stays within [store.MaxKeyBytes].
func ledgerRowID(node string, repo forge.RepoID, number int) string {
	return "m:" + node + "@" + string(repo) + "#" + strconv.Itoa(number)
}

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

// decodeFeature reads a feature row, or returns a fresh one when the row does not exist. A row of the same node at
// another place is returned unchanged with that place as foreign: the feature was transferred, and the caller decides
// when to start over. A row of another node is an error.
func decodeFeature(h heldRow, repo forge.RepoID, node string, number int) (featureRow, *place, error) {
	if !h.exists {
		return featureRow{V: payloadVersion, Node: node, Repo: string(repo), Issue: number, State: stateWaiting}, nil, nil
	}
	var f featureRow
	if err := decodeStrict(h.row.Payload, &f); err != nil {
		return featureRow{}, nil, fmt.Errorf("acceptance row %s payload: %w", h.row.ID, err)
	}
	switch {
	case f.V != payloadVersion:
		return featureRow{}, nil, fmt.Errorf("acceptance row %s: payload version %d", h.row.ID, f.V)
	case f.Node != node:
		return featureRow{}, nil, fmt.Errorf("acceptance row %s names another feature", h.row.ID)
	case !validState(f.State):
		return featureRow{}, nil, fmt.Errorf("acceptance row %s: unknown state", h.row.ID)
	case len(f.Carried) > maxLedger:
		return featureRow{}, nil, fmt.Errorf("acceptance row %s: too many carried offenders", h.row.ID)
	}
	if f.CandidateWait != nil {
		if _, err := time.Parse(time.RFC3339Nano, f.CandidateWait.Since); err != nil || !validDigest(f.CandidateWait.Set) {
			return featureRow{}, nil, fmt.Errorf("acceptance row %s: malformed candidate wait", h.row.ID)
		}
	}
	if f.AdmissionWait != nil {
		_, err := time.Parse(time.RFC3339Nano, f.AdmissionWait.Since)
		if err == nil && f.AdmissionWait.LastRefused != "" {
			_, err = time.Parse(time.RFC3339Nano, f.AdmissionWait.LastRefused)
		}
		if err != nil {
			return featureRow{}, nil, fmt.Errorf("acceptance row %s: malformed admission wait", h.row.ID)
		}
	}
	if f.Repo != string(repo) || f.Issue != number {
		return f, &place{Repo: f.Repo, Issue: f.Issue}, nil
	}
	return f, nil, nil
}

func validState(s string) bool {
	switch s {
	case stateWaiting, stateRunning, stateRetrying, statePassed, stateRepairing, stateBlocked:
		return true
	}
	return false
}

// decodeLedger reads the merge ledger of the feature at a place, or a fresh one. A stored row that names another place
// is an error.
func decodeLedger(h heldRow, repo forge.RepoID, number int) (ledgerRow, error) {
	if !h.exists {
		return ledgerRow{V: payloadVersion, Repo: string(repo), Issue: number}, nil
	}
	var l ledgerRow
	if err := decodeStrict(h.row.Payload, &l); err != nil {
		return ledgerRow{}, fmt.Errorf("acceptance row %s payload: %w", h.row.ID, err)
	}
	if l.V != payloadVersion {
		return ledgerRow{}, fmt.Errorf("acceptance row %s: payload version %d", h.row.ID, l.V)
	}
	if l.Repo != string(repo) || l.Issue != number {
		return ledgerRow{}, fmt.Errorf("acceptance row %s names another place", h.row.ID)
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
