// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// fullRecoveryRow fills every list of the recovery row to its limit with the longest strings the checks admit.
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
		rec.SearchGates = append(rec.SearchGates, strings.Repeat(fmt.Sprintf("%x", i%16), 64))
	}
	for i := range MaxProbesLimit {
		p := probeRow{Train: train, Index: MaxSuspects, Verdict: verdictInconclusive, Manifest: "sha256:" + hash}
		if i == 0 {
			// The one confirming probe a row may have.
			p.Role = probeConfirm
		}
		for range MaxTrainFeatures {
			p.Switches = append(p.Switches, text)
		}
		rec.Probes = append(rec.Probes, p)
	}
	return rec
}

func forgeRepo(s string) forge.RepoID { return forge.RepoID(s) }

// TestRecoveryRow_FullRowFitsAPayload fills every list of the recovery row to its limit with the longest strings the
// checks admit, and asserts the row still fits a payload and decodes.
func TestRecoveryRow_FullRowFitsAPayload(t *testing.T) { // REC-1, REC-2
	t.Parallel()
	rec := fullRecoveryRow("n", "k")
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("a full recovery row is %d bytes of %d", len(raw), store.MaxPayloadBytes)
	if len(raw) >= store.MaxPayloadBytes {
		t.Fatalf("a full recovery row is %d bytes, over the %d limit", len(raw), store.MaxPayloadBytes)
	}
	repo := strings.Repeat("r", 256)
	row := store.Row{Kind: store.KindTrain, ID: recoveryRowID(forgeRepo(repo), 2_000_000_000), Repo: repo, SchemaVersion: 1, Payload: raw}
	if err = row.Validate(); err != nil {
		t.Errorf("a full recovery row does not validate: %v", err)
	}
	// It decodes, and a row over any limit does not.
	s := &Service{}
	h := heldRow{row: row, exists: true}
	if _, err = s.decodeRecovery(h, forgeRepo(repo), 2_000_000_000); err != nil {
		t.Fatalf("a full row does not decode: %v", err)
	}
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

func confirmProbe(seq int) probeRow {
	return probeRow{Train: trainName(forgeRepo("r"), seq), Index: 1, Verdict: verdictBad, Role: probeConfirm}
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
	p.Verdict = verdictPending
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
