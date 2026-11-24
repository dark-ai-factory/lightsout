// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Command switches-k8s is the WI-23b decision testbed. It runs sample Kubernetes manifests through the product's
// current switch detector, through the real delivery tools in a capped helper process (option a), and through a
// strict YAML subset (option b), and prints the three verdicts side by side.
//
//	go run ./cmd/switches-k8s [-dir DIR] [-only NAME] [-v]
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/testbeds/switchesk8s"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "switches-k8s:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("switches-k8s", flag.ContinueOnError)
	dir := fs.String("dir", "", "load samples from DIR (subdirectories realistic, known-bypass, dos) instead of the built-in set")
	only := fs.String("only", "", "run only files whose name contains NAME")
	verbose := fs.Bool("v", false, "show the detailed reason for every file")
	helper := fs.String("helper", "", "path of the option (a) helper binary (default: build it into ./bin)")
	wall := fs.Duration("wall", 10*time.Second, "wall-clock limit per child process")
	rss := fs.Int64("rss-mib", 512, "hard resident-set limit per child process, in MiB")
	child := fs.String("child", "", "internal: run one view (main or strict) for the sample on stdin")
	name := fs.String("name", "sample.yaml", "internal: the sample's file name for -child")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx := context.Background()
	if *child != "" {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		out, err := switchesk8s.RunChild(ctx, *child, switchesk8s.Sample{Name: *name, Data: data})
		if err != nil {
			return err
		}
		_, err = stdout.Write(out)
		return err
	}

	var samples []switchesk8s.Sample
	var err error
	if *dir != "" {
		samples, err = switchesk8s.DirSamples(*dir)
	} else {
		samples, err = switchesk8s.BuiltinSamples()
	}
	if err != nil {
		return err
	}
	if *only != "" {
		kept := samples[:0]
		for _, s := range samples {
			if strings.Contains(s.Name, *only) {
				kept = append(kept, s)
			}
		}
		samples = kept
	}
	if len(samples) == 0 {
		return fmt.Errorf("no samples selected")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	helperPath := *helper
	if helperPath == "" {
		helperPath, err = buildHelper()
		if err != nil {
			return err
		}
	}
	info, err := switchesk8s.InspectHelper(helperPath)
	if err != nil {
		return err
	}
	caps := switchesk8s.DefaultCaps()
	caps.Wall = *wall
	caps.CPU = *wall
	caps.MaxRSS = *rss << 20
	cfg := switchesk8s.Config{Self: self, Helper: helperPath, Caps: caps}
	rows := switchesk8s.Evaluate(ctx, cfg, samples)
	switchesk8s.Print(stdout, rows, switchesk8s.Summarise(rows), info, caps, *verbose)
	return nil
}

// buildHelper builds the helper into ./bin with the module's pinned dependencies. It must run in the testbeds module.
func buildHelper() (string, error) {
	out, err := filepath.Abs(filepath.Join("bin", "switches-k8s-helper"))
	if err != nil {
		return "", err
	}
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, "./cmd/switches-k8s-helper")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("build helper (run this from the testbeds directory, or pass -helper): %w", err)
	}
	return out, nil
}
