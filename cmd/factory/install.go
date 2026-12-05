// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/preflight"
	"github.com/elliott-davis/lightsout/internal/version"
)

const installUsage = `usage: factory install <command>

commands:
  validate <file>                validate an install config; prints the problems or "ok"
  verify --mirror DIR [--qualifications DIR] --install-revision SHA
         [--github-app-id ID --github-private-key-file FILE [--github-api-url URL]] <file>
                                 check the install config against its deployment manifest, the mirror and
                                 the qualification records; prints one line per check, then "ok (offline checks only;
                                 cluster preflight not run)" if all passed. With the GitHub flags it also reads the
                                 factory's installation and checks its permissions, events and suspension
  bom --mirror DIR [--qualifications DIR] --install-revision SHA <file>
                                 verify as above, then print the bill of materials as JSON
`

// installEnv is what "install verify" is given from outside: the HTTP client that reaches GitHub (nil means the
// default) and the clock.
type installEnv struct {
	HTTPClient *http.Client
	Now        func() time.Time
}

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
		return installVerify(ctx, args[1:], stdout, stderr, installEnv{Now: time.Now})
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
	// The GitHub flags of "install verify" only: with them it also checks the factory's installation.
	appID, keyFile, apiURL string
}

// githubCheck reports whether the GitHub installation check was asked for.
func (o *verifyOptions) githubCheck() bool { return o.appID != "" }

func parseVerifyOptions(name string, args []string, stderr io.Writer) (*verifyOptions, error) {
	o := &verifyOptions{}
	fs := flag.NewFlagSet("factory install "+name, flag.ContinueOnError)
	fs.StringVar(&o.mirror, "mirror", "", "directory holding the mirror: blobs at sha256/<hex> (required)")
	fs.StringVar(&o.qualifications, "qualifications", "", "directory holding the qualification records, laid out like the mirror (default: the mirror)")
	fs.StringVar(&o.revision, "install-revision", "", "full commit ID (40 or 64 hex digits) the install config is at (required)")
	usage := "usage: factory install " + name + " --mirror DIR [--qualifications DIR] --install-revision SHA <file>\n"
	if name == "verify" {
		fs.StringVar(&o.appID, "github-app-id", "", "numeric ID of the factory's GitHub App: also check its installation (needs --github-private-key-file)")
		fs.StringVar(&o.keyFile, "github-private-key-file", "", "PEM file with the App's private key (needs --github-app-id)")
		fs.StringVar(&o.apiURL, "github-api-url", defaultAPIURL, "GitHub REST API root, with a trailing slash")
		usage = "usage: factory install verify --mirror DIR [--qualifications DIR] --install-revision SHA\n" +
			"       [--github-app-id ID --github-private-key-file FILE [--github-api-url URL]] <file>\n"
	}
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
	case (o.appID == "") != (o.keyFile == ""):
		return nil, usageError(stderr, usage, "--github-app-id and --github-private-key-file go together: set both or neither")
	case o.appID != "" && !positiveDecimal.MatchString(o.appID):
		return nil, usageError(stderr, usage, "--github-app-id must be a positive number")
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

// installVerify runs "factory install verify". With the GitHub flags it also reads the factory's installation and checks
// that it grants every permission and subscribes to every event the factory needs. That is a check of grants and
// subscriptions: it does not show that webhooks are delivered, and it does not preflight the cluster.
func installVerify(ctx context.Context, args []string, stdout, stderr io.Writer, env installEnv) error {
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
	failed := len(rep.Failures())
	if o.githubCheck() {
		n, gerr := checkGitHubInstallation(ctx, o, env, stdout)
		if gerr != nil {
			return gerr
		}
		failed += n
	}
	if failed > 0 {
		return fmt.Errorf("install verification failed: %d failed check(s)", failed)
	}
	done := "ok (offline checks only; cluster preflight not run)"
	if o.githubCheck() {
		done = "ok (offline checks and GitHub installation grants and subscriptions; webhook delivery and cluster preflight not checked)"
	}
	_, err = fmt.Fprintln(stdout, done)
	return err
}

// checkGitHubInstallation reads the installation the install config names, as the factory's App, and prints one line
// for the check or one per problem. It returns how many checks failed. A failure to reach or read the installation is an
// error, not a failed check. Nothing it prints or returns holds the JWT, the key or GitHub's own text.
func checkGitHubInstallation(ctx context.Context, o *verifyOptions, env installEnv, stdout io.Writer) (int, error) {
	cfg, err := loadInstall(io.Discard, o.file)
	if err != nil {
		return 0, err
	}
	if cfg, err = cfg.WithRevision(o.revision); err != nil {
		return 0, fmt.Errorf("%w: %w", errUsage, err)
	}
	// The App key signs a JWT for the API URL, so that URL must be the forge the install config names. This runs before
	// any network call.
	if au, perr := url.Parse(o.apiURL); perr != nil || !cfg.IsForgeHost(au.Host) {
		return 0, errors.New("--github-api-url must name a public GitHub host or a host listed in installation.forgeHosts in the install config")
	}
	installID, err := strconv.ParseInt(cfg.Installation().ID, 10, 64)
	if err != nil || installID <= 0 {
		return 0, errors.New("the install config's installation ID is not a GitHub installation number")
	}
	raw, err := readSecretFile(o.keyFile)
	if err != nil {
		return 0, err
	}
	key, err := github.ParsePrivateKey(raw)
	if err != nil {
		return 0, fmt.Errorf("the GitHub App key: %w", err)
	}
	ts, err := github.NewTokenSources(github.TokenConfig{AppID: o.appID, Key: key, BaseURL: o.apiURL, HTTPClient: env.HTTPClient, Clock: env.Now})
	if err != nil {
		return 0, err
	}
	app, err := ts.App(ctx)
	if err != nil {
		return 0, err
	}
	if strconv.FormatInt(app.ID, 10) != o.appID {
		return 0, fmt.Errorf("the credentials belong to GitHub App %d, not %s", app.ID, o.appID)
	}
	inst, err := ts.Installation(ctx, installID)
	if err != nil {
		return 0, fmt.Errorf("read the factory installation: %w", err)
	}
	cerr := github.CheckInstallation(inst, github.FactoryNeeds())
	if cerr == nil {
		_, err = fmt.Fprintln(stdout, "ok github-installation")
		return 0, err
	}
	var ie *github.InstallationError
	if !errors.As(cerr, &ie) {
		return 0, cerr
	}
	for _, p := range ie.Problems {
		if _, err = fmt.Fprintln(stdout, contract.EscapeText("fail github-installation: "+p.Kind+" "+p.Name+": "+p.OwnerAction())); err != nil {
			return 0, err
		}
	}
	return len(ie.Problems), nil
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
