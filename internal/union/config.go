// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Defaults.
const (
	DefaultPollEvery    = time.Minute
	DefaultJobTimeout   = 6 * time.Hour
	DefaultMaxPending   = 512
	DefaultMaxProposals = 16
	DefaultMaxExpand    = 256
	// DefaultMaxManifestBytes is the largest manifest row: the row limit less room for the row's own envelope.
	DefaultMaxManifestBytes = store.MaxPayloadBytes - 4096
)

// Limits that keep every row under [store.MaxPayloadBytes]. The schedule row's worst case is checked by a test.
const (
	// MaxTrainFeatures is the most features one train carries. The rest wait for the next train.
	MaxTrainFeatures = 64
	// MaxTrainJobs is the most jobs one train may need: distinct manifests, times mandatory gates, times attempts.
	MaxTrainJobs = 1024
	// MaxFinished is how many finished trains the schedule row indexes.
	MaxFinished = 64
	// MaxResolvedExpand is how many expand merges a train already resolved the schedule row keeps. The oldest is
	// dropped: the evidence of a merge is read again from its train row, and these entries are only a hint for it.
	MaxResolvedExpand = 128
	// MaxAssignments is how many contract-phase assignments the schedule row keeps. The oldest is dropped.
	MaxAssignments = 256
	// MaxProposalMembers, MaxProposalValues, MaxProposalDeps and MaxProposalText bound one queued proposal.
	MaxProposalMembers = 16
	MaxProposalValues  = 48
	MaxProposalDeps    = 16
	MaxProposalText    = 96
	// maxID is the longest node ID or run ID the rows hold.
	maxID = 64
	// maxRejections is the most rejection reasons a train row keeps.
	maxRejections = 32
)

// Config configures a [Service].
type Config struct {
	// Forge is the forge name, such as "github".
	Forge string
	// FactoryActorID is the forge ID of the factory's own account, whose comments are the receipts: a comment of
	// anyone else with a receipt's marker is never taken for one.
	FactoryActorID string
	// BuildVersion is the factory's build version, for the audit log (a factory actor needs one).
	BuildVersion string
	Clock        func() time.Time
	Logger       *slog.Logger
	// PollEvery is how often the poll task looks at the repositories, and how long a train that waits waits.
	// Default 1m.
	PollEvery time.Duration
	// JobTimeout is how long a dispatched job may take before it is recorded as timed out. Default 6h.
	JobTimeout time.Duration
	// MaxAttempts is how many attempts one gate gets for one manifest when the infrastructure fails (P6): install
	// timers.sameGateFailures. It must be at least 1.
	MaxAttempts int
	// MaxPending is the most accepted features the schedule keeps. Default and most 512.
	MaxPending int
	// MaxProposals is the most queued proposals. Default and most 16.
	MaxProposals int
	// MaxExpand is the most expand merges waiting for a qualified train (resolved ones do not count: see
	// [MaxResolvedExpand]). Default and most 256.
	MaxExpand int
	// MaxManifestBytes is the largest manifest envelope a row may hold. Default [DefaultMaxManifestBytes].
	MaxManifestBytes int
}

// Deps are the scheduler's collaborators. All are required except Costs and Pager.
type Deps struct {
	Store      store.Store
	Repos      RepoSource
	Accepted   Accepted
	Plans      Plans
	Candidates Candidates
	Ancestry   Ancestry
	Policies   Policies
	Cadence    Cadence
	Trees      candidate.TreeReader
	Verifier   candidate.ArtifactVerifier
	Dispatcher Dispatcher
	Results    Results
	Halt       Halt
	Forge      Forge
	Costs      Costs
	Pager      Pager
}

// Service is the Union scheduler. It is safe for concurrent use.
type Service struct {
	d   Deps
	cfg Config
}

var _ loop.TrainRereader = (*Service)(nil)

// New returns the scheduler. It refuses a nil required dependency.
func New(d Deps, cfg Config) (*Service, error) {
	for _, c := range []struct {
		name string
		nil  bool
	}{
		{"store", d.Store == nil},
		{"repo source", d.Repos == nil},
		{"accepted", d.Accepted == nil},
		{"plans", d.Plans == nil},
		{"candidates", d.Candidates == nil},
		{"ancestry", d.Ancestry == nil},
		{"policies", d.Policies == nil},
		{"cadence", d.Cadence == nil},
		{"trees", d.Trees == nil},
		{"verifier", d.Verifier == nil},
		{"dispatcher", d.Dispatcher == nil},
		{"results", d.Results == nil},
		{"halt", d.Halt == nil},
		{"forge", d.Forge == nil},
		{"clock", cfg.Clock == nil},
		{"logger", cfg.Logger == nil},
	} {
		if c.nil {
			return nil, fmt.Errorf("union: nil %s", c.name)
		}
	}
	switch {
	case cfg.Forge == "" || cfg.BuildVersion == "" || cfg.FactoryActorID == "":
		return nil, errors.New("union: a forge, a factory actor ID and a build version are required")
	case cfg.MaxAttempts < 1:
		return nil, errors.New("union: max attempts must be at least 1")
	case cfg.MaxPending > DefaultMaxPending || cfg.MaxProposals > DefaultMaxProposals || cfg.MaxExpand > DefaultMaxExpand:
		// The schedule row is proven to fit its payload at these maxima, and no more.
		return nil, errors.New("union: a queue limit is above the budget the schedule row is proven for")
	case cfg.PollEvery < 0 || cfg.JobTimeout < 0 || cfg.MaxPending < 0 || cfg.MaxProposals < 0 || cfg.MaxExpand < 0 || cfg.MaxManifestBytes < 0:
		return nil, errors.New("union: negative configuration")
	}
	if cfg.PollEvery == 0 {
		cfg.PollEvery = DefaultPollEvery
	}
	if cfg.JobTimeout == 0 {
		cfg.JobTimeout = DefaultJobTimeout
	}
	if cfg.MaxPending == 0 {
		cfg.MaxPending = DefaultMaxPending
	}
	if cfg.MaxProposals == 0 {
		cfg.MaxProposals = DefaultMaxProposals
	}
	if cfg.MaxExpand == 0 {
		cfg.MaxExpand = DefaultMaxExpand
	}
	if cfg.MaxManifestBytes == 0 {
		cfg.MaxManifestBytes = DefaultMaxManifestBytes
	}
	return &Service{d: d, cfg: cfg}, nil
}
