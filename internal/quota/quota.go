// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/store"
)

// InstallSource returns the current install config. The limits are read on every call, so a changed install file
// takes effect at once and lowering a limit never evicts a holder.
type InstallSource interface {
	Current(ctx context.Context) (*install.Config, error)
}

// Deps are the collaborators of a Quota. All are required.
type Deps struct {
	Store   store.Store
	Install InstallSource
	Now     func() time.Time
	// Sleep waits d or until ctx is done, in which case it returns ctx's error.
	Sleep func(ctx context.Context, d time.Duration) error
	// Jitter returns a value in [0, 1).
	Jitter func() float64
	Logger *slog.Logger
}

// Config tunes a Quota. A zero value takes its default.
type Config struct {
	// SessionLease is how long an agent session holds its slot without renewing. Default 3m.
	SessionLease time.Duration
	// CIRunLease is how long a CI run holds its slot. Default 6h.
	CIRunLease time.Duration
	// QueueTTL is how long a waiter that is not asking again keeps its place. Default 60s.
	QueueTTL time.Duration
	// PollInterval is the RetryAfter a queued request is given. Default 15s.
	PollInterval time.Duration
	// MaxConflictRetries bounds the retries of a transaction that lost a compare-and-swap. Default 8.
	MaxConflictRetries int
	// MaxWaiters bounds the queue of each resource of a team. Default and maximum 512: the payload cap depends on it.
	MaxWaiters int
}

// Defaults of Config.
const (
	DefaultSessionLease       = 3 * time.Minute
	DefaultCIRunLease         = 6 * time.Hour
	DefaultQueueTTL           = 60 * time.Second
	DefaultPollInterval       = 15 * time.Second
	DefaultMaxConflictRetries = 8
	DefaultMaxWaiters         = 512
)

const minSessionLease = 3 * time.Second

// Quota keeps the team ledgers. It is safe for concurrent use, and any number of instances may share one store.
type Quota struct {
	d       Deps
	cfg     Config
	p       policy
	stripes [stripeCount]chan struct{}
}

