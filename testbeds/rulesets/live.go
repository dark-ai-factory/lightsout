// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package rulesets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
	fgh "github.com/elliott-davis/lightsout/internal/forge/github"
)

// Config names the real environment.
type Config struct {
	Repo      string // owner/name
	RepoID    int64
	ReadApp   int64
	ReadInst  int64
	WriteApp  int64
	WriteInst int64
	KeysDir   string // holds read.pem, write.pem, the snapshot and the attestation
	Ruleset   string
	Branch    string
	BaseURL   string
}

// TokenProvider is what the raw client needs from a token source.
type TokenProvider interface {
	Token(ctx context.Context) (string, error)
}

// Raw is a plain REST client. The product adapter hides the bypass list, so the testbed reads the ruleset itself,
// with a token from the same source.
type Raw struct {
	HTTP    *http.Client
	BaseURL string
	Tokens  TokenProvider
}

// Get returns the body of one GET.
func (r Raw) Get(ctx context.Context, path string) ([]byte, error) {
	tok, err := r.Tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("token for %s: %w", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(r.BaseURL, "/")+"/"+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get %s: status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// Rules is the product adapter's read of the branch rules.
type Rules interface {
	BranchRules(ctx context.Context, repo forge.RepoID, branch string) (forge.BranchRules, error)
}

// Side is everything one App token can see.
type Side struct {
	Rules    forge.BranchRules
	RulesErr error
	RawJSON  []byte
	RawErr   error
	Parsed   *Ruleset
}

// Observation is the live state as the read App and the write App see it.
type Observation struct {
	Read, Write Side
	OwnerType   string
	OwnerErr    error
}

type sideClient struct {
	rules Rules
	raw   Raw
}

// Live reads the real repository with the two Apps.
type Live struct {
	cfg         Config
	read, write sideClient
	Sleep       func(ctx context.Context, d time.Duration) error
}

// Permissions of the testbed Apps. The product's ReadPermissions asks for more than the read App holds.
func readPerms() map[string]string {
	return map[string]string{"administration": "read", "contents": "read", "metadata": "read"}
}

func writePerms() map[string]string {
	return map[string]string{"administration": "write", "contents": "read", "metadata": "read"}
}

// NewLive builds both sides through the product adapter's token sources and client.
func NewLive(cfg Config, clock func() time.Time) (*Live, error) {
	mk := func(keyFile string, app, inst int64, perms map[string]string) (sideClient, error) {
		pem, err := os.ReadFile(filepath.Join(cfg.KeysDir, keyFile))
		if err != nil {
			return sideClient{}, fmt.Errorf("read %s: %w", keyFile, err)
		}
		key, err := fgh.ParsePrivateKey(pem)
		if err != nil {
			return sideClient{}, fmt.Errorf("parse %s: %w", keyFile, err)
		}
		ts, err := fgh.NewTokenSources(fgh.TokenConfig{AppID: strconv.FormatInt(app, 10), Key: key, BaseURL: cfg.BaseURL, Clock: clock})
		if err != nil {
			return sideClient{}, fmt.Errorf("token sources for app %d: %w", app, err)
		}
		src, err := ts.Source(fgh.TokenSpec{InstallationID: inst, RepoIDs: []int64{cfg.RepoID}, Permissions: perms})
		if err != nil {
			return sideClient{}, fmt.Errorf("token source for app %d: %w", app, err)
		}
		c, err := fgh.New(fgh.Config{BaseURL: cfg.BaseURL, Tokens: src, Clock: clock})
		if err != nil {
			return sideClient{}, fmt.Errorf("client for app %d: %w", app, err)
		}
		return sideClient{rules: c, raw: Raw{HTTP: &http.Client{Timeout: 30 * time.Second}, BaseURL: cfg.BaseURL, Tokens: src}}, nil
	}
	r, err := mk("read.pem", cfg.ReadApp, cfg.ReadInst, readPerms())
	if err != nil {
		return nil, err
	}
	w, err := mk("write.pem", cfg.WriteApp, cfg.WriteInst, writePerms())
	if err != nil {
		return nil, err
	}
	return &Live{cfg: cfg, read: r, write: w, Sleep: sleepCtx}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait: %w", ctx.Err())
	case <-t.C:
		return nil
	}
}

func (l *Live) observeSide(ctx context.Context, s sideClient) Side {
	var out Side
	out.Rules, out.RulesErr = s.rules.BranchRules(ctx, forge.RepoID(strconv.FormatInt(l.cfg.RepoID, 10)), l.cfg.Branch)
	out.RawJSON, out.RawErr = l.rawRuleset(ctx, s.raw)
	if out.RawErr == nil {
		out.Parsed, out.RawErr = ParseRuleset(out.RawJSON)
	}
	return out
}

func (l *Live) rawRuleset(ctx context.Context, r Raw) ([]byte, error) {
	list, err := r.Get(ctx, "repos/"+l.cfg.Repo+"/rulesets")
	if err != nil {
		return nil, err
	}
	id, err := FindRuleset(list, l.cfg.Ruleset)
	if err != nil {
		return nil, err
	}
	return r.Get(ctx, fmt.Sprintf("repos/%s/rulesets/%d", l.cfg.Repo, id))
}

// Observe reads the live state with both Apps and looks up the owner type with the read token.
func (l *Live) Observe(ctx context.Context) (Observation, error) {
	if err := ctx.Err(); err != nil {
		return Observation{}, fmt.Errorf("observe: %w", err)
	}
	obs := Observation{Read: l.observeSide(ctx, l.read), Write: l.observeSide(ctx, l.write)}
	body, err := l.read.raw.Get(ctx, "repos/"+l.cfg.Repo)
	if err != nil {
		obs.OwnerErr = err
		return obs, nil
	}
	var repo struct {
		Owner struct {
			Type string `json:"type"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(body, &repo); err != nil {
		obs.OwnerErr = fmt.Errorf("decode repo: %w", err)
		return obs, nil
	}
	obs.OwnerType = repo.Owner.Type
	return obs, nil
}

const (
	pollInterval = time.Second
	pollWindow   = 15 * time.Second
)

// WaitRuleset polls the raw ruleset with the write token until it reflects want, for up to 15 seconds.
func (l *Live) WaitRuleset(ctx context.Context, want map[string]any) error {
	return Poll(ctx, int(pollWindow/pollInterval), pollInterval, l.Sleep, func(ctx context.Context) (bool, error) {
		raw, err := l.rawRuleset(ctx, l.write.raw)
		if err != nil {
			return false, err
		}
		return Matches(raw, want), nil
	})
}

// ErrPollTimeout means the ruleset never reflected the change.
var ErrPollTimeout = errors.New("ruleset did not reflect the change in time")

// Poll runs check up to attempts times, sleeping between tries.
func Poll(ctx context.Context, attempts int, every time.Duration, sleep func(context.Context, time.Duration) error, check func(context.Context) (bool, error)) error {
	for i := range attempts {
		ok, err := check(ctx)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if i == attempts-1 {
			break
		}
		if err := sleep(ctx, every); err != nil {
			return err
		}
	}
	return ErrPollTimeout
}
