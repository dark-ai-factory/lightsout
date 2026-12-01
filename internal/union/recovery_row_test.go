// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// fullRecoveryRow fills every list of the recovery row to its limit with the longest strings the checks admit. It is the
// inverse-shaped worst case: a passing-bound probe that is good and so carries no gates. The other worst case, a
// source-revision row whose passing-bound probe is bad and fully gated, is built from it in the test.
func fullRecoveryRow(idChar, textChar string) recoveryRow {
	id := strings.Repeat(idChar, maxID)
	text := strings.Repeat(textChar, MaxProposalText)
	hash := strings.Repeat("f", 64)
	repo := strings.Repeat("r", 256)
	train := trainName(forgeRepo(repo), 2_000_000_000)
	now := time.Date(2026, 11, 21, 12, 0, 0, 123456789, time.UTC)
	rec := recoveryRow{
		V: payloadVersion, ID: recoveryID(forgeRepo(repo), 2_000_000_000), Failed: train, FailedSeq: 2_000_000_000, Kind: recUnflagged, Phase: phaseStopped,
		Candidate: candidateRow{SHA: hash, Artifact: "sha256:" + hash}, Policy: policyRow{Revision: hash, InstallRevision: hash},
		Proposed: true, Lo: MaxSuspects - 1, Hi: MaxSuspects, Base: &eligible{Train: train, Seq: 2_000_000_000, Candidate: candidateRow{SHA: hash, Artifact: "sha256:" + hash}, Policy: policyRow{Revision: hash, InstallRevision: hash}, Exact: "sha256:" + hash},
		BaseProbed: true, Current: train, Method: methodInverse, Replacement: train, WaitingSince: now, Outcome: strings.Repeat("o", 64), Attempts: 1 << 20,
		Inverse: &inverseRow{Attempt: MaxInverseAttempts, State: string(InverseMerged), PR: 2_000_000_000, Head: hash, MergeSHA: hash, VerifyRun: id, Since: now},
		Target:  map[string]string{}, Resolved: map[string]string{}, ReplaceBase: map[string]string{}, SeparateBase: true,
		PortFailingSince: now, PortFailing: portInverseState, Announced: true,
		Culprits: nil,
	}
	for i := range MaxInverseAttempts {
		rec.InverseHistory = append(rec.InverseHistory, inverseAttempt{Attempt: i + 1, PR: 2_000_000_000, State: string(InverseConflict)})
	}
	for i := range MaxTrainFeatures {
		// Bystanders are distinct and sorted, at the longest the ID admits.
		rec.Bystanders = append(rec.Bystanders, fmt.Sprintf("%s%04d", id[:maxID-4], i))
		rec.Features = append(rec.Features, trainFeature{
			Node: id, Number: 2_000_000_000, RunID: id, SwitchKey: text, AcceptanceCandidate: hash, OnVariant: text, OffVariant: text,
		})
		rec.Order = append(rec.Order, id)
		rec.Culprits = append(rec.Culprits, culpritRow{Node: id, Number: 2_000_000_000, SwitchKey: text, Reason: reasonDependsOnEjects, Change: &changeRow{Number: 2_000_000_000, Node: id, SHA: hash, Flagged: true}})
	}
	for range MaxTrainFeatures + DefaultMaxExpand {
		rec.Contains = append(rec.Contains, hash)
	}
	for range DefaultMaxExpand {
		rec.ExpandMerges = append(rec.ExpandMerges, hash)
	}
	for range maxFailingChecks {
		rec.FailingChecks = append(rec.FailingChecks, strings.Repeat(textChar, maxCheckText))
	}
	for i := range maxTargetValues {
		key := fmt.Sprintf("%s%03d", text[:MaxProposalText-3], i)
		rec.Target[key], rec.Resolved[key], rec.ReplaceBase[key] = text, text, text
	}
	for range maxRecoveryDeps {
		rec.Dependencies = append(rec.Dependencies, depRow{Switch: text, When: text, Requires: text, Is: text})
	}
	for i := range MaxSuspects {
		rec.Changes = append(rec.Changes, changeRow{Number: 2_000_000_000 + i, Node: id, SHA: hash, Flagged: true})
	}
	for i := range maxFailingChecks {
		rec.SearchGates = append(rec.SearchGates, fmt.Sprintf("%064x", i))
	}
	for i := range MaxProbesLimit {
		// Every probe but the passing-bound one is bad and names all the search gates, the longest a probe's gates can be.
		p := probeRow{Train: train, Index: MaxSuspects, Verdict: verdictBad, Manifest: "sha256:" + hash, Gates: slices.Clone(rec.SearchGates)}
		switch i {
		case 0:
			// The one confirming probe a row may have.
			p.Role = probeConfirm
		case 1:
			// The one passing-bound probe a row may have: at Lo, and good, as an inverse requires.
			p.Role, p.Index, p.Verdict, p.Gates = probeConfirmLo, MaxSuspects-1, verdictGood, nil
		}
		for range MaxTrainFeatures {
			p.Switches = append(p.Switches, text)
		}
		rec.Probes = append(rec.Probes, p)
	}
	return rec
}

