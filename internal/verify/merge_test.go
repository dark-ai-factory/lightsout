// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/verify"
)

func TestVerify_MergedPullRequest_WithPass(t *testing.T) { // PIP-3
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		rec, ok, err := r.v.MergedPullRequest(t.Context(), r.repo, pr)
		if err != nil || !ok || rec.Commit != cand || rec.Head != m.HeadSHA || !rec.HadPass || rec.At.IsZero() {
			t.Fatalf("MergedPullRequest = %+v, %v, %v; want the merge with a pass", rec, ok, err)
		}
	})
}

func TestVerify_MergedPullRequest_WithoutPassOrRow(t *testing.T) { // PIP-3
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.tick()
		r.clock.Advance(time.Second)
		if _, ok, err := r.v.MergedPullRequest(t.Context(), r.repo, 999); err != nil || ok {
			t.Errorf("no row: ok=%v err=%v", ok, err)
		}
		r.tick(pr)
		if _, ok, err := r.v.MergedPullRequest(t.Context(), r.repo, pr); err != nil || ok {
			t.Errorf("a row that is not merged: ok=%v err=%v", ok, err)
		}
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		rec, ok, err := r.v.MergedPullRequest(t.Context(), r.repo, pr)
		if err != nil || !ok || rec.HadPass || rec.Commit != cand {
			t.Fatalf("MergedPullRequest = %+v, %v, %v; want the merge without a pass", rec, ok, err)
		}
	})
}

func TestVerify_MergedPullRequest_MalformedTime(t *testing.T) { // PIP-3
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr, cand := ready(t, r)
		r.ticks(3, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
			row, gerr := tx.Get(ctx, store.KindVerify, string(r.repo)+"/n"+strconv.Itoa(pr))
			if gerr != nil {
				return gerr
			}
			var raw map[string]any
			if uerr := json.Unmarshal(row.Payload, &raw); uerr != nil {
				return uerr
			}
			merged, _ := raw["merged"].(map[string]any)
			merged["at"] = "yesterday"
			if row.Payload, gerr = json.Marshal(raw); gerr != nil {
				return gerr
			}
			_, gerr = tx.Put(ctx, row, row.Version, row.CurrentRevision)
			return gerr
		})
		if err != nil {
			t.Fatal(err)
		}
		rec, ok, merr := r.v.MergedPullRequest(t.Context(), r.repo, pr)
		if merr == nil || ok || rec != (verify.MergeRecord{}) || strings.Contains(merr.Error(), "yesterday") {
			t.Errorf("MergedPullRequest = %+v, %v, %v; want a static error", rec, ok, merr)
		}
	})
}

func TestApplyRepo_WakesAcceptanceWithMerge(t *testing.T) { // PIP-3
	memOnly(t, func(t *testing.T, r *rig) {
		t.Helper()
		pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.tick() // the first repository pass: merges before it are baseline history
		r.clock.Advance(time.Second)
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		if err := r.fg.RecordMerge(t.Context(), r.repo, forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}); err != nil {
			t.Fatal(err)
		}
		key := loop.AcceptanceSubject(forgeName, r.repo, 12)
		if n := r.wanted(key); n != 0 {
			t.Fatalf("acceptance wanted %d before the merge was recorded", n)
		}
		// The repository pass records the merge and wakes in one transaction: run its function against a store that
		// has not committed it yet.
		fn, err := r.v.RereadRepo(t.Context(), r.repo)
		if err != nil {
			t.Fatal(err)
		}
		var wantedInTx int64
		var mergedInTx bool
		probe := func(ctx context.Context, tx store.Txn) error {
			if ferr := fn(ctx, tx); ferr != nil {
				return ferr
			}
			s, gerr := tx.GetSubject(ctx, key)
			if gerr != nil {
				return gerr
			}
			wantedInTx = s.Wanted
			row, gerr := tx.Get(ctx, store.KindVerify, string(r.repo)+"/n"+strconv.Itoa(pr))
			mergedInTx = gerr == nil && strings.Contains(string(row.Payload), `"merged"`)
			return nil
		}
		if err = r.run(probe, nil); err != nil {
			t.Fatal(err)
		}
		if wantedInTx == 0 || !mergedInTx {
			t.Fatalf("in the merge's transaction: acceptance wanted %d, merge recorded %v", wantedInTx, mergedInTx)
		}
		if n := r.wanted(key); n == 0 {
			t.Error("the acceptance subject was not woken")
		}
		// A merge that belongs to no feature wakes no acceptance.
		if n := r.wanted(loop.AcceptanceSubject(forgeName, r.repo, 99)); n != 0 {
			t.Errorf("an unrelated acceptance subject was woken %d times", n)
		}
	})
}

