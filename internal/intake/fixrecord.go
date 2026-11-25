// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/fix"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/pathglob"
	"github.com/elliott-davis/lightsout/internal/specplan"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Reasons for a transition of the fix states (the "basis" attribute of its audit record).
const (
	basisFixRequested    = "fix-requested"
	basisFixRecorded     = "fix-recorded"
	basisFixAmbiguous    = "fix-ambiguous"
	basisFixUnauthorized = "fix-unauthorized"
)

// Codes of a [fixReturn] besides the refusal codes of internal/fix.
const codeFixAmbiguous = "ambiguous"

// Refusal codes of a fix proposal, at the time the refiner proposes it (INT-10, INT-17). They keep the refine, QE,
// refine loop from starting for a fix the owner's contracts can never authorize.
const (
	codeFixNeedsSwitch = "fix-needs-switch"
	codeNoFixClass     = "no-fix-class"
)

// fixState is the QE fix record of a fix (INT-17). There is no ideator approval of it: the owner's contract field
// fixes.unflagged is the authority, and an authorized record moves the issue straight to planning.
type fixState struct {
	// Round counts the times the issue entered state fix-recording, so no request key repeats.
	Round       int          `json:"round"`
	Requested   string       `json:"requested"`
	AnsweredKey string       `json:"answered_key"`
	Recorded    *fixRecorded `json:"recorded,omitzero"`
}

func (f *fixState) clone() *fixState {
	if f == nil {
		return nil
	}
	n := *f
	if f.Recorded != nil {
		r := *f.Recorded
		r.Scenario = cloneScenario(r.Scenario)
		r.Record = r.Record.Clone()
		r.Matches = slices.Clone(r.Matches)
		n.Recorded = &r
	}
	return &n
}

func cloneScenario(s specplan.Scenario) specplan.Scenario {
	s.Given, s.When, s.Then = slices.Clone(s.Given), slices.Clone(s.When), slices.Clone(s.Then)
	return s
}

// fixRecorded is the record the issue proceeds under. The issue row holds it, and the feature row names its revision.
// WI-18 re-derives the authorization from it at merge, against the contract then in force; nothing here is cached
// authority.
type fixRecorded struct {
	Seq              int               `json:"seq"`
	Revision         string            `json:"revision"`
	ScenarioRevision string            `json:"scenario_revision"`
	Scenario         specplan.Scenario `json:"scenario"`
	Record           fix.Record        `json:"record"`
	PolicyGeneration int               `json:"policy_generation"`
	// ContractRevision and Matches are the matching authorization (INT-17): the revision of the contracts the record
	// was checked against and the classes that admitted it. They are a record of what was seen, not authority: the
	// merge derives the authorization again.
	ContractRevision string           `json:"contract_revision,omitzero"`
	Matches          []fix.ClassMatch `json:"matches,omitzero"`
}

// fixReturn is why the last fix round came back to refinement: Code is "ambiguous" or a refusal code of internal/fix.
// Text is QE's question for an ambiguity, and the fixed advice of the code otherwise.
type fixReturn struct {
	Code  string `json:"code"`
	Text  string `json:"text"`
	Ident ident  `json:"ident"`
}

// FixReturnNote is why QE sent a fix back to refinement, as the next refinement request carries it.
type FixReturnNote struct {
	Code string
	// Text is untrusted when Code is "ambiguous": the consumer escapes it.
	Text string
}

func fixReturnNote(st *issueState) *FixReturnNote {
	if st.FixReturn == nil || st.FixReturn.Ident != st.Ident {
		return nil
	}
	return &FixReturnNote{Code: st.FixReturn.Code, Text: st.FixReturn.Text}
}