// GateDigestForTest lets the tests of package union_test compute the digest a probe records.
func GateDigestForTest(g contract.GateRef) string { return gateDigest(g) }

func forgeRepo(s string) forge.RepoID { return forge.RepoID(s) }

// TestRecoveryRow_FullRowFitsAPayload fills every list of the recovery row to its limit with the longest strings the
// checks admit, and asserts the row still fits a payload and decodes.
func TestRecoveryRow_FullRowFitsAPayload(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	rec := fullRecoveryRow("n", "k")
	// The other worst case: no inverse, and a bad passing-bound probe that carries every search gate.
	alt := fullRecoveryRow("n", "k")
	alt.Method, alt.Inverse, alt.InverseHistory = methodSourceRevision, nil, nil
	alt.Probes[1].Verdict = verdictBad
	alt.Probes[1].Gates = slices.Clone(alt.SearchGates)
	repo := strings.Repeat("r", 256)
	s := &Service{}
	for name, shape := range map[string]recoveryRow{"inverse": rec, "non-inverse": alt} {
		raw, err := json.Marshal(shape)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("a full %s recovery row is %d bytes of %d", name, len(raw), store.MaxPayloadBytes)
		if len(raw) >= store.MaxPayloadBytes {
			t.Fatalf("a full %s recovery row is %d bytes, over the %d limit", name, len(raw), store.MaxPayloadBytes)
		}
		row := store.Row{Kind: store.KindTrain, ID: recoveryRowID(forgeRepo(repo), 2_000_000_000), Repo: repo, SchemaVersion: 1, Payload: raw}
		if err = row.Validate(); err != nil {
			t.Errorf("a full %s recovery row does not validate: %v", name, err)
		}
		if _, err = s.decodeRecovery(heldRow{row: row, exists: true}, forgeRepo(repo), 2_000_000_000); err != nil {
			t.Fatalf("a full %s row does not decode: %v", name, err)
		}
	}
	// A row over any limit does not decode.
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	row := store.Row{Kind: store.KindTrain, ID: recoveryRowID(forgeRepo(repo), 2_000_000_000), Repo: repo, SchemaVersion: 1, Payload: raw}
	h := heldRow{row: row, exists: true}
	over := rec
	over.Changes = append(over.Changes, changeRow{Number: 1, SHA: "x"})
	if raw, err = json.Marshal(over); err != nil {
		t.Fatal(err)
	}
	h.row.Payload = raw
	if _, err = s.decodeRecovery(h, forgeRepo(repo), 2_000_000_000); err == nil {
		t.Error("a row with more changes than the limit decoded")
	}
}

// smallRow is a recovery row of the kind that decodes, with nothing in it.
func smallRow(kind string) recoveryRow {
	repo := forgeRepo("r")
	rec := recoveryRow{V: payloadVersion, ID: recoveryID(repo, 3), Failed: trainName(repo, 3), FailedSeq: 3, Kind: kind, Phase: phaseProbing}
	rec.normalize()
	return rec
}

func decodeRow(t *testing.T, rec recoveryRow) error {
	t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	repo := forgeRepo("r")
	h := heldRow{row: store.Row{Kind: store.KindTrain, ID: recoveryRowID(repo, 3), Repo: "r", SchemaVersion: 1, Payload: raw}, exists: true}
	_, err = (&Service{}).decodeRecovery(h, repo, 3)
	return err
}

