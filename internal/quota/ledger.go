// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/store"
)

// SchemaVersion is the payload version of both row kinds.
const SchemaVersion = 1

// The ledger functions are pure: no I/O, and the clock is passed in.

// holder is a live slot. G is the generation that fences it: the ledger's seq when it was granted.
type holder struct {
	R     Resource  `json:"r"`
	K     string    `json:"k"`
	G     uint64    `json:"g"`
	Since time.Time `json:"since"`
	Exp   time.Time `json:"exp"`
}

// waiter is a request in the FIFO queue. Seen is when it last asked, and it expires QueueTTL after.
type waiter struct {
	R    Resource  `json:"r"`
	K    string    `json:"k"`
	Enq  time.Time `json:"enq"`
	Seen time.Time `json:"seen"`
}

// teamLedger is the payload of a quota row: {"seq":n,"holders":[...],"queue":[...]}.
type teamLedger struct {
	Seq     uint64   `json:"seq"`
	Holders []holder `json:"holders"`
	Queue   []waiter `json:"queue"`
}

// trigger is one CI trigger of a change. ID is the ci-rate row's seq when it was recorded.
type trigger struct {
	ID uint64    `json:"id"`
	At time.Time `json:"at"`
}

// ciLedger is the payload of a ci-rate row: {"seq":n,"triggers":[...],"team":"","g":0,"live":0}. Team and G name
// the team slot the change's CI runs share, and Live counts the triggers that still hold it.
type ciLedger struct {
	Seq      uint64    `json:"seq"`
	Triggers []trigger `json:"triggers"`
	Team     string    `json:"team"`
	G        uint64    `json:"g"`
	Live     int       `json:"live"`
}

// reqIndex is the payload of a request-index row: {"team":"","g":0,"exp":"..."}. It names the team slot a session
// request holds, fenced by the slot's generation, so the same request ID cannot hold slots on two teams. An empty Team
// is a cleared entry.
type reqIndex struct {
	Team string    `json:"team"`
	G    uint64    `json:"g"`
	Exp  time.Time `json:"exp"`
}

// policy is the part of Config the ledger needs.
type policy struct {
	lease      time.Duration
	queueTTL   time.Duration
	poll       time.Duration
	maxWaiters int
}

func corruptf(what, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %s", ErrCorrupt, what, fmt.Sprintf(format, args...))
}

func strictDecode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

func validKey(r Resource, k string) bool {
	switch r {
	case ResourceSession:
		return requestIDPattern.MatchString(k)
	case ResourceCIRun:
		return ciKeyPattern.MatchString(k)
	}
	return false
}

// decodeTeam decodes and checks the payload of a quota row.
func decodeTeam(team Team, row store.Row) (*teamLedger, error) {
	what := "quota row " + string(team)
	if !validTeam(string(team)) {
		return nil, corruptf(what, "team key is malformed")
	}
	if row.SchemaVersion != SchemaVersion {
		return nil, corruptf(what, "schema version %d", row.SchemaVersion)
	}
	var l teamLedger
	if err := strictDecode(row.Payload, &l); err != nil {
		return nil, corruptf(what, "decode: %v", err)
	}
	type key struct {
		r Resource
		k string
	}
	holders := map[key]bool{}
	for _, h := range l.Holders {
		if !validKey(h.R, h.K) {
			return nil, corruptf(what, "holder resource or key out of bounds")
		}
		if holders[key{h.R, h.K}] {
			return nil, corruptf(what, "duplicate holder")
		}
		holders[key{h.R, h.K}] = true
		if h.G == 0 || h.G > l.Seq {
			return nil, corruptf(what, "holder generation %d beyond seq %d", h.G, l.Seq)
		}
		if h.Since.IsZero() || h.Exp.IsZero() {
			return nil, corruptf(what, "holder without times")
		}
	}
	waiters := map[key]bool{}
	for _, w := range l.Queue {
		if !validKey(w.R, w.K) {
			return nil, corruptf(what, "waiter resource or key out of bounds")
		}
		if waiters[key{w.R, w.K}] {
			return nil, corruptf(what, "duplicate waiter")
		}
		waiters[key{w.R, w.K}] = true
		if holders[key{w.R, w.K}] {
			return nil, corruptf(what, "key is both holder and waiter")
		}
		if w.Enq.IsZero() || w.Seen.IsZero() {
			return nil, corruptf(what, "waiter without times")
		}
	}
	return &l, nil
}