// New returns a Quota.
func New(d Deps, cfg Config) (*Quota, error) {
	switch {
	case d.Store == nil:
		return nil, errors.New("new quota: nil store")
	case d.Install == nil:
		return nil, errors.New("new quota: nil install source")
	case d.Now == nil:
		return nil, errors.New("new quota: nil clock")
	case d.Sleep == nil:
		return nil, errors.New("new quota: nil sleep")
	case d.Jitter == nil:
		return nil, errors.New("new quota: nil jitter")
	case d.Logger == nil:
		return nil, errors.New("new quota: nil logger")
	case cfg.SessionLease < 0 || cfg.CIRunLease < 0 || cfg.QueueTTL < 0 || cfg.PollInterval < 0 ||
		cfg.MaxConflictRetries < 0 || cfg.MaxWaiters < 0:
		return nil, errors.New("new quota: negative config value")
	}
	if cfg.SessionLease == 0 {
		cfg.SessionLease = DefaultSessionLease
	}
	if cfg.CIRunLease == 0 {
		cfg.CIRunLease = DefaultCIRunLease
	}
	if cfg.QueueTTL == 0 {
		cfg.QueueTTL = DefaultQueueTTL
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.MaxConflictRetries == 0 {
		cfg.MaxConflictRetries = DefaultMaxConflictRetries
	}
	if cfg.MaxWaiters == 0 {
		cfg.MaxWaiters = DefaultMaxWaiters
	}
	if cfg.MaxWaiters > DefaultMaxWaiters {
		return nil, fmt.Errorf("new quota: max waiters %d is over %d", cfg.MaxWaiters, DefaultMaxWaiters)
	}
	if cfg.QueueTTL < 3*cfg.PollInterval {
		return nil, errors.New("new quota: queue TTL is under three poll intervals")
	}
	if cfg.SessionLease < minSessionLease {
		return nil, errors.New("new quota: session lease is under 3s")
	}
	q := &Quota{d: d, cfg: cfg, p: policy{lease: cfg.SessionLease, queueTTL: cfg.QueueTTL, poll: cfg.PollInterval, maxWaiters: cfg.MaxWaiters}}
	for i := range q.stripes {
		q.stripes[i] = make(chan struct{}, 1)
	}
	return q, nil
}

// now is the Quota's clock, which the scheduler's lease keeper shares.
func (q *Quota) now() time.Time { return q.d.Now().UTC() }

// SessionLease returns the lease of an agent session, which its owner renews at a third of.
func (q *Quota) SessionLease() time.Duration { return q.cfg.SessionLease }

// quotas reads the current limits.
func (q *Quota) quotas(ctx context.Context) (install.Quotas, error) {
	cfg, err := q.d.Install.Current(ctx)
	if err != nil {
		return install.Quotas{}, fmt.Errorf("quota: current install config: %w", err)
	}
	if cfg == nil {
		return install.Quotas{}, errors.New("quota: install source returned no config")
	}
	return cfg.Quotas(), nil
}

// tx runs fn in one store transaction under the stripe locks of rows, and runs it again if it lost a compare-and-swap
// or was aborted for a retry, with exponential backoff and jitter. fn must reset what it records on each run.
func (q *Quota) tx(ctx context.Context, rows []string, fn func(ctx context.Context, tx store.Txn) error) error {
	unlock, err := q.lock(ctx, rows...)
	if err != nil {
		return fmt.Errorf("quota: wait for lock: %w", err)
	}
	defer unlock()
	for n := 0; ; n++ {
		err := q.d.Store.Tx(ctx, fn)
		if err == nil || (!errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrRetry)) {
			return err
		}
		if n >= q.cfg.MaxConflictRetries {
			return fmt.Errorf("quota: %d conflicting attempts: %w", n+1, err)
		}
		d := min(10*time.Millisecond<<min(n, 6), 500*time.Millisecond)
		d = time.Duration(float64(d) * (0.5 + q.d.Jitter()/2))
		if serr := q.d.Sleep(ctx, d); serr != nil {
			return fmt.Errorf("quota: back off after conflict: %w", serr)
		}
	}
}

// teamState is a team row as read in a transaction.
type teamState struct {
	id     Team
	led    *teamLedger
	ver    store.Version
	before []byte
}

func loadTeam(ctx context.Context, tx store.Txn, team Team) (*teamState, error) {
	row, err := tx.Get(ctx, store.KindQuota, string(team))
	var led *teamLedger
	switch {
	case errors.Is(err, store.ErrNotFound):
		led = &teamLedger{}
		row = store.Row{}
	case err != nil:
		return nil, fmt.Errorf("quota: read team row: %w", err)
	default:
		if led, err = decodeTeam(team, row); err != nil {
			return nil, err
		}
	}
	before, err := led.encode()
	if err != nil {
		return nil, fmt.Errorf("quota: encode team row: %w", err)
	}
	return &teamState{id: team, led: led, ver: row.Version, before: before}, nil
}

// save writes the ledger by compare-and-swap, unless it did not change.
func (s *teamState) save(ctx context.Context, tx store.Txn) error {
	after, err := s.led.encode()
	if err != nil {
		return fmt.Errorf("quota: encode team row: %w", err)
	}
	if bytes.Equal(after, s.before) {
		return nil
	}
	_, err = tx.Put(ctx, store.Row{Kind: store.KindQuota, ID: string(s.id), Repo: string(s.id), SchemaVersion: SchemaVersion, Payload: after}, s.ver, "")
	if err != nil {
		return fmt.Errorf("quota: write team row: %w", err)
	}
	return nil
}

// reqState is a request-index row as read in a transaction. An absent row is an empty index.
type reqState struct {
	id     string
	idx    *reqIndex
	ver    store.Version
	before []byte
}

