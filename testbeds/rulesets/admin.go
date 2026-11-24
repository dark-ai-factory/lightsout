// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package rulesets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// testbedPrefix is the only kind of repository this tool will change.
const testbedPrefix = "lightsout-testbed-"

// SnapshotFile and AttestationFile are the names, inside the config directory, of the saved original ruleset and
// of the option 2 attestation.
const (
	SnapshotFile    = "original-ruleset.json"
	AttestationFile = "attestation.json"
)

// ErrNotTestbedRepo is returned for any mutation of a repository whose name does not start with "lightsout-testbed-".
var ErrNotTestbedRepo = errors.New("refusing to mutate a repository that is not a lightsout-testbed-* repository")

// Guard is the safety rule: only a repository named lightsout-testbed-* may be mutated.
func Guard(repo string) error {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || !strings.HasPrefix(name, testbedPrefix) || strings.ContainsAny(name, "/?#") {
		return fmt.Errorf("%q: %w", repo, ErrNotTestbedRepo)
	}
	return nil
}

// GH runs one GitHub REST call with the human admin's own credentials. In the testbed it is the gh CLI. It stands
// in for the human admin, never for the factory.
type GH interface {
	Do(ctx context.Context, method, path string, body []byte) ([]byte, error)
}

// ExecGH is the gh CLI.
type ExecGH struct{ Bin string }

