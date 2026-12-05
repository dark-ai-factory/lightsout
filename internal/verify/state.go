// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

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
	"github.com/elliott-davis/lightsout/internal/store"
)

// payloadVersion is the schema version of both row kinds.
const payloadVersion = 1

// Caps on what a row holds. They keep a row bounded however many comments and pushes arrive.
const (
	maxPendingPerArea = 8
	maxUsed           = 512
	maxCandidates     = 16
)

// Candidate states.
const (
	stateEvaluated = "evaluated"
	stateIntent    = "intent"
	statePublished = "published"
	stateWithdrawn = "withdrawn"
	stateRevoked   = "revoked"
	stateEjected   = "ejected"
	stateBlocked   = "blocked"
)

// Admission states of the check on a pull request head.
const (
	// admissionAdvisorySuffix marks the admission of an advisory repository, so a move into or out of advisory changes the
	// state and the check is rewritten with or without the advisory note (PIP-1).
	admissionAdvisorySuffix = "+advisory"
	admissionNone           = ""
	admissionRefused        = "refused"
	admissionDraft          = "draft"
	admissionBlocked        = "blocked"
	admissionAdmitted       = "admitted"
)

// pendingApproval is a checked approval comment kept as evidence until the intent authorizes it (SEC-10).
type pendingApproval struct {
	Comment   string `json:"comment"`
	Op        string `json:"op"`
	Revision  string `json:"revision"`
	Principal string `json:"principal"`
	Area      string `json:"area"`
}

// candidateState is what the row remembers of one candidate commit of the pull request.
type candidateState struct {
	SHA            string `json:"sha"`
	Baseline       string `json:"baseline"`
	GroupBase      string `json:"group_base"`
	Disposition    string `json:"disposition"`
	VerdictDigest  string `json:"verdict_digest"`
	GateDigest     string `json:"gate_digest"`
	TargetsDigest  string `json:"targets_digest"`
	ContentVersion string `json:"content_version"`
	PolicyRevision string `json:"policy_revision"`
	// InstallRevision and RulesDigest are the install configuration revision and the branch rules digest the intent
	// was decided under: the publish and every later look re-check them.
	InstallRevision string   `json:"install_revision"`
	RulesDigest     string   `json:"rules_digest"`
	FirstSeen       string   `json:"first_seen"`
	CheckID         string   `json:"check_id"`
	State           string   `json:"state"`
	Features        []string `json:"features"`
	RunsDone        bool     `json:"runs_done"`
	RequiredTargets []string `json:"required_approvals"`
	Blocked         bool     `json:"blocked_audited"`
	// HeadBlocked says the candidate's latest verdict was a block that the state alone does not show (a revoked
	// candidate), so its head stays blocked until a push. Blocked is a different thing: it is set once, for the audit.
	HeadBlocked bool `json:"head_blocked"`
	// BodyBlock says every blocking stage of the last blocked verdict was derived from the pull request body alone,
	// and BlockedContent is the body's content version it was judged on: a body edit clears such a block.
	BodyBlock      bool   `json:"body_block"`
	BlockedContent string `json:"blocked_content"`
	// Head is the pull request head the candidate was built from, Reasons the reasons of the last verdict and Consumed
	// the approvals the intent consumed, which the publish re-checks.
	Head     string            `json:"head"`
	Reasons  []string          `json:"reasons"`
	Consumed []pendingApproval `json:"consumed"`
	// NonswitchRecord is the digest of the stored non-switchable record the intent was decided with, or "" when the
	// change is not declared (row <repo>/n<pr>/ns, PIP-9).
	NonswitchRecord string `json:"nonswitch_record,omitempty"`
}

// mergedState records that the pull request merged.
type mergedState struct {
	Head    string `json:"head"`
	Commit  string `json:"commit"`
	At      string `json:"at"`
	By      string `json:"by"`
	HadPass bool   `json:"had_pass"`
	// NonswitchRecord is the digest of the merged candidate's stored non-switchable record, copied only from a
	// candidate that held a pass.
	NonswitchRecord string `json:"nonswitch_record,omitempty"`
}

// prState is the payload of a pull request's verify row (version 1).
type prState struct {
	V              int               `json:"v"`
	PR             int               `json:"pr"`
	Node           string            `json:"node"`
	Head           string            `json:"head"`
	Generation     int               `json:"generation"`
	ContentVersion string            `json:"content_version"`
	Pending        []pendingApproval `json:"pending"`
	Used           []string          `json:"used"`
	Admission      string            `json:"admission"`
	Candidates     []candidateState  `json:"candidates"`
	Merged         *mergedState      `json:"merged,omitzero"`
	Label          string            `json:"label"`
}

// groupState is a merge group as the repository row remembers it.
type groupState struct {
	Candidate string        `json:"candidate"`
	Base      string        `json:"base"`
	Members   []memberState `json:"members"`
}