// fixKey identifies one request for a fix record, keyed like the scenario key but in its own domain and namespace, so
// a feature's scenario key can never answer it and the other way round (SEC-1).
func (s *Service) fixKey(node string, bindingGen, round int, classRev string) string {
	h := hmac.New(sha256.New, s.cfg.RefineKeySecret)
	lp(h, domainFixKey)
	lp(h, node)
	lp(h, strconv.Itoa(bindingGen))
	lp(h, strconv.Itoa(round))
	lp(h, classRev)
	return "intake-fix/" + sum(h)
}

// startFixRecording moves a classified fix to QE's fix record.
func startFixRecording(p *plan) {
	st := &p.st
	if st.Fix == nil {
		st.Fix = &fixState{}
	}
	st.Fix.Round++
	st.Fix.Requested, st.Fix.AnsweredKey, st.Fix.Recorded = "", "", nil
	p.move(stateFixRecording, basisFixRequested)
}

// dropFixRound forgets an open fix round and the record: the input moved, so what was recorded is not what the owner's
// policy was checked against.
func dropFixRound(st *issueState) {
	if st.Fix == nil {
		return
	}
	st.Fix.Requested, st.Fix.AnsweredKey, st.Fix.Recorded = "", "", nil
	dropUndone(st, receiptFixRecord)
}

// FixDraft is QE's answer to a [ScenarioRequest] of kind [ScenarioKindFix]. It is untrusted (SEC-1). It is either a
// record with its one visible scenario, or a note that the fix is ambiguous (never both). Key, Repo, Number and NodeID
// are copied from the [ScenarioRequest] QE answers. The request key already commits to the binding generation, the
// round and the classification, so an issue that moved since is stale without the draft carrying any of them.
type FixDraft struct {
	Key      string
	Repo     forge.RepoID
	Number   int
	NodeID   string
	Scenario *specplan.Scenario
	Record   *fix.Record
	// Ambiguous is QE's question to the ideator when it can not tell what the fix should do.
	Ambiguous string
}

func (d *FixDraft) validate() error {
	if !validKey(d.NodeID) || !validKey(d.Key) || d.Repo == "" || d.Number < 1 {
		return invalidDraft("node ID, request key or place")
	}
	hasRecord := d.Record != nil || d.Scenario != nil
	if hasRecord == (d.Ambiguous != "") {
		return invalidDraft("a fix draft is a record with a scenario, or a question, and not both")
	}
	if !hasRecord {
		if !fix.ValidText(d.Ambiguous) {
			return invalidDraft("ambiguous: want 1 to %d bytes of text", fix.MaxText)
		}
		return nil
	}
	if d.Record == nil || d.Scenario == nil {
		return invalidDraft("a record needs its scenario")
	}
	if err := d.Record.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDraft, err)
	}
	if err := specplan.ValidateScenarios([]specplan.Scenario{*d.Scenario}); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDraft, err)
	}
	return nil
}

// fixAnswerable reports whether the row asks for a fix record under the draft's key, where the draft says. The key is
// also recomputed from the row (binding generation, round, classification revision), so a key minted before a transfer
// or for an earlier round never answers, even before the outbox refreshes Fix.Requested (SEC-11).
func (s *Service) fixAnswerable(st *issueState, approved string, d *FixDraft) bool {
	return st.State == stateFixRecording && st.Fix != nil && sameKey(d.Key, st.Fix.Requested) && d.Key != st.Fix.AnsweredKey &&
		st.Classification != nil && st.Classification.Revision != "" && st.Classification.Revision == approved &&
		st.Classification.Type == TypeFix && st.Ident.Repo == string(d.Repo) && st.Ident.Number == d.Number &&
		sameKey(d.Key, s.fixKey(d.NodeID, st.BindingGen, st.Fix.Round, st.Classification.Revision))
}