// mergedWithPass drives a pull request to a merge the factory had a pass for.
func mergedWithPass(t *testing.T, mk storeMaker) (r *rig, pr int, cand string) {
	t.Helper()
	r = newRig(t, mk)
	pr, cand = ready(t, r)
	r.ticks(3, pr)
	m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: r.headOf(pr), MergedCommit: cand, MergedBy: r.carol}
	if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
		t.Fatal(err)
	}
	r.tick(pr)
	return r, pr, cand
}

// seededRecord is a record of the pull request's candidate with a planted string in it.
func seededRecord(pr int, cand string) nonswitch.Record {
	return nonswitch.Record{
		Forge: forgeName, Repo: "acme/app", Change: "node-" + strconv.Itoa(pr), PR: pr, CandidateSHA: cand,
		Declaration: nonswitch.Declaration{Rationale: "SEEDED-RATIONALE", Change: "node-" + strconv.Itoa(pr), PR: pr},
		Generation:  1, Disposition: nonswitch.Pass,
	}
}

// seedNS writes the record row with the given payload fields and points the merged state at digest.
func seedNS(t *testing.T, r *rig, pr int, payload map[string]any, digest string) {
	t.Helper()
	err := r.st.Tx(t.Context(), func(ctx context.Context, tx store.Txn) error {
		if payload != nil {
			raw, merr := json.Marshal(payload)
			if merr != nil {
				return merr
			}
			cand, _ := payload["candidate"].(string)
			_, perr := tx.Put(ctx, store.Row{
				Kind: store.KindVerify, ID: string(r.repo) + "/n" + strconv.Itoa(pr) + "/ns", Repo: string(r.repo),
				CurrentRevision: cand, SchemaVersion: 1, Payload: raw,
			}, 0, "")
			if perr != nil {
				return perr
			}
		}
		row, gerr := tx.Get(ctx, store.KindVerify, string(r.repo)+"/n"+strconv.Itoa(pr))
		if gerr != nil {
			return gerr
		}
		var m map[string]any
		if uerr := json.Unmarshal(row.Payload, &m); uerr != nil {
			return uerr
		}
		merged, _ := m["merged"].(map[string]any)
		merged["nonswitch_record"] = digest
		if row.Payload, gerr = json.Marshal(m); gerr != nil {
			return gerr
		}
		_, gerr = tx.Put(ctx, row, row.Version, row.CurrentRevision)
		return gerr
	})
	if err != nil {
		t.Fatal(err)
	}
}

func nsPayloadOf(t *testing.T, pr int, cand, digest string, rec nonswitch.Record) map[string]any {
	t.Helper()
	enc, err := nonswitch.EncodeRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"v": 1, "pr": pr, "candidate": cand, "digest": digest, "record": json.RawMessage(enc)}
}

func TestVerify_MergedChange_ReturnsPersistedRecord(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, pr, cand := mergedWithPass(t, mk)
		rec := seededRecord(pr, cand)
		rec.Declaration.Callers = []string{"z", "a"} // unsorted: JSONB reorders keys, never lists
		seedNS(t, r, pr, nsPayloadOf(t, pr, cand, rec.Digest(), rec), rec.Digest())
		mc, ok, err := r.v.MergedChange(t.Context(), r.repo, pr)
		if err != nil || !ok || mc.Record == nil || mc.Commit != cand || !mc.HadPass || mc.Node == "" {
			t.Fatalf("MergedChange = %+v, %v, %v", mc, ok, err)
		}
		if mc.Record.Digest() != rec.Digest() || mc.Record.Declaration.Callers[0] != "z" {
			t.Errorf("the record read back is not the stored one: %+v", mc.Record)
		}
	})
}

