// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Command is one process [Run] starts.
type Command struct {
	// Path is the resolved executable.
	Path string
	Args []string
	// Env is the complete environment. An implementation must not add to it.
	Env    []string
	Dir    string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Exec starts processes. [OSExec] is the production implementation, and tests use a fake.
type Exec interface {
	// Run runs the command to its end. A process that exits non-zero is not an error: its code is returned.
	Run(ctx context.Context, c Command) (exitCode int, err error)
}

// OSExec runs commands with os/exec. It sets cmd.Env to exactly the command's Env, and gives the process no TTY.
type OSExec struct {
	// WaitDelay bounds how long Run waits, after the context ends, for the process's output to drain. Zero means
	// [defaultWaitDelay].
	WaitDelay time.Duration
}

const defaultWaitDelay = 3 * time.Second

// Run implements [Exec].
//
// The harness runs in its own process group. When the context ends, and again when the harness returns for any reason
// (a normal exit included), the group is killed, so a child that stays in it does not outlive the harness. A descendant
// that leaves the group (setsid, a double fork) is not reached: the boundary for those is sandbox or pod teardown, and
// Root must be empty, so it is never reused. Run returns the context's error if the context ended.
func (o OSExec) Run(ctx context.Context, c Command) (int, error) {
	if len(c.Env) == 0 {
		return 0, fmt.Errorf("%w: empty environment", ErrRefused) // os/exec would inherit the parent's
	}
	cmd := exec.CommandContext(ctx, c.Path, c.Args...) //nolint:gosec // Path is the executable Run resolved on the bundle's own PATH and hashed; Args come from Build
	cmd.Env = c.Env
	cmd.Dir = c.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	cmd.WaitDelay = cmp.Or(o.WaitDelay, defaultWaitDelay)
	setGroupKill(cmd)
	err := cmd.Run()
	killGroup(cmd)
	if ctx.Err() != nil {
		code := -1
		var ce *exec.ExitError
		if errors.As(err, &ce) {
			code = ce.ExitCode()
		}
		return code, fmt.Errorf("run %s: %w", filepath.Base(c.Path), ctx.Err())
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 0, fmt.Errorf("run %s: %w", filepath.Base(c.Path), err)
	}
	return 0, nil
}

// RunDeps are what [Run] needs.
type RunDeps struct {
	Exec   Exec
	Stdout io.Writer
	Stderr io.Writer
}

// Result is what [Run] observed.
type Result struct {
	ExitCode int
	// ExecutableDigest is the sha256 of the binary that ran, for the audit log and the qualification evidence.
	ExecutableDigest string
}

// Run delivers the bundle under its Root and runs the harness (RUN-10). It refuses, before starting anything, an
// empty environment, a Root that is not empty, an executable that does not resolve on the bundle's PATH or resolves
// into the workspace, and a binary whose --version does not contain the pinned version.
//
// Files are created exclusively under an [os.Root], so a name that would leave Root, or one that already exists as a
// symlink, fails. The binary is resolved once and the resolved path is the one executed; a binary replaced between
// the hash and the start is outside what a process in the same sandbox can be prevented from doing.
func Run(ctx context.Context, b Bundle, deps RunDeps) (Result, error) {
	if deps.Exec == nil {
		return Result{}, errors.New("run harness: nil exec")
	}
	if err := checkBundle(b); err != nil {
		return Result{}, fmt.Errorf("run harness: %w", err)
	}
	exe, digest, err := resolve(b)
	if err != nil {
		return Result{}, fmt.Errorf("run harness: %w", err)
	}
	res := Result{ExecutableDigest: digest}
	if err = deliver(b); err != nil {
		return res, fmt.Errorf("run harness: %w", err)
	}
	var out bytes.Buffer
	code, err := deps.Exec.Run(ctx, Command{Path: exe, Args: []string{"--version"}, Env: b.Env, Dir: b.Root, Stdout: &out, Stderr: &out})
	if err != nil {
		return res, fmt.Errorf("run harness: version check: %w", err)
	}
	if code != 0 || !reportsVersion(out.String(), b.Version) {
		return res, fmt.Errorf("run harness: %w: %s did not report %q", ErrVersionMismatch, b.Executable, b.Version)
	}
	res.ExitCode, err = deps.Exec.Run(ctx, Command{
		Path: exe, Args: b.Args, Env: b.Env, Dir: b.Dir, Stdin: bytes.NewReader(b.Stdin), Stdout: deps.Stdout, Stderr: deps.Stderr,
	})
	if err != nil {
		return res, fmt.Errorf("run harness: %w", err)
	}
	return res, nil
}

// reportsVersion says whether the --version output has want as a whole field: "2.1.32 (Claude Code)" and
// "codex-cli 0.172.0" report their versions, and "2.1.326" does not report 2.1.32. A field is trimmed of surrounding
// punctuation and of one leading v.
func reportsVersion(out, want string) bool {
	for _, f := range strings.Fields(out) {
		f = strings.Trim(f, "()[],;:")
		if rest, ok := strings.CutPrefix(f, "v"); ok {
			f = rest
		} else if rest, ok := strings.CutPrefix(f, "V"); ok {
			f = rest
		}
		if f == want {
			return true
		}
	}
	return false
}

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// checkBundle is the part of validation that needs no file system.
func checkBundle(b Bundle) error {
	switch {
	case len(b.Env) == 0:
		return refuse("empty environment")
	case b.Executable == "" || strings.ContainsAny(b.Executable, `/\`) || b.Executable == "." || b.Executable == "..":
		return refuse("executable %q is not a bare name", b.Executable)
	case b.Version == "":
		return refuse("no pinned version")
	}
	for _, p := range []struct{ name, v string }{{"root", b.Root}, {"dir", b.Dir}} {
		if !filepath.IsAbs(p.v) || filepath.Clean(p.v) != p.v {
			return refuse("%s %q is not a clean absolute path", p.name, p.v)
		}
	}
	if underOrEqual(b.Root, b.Dir) || underOrEqual(b.Dir, b.Root) {
		return refuse("root %q and dir %q overlap", b.Root, b.Dir)
	}
	for _, e := range b.Env {
		if !strings.Contains(e, "=") || strings.ContainsRune(e, 0) {
			return refuse("malformed environment entry")
		}
	}
	for _, f := range b.Files {
		if f.Mode != 0o600 && f.Mode != 0o700 {
			return refuse("file %q has mode %o", f.Rel, f.Mode)
		}
	}
	return nil
}

func envValue(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], key+"="); ok {
			return v, true
		}
	}
	return "", false
}

// resolve finds the executable on the bundle's PATH, refuses one inside the workspace, and hashes it.
func resolve(b Bundle) (path, digest string, err error) {
	pathEnv, ok := envValue(b.Env, "PATH")
	if !ok || pathEnv == "" {
		return "", "", refuse("no PATH in the environment")
	}
	realDir := b.Dir
	if d, err := filepath.EvalSymlinks(b.Dir); err == nil {
		realDir = d
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
			continue // a relative entry would resolve against the working directory, so it never resolves
		}
		cand := filepath.Join(dir, b.Executable)
		resolved, rerr := filepath.EvalSymlinks(cand)
		if rerr != nil {
			continue
		}
		st, serr := os.Stat(resolved)
		if serr != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
			continue
		}
		if underOrEqual(cand, b.Dir) || underOrEqual(resolved, b.Dir) || underOrEqual(resolved, realDir) {
			return "", "", refuse("executable %s resolves into the workspace", b.Executable)
		}
		d, herr := hashFile(resolved)
		if herr != nil {
			return "", "", fmt.Errorf("hash executable: %w", herr)
		}
		return resolved, d, nil
	}
	return "", "", refuse("executable %s not found on the PATH", b.Executable)
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// deliver writes Dirs and Files under Root. Root must exist or be creatable, must not be a symlink, and must be empty.
func deliver(b Bundle) error {
	if st, err := os.Lstat(b.Root); err == nil {
		if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
			return refuse("root %q is not a directory", b.Root)
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		if err = os.MkdirAll(b.Root, 0o700); err != nil {
			return fmt.Errorf("create root: %w", err)
		}
	} else {
		return fmt.Errorf("stat root: %w", err)
	}
	root, err := os.OpenRoot(b.Root)
	if err != nil {
		return fmt.Errorf("open root: %w", err)
	}
	defer root.Close()
	d, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open root: %w", err)
	}
	names, err := d.Readdirnames(1)
	_ = d.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read root: %w", err)
	}
	if len(names) > 0 {
		return refuse("root %q is not empty", b.Root)
	}
	for _, dir := range b.Dirs {
		if err = root.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	for _, f := range b.Files {
		if err = root.MkdirAll(filepath.Dir(f.Rel), 0o700); err != nil {
			return fmt.Errorf("create directory of %s: %w", f.Rel, err)
		}
		w, oerr := root.OpenFile(f.Rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(f.Mode))
		if oerr != nil {
			return fmt.Errorf("create %s: %w", f.Rel, oerr)
		}
		_, werr := w.Write(f.Data)
		cerr := w.Close()
		if err = errors.Join(werr, cerr); err != nil {
			return fmt.Errorf("write %s: %w", f.Rel, err)
		}
	}
	return nil
}
