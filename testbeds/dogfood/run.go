// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

var revisionPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// RunConfig is what `dogfood run` needs to start `factory serve` as an owned child.
type RunConfig struct {
	RepoRoot    string
	StateDir    string
	InstallFile string
	AllowDirty  bool
	Listen      string // 127.0.0.1:8787
	KeysDir     string // holds factory.pem, auditor.pem and webhook-secret
	AppID       string
	AuditorApp  string
	AuditorInst string
	RepoID      string
	Out         io.Writer
	// Forwarder polls deliveries once the child is ready. Nil runs the child alone.
	Forwarder *Forwarder
	// PollEvery is the forwarder's period.
	PollEvery time.Duration
	// ReadyTimeout is how long to wait for /readyz.
	ReadyTimeout time.Duration
}

func git(ctx context.Context, root string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// GitConfig reads one git config value of the repository at root.
func GitConfig(ctx context.Context, root, key string) (string, error) {
	return git(ctx, root, "config", key)
}

// Run builds `factory`, starts it as an owned child against the install config, waits for /readyz, then forwards the
// App's deliveries to it until ctx is done, the child exits, or the receiver rejects a delivery. It never prints or
// writes a key, the webhook secret or a token: the child reads them from the key files.
func Run(ctx context.Context, cfg RunConfig) error {
	rev, err := git(ctx, cfg.RepoRoot, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if !revisionPattern.MatchString(rev) {
		return fmt.Errorf("HEAD %q is not a full commit ID", rev)
	}
	rel, err := filepath.Rel(cfg.RepoRoot, cfg.InstallFile)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = cfg.InstallFile
	}
	if dirty, derr := git(ctx, cfg.RepoRoot, "status", "--porcelain", "--", rel); derr != nil {
		return derr
	} else if dirty != "" {
		if !cfg.AllowDirty {
			return fmt.Errorf("%s differs from HEAD %s: commit it, or pass -allow-dirty", rel, rev[:12])
		}
		fmt.Fprintf(cfg.Out, "warning: %s differs from HEAD %s; serve reads the working copy but the revision is HEAD's\n", rel, rev[:12])
	}
	if err = os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err = checkControlIssue(cfg); err != nil {
		return err
	}
	bin := filepath.Join(cfg.StateDir, "factory")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/factory")
	build.Dir = cfg.RepoRoot
	if out, berr := build.CombinedOutput(); berr != nil {
		return fmt.Errorf("go build ./cmd/factory: %w: %s", berr, strings.TrimSpace(string(out)))
	}
	// A fresh checkpoint directory per run: the memory store starts with empty chains, so a leftover checkpoint would
	// make serve's startup verification fail.
	ckpt, err := os.MkdirTemp(cfg.StateDir, "checkpoints-")
	if err != nil {
		return fmt.Errorf("create checkpoint directory: %w", err)
	}
	logFile, err := os.OpenFile(filepath.Join(cfg.StateDir, "serve.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open serve log: %w", err)
	}
	defer logFile.Close()
	logs := io.MultiWriter(logFile, cfg.Out)
	// The child follows runCtx, not ctx: a forwarder that stops (a rejected delivery, a readiness timeout) cancels it,
	// and the child must then be interrupted or child.Wait would block forever.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	child := exec.CommandContext(runCtx, bin, "serve",
		"--listen", cfg.Listen, "--store", "memory",
		"--install", cfg.InstallFile, "--install-revision", rev, "--checkpoint-dir", ckpt,
		"--github-app-id", cfg.AppID, "--github-private-key-file", filepath.Join(cfg.KeysDir, "factory.pem"),
		"--github-auditor-app-id", cfg.AuditorApp, "--github-auditor-installation-id", cfg.AuditorInst,
		"--github-auditor-private-key-file", filepath.Join(cfg.KeysDir, "auditor.pem"),
		"--github-webhook-secret-file", filepath.Join(cfg.KeysDir, "webhook-secret"),
		"--repository", cfg.RepoID)
	child.Dir = cfg.RepoRoot
	child.Stdout, child.Stderr = logs, logs
	child.Cancel = func() error { return child.Process.Signal(os.Interrupt) }
	child.WaitDelay = 20 * time.Second
	if err = child.Start(); err != nil {
		return fmt.Errorf("start factory serve: %w", err)
	}
	fmt.Fprintf(cfg.Out, "factory serve started (pid %d) on %s, revision %s\n", child.Process.Pid, cfg.Listen, rev[:12])

	var wg sync.WaitGroup
	var childErr, fwdErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		childErr = child.Wait()
	}()
	if cfg.Forwarder != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			if werr := waitReady(runCtx, "http://"+cfg.Listen+"/readyz", cfg.ReadyTimeout); werr != nil {
				fwdErr = werr
				return
			}
			fmt.Fprintln(cfg.Out, "factory serve is ready; forwarding deliveries")
			fwdErr = cfg.Forwarder.Run(runCtx, cfg.PollEvery)
		}()
	}
	wg.Wait()
	// The forwarder sees context.Canceled whenever the child exited or the parent stopped; that is the effect of the
	// other outcomes below, never the cause, so it must not mask them.
	if errors.Is(fwdErr, context.Canceled) {
		fwdErr = nil
	}
	switch {
	case errors.Is(fwdErr, ErrForwardRejected):
		return fwdErr
	case fwdErr != nil:
		return fmt.Errorf("forwarder: %w", fwdErr)
	case ctx.Err() != nil:
		return nil // stopped on purpose; the child's exit status after SIGINT is not an error
	case childErr != nil:
		return fmt.Errorf("factory serve exited: %w", childErr)
	}
	return nil
}

// checkControlIssue refuses to start serve when the install file's halt.controlIssue.number is not the control issue
// setup made: halt and resume commands on any other issue would be ignored, and the install file ships a placeholder.
func checkControlIssue(cfg RunConfig) error {
	raw, err := os.ReadFile(cfg.InstallFile)
	if err != nil {
		return fmt.Errorf("read install file: %w", err)
	}
	var inst struct {
		Halt struct {
			ControlIssue struct {
				Number int `yaml:"number"`
			} `yaml:"controlIssue"`
		} `yaml:"halt"`
	}
	if err = yaml.Unmarshal(raw, &inst); err != nil {
		return fmt.Errorf("parse install file %s: %w", cfg.InstallFile, err)
	}
	l, err := OpenLedger(cfg.StateDir, time.Now)
	if err != nil {
		return err
	}
	id := latestID(l, ActCreateIssue)
	if id == "" {
		return errors.New("the ledger has no control issue: run setup first")
	}
	if id != strconv.Itoa(inst.Halt.ControlIssue.Number) {
		return fmt.Errorf("%s has halt.controlIssue.number %d but setup made control issue #%s: set the number to %s",
			cfg.InstallFile, inst.Halt.ControlIssue.Number, id, id)
	}
	return nil
}

func waitReady(ctx context.Context, url string, timeout time.Duration) error {
	if timeout == 0 {
		timeout = 90 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		if resp, derr := http.DefaultClient.Do(req); derr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s was not ready within %s", url, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