// SubmitFix records QE's answer for a fix (INT-17, INT-10) and returns the revision of the recorded fix, or "" when the
// issue went back to refinement.
//
// There is no ideator approval. The owner's contracts are the authority: the record is authorized against the active
// policy ([fix.Authorize]) as an early, fail-closed check, and an authorized record moves the issue to planning. A
// record that is refused, or a question that says the fix is ambiguous, returns the issue to refining with a receipt
// that says why, and no feature row. The authorization is derived again at merge from the recorded record and the
// contract then in force (WI-18); this check grants nothing by itself.
//
// Like [Service.SubmitScenarios] it is a factory state transition: the draft has to answer the issue's current request
// ([ErrStaleDraft] otherwise) and is bounded and validated first ([ErrInvalidDraft]).
func (s *Service) SubmitFix(ctx context.Context, d FixDraft) (string, error) {
	if err := d.validate(); err != nil {
		return "", err
	}
	for range 3 {
		rev, retry, err := s.submitFixOnce(ctx, d)
		if !retry {
			return rev, err
		}
	}
	return "", fmt.Errorf("submit fix: %w", store.ErrConflict)
}

func (s *Service) submitFixOnce(ctx context.Context, d FixDraft) (rev string, retry bool, err error) {
	cur, found, err := s.readStored(ctx, d.NodeID)
	if err != nil {
		return "", false, fmt.Errorf("read issue row: %w", err)
	}
	if !found || !s.fixAnswerable(&cur.st, cur.approved, &d) {
		return "", false, ErrStaleDraft
	}
	seq := cur.st.Seq + 1
	if d.Record == nil {
		rcpt := newReceipt(d.NodeID, seq, receiptFixReturn, renderFixAmbiguous(d.Ambiguous))
		if len(rcpt.Body) > maxCommentBytes {
			return "", false, invalidDraft("the rendered comment is %d bytes, over %d", len(rcpt.Body), maxCommentBytes)
		}
		retry, err = s.returnFix(ctx, &d, &cur.st, returnTo{code: codeFixAmbiguous, text: d.Ambiguous, rcpt: rcpt, basis: basisFixAmbiguous})
		return "", retry, err
	}
	scenRev := specplan.ScenarioRevision(s.cfg.Forge, d.NodeID, seq, []specplan.Scenario{*d.Scenario})
	rev = fix.Revision(s.cfg.Forge, d.NodeID, seq, cur.st.Classification.Revision, scenRev, d.Record)
	gen, contractRev, auth, refused, err := s.precheckFix(ctx, &cur.st, rev, d.Record)
	if err != nil {
		return "", false, err
	}
	if refused != nil {
		code := string(refused.Reasons[0].Code)
		rcpt := newReceipt(d.NodeID, seq, receiptFixReturn, renderFixRefusal(refused))
		if len(rcpt.Body) > maxCommentBytes {
			return "", false, invalidDraft("the rendered comment is %d bytes, over %d", len(rcpt.Body), maxCommentBytes)
		}
		codes := make([]string, 0, len(refused.Reasons))
		for _, r := range refused.Reasons {
			codes = append(codes, string(r.Code))
		}
		slices.Sort(codes)
		retry, err = s.returnFix(ctx, &d, &cur.st, returnTo{
			code: code, text: fixRefusalText(refused.Reasons[0].Code), rcpt: rcpt, basis: basisFixUnauthorized,
			revision: rev, gen: gen, contractRev: contractRev, codes: slices.Compact(codes),
		})
		return "", retry, err
	}
	rcpt := newReceipt(d.NodeID, seq, receiptFixRecord, renderFixRecord(d.Record, d.Scenario, rev, auth.Oracle.ContractRevision, auth.Matches))
	if len(rcpt.Body) > maxCommentBytes {
		return "", false, invalidDraft("the rendered comment is %d bytes, over %d", len(rcpt.Body), maxCommentBytes)
	}
	retry, err = s.recordFix(ctx, &d, &cur.st, recorded{seq: seq, rev: rev, scenRev: scenRev, gen: gen, contractRev: auth.Oracle.ContractRevision, matches: auth.Matches, rcpt: rcpt})
	if err != nil || retry {
		return "", retry, err
	}
	return rev, false, nil
}