func loadReq(ctx context.Context, tx store.Txn, id string) (*reqState, error) {
	row, err := tx.Get(ctx, store.KindQuota, id)
	var idx *reqIndex
	switch {
	case errors.Is(err, store.ErrNotFound):
		idx = &reqIndex{}
		row = store.Row{}
	case err != nil:
		return nil, fmt.Errorf("quota: read request index row: %w", err)
	default:
		if idx, err = decodeReq(id, row); err != nil {
			return nil, err
		}
	}
	before, err := idx.encode()
	if err != nil {
		return nil, fmt.Errorf("quota: encode request index row: %w", err)
	}
	return &reqState{id: id, idx: idx, ver: row.Version, before: before}, nil
}

func (s *reqState) save(ctx context.Context, tx store.Txn) error {
	after, err := s.idx.encode()
	if err != nil {
		return fmt.Errorf("quota: encode request index row: %w", err)
	}
	if bytes.Equal(after, s.before) {
		return nil
	}
	_, err = tx.Put(ctx, store.Row{Kind: store.KindQuota, ID: s.id, Repo: s.id, SchemaVersion: SchemaVersion, Payload: after}, s.ver, "")
	if err != nil {
		return fmt.Errorf("quota: write request index row: %w", err)
	}
	return nil
}

// ciState is a ci-rate row as read in a transaction.
type ciState struct {
	id     string
	repo   string
	led    *ciLedger
	ver    store.Version
	before []byte
}

// loadCI reads the ci-rate row id. An absent row is empty and belongs to repo.
func loadCI(ctx context.Context, tx store.Txn, id, repo string) (*ciState, error) {
	row, err := tx.Get(ctx, store.KindCIRate, id)
	var led *ciLedger
	switch {
	case errors.Is(err, store.ErrNotFound):
		led = &ciLedger{}
		row = store.Row{Repo: repo}
	case err != nil:
		return nil, fmt.Errorf("quota: read ci-rate row: %w", err)
	default:
		if led, err = decodeCI(id, row); err != nil {
			return nil, err
		}
	}
	before, err := led.encode()
	if err != nil {
		return nil, fmt.Errorf("quota: encode ci-rate row: %w", err)
	}
	return &ciState{id: id, repo: row.Repo, led: led, ver: row.Version, before: before}, nil
}

func (s *ciState) save(ctx context.Context, tx store.Txn) error {
	after, err := s.led.encode()
	if err != nil {
		return fmt.Errorf("quota: encode ci-rate row: %w", err)
	}
	if bytes.Equal(after, s.before) {
		return nil
	}
	_, err = tx.Put(ctx, store.Row{Kind: store.KindCIRate, ID: s.id, Repo: s.repo, SchemaVersion: SchemaVersion, Payload: after}, s.ver, "")
	if err != nil {
		return fmt.Errorf("quota: write ci-rate row: %w", err)
	}
	return nil
}

func (q *Quota) queued(team Team, r Resource, limit int, o outcome) *QueuedError {
	return &QueuedError{Team: team, Resource: r, Position: o.position, Limit: limit, Full: o.full, RetryAfter: q.cfg.PollInterval}
}

