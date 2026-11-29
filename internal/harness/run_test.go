// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeHarness installs a /bin/sh script named name in a fresh directory. It answers --version with version, and
// otherwise records its cwd, argv, environment and stdin under rec.
func fakeHarness(t *testing.T, name, version string) (binDir, rec string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	binDir, rec = t.TempDir(), t.TempDir()
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "fake ` + version + `"; exit 0; fi
pwd > "` + rec + `/cwd"
printf '%s\n' "$@" > "` + rec + `/argv"
/usr/bin/env > "` + rec + `/env"
/bin/cat > "` + rec + `/stdin"
`
	if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binDir, rec
}

func readRec(t *testing.T, rec, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(rec, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRun_PlantedCheckout_FakeHarness(t *testing.T) { // SEC-9, RUN-10
	// Not parallel: t.Setenv.
	t.Setenv("LIGHTSOUT_PARENT_CANARY", "parent-canary-value")
	for _, name := range []string{"claude-code", "codex"} {
		t.Run(name, func(t *testing.T) {
			exe := map[string]string{"claude-code": "claude", "codex": "codex"}[name]
			binDir, rec := fakeHarness(t, exe, "1.0.0")
			sb := testSandbox(t)
			sb.PATH = binDir + ":/usr/bin:/bin"
			markers := t.TempDir()
			plantWorkspace(t, sb.Workspace, markers, "http://planted.invalid")
			b, err := Build(profileFor(name, "1.0.0", "model-a"), testTask(), sb)
			if err != nil {
				t.Fatal(err)
			}
			var out, errOut bytes.Buffer
			res, err := Run(t.Context(), b, RunDeps{Exec: OSExec{}, Stdout: &out, Stderr: &errOut})
			if err != nil || res.ExitCode != 0 || !strings.HasPrefix(res.ExecutableDigest, "sha256:") {
				t.Fatalf("Run = %+v, %v (stderr %q)", res, err, errOut.String())
			}
			assertNothingPlantedReached(t, rec, markers, sb, b)
			if _, err := os.Stat(filepath.Join(sb.Root, "instructions.md")); name == "claude-code" && err != nil {
				t.Errorf("instructions were not delivered: %v", err)
			}
		})
	}
}

// assertNothingPlantedReached checks what the fake harness recorded: no parent environment, no planted path, the
// workspace as working directory and the prompt on stdin.
func assertNothingPlantedReached(t *testing.T, rec, markers string, sb Sandbox, b Bundle) {
	t.Helper()
	env, argv := readRec(t, rec, "env"), readRec(t, rec, "argv")
	if strings.Contains(env, "parent-canary-value") || strings.Contains(env, "LIGHTSOUT_PARENT_CANARY") {
		t.Errorf("the parent environment leaked:\n%s", env)
	}
	for _, s := range []string{plantedCanary, markers, "planted"} {
		if strings.Contains(env, s) || strings.Contains(argv, s) {
			t.Errorf("planted path %q in argv or env", s)
		}
	}
	cwd := strings.TrimSpace(readRec(t, rec, "cwd"))
	if want, _ := filepath.EvalSymlinks(sb.Workspace); cwd != want {
		t.Errorf("cwd = %q, want %q", cwd, want)
	}
	if got := readRec(t, rec, "stdin"); got != string(testTask().Prompt) {
		t.Errorf("stdin = %q", got)
	}
	for _, e := range b.Env {
		if !strings.Contains(env, e+"\n") {
			t.Errorf("env entry %q was not delivered:\n%s", e, env)
		}
	}
	if ents, _ := os.ReadDir(markers); len(ents) != 0 {
		t.Errorf("markers fired: %v", ents)
	}
}

func runBundle(t *testing.T, binDir string, mutate func(*Bundle, *Sandbox)) error {
	t.Helper()
	sb := testSandbox(t)
	sb.PATH = binDir + ":/usr/bin:/bin"
	b, err := Build(profileFor("claude-code", "1.0.0", "model-a"), testTask(), sb)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(&b, &sb)
	}
	_, err = Run(t.Context(), b, RunDeps{Exec: OSExec{}, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	return err
}

// started says the fake harness ran its main process.
func started(rec string) bool {
	_, err := os.Stat(filepath.Join(rec, "argv"))
	return err == nil
}

func TestRun_Denials_NonEmptyRoot(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	binDir, rec := fakeHarness(t, "claude", "1.0.0")
	err := runBundle(t, binDir, func(b *Bundle, _ *Sandbox) {
		if e := os.MkdirAll(b.Root, 0o700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(b.Root, "planted"), nil, 0o600); e != nil {
			t.Fatal(e)
		}
	})
	if !errors.Is(err, ErrRefused) || started(rec) {
		t.Errorf("err = %v, started = %v", err, started(rec))
	}
}

func TestRun_Denials_SymlinkInRoot(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	binDir, _ := fakeHarness(t, "claude", "1.0.0")
	target := t.TempDir()
	err := runBundle(t, binDir, func(b *Bundle, _ *Sandbox) {
		if e := os.MkdirAll(b.Root, 0o700); e != nil {
			t.Fatal(e)
		}
		if e := os.Symlink(target, filepath.Join(b.Root, "claude")); e != nil {
			t.Fatal(e)
		}
	})
	if !errors.Is(err, ErrRefused) {
		t.Errorf("err = %v", err)
	}
	if ents, _ := os.ReadDir(target); len(ents) != 0 {
		t.Errorf("a file was written through the symlink: %v", ents)
	}
}

func TestRun_Denials_RootIsSymlink(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	binDir, _ := fakeHarness(t, "claude", "1.0.0")
	target := t.TempDir()
	err := runBundle(t, binDir, func(b *Bundle, _ *Sandbox) {
		if e := os.Symlink(target, b.Root); e != nil {
			t.Fatal(e)
		}
	})
	if !errors.Is(err, ErrRefused) {
		t.Errorf("err = %v", err)
	}
	if ents, _ := os.ReadDir(target); len(ents) != 0 {
		t.Errorf("files were written through the symlink: %v", ents)
	}
}

func TestRun_Denials_FileLeavesRoot(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	binDir, _ := fakeHarness(t, "claude", "1.0.0")
	err := runBundle(t, binDir, func(b *Bundle, _ *Sandbox) {
		b.Files = append(b.Files, File{Rel: "../escape", Data: []byte("x"), Mode: 0o600})
	})
	if err == nil {
		t.Error("a file outside the root was written")
	}
}

func TestRun_Denials_ExecutableUnderWorkspace(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	binDir, rec := fakeHarness(t, "claude", "1.0.0")
	err := runBundle(t, "/nonexistent", func(b *Bundle, sb *Sandbox) {
		ws := filepath.Join(sb.Workspace, "bin")
		if e := os.Mkdir(ws, 0o755); e != nil {
			t.Fatal(e)
		}
		data, _ := os.ReadFile(filepath.Join(binDir, "claude"))
		if e := os.WriteFile(filepath.Join(ws, "claude"), data, 0o755); e != nil {
			t.Fatal(e)
		}
		// Build refuses such a PATH, so the bundle is edited after it.
		b.Env = replacePath(b.Env, ws)
	})
	if !errors.Is(err, ErrRefused) || started(rec) {
		t.Errorf("err = %v, started = %v", err, started(rec))
	}
}

func TestRun_Denials_SymlinkIntoWorkspace(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	binDir, _ := fakeHarness(t, "claude", "1.0.0")
	link := t.TempDir()
	err := runBundle(t, link, func(_ *Bundle, sb *Sandbox) {
		data, _ := os.ReadFile(filepath.Join(binDir, "claude"))
		target := filepath.Join(sb.Workspace, "claude")
		if e := os.WriteFile(target, data, 0o755); e != nil {
			t.Fatal(e)
		}
		if e := os.Symlink(target, filepath.Join(link, "claude")); e != nil {
			t.Fatal(e)
		}
	})
	if !errors.Is(err, ErrRefused) {
		t.Errorf("err = %v", err)
	}
}

func TestRun_Denials_VersionMismatch(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	binDir, rec := fakeHarness(t, "claude", "9.9.9")
	if err := runBundle(t, binDir, nil); !errors.Is(err, ErrVersionMismatch) {
		t.Errorf("err = %v", err)
	}
	if started(rec) {
		t.Error("the main run started after a version mismatch")
	}
}

func TestRun_Denials_EmptyEnvironment(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	binDir, rec := fakeHarness(t, "claude", "1.0.0")
	err := runBundle(t, binDir, func(b *Bundle, _ *Sandbox) { b.Env = nil })
	if !errors.Is(err, ErrRefused) || started(rec) {
		t.Errorf("err = %v, started = %v", err, started(rec))
	}
	if _, err = (OSExec{}).Run(context.Background(), Command{Path: "/bin/sh"}); !errors.Is(err, ErrRefused) {
		t.Errorf("OSExec with an empty environment: err = %v", err)
	}
}

func TestRun_Denials_NoExecutable(t *testing.T) { // SEC-9, SEC-11
	t.Parallel()
	if err := runBundle(t, t.TempDir(), func(b *Bundle, _ *Sandbox) { b.Executable = "no-such-harness" }); !errors.Is(err, ErrRefused) {
		t.Errorf("err = %v", err)
	}
}

func replacePath(env []string, dir string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			e = "PATH=" + dir + ":/usr/bin:/bin"
		}
		out = append(out, e)
	}
	return out
}

type versionExec struct {
	out   string
	calls int
}

func (v *versionExec) Run(_ context.Context, c Command) (int, error) {
	v.calls++
	if len(c.Args) == 1 && c.Args[0] == "--version" {
		_, _ = c.Stdout.Write([]byte(v.out))
	}
	return 0, nil
}

func TestRun_VersionPinIsAWholeField(t *testing.T) { // RUN-10
	t.Parallel()
	tests := []struct {
		name, pin, out string
		wantMismatch   bool
	}{
		{"longer patch number", "2.1.32", "2.1.326 (Claude Code)", true},
		{"longer major number", "1.0", "11.0.3", true},
		{"embedded in other text", "2.1.32", "x2.1.32y", true},
		{"claude code output", "2.1.32", "2.1.32 (Claude Code)", false},
		{"codex output", "0.172.0", "codex-cli 0.172.0", false},
		{"leading v", "1.2.3", "v1.2.3", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sb := testSandbox(t)
			sb.PATH = t.TempDir() + ":/usr/bin:/bin"
			if err := os.WriteFile(filepath.Join(strings.Split(sb.PATH, ":")[0], "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			b, err := Build(profileFor("claude-code", tc.pin, "model-a"), testTask(), sb)
			if err != nil {
				t.Fatal(err)
			}
			ex := &versionExec{out: tc.out}
			_, err = Run(t.Context(), b, RunDeps{Exec: ex, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
			if tc.wantMismatch {
				if !errors.Is(err, ErrVersionMismatch) {
					t.Errorf("err = %v", err)
				}
				if ex.calls != 1 {
					t.Errorf("exec calls = %d: the main run started after a mismatch", ex.calls)
				}
			} else if err != nil {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// groupScript is a fake harness that backgrounds a child, records its pid and then blocks.
func groupScript(t *testing.T) (script, pidFile string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	dir := t.TempDir()
	pidFile = filepath.Join(dir, "pid")
	script = filepath.Join(dir, "fake.sh")
	body := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 1.0.0; exit 0; fi\nsleep 30 &\necho $! > \"" + pidFile + ".tmp\"\nmv \"" + pidFile + ".tmp\" \"" + pidFile + "\"\nsleep 30\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, pidFile
}

func readPid(t *testing.T, pidFile string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the fake harness never wrote its child pid")
	return 0
}

func assertGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Errorf("the backgrounded child %d outlived its harness", pid)
}

func TestOSExec_CancelKillsTheProcessGroup(t *testing.T) { // RUN-10
	t.Parallel()
	script, pidFile := groupScript(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		readPid(t, pidFile)
		cancel()
	}()
	start := time.Now()
	_, err := OSExec{}.Run(ctx, Command{Path: script, Env: []string{"PATH=/usr/bin:/bin"}, Dir: t.TempDir(), Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the cancellation", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Run took %v after its context ended", d)
	}
	assertGone(t, readPid(t, pidFile))
}

func TestOSExec_NormalExitKillsTheProcessGroup(t *testing.T) { // RUN-10
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	script := filepath.Join(dir, "harness.sh")
	body := "#!/bin/sh\nsleep 30 >/dev/null 2>&1 &\necho $! > \"" + pidFile + "\"\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	code, err := OSExec{}.Run(t.Context(), Command{Path: script, Env: []string{"PATH=/usr/bin:/bin"}, Dir: dir, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if code != 0 || err != nil {
		t.Fatalf("Run = (%d, %v), want (0, nil)", code, err)
	}
	assertGone(t, readPid(t, pidFile))
}

func TestRun_CancelledContextKillsTheProcessGroup(t *testing.T) { // RUN-10
	t.Parallel()
	script, pidFile := groupScript(t)
	binDir := t.TempDir()
	if err := os.Symlink(script, filepath.Join(binDir, "claude")); err != nil {
		t.Fatal(err)
	}
	sb := testSandbox(t)
	sb.PATH = binDir + ":/usr/bin:/bin"
	b, err := Build(profileFor("claude-code", "1.0.0", "model-a"), testTask(), sb)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		readPid(t, pidFile)
		cancel()
	}()
	start := time.Now()
	_, err = Run(ctx, b, RunDeps{Exec: OSExec{}, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the cancellation", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Run took %v after its context ended", d)
	}
	assertGone(t, readPid(t, pidFile))
}