// precheckFix is the early, fail-closed check of a record against the active policy. It returns the policy generation
// it was made under, the authorization with the classes that matched, and, when the record is refused, the refusal. No policy, a blocked one, a change too complex to
// resolve and a path that is not valid all refuse as no-fix-class: nothing opens an unflagged fix there. Any other
// error is returned and nothing is decided.
func (s *Service) precheckFix(ctx context.Context, st *issueState, rev string, rec *fix.Record) (gen int, contractRev string, auth fix.Authorization, refused *fix.RefusalError, err error) {
	noClass := &fix.RefusalError{Reasons: []fix.Refusal{{Code: fix.CodeNoFixClass}}}
	ap, err := s.d.Policies.ActivePolicy(ctx, forge.RepoID(st.Ident.Repo))
	var be *activation.BlockedError
	if errors.Is(err, activation.ErrNoActivePolicy) || errors.As(err, &be) {
		return 0, "", fix.Authorization{}, noClass, nil
	}
	if err != nil {
		return 0, "", fix.Authorization{}, nil, fmt.Errorf("read active policy: %w", err)
	}
	paths := sortedUnique(append(slices.Clone(st.Classification.Paths), rec.Reproducer.Path))
	eff, err := s.resolve(ap.Policy, paths)
	switch {
	case errors.Is(err, contract.ErrTooComplex) || errors.Is(err, pathglob.ErrInvalidPath):
		return ap.Generation, "", fix.Authorization{}, noClass, nil
	case err != nil:
		return 0, "", fix.Authorization{}, nil, fmt.Errorf("resolve change: %w", err)
	}
	auth, err = fix.AuthorizeMatched(eff, fix.Approved{ID: rev, Repo: forge.RepoID(st.Ident.Repo), Issue: st.Ident.Number, Record: *rec})
	var re *fix.RefusalError
	switch {
	case errors.As(err, &re):
		return ap.Generation, eff.Revision, fix.Authorization{}, re, nil
	case err != nil:
		return 0, "", fix.Authorization{}, nil, fmt.Errorf("%w: %w", ErrInvalidDraft, err)
	}
	return ap.Generation, eff.Revision, auth, nil, nil
}

// fixRow is the start of every fix transaction: the re-read of the issue is asked for first, then the row is read and
// has to be the one that asks for the draft's answer, where the draft says and still where it was read.
func (s *Service) fixRow(ctx context.Context, tx store.Txn, d *FixDraft, at *issueState) (store.Row, issueState, error) {
	key := loop.IssueSubject(s.cfg.Forge, forge.RepoID(at.Ident.Repo), at.Ident.Number)
	if err := loop.WantReread(ctx, tx, key); err != nil {
		return store.Row{}, issueState{}, err
	}
	row, err := tx.Get(ctx, store.KindIssue, d.NodeID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Row{}, issueState{}, ErrStaleDraft
		}
		return store.Row{}, issueState{}, fmt.Errorf("get issue row: %w", err)
	}
	st, err := decodeRow(row)
	if err != nil {
		return store.Row{}, issueState{}, err
	}
	if !s.fixAnswerable(&st, row.ApprovedRevision, d) || st.Ident != at.Ident {
		return store.Row{}, issueState{}, ErrStaleDraft
	}
	return row, st, nil
}

// returnTo is a return of the issue to refinement: an ambiguity or a refusal.
type returnTo struct {
	code, text string
	rcpt       receipt
	basis      string
	// revision, gen, contractRev and codes bind a refusal's audit record to the fix revision, the policy generation
	// and contract revision it was checked under, and the refusal codes (a closed enum). They are empty for an
	// ambiguity, which has no record.
	revision, contractRev string
	gen                   int
	codes                 []string
}

