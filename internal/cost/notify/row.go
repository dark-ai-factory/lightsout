// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/elliott-davis/lightsout/internal/store"
)

// rowVersion is the schema version of a cost-notice row's payload.
const rowVersion = 1

// maxBodyBytes bounds a stored comment body.
const maxBodyBytes = 64 << 10

// Scopes of a notice.
const (
	scopeFeature = "feature"
	scopeTeam    = "team"
	scopeReport  = "report"
)

// States of a notice.
const (
	statePending = "pending"
	statePosted  = "posted"
)

// ErrBadRow means a cost-notice row is not one this version understands.
var ErrBadRow = errors.New("notify: unreadable cost-notice row")

// payload is the payload of a cost-notice row (version 1). It is decoded strictly. Repo and Number name the issue the
// body was rendered for, so a body is posted only on that issue as it still lives (SEC-10).
//
// The body is rendered once, when the row is created, and posted exactly as stored: a retry never re-renders, so
// usage that grew or an ideator that was renamed in between cannot change what the comment says or make a second,
// different comment.
type payload struct {
	Scope        string            `json:"scope"`
	Node         string            `json:"node"`
	Repo         string            `json:"repo"`
	Number       int               `json:"number"`
	Team         string            `json:"team"`
	Period       string            `json:"period"`
	PlanRevision string            `json:"plan_revision"`
	Milestone    string            `json:"milestone"`
	State        string            `json:"state"`
	Body         string            `json:"body"`
	LeaseUntil   time.Time         `json:"lease_until"`
	CommentID    string            `json:"comment_id"`
	Attrs        map[string]string `json:"attrs"`
}

var periodPattern = regexp.MustCompile(`^\d{4}-(0[1-9]|1[012])$`)

// check enforces the invariants of a decoded payload.
func (p *payload) check() error {
	switch {
	case p.Scope != scopeFeature && p.Scope != scopeTeam && p.Scope != scopeReport:
		return fmt.Errorf("%w: scope", ErrBadRow)
	case p.State != statePending && p.State != statePosted:
		return fmt.Errorf("%w: state", ErrBadRow)
	case p.Node == "" || len(p.Node) > store.MaxKeyBytes:
		return fmt.Errorf("%w: node", ErrBadRow)
	case p.Repo == "" || p.Number <= 0:
		return fmt.Errorf("%w: repo or number", ErrBadRow)
	case p.Body == "" || len(p.Body) > maxBodyBytes:
		return fmt.Errorf("%w: body", ErrBadRow)
	case p.Scope == scopeTeam && (p.Team == "" || !periodPattern.MatchString(p.Period)):
		return fmt.Errorf("%w: team or period", ErrBadRow)
	}
	return nil
}

func decodeRow(r store.Row) (payload, error) {
	var p payload
	if r.Kind != store.KindCostNotice || r.SchemaVersion != rowVersion {
		return p, fmt.Errorf("%w: kind or schema version", ErrBadRow)
	}
	if err := json.Unmarshal(r.Payload, &p, json.RejectUnknownMembers(true)); err != nil {
		return p, fmt.Errorf("%w: %w", ErrBadRow, err)
	}
	if err := p.check(); err != nil {
		return p, err
	}
	return p, nil
}

// storeRow renders the payload as a row. repo is the issue's repo for a feature notice or a report, and the team key
// for a team notice.
func (p *payload) storeRow(id, repo string) (store.Row, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return store.Row{}, fmt.Errorf("encode cost-notice row: %w", err)
	}
	return store.Row{Kind: store.KindCostNotice, ID: id, Repo: repo, SchemaVersion: rowVersion, Payload: raw}, nil
}

// noticeID is the row ID: 64 hex digits of a digest over length-prefixed fields, so the length of a node ID or a
// team key cannot overflow the store's key bound and no two keys share an ID.
func noticeID(scope, who, period, milestone string) string {
	var n [binary.MaxVarintLen64]byte
	h := sha256.New()
	for _, f := range []string{"lightsout.cost.notice.v1", scope, who, period, milestone} {
		h.Write(n[:binary.PutUvarint(n[:], uint64(len(f)))])
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}
