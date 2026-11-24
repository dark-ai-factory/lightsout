// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Command rulesets is the decision testbed for issue #25 (how the WI-18 install check reads ruleset bypass
// actors). It is not product code. Run it from the testbeds directory:
//
//	go run ./cmd/rulesets [flags] [show|tour|attest|restore|drift agent-bypass|rule-change|clean]
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/elliott-davis/lightsout/testbeds/rulesets"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "rulesets:", err)
		os.Exit(1)
	}
}

type options struct {
	cfg     rulesets.Config
	merges  int
	confirm bool
	yes     bool
	cmd     string
	rest    []string
}

// parseArgs accepts flags before and after the subcommand, so `tour -yes` and `-yes tour` both work.
func parseArgs(args []string, home string) (options, error) {
	var o options
	fs := flag.NewFlagSet("rulesets", flag.ContinueOnError)
	o.cfg = rulesets.Config{Branch: "main", BaseURL: "https://api.github.com/"}
	cfg := &o.cfg
	fs.StringVar(&cfg.Repo, "repo", "elliott-davis/lightsout-testbed-rulesets", "the testbed repository (owner/name; the name must start with lightsout-testbed-)")
	fs.Int64Var(&cfg.RepoID, "repo-id", 1468846672, "the repository's numeric ID")
	fs.Int64Var(&cfg.ReadApp, "read-app", 5897061, "read App ID (administration:read)")
	fs.Int64Var(&cfg.ReadInst, "read-inst", 185215965, "read App installation ID")
	fs.Int64Var(&cfg.WriteApp, "write-app", 5897067, "write App ID (administration:write)")
	fs.Int64Var(&cfg.WriteInst, "write-inst", 185216023, "write App installation ID")
	fs.StringVar(&cfg.KeysDir, "keys", filepath.Join(home, ".config", "lightsout-testbed"), "directory with read.pem and write.pem; also holds the snapshot and the attestation")
	fs.StringVar(&cfg.Ruleset, "ruleset", "testbed-main", "ruleset name")
	fs.IntVar(&o.merges, "merges", 5, "option 4: how many merges to hold for a human")
	fs.BoolVar(&o.confirm, "confirm", false, "option 4: ask y/n on stdin for each held merge")
	fs.BoolVar(&o.yes, "yes", false, "tour: do not pause for Enter")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	// The flag package stops at the first positional argument, so keep parsing after each one.
	var pos []string
	for rest := fs.Args(); len(rest) > 0; rest = fs.Args() {
		pos = append(pos, rest[0])
		if err := fs.Parse(rest[1:]); err != nil {
			return o, err
		}
	}
	o.cmd = "show"
	if len(pos) > 0 {
		o.cmd, o.rest = pos[0], pos[1:]
	}
	return o, nil
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home directory: %w", err)
	}
	o, err := parseArgs(args, home)
	if err != nil {
		return err
	}
	cfg, cmd, rest := o.cfg, o.cmd, o.rest
	merges, confirm, yes := &o.merges, &o.confirm, &o.yes
	live, err := rulesets.NewLive(cfg, time.Now)
	if err != nil {
		return err
	}
	r := rulesets.Runner{
		Admin: rulesets.Admin{GH: rulesets.ExecGH{}, Repo: cfg.Repo, RulesetName: cfg.Ruleset, Dir: cfg.KeysDir, Now: time.Now, Out: stdout},
		Obs:   live, W: stdout, In: bufio.NewReader(stdin), Yes: *yes, Merges: *merges, Confirm: *confirm, Now: time.Now,
	}
	switch cmd {
	case "show":
		_, err = r.Show(ctx)
		return err
	case "tour":
		return r.Tour(ctx)
	case "attest":
		return r.Attest(ctx)
	case "restore":
		return r.Restore(ctx)
	case "drift":
		if len(rest) != 1 {
			return fmt.Errorf("usage: drift %s|%s|%s", rulesets.DriftAgentBypass, rulesets.DriftRuleChange, rulesets.DriftClean)
		}
		return r.Drift(ctx, rest[0])
	default:
		return fmt.Errorf("unknown command %q (want show, tour, attest, restore or drift KIND)", cmd)
	}
}