// AcquireSession takes an agent-session slot for requestID on the team that pays for repo. A request that already
// holds a live slot gets it back with New false. Over the limit it returns a *QueuedError, and the waiter is kept.
func (q *Quota) AcquireSession(ctx context.Context, repo forge.RepoID, requestID string) (Grant, error) {
	if err := validRepo(repo); err != nil {
		return Grant{}, err
	}
	if err := validRequestID(requestID); err != nil {
		return Grant{}, err
	}
	quotas, err := q.quotas(ctx)
	if err != nil {
		return Grant{}, err
	}
	charge := ChargeFor(quotas, repo)
	var (
		grant Grant
		qe    *QueuedError
	)
	reqID := reqRowID(requestID)
	err = q.tx(ctx, []string{string(charge.Team), reqID}, func(ctx context.Context, tx store.Txn) error {
		grant, qe = Grant{}, nil
		now := q.d.Now().UTC()
		ri, lerr := loadReq(ctx, tx, reqID)
		if lerr != nil {
			return lerr
		}
		// The request holds a slot on another team: refuse before anything is written, here or there.
		if ri.idx.Team != "" && ri.idx.Team != string(charge.Team) && ri.idx.Exp.After(now) {
			return ErrHeldElsewhere
		}
		ts, lerr := loadTeam(ctx, tx, charge.Team)
		if lerr != nil {
			return lerr
		}
		ts.led.prune(now, q.p)
		o := ts.led.acquire(ResourceSession, requestID, charge.Limit.AgentSessions, now, q.p)
		if serr := ts.save(ctx, tx); serr != nil {
			return serr
		}
		if !o.granted {
			qe = q.queued(charge.Team, ResourceSession, charge.Limit.AgentSessions, o)
			return nil
		}
		if !o.isNew && (ri.idx.Team != string(charge.Team) || ri.idx.G != o.h.G) {
			// The row still lists a holder the request index no longer names: it lost its authority (as in Renew). The
			// team row keeps only the prune, and the index is not rewritten. The holder lapses at its Exp, and a later
			// acquire grants a new generation.
			return ErrHeldElsewhere
		}
		ri.idx = &reqIndex{Team: string(charge.Team), G: o.h.G, Exp: o.h.Exp}
		if serr := ri.save(ctx, tx); serr != nil {
			return serr
		}
		grant = Grant{Team: charge.Team, Resource: ResourceSession, Key: requestID, Gen: o.h.G, Expires: o.h.Exp, New: o.isNew}
		return nil
	})
	if err != nil {
		return Grant{}, err
	}
	if qe != nil {
		return Grant{}, qe
	}
	return grant, nil
}

// Renew extends a session's lease to now plus the session lease. A grant that expired, was released or was replaced
// is [ErrLeaseLost]: a stale holder cannot take its slot back.
func (q *Quota) Renew(ctx context.Context, g Grant) (Grant, error) {
	if err := validGrant(g, ResourceSession); err != nil {
		return Grant{}, err
	}
	var out Grant
	reqID := reqRowID(g.Key)
	err := q.tx(ctx, []string{string(g.Team), reqID}, func(ctx context.Context, tx store.Txn) error {
		out = Grant{}
		now := q.d.Now().UTC()
		ts, err := loadTeam(ctx, tx, g.Team)
		if err != nil {
			return err
		}
		ri, err := loadReq(ctx, tx, reqID)
		if err != nil {
			return err
		}
		// The request index is the authority on who holds the request ID: a holder whose index names another team or
		// generation, or none, lost its slot even if its own row still lists it. Nothing is written in that case.
		if ri.idx.Team != string(g.Team) || ri.idx.G != g.Gen {
			return ErrLeaseLost
		}
		ts.led.prune(now, q.p)
		h, ok := ts.led.renew(g.Resource, g.Key, g.Gen, now, q.cfg.SessionLease)
		if !ok {
			return ErrLeaseLost
		}
		if err := ts.save(ctx, tx); err != nil {
			return err
		}
		ri.idx.Exp = h.Exp
		if err := ri.save(ctx, tx); err != nil {
			return err
		}
		out = g
		out.Expires = h.Exp
		out.New = false
		return nil
	})
	if err != nil {
		return Grant{}, err
	}
	return out, nil
}

// Release gives a session's slot back. It is idempotent, and a grant of an older generation releases nothing.
func (q *Quota) Release(ctx context.Context, g Grant) error {
	if err := validGrant(g, ResourceSession); err != nil {
		return err
	}
	reqID := reqRowID(g.Key)
	return q.tx(ctx, []string{string(g.Team), reqID}, func(ctx context.Context, tx store.Txn) error {
		now := q.d.Now().UTC()
		ts, err := loadTeam(ctx, tx, g.Team)
		if err != nil {
			return err
		}
		ts.led.prune(now, q.p)
		ts.led.release(g.Resource, g.Key, g.Gen)
		err = ts.save(ctx, tx)
		if err != nil {
			return err
		}
		ri, err := loadReq(ctx, tx, reqID)
		if err != nil {
			return err
		}
		if ri.idx.Team == string(g.Team) && ri.idx.G == g.Gen {
			ri.idx = &reqIndex{}
			return ri.save(ctx, tx)
		}
		return nil
	})
}