// encode returns the canonical payload: empty lists, never null, and times in UTC.
func (l *teamLedger) encode() ([]byte, error) {
	c := *l
	c.Holders = slices.Clone(l.Holders)
	if c.Holders == nil {
		c.Holders = []holder{}
	}
	c.Queue = slices.Clone(l.Queue)
	if c.Queue == nil {
		c.Queue = []waiter{}
	}
	for i := range c.Holders {
		c.Holders[i].Since, c.Holders[i].Exp = c.Holders[i].Since.UTC(), c.Holders[i].Exp.UTC()
	}
	for i := range c.Queue {
		c.Queue[i].Enq, c.Queue[i].Seen = c.Queue[i].Enq.UTC(), c.Queue[i].Seen.UTC()
	}
	return json.Marshal(c)
}

// decodeReq decodes and checks the payload of a request-index row. It is never a team ledger.
func decodeReq(id string, row store.Row) (*reqIndex, error) {
	what := "request index row " + id
	if row.SchemaVersion != SchemaVersion {
		return nil, corruptf(what, "schema version %d", row.SchemaVersion)
	}
	var x reqIndex
	if err := strictDecode(row.Payload, &x); err != nil {
		return nil, corruptf(what, "decode: %v", err)
	}
	switch {
	case x.Team != "" && !validTeam(x.Team):
		return nil, corruptf(what, "team is malformed")
	case x.Team != "" && (x.G == 0 || x.Exp.IsZero()):
		return nil, corruptf(what, "entry without generation or expiry")
	case x.Team == "" && (x.G != 0 || !x.Exp.IsZero()):
		return nil, corruptf(what, "cleared entry with content")
	}
	return &x, nil
}

func (x *reqIndex) encode() ([]byte, error) {
	c := *x
	if c.Team != "" {
		c.Exp = c.Exp.UTC()
	}
	return json.Marshal(c)
}

// decodeCI decodes and checks the payload of a ci-rate row.
func decodeCI(id string, row store.Row) (*ciLedger, error) {
	what := "ci-rate row " + id
	if row.SchemaVersion != SchemaVersion {
		return nil, corruptf(what, "schema version %d", row.SchemaVersion)
	}
	var l ciLedger
	if err := strictDecode(row.Payload, &l); err != nil {
		return nil, corruptf(what, "decode: %v", err)
	}
	ids := map[uint64]bool{}
	for _, t := range l.Triggers {
		if t.ID == 0 || t.ID > l.Seq || ids[t.ID] || t.At.IsZero() {
			return nil, corruptf(what, "trigger %d out of bounds", t.ID)
		}
		ids[t.ID] = true
	}
	switch {
	case l.Team != "" && !validTeam(l.Team):
		return nil, corruptf(what, "team is malformed")
	case l.Live < 0:
		return nil, corruptf(what, "live count %d", l.Live)
	case l.Team == "" && (l.G != 0 || l.Live != 0):
		return nil, corruptf(what, "slot without a team")
	case l.Team != "" && (l.G == 0 || l.Live == 0):
		return nil, corruptf(what, "slot without generation or live count")
	}
	return &l, nil
}

func (l *ciLedger) encode() ([]byte, error) {
	c := *l
	c.Triggers = slices.Clone(l.Triggers)
	if c.Triggers == nil {
		c.Triggers = []trigger{}
	}
	for i := range c.Triggers {
		c.Triggers[i].At = c.Triggers[i].At.UTC()
	}
	return json.Marshal(c)
}

// prune drops holders whose lease ended and waiters not seen for the queue TTL.
func (l *teamLedger) prune(now time.Time, p policy) {
	l.Holders = slices.DeleteFunc(l.Holders, func(h holder) bool { return !h.Exp.After(now) })
	l.Queue = slices.DeleteFunc(l.Queue, func(w waiter) bool { return !w.Seen.Add(p.queueTTL).After(now) })
}

