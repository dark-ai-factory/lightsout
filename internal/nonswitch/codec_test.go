// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package nonswitch

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/oracle"
)

// fullRecord returns a record with every field set, unsorted lists and nil slices where the type allows.
func fullRecord(t *testing.T) Record {
	t.Helper()
	e := newEnv(t)
	e.gap(contract.ObservableReads)
	e.in.Declaration.Migration = &Migration{ID: "orders.v2", Phase: PhaseContract}
	e.in.ExpandOf = &ExpandKey{Change: "change-5", PR: 5}
	e.rehistory(t)
	e.in.Expand = expandEvidence(t)
	assign(e, "train-2")
	d := e.eval()
	wantDisp(t, d, Pass)
	r := *d.Record
	r.Gates = append(r.Gates, GateResult{Gate: contract.GateRef{CheckID: "z"}, Disposition: Pass, RunID: "9"})
	r.Gates[0], r.Gates[len(r.Gates)-1] = r.Gates[len(r.Gates)-1], r.Gates[0] // unsorted
	r.Isolation = &IsolationEvidence{HeadSHA: headSHA, DeclarationDigest: "sha256:x", Attester: "a", Isolated: true}
	r.DetectionRan = true
	r.Oracles[0].Reason = oracle.Reason("")
	return r
}

func TestRecordCodec_RoundTripIsFaithful(t *testing.T) { // PIP-9, NFR-4
	t.Parallel()
	r := fullRecord(t)
	if len(r.Coverage.Gaps) == 0 {
		t.Fatal("the fixture has no coverage gaps")
	}
	for name, rec := range map[string]Record{"full": r, "zero": {}} {
		b, err := EncodeRecord(rec)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeRecord(b)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if diff := cmp.Diff(rec, got, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("%s: round trip mismatch (-want +got):\n%s", name, diff)
		}
		if got.Digest() != rec.Digest() {
			t.Errorf("%s: digest changed by the round trip", name)
		}
	}
	// Key order is irrelevant: a JSONB column reorders keys.
	b, _ := EncodeRecord(r)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	b2, err := json.Marshal(m) // Go sorts map keys
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeRecord(b2)
	if err != nil || got.Digest() != r.Digest() {
		t.Errorf("reordered keys: err = %v", err)
	}
}

func TestRecordCodec_DecodedExpandRecordPassesCheckExpand(t *testing.T) { // PIP-9, NFR-4
	t.Parallel()
	ex := newEnv(t)
	ex.in.Change = "change-5"
	ex.in.Target.PR, ex.in.Gate.PR, ex.in.Oracle.PR = 5, 5, 5
	d := ex.in.Declaration
	d.Change, d.PR = "change-5", 5
	d.Callers = []string{"svc-z", "svc-a", "svc-m"}
	d.RolloutOrder = []string{"svc-z", "svc-m", "svc-a"}
	d.Paths = []string{"go.mod", "db/migrations/**"}
	d.Effects = []string{"writes keep working", "orders gains a nullable column"}
	d.Migration = &Migration{ID: "orders.v2", Phase: PhaseExpand}
	ex.rehistory(t)
	dec := ex.eval()
	wantDisp(t, dec, Pass)
	if err := dec.Record.CheckExpand(); err != nil {
		t.Fatal(err)
	}
	b, err := EncodeRecord(*dec.Record)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeRecord(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := got.CheckExpand(); err != nil {
		t.Errorf("decoded record: %v", err)
	}
	if !cmp.Equal(got.Declaration.Callers, d.Callers) {
		t.Errorf("callers were reordered: %v", got.Declaration.Callers)
	}
}

func TestRecordCodec_RejectsUnknownAndTrailing(t *testing.T) { // PIP-9, NFR-4
	t.Parallel()
	r := fullRecord(t)
	r.Declaration.Rationale = "PLANTED-RATIONALE"
	good, err := EncodeRecord(r)
	if err != nil {
		t.Fatal(err)
	}
	s := string(good)
	tests := map[string]string{
		"unknown field":  strings.Replace(s, `{"forge"`, `{"extra":"PLANTED-RATIONALE","forge"`, 1),
		"trailing data":  s + ` {}`,
		"trailing junk":  s + `x`,
		"two objects":    s + s,
		"wrong type":     strings.Replace(s, `"pr":7`, `"pr":"PLANTED-RATIONALE"`, 1),
		"not an object":  `["PLANTED-RATIONALE"]`,
		"null":           `null`,
		"empty":          ``,
		"truncated":      s[:len(s)/2],
		"duplicate key":  strings.Replace(s, `"pr":7`, `"pr":7,"pr":9`, 1),
		"cased key":      strings.Replace(s, `"pr":7`, `"PR":9`, 1),
		"nested unknown": strings.Replace(s, `"gate":{`, `"gate":{"x":1,`, 1),
	}
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := DecodeRecord([]byte(in))
			if !errors.Is(err, ErrBadRecord) {
				t.Fatalf("err = %v, want ErrBadRecord", err)
			}
			if strings.Contains(err.Error(), "PLANTED") {
				t.Errorf("error echoes record text: %v", err)
			}
		})
	}
}

func TestRecordDigest_Golden(t *testing.T) { // PIP-9, NFR-4
	t.Parallel()
	r := Record{
		Forge: "github", Repo: testRepo, Change: "change-7", PR: 7, HeadSHA: headSHA, BaselineSHA: baseSHA,
		CandidateSHA: candSHA, PolicyRevision: "pol-1", InstallRevision: "inst-1", Issue: 12, Generation: 1,
		Disposition: Pass, Declaration: *newDecl(), ContractTrain: "train-2", ContractSeq: 2,
		Expand: &ExpandRef{Change: "change-5", PR: 5, Seq: 1, MergeSHA: mergeSHA, Train: "train-1", Qualification: qualSum, RecordDigest: "sha256:r"},
	}
	// Changing this digest changes every stored record's identity: it is a stored-data migration, not a test edit.
	const want = "sha256:57e8f3b832b0f61ab9ed8ad3eec4edf1639d86d52977fba96719f53fe6173771"
	if got := r.Digest(); got != want {
		t.Errorf("Digest = %s, want %s", got, want)
	}
}
