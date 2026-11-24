// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package rulesets

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// Observer reads the live state and waits for a change to show.
type Observer interface {
	Observe(ctx context.Context) (Observation, error)
	WaitRuleset(ctx context.Context, want map[string]any) error
}

// Runner is what the commands need: the admin actions, the observer and the output.
type Runner struct {
	Admin   Admin
	Obs     Observer
	W       io.Writer
	In      *bufio.Reader
	Yes     bool
	Merges  int
	Confirm bool
	Now     func() time.Time
}

// Show evaluates the live state under all four options and prints it.
func (r Runner) Show(ctx context.Context) ([]Row, error) {
	obs, err := r.Obs.Observe(ctx)
	if err != nil {
		return nil, err
	}
	att, err := LoadAttestation(r.Admin.Dir)
	if err != nil {
		return nil, err
	}
	rows := Judge(obs, att)
	PrintRows(r.W, fmt.Sprintf("Live state of %s, ruleset %q", r.Admin.Repo, r.Admin.RulesetName), rows)
	if _, err := RunQueue(ctx, r.W, r.In, QueueOpts{Merges: r.Merges, Confirm: r.Confirm, Now: r.Now}); err != nil {
		return rows, err
	}
	return rows, nil
}

// Drift applies one drift and waits until GitHub reflects it.
func (r Runner) Drift(ctx context.Context, kind string) error {
	if created, err := r.Admin.Snapshot(ctx); err != nil {
		return err
	} else if created {
		fmt.Fprintf(r.W, "saved the original ruleset to %s/%s\n", r.Admin.Dir, SnapshotFile)
	}
	body, err := r.Admin.Drift(ctx, kind)
	if err != nil {
		return err
	}
	fmt.Fprintf(r.W, "drift %s applied (as the human admin, through gh)\n", kind)
	return r.Obs.WaitRuleset(ctx, body)
}

// Restore puts back the snapshot and waits until GitHub reflects it.
func (r Runner) Restore(ctx context.Context) error {
	body, err := r.Admin.Restore(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(r.W, "restored the original ruleset")
	return r.Obs.WaitRuleset(ctx, body)
}

// Attest records an attestation from a human export.
func (r Runner) Attest(ctx context.Context) error {
	att, err := r.Admin.Attest(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(r.W, "attested (human export through gh): visible digest %s, full digest %s, agent bypass at export: %t\n",
		short(att.VisibleDigest), short(att.FullDigest), att.AgentBypass)
	return nil
}

// pause waits for Enter unless Yes is set. The reading goroutine ends when stdin yields a line or the process exits.
func (r Runner) pause(ctx context.Context, msg string) error {
	fmt.Fprintf(r.W, "\n--- %s\n", msg)
	if r.Yes {
		return nil
	}
	fmt.Fprint(r.W, "press Enter to continue ")
	done := make(chan struct{}, 1)
	go func() {
		_, _ = r.In.ReadString('\n')
		done <- struct{}{}
	}()
	select {
	case <-ctx.Done():
		return fmt.Errorf("pause: %w", ctx.Err())
	case <-done:
		return nil
	}
}

// Tour runs the scripted experience and always restores the original ruleset at the end.
func (r Runner) Tour(ctx context.Context) (err error) {
	if created, serr := r.Admin.Snapshot(ctx); serr != nil {
		return serr
	} else if created {
		fmt.Fprintf(r.W, "saved the original ruleset to %s/%s\n", r.Admin.Dir, SnapshotFile)
	}
	defer func() {
		// A fresh context: the tour's own may be cancelled by Ctrl-C, and the repo must still be put back.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		if rerr := r.Restore(rctx); rerr != nil {
			err = errors.Join(err, fmt.Errorf("restore: %w", rerr))
		}
	}()

	var states []StateRows
	step := func(title, state string, act func() error) error {
		if err := r.pause(ctx, title); err != nil {
			return err
		}
		if err := act(); err != nil {
			return err
		}
		rows, err := r.Show(ctx)
		if err != nil {
			return err
		}
		states = append(states, StateRows{State: state, Rows: rows})
		return nil
	}
	if err = step("Step 1: a clean ruleset (no bypass actors) and a fresh human attestation", "clean + attested", func() error {
		if err := r.Drift(ctx, DriftClean); err != nil {
			return err
		}
		return r.Attest(ctx)
	}); err != nil {
		return err
	}
	if err = step("Step 2: a human adds an agent-reachable bypass actor (the drift the check exists to catch)", "agent bypass added", func() error {
		return r.Drift(ctx, DriftAgentBypass)
	}); err != nil {
		return err
	}
	if err = step("Step 3: a human removes the non_fast_forward rule (a visible change)", "agent bypass + rule removed", func() error {
		return r.Drift(ctx, DriftRuleChange)
	}); err != nil {
		return err
	}
	fmt.Fprintln(r.W)
	PrintTable(r.W, states)
	fmt.Fprintln(r.W, "\nOption 1 caught the bypass; option 2 passed it unseen until a visible rule changed; option 3 is not available here; option 4 held every merge for a human.")
	return nil
}
