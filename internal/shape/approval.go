// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"strconv"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
)

// domainException separates the path-exception revision from every other digest.
const domainException = "lightsout/path-exception/v1"

// lp writes s with an 8-byte big-endian length prefix, so no two field lists share an encoding.
func lp(w io.Writer, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	_, _ = w.Write(n[:])
	_, _ = io.WriteString(w, s)
}

// exceptionRevision is the revision an owner approves for one path-exception group. It binds the approval to the
// change and the exact pull request head, both revisions of the policy, the CODEOWNERS revision, the rule and the
// exact paths, so a push, a policy change, a different path set or another change needs a new approval.
func (s *Snapshot) exceptionRevision(ruleKey string, paths []string) string {
	h := sha256.New()
	lp(h, domainException)
	for _, f := range []string{
		s.forge, string(s.repo), s.change, strconv.Itoa(s.pr), s.prHead, s.policyRevision, s.installRevision,
		s.ownersRevision, ruleKey,
	} {
		lp(h, f)
	}
	for _, p := range paths {
		lp(h, p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// approvals are the authorization targets of the path-exception groups, one per CODEOWNERS rule, in rule order.
func (s *Snapshot) approvals() []authz.Target {
	out := make([]authz.Target, 0, len(s.groups))
	for _, g := range s.groups {
		out = append(out, authz.Target{
			Operation: authz.OpApprovePathException,
			Scope:     authz.Scope{Kind: authz.ScopeRepo, ID: string(s.repo)},
			Subject:   audit.Subject{Kind: audit.SubjectChange, Repo: string(s.repo), ID: s.change},
			Revision:  s.exceptionRevision(g.key, g.paths),
			Paths:     append([]string(nil), g.paths...),
		})
	}
	return out
}