// A recovery row that breaks what its kind relies on is corrupt, and decodes to nothing (REC-4).
func TestRecoveryRow_KindInvariantsAreChecked(t *testing.T) { // REC-4
	t.Parallel()
	change := &changeRow{Number: 1, Node: "I_1", SHA: strings.Repeat("a", 40)}
	feature := trainFeature{Node: "n1", Number: 1, RunID: "r1", SwitchKey: "k1"}
	good := map[string]func(*recoveryRow){
		"an empty unflagged row": func(r *recoveryRow) { *r = smallRow(recUnflagged) },
		"an empty switched row":  func(r *recoveryRow) { *r = smallRow(recSwitched) },
		"an unflagged row with its bounds in the changes": func(r *recoveryRow) {
			*r = smallRow(recUnflagged)
			r.Changes, r.Hi = []changeRow{*change}, 1
		},
		"a switched row with its bounds in the order": func(r *recoveryRow) {
			*r = smallRow(recSwitched)
			r.Features, r.Order, r.Hi, r.Method = []trainFeature{feature}, []string{"n1"}, 1, methodSwitchOff
		},
		"an inverse with its change": func(r *recoveryRow) {
			*r = smallRow(recUnflagged)
			r.Changes, r.Hi = []changeRow{*change}, 1
			r.SearchGates, r.Probes = []string{strings.Repeat("a", 64)}, []probeRow{badConfirmAtHi(1, 1), goodConfirmLo(0)}
			r.Phase, r.Culprits = phaseInverse, []culpritRow{{Number: 1, Node: "I_1", Reason: reasonCulprit, Change: change}}
		},
	}
	for name, mut := range good {
		t.Run("ok: "+name, func(t *testing.T) {
			t.Parallel()
			var rec recoveryRow
			mut(&rec)
			if err := decodeRow(t, rec); err != nil {
				t.Errorf("decode = %v", err)
			}
		})
	}
	bad := map[string]func(*recoveryRow){
		"an unflagged bound past the changes": func(r *recoveryRow) { *r = smallRow(recUnflagged); r.Hi = 1 },
		"a switched bound past the order":     func(r *recoveryRow) { *r = smallRow(recSwitched); r.Hi = 1 },
		"an ordered node that is no feature": func(r *recoveryRow) {
			*r = smallRow(recSwitched)
			r.Order, r.Hi = []string{"n9"}, 1
		},
		"an inverse phase on a switched row": func(r *recoveryRow) { *r = smallRow(recSwitched); r.Phase = phaseInverse },
		"an inverse phase with no culprit":   func(r *recoveryRow) { *r = smallRow(recUnflagged); r.Phase = phaseInverse },
		"an inverse phase whose culprit has no change": func(r *recoveryRow) {
			*r = smallRow(recUnflagged)
			r.Phase, r.Culprits = phaseInverse, []culpritRow{{Number: 1, Reason: reasonCulprit}}
		},
		"an inverse method on a switched row": func(r *recoveryRow) {
			*r = smallRow(recSwitched)
			r.Method, r.Culprits = methodInverse, []culpritRow{{Number: 1, Reason: reasonCulprit, Change: change}}
		},
		"a source-revision method with no culprit": func(r *recoveryRow) { *r = smallRow(recUnflagged); r.Method = methodSourceRevision },
		"a switch-off method on an unflagged row":  func(r *recoveryRow) { *r = smallRow(recUnflagged); r.Method = methodSwitchOff },
		"an inverse history that is empty of an attempt": func(r *recoveryRow) {
			*r = smallRow(recUnflagged)
			r.InverseHistory = []inverseAttempt{{Attempt: 0, State: string(InverseConflict)}}
		},
		"an inverse history over its limit": func(r *recoveryRow) {
			*r = smallRow(recUnflagged)
			for i := range MaxInverseAttempts + 1 {
				r.InverseHistory = append(r.InverseHistory, inverseAttempt{Attempt: i + 1, State: string(InverseConflict)})
			}
		},
	}
	for name, mut := range bad {
		t.Run("corrupt: "+name, func(t *testing.T) {
			t.Parallel()
			var rec recoveryRow
			mut(&rec)
			if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) {
				t.Errorf("decode = %v, want ErrCorrupt", err)
			}
		})
	}
}

// The inverse request of a recovery that names no change to undo is no request: the caller stops, it never dereferences
// a nil change (REC-3, REC-4).
func TestRecoveryRow_InverseRequestNeedsAChange(t *testing.T) { // REC-3, REC-4
	t.Parallel()
	r := &reread{s: &Service{}}
	for name, rec := range map[string]recoveryRow{
		"no culprit": smallRow(recUnflagged),
		"a culprit with no change": func() recoveryRow {
			x := smallRow(recUnflagged)
			x.Culprits = []culpritRow{{Number: 1, Reason: reasonCulprit}}
			return x
		}(),
	} {
		if _, ok := r.inverseRequest(&rec, 1); ok {
			t.Errorf("%s: a request was made", name)
		}
	}
}

// searchedRow is a switched recovery row with one feature, the search finished at Hi = 1, and a search probe at 0.
func searchedRow() recoveryRow {
	rec := smallRow(recSwitched)
	rec.Features = []trainFeature{{Node: "n1", Number: 1, RunID: "r1", SwitchKey: "k1"}}
	rec.Order, rec.Hi = []string{"n1"}, 1
	rec.SearchGates = []string{strings.Repeat("a", 64)}
	rec.Probes = []probeRow{{Train: trainName(forgeRepo("r"), 4), Index: 0, Verdict: verdictGood}}
	return rec
}

