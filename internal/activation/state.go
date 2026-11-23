// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package activation

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/store"
)

const (
	// domainPlan and domainArea separate the plan digest and the area revisions from every other digest.
	domainPlan = "lightsout/contract-activation/v1"
	domainArea = "lightsout/contract-activation-area/v1"

	// changeType is the type of the change rows this package owns. A change row of any other type is a product
	// change (CON-6).
	changeType = "protected-proposal"

	// maxAreas bounds the owner areas of one plan. It equals the largest batch authz authorizes at once.
	maxAreas = authz.MaxBatch

	// maxPendingPerArea bounds the approval comments kept as evidence for one area, so a full area refuses only
	// itself. A principal holds at most one entry per area, so the bound also limits distinct principals.
	maxPendingPerArea = 8

	// maxUsed bounds the comment IDs a proposal remembers as consumed by committed approvals.
	maxUsed = 512

	// maxChecked and maxRegistry bound the audit evidence kept on the change row.
	maxChecked  = 256
	maxRegistry = 256

	payloadVersion = 1
)

// Proposal states.
const (
	stateCollecting = "collecting"
	stateApproved   = "approved"
	stateActivated  = "activated"
)

// fileDigest names a file by path and the SHA-256 of its raw bytes.
type fileDigest struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// policyState is the payload of the repo row, the active policy pointer. CurrentRevision is the active revision.
type policyState struct {
	Generation      int          `json:"generation"`
	TrustDigest     string       `json:"trust_digest"`
	InstallRevision string       `json:"install_revision"`
	Contracts       []fileDigest `json:"contracts"`
	Codeowners      *fileDigest  `json:"codeowners,omitempty"`
	Change          string       `json:"change"`
}

type areaState struct {
	Key      string   `json:"key"`
	Paths    []string `json:"paths"`
	Revision string   `json:"revision"`
}

type pendingState struct {
	Comment string `json:"comment"`
	Area    string `json:"area"`
	// Principal is the forge and ID of the commenter. A principal keeps at most one pending entry per area.
	Principal string `json:"principal"`
}

// mergeIntent is what Approve approved and what Observe adopts. Generation, TrustDigest and InstallRevision bind the
// approval to the active state it was planned under, so an approval can never activate on top of another policy.
type mergeIntent struct {
	Head            string `json:"head"`
	Plan            string `json:"plan"`
	Base            string `json:"base"`
	Generation      int    `json:"generation"`
	TrustDigest     string `json:"trust_digest"`
	InstallRevision string `json:"install_revision"`
}

// registryAnswer is the registry's answer for one gate the proposal declares.
type registryAnswer struct {
	Gate       string `json:"gate"`
	Registered bool   `json:"registered"`
}

// evidenceState is the bounded evidence behind an approval that does not fit an audit attribute.
type evidenceState struct {
	CodeownersRevision string           `json:"codeowners_revision"`
	CodeownersPath     string           `json:"codeowners_path"`
	InstallRevision    string           `json:"install_revision"`
	Checked            []string         `json:"checked"`
	Registry           []registryAnswer `json:"registry"`
}

// proposalState is the payload of the change row of a protected proposal.
type proposalState struct {
	Type    string         `json:"type"`
	PR      int            `json:"pr"`
	Head    string         `json:"head"`
	Plan    string         `json:"plan"`
	Areas   []areaState    `json:"areas"`
	Pending []pendingState `json:"pending"`
	// Used are the comment IDs consumed by committed approvals. A reset never clears it, so a consumed decision can
	// neither be collected again nor poison a later Approve.
	Used        []string       `json:"used"`
	State       string         `json:"state"`
	MergeIntent *mergeIntent   `json:"merge_intent,omitempty"`
	Evidence    *evidenceState `json:"evidence,omitempty"`
}

// decodeStrict decodes a row payload, rejecting unknown fields and trailing data.
func decodeStrict(raw json.RawMessage, v any) error {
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

func decodePolicy(row store.Row) (policyState, error) {
	var ps policyState
	if row.Kind != store.KindRepo || row.SchemaVersion != payloadVersion {
		return ps, fmt.Errorf("repo row %s: unsupported kind or schema version", row.ID)
	}
	if err := decodeStrict(row.Payload, &ps); err != nil {
		return ps, fmt.Errorf("repo row %s payload: %w", row.ID, err)
	}
	if ps.Generation < 1 || row.CurrentRevision == "" {
		return ps, fmt.Errorf("repo row %s: no active generation", row.ID)
	}
	return ps, nil
}

// decodeProposal decodes a change row. ok is false when the row is not a protected proposal of this package (a
// product change, or anything this package does not own).
func decodeProposal(row store.Row) (ps proposalState, ok bool) {
	if row.Kind != store.KindChange || row.SchemaVersion != payloadVersion {
		return ps, false
	}
	if err := decodeStrict(row.Payload, &ps); err != nil || ps.Type != changeType {
		return proposalState{}, false
	}
	return ps, true
}

func encode(v any) (json.RawMessage, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode payload: %w", err)
	}
	return b, nil
}

// Identity is the plan's identity (docs/design/activation.md, "Identity"). Every field is bound by length-prefixed
// encoding, so no two different identities share a digest.
type identity struct {
	Forge, InstallID, Repo, Node string
	PR, Generation               int
	TrustedBase, Head            string
	InstallRevision, TrustDigest string
	Areas                        []Area
}

// lp writes s with an 8-byte big-endian length prefix.
func lp(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])
	_, _ = io.WriteString(h, s)
}

func (id identity) digest() string {
	h := sha256.New()
	lp(h, domainPlan)
	for _, f := range []string{
		id.Forge, id.InstallID, id.Repo, id.Node, strconv.Itoa(id.PR), strconv.Itoa(id.Generation),
		id.TrustedBase, id.Head, id.InstallRevision, id.TrustDigest,
	} {
		lp(h, f)
	}
	lp(h, strconv.Itoa(len(id.Areas)))
	for _, a := range id.Areas {
		lp(h, a.Key)
		lp(h, strconv.Itoa(len(a.Paths)))
		for _, p := range a.Paths {
			lp(h, p)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// areaRevision is the revision an owner names to approve one area. It is the authz target's revision.
func areaRevision(planDigest, areaKey string) string {
	h := sha256.New()
	lp(h, domainArea)
	lp(h, planDigest)
	lp(h, areaKey)
	return hex.EncodeToString(h.Sum(nil))
}
