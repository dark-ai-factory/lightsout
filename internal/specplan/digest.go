// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"io"
	"slices"
	"strconv"
)

// Digest domains. Each digest starts with its own, so no two kinds can collide.
const (
	domainPlan      = "lightsout.specplan.plan.v1"
	domainScenarios = "lightsout.specplan.scenarios.v1"
)

// lp writes s with an 8-byte big-endian length prefix, so two different field lists never share an encoding.
func lp(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])
	_, _ = io.WriteString(h, s)
}

func lpInt(h hash.Hash, n int64) { lp(h, strconv.FormatInt(n, 10)) }

func lpBool(h hash.Hash, b bool) {
	if b {
		lp(h, "1")
		return
	}
	lp(h, "0")
}

// lpList writes the items in order, with their count.
func lpList(h hash.Hash, items []string) {
	lpInt(h, int64(len(items)))
	for _, s := range items {
		lp(h, s)
	}
}

// lpSet writes the items sorted: they are a set, and equal sets have equal encodings.
func lpSet(h hash.Hash, items []string) {
	s := slices.Clone(items)
	slices.Sort(s)
	lpList(h, s)
}

func sum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

// ScenarioRevision is the revision the ideator names to approve scenarios. It binds the forge, the issue's node ID
// and the sequence number of the proposal (which only grows), and every field of every scenario in its order, so
// identical scenarios on another issue, or on this one again after a rejection, have another revision.
func ScenarioRevision(forgeName, node string, seq int, sc []Scenario) string {
	h := sha256.New()
	lp(h, domainScenarios)
	lp(h, forgeName)
	lp(h, node)
	lpInt(h, int64(seq))
	lpInt(h, int64(len(sc)))
	for _, s := range sc {
		lp(h, s.ID)
		lp(h, s.Title)
		lpList(h, s.Given)
		lpList(h, s.When)
		lpList(h, s.Then)
	}
	return sum(h)
}

// PlanRevision is the revision of a plan: the digest of the repository, the feature's node ID, the plan's sequence
// number (which only grows, so a plan that comes back after an edit has a new revision) and a canonical encoding of
// every field in a fixed order. It is not JSON: no map or field order can change it.
func PlanRevision(repo, featureNode string, seq int, p *Plan) string {
	h := sha256.New()
	lp(h, domainPlan)
	lp(h, repo)
	lp(h, featureNode)
	lpInt(h, int64(seq))
	lp(h, string(p.Kind))
	lp(h, p.Key)
	lpInt(h, int64(p.Issue))
	lp(h, p.ScenarioRevision)
	lpSet(h, p.ScenarioIDs)
	lpInt(h, int64(len(p.Spec)))
	for _, s := range p.Spec {
		lp(h, s.ID)
		lp(h, s.Text)
		lpSet(h, s.Scenarios)
	}
	lpInt(h, int64(len(p.PRs)))
	for i := range p.PRs {
		r := &p.PRs[i]
		lp(h, r.ID)
		lp(h, r.Title)
		lpSet(h, r.DependsOn)
		lpSet(h, r.SpecItems)
		lpBool(h, r.AddsSwitch)
		lpSet(h, r.CrossContracts)
		lp(h, r.BudgetJustification)
		lpDeclared(h, r.NonSwitchable)
	}
	lpBool(h, p.Complete)
	lpInt(h, p.Estimate.Tokens)
	lpInt(h, p.Estimate.GPUSeconds)
	lpInt(h, p.Estimate.CIMinutes)
	return sum(h)
}

func lpDeclared(h hash.Hash, d *Declared) {
	if d == nil {
		lpBool(h, false)
		return
	}
	lpBool(h, true)
	lp(h, d.Category)
	lp(h, d.Rationale)
	lpList(h, d.Paths)
	lpList(h, d.Effects)
	lpList(h, d.Callers)
	lpList(h, d.RolloutOrder)
	lp(h, d.Recovery.Kind)
	lpList(h, d.Recovery.Steps)
	if d.Migration == nil {
		lpBool(h, false)
		return
	}
	lpBool(h, true)
	lp(h, d.Migration.ID)
	lp(h, d.Migration.Phase)
}
