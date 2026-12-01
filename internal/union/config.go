// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package union

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/elliott-davis/lightsout/internal/candidate"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/store"
)

// Defaults.
const (
	DefaultPollEvery  = time.Minute
	DefaultJobTimeout = 6 * time.Hour
	// DefaultAbortBackoff is the longest a train waits after one that could not start, when its inputs changed (P6, PIP-11).
	DefaultAbortBackoff = time.Hour
	DefaultMaxPending   = 512
	DefaultMaxProposals = 16
	DefaultMaxExpand    = 256
	// DefaultMaxProbes is the most probe trains one recovery runs, and MaxProbesLimit the most it may be set to.
	DefaultMaxProbes = 16
	MaxProbesLimit   = 32
	// DefaultInverseTimeout is how long an inverse change may stay pending, DefaultArtifactTimeout how long the
	// scheduler waits for the build of a recovered commit (REC-3).
	DefaultInverseTimeout  = 24 * time.Hour
	DefaultArtifactTimeout = 6 * time.Hour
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
	// MaxTrainAssignments is the most contract-phase changes one train's durable assignment index lists. Assignments
	// past it are refused with [ErrContractTrainFull] until the train starts or is skipped.
	MaxTrainAssignments = 256
	// MaxOwed is the most recoveries whose ejection announcements the schedule keeps owed. One re-read announces them all
	// before it does anything else, so more than one is a store that was damaged.
	MaxOwed = 4
	// MaxProposalMembers, MaxProposalValues, MaxProposalDeps and MaxProposalText bound one queued proposal.
	MaxProposalMembers = 16
	MaxProposalValues  = 48
	MaxProposalDeps    = 16
	MaxProposalText    = 96
	// maxID is the longest node ID or run ID the rows hold.
	maxID = 64
	// maxRejections is the most rejection reasons a train row keeps.
	maxRejections = 32
	// maxRejectionText is the longest rejection key or detail, or audit ID, a row or record clips to.
	maxRejectionText = 128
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
	// AbortBackoff is the longest the repository waits, after a train that could not start was aborted, before it tries a
	// train again on changed inputs: min(interval, AbortBackoff), so a stream of commits that cannot start one is
	// not a stream of aborted rows and pages. 0 means [DefaultAbortBackoff]. It may not be negative.
	AbortBackoff time.Duration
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
	// InverseRetries is how many times a conflicting inverse change is repaired (REC-3): install
	// timers.inverseRetries. It must be at least 1 and at most [MaxInverseRetries].
	InverseRetries int
	// MaxProbes is the most probe trains one recovery runs. Default 16, at most 32.
	MaxProbes int
	// InverseTimeout is how long one attempt of an inverse change may stay pending. Default 24h.
	InverseTimeout time.Duration
	// ArtifactTimeout is how long the scheduler waits for the build of a recovered commit. Default 6h.
	ArtifactTimeout time.Duration
}

// Deps are the scheduler's collaborators. All are required except Costs, Changes, Inverses and Rand.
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
	// Merges binds an expand merge to the expand change's record (PIP-9).
	Merges Merges
	Costs  Costs
	// Pager is required: a line stop pages the owner (REC-4).
	Pager Pager
	// Changes and Inverses are optional: without them an unflagged recovery stops with changes-unavailable or
	// inverse-unavailable (REC-2, REC-3).
	Changes  Changes
	Inverses Inverses
	// Rand is the source of the schedule's epoch. Nil means crypto/rand.Reader, chosen in [New]. It must be safe for
	// concurrent use: re-reads of different repositories run at once. It is read only by a re-read that writes.
	Rand io.Reader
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
		{"merges", d.Merges == nil},
		{"pager", d.Pager == nil},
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
	case cfg.InverseRetries < 1:
		return nil, errors.New("union: inverse retries must be at least 1")
	case cfg.InverseRetries > MaxInverseRetries:
		return nil, errors.New("union: inverse retries are above the budget the recovery row is proven for")
	case cfg.MaxProbes > MaxProbesLimit:
		return nil, errors.New("union: max probes is above the budget the recovery row is proven for")
	case cfg.MaxProbes < 0 || cfg.InverseTimeout < 0 || cfg.ArtifactTimeout < 0:
		return nil, errors.New("union: negative configuration")
	case cfg.AbortBackoff < 0:
		return nil, errors.New("union: negative abort backoff")
	case cfg.PollEvery < 0 || cfg.JobTimeout < 0 || cfg.MaxPending < 0 || cfg.MaxProposals < 0 || cfg.MaxExpand < 0 || cfg.MaxManifestBytes < 0:
		return nil, errors.New("union: negative configuration")
	}
	if cfg.PollEvery == 0 {
		cfg.PollEvery = DefaultPollEvery
	}
	if cfg.JobTimeout == 0 {
		cfg.JobTimeout = DefaultJobTimeout
	}
	if cfg.AbortBackoff == 0 {
		cfg.AbortBackoff = DefaultAbortBackoff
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
	if cfg.MaxProbes == 0 {
		cfg.MaxProbes = DefaultMaxProbes
	}
	if cfg.InverseTimeout == 0 {
		cfg.InverseTimeout = DefaultInverseTimeout
	}
	if cfg.ArtifactTimeout == 0 {
		cfg.ArtifactTimeout = DefaultArtifactTimeout
	}
	if d.Rand == nil {
		d.Rand = rand.Reader
	}
	return &Service{d: d, cfg: cfg}, nil
}