// badConfirmAtHi is a bad confirming probe that failed the one search gate the rows of these tests carry.
func badConfirmAtHi(seq, hi int) probeRow {
	p := confirmProbe(seq)
	p.Index = hi
	return p
}

func goodConfirmLo(lo int) probeRow {
	return probeRow{Train: trainName(forgeRepo("r"), 9), Index: lo, Verdict: verdictGood, Role: probeConfirmLo}
}

func confirmProbe(seq int) probeRow {
	return probeRow{Train: trainName(forgeRepo("r"), seq), Index: 1, Verdict: verdictBad, Role: probeConfirm, Gates: []string{strings.Repeat("a", 64)}}
}

func TestRecoveryRow_SearchGatesOverLimitIsCorrupt(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	rec := searchedRow()
	if err := decodeRow(t, rec); err != nil {
		t.Fatalf("a good row = %v", err)
	}
	rec.SearchGates = nil
	for i := range maxFailingChecks + 1 {
		rec.SearchGates = append(rec.SearchGates, fmt.Sprintf("%064x", i))
	}
	if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) {
		t.Errorf("decode = %v, want ErrCorrupt", err)
	}
}

func TestRecoveryRow_MalformedSearchGateIsCorrupt(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	for name, g := range map[string]string{
		"short":     strings.Repeat("a", 63),
		"long":      strings.Repeat("a", 65),
		"uppercase": strings.Repeat("A", 64),
		"not hex":   strings.Repeat("g", 64),
		"empty":     "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := searchedRow()
			rec.SearchGates = []string{g}
			if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) {
				t.Errorf("decode = %v, want ErrCorrupt", err)
			}
		})
	}
}

func TestRecoveryRow_UnknownProbeRoleIsCorrupt(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	rec := searchedRow()
	p := confirmProbe(5)
	p.Role = "oracle"
	rec.Probes = append(rec.Probes, p)
	if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) {
		t.Errorf("decode = %v, want ErrCorrupt", err)
	}
}

func TestRecoveryRow_SoloProbeOnUnflaggedRowIsCorrupt(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	change := changeRow{Number: 1, Node: "I_1", SHA: strings.Repeat("a", 40)}
	solo := probeRow{Train: trainName(forgeRepo("r"), 5), Index: 1, Verdict: verdictGood, Role: probeSolo}
	unflagged := smallRow(recUnflagged)
	unflagged.Changes, unflagged.Hi, unflagged.Probes = []changeRow{change}, 1, []probeRow{solo}
	if err := decodeRow(t, unflagged); !errors.Is(err, ErrCorrupt) {
		t.Errorf("an unflagged row with a solo probe = %v, want ErrCorrupt", err)
	}
	switched := searchedRow()
	switched.Probes = append(switched.Probes, solo)
	if err := decodeRow(t, switched); err != nil {
		t.Errorf("a switched row with a solo probe = %v", err)
	}
}

func TestRecoveryRow_ConfirmProbeOffHiIsCorrupt(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	rec := searchedRow()
	p := confirmProbe(5)
	p.Index = 0
	rec.Probes = append(rec.Probes, p)
	if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) {
		t.Errorf("a confirming probe off Hi = %v, want ErrCorrupt", err)
	}
	// A confirming probe while the search is not done.
	open := searchedRow()
	open.Features = append(open.Features, trainFeature{Node: "n2", Number: 2, RunID: "r2", SwitchKey: "k2"}, trainFeature{Node: "n3", Number: 3, RunID: "r3", SwitchKey: "k3"})
	open.Order, open.Hi = []string{"n1", "n2", "n3"}, 3
	p = confirmProbe(5)
	p.Index = 3
	open.Probes = append(open.Probes, p)
	if err := decodeRow(t, open); !errors.Is(err, ErrCorrupt) {
		t.Errorf("a confirming probe while Hi-Lo > 1 = %v, want ErrCorrupt", err)
	}
	ok := searchedRow()
	ok.Probes = append(ok.Probes, confirmProbe(5))
	if err := decodeRow(t, ok); err != nil {
		t.Errorf("a confirming probe at Hi = %v", err)
	}
}

func TestRecoveryRow_DuplicateConfirmProbeIsCorrupt(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	rec := searchedRow()
	rec.Probes = append(rec.Probes, confirmProbe(5), confirmProbe(6))
	if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) {
		t.Errorf("two confirming probes = %v, want ErrCorrupt", err)
	}
	rec = searchedRow()
	solo := probeRow{Index: 1, Verdict: verdictRefused, Role: probeSolo}
	rec.Probes = append(rec.Probes, solo, solo)
	if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) {
		t.Errorf("two solo probes = %v, want ErrCorrupt", err)
	}
}

