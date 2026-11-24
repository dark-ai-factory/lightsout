// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package rulesets is the decision testbed for issue #25: how the WI-18 install check reads ruleset bypass actors.
// It is not product code. It runs four options against a real GitHub repository and prints what each one knows.
package rulesets

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// BypassActor is one entry of a ruleset's bypass list.
type BypassActor struct {
	ActorID    *int64 `json:"actor_id"`
	ActorType  string `json:"actor_type"`
	BypassMode string `json:"bypass_mode"`
}

// String is the compact form used in output.
func (b BypassActor) String() string {
	id := "-"
	if b.ActorID != nil {
		id = fmt.Sprint(*b.ActorID)
	}
	return fmt.Sprintf("%s#%s (%s)", b.ActorType, id, b.BypassMode)
}

// Ruleset is the part of GET /repos/{o}/{r}/rulesets/{id} the testbed reads. BypassActors is a pointer because
// GitHub omits it (null) for a caller without write access, which differs from an empty list.
type Ruleset struct {
	ID           int64          `json:"id"`
	Name         string         `json:"name"`
	Enforcement  string         `json:"enforcement"`
	BypassActors *[]BypassActor `json:"bypass_actors"`
	Rules        []struct {
		Type string `json:"type"`
	} `json:"rules"`
}

// ParseRuleset decodes one ruleset document.
func ParseRuleset(raw []byte) (*Ruleset, error) {
	var r Ruleset
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decode ruleset: %w", err)
	}
	return &r, nil
}

// RuleTypes returns the sorted rule types.
func (r *Ruleset) RuleTypes() []string {
	var out []string
	for _, x := range r.Rules {
		out = append(out, x.Type)
	}
	slices.Sort(out)
	return out
}

// AgentReachable reports whether a bypass entry could be used by something the factory runs. Only the admin
// repository role (5) and organization admins are human bypass. Anything else (an App, a deploy key, a team, any
// other role such as write, and any type the testbed does not know) fails closed as agent-reachable.
func (b BypassActor) AgentReachable() bool {
	switch b.ActorType {
	case "OrganizationAdmin":
		return false
	case "RepositoryRole":
		return b.ActorID == nil || *b.ActorID != 5
	}
	return true
}

// AgentActors returns the agent-reachable bypass entries.
func (r *Ruleset) AgentActors() []BypassActor { return r.filter(true) }

// HumanActors returns the human-only bypass entries (informational).
func (r *Ruleset) HumanActors() []BypassActor { return r.filter(false) }

func (r *Ruleset) filter(agent bool) []BypassActor {
	if r.BypassActors == nil {
		return nil
	}
	var out []BypassActor
	for _, b := range *r.BypassActors {
		if b.AgentReachable() == agent {
			out = append(out, b)
		}
	}
	return out
}

func decodeMap(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode json object: %w", err)
	}
	return m, nil
}

// canonical marshals with sorted object keys (encoding/json sorts map keys), so key order never changes a digest.
func canonical(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("canonical json: %w", err)
	}
	return b, nil
}

func digest(v any) (string, error) {
	b, err := canonical(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// writableFields are the fields a PUT accepts. Everything else in an export is server-owned.
var writableFields = []string{"name", "target", "enforcement", "conditions", "rules", "bypass_actors"}

// visibleFields are the fields a caller without write access can read. Option 2 digests exactly these.
var visibleFields = []string{"name", "target", "enforcement", "conditions", "rules"}

func pick(m map[string]any, fields []string) map[string]any {
	out := map[string]any{}
	for _, f := range fields {
		if v, ok := m[f]; ok {
			out[f] = v
		}
	}
	return out
}

// Writable returns only the fields of a ruleset document that a PUT accepts.
func Writable(m map[string]any) map[string]any { return pick(m, writableFields) }

// FullDigest is the SHA-256 of the canonical JSON of the whole export, server-only fields included.
func FullDigest(raw []byte) (string, error) {
	m, err := decodeMap(raw)
	if err != nil {
		return "", err
	}
	return digest(m)
}

// VisibleDigest is the SHA-256 of the canonical JSON of name, target, enforcement, conditions and rules. It leaves
// out bypass_actors and server-only fields (id, created_at, updated_at, _links, node_id, source, source_type,
// current_user_can_bypass), so it is the same whether the reader may see the bypass list or not, and it does not
// move when the bypass list changes. That last property is the weakness of option 2.
func VisibleDigest(raw []byte) (string, error) {
	m, err := decodeMap(raw)
	if err != nil {
		return "", err
	}
	return digest(pick(m, visibleFields))
}

// Matches reports whether a fetched ruleset reflects a PUT body, comparing the bypass list and the set of rule
// types, which is what the drift commands change. GitHub may normalise other fields, so those are not compared.
func Matches(got []byte, want map[string]any) bool {
	g, err := decodeMap(got)
	if err != nil {
		return false
	}
	return bypassKey(g) == bypassKey(want) && strings.Join(ruleTypes(g), ",") == strings.Join(ruleTypes(want), ",")
}

func bypassKey(m map[string]any) string {
	list, _ := m["bypass_actors"].([]any)
	if list == nil {
		return "[]"
	}
	var parts []string
	for _, e := range list {
		b, err := canonical(e)
		if err != nil {
			return "?"
		}
		parts = append(parts, string(b))
	}
	slices.Sort(parts)
	return strings.Join(parts, ";")
}

func ruleTypes(m map[string]any) []string {
	var out []string
	rules, _ := m["rules"].([]any)
	for _, r := range rules {
		if rm, ok := r.(map[string]any); ok {
			t, _ := rm["type"].(string)
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}
