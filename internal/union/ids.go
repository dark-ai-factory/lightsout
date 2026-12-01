// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
)

// All rows are [store.KindTrain] rows whose Repo is the repository. The repository's own ID may be 256 bytes, so
// every row ID is built from its SHA-256, which keeps each ID under [store.MaxKeyBytes] whatever the repository is
// called.
//
//	train ID        t:<repohex>:<seq>          the ID the cost ledger and the audit log carry
//	schedule row    sched:<repohex>
//	train row       train:<repohex>:<seq>
//	manifest row    manifest:<repohex>:<64 hex digits of the manifest ID>
//	qualified row   qual:<repohex>:<64 hex digits of the manifest ID>   (written once, with the train that qualified it)
//	feature row     feat:<repohex>:<hex SHA-256 of the feature node>   (the latest finished train that carried it)
//	expand row      expand:<repohex>:<expand merge commit>   (the train that first qualified the merge, written once)
//	assign row      assign:<repohex>:<hex SHA-256 of the change ID>   (the contract train of a change)
func repoHex(repo forge.RepoID) string {
	sum := sha256.Sum256([]byte(repo))
	return hex.EncodeToString(sum[:])
}

func scheduleRowID(repo forge.RepoID) string { return "sched:" + repoHex(repo) }

// trainName is the train ID of the seq-th train of the repository.
func trainName(repo forge.RepoID, seq int) string {
	return "t:" + repoHex(repo) + ":" + strconv.Itoa(seq)
}

func trainRowID(repo forge.RepoID, seq int) string {
	return "train:" + repoHex(repo) + ":" + strconv.Itoa(seq)
}

// manifestRowID is the row of a manifest ("sha256:<hex>").
func manifestRowID(repo forge.RepoID, id string) string {
	return "manifest:" + repoHex(repo) + ":" + strings.TrimPrefix(id, "sha256:")
}

// qualRowID is the row that says the manifest was the exact configuration of a qualified train.
func qualRowID(repo forge.RepoID, id string) string {
	return "qual:" + repoHex(repo) + ":" + strings.TrimPrefix(id, "sha256:")
}

// featureRowID is the row of the latest finished train that carried the feature node.
func featureRowID(repo forge.RepoID, node string) string {
	sum := sha256.Sum256([]byte(node))
	return "feat:" + repoHex(repo) + ":" + hex.EncodeToString(sum[:])
}

// expandRowID is the row of the train bound to an expand merge commit (40 or 64 hex digits).
func expandRowID(repo forge.RepoID, merge string) string {
	return "expand:" + repoHex(repo) + ":" + merge
}

// assignRowID is the row of the contract train assigned to a change.
func assignRowID(repo forge.RepoID, change string) string {
	sum := sha256.Sum256([]byte(change))
	return "assign:" + repoHex(repo) + ":" + hex.EncodeToString(sum[:])
}

// trainAssignRowID is the durable index of the contract-phase changes assigned to a train.
func trainAssignRowID(repo forge.RepoID, seq int) string {
	return "tassign:" + repoHex(repo) + ":" + strconv.Itoa(seq)
}

// ErrUnknownTrain means a train ID is not one of this repository's.
var ErrUnknownTrain = errors.New("union: unknown train")

// seqOf parses the sequence number of a train ID of the repository.
func seqOf(repo forge.RepoID, train string) (int, bool) {
	rest, ok := strings.CutPrefix(train, "t:"+repoHex(repo)+":")
	if !ok || rest == "" || (len(rest) > 1 && rest[0] == '0') || len(rest) > 10 {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 1 || n > math.MaxInt32 || strconv.Itoa(n) != rest {
		return 0, false
	}
	return n, true
}

// recoveryRowID is the row of the recovery of the failed train with the sequence number. Both IDs fit [store.MaxKeyBytes].
//
//	recovery row    rec:<repohex>:<seq>
//	recovery ID     r:<repohex>:<seq>
func recoveryRowID(repo forge.RepoID, seq int) string {
	return "rec:" + repoHex(repo) + ":" + strconv.Itoa(seq)
}

func recoveryID(repo forge.RepoID, seq int) string {
	return "r:" + repoHex(repo) + ":" + strconv.Itoa(seq)
}

// recoverySeqOf parses the failed train's sequence number out of a recovery ID of the repository.
func recoverySeqOf(repo forge.RepoID, id string) (int, bool) {
	rest, ok := strings.CutPrefix(id, "r:"+repoHex(repo)+":")
	if !ok || rest == "" || (len(rest) > 1 && rest[0] == '0') || len(rest) > 10 {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 1 || n > math.MaxInt32 || strconv.Itoa(n) != rest {
		return 0, false
	}
	return n, true
}

// jobKey is the idempotency key of one attempt of one gate for one manifest of one train. A train drafted under an
// epoch has it in the key (REC-4); one drafted before epochs keeps the exact format it was dispatched under, so a
// running train is never dispatched twice by an upgrade.
func jobKey(epoch, train, manifest string, g contract.GateRef, attempt int) string {
	h := sha256.New()
	for _, f := range []string{g.ProducerID, string(g.WorkflowID), g.WorkflowRevision, g.CheckID} {
		h.Write(binary.AppendUvarint(nil, uint64(len(f))))
		h.Write([]byte(f))
	}
	prefix := "union:"
	if epoch != "" {
		prefix += epoch + ":"
	}
	return prefix + train + ":" + manifest + ":" + hex.EncodeToString(h.Sum(nil)) + ":" + strconv.Itoa(attempt)
}

// legNames are the legs as the rows spell them.
func legNames(ls []candidate.Leg) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = string(l)
	}
	return out
}