func TestRecoveryRow_RefusedVerdictOnlyOnSolo(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	rec := searchedRow()
	rec.Probes = append(rec.Probes, probeRow{Index: 1, Verdict: verdictRefused, Role: probeSolo})
	if err := decodeRow(t, rec); err != nil {
		t.Errorf("a refused solo probe with no train = %v", err)
	}
	for name, p := range map[string]probeRow{
		"a search probe":                 {Train: trainName(forgeRepo("r"), 5), Index: 0, Verdict: verdictRefused},
		"a confirm probe":                {Train: trainName(forgeRepo("r"), 5), Index: 1, Verdict: verdictRefused, Role: probeConfirm},
		"a trainless bad":                {Index: 0, Verdict: verdictBad},
		"a refused solo with a train":    {Train: trainName(forgeRepo("r"), 5), Index: 1, Verdict: verdictRefused, Role: probeSolo},
		"a refused solo with a manifest": {Index: 1, Verdict: verdictRefused, Role: probeSolo, Manifest: "sha256:" + strings.Repeat("a", 64)},
	} {
		bad := searchedRow()
		bad.Probes = append(bad.Probes, p)
		if err := decodeRow(t, bad); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: decode = %v, want ErrCorrupt", name, err)
		}
	}
}

func TestRecoveryRow_CulpritWithEarlierOnlySwitched(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	change := &changeRow{Number: 1, Node: "I_1", SHA: strings.Repeat("a", 40)}
	switched := searchedRow()
	switched.Culprits = []culpritRow{{Node: "n1", Number: 1, SwitchKey: "k1", Reason: reasonCulpritWithEarlier}}
	if err := decodeRow(t, switched); err != nil {
		t.Errorf("a switched culprit with earlier = %v", err)
	}
	unflagged := smallRow(recUnflagged)
	unflagged.Culprits = []culpritRow{{Number: 1, Node: "I_1", Reason: reasonCulpritWithEarlier, Change: change}}
	if err := decodeRow(t, unflagged); !errors.Is(err, ErrCorrupt) {
		t.Errorf("an unflagged culprit with earlier = %v, want ErrCorrupt", err)
	}
}

func TestRecoveryRow_CulpritUnisolatedOnlySwitched(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	change := &changeRow{Number: 1, Node: "I_1", SHA: strings.Repeat("a", 40)}
	switched := searchedRow()
	switched.Culprits = []culpritRow{{Node: "n1", Number: 1, SwitchKey: "k1", Reason: reasonCulpritUnisolated}}
	if err := decodeRow(t, switched); err != nil {
		t.Errorf("a switched culprit unisolated = %v", err)
	}
	unflagged := smallRow(recUnflagged)
	unflagged.Culprits = []culpritRow{{Number: 1, Node: "I_1", Reason: reasonCulpritUnisolated, Change: change}}
	if err := decodeRow(t, unflagged); !errors.Is(err, ErrCorrupt) {
		t.Errorf("an unflagged culprit unisolated = %v, want ErrCorrupt", err)
	}
}

func TestRecoveryRow_PendingConfirmWithNoTrainRunningIsCorrupt(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	rec := searchedRow()
	p := confirmProbe(5)
	p.Verdict, p.Gates = verdictPending, nil
	rec.Probes = append(rec.Probes, p)
	if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) {
		t.Errorf("a pending confirming probe with no current train = %v, want ErrCorrupt", err)
	}
	rec.Current = p.Train
	if err := decodeRow(t, rec); err != nil {
		t.Errorf("a pending confirming probe that is the current train = %v", err)
	}
}

// TestGateDigest checks that a gate's digest is of its key alone, and that no two keys share one by moving a boundary
// between fields (SEC-11).
func TestGateDigest(t *testing.T) { // SEC-11
	t.Parallel()
	gate := func(producer, workflow, check, rev string) contract.GateRef {
		return contract.GateRef{ProducerID: producer, WorkflowID: contract.WorkflowID(workflow), WorkflowRevision: rev, CheckID: check}
	}
	base := gate("app-1", "wf/ci.yml", "unit", "r1")
	baseDigest := gateDigest(base)
	if !gateDigestText.MatchString(baseDigest) {
		t.Fatalf("digest %q is not 64 lowercase hex digits", baseDigest)
	}
	for name, g := range map[string]contract.GateRef{
		"a different producer only":      gate("app-2", "wf/ci.yml", "unit", "r1"),
		"a different workflow only":      gate("app-1", "wf/other.yml", "unit", "r1"),
		"a different check only":         gate("app-1", "wf/ci.yml", "e2e", "r1"),
		"a boundary moved, workflow-end": gate("app-1", "wf/ci.ymlu", "nit", "r1"),
		"a boundary moved, producer-end": gate("app-1w", "f/ci.yml", "unit", "r1"),
		"an empty producer":              gate("", "app-1wf/ci.yml", "unit", "r1"),
	} {
		if got := gateDigest(g); got == baseDigest || !gateDigestText.MatchString(got) {
			t.Errorf("%s: digest %q, want one that differs from %q", name, got, baseDigest)
		}
	}
	// The revision is no part of the key.
	if got := gateDigest(gate("app-1", "wf/ci.yml", "unit", "r2")); got != baseDigest {
		t.Errorf("a different revision changed the digest: %q != %q", got, baseDigest)
	}
	if got := gateDigest(gate("app-1", "wf/ci.yml", "unit", "r1")); got != baseDigest {
		t.Errorf("identical keys gave %q and %q", got, baseDigest)
	}
}

