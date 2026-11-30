// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

const catalogUsage = `usage: factory catalog <command>

commands:
  export --dir DIR               write every catalog template blob to DIR/sha256/<hex> (the mirror layout) and print
                                 one manifest component line per template, then the launch policy digest of each
                                 harness kind to pin in the install config as harness.policy
  check --install FILE --install-revision SHA
                                 check every enabled role of the install config against the catalog templates it pins
                                 and its harness policy pin against the one the factory renders; prints the problems
                                 or "ok"
`

// runCatalog runs "factory catalog ...".
func runCatalog(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageError(stderr, catalogUsage, "no catalog command given")
	}
	switch args[0] {
	case "export":
		return runCatalogExport(args[1:], stdout, stderr)
	case "check":
		return runCatalogCheck(ctx, args[1:], stdout, stderr)
	default:
		if isHelpArg(args[0]) {
			fmt.Fprint(stdout, catalogUsage)
			return nil
		}
		return usageError(stderr, catalogUsage, "unknown catalog command %q", args[0])
	}
}

func runCatalogExport(args []string, stdout, stderr io.Writer) error {
	var dir string
	fs := flag.NewFlagSet("factory catalog export", flag.ContinueOnError)
	fs.StringVar(&dir, "dir", "", "directory to write the template blobs to, as sha256/<hex> (required)")
	usage := "usage: factory catalog export --dir DIR\n"
	if err := parseFlags(fs, args, stderr, usage); err != nil {
		return err
	}
	if fs.NArg() != 0 || dir == "" {
		return usageError(stderr, usage, "--dir is required and export takes no other argument")
	}
	cat, err := catalog.New()
	if err != nil {
		return fmt.Errorf("load catalog: %w", err)
	}
	blobs := filepath.Join(dir, "sha256")
	if err := os.MkdirAll(blobs, 0o755); err != nil { //nolint:gosec // a mirror directory holds public blobs and is read by other users
		return fmt.Errorf("create mirror directory: %w", err)
	}
	templates := cat.Templates()
	for i := range templates {
		t := &templates[i]
		if err := writeBlob(blobs, t.Digest(), t.Blob()); err != nil {
			return fmt.Errorf("export template %s: %w", t.Name(), err)
		}
		fmt.Fprintf(stdout, "- { kind: template, name: %q, version: %q, digest: %q, size: %d }\n", t.Name(), t.Version(), t.Digest(), len(t.Blob()))
	}
	for _, k := range []harness.Kind{harness.KindClaudeCode, harness.KindCodex} {
		fmt.Fprintf(stdout, "# harness %s policy %s\n", k, harness.PolicyDigest(k))
	}
	return nil
}

// isHelpArg reports whether a is one of the spellings of a request for help.
func isHelpArg(a string) bool { return slices.Contains(strings.Fields("-h -help --help help"), a) }

// writeBlob writes data to dir/<hex of digest>. It refuses to replace a file that holds other bytes: a digest names
// exactly one blob, so a different file there is a corrupt or hostile mirror.
func writeBlob(dir, digest string, data []byte) error {
	name := filepath.Join(dir, strings.TrimPrefix(digest, "sha256:"))
	// Lstat, so a symlink (dangling or not) is seen as a symlink and never followed.
	info, err := os.Lstat(name)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s exists and is not a regular file: refusing to use it", name)
		}
		existing, rerr := os.ReadFile(name)
		if rerr != nil {
			return fmt.Errorf("read %s: %w", name, rerr)
		}
		if !bytes.Equal(existing, data) {
			return fmt.Errorf("%s exists and holds other bytes: refusing to overwrite it", name)
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("stat %s: %w", name, err)
	}
	// O_EXCL fails on any existing path, a symlink included, so a link planted after the Lstat is not followed.
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // template blobs are public mirror content
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	if _, err := f.Write(data); err != nil {
		return errors.Join(fmt.Errorf("write %s: %w", name, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", name, err)
	}
	return nil
}

// codeHarnessPolicyMismatch is the problem code of a role whose pinned harness policy digest is not the one the
// factory renders for its harness kind.
const codeHarnessPolicyMismatch = "harness-policy-mismatch"

func runCatalogCheck(_ context.Context, args []string, stdout, stderr io.Writer) error {
	var file, revision string
	fs := flag.NewFlagSet("factory catalog check", flag.ContinueOnError)
	fs.StringVar(&file, "install", "", "the install config to check (required)")
	fs.StringVar(&revision, "install-revision", "", "full commit ID (40 or 64 hex digits) the install config is at (required)")
	usage := "usage: factory catalog check --install FILE --install-revision SHA\n"
	if err := parseFlags(fs, args, stderr, usage); err != nil {
		return err
	}
	switch {
	case fs.NArg() != 0:
		return usageError(stderr, usage, "check takes no other argument")
	case file == "":
		return usageError(stderr, usage, "--install is required")
	case revision == "":
		return usageError(stderr, usage, "--install-revision is required")
	}
	cfg, err := loadInstall(stdout, file)
	if err != nil {
		return err
	}
	if cfg, err = cfg.WithRevision(revision); err != nil {
		return err
	}
	cat, err := catalog.New()
	if err != nil {
		return fmt.Errorf("load catalog: %w", err)
	}
	problems, err := catalog.CheckInstall(cfg, cat)
	if err != nil {
		return fmt.Errorf("check install: %w", err)
	}
	for _, role := range cfg.Roles() {
		profile, _ := cfg.Role(role)
		want := harness.PolicyDigest(harness.Kind(profile.Profile.Harness.Name))
		if got := profile.Profile.Harness.Policy; got != want {
			problems = append(problems, catalog.Problem{
				Role: role, Code: codeHarnessPolicyMismatch,
				Message: fmt.Sprintf("the pinned policy is %s, the factory renders %s for harness %s", got, want, profile.Profile.Harness.Name),
			})
		}
	}
	slices.SortStableFunc(problems, func(a, b catalog.Problem) int {
		return cmp.Or(cmp.Compare(a.Role, b.Role), cmp.Compare(a.Code, b.Code))
	})
	if len(problems) == 0 {
		_, err := fmt.Fprintln(stdout, "ok")
		return err
	}
	for _, p := range problems {
		fmt.Fprintf(stdout, "role %s: %s: %s\n", yamlsafe.Escape(p.Role, 128), yamlsafe.Escape(p.Code, 64), yamlsafe.Escape(p.Message, 300))
	}
	return fmt.Errorf("catalog check failed: %d problem(s)", len(problems))
}