// prune drops triggers that left the one-hour window. A trigger dated in the future is kept, so a clock that ran
// ahead cannot be used to shed the count.
func (l *ciLedger) prune(now time.Time) {
	cut := now.Add(-time.Hour)
	l.Triggers = slices.DeleteFunc(l.Triggers, func(t trigger) bool { return !t.At.After(cut) })
}

// window returns how many triggers are counted and the earliest of them.
func (l *ciLedger) window() (int, time.Time) {
	var first time.Time
	for _, t := range l.Triggers {
		if first.IsZero() || t.At.Before(first) {
			first = t.At
		}
	}
	return len(l.Triggers), first
}

func (l *teamLedger) holderIdx(r Resource, k string) int {
	return slices.IndexFunc(l.Holders, func(h holder) bool { return h.R == r && h.K == k })
}

func (l *teamLedger) waiterIdx(r Resource, k string) int {
	return slices.IndexFunc(l.Queue, func(w waiter) bool { return w.R == r && w.K == k })
}

func (l *teamLedger) holdersOf(r Resource) int {
	n := 0
	for _, h := range l.Holders {
		if h.R == r {
			n++
		}
	}
	return n
}

func (l *teamLedger) waitersOf(r Resource) int {
	n := 0
	for _, w := range l.Queue {
		if w.R == r {
			n++
		}
	}
	return n
}

// outcome is the result of acquire.
type outcome struct {
	granted  bool
	h        holder // the holder, when granted
	isNew    bool   // the call took the slot
	position int    // 1-based, when queued
	full     bool   // the queue is at its bound, and nothing was enqueued
}

// acquire gives (r, k) a slot if the team has one free and the key is within the free count at the head of the
// queue, else queues it. Call it on a pruned ledger.
func (l *teamLedger) acquire(r Resource, k string, limit int, now time.Time, p policy) outcome {
	if i := l.holderIdx(r, k); i >= 0 {
		return outcome{granted: true, h: l.Holders[i]}
	}
	if i := l.waiterIdx(r, k); i >= 0 {
		l.Queue[i].Seen = now
	} else {
		// A full queue still takes a request that fits the free slots: everything ahead of it fits too.
		if n := l.waitersOf(r); n >= p.maxWaiters && n >= limit-l.holdersOf(r) {
			return outcome{full: true}
		}
		l.Queue = append(l.Queue, waiter{R: r, K: k, Enq: now, Seen: now})
	}
	idx := 0
	for _, w := range l.Queue {
		if w.R != r {
			continue
		}
		if w.K == k {
			break
		}
		idx++
	}
	if idx >= limit-l.holdersOf(r) {
		return outcome{position: idx + 1}
	}
	l.Queue = slices.DeleteFunc(l.Queue, func(w waiter) bool { return w.R == r && w.K == k })
	l.Seq++
	h := holder{R: r, K: k, G: l.Seq, Since: now, Exp: now.Add(p.lease)}
	l.Holders = append(l.Holders, h)
	return outcome{granted: true, h: h, isNew: true}
}

// renew extends the live holder (r, k) of generation g. Anything else is not a holder, whatever its key.
func (l *teamLedger) renew(r Resource, k string, g uint64, now time.Time, lease time.Duration) (holder, bool) {
	i := l.holderIdx(r, k)
	if i < 0 || l.Holders[i].G != g || !l.Holders[i].Exp.After(now) {
		return holder{}, false
	}
	l.Holders[i].Exp = now.Add(lease)
	return l.Holders[i], true
}

// release removes the holder (r, k) of generation g. A holder that is gone, or has another generation, is left alone.
func (l *teamLedger) release(r Resource, k string, g uint64) {
	l.Holders = slices.DeleteFunc(l.Holders, func(h holder) bool { return h.R == r && h.K == k && h.G == g })
}

// withdraw removes the waiter (r, k).
func (l *teamLedger) withdraw(r Resource, k string) {
	l.Queue = slices.DeleteFunc(l.Queue, func(w waiter) bool { return w.R == r && w.K == k })
}