// Every reason a stop is made with is a reason a schedule row may carry: one that is missing makes the schedule decode as
// damaged.
func TestStopReasons_EveryReasonIsListed(t *testing.T) { // REC-4
	t.Parallel()
	for _, reason := range []string{
		reasonInconclusiveAllOff, reasonInconclusiveSwitchesOff, reasonProbeInconclusive, reasonProbeCap, reasonProbeRejected,
		reasonProbeArtifactMissing, reasonReplacementFailed, reasonReplacementArtifactMissing, reasonRecoveryTrainAborted,
		reasonDependencyCycle, reasonCulpritNotDisabled, reasonTargetTooLarge, reasonNoEligibleManifest, reasonChangesUnavailable,
		reasonTooManyChanges, reasonNoSuspectChange, reasonEligibleBaseFails, reasonUnattributedChange, reasonFlaggedChange,
		reasonChangesInconsistent, reasonInverseUnavailable, reasonInverseTimeout, reasonInverseConflictCap,
		reasonInverseVerifyFailed, reasonInverseClosed, reasonInverseUnverified, reasonTrainRowDamaged, reasonRecoveryRowDamaged,
		reasonScheduleRewound, reasonScheduleDamaged, reasonPolicyChanged, reasonFailureNotReproduced, reasonProbeUnrelatedFailure,
		reasonLoNotReproduced,
	} {
		if !stopReasonOK(reason) {
			t.Errorf("the stop reason %q is not in stopReasons", reason)
		}
	}
}

// A recovery row whose bystanders are not sorted distinct nodes is corrupt (REC-4).
func TestRecoveryRow_BystandersAreChecked(t *testing.T) { // REC-4
	t.Parallel()
	for name, by := range map[string][]string{
		"unsorted":  {"n2", "n1"},
		"duplicate": {"n1", "n1"},
		"blank":     {""},
		"space":     {"a b"},
	} {
		rec := smallRow(recSwitched)
		rec.Bystanders = by
		if err := decodeRow(t, rec); err == nil {
			t.Errorf("%s: a row with bystanders %q decoded", name, by)
		}
	}
	rec := smallRow(recSwitched)
	rec.Bystanders = []string{"n1", "n2"}
	if err := decodeRow(t, rec); err != nil {
		t.Errorf("sorted distinct bystanders: %v", err)
	}
}

// passBoundRow is an unflagged row at the end of its search with every probe the inverse path runs: a good probe at Lo, a
// bad one at Hi, the bad confirming probe at Hi and the good passing-bound probe at Lo. It decodes.
func passBoundRow() recoveryRow {
	rec := smallRow(recUnflagged)
	gate := strings.Repeat("a", 64)
	rec.Changes = []changeRow{{Number: 1, Node: "I_1", SHA: strings.Repeat("a", 40)}, {Number: 2, Node: "I_2", SHA: strings.Repeat("b", 40)}}
	rec.Lo, rec.Hi = 1, 2
	rec.SearchGates = []string{gate}
	train := func(n int) string { return trainName(forgeRepo("r"), n) }
	rec.Probes = []probeRow{
		{Train: train(4), Index: 1, Verdict: verdictGood},
		{Train: train(5), Index: 2, Verdict: verdictBad, Gates: []string{gate}},
		{Train: train(6), Index: 2, Verdict: verdictBad, Role: probeConfirm, Gates: []string{gate}},
		{Train: train(7), Index: 1, Verdict: verdictGood, Role: probeConfirmLo},
	}
	return rec
}