type memberState struct {
	PR        int    `json:"pr"`
	Head      string `json:"head"`
	Candidate string `json:"candidate"`
}

// repoState is the payload of a repository's verify row (version 1).
type repoState struct {
	V            int          `json:"v"`
	RulesMode    string       `json:"rules_mode"`
	RulesReasons []string     `json:"rules_reasons"`
	RulesDigest  string       `json:"rules_digest"`
	ReadAt       string       `json:"read_at"`
	Groups       []groupState `json:"groups"`
	// WatchedSince (RFC3339Nano) is the start of the watch: the first pass's start (or the factory's start) less a skew margin, set by the first pass that wrote the row. A merge before it of a pull
	// request the factory has no row for is baseline history, not a breach (SEC-2). It never changes once set.
	WatchedSince string `json:"watched_since,omitempty"`
	// Left are members that left the remembered groups during a pass whose merges could not be read, so neither a merge
	// nor an ejection could be told apart. The next pass that reads both classifies them (SEC-2).
	Left []int `json:"left,omitempty"`
	// Checks are the branch's required checks, from the rules read.
	Checks []checkRef `json:"checks"`
	// Departed are candidates that left every active group whose factory run may still be in progress; each pass
	// re-checks them until settled.
	Departed []departedCandidate `json:"departed,omitempty"`
}

type departedCandidate struct {
	SHA   string `json:"sha"`
	Tries int    `json:"tries"`
}

type checkRef struct {
	Context string `json:"context"`
	AppID   string `json:"app_id"`
}

// prRowID is the ID of a pull request's row: "<repo>/n<pr>".
func prRowID(repo forge.RepoID, pr int) string { return string(repo) + "/n" + strconv.Itoa(pr) }

// repoRowID is the ID of a repository's row: "<repo>/repo".
func repoRowID(repo forge.RepoID) string { return string(repo) + "/repo" }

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

// getPR reads a pull request's row in tx. A missing row is a zero state and a zero row.
func getPR(ctx context.Context, tx store.Txn, repo forge.RepoID, pr int) (prState, store.Row, error) {
	row, err := tx.Get(ctx, store.KindVerify, prRowID(repo, pr))
	if errors.Is(err, store.ErrNotFound) {
		return prState{V: payloadVersion, PR: pr}, store.Row{}, nil
	}
	if err != nil {
		return prState{}, store.Row{}, fmt.Errorf("get verify row: %w", err)
	}
	return decodePR(row)
}

func decodePR(row store.Row) (prState, store.Row, error) {
	var st prState
	if row.SchemaVersion != payloadVersion {
		return prState{}, store.Row{}, fmt.Errorf("verify row %s: unsupported schema version %d", row.ID, row.SchemaVersion)
	}
	if err := decodeStrict(row.Payload, &st); err != nil {
		return prState{}, store.Row{}, fmt.Errorf("verify row %s payload: %w", row.ID, err)
	}
	if st.V != payloadVersion {
		return prState{}, store.Row{}, fmt.Errorf("verify row %s: payload version %d", row.ID, st.V)
	}
	return st, row, nil
}

// putPR writes a pull request's row, creating it when prev is the zero row. It is a compare-and-swap on the version
// and the head that were read.
func putPR(ctx context.Context, tx store.Txn, repo forge.RepoID, st *prState, prev store.Row) error {
	st.V = payloadVersion
	payload, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode verify row: %w", err)
	}
	row := store.Row{
		Kind: store.KindVerify, ID: prRowID(repo, st.PR), Repo: string(repo), CurrentRevision: validHead(st.Head),
		SchemaVersion: payloadVersion, Payload: payload,
	}
	if _, err = tx.Put(ctx, row, prev.Version, prev.CurrentRevision); err != nil {
		return fmt.Errorf("put verify row: %w", err)
	}
	return nil
}

// validHead returns head when it can be a row's current revision, else "".
func validHead(head string) string {
	if len(head) == 40 || len(head) == 64 {
		return head
	}
	return ""
}

func getRepoState(ctx context.Context, tx store.Txn, repo forge.RepoID) (repoState, store.Row, error) {
	row, err := tx.Get(ctx, store.KindVerify, repoRowID(repo))
	if errors.Is(err, store.ErrNotFound) {
		return repoState{V: payloadVersion}, store.Row{}, nil
	}
	if err != nil {
		return repoState{}, store.Row{}, fmt.Errorf("get verify repo row: %w", err)
	}
	var st repoState
	if row.SchemaVersion != payloadVersion {
		return repoState{}, store.Row{}, fmt.Errorf("verify row %s: unsupported schema version %d", row.ID, row.SchemaVersion)
	}
	if err = decodeStrict(row.Payload, &st); err != nil {
		return repoState{}, store.Row{}, fmt.Errorf("verify row %s payload: %w", row.ID, err)
	}
	return st, row, nil
}

