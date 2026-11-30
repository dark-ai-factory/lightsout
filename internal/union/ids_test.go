// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// runrecordTrain is runrecord's trainPattern: a train ID the cost ledger accepts.
var runrecordTrain = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func printable(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func TestIDs_FitLimitsForLongRepo(t *testing.T) {
	t.Parallel()
	repos := []forge.RepoID{"R_kgDO1", forge.RepoID(strings.Repeat("r", 256)), forge.RepoID(strings.Repeat("é", 128))}
	for _, repo := range repos {
		ids := []string{
			scheduleRowID(repo), trainRowID(repo, 1), trainRowID(repo, 2_000_000_000),
			manifestRowID(repo, "sha256:"+strings.Repeat("a", 64)), qualRowID(repo, "sha256:"+strings.Repeat("a", 64)),
			featureRowID(repo, strings.Repeat("n", maxID)), recoveryRowID(repo, 2_000_000_000), recoveryID(repo, 2_000_000_000),
			expandRowID(repo, strings.Repeat("a", 64)), assignRowID(repo, strings.Repeat("c", maxID)),
		}
		for _, id := range ids {
			if len(id) > store.MaxKeyBytes || !printable(id) {
				t.Errorf("row ID %q is %d bytes or not printable", id, len(id))
			}
		}
		train := trainName(repo, 2_000_000_000)
		if !runrecordTrain.MatchString(train) {
			t.Errorf("train ID %q does not match the cost ledger's pattern", train)
		}
		if seq, ok := seqOf(repo, train); !ok || seq != 2_000_000_000 {
			t.Errorf("seqOf(%q) = %d, %v", train, seq, ok)
		}
		// A row is storable for the longest repository.
		row := store.Row{Kind: store.KindTrain, ID: scheduleRowID(repo), Repo: string(repo), SchemaVersion: 1, Payload: json.RawMessage(`{}`)}
		if err := row.Validate(); err != nil && len(repo) <= store.MaxKeyBytes && printable(string(repo)) {
			t.Errorf("a row of repo %q does not validate: %v", repo, err)
		}
	}
	// Ten digits would overflow a sequence; a train of another repository, or one with a sign or zero, is not parsed.
	for _, bad := range []string{"", "t:x:1", trainName("other", 1), trainName("R_kgDO1", 0)[:len(trainName("R_kgDO1", 0))-1] + "-1", trainName("R_kgDO1", 1) + "0x", trainName("R_kgDO1", 1) + " "} {
		if _, ok := seqOf("R_kgDO1", bad); ok {
			t.Errorf("seqOf(%q) parsed", bad)
		}
	}
	if k := jobKey("", trainName("R_kgDO1", 1), "sha256:"+strings.Repeat("b", 64), contract.GateRef{CheckID: "x"}, 3); len(k) > store.MaxKeyBytes || !strings.HasPrefix(k, "union:t:") || !strings.HasSuffix(k, ":3") {
		t.Errorf("job key %q", k)
	}
}

func TestJobKey_DistinguishesGateFields(t *testing.T) {
	t.Parallel()
	base := contract.GateRef{ProducerID: "p", WorkflowID: "w", WorkflowRevision: strings.Repeat("a", 40), CheckID: "c"}
	seen := map[string]string{}
	for name, g := range map[string]contract.GateRef{
		"base":     base,
		"producer": {ProducerID: "q", WorkflowID: "w", WorkflowRevision: base.WorkflowRevision, CheckID: "c"},
		"workflow": {ProducerID: "p", WorkflowID: "x", WorkflowRevision: base.WorkflowRevision, CheckID: "c"},
		"revision": {ProducerID: "p", WorkflowID: "w", WorkflowRevision: strings.Repeat("b", 40), CheckID: "c"},
		"check":    {ProducerID: "p", WorkflowID: "w", WorkflowRevision: base.WorkflowRevision, CheckID: "d"},
		"shifted":  {ProducerID: "pw", WorkflowID: "", WorkflowRevision: base.WorkflowRevision, CheckID: "c"},
	} {
		k := jobKey("", "t:x:1", "sha256:m", g, 1)
		if prev, dup := seen[k]; dup {
			t.Errorf("%s and %s share the key %s", name, prev, k)
		}
		seen[k] = name
	}
	if jobKey("", "t:x:1", "sha256:m", base, 1) == jobKey("", "t:x:1", "sha256:m", base, 2) || jobKey("", "t:x:1", "sha256:m", base, 1) == jobKey("", "t:x:2", "sha256:m", base, 1) {
		t.Error("attempt or train does not change the key")
	}
}

// TestScheduleRow_FullRowFitsAPayload fills every list of the schedule row to its limit with the longest strings
// the checks admit, and asserts the row still fits a payload. This is the byte budget of the row.
func TestScheduleRow_FullRowFitsAPayload(t *testing.T) {
	t.Parallel()
	checkFullScheduleRow(t, "n", "k")
}

// TestScheduleRow_FullRowOfWorstAdmissibleCharactersFitsAPayload does the same with the admissible character that
// encodes to the most bytes: the charset of ids and proposals is chosen so that none of them escapes.
func TestScheduleRow_FullRowOfWorstAdmissibleCharactersFitsAPayload(t *testing.T) {
	t.Parallel()
	worstID, worstText := "", ""
	for c := byte(0x20); c <= 0x7e; c++ {
		raw, err := json.Marshal(string([]byte{c}))
		if err != nil {
			t.Fatal(err)
		}
		if c != ' ' && jsonPlain(c) && (worstID == "" || len(raw) > len(mustJSON(t, worstID))) {
			worstID = string([]byte{c})
		}
		if jsonPlain(c) && (worstText == "" || len(raw) > len(mustJSON(t, worstText))) {
			worstText = string([]byte{c})
		}
	}
	if len(mustJSON(t, worstID)) != 3 || len(mustJSON(t, worstText)) != 3 {
		t.Fatalf("an admissible character %q or %q encodes to more than itself", worstID, worstText)
	}
	for _, c := range []byte{'<', '>', '&', '"', '\\', '\n', 0x7f} {
		if validID(string([]byte{c})) || validText(string([]byte{c})) {
			t.Errorf("%q is admitted but JSON escapes it", c)
		}
	}
	checkFullScheduleRow(t, worstID, worstText)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// checkFullScheduleRow fills every list of the schedule row to its limit with the longest strings the checks admit,
// built from idChar and textChar, and asserts the row still fits a payload.
func checkFullScheduleRow(t *testing.T, idChar, textChar string) {
	t.Helper()
	id := strings.Repeat(idChar, maxID)
	text := strings.Repeat(textChar, MaxProposalText)
	hash := strings.Repeat("f", 64)
	train := trainName(forge.RepoID(strings.Repeat("r", 256)), 2_000_000_000)
	now := time.Date(2026, 11, 21, 12, 0, 0, 123456789, time.UTC)
	row := scheduleRow{
		V: payloadVersion, Repo: strings.Repeat("r", 256), Seq: 2_000_000_000, Current: train, LastSlot: now, After: now,
		LastRun:   &lastRun{Train: train, Started: now, Finished: now},
		LastAbort: &lastAbort{Fingerprint: hash, Train: train, At: now}, PendingFull: true, FullEpoch: 2_000_000_000,
		Recovery: recoveryID(forge.RepoID(strings.Repeat("r", 256)), 2_000_000_000), Epoch: strings.Repeat("f", 32),
		Stop: &lineStop{
			Train: train, Recovery: recoveryID(forge.RepoID(strings.Repeat("r", 256)), 2_000_000_000), Reason: reasonRecoveryRowDamaged, Since: now,
			Candidate: candidateRow{SHA: hash, Artifact: "sha256:" + hash}, Policy: policyRow{Revision: hash, InstallRevision: hash},
			LastEligible: "sha256:" + hash, Paged: true,
			Resumed: &resumeInputs{Candidate: candidateRow{SHA: hash, Artifact: "sha256:" + hash}, Policy: policyRow{Revision: hash, InstallRevision: hash}},
		},
		LastEligible: &eligible{
			Train: train, Seq: 2_000_000_000, Candidate: candidateRow{SHA: hash, Artifact: "sha256:" + hash},
			Policy: policyRow{Revision: hash, InstallRevision: hash}, Exact: "sha256:" + hash,
		},
	}
	for range maxFailingChecks {
		row.Stop.FailingChecks = append(row.Stop.FailingChecks, strings.Repeat(textChar, maxCheckText))
	}
	for range MaxOwed {
		row.Owed = append(row.Owed, recoveryID(forge.RepoID(strings.Repeat("r", 256)), 2_000_000_000))
	}
	for i := range DefaultMaxPending {
		row.Pending = append(row.Pending, pendingEntry{Node: id, Number: 2_000_000_000 + i, RunID: id, Train: train, AcceptedAt: now, Finished: 2_000_000_000})
	}
	for range DefaultMaxProposals {
		p := proposalEntry{Ref: strings.Repeat("p", 64), Values: map[string]string{}, QueuedAt: now}
		for i := range MaxProposalMembers {
			p.Members = append(p.Members, memberRef{Node: id, Number: 2_000_000_000 + i})
		}
		for i := range MaxProposalValues {
			p.Values[fmt.Sprintf("%s%03d", text[:MaxProposalText-3], i)] = text
		}
		for range MaxProposalDeps {
			p.Dependencies = append(p.Dependencies, depRow{Switch: text, When: text, Requires: text, Is: text})
		}
		row.Proposals = append(row.Proposals, p)
	}
	for range DefaultMaxExpand {
		row.ExpandPending = append(row.ExpandPending, expandEntry{Change: id, ExpandMerge: hash})
	}
	for range MaxResolvedExpand {
		row.ExpandPending = append(row.ExpandPending, expandEntry{Change: id, ExpandMerge: hash, Train: train, Manifest: "sha256:" + hash})
	}
	for i := range MaxFinished {
		f := finishedEntry{ID: train, Seq: 2_000_000_000 + i, Candidate: hash, Verdict: stateQualified, Exact: "sha256:" + hash, Kind: kindReplacement}
		for k := range MaxTrainFeatures {
			f.Features = append(f.Features, id)
			f.Qualified = append(f.Qualified, k)
		}
		row.Finished = append(row.Finished, f)
	}
	for range MaxAssignments {
		row.ContractAssignments = append(row.ContractAssignments, assignment{Change: id, ExpandMerge: hash, ExpandTrain: train, Train: train})
	}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("a full schedule row is %d bytes of %d", len(raw), store.MaxPayloadBytes)
	if len(raw) >= store.MaxPayloadBytes {
		t.Fatalf("a full schedule row is %d bytes, over the %d limit", len(raw), store.MaxPayloadBytes)
	}
	r := store.Row{Kind: store.KindTrain, ID: scheduleRowID("r"), Repo: "r", SchemaVersion: 1, Payload: raw}
	if err = r.Validate(); err != nil {
		t.Errorf("a full schedule row does not validate: %v", err)
	}
}

func TestRecoveryIDs_ParseOnlyTheirOwn(t *testing.T) { // REC-4
	t.Parallel()
	repo := forge.RepoID("R_kgDO1")
	if seq, ok := recoverySeqOf(repo, recoveryID(repo, 7)); !ok || seq != 7 {
		t.Errorf("recoverySeqOf = %d, %v", seq, ok)
	}
	for _, bad := range []string{"", "r:x:1", recoveryID("other", 7), recoveryID(repo, 7) + "x", recoveryID(repo, 7) + " ", "r:" + repoHex(repo) + ":0", "r:" + repoHex(repo) + ":-1", "r:" + repoHex(repo) + ":01", trainName(repo, 7)} {
		if _, ok := recoverySeqOf(repo, bad); ok {
			t.Errorf("recoverySeqOf(%q) parsed", bad)
		}
	}
}

func TestJobKey_EpochOnlyForEpochTrains(t *testing.T) { // REC-4
	t.Parallel()
	g := contract.GateRef{ProducerID: "p", WorkflowID: "w", WorkflowRevision: strings.Repeat("a", 40), CheckID: "c"}
	old := jobKey("", "t:x:1", "sha256:m", g, 1)
	epoch := strings.Repeat("e", 32)
	got := jobKey(epoch, "t:x:1", "sha256:m", g, 1)
	if !strings.HasPrefix(old, "union:t:x:1:") || !strings.HasPrefix(got, "union:"+epoch+":t:x:1:") || strings.TrimPrefix(got, "union:"+epoch+":") != strings.TrimPrefix(old, "union:") {
		t.Errorf("keys: %q, %q", old, got)
	}
	tr := &trainRow{ID: "t:x:1"}
	if tr.markerID() != "t:x:1" {
		t.Errorf("an epoch-less train's marker is %q", tr.markerID())
	}
	tr.Epoch = epoch
	if tr.markerID() != "t:x:1@"+epoch {
		t.Errorf("an epoch train's marker is %q", tr.markerID())
	}
}
