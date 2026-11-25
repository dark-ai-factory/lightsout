// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// Digest domains. Each digest starts with its own, so no two kinds can collide.
const (
	domainProposal    = "lightsout.intake.proposal.v1"
	domainChoice      = "lightsout.intake.split-choice.v1"
	domainPending     = "lightsout.intake.pending-input.v1"
	domainReceipt     = "lightsout.intake.receipt.v1"
	domainInput       = "lightsout.intake.input.v1"
	domainTitleBod    = "lightsout.intake.titlebody.v1"
	domainNever       = "lightsout.intake.never.v1"
	domainRefine      = "lightsout.intake.refine-key.v1"
	domainScenarioKey = "lightsout.intake.scenario-key.v1"
	domainFixKey      = "lightsout.intake.fix-key.v1"
	domainPlanKey     = "lightsout.intake.plan-key.v1"
	domainReplan      = "lightsout.intake.replan-request.v1"
)

// lp writes s with an 8-byte big-endian length prefix, so two different field lists never share an encoding.
func lp(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])
	_, _ = io.WriteString(h, s)
}

func sum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

// sortedUnique returns the sorted, deduplicated copy of paths.
func sortedUnique(paths []string) []string {
	out := slices.Clone(paths)
	slices.Sort(out)
	return slices.Compact(out)
}

func lpPaths(h hash.Hash, paths []string) {
	p := sortedUnique(paths)
	lp(h, strconv.Itoa(len(p)))
	for _, x := range p {
		lp(h, x)
	}
}

// proposalRevision is the revision the ideator names to confirm a proposal. It binds the forge, the issue's node ID
// and the proposal's sequence number (which only grows), so an identical proposal on another issue, or on this issue
// again after an edit that was reverted, has a different revision. Every field is length-prefixed.
func proposalRevision(forgeName, node string, p *proposal) string {
	h := sha256.New()
	lp(h, domainProposal)
	lp(h, forgeName)
	lp(h, node)
	lp(h, strconv.Itoa(p.Seq))
	lp(h, p.Kind)
	lp(h, p.Type)
	lp(h, p.Summary)
	lpPaths(h, p.Paths)
	rel := slices.Clone(p.Related)
	slices.SortFunc(rel, func(a, b related) int { return a.Number - b.Number })
	lp(h, strconv.Itoa(len(rel)))
	for _, r := range rel {
		lp(h, strconv.Itoa(r.Number)+":"+r.Relation)
	}
	lp(h, strconv.Itoa(len(p.Children)))
	for i, c := range p.Children {
		lp(h, strconv.Itoa(i+1))
		lp(h, c.Title)
		lp(h, c.Summary)
		lpPaths(h, c.Paths)
	}
	return sum(h)
}

// ChoiceDigest is the choice an ideator names to keep the children with the given 1-based indexes of the split
// proposal at revision. The indexes are taken in ascending order.
func ChoiceDigest(revision string, kept []int) string {
	h := sha256.New()
	lp(h, domainChoice)
	lp(h, revision)
	k := slices.Clone(kept)
	slices.Sort(k)
	lp(h, strconv.Itoa(len(k)))
	for _, i := range k {
		lp(h, strconv.Itoa(i))
	}
	return sum(h)
}

// pendingRevision is the revision a command is checked against when no proposal is open or the one that is open no
// longer matches what the forge says: it names the current input, so it is never a revision an ideator saw in a
// proposal (and a command naming it is refused again at the grant).
func pendingRevision(node, fresh string) string {
	h := sha256.New()
	lp(h, domainPending)
	lp(h, node)
	lp(h, fresh)
	return sum(h)
}

// differentRevision is a revision that is not claimed. A command that is checked against no open proposal is checked
// against it, so the check fails as stale whatever the command carries: the pending revision is derivable from public
// data and must never be the one a grant is made for.
func differentRevision(node, claimed string) string {
	for i := 0; ; i++ {
		h := sha256.New()
		lp(h, domainNever)
		lp(h, node)
		lp(h, strconv.Itoa(i))
		if r := sum(h); r != claimed {
			return r
		}
	}
}

// receiptMarker names a receipt: the first 32 hex digits of the digest over the issue's node ID, the sequence
// number, the receipt kind and the SHA-256 (in hex) of the receipt text without its marker line.
func receiptMarker(node string, seq int, kind, content string) string {
	b := sha256.Sum256([]byte(content))
	h := sha256.New()
	lp(h, domainReceipt)
	lp(h, node)
	lp(h, strconv.Itoa(seq))
	lp(h, kind)
	lp(h, hex.EncodeToString(b[:]))
	return sum(h)[:32]
}

func titleBodyDigest(i forge.Issue) string {
	h := sha256.New()
	lp(h, domainTitleBod)
	lp(h, i.Title)
	lp(h, i.Body)
	lp(h, i.ContentVersion)
	return sum(h)
}

// cmpID orders comment IDs numerically when they are numbers (shorter first, then bytewise).
func cmpID(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

// counted reports whether a comment is the bound ideator's own conversation: authored by the ideator's forge
// account, not made through an app, and holding no command (a command is an instruction, never conversation).
func counted(g *loop.Grammar, ideator *principal, c *forge.Comment) bool {
	if ideator == nil || c.Author.Forge != ideator.Forge || c.Author.ID != ideator.ID || c.ViaApp != "" {
		return false
	}
	_, code := g.Parse(c.Body)
	return code == loop.ReplyNoCommand
}

// inputDigest is everything the refinement of an issue depends on: its title and body, and the bound ideator's
// conversation (each counted comment's ID, body digest and edit state, in ID order). Factory comments, other
// people's comments and commands are not part of it, so they never invalidate a proposal.
func inputDigest(g *loop.Grammar, i forge.Issue, comments []forge.Comment, ideator *principal) string {
	h := sha256.New()
	lp(h, domainInput)
	lp(h, i.Title)
	lp(h, i.Body)
	lp(h, i.ContentVersion) // an edit that was reverted changed the issue all the same
	var mine []*forge.Comment
	for k := range comments {
		if counted(g, ideator, &comments[k]) {
			mine = append(mine, &comments[k])
		}
	}
	slices.SortFunc(mine, func(a, b *forge.Comment) int { return cmpID(a.ID, b.ID) })
	for _, c := range mine {
		b := sha256.Sum256([]byte(c.Body))
		lp(h, c.ID)
		lp(h, hex.EncodeToString(b[:]))
		lp(h, c.Edit.String())
		lp(h, c.ContentVersion) // an edit that was reverted changed the comment all the same
	}
	return sum(h)
}