// Do runs `gh api -X METHOD path`, sending body on stdin when there is one.
func (e ExecGH) Do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	bin := e.Bin
	if bin == "" {
		bin = "gh"
	}
	args := []string{"api", "-X", method, path}
	if body != nil {
		args = append(args, "--input", "-")
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	if body != nil {
		cmd.Stdin = bytes.NewReader(body)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("gh api %s %s: %w: %s", method, path, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// Attestation is what a human admin records at install for option 2.
type Attestation struct {
	Repo          string    `json:"repo"`
	Ruleset       string    `json:"ruleset"`
	RulesetID     int64     `json:"ruleset_id"`
	FullDigest    string    `json:"full_digest"`
	VisibleDigest string    `json:"visible_digest"`
	AgentBypass   bool      `json:"agent_bypass_at_export"`
	At            time.Time `json:"attested_at"`
}

// Admin performs the human-admin actions.
type Admin struct {
	GH          GH
	Repo        string // owner/name
	RulesetName string
	Dir         string // holds the snapshot and the attestation
	Now         func() time.Time
	Out         io.Writer // where Drift explains its choices; nil discards
}

func (a Admin) fetch(ctx context.Context) (int64, []byte, error) {
	list, err := a.GH.Do(ctx, "GET", "repos/"+a.Repo+"/rulesets", nil)
	if err != nil {
		return 0, nil, err
	}
	id, err := FindRuleset(list, a.RulesetName)
	if err != nil {
		return 0, nil, err
	}
	raw, err := a.GH.Do(ctx, "GET", fmt.Sprintf("repos/%s/rulesets/%d", a.Repo, id), nil)
	if err != nil {
		return 0, nil, err
	}
	return id, raw, nil
}

// FindRuleset returns the ID of the named ruleset in a list response.
func FindRuleset(list []byte, name string) (int64, error) {
	var rs []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(list, &rs); err != nil {
		return 0, fmt.Errorf("decode ruleset list: %w", err)
	}
	for _, r := range rs {
		if r.Name == name {
			return r.ID, nil
		}
	}
	return 0, fmt.Errorf("no ruleset named %q", name)
}

// Snapshot saves the live ruleset as the original, if no snapshot exists yet. It reports whether it saved one.
func (a Admin) Snapshot(ctx context.Context) (bool, error) {
	if err := Guard(a.Repo); err != nil {
		return false, err
	}
	path := filepath.Join(a.Dir, SnapshotFile)
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat snapshot: %w", err)
	}
	_, raw, err := a.fetch(ctx)
	if err != nil {
		return false, fmt.Errorf("read ruleset for snapshot: %w", err)
	}
	if err := os.MkdirAll(a.Dir, 0o700); err != nil {
		return false, fmt.Errorf("create %s: %w", a.Dir, err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return false, fmt.Errorf("write snapshot: %w", err)
	}
	return true, nil
}

func (a Admin) put(ctx context.Context, id int64, body map[string]any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode ruleset: %w", err)
	}
	if _, err := a.GH.Do(ctx, "PUT", fmt.Sprintf("repos/%s/rulesets/%d", a.Repo, id), b); err != nil {
		return err
	}
	return nil
}

// Drift kinds.
const (
	DriftAgentBypass = "agent-bypass"
	DriftRuleChange  = "rule-change"
	DriftClean       = "clean"
)

// AgentActorID is the read App, which stands in for the factory's own agent App in the agent-bypass drift.
const AgentActorID int64 = 5897061

// agentActor picks the bypass entry that stands in for the factory's agent. In an organization that is the read
// App itself. GitHub refuses App bypass actors on a user-owned repo, so there it is the write role, which the
// factory's agent tokens act with.
func (a Admin) agentActor(ctx context.Context) (map[string]any, string, error) {
	raw, err := a.GH.Do(ctx, "GET", "repos/"+a.Repo, nil)
	if err != nil {
		return nil, "", err
	}
	var repo struct {
		Owner struct {
			Type string `json:"type"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(raw, &repo); err != nil {
		return nil, "", fmt.Errorf("decode repo: %w", err)
	}
	if repo.Owner.Type == "Organization" {
		return map[string]any{"actor_id": AgentActorID, "actor_type": "Integration", "bypass_mode": "always"},
			"adding the read App as an Integration bypass actor", nil
	}
	return map[string]any{"actor_id": int64(4), "actor_type": "RepositoryRole", "bypass_mode": "always"},
		`adding the write role (RepositoryRole 4) as the agent-reachable bypass: GitHub refuses App bypass actors outside an org ("Actor ... integration must be part of the ruleset source or owner organization")`, nil
}

// Drift changes the live ruleset as a human admin would, after saving the snapshot. It returns the body it PUT.
func (a Admin) Drift(ctx context.Context, kind string) (map[string]any, error) {
	if a.Out == nil {
		a.Out = io.Discard
	}
	if err := Guard(a.Repo); err != nil {
		return nil, err
	}
	if kind != DriftAgentBypass && kind != DriftRuleChange && kind != DriftClean {
		return nil, fmt.Errorf("unknown drift %q (want %s, %s or %s)", kind, DriftAgentBypass, DriftRuleChange, DriftClean)
	}
	if _, err := a.Snapshot(ctx); err != nil {
		return nil, err
	}
	id, raw, err := a.fetch(ctx)
	if err != nil {
		return nil, err
	}
	m, err := decodeMap(raw)
	if err != nil {
		return nil, err
	}
	body := Writable(m)
	switch kind {
	case DriftAgentBypass:
		actor, note, err := a.agentActor(ctx)
		if err != nil {
			return nil, err
		}
		fmt.Fprintln(a.Out, note)
		list, _ := body["bypass_actors"].([]any)
		want, _ := canonical(actor)
		for _, e := range list {
			if have, _ := canonical(e); string(have) == string(want) {
				return body, a.put(ctx, id, body) // already there; PUT keeps the call idempotent
			}
		}
		body["bypass_actors"] = append(list, actor)
	case DriftRuleChange:
		rules, _ := body["rules"].([]any)
		kept := make([]any, 0, len(rules))
		for _, r := range rules {
			if rm, ok := r.(map[string]any); ok && rm["type"] == "non_fast_forward" {
				continue
			}
			kept = append(kept, r)
		}
		body["rules"] = kept
	case DriftClean:
		body["bypass_actors"] = []any{}
	}
	return body, a.put(ctx, id, body)
}

// Restore puts back the snapshot, writing only the writable fields. It returns the body it PUT.
func (a Admin) Restore(ctx context.Context) (map[string]any, error) {
	if err := Guard(a.Repo); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(a.Dir, SnapshotFile))
	if err != nil {
		return nil, fmt.Errorf("read snapshot (nothing to restore?): %w", err)
	}
	m, err := decodeMap(raw)
	if err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	id, _, err := a.fetch(ctx)
	if err != nil {
		return nil, err
	}
	body := Writable(m)
	return body, a.put(ctx, id, body)
}

// Attest has the human export the full ruleset (the admin sees bypass_actors) and records the digests, the agent
// bypass verdict at export time and a timestamp in the attestation file.
func (a Admin) Attest(ctx context.Context) (Attestation, error) {
	id, raw, err := a.fetch(ctx)
	if err != nil {
		return Attestation{}, err
	}
	rs, err := ParseRuleset(raw)
	if err != nil {
		return Attestation{}, err
	}
	if rs.BypassActors == nil {
		return Attestation{}, errors.New("the admin export has no bypass_actors: the gh account cannot write this ruleset")
	}
	full, err := FullDigest(raw)
	if err != nil {
		return Attestation{}, err
	}
	vis, err := VisibleDigest(raw)
	if err != nil {
		return Attestation{}, err
	}
	att := Attestation{
		Repo: a.Repo, Ruleset: a.RulesetName, RulesetID: id, FullDigest: full, VisibleDigest: vis,
		AgentBypass: len(rs.AgentActors()) > 0, At: a.Now().UTC(),
	}
	b, err := json.MarshalIndent(att, "", "  ")
	if err != nil {
		return Attestation{}, fmt.Errorf("encode attestation: %w", err)
	}
	if err := os.MkdirAll(a.Dir, 0o700); err != nil {
		return Attestation{}, fmt.Errorf("create %s: %w", a.Dir, err)
	}
	if err := os.WriteFile(filepath.Join(a.Dir, AttestationFile), b, 0o600); err != nil {
		return Attestation{}, fmt.Errorf("write attestation: %w", err)
	}
	return att, nil
}

// LoadAttestation reads the attestation, or returns nil when there is none.
func LoadAttestation(dir string) (*Attestation, error) {
	b, err := os.ReadFile(filepath.Join(dir, AttestationFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read attestation: %w", err)
	}
	var att Attestation
	if err := json.Unmarshal(b, &att); err != nil {
		return nil, fmt.Errorf("decode attestation: %w", err)
	}
	return &att, nil
}