// WithdrawSession removes a request from the queue of the team that pays for repo. It is idempotent.
func (q *Quota) WithdrawSession(ctx context.Context, repo forge.RepoID, requestID string) error {
	if err := validRepo(repo); err != nil {
		return err
	}
	if err := validRequestID(requestID); err != nil {
		return err
	}
	quotas, err := q.quotas(ctx)
	if err != nil {
		return err
	}
	return q.withdraw(ctx, ChargeFor(quotas, repo).Team, ResourceSession, requestID)
}

// WithdrawCIRun removes a change from the CI queue of the team that pays for its repo. It is idempotent.
func (q *Quota) WithdrawCIRun(ctx context.Context, run CIRun) error {
	if err := validRun(run); err != nil {
		return err
	}
	quotas, err := q.quotas(ctx)
	if err != nil {
		return err
	}
	return q.withdraw(ctx, ChargeFor(quotas, run.Repo).Team, ResourceCIRun, ciRowID(run)[len("ci:"):])
}

func (q *Quota) withdraw(ctx context.Context, team Team, r Resource, key string) error {
	return q.tx(ctx, []string{string(team)}, func(ctx context.Context, tx store.Txn) error {
		now := q.d.Now().UTC()
		ts, err := loadTeam(ctx, tx, team)
		if err != nil {
			return err
		}
		ts.led.prune(now, q.p)
		ts.led.withdraw(r, key)
		return ts.save(ctx, tx)
	})
}

// ChargeCIRun counts one CI trigger of a change and takes, or extends, the change's CI-run slot. The order is the
// rate check, then the slot: a rate-limited trigger writes nothing and takes no queue place, and a queued one is not
// counted. Over the hourly limit it returns a *RateLimitedError, over the team's CI-run limit a *QueuedError.
func (q *Quota) ChargeCIRun(ctx context.Context, run CIRun) (Grant, error) {
	if err := validRun(run); err != nil {
		return Grant{}, err
	}
	quotas, err := q.quotas(ctx)
	if err != nil {
		return Grant{}, err
	}
	charge := ChargeFor(quotas, run.Repo)
	rowID := ciRowID(run)
	key := rowID[len("ci:"):]
	var (
		grant Grant
		rl    *RateLimitedError
		qe    *QueuedError
	)
	err = q.tx(ctx, []string{string(charge.Team), rowID}, func(ctx context.Context, tx store.Txn) error {
		grant, rl, qe = Grant{}, nil, nil
		now := q.d.Now().UTC()
		ci, lerr := loadCI(ctx, tx, rowID, string(run.Repo))
		if lerr != nil {
			return lerr
		}
		ci.led.prune(now)
		if n, first := ci.led.window(); n >= quotas.CIRunsPerPRPerHour {
			rl = &RateLimitedError{Repo: run.Repo, Change: run.Change, Limit: quotas.CIRunsPerPRPerHour, RetryAt: first.Add(time.Hour)}
			return nil
		}
		var serr error
		if grant, qe, serr = q.takeCISlot(ctx, tx, ci, charge, key, now); serr != nil || qe != nil {
			return serr
		}
		ci.led.Seq++
		ci.led.Triggers = append(ci.led.Triggers, trigger{ID: ci.led.Seq, At: now})
		grant.TriggerID = ci.led.Seq
		return ci.save(ctx, tx)
	})
	switch {
	case err != nil:
		return Grant{}, err
	case rl != nil:
		return Grant{}, rl
	case qe != nil:
		return Grant{}, qe
	}
	return grant, nil
}