func TestRecoveryRow_PassBoundAndGatesInvariants(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	other := trainName(forgeRepo("r"), 99)
	const (
		confirm   = 2
		confirmLo = 3
	)
	tests := map[string]struct {
		edit func(*recoveryRow)
		want string
	}{
		"confirm-lo off Lo":                   {func(r *recoveryRow) { r.Probes[confirmLo].Index = 2 }, "passing-bound"},
		"confirm-lo with Hi-Lo of 0":          {func(r *recoveryRow) { r.Lo, r.Probes[confirmLo].Index = 2, 2 }, "passing-bound"},
		"confirm-lo with Hi-Lo of 2":          {func(r *recoveryRow) { r.Lo, r.Probes[0].Index, r.Probes[confirmLo].Index = 0, 0, 0 }, "final bound"},
		"confirm-lo on a switched row":        {switchedPassBound, "not unflagged"},
		"two confirm-lo":                      {func(r *recoveryRow) { r.Probes = append(r.Probes, r.Probes[confirmLo]) }, "twice"},
		"confirm-lo with no bad confirm":      {func(r *recoveryRow) { r.Probes = slices.Delete(r.Probes, confirm, confirm+1) }, "no bad confirming"},
		"confirm-lo with a good confirm":      {func(r *recoveryRow) { r.Probes[confirm].Verdict, r.Probes[confirm].Gates = verdictGood, nil }, "no bad confirming"},
		"pending confirm-lo, no current":      {func(r *recoveryRow) { r.Probes[confirmLo].Verdict = verdictPending }, "not the train running"},
		"pending confirm-lo, another current": {func(r *recoveryRow) { r.Probes[confirmLo].Verdict, r.Current = verdictPending, other }, "not the train running"},
		"pending confirm, no current":         {pendingConfirm(""), "not the train running"},
		"pending confirm, another current":    {pendingConfirm(other), "not the train running"},
		"gates on a good probe":               {func(r *recoveryRow) { r.Probes[0].Gates = []string{a} }, "probe gates"},
		"gates not in the search gates":       {func(r *recoveryRow) { r.Probes[1].Gates = []string{b} }, "probe gates"},
		"gates unsorted":                      {func(r *recoveryRow) { r.SearchGates, r.Probes[1].Gates = []string{a, b}, []string{b, a} }, "probe gates"},
		"gates duplicated":                    {func(r *recoveryRow) { r.Probes[1].Gates = []string{a, a} }, "probe gates"},
		"gates not 64 hex":                    {func(r *recoveryRow) { r.SearchGates, r.Probes[1].Gates = []string{"xyz"}, []string{"xyz"} }, "search gates"},
		"gates in capitals": {func(r *recoveryRow) {
			r.SearchGates, r.Probes[1].Gates = []string{strings.Repeat("A", 64)}, []string{strings.Repeat("A", 64)}
		}, "search gates"},
		"65 gates":                               {tooManyGates, "gates"},
		"a bad confirm with empty gates":         {func(r *recoveryRow) { r.Probes[confirm].Gates = nil }, "did not fail the gates"},
		"a bad confirm that shares no gate":      {nonOverlappingConfirm, "did not fail the gates"},
		"a bad confirm and a legacy bad search":  {func(r *recoveryRow) { r.Probes[1].Gates = nil }, "did not fail the gates"},
		"a confirm-lo with gates on a good pass": {func(r *recoveryRow) { r.Probes[confirmLo].Gates = []string{a} }, "probe gates"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := passBoundRow()
			tc.edit(&rec)
			err := decodeRow(t, rec)
			if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("decode = %v, want ErrCorrupt mentioning %q", err, tc.want)
			}
		})
	}
	t.Run("a row with every probe decodes", func(t *testing.T) {
		t.Parallel()
		if err := decodeRow(t, passBoundRow()); err != nil {
			t.Errorf("decode = %v", err)
		}
	})
	t.Run("a pending confirm-lo that is the train running decodes", func(t *testing.T) {
		t.Parallel()
		rec := passBoundRow()
		rec.Probes[confirmLo].Verdict, rec.Current = verdictPending, rec.Probes[confirmLo].Train
		if err := decodeRow(t, rec); err != nil {
			t.Errorf("decode = %v", err)
		}
	})
	t.Run("a bad confirm at the head matches the failed train's gates", func(t *testing.T) {
		t.Parallel()
		// Hi never moved: there is no bad search probe, and the failed train's search gates are the reference.
		rec := passBoundRow()
		rec.Probes = slices.Delete(rec.Probes, 1, 2)
		rec.Probes[1].Gates = []string{a}
		if err := decodeRow(t, rec); err != nil {
			t.Errorf("decode = %v", err)
		}
	})
}

func switchedPassBound(r *recoveryRow) {
	r.Kind = recSwitched
	r.Changes = nil
	r.Features = []trainFeature{{Node: "n1", Number: 1, RunID: "r1", SwitchKey: "k1"}, {Node: "n2", Number: 2, RunID: "r2", SwitchKey: "k2"}}
	r.Order = []string{"n1", "n2"}
}