func putRepoState(ctx context.Context, tx store.Txn, repo forge.RepoID, st *repoState, prev store.Row) error {
	st.V = payloadVersion
	payload, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode verify repo row: %w", err)
	}
	row := store.Row{
		Kind: store.KindVerify, ID: repoRowID(repo), Repo: string(repo), CurrentRevision: st.RulesDigest,
		SchemaVersion: payloadVersion, Payload: payload,
	}
	if _, err = tx.Put(ctx, row, prev.Version, prev.CurrentRevision); err != nil {
		return fmt.Errorf("put verify repo row: %w", err)
	}
	return nil
}

// bodyReasons are the reasons of a block that only a change of the pull request body can clear.
var bodyReasons = []string{ReasonDeclarationMissing, ReasonContentVersion}

// noteBlock records what the head's block rests on: the content version it was judged on, and whether the body alone
// caused it (every blocking stage has only body reasons).
func (c *candidateState) noteBlock(v *Verdict) {
	c.Reasons = v.Reasons()
	c.BlockedContent = v.ContentVersion
	blocking, bodyOnly := 0, true
	for _, s := range v.Stages {
		if s.Disposition != Blocked {
			continue
		}
		blocking++
		if len(s.Reasons) == 0 || slices.ContainsFunc(s.Reasons, func(r string) bool { return !slices.Contains(bodyReasons, r) }) {
			bodyOnly = false
		}
	}
	c.BodyBlock = blocking > 0 && bodyOnly
}

// markHeadBlocked makes the candidate's block stick to its head whatever state the candidate is in.
func (c *candidateState) markHeadBlocked(v *Verdict) {
	c.HeadBlocked = true
	c.noteBlock(v)
}

func (st *prState) candidate(sha string) *candidateState {
	for i := range st.Candidates {
		if st.Candidates[i].SHA == sha {
			return &st.Candidates[i]
		}
	}
	return nil
}

// protectedState says a candidate must not be evicted while it can still merge: an intent, a published pass, or a revoked
// pass whose failure is the factory's record on the forge.
func protectedState(s string) bool {
	return s == stateIntent || s == statePublished || s == stateRevoked
}

// addCandidate adds a candidate and keeps the newest [maxCandidates]. When the row is full it evicts the oldest candidate
// that is not protected, and failing that the oldest protected one that is in no current merge group (live holds the
// candidate SHAs of the active groups): such a candidate can no longer merge, so nothing needs its record. It reports
// false only when every slot is protected and live, so the caller blocks with candidate-limit.
func (st *prState) addCandidate(c candidateState, live map[string]bool) bool {
	if len(st.Candidates) >= maxCandidates {
		evict := slices.IndexFunc(st.Candidates, func(o candidateState) bool { return !protectedState(o.State) })
		if evict < 0 {
			evict = slices.IndexFunc(st.Candidates, func(o candidateState) bool { return !live[o.SHA] })
		}
		if evict < 0 {
			return false
		}
		st.Candidates = slices.Delete(st.Candidates, evict, evict+1)
	}
	st.Candidates = append(st.Candidates, c)
	return true
}

// markUsed records a consumed decision ID, evicting the oldest past the cap. The authz ledger is the authority.
func (st *prState) markUsed(id string) {
	st.Used = append(st.Used, id)
	if len(st.Used) > maxUsed {
		st.Used = slices.Clone(st.Used[len(st.Used)-maxUsed:])
	}
}

// addPending records a checked approval. A comment ID is pending in at most one entry: a comment routed again replaces
// its own entry and no other. Otherwise it replaces the principal's earlier one for the same operation, area and
// revision. At most [maxPendingPerArea] are kept per operation and area; it reports false when the area is full.
func (st *prState) addPending(p pendingApproval) bool {
	if slices.Contains(st.Used, p.Comment) {
		return true // consumed already: nothing new
	}
	// A comment ID is pending at most once: a comment routed again replaces its own entry and no other.
	if i := slices.IndexFunc(st.Pending, func(q pendingApproval) bool { return q.Comment == p.Comment }); i >= 0 {
		st.Pending[i] = p
		return true
	}
	for i := range st.Pending {
		q := &st.Pending[i]
		if q.Principal == p.Principal && q.Op == p.Op && q.Area == p.Area && q.Revision == p.Revision {
			*q = p
			return true
		}
	}
	n := 0
	for _, q := range st.Pending {
		if q.Op == p.Op && q.Area == p.Area {
			n++
		}
	}
	if n >= maxPendingPerArea {
		return false
	}
	st.Pending = append(st.Pending, p)
	return true
}

// prune drops pending approvals whose revision matches none of the current targets.
func (st *prState) prune(targets []string) {
	st.Pending = slices.DeleteFunc(st.Pending, func(p pendingApproval) bool { return !slices.Contains(targets, p.Revision) })
}

func (c *candidateState) firstSeen() time.Time {
	t, err := time.Parse(time.RFC3339Nano, c.FirstSeen)
	if err != nil {
		return time.Time{}
	}
	return t
}
