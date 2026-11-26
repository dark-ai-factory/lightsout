// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/preflight"
	"github.com/elliott-davis/lightsout/internal/version"
)

const installUsage = `usage: factory install <command>

commands:
  validate <file>                validate an install config; prints the problems or "ok"
  verify --mirror DIR [--qualifications DIR] --install-revision SHA <file>
                                 check the install config against its deployment manifest, the mirror and
                                 the qualification records; prints one line per check, then "ok (offline checks only;
                                 cluster preflight not run)" if all passed
  bom --mirror DIR [--qualifications DIR] --install-revision SHA <file>
                                 verify as above, then print the bill of materials as JSON
`

// runInstall runs "factory install ...".
func runInstall(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageError(stderr, installUsage, "no install command given")
	}
	switch args[0] {
	case "validate":
		if len(args) != 2 {
			return usageError(stderr, installUsage, "validate takes exactly one file")
		}
		if _, err := loadInstall(stdout, args[1]); err != nil {
			return err
		}
		_, err := fmt.Fprintln(stdout, "ok")
		return err
	case "verify":
		return runInstallVerify(ctx, args[1:], stdout, stderr)
	case "bom":
		return runInstallBOM(ctx, args[1:], stdout, stderr)
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stdout, installUsage)
		return nil
	default:
		return usageError(stderr, installUsage, "unknown install command %q", args[0])
	}
}

// loadInstall reads and validates an install config. Problems are printed to
// stdout one per line (their text is already escaped) and returned as an error
// that says how many.
func loadInstall(stdout io.Writer, name string) (*install.Config, error) {
	f, err := os.Open(name) //nolint:gosec // the operator names the file on the command line; this CLI reads whichever file it is told to
	if err != nil {
		return nil, fmt.Errorf("open install config: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, install.MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read install config: %w", err)
	}
	cfg, err := install.Parse(data)
	if err != nil {
		var ve *install.ValidationError
		if !errors.As(err, &ve) {
			return nil, err
		}
		for _, p := range ve.Problems {
			fmt.Fprintln(stdout, p.String())
		}
		return nil, fmt.Errorf("install config validation failed: %d problem(s)", len(ve.Problems))
	}
	return cfg, nil
}

// verifyOptions are the flags of "install verify" and "install bom".
type verifyOptions struct {
	mirror, qualifications, revision string
	file                             string
}

func parseVerifyOptions(name string, args []string, stderr io.Writer) (*verifyOptions, error) {
	o := &verifyOptions{}
	fs := flag.NewFlagSet("factory install "+name, flag.ContinueOnError)
	fs.StringVar(&o.mirror, "mirror", "", "directory holding the mirror: blobs at sha256/<hex> (required)")
	fs.StringVar(&o.qualifications, "qualifications", "", "directory holding the qualification records, laid out like the mirror (default: the mirror)")
	fs.StringVar(&o.revision, "install-revision", "", "full commit ID (40 or 64 hex digits) the install config is at (required)")
	usage := "usage: factory install " + name + " --mirror DIR [--qualifications DIR] --install-revision SHA <file>\n"
	if err := parseFlags(fs, args, stderr, usage); err != nil {
		return nil, err
	}
	switch {
	case fs.NArg() != 1:
		return nil, usageError(stderr, usage, "%s takes exactly one install file", name)
	case o.mirror == "":
		return nil, usageError(stderr, usage, "--mirror is required")
	case o.revision == "":
		return nil, usageError(stderr, usage, "--install-revision is required")
	}
	if o.qualifications == "" {
		o.qualifications = o.mirror
	}
	o.file = fs.Arg(0)
	return o, nil
}

// offlineChecks loads the install config at its revision, opens the mirror and the qualification directory and runs
// the offline preflight.
func offlineChecks(ctx context.Context, o *verifyOptions, stdout io.Writer) (preflight.Report, deployment.Outcome, error) {
	cfg, err := loadInstall(stdout, o.file)
	if err != nil {
		return preflight.Report{}, deployment.Outcome{}, err
	}
	if cfg, err = cfg.WithRevision(o.revision); err != nil {
		return preflight.Report{}, deployment.Outcome{}, fmt.Errorf("%w: %w", errUsage, err)
	}
	mirror, err := deployment.OpenMirrorDir(o.mirror)
	if err != nil {
		return preflight.Report{}, deployment.Outcome{}, err
	}
	defer mirror.Close()
	quals, err := install.OpenQualificationDir(o.qualifications)
	if err != nil {
		return preflight.Report{}, deployment.Outcome{}, err
	}
	defer quals.Close()
	return preflight.Offline(ctx, cfg, mirror, quals)
}

// runInstallVerify runs "factory install verify".
func runInstallVerify(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o, err := parseVerifyOptions("verify", args, stderr)
	if err != nil {
		return err
	}
	rep, _, err := offlineChecks(ctx, o, stdout)
	if err != nil {
		return err
	}
	if werr := rep.WriteText(stdout); werr != nil {
		return werr
	}
	if !rep.OK() {
		return fmt.Errorf("install verification failed: %d failed check(s)", len(rep.Failures()))
	}
	_, err = fmt.Fprintln(stdout, "ok (offline checks only; cluster preflight not run)")
	return err
}

// runInstallBOM runs "factory install bom".
func runInstallBOM(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o, err := parseVerifyOptions("bom", args, stderr)
	if err != nil {
		return err
	}
	rep, out, err := offlineChecks(ctx, o, stderr)
	if err != nil {
		return err
	}
	if !rep.OK() || out.Verified == nil {
		if werr := rep.WriteText(stderr); werr != nil {
			return werr
		}
		return errors.New("refusing to write a bill of materials: the installation is not verified")
	}
	bom, err := out.Verified.BOM(version.String())
	if err != nil {
		return err
	}
	_, err = stdout.Write(bom.Marshal())
	return err
}