// returnFix sends the issue back to refining in one transaction: the refinement round restarts (so the refiner is asked
// again, with the reason), the open fix round and the classification go, and no feature row is written.
func (s *Service) returnFix(ctx context.Context, d *FixDraft, at *issueState, r returnTo) (retry bool, err error) {
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		retry = false
		row, st, ferr := s.fixRow(ctx, tx, d, at)
		if ferr != nil {
			return ferr
		}
		if st.Seq != at.Seq {
			retry = true
			return nil
		}
		ns := st.clone()
		ns.Seq++
		clearOpen(&ns) // the classification, the open fix round and the request for refinement
		ns.Fix.AnsweredKey = d.Key
		ns.FixReturn = &fixReturn{Code: r.code, Text: r.text, Ident: ns.Ident}
		ns.State = stateRefining
		addReceipt(&ns, r.rcpt)
		out, rerr := ns.row(d.NodeID, "", "")
		if rerr != nil {
			return rerr
		}
		if _, perr := tx.Put(ctx, out, row.Version, row.CurrentRevision); perr != nil {
			return fmt.Errorf("put issue row: %w", perr)
		}
		tr := s.transitionRecord(&ns, d.NodeID, stateFixRecording, r.basis, r.revision)
		if len(r.codes) > 0 {
			tr.Attrs["refusal_codes"] = strings.Join(r.codes, ",")
			tr.Attrs["policy_generation"] = strconv.Itoa(r.gen)
		}
		if r.contractRev != "" {
			tr.Attrs["contract_revision"] = r.contractRev
		}
		if _, aerr := tx.Append(ctx, tr); aerr != nil {
			return fmt.Errorf("append transition: %w", aerr)
		}
		return nil
	})
	return retry && err == nil, err
}

// recorded is what the success transaction of a fix writes besides the draft.
type recorded struct {
	seq     int
	rev     string
	scenRev string
	gen     int
	rcpt    receipt
	// contractRev and matches are the matching authorization the record was checked against.
	contractRev string
	matches     []fix.ClassMatch
}

// recordFix records an authorized fix and moves the issue to planning, creating or resetting the feature row, in one
// transaction. The policy generation the record was checked under is fenced there: if the active policy moved since,
// nothing is written and the whole submit is retried with a new check.
func (s *Service) recordFix(ctx context.Context, d *FixDraft, at *issueState, r recorded) (retry bool, err error) {
	repo := forge.RepoID(at.Ident.Repo)
	err = s.d.Store.Tx(ctx, func(ctx context.Context, tx store.Txn) error {
		retry = false
		row, st, ferr := s.fixRow(ctx, tx, d, at)
		if ferr != nil {
			return ferr
		}
		if st.Seq != at.Seq {
			retry = true
			return nil
		}
		frow, gerr := getFeatureRow(ctx, tx, d.NodeID)
		if gerr != nil {
			return gerr
		}
		g, gerr := s.d.Policies.FenceGenerationTx(ctx, tx, repo)
		if gerr != nil {
			return fmt.Errorf("fence active policy generation: %w", gerr)
		}
		if g != r.gen {
			retry = true // the policy moved since the record was checked: check it again
			return nil
		}
		ns := st.clone()
		ns.Seq++
		ns.Fix.AnsweredKey = d.Key
		ns.Fix.Recorded = &fixRecorded{
			Seq: ns.Seq, Revision: r.rev, ScenarioRevision: r.scenRev, Scenario: cloneScenario(*d.Scenario),
			Record: d.Record.Clone(), PolicyGeneration: g, ContractRevision: r.contractRev, Matches: slices.Clone(r.matches),
		}
		ns.FixReturn = nil
		ns.State = statePlanning
		var prev *featureState
		if frow != nil {
			p, derr := decodeFeature(*frow)
			if derr != nil {
				return derr
			}
			prev = &p
		}
		featFrom := stateNone
		if prev != nil {
			featFrom = prev.State
		}
		nf := resetFeature(prev, &ns)
		ns.Feature = &featureLink{Round: nf.Round, State: nf.State, Key: nf.Key}
		addReceipt(&ns, r.rcpt)
		out, rerr := ns.row(d.NodeID, "", row.ApprovedRevision)
		if rerr != nil {
			return rerr
		}
		if _, perr := tx.Put(ctx, out, row.Version, row.CurrentRevision); perr != nil {
			return fmt.Errorf("put issue row: %w", perr)
		}
		if perr := putFeatureRow(ctx, tx, d.NodeID, &nf, frow); perr != nil {
			return perr
		}
		tr := s.transitionRecord(&ns, d.NodeID, stateFixRecording, basisFixRecorded, r.rev)
		tr.Attrs["contract_revision"] = r.contractRev
		tr.Attrs["policy_generation"] = strconv.Itoa(r.gen)
		recs := []audit.Record{
			tr,
			s.featureRecord(&ns, d.NodeID, featFrom, featPlanning, basisFixRecorded, map[string]string{attrRevision: r.rev}),
		}
		for i := range recs {
			if _, aerr := tx.Append(ctx, recs[i]); aerr != nil {
				return fmt.Errorf("append transition: %w", aerr)
			}
		}
		return nil
	})
	return retry && err == nil, err
}