// RefundCIRun takes back a trigger that never reached CI: it removes the trigger from the window and gives up the
// charge's share of the slot, releasing the slot when no charge is left. A trigger that is no longer in the window
// was refunded already, so it is a no-op, which makes the refund idempotent.
func (q *Quota) RefundCIRun(ctx context.Context, g Grant) error {
	if err := validGrant(g, ResourceCIRun); err != nil {
		return err
	}
	if g.TriggerID == 0 {
		return invalidf("grant has no trigger")
	}
	rowID := "ci:" + g.Key
	return q.tx(ctx, []string{string(g.Team), rowID}, func(ctx context.Context, tx store.Txn) error {
		now := q.d.Now().UTC()
		ci, err := loadCI(ctx, tx, rowID, "")
		if err != nil {
			return err
		}
		if ci.ver == 0 {
			return nil
		}
		i := -1
		for j, t := range ci.led.Triggers {
			if t.ID == g.TriggerID {
				i = j
			}
		}
		if i < 0 {
			return nil
		}
		ci.led.Triggers = append(ci.led.Triggers[:i], ci.led.Triggers[i+1:]...)
		if ci.led.Team == string(g.Team) && ci.led.G == g.Gen && ci.led.Live > 0 {
			ci.led.Live--
			if ci.led.Live == 0 {
				ts, err := loadTeam(ctx, tx, g.Team)
				if err != nil {
					return err
				}
				ts.led.prune(now, q.p)
				ts.led.release(ResourceCIRun, g.Key, g.Gen)
				if err := ts.save(ctx, tx); err != nil {
					return err
				}
				ci.led.Team, ci.led.G = "", 0
			}
		}
		return ci.save(ctx, tx)
	})
}

// takeCISlot gives the change a CI-run slot and saves the team row. A change keeps the slot it already holds, on the
// team that granted it, even if its repo was charged to another team since: that charge extends the lease and shares
// the slot. Otherwise it takes a slot on the team that pays for the repo now, or queues there. A queued change returns
// its *QueuedError with the waiter saved and nothing else written. The caller saves the ci-rate row.
func (q *Quota) takeCISlot(ctx context.Context, tx store.Txn, ci *ciState, charge Charge, key string, now time.Time) (Grant, *QueuedError, error) {
	var ts *teamState
	if ci.led.Team != "" {
		held, err := loadTeam(ctx, tx, Team(ci.led.Team))
		if err != nil {
			return Grant{}, nil, err
		}
		held.led.prune(now, q.p)
		if i := held.led.holderIdx(ResourceCIRun, key); i >= 0 && held.led.Holders[i].G == ci.led.G {
			held.led.Holders[i].Exp = now.Add(q.cfg.CIRunLease)
			ci.led.Live++
			g := Grant{Team: held.id, Resource: ResourceCIRun, Key: key, Gen: ci.led.G, Expires: held.led.Holders[i].Exp}
			return g, nil, held.save(ctx, tx)
		}
		if held.id == charge.Team {
			ts = held
		}
	}
	if ts == nil {
		var err error
		if ts, err = loadTeam(ctx, tx, charge.Team); err != nil {
			return Grant{}, nil, err
		}
		ts.led.prune(now, q.p)
	}
	p := q.p
	p.lease = q.cfg.CIRunLease
	o := ts.led.acquire(ResourceCIRun, key, charge.Limit.CIRuns, now, p)
	if err := ts.save(ctx, tx); err != nil {
		return Grant{}, nil, err
	}
	if !o.granted {
		return Grant{}, q.queued(charge.Team, ResourceCIRun, charge.Limit.CIRuns, o), nil
	}
	ci.led.Team, ci.led.G, ci.led.Live = string(ts.id), o.h.G, 1
	return Grant{Team: ts.id, Resource: ResourceCIRun, Key: key, Gen: o.h.G, Expires: o.h.Exp, New: o.isNew}, nil, nil
}
