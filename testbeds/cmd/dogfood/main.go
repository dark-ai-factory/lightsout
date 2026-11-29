// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Command dogfood is the WI-40 testbed: it runs `factory serve` against dark-ai-factory/lightsout itself. It is
// development tooling, never the install path or the factory harness. Run it from the testbeds directory:
//
//	go run ./cmd/dogfood [flags] preflight|setup|run|forward|probe|status|undo
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

const usage = `usage: dogfood [flags] preflight|setup|run|forward|probe|status|undo

  preflight  read the repository, the Apps and the merge queue; change nothing
  setup      make the control issue and the merge-queue ruleset (recorded in the ledger)
  run        build and start factory serve, and forward the App's deliveries to it
  forward    forward the App's deliveries to an already running factory serve
  probe      open a probe pull request, enqueue it, record what GitHub and the factory answer, clean up
  status     print the ledger, the live ruleset and any open or queued probe pull requests
  undo       reverse the ledger, newest first
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "dogfood:", err)
		os.Exit(1)
	}
}

type options struct {
	state, keys, repoRoot, listen, captures, installFile string
	allowDirty, pushWhileQueued                          bool
	since                                                time.Duration
	cmd                                                  string
}

func parseArgs(args []string, home string) (options, error) {
	var o options
	fs := flag.NewFlagSet("dogfood", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.state, "state", filepath.Join(home, ".config", "lightsout", "dogfood"), "the state directory (ledger, snapshot, logs); mode 0700")
	fs.StringVar(&o.keys, "keys", filepath.Join(home, ".config", "lightsout"), "the directory with factory.pem, auditor.pem and webhook-secret")
	fs.StringVar(&o.repoRoot, "repo-root", ".", "the lightsout checkout (not the testbeds directory)")
	fs.StringVar(&o.listen, "listen", "127.0.0.1:8787", "where factory serve listens (a loopback address)")
	fs.StringVar(&o.captures, "captures", "", "where the probe saves captures (default <state>/captures/<date>, in the 0700 state directory, never in the repository)")
	fs.StringVar(&o.installFile, "install", "", "the install config (default <repo-root>/testbeds/dogfood/install.yaml)")
	fs.BoolVar(&o.allowDirty, "allow-dirty", false, "run with an install.yaml that differs from HEAD")
	fs.BoolVar(&o.pushWhileQueued, "push-while-queued", false, "probe: push one more commit while the pull request is queued")
	fs.DurationVar(&o.since, "since", 0, "forward: also forward deliveries from this long ago (default: only from now)")
	// Flags may come before or after the subcommand.
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return o, fmt.Errorf("%w\n%s", err, usage)
		}
		rest = fs.Args()
		if len(rest) > 0 && o.cmd == "" {
			o.cmd, rest = rest[0], rest[1:]
		} else if len(rest) > 0 {
			return o, fmt.Errorf("unexpected argument %q\n%s", rest[0], usage)
		}
	}
	switch o.cmd {
	case "preflight", "setup", "run", "forward", "probe", "status", "undo":
	default:
		return o, fmt.Errorf("unknown or missing subcommand %q\n%s", o.cmd, usage)
	}
	var err error
	if o.repoRoot, err = filepath.Abs(o.repoRoot); err != nil {
		return o, fmt.Errorf("repo root: %w", err)
	}
	if o.installFile == "" {
		o.installFile = filepath.Join(o.repoRoot, "testbeds", "dogfood", "install.yaml")
	}
	if o.installFile, err = filepath.Abs(o.installFile); err != nil {
		return o, fmt.Errorf("install file: %w", err)
	}
	return o, nil
}

// Facts of the dogfood installation (see testbeds/README.md).
const (
	factoryAppID        = 5978872
	factoryInstallation = 187156627
	auditorAppID        = 5978899
	auditorInstallation = 187156483
)

func run(ctx context.Context, args []string, out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("find the home directory: %w", err)
	}
	o, err := parseArgs(args, home)
	if err != nil {
		return err
	}
	now := time.Now
	ledger, err := dogfood.OpenLedger(o.state, now)
	if err != nil {
		return err
	}
	gh := dogfood.ExecGH{}
	guard := &dogfood.Guard{Target: dogfood.DogfoodTarget(), GH: gh, Ledger: ledger}
	if snap, serr := dogfood.LoadSnapshot(o.state); serr == nil {
		guard.SnapshotLabels = snap.LabelSet()
	}
	factory, err := appClient(o.keys, "factory.pem", factoryAppID, now)
	if err != nil {
		return err
	}
	env := &dogfood.Env{
		Target: dogfood.DogfoodTarget(), GH: gh, Guard: guard, Factory: factory,
		FactoryAppID: factoryAppID, FactoryInstallation: factoryInstallation, AuditorAppID: auditorAppID, AuditorInstallation: auditorInstallation,
		StateDir: o.state, Now: now, Out: out,
	}
	switch o.cmd {
	case "preflight", "setup":
		if env.Auditor, err = appClient(o.keys, "auditor.pem", auditorAppID, now); err != nil {
			return err
		}
	}
	switch o.cmd {
	case "preflight":
		snap, perr := env.Preflight(ctx)
		if perr != nil {
			return perr
		}
		fmt.Fprintf(out, "preflight ok: main at %s, %d labels, ci.yml has the probe guard: %t\n", snap.MainHead, len(snap.Labels), snap.CIHasProbeGuard)
		for _, w := range snap.Warnings {
			fmt.Fprintf(out, "warning: %s\n", w)
		}
		return nil
	case "setup":
		res, serr := env.Setup(ctx)
		if serr != nil {
			return serr
		}
		fmt.Fprintf(out, "put halt.controlIssue number %d in %s\n", res.ControlIssue, o.installFile)
		return nil
	case "status":
		return env.Status(ctx)
	case "undo":
		return env.Undo(ctx)
	case "probe":
		return runProbe(ctx, o, env, gh, guard, out)
	case "forward", "run":
		return runServe(ctx, o, factory, out)
	}
	return nil
}

func appClient(keysDir, file string, appID int64, now func() time.Time) (*dogfood.AppClient, error) {
	pemData, err := os.ReadFile(filepath.Join(keysDir, file))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	key, err := dogfood.ParseRSAKey(pemData)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &dogfood.AppClient{AppID: appID, Key: key, BaseURL: "https://api.github.com/", HTTP: &http.Client{Timeout: 60 * time.Second}, Now: now}, nil
}

func runProbe(ctx context.Context, o options, env *dogfood.Env, gh dogfood.GH, guard *dogfood.Guard, out io.Writer) error {
	root, err := filepath.Abs(o.repoRoot)
	if err != nil {
		return fmt.Errorf("repo root: %w", err)
	}
	captures := o.captures
	if captures == "" {
		captures = filepath.Join(o.state, "captures", time.Now().UTC().Format("2006-01-02"))
	}
	rep, perr := dogfood.RunProbe(ctx, dogfood.ProbeConfig{
		Target: env.Target, GH: gh, Guard: guard, RepoRoot: root, GitConfig: dogfood.GitConfig, Now: time.Now, Sleep: sleep,
		CaptureDir: captures, Out: out, FactoryAppID: factoryAppID, PushWhileQueued: o.pushWhileQueued,
	})
	if rep != nil {
		fmt.Fprintf(out, "probe: pull request #%d, head %s, candidate %s\n", rep.PR, rep.HeadSHA, rep.CandidateSHA)
		for _, c := range append(rep.HeadVerify, rep.CandVerify...) {
			fmt.Fprintf(out, "  %s %s %s: %s\n", c.Name, c.Status, c.Conclusion, c.Title)
		}
		for _, f := range rep.Findings {
			fmt.Fprintf(out, "  finding: %s\n", f)
		}
	}
	return perr
}

func runServe(ctx context.Context, o options, factory *dogfood.AppClient, out io.Writer) error {
	secret, err := os.ReadFile(filepath.Join(o.keys, "webhook-secret"))
	if err != nil {
		return fmt.Errorf("read webhook-secret: %w", err)
	}
	secret = []byte(strings.TrimRight(string(secret), "\r\n"))
	logger := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo}))
	fwd, err := dogfood.NewForwarder(dogfood.ForwarderConfig{
		Source: factory, Target: "http://" + o.listen, Secret: secret, Since: time.Now().Add(-o.since),
		InstallationID: factoryInstallation, RepositoryID: dogfood.DogfoodTarget().ID,
		StatePath: filepath.Join(o.state, "forwarder.json"), Logger: logger, Sleep: sleep,
	})
	if err != nil {
		return err
	}
	if o.cmd == "forward" {
		if err = fwd.Run(ctx, 5*time.Second); err != nil {
			return err
		}
		return nil
	}
	return dogfood.Run(ctx, dogfood.RunConfig{
		RepoRoot: o.repoRoot, StateDir: o.state, InstallFile: o.installFile, AllowDirty: o.allowDirty, Listen: o.listen, KeysDir: o.keys,
		AppID: strconv.Itoa(factoryAppID), AuditorApp: strconv.Itoa(auditorAppID), AuditorInst: strconv.Itoa(auditorInstallation),
		RepoID: strconv.FormatInt(dogfood.DogfoodTarget().ID, 10), Out: out, Forwarder: fwd, PollEvery: 5 * time.Second,
	})
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("sleep: %w", ctx.Err())
	case <-time.After(d):
		return nil
	}
}