// ---- rendering ----

func renderFixAmbiguous(question string) string {
	var b strings.Builder
	b.WriteString("**Lightsout needs this fix clarified.**\n\n")
	b.WriteString("QE could not tell what the fix should do, and asks:\n\n")
	fmt.Fprintf(&b, "> %s\n\n", markdown.EscapeWhole(question))
	b.WriteString("Clarify in a reply on this issue, or edit the issue, and Lightsout will look again.\n")
	return b.String()
}

// fixRefusalText is the fixed advice of a refusal code. It never carries model or repository text.
func fixRefusalText(c fix.Code) string {
	switch c {
	case fix.CodeSwitchRequired:
		return "This area requires a switch: propose it as a Feature."
	case fix.CodeConflict:
		return "The change pins one gate at two revisions. A contract owner fixes the pins."
	case fix.CodeNoFixClass:
		return "No contract opens unflagged fixes for these paths: propose it as a Feature."
	case fix.CodeProtectedPath:
		return "These paths are protected, so changing them is a contract change."
	case fix.CodeReproducerPath:
		return "The reproducer test is not in a writable path under the same owner. Put it where the fix may change files."
	case fix.CodeOracleMismatch:
		return "The oracle in the record is not one the contracts pin for these paths."
	case fix.CodeOutsideClass:
		return "The behavior changes of the fix are outside the classes of unflagged fixes the owner allows: propose it as a Feature."
	}
	return ""
}

// fixRefusalBudget is the room renderFixRefusal leaves in a comment for the lines around its body.
const fixRefusalBudget = maxCommentBytes - 128

// renderFixRefusal always fits a comment: when the full text is too long, fewer of the listed paths and contracts are
// shown (and how many more there are), and every code with its advice stays.
func renderFixRefusal(re *fix.RefusalError) string {
	for show := maxRefusalShown; show > 0; show /= 2 {
		if out := renderFixRefusalShowing(re, show); len(out) <= fixRefusalBudget {
			return out
		}
	}
	return renderFixRefusalShowing(re, 0)
}

// maxRefusalShown is the most paths or contracts of one code a fix refusal lists, as internal/fix caps them.
const maxRefusalShown = 20

