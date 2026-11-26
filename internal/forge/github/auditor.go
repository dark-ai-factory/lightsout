// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// AuditorPermissions are the permissions of the ruleset-auditor App's token (#25): administration:write, which
// GitHub requires to show a ruleset's bypass_actors, and nothing else. Only the install-check component holds the
// auditor's key. The permission is write only because GitHub ties the list to it: RulesAuditor never writes, and
// refuses to.
func AuditorPermissions() map[string]string {
	return map[string]string{"administration": levelWrite}
}

// ErrAuditorReadOnly is returned, before anything is sent, when a request that is not a GET reaches the auditor's
// transport (SEC-2, #25).
var ErrAuditorReadOnly = errors.New("github: the ruleset auditor is read-only")

// AuditorConfig configures a [RulesAuditor]. TokenProvider must mint the ruleset-auditor App's token (see
// [AuditorPermissions]), never the factory's.
type AuditorConfig struct {
	BaseURL       string
	TokenProvider TokenProvider
	HTTPClient    *http.Client
	Clock         func() time.Time
	Logger        *slog.Logger
}

// RulesAuditor reads branch rules, with the bypass list, through the ruleset-auditor App (#25). Its only method is
// BranchRules. It is deliberately not a CheckWriter, IssueWriter, MergeQueue or BranchPusher, and its transport
// refuses every method but GET. The caller audits every use (WI-18 AuditedRules).
type RulesAuditor struct {
	c *Client
}

var _ forge.RulesReader = (*RulesAuditor)(nil)

// getOnly is a transport that sends GET requests and nothing else.
type getOnly struct{ inner http.RoundTripper }

func (g getOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, ErrAuditorReadOnly)
	}
	inner := g.inner
	if inner == nil {
		inner = http.DefaultTransport
	}
	return inner.RoundTrip(req)
}

// NewRulesAuditor builds the auditor client.
func NewRulesAuditor(cfg AuditorConfig) (*RulesAuditor, error) {
	if cfg.TokenProvider == nil {
		return nil, errors.New("github: the rules auditor needs a TokenProvider")
	}
	hc := &http.Client{Transport: getOnly{}}
	if cfg.HTTPClient != nil {
		hc.Timeout, hc.Jar = cfg.HTTPClient.Timeout, cfg.HTTPClient.Jar
		hc.Transport = getOnly{inner: cfg.HTTPClient.Transport}
	}
	c, err := New(Config{BaseURL: cfg.BaseURL, HTTPClient: hc, Tokens: cfg.TokenProvider, Clock: cfg.Clock, Logger: cfg.Logger})
	if err != nil {
		return nil, fmt.Errorf("build rules auditor: %w", err)
	}
	return &RulesAuditor{c: c}, nil
}

// BranchRules implements [forge.RulesReader] with the auditor's token, so a ruleset's bypass list is shown.
func (a *RulesAuditor) BranchRules(ctx context.Context, repo forge.RepoID, branch string) (forge.BranchRules, error) {
	return a.c.BranchRules(ctx, repo, branch)
}
