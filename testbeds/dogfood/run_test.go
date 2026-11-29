// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

// stubRepo is a git repository whose cmd/factory is the given Go program, with an install file committed.
func stubRepo(t *testing.T, program string) dogfood.RunConfig {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":               "module stub\n\ngo 1.22\n",
		"cmd/factory/main.go":  program,
		"testbeds/install.yml": "halt:\n  controlIssue: { repo: \"4\", number: 7 }\n",
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.org", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "stub"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	state := filepath.Join(t.TempDir(), "state")
	seedControlIssue(t, state, "7")
	return dogfood.RunConfig{
		RepoRoot: root, StateDir: state, InstallFile: filepath.Join(root, "testbeds/install.yml"),
		Listen: "127.0.0.1:1", KeysDir: t.TempDir(), AppID: "1", AuditorApp: "2", AuditorInst: "3", RepoID: "4",
		Out: io.Discard, Forwarder: &dogfood.Forwarder{}, ReadyTimeout: 30 * time.Second,
	}
}

// seedControlIssue writes a ledger in dir with a done control issue entry of the number.
func seedControlIssue(t *testing.T, dir, number string) {
	t.Helper()
	l, err := dogfood.OpenLedger(dir, fixedClock())
	if err != nil {
		t.Fatal(err)
	}
	seq, err := l.Begin(dogfood.ActCreateIssue, dogfood.ControlIssueTitle, "close")
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Finish(seq, dogfood.StatusDone, number, ""); err != nil {
		t.Fatal(err)
	}
}

// TestRun_ControlIssueMustMatchLedger: the install file ships a placeholder number; serve must not start until it is
// the issue setup made.
func TestRun_ControlIssueMustMatchLedger(t *testing.T) { // WI-40 dogfood
	t.Parallel()
	t.Run("mismatch", func(t *testing.T) {
		t.Parallel()
		cfg := stubRepo(t, "package main\n\nfunc main() {}\n")
		if err := os.RemoveAll(cfg.StateDir); err != nil {
			t.Fatal(err)
		}
		seedControlIssue(t, cfg.StateDir, "12")
		err := dogfood.Run(t.Context(), cfg)
		if err == nil || !strings.Contains(err.Error(), "7") || !strings.Contains(err.Error(), "#12") {
			t.Fatalf("Run = %v, want an error naming 7 and 12", err)
		}
		if _, serr := os.Stat(filepath.Join(cfg.StateDir, "factory")); serr == nil {
			t.Error("factory was built before the check")
		}
	})
	t.Run("no control issue in the ledger", func(t *testing.T) {
		t.Parallel()
		cfg := stubRepo(t, "package main\n\nfunc main() {}\n")
		if err := os.RemoveAll(cfg.StateDir); err != nil {
			t.Fatal(err)
		}
		err := dogfood.Run(t.Context(), cfg)
		if err == nil || !strings.Contains(err.Error(), "run setup first") {
			t.Fatalf("Run = %v, want an error telling the operator to run setup", err)
		}
	})
	t.Run("a match passes", func(t *testing.T) {
		t.Parallel()
		cfg := stubRepo(t, "package main\n\nimport \"os\"\n\nfunc main() { os.Exit(3) }\n")
		err := dogfood.Run(t.Context(), cfg)
		if err == nil || !strings.Contains(err.Error(), "factory serve exited") {
			t.Fatalf("Run = %v, want to get past the check and fail on the child's exit", err)
		}
	})
}

func TestRun_ChildExitIsNotMaskedByForwarder(t *testing.T) {
	t.Parallel()
	cfg := stubRepo(t, "package main\n\nimport \"os\"\n\nfunc main() { os.Exit(3) }\n")
	err := dogfood.Run(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "factory serve exited") || strings.Contains(err.Error(), "forwarder") {
		t.Fatalf("Run = %v, want an error wrapping 'factory serve exited' that does not mention the forwarder", err)
	}
}

func TestRun_CancelDuringReadinessWaitIsClean(t *testing.T) {
	t.Parallel()
	cfg := stubRepo(t, "package main\n\nimport \"time\"\n\nfunc main() { time.Sleep(time.Minute) }\n")
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(3*time.Second, cancel)
	if err := dogfood.Run(ctx, cfg); err != nil {
		t.Fatalf("Run after cancel = %v, want nil", err)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// A forwarder that stops on a 401 must take the child down with it instead of leaving Run blocked in child.Wait.
func TestRun_ForwarderStopStopsChild(t *testing.T) {
	t.Parallel()
	const program = `package main

import (
	"net/http"
	"os"
)

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/v1/webhooks/github", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	_ = http.ListenAndServe(os.Args[3], mux)
}
`
	cfg := stubRepo(t, program)
	cfg.Listen = freeAddr(t)
	src := &fakeSource{}
	src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
	fwd, err := dogfood.NewForwarder(dogfood.ForwarderConfig{
		Source: src, Target: fmt.Sprintf("http://%s", cfg.Listen), Secret: []byte(testSecret), Since: epoch,
		InstallationID: instID, RepositoryID: repoID, Logger: slog.New(slog.DiscardHandler),
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Forwarder, cfg.PollEvery = fwd, 10*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- dogfood.Run(t.Context(), cfg) }()
	select {
	case err = <-done:
		if !errors.Is(err, dogfood.ErrForwardRejected) {
			t.Fatalf("Run = %v, want ErrForwardRejected", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after the forwarder stopped")
	}
}