func renderFixRefusalShowing(re *fix.RefusalError, show int) string {
	var b strings.Builder
	b.WriteString("**Lightsout can not take this fix as an unflagged fix.**\n\n")
	for _, r := range re.Reasons {
		fmt.Fprintf(&b, "- %s: %s\n", markdown.Code(string(r.Code), 64), fixRefusalText(r.Code))
		paths := r.Paths[:min(show, len(r.Paths))]
		for _, p := range paths {
			b.WriteString("  - " + markdown.Code(p, escPath) + "\n")
		}
		if hidden := max(r.Total, len(r.Paths)) - len(paths); hidden > 0 {
			fmt.Fprintf(&b, "  - %d more paths not shown\n", hidden)
		}
		sources := r.Sources[:min(show, len(r.Sources))]
		for _, src := range sources {
			b.WriteString("  - contract: " + markdown.Code(src, escPath) + "\n")
		}
		if hidden := max(r.SourcesTotal, len(r.Sources)) - len(sources); hidden > 0 {
			fmt.Fprintf(&b, "  - %d more contracts not shown\n", hidden)
		}
		if len(r.Deltas) > 0 {
			nums := make([]string, len(r.Deltas))
			for i, x := range r.Deltas {
				nums[i] = "#" + strconv.Itoa(x+1)
			}
			b.WriteString("  - expected changes: " + strings.Join(nums, ", ") + "\n")
		}
	}
	b.WriteString("\nReply on this issue once that is sorted out and Lightsout will look again.\n")
	return b.String()
}

func renderScalar(s fix.Scalar) string {
	if s.Kind == fix.KindNull {
		return "`null`"
	}
	return markdown.CodeWhole(s.Kind + " " + s.Text)
}

// renderFixRecord is the receipt of a recorded fix. It holds no command and asks nobody for anything: the fix proceeds
// under the owner's policy, and editing the issue stops it. Everything in it is escaped and shown whole.
func renderFixRecord(rec *fix.Record, sc *specplan.Scenario, rev, contractRev string, matches []fix.ClassMatch) string {
	var b strings.Builder
	b.WriteString("**Lightsout recorded a fix.**\n\n")
	b.WriteString("The fix proceeds under the owner's policy: the contracts of this area authorize it without a switch, " +
		"and no approval is needed. Editing the issue stops it.\n\n")
	fmt.Fprintf(&b, "- Fix revision: %s\n", markdown.Code(rev, 64))
	for _, m := range matches {
		fmt.Fprintf(&b, "- Authorized by class %s in %s at contract revision %s\n", markdown.CodeWhole(m.Class), markdown.CodeWhole(m.Source),
			markdown.CodeWhole(contractRev))
	}
	fmt.Fprintf(&b, "- Observed: %s\n", markdown.EscapeWhole(rec.Report.Observed))
	fmt.Fprintf(&b, "- Expected: %s\n", markdown.EscapeWhole(rec.Report.Expected))
	fmt.Fprintf(&b, "- Correction: %s\n", markdown.EscapeWhole(rec.Correction))
	fmt.Fprintf(&b, "- Reproducer: %s in %s\n", markdown.CodeWhole(rec.Reproducer.Name), markdown.CodeWhole(rec.Reproducer.Path))
	fmt.Fprintf(&b, "- Scenario: %s: %s\n", markdown.Code(sc.ID, 64), markdown.EscapeWhole(sc.Title))
	fmt.Fprintf(&b, "- Oracle: %s at %s, case manifest %s\n", markdown.Code(rec.Oracle.CheckID, 200), markdown.Code(rec.Oracle.WorkflowRevision, 64),
		markdown.Code(rec.CaseManifest, 64))
	b.WriteString("- Callers that rely on the old behavior:\n")
	for i := range rec.Callers {
		c := &rec.Callers[i]
		fmt.Fprintf(&b, "  - %s %s", markdown.CodeWhole(c.Path), markdown.CodeWhole(c.Symbol))
		if c.Reliance != "" {
			b.WriteString(": " + markdown.EscapeWhole(c.Reliance))
		}
		b.WriteString("\n")
	}
	b.WriteString("- Expected oracle changes:\n")
	for i := range rec.Deltas {
		d := &rec.Deltas[i]
		fmt.Fprintf(&b, "  - case %s, boundary %s, record %s, %s of %s: %s to %s\n", markdown.CodeWhole(d.Case), markdown.CodeWhole(d.Boundary),
			markdown.CodeWhole(d.Record), markdown.CodeWhole(d.Operation), markdown.CodeWhole(d.Field), renderScalar(d.Before), renderScalar(d.After))
	}
	return b.String()
}
