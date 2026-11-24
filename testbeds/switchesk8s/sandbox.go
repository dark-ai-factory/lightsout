// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switchesk8s

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Caps bound one child process. They are the testbed's stand-in for the sandbox a production helper would get.
type Caps struct {
	Wall    time.Duration // wall-clock limit
	CPU     time.Duration // RLIMIT_CPU through ulimit -t, rounded up to whole seconds
	MaxRSS  int64         // hard resident-set limit, enforced by a watchdog that polls and kills
	GoMem   int64         // GOMEMLIMIT: a soft limit that makes the Go GC work harder before the watchdog fires
	MaxOut  int64         // stdout bytes; more kills the child
	MaxProc int           // GOMAXPROCS
}

// DefaultCaps are the caps the CLI uses.
func DefaultCaps() Caps {
	return Caps{Wall: 10 * time.Second, CPU: 10 * time.Second, MaxRSS: 512 << 20, GoMem: 256 << 20, MaxOut: 1 << 20, MaxProc: 1}
}

// Run is what a capped child did.
type Run struct {
	Stdout  []byte
	Elapsed time.Duration
	PeakRSS int64  // bytes, from the kernel's rusage after exit
	CapHit  string // timeout, memory, output, cpu or crash; empty if the child exited 0 within its caps
	Detail  string // the first line of stderr, or the exit status, for a crash
}

// RunCapped runs exe with args and stdin under caps. The child gets GOMEMLIMIT and GOMAXPROCS, an empty
// environment otherwise, and is killed when it exceeds the wall clock, the watchdog's RSS limit or the output cap.
// It never returns until the child is gone.
func RunCapped(ctx context.Context, caps Caps, exe string, args []string, stdin []byte) Run {
	secs := int((caps.CPU + time.Second - 1) / time.Second)
	// ulimit -t is portable to macOS and Linux. ulimit -v (RLIMIT_AS) is not enforced on macOS, so it is not used.
	argv := append([]string{"-c", "ulimit -t " + strconv.Itoa(secs) + "; exec \"$@\"", "sh", exe}, args...)
	cmd := exec.Command("/bin/sh", argv...)
	cmd.Env = []string{"GOMEMLIMIT=" + strconv.FormatInt(caps.GoMem, 10), "GOMAXPROCS=" + strconv.Itoa(caps.MaxProc), "GOGC=50"}
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr limited
	stderr.max = 512
	cmd.Stderr = &stderr
	var (
		mu  sync.Mutex
		hit string
	)
	kill := func(why string) {
		mu.Lock()
		defer mu.Unlock()
		if hit == "" {
			hit = why
			_ = cmd.Process.Kill()
		}
	}
	stdout := &capWriter{max: caps.MaxOut, exceeded: func() { kill("output") }}
	cmd.Stdout = stdout
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Run{CapHit: "crash", Detail: err.Error()}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // owner: this function; ends when done is closed
		defer wg.Done()
		wall := time.NewTimer(caps.Wall)
		defer wall.Stop()
		tick := time.NewTicker(15 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				kill("timeout")
				return
			case <-wall.C:
				kill("timeout")
				return
			case <-tick.C:
				if rss := rssOf(cmd.Process.Pid); rss > caps.MaxRSS {
					kill("memory")
					return
				}
			}
		}
	}()
	_ = cmd.Wait() // the exit status is read from ProcessState below
	close(done)
	wg.Wait()
	elapsed := time.Since(start)
	run := Run{Stdout: stdout.buf, Elapsed: elapsed}
	if ps, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok && ps != nil {
		run.PeakRSS = ps.Maxrss
		if runtime.GOOS != "darwin" {
			run.PeakRSS *= 1024 // Linux reports KiB, macOS bytes
		}
	}
	mu.Lock()
	run.CapHit = hit
	mu.Unlock()
	if run.CapHit == "" && !cmd.ProcessState.Success() {
		run.CapHit = "crash"
		run.Detail = cmd.ProcessState.String()
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGXCPU {
			run.CapHit = "cpu"
		}
		if line, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n"); line != "" {
			run.Detail += ": " + line
		}
	}
	return run
}

// capWriter keeps what the child writes and calls exceeded once it has written more than max bytes.
type capWriter struct {
	buf      []byte
	max      int64
	exceeded func()
}

func (w *capWriter) Write(p []byte) (int, error) {
	if int64(len(w.buf)) <= w.max {
		w.buf = append(w.buf, p...)
		if int64(len(w.buf)) > w.max {
			w.buf = w.buf[:w.max]
			w.exceeded()
		}
	}
	return len(p), nil
}

// limited keeps the first max bytes written to it.
type limited struct {
	buf bytes.Buffer
	max int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (l *limited) String() string { return l.buf.String() }

// rssOf returns the resident set size of pid in bytes, or 0 if it cannot be read.
func rssOf(pid int) int64 {
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
		if err != nil {
			return 0
		}
		f := strings.Fields(string(b))
		if len(f) < 2 {
			return 0
		}
		pages, _ := strconv.ParseInt(f[1], 10, 64)
		return pages * int64(os.Getpagesize())
	}
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return kb << 10
}
