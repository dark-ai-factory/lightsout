// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"crypto/sha256"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/loop"
)

// SetForPath replaces how the service resolves a path, so a test can make a path too complex to resolve.
func SetForPath(s *Service, f func(p *contract.Policy, path string) (contract.PathPolicy, error)) {
	s.forPath = f
}

// SetResolve replaces how the service resolves the paths of one change together.
func SetResolve(s *Service, f func(p *contract.Policy, paths []string) (*contract.Effective, error)) {
	s.resolve = f
}

// GoldenRelated and GoldenChild are the parts of a proposal a golden vector names.
type (
	GoldenRelated struct {
		Number   int
		Relation string
	}
	GoldenChild struct {
		Title, Summary string
		Paths          []string
	}
)

// GoldenProposalRevision is the revision of a proposal with the given fields.
func GoldenProposalRevision(forgeName, node string, seq int, kind, typ, summary string, paths []string, rel []GoldenRelated, children []GoldenChild) string {
	p := &proposal{Seq: seq, Kind: kind, Type: typ, Summary: summary, Paths: paths}
	for _, r := range rel {
		p.Related = append(p.Related, related{Number: r.Number, Relation: r.Relation})
	}
	for _, c := range children {
		p.Children = append(p.Children, childDraft(c))
	}
	return proposalRevision(forgeName, node, p)
}

// GoldenPendingRevision is pendingRevision.
func GoldenPendingRevision(node, fresh string) string { return pendingRevision(node, fresh) }

// GoldenReceiptMarker is receiptMarker.
func GoldenReceiptMarker(node string, seq int, kind, content string) string {
	return receiptMarker(node, seq, kind, content)
}

// GoldenInputDigest is the input digest of an issue with the given comments, for the ideator (forge, id).
func GoldenInputDigest(title, body string, comments []forge.Comment, ideatorForge, ideatorID string) string {
	g, err := loop.NewGrammar(map[string]bool{VerbConfirm: false, VerbDecide: true})
	if err != nil {
		panic(err)
	}
	return inputDigest(g, forge.Issue{Title: title, Body: body, ContentVersion: "7"}, comments, &principal{Forge: ideatorForge, ID: ideatorID})
}

// GoldenTitleBodyDigest is titleBodyDigest.
func GoldenTitleBodyDigest(title, body string) string {
	return titleBodyDigest(forge.Issue{Title: title, Body: body, ContentVersion: "7"})
}

// PlainRefineKey is the refine key as it was built before it was keyed: a plain SHA-256 over public fields.
func PlainRefineKey(node string, bindingGen, round int, inputDigest string) string {
	h := sha256.New()
	lp(h, domainRefine)
	lp(h, node)
	lp(h, strconv.Itoa(bindingGen))
	lp(h, strconv.Itoa(round))
	lp(h, inputDigest)
	return "intake-refine/" + sum(h)
}

// KeyedRefineKey is the refine key under the given secret.
func KeyedRefineKey(secret []byte, node string, bindingGen, round int, inputDigest string) string {
	s := &Service{cfg: Config{RefineKeySecret: secret}}
	return s.refineKey(node, bindingGen, round, inputDigest)
}

// RenderFixRecord, RenderFixRefusal and FixRefusalBudget let a test check the receipts of a fix.
var (
	RenderFixRecord  = renderFixRecord
	RenderFixRefusal = renderFixRefusal
)

// MaxCommentBytes is the largest comment body the service writes.
const MaxCommentBytes = maxCommentBytes