func TestVerify_MergedChange_DamagedRecordRowFails(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		other := strings.Repeat("9", 40)
		tests := map[string]func(pr int, cand string, rec nonswitch.Record) (map[string]any, string){
			"digest mismatch": func(pr int, cand string, rec nonswitch.Record) (map[string]any, string) {
				return nsPayloadOf(t, pr, cand, rec.Digest(), rec), "sha256:" + strings.Repeat("0", 64)
			},
			"missing row": func(_ int, _ string, rec nonswitch.Record) (map[string]any, string) {
				return nil, rec.Digest()
			},
			"row of another candidate": func(pr int, _ string, rec nonswitch.Record) (map[string]any, string) {
				return nsPayloadOf(t, pr, other, rec.Digest(), rec), rec.Digest()
			},
			"record of another candidate": func(pr int, cand string, rec nonswitch.Record) (map[string]any, string) {
				rec.CandidateSHA = other
				return nsPayloadOf(t, pr, cand, rec.Digest(), rec), rec.Digest()
			},
			"record body changed under the recorded digest": func(pr int, cand string, rec nonswitch.Record) (map[string]any, string) {
				d := rec.Digest()
				rec.Declaration.Rationale = "ANOTHER-RATIONALE" // pr, candidate and digest stay as the merge records them
				if rec.Digest() == d {
					t.Fatal("the fixture's change does not move the digest")
				}
				return nsPayloadOf(t, pr, cand, d, rec), d
			},
			"garbage payload": func(_ int, _ string, rec nonswitch.Record) (map[string]any, string) {
				return map[string]any{"v": 1, "junk": "SEEDED-RATIONALE"}, rec.Digest()
			},
		}
		for name, mod := range tests {
			t.Run(name, func(t *testing.T) {
				r, pr, cand := mergedWithPass(t, mk)
				payload, digest := mod(pr, cand, seededRecord(pr, cand))
				seedNS(t, r, pr, payload, digest)
				mc, ok, err := r.v.MergedChange(t.Context(), r.repo, pr)
				if !errors.Is(err, verify.ErrNonswitchRecordDamaged) || ok || mc.Record != nil || mc.Commit != "" {
					t.Fatalf("MergedChange = %+v, %v, %v; want ErrNonswitchRecordDamaged", mc, ok, err)
				}
				if strings.Contains(err.Error(), "SEEDED") || strings.Contains(err.Error(), other) {
					t.Errorf("the error echoes the row: %v", err)
				}
			})
		}
	})
}

func TestVerify_MergedChange_WithoutRecordIsNil(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r, pr, cand := mergedWithPass(t, mk)
		mc, ok, err := r.v.MergedChange(t.Context(), r.repo, pr)
		if err != nil || !ok || mc.Record != nil || mc.Commit != cand || !mc.HadPass {
			t.Fatalf("MergedChange = %+v, %v, %v; want the merge with no record", mc, ok, err)
		}
		if _, ok, err = r.v.MergedChange(t.Context(), r.repo, 999); err != nil || ok {
			t.Errorf("no row: ok=%v err=%v", ok, err)
		}
	})
}

func TestVerify_MergedChange_MergeWithoutPassCopiesNoRecord(t *testing.T) { // PIP-9, SEC-11
	t.Parallel()
	forEachStore(t, func(t *testing.T, mk storeMaker) {
		t.Helper()
		r := newRig(t, mk)
		pr := r.addPR(r.alice, map[string]string{"svc/b/f.go": "package b\n"}, true)
		cand := r.queue(pr).Members[0].CandidateSHA
		r.tick()
		r.clock.Advance(time.Second)
		r.tick(pr)
		head, _ := r.fg.GetPullRequest(t.Context(), r.repo, pr)
		m := forge.ObservedMerge{Repo: r.repo, PR: pr, HeadSHA: head.HeadSHA, MergedCommit: cand, MergedBy: r.carol}
		if err := r.fg.RecordMerge(t.Context(), r.repo, m); err != nil {
			t.Fatal(err)
		}
		r.tick(pr)
		mc, ok, err := r.v.MergedChange(t.Context(), r.repo, pr)
		if err != nil || !ok || mc.HadPass || mc.Record != nil {
			t.Fatalf("MergedChange = %+v, %v, %v; want the merge without a pass or record", mc, ok, err)
		}
	})
}
