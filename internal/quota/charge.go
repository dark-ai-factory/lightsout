// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"regexp"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
)

// Team is the key of a quota ledger: a teamId from the install file, or "_repo:<hex>" for a repo no team lists.
type Team string

// Resource is what a slot is for.
type Resource string

// Resources.
const (
	ResourceSession Resource = "agent-session"
	ResourceCIRun   Resource = "ci-run"
)

// CIRun names one factory change in one repo: the unit CI triggers are counted for (COST-3).
type CIRun struct {
	Repo   forge.RepoID
	Change string
}

// Charge is who pays for a repo, and the limits that apply.
type Charge struct {
	Team  Team
	Limit install.TeamLimit
}

// Grant is a held or refunded slot. Gen fences it: only the holder with that generation can renew or release.
type Grant struct {
	Team     Team
	Resource Resource
	// Key is the request ID of a session, or the 64-digit hex key of a CI run.
	Key     string
	Gen     uint64
	Expires time.Time
	// New is true if this call took the slot, false if the key already held it.
	New bool
	// TriggerID identifies the CI trigger a ChargeCIRun recorded. It is 0 for a session.
	TriggerID uint64
}

// ChargeFor returns who pays for repo. A repo that a team lists is charged to that team at its limits. Any other repo
// is its own team, at the defaultTeam limits. The leading "_" cannot start a teamId, so a repo team never collides
// with a configured one. This is the only charging seam: a CODEOWNERS or path resolver for monorepos replaces it later.
func ChargeFor(q install.Quotas, repo forge.RepoID) Charge {
	for _, t := range q.Teams {
		for _, r := range t.Repos {
			if r == string(repo) {
				return Charge{Team: Team(t.TeamID), Limit: install.TeamLimit{AgentSessions: t.AgentSessions, CIRuns: t.CIRuns}}
			}
		}
	}
	sum := sha256.Sum256([]byte(repo))
	return Charge{Team: Team(repoTeamPrefix + hex.EncodeToString(sum[:])), Limit: q.DefaultTeam}
}

const repoTeamPrefix = "_repo:"

// ciRowID is the store row ID of a change's CI window: a digest of length-prefixed fields, so no two (repo, change)
// pairs share an ID. The 64 hex digits after "ci:" are also the key of the change's slot in a team ledger.
func ciRowID(run CIRun) string {
	var n [binary.MaxVarintLen64]byte
	h := sha256.New()
	h.Write(n[:binary.PutUvarint(n[:], uint64(len(run.Repo)))])
	h.Write([]byte(run.Repo))
	h.Write([]byte(run.Change))
	return "ci:" + hex.EncodeToString(h.Sum(nil))
}

// reqRowID is the store row ID of a request's index entry: the request ID's digest, under a prefix no team key has.
func reqRowID(requestID string) string {
	sum := sha256.Sum256([]byte(requestID))
	return reqRowPrefix + hex.EncodeToString(sum[:])
}

const reqRowPrefix = "_req:"

var (
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	ciKeyPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	teamIDPattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}:[A-Za-z0-9._:-]{1,160}$`)
	repoTeamPattern  = regexp.MustCompile(`^_repo:[0-9a-f]{64}$`)
)

func validTeam(s string) bool { return teamIDPattern.MatchString(s) || repoTeamPattern.MatchString(s) }

// printable reports whether s is 1..limit printable non-space ASCII bytes.
func printable(s string, limit int) bool {
	if len(s) < 1 || len(s) > limit {
		return false
	}
	for i := range len(s) {
		if s[i] < '!' || s[i] > '~' {
			return false
		}
	}
	return true
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func validRepo(repo forge.RepoID) error {
	if !printable(string(repo), 256) {
		return invalidf("repo is 1 to 256 printable characters without spaces")
	}
	return nil
}

func validRequestID(id string) error {
	if !requestIDPattern.MatchString(id) {
		return invalidf("request ID does not match %s", requestIDPattern)
	}
	return nil
}

func validRun(run CIRun) error {
	if err := validRepo(run.Repo); err != nil {
		return err
	}
	if !printable(run.Change, 100) {
		return invalidf("change is 1 to 100 printable characters without spaces")
	}
	return nil
}

// validGrant checks a grant a caller hands back, for the given resource.
func validGrant(g Grant, r Resource) error {
	switch {
	case g.Resource != r:
		return invalidf("grant is for resource %q, want %q", string(g.Resource), string(r))
	case !validTeam(string(g.Team)):
		return invalidf("grant team is malformed")
	case g.Gen == 0:
		return invalidf("grant has no generation")
	case r == ResourceSession && !requestIDPattern.MatchString(g.Key):
		return invalidf("grant key is malformed")
	case r == ResourceCIRun && !ciKeyPattern.MatchString(g.Key):
		return invalidf("grant key is malformed")
	}
	return nil
}
