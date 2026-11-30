// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/nonswitch"
	"github.com/elliott-davis/lightsout/internal/store"
)

// ErrNonswitchRecordDamaged means the stored non-switchable record of a pull request is missing or is not the one its
// digest names. It is final: the factory does not rebuild a record it did not store at the intent. Its text never
// echoes the row (SEC-1).
var ErrNonswitchRecordDamaged = errors.New("verify: the stored non-switchable record is missing or damaged")

// nsRowID is the ID of a pull request's non-switchable record row: "<repo>/n<pr>/ns". It cannot collide with another
// verify row whatever the repository ID holds: a pull request row ends in digits, a repository row in "/repo", and two
// record rows are equal only when both the repository and the number are.
//
// There is one record row per pull request, overwritten at each intent. A new intent ejects every other intent or
// published candidate of the pull request first, and a merge copies a candidate's digest only when that candidate is
// an intent, a published pass or an ejected pass (see recordMerge). A merge of an ejected pass whose row a later
// intent overwrote fails the digest check in readNonswitchRecord (ErrNonswitchRecordDamaged, final in union); it
// never yields another candidate's record. The stale-success window, in which an ejected candidate's success still
// merges, is #152.
func nsRowID(repo forge.RepoID, pr int) string { return prRowID(repo, pr) + "/ns" }

// nsPayload is the payload of a record row. Record is nonswitch.EncodeRecord's output: it is decoded strictly (JSON
// v2: unknown, duplicate and differently cased members and trailing data are rejected) and checked against Digest, never compared as bytes, because a JSONB column reorders keys.
type nsPayload struct {
	V         int             `json:"v"`
	PR        int             `json:"pr"`
	Candidate string          `json:"candidate"`
	Digest    string          `json:"digest"`
	Record    json.RawMessage `json:"record"`
}

// encodeNonswitchRow builds the payload of the record row of a candidate. Callers run [store.ValidatePayload] on it.
func encodeNonswitchRow(pr int, candidate string, rec *nonswitch.Record) (json.RawMessage, error) {
	raw, err := nonswitch.EncodeRecord(*rec)
	if err != nil {
		return nil, fmt.Errorf("encode the non-switchable record: %w", err)
	}
	b, err := json.Marshal(nsPayload{V: payloadVersion, PR: pr, Candidate: candidate, Digest: rec.Digest(), Record: raw})
	if err != nil {
		return nil, fmt.Errorf("encode the non-switchable record row: %w", err)
	}
	return b, nil
}

// storableNonswitchRow is the row payload of a record, checked the way the store will check it, so a record the store
// would refuse is found before the intent is made (NFR-4).
func storableNonswitchRow(pr int, candidate string, rec *nonswitch.Record) (json.RawMessage, error) {
	row, err := encodeNonswitchRow(pr, candidate, rec)
	if err != nil {
		return nil, err
	}
	if err = store.ValidatePayload(row); err != nil {
		return nil, fmt.Errorf("the non-switchable record row: %w", err)
	}
	return row, nil
}

// putNonswitchRecord writes the record row, creating it or overwriting it at the version read.
func putNonswitchRecord(ctx context.Context, tx store.Txn, repo forge.RepoID, pr int, candidate string, payload json.RawMessage) error {
	id := nsRowID(repo, pr)
	cur, err := tx.Get(ctx, store.KindVerify, id)
	var version store.Version
	var rev string
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return fmt.Errorf("get non-switchable record row: %w", err)
	default:
		version, rev = cur.Version, cur.CurrentRevision
	}
	row := store.Row{
		Kind: store.KindVerify, ID: id, Repo: string(repo), CurrentRevision: validHead(candidate),
		SchemaVersion: payloadVersion, Payload: payload,
	}
	if _, err = tx.Put(ctx, row, version, rev); err != nil {
		return fmt.Errorf("put non-switchable record row: %w", err)
	}
	return nil
}

// decodeStrictNS decodes a record row strictly with encoding/json/v2. Verify's shared decodeStrict is for other rows
// and is unchanged.
func decodeStrictNS(data []byte, v any) error {
	return jsonv2.Unmarshal(data, v, jsonv2.RejectUnknownMembers(true))
}

// readNonswitchRecord reads the stored record of candidate and checks it is the one digest names, for the pull
// request and candidate asked for. Anything else is [ErrNonswitchRecordDamaged], with fixed text.
func readNonswitchRecord(ctx context.Context, tx store.Txn, repo forge.RepoID, pr int, candidate, digest string) (nonswitch.Record, error) {
	row, err := tx.Get(ctx, store.KindVerify, nsRowID(repo, pr))
	if errors.Is(err, store.ErrNotFound) {
		return nonswitch.Record{}, ErrNonswitchRecordDamaged
	}
	if err != nil {
		return nonswitch.Record{}, fmt.Errorf("get non-switchable record row: %w", err)
	}
	var p nsPayload
	if row.SchemaVersion != payloadVersion || decodeStrictNS(row.Payload, &p) != nil {
		return nonswitch.Record{}, ErrNonswitchRecordDamaged
	}
	if p.V != payloadVersion || p.PR != pr || p.Candidate != candidate || p.Digest != digest || digest == "" {
		return nonswitch.Record{}, ErrNonswitchRecordDamaged
	}
	rec, err := nonswitch.DecodeRecord(p.Record)
	if err != nil || rec.Digest() != digest || rec.PR != pr || rec.CandidateSHA != candidate {
		return nonswitch.Record{}, ErrNonswitchRecordDamaged
	}
	return rec, nil
}
