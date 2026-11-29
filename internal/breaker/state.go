// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/store"
)

// fullSHA is a full commit ID, SHA-1 or SHA-256, in lowercase hex.
var fullSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// rowID is the ID of a change's breaker row: a digest of the repository and the change's node ID, each
// length-prefixed so no two pairs share an ID.
func rowID(repo forge.RepoID, node string) string {
	var buf []byte
	for _, f := range [...]string{"lightsout.breaker.v1", string(repo), node} {
		buf = binary.AppendUvarint(buf, uint64(len(f)))
		buf = append(buf, f...)
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:])
}

// encode returns the row payload. It refuses a state that decode would refuse ([ErrCorrupt]), and [ErrStateFull] when
// the payload passes the store's bound.
func encode(s *state) (json.RawMessage, error) {
	s.V = stateVersion
	if err := s.validate(); err != nil {
		return nil, err // nothing unreadable is ever written
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // so the size bound of a maximal state holds
	if err := enc.Encode(s); err != nil {
		return nil, fmt.Errorf("encode breaker state: %w", err)
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(raw) > store.MaxPayloadBytes {
		return nil, fmt.Errorf("%w: payload is %d bytes", ErrStateFull, len(raw))
	}
	return raw, nil
}

func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}

// decode parses and validates a row payload. Anything it does not recognize is [ErrCorrupt]: the breaker fails closed
// rather than guess.
func decode(raw []byte) (state, error) {
	var s state
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return state{}, corrupt("decode: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return state{}, corrupt("trailing data")
	}
	if err := s.validate(); err != nil {
		return state{}, err
	}
	return s, nil
}

// validDigest reports whether k is an execution key: 32 lowercase hex characters.
func validDigest(k string) bool {
	return len(k) == 32 && !strings.ContainsFunc(k, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') })
}

func validCount(n int) bool { return n >= 0 && n <= maxCount }

func validHeadOrEmpty(h string) bool { return h == "" || fullSHA.MatchString(h) }

func (s *state) validate() error {
	switch {
	case s.V != stateVersion:
		return corrupt("version %d", s.V)
	case !validHeadOrEmpty(s.Head):
		return corrupt("head")
	case (s.Head == "") != (s.HeadSeq == 0):
		return corrupt("head sequence")
	case s.Head == "" && (s.HeadProgress || s.HeadSettled || s.HeadGreen || s.HeadCounted):
		return corrupt("head flags")
	case (s.HeadGreen || s.HeadCounted) && !s.HeadSettled:
		return corrupt("head flags")
	case !validCount(s.Iterations) || !validCount(s.NoProgress):
		return corrupt("count out of range")
	case len(s.Gates) > maxGates:
		return corrupt("%d gates", len(s.Gates))
	case (s.Stopped || s.Escalated) && s.Trip == nil:
		return corrupt("flags without a trip")
	}
	fails := 0
	for i := range s.Gates {
		g := &s.Gates[i]
		switch {
		case !validGateKey(g.Key.key()):
			return corrupt("gate key")
		case slices.ContainsFunc(s.Gates[:i], func(o gateState) bool { return o.Key == g.Key }):
			return corrupt("duplicate gate")
		case !validCount(g.Flakes):
			return corrupt("gate count out of range")
		case g.PassSeq > s.HeadSeq || g.FailSeq > s.HeadSeq || g.FlakeSeq > s.HeadSeq:
			return corrupt("gate head sequence")
		case g.LastPassKey != "" && !validDigest(g.LastPassKey):
			return corrupt("last pass key")
		case g.LastPassAt < 0:
			return corrupt("last pass time")
		}
		fails += len(g.Fails) + len(g.Cleared)
		if fails > maxTotalFails {
			return corrupt("more than %d failures", maxTotalFails)
		}
		for j, f := range g.Fails {
			if !validDigest(f.Key) || f.At < 0 ||
				slices.ContainsFunc(g.Fails[:j], func(o failState) bool { return o.Key == f.Key }) {
				return corrupt("failures")
			}
		}
		for j, k := range g.Cleared {
			if !validDigest(k) || slices.Contains(g.Cleared[:j], k) ||
				slices.ContainsFunc(g.Fails, func(f failState) bool { return f.Key == k }) {
				return corrupt("cleared failures")
			}
		}
	}
	if t := s.Trip; t != nil {
		if err := t.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (t *tripState) validate() error {
	if len(t.Reasons) == 0 || len(t.Reasons) > 4 {
		return corrupt("trip reasons")
	}
	for i, r := range t.Reasons {
		if !Reason(r).known() || slices.Contains(t.Reasons[:i], r) {
			return corrupt("trip reason")
		}
	}
	switch {
	case !validHeadOrEmpty(t.Head):
		return corrupt("trip head")
	case t.Gate != nil && !validGateKey(t.Gate.key()):
		return corrupt("trip gate")
	case !validCount(t.Count) || !validCount(t.Limit) || !validCount(t.Factor):
		return corrupt("trip count out of range")
	case len(t.PlanRevision) > maxKeyField || !printable(t.PlanRevision, true):
		return corrupt("trip plan revision")
	case len(t.Over) > 3:
		return corrupt("trip dimensions")
	case t.Number < 1 || t.Number > math.MaxInt32:
		return corrupt("trip number")
	case t.Feature == "" || len(t.Feature) > maxNodeBytes || !printable(t.Feature, false):
		return corrupt("trip feature")
	case t.Node == "" || len(t.Node) > maxNodeBytes || !printable(t.Node, false):
		return corrupt("trip node")
	}
	for _, o := range t.Over {
		if d := cost.Dimension(o); d != cost.DimTokens && d != cost.DimGPUSeconds && d != cost.DimCIMinutes {
			return corrupt("trip dimension")
		}
	}
	return nil
}

// statusOf returns a deep copy of s as the change's status.
func statusOf(c Change, s *state) Status {
	out := Status{Change: c, Iterations: s.Iterations, NoProgress: s.NoProgress, Stopped: s.Stopped, Escalated: s.Escalated}
	for i := range s.Gates {
		g := &s.Gates[i]
		out.Gates = append(out.Gates, GateStatus{Key: g.Key.key(), Passed: g.Passed, Streak: len(g.Fails), Flakes: g.Flakes})
	}
	if t := s.Trip; t != nil {
		tr := &Trip{At: t.At, Head: t.Head, Count: t.Count, Limit: t.Limit, PlanRevision: t.PlanRevision, Factor: t.Factor}
		for _, r := range t.Reasons {
			tr.Reasons = append(tr.Reasons, Reason(r))
		}
		for _, o := range t.Over {
			tr.Over = append(tr.Over, cost.Dimension(o))
		}
		if t.Gate != nil {
			g := t.Gate.key()
			tr.Gate = &g
		}
		out.Trip = tr
	}
	return out
}