func pendingConfirm(current string) func(*recoveryRow) {
	return func(r *recoveryRow) {
		r.Probes = slices.Delete(r.Probes, 3, 4)
		r.Probes[2].Verdict, r.Probes[2].Gates, r.Current = verdictPending, nil, current
	}
}

func tooManyGates(r *recoveryRow) {
	r.SearchGates = nil
	for i := range maxFailingChecks + 1 {
		r.SearchGates = append(r.SearchGates, fmt.Sprintf("%064x", i))
	}
	r.Probes[1].Gates = slices.Clone(r.SearchGates)
}

func nonOverlappingConfirm(r *recoveryRow) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	r.SearchGates = []string{a, b}
	r.Probes[1].Gates = []string{a}
	r.Probes[2].Gates = []string{b}
}

// An unflagged row at the inverse with no good passing-bound probe at Lo is corrupt: only intendInverse writes the
// inverse fields, and it runs after one (REC-2, P4).
func TestRecoveryRow_InverseWithoutConfirmedPassingBoundIsCorrupt(t *testing.T) { // REC-2, P4
	t.Parallel()
	change := changeRow{Number: 1, Node: "I_1", SHA: strings.Repeat("a", 40)}
	row := func(probes ...probeRow) recoveryRow {
		r := smallRow(recUnflagged)
		r.Changes, r.Hi, r.SearchGates = []changeRow{change}, 1, []string{strings.Repeat("a", 64)}
		r.Probes = append([]probeRow{badConfirmAtHi(1, 1)}, probes...)
		r.Phase, r.Culprits = phaseInverse, []culpritRow{{Number: 1, Node: "I_1", Reason: reasonCulprit, Change: &change}}
		r.Inverse = &inverseRow{Attempt: 1, State: string(InverseConflict), Unsubmitted: true}
		return r
	}
	lo := func(verdict string) probeRow {
		p := goodConfirmLo(0)
		p.Verdict = verdict
		if verdict == verdictBad {
			p.Gates = []string{strings.Repeat("a", 64)}
		}
		return p
	}
	if err := decodeRow(t, row(lo(verdictGood))); err != nil {
		t.Fatalf("a row with a good passing-bound probe = %v", err)
	}
	pending := lo(verdictPending)
	pendingRow := row(pending)
	pendingRow.Current = pending.Train
	for name, rec := range map[string]recoveryRow{
		"no passing-bound probe": row(),
		"a bad one":              row(lo(verdictBad)),
		"an inconclusive one":    row(lo(verdictInconclusive)),
		"a pending one":          pendingRow,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := decodeRow(t, rec); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "confirmed passing bound") {
				t.Errorf("decode = %v, want ErrCorrupt about the passing bound", err)
			}
		})
	}
	// Each of the three markers of the inverse (the inverse phase, the inverse method and an inverse record) is enough
	// on its own, so each is tried without the others, next to a good passing-bound probe that must decode: only the
	// missing probe is what refuses the row.
	plain := func() recoveryRow {
		r := smallRow(recUnflagged)
		r.Changes, r.Hi, r.SearchGates = []changeRow{change}, 1, []string{strings.Repeat("a", 64)}
		r.Probes = []probeRow{badConfirmAtHi(1, 1)}
		r.Culprits = []culpritRow{{Number: 1, Node: "I_1", Reason: reasonCulprit, Change: &change}}
		return r
	}
	markers := map[string]func(*recoveryRow){
		"the inverse phase alone": func(r *recoveryRow) { r.Phase = phaseInverse },
		"the replacing phase with an inverse record": func(r *recoveryRow) {
			r.Phase, r.Replacement = phaseReplacing, trainName(forgeRepo("r"), 4)
			r.Inverse = &inverseRow{Attempt: 1, State: string(InverseMerged)}
		},
		"the recovered phase with the inverse method": func(r *recoveryRow) { r.Phase, r.Method = phaseRecovered, methodInverse },
		"the stopped phase with the inverse method":   func(r *recoveryRow) { r.Phase, r.Method = phaseStopped, methodInverse },
	}
	for name, mark := range markers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			with := plain()
			mark(&with)
			with.Probes = append(with.Probes, goodConfirmLo(0))
			if err := decodeRow(t, with); err != nil {
				t.Fatalf("with a good passing-bound probe = %v", err)
			}
			without := plain()
			mark(&without)
			if err := decodeRow(t, without); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "confirmed passing bound") {
				t.Errorf("decode = %v, want ErrCorrupt about the passing bound", err)
			}
		})
	}
}
