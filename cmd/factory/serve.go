// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/api"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/authz"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/halt"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/loop"
	"github.com/elliott-davis/lightsout/internal/server"
	"github.com/elliott-davis/lightsout/internal/store"
	"github.com/elliott-davis/lightsout/internal/store/checkpoint"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/internal/store/pgstore"
	"github.com/elliott-davis/lightsout/internal/verify"
	"github.com/elliott-davis/lightsout/internal/version"
)

const serveUsage = `usage: factory serve [flags]

Runs the control plane against GitHub: the webhook receiver, the event loop and the audit checkpoints.
The flags are not a stable interface until WI-40.

Every file flag names a file the operator controls. Secrets are read from files, never from flags.

--store memory is for development: it needs --listen on a loopback IP (127.0.0.1:PORT or [::1]:PORT).
The install config's verify.advisoryRepos must all be --repository IDs.
`

const (
	maxSecretFile   = 64 << 10
	readinessTTL    = 5 * time.Second
	defaultAPIURL   = "https://api.github.com/"
	storePostgres   = "postgres"
	storeMemory     = "memory"
	githubForgeName = "github"
)

var positiveDecimal = regexp.MustCompile(`^[1-9]\d{0,18}$`)

// serveOptions are the flags of "factory serve". The flag surface is not stable until WI-40, which settles the
// deployment shape.
type serveOptions struct {
	listen          string
	installFile     string
	installRevision string
	store           string
	postgresURLFile string
	checkpointDir   string
	bootstrap       bool
	apiURL          string
	graphqlURL      string
	appID           string
	privateKeyFile  string
	// The ruleset auditor (#25) is optional, and its three flags are all or none.
	auditorAppID          string
	auditorInstallationID string
	auditorKeyFile        string
	webhookSecretFiles    stringList
	repositories          stringList
}

// serveEnv is everything buildServe takes from the process, so a test runs it with a fake GitHub, a fixed listener
// and no real clock.
type serveEnv struct {
	Now        func() time.Time
	Sleep      func(ctx context.Context, d time.Duration) error
	Logger     *slog.Logger
	Stderr     io.Writer    // where install config problems are listed
	Listener   net.Listener // nil means listen on --listen
	HTTPClient *http.Client // nil means the default client
}

// serveApp is a built, not yet running control plane.
type serveApp struct {
	srv *server.Server
	// writer posts to GitHub with the least-privilege write token: the halt service and verify's checks.
	writer *github.Client
	// labels adds and removes the verify labels with the label token, which alone holds pull_requests:write.
	labels *github.LabelWriter
	// reader holds the read token. Its write methods fail before any request (SEC-3).
	reader *github.Client
	// queue is the merge queue: reads through the reader and Enqueue and Dequeue with the queue token.
	queue *github.QueueWriter
	st    store.Store
	// tasks are the loop's periodic tasks.
	tasks []loop.Task
}

// close releases the store.
func (a *serveApp) close() error { return a.st.Close() }

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// runServe runs "factory serve".
func runServe(ctx context.Context, args []string, _, stderr io.Writer) error {
	fs := flag.NewFlagSet("factory serve", flag.ContinueOnError)
	var o serveOptions
	fs.StringVar(&o.listen, "listen", ":8080", "address to listen on")
	fs.StringVar(&o.installFile, "install", "", "install config file (required)")
	fs.StringVar(&o.installRevision, "install-revision", "", "full commit ID (40 or 64 hex digits) the install config is at (required)")
	fs.StringVar(&o.store, "store", storePostgres, "state store: postgres, or memory (development only: nothing survives a restart)")
	fs.StringVar(&o.postgresURLFile, "postgres-url-file", "", "file holding the PostgreSQL URL (required for --store postgres)")
	fs.StringVar(&o.checkpointDir, "checkpoint-dir", "", "existing directory for the audit checkpoints (required)")
	fs.BoolVar(&o.bootstrap, "bootstrap", false, "allow audit chains that have entries but no checkpoint yet (a deliberate first-run action)")
	fs.StringVar(&o.apiURL, "github-api-url", defaultAPIURL, "GitHub REST API root, with a trailing slash")
	fs.StringVar(&o.graphqlURL, "github-graphql-url", "", "GitHub GraphQL endpoint, if not derived from the API root")
	fs.StringVar(&o.appID, "github-app-id", "", "numeric ID of the factory's GitHub App (required)")
	fs.StringVar(&o.privateKeyFile, "github-private-key-file", "", "PEM file with the App's private key (required)")
	fs.StringVar(&o.auditorAppID, "github-auditor-app-id", "", "numeric ID of the ruleset-auditor GitHub App (optional: without it every merge needs lights-on)")
	fs.StringVar(&o.auditorInstallationID, "github-auditor-installation-id", "", "numeric ID of the ruleset-auditor App's installation")
	fs.StringVar(&o.auditorKeyFile, "github-auditor-private-key-file", "", "PEM file with the ruleset-auditor App's private key")
	fs.Var(&o.webhookSecretFiles, "github-webhook-secret-file", "file holding a webhook secret; repeat it to accept two during a rotation (at least one)")
	fs.Var(&o.repositories, "repository", "numeric ID of a repository in scope; repeat it (at least one)")
	if err := parseFlags(fs, args, stderr, serveUsage); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() != 0 {
		return usageError(stderr, serveUsage, "serve takes no arguments")
	}
	if msg := o.problem(); msg != "" {
		return usageError(stderr, serveUsage, "%s", msg)
	}
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	app, err := buildServe(ctx, o, serveEnv{Now: time.Now, Sleep: sleepCtx, Logger: logger, Stderr: stderr})
	if err != nil {
		return err
	}
	runErr := app.srv.Run(ctx)
	if cerr := app.close(); cerr != nil {
		runErr = errors.Join(runErr, fmt.Errorf("close store: %w", cerr))
	}
	return runErr
}

// auditorConfigured reports whether the ruleset-auditor flags are set. problem has refused a partial set.
func (o *serveOptions) auditorConfigured() bool {
	return o.auditorAppID != "" && o.auditorInstallationID != "" && o.auditorKeyFile != ""
}

// problem names the first flag that is missing or malformed, or returns "".
func (o *serveOptions) problem() string {
	switch {
	case o.installFile == "":
		return "--install is required"
	case !revisionRE.MatchString(o.installRevision):
		return "--install-revision is required: the full 40 or 64 digit lowercase hex commit the install config is at"
	case o.store != storePostgres && o.store != storeMemory:
		return "--store must be postgres or memory"
	case o.store == storePostgres && o.postgresURLFile == "":
		return "--postgres-url-file is required with --store postgres"
	case o.store == storeMemory && o.postgresURLFile != "":
		return "--postgres-url-file is only for --store postgres"
	case o.checkpointDir == "":
		return "--checkpoint-dir is required"
	case !positiveDecimal.MatchString(o.appID):
		return "--github-app-id is required and must be a number"
	case o.privateKeyFile == "":
		return "--github-private-key-file is required"
	case (o.auditorAppID != "" || o.auditorInstallationID != "" || o.auditorKeyFile != "") && !o.auditorConfigured():
		return "--github-auditor-app-id, --github-auditor-installation-id and --github-auditor-private-key-file go together: set all three or none"
	case o.auditorConfigured() && (!positiveDecimal.MatchString(o.auditorAppID) || !positiveDecimal.MatchString(o.auditorInstallationID)):
		return "--github-auditor-app-id and --github-auditor-installation-id must be numbers"
	case len(o.webhookSecretFiles) == 0:
		return "at least one --github-webhook-secret-file is required"
	case len(o.webhookSecretFiles) > api.MaxSecrets:
		return fmt.Sprintf("at most %d --github-webhook-secret-file flags are accepted", api.MaxSecrets)
	case len(o.repositories) == 0:
		return "at least one --repository is required"
	case o.listen == "":
		return "--listen must not be empty"
	case o.store == storeMemory && !loopbackListen(o.listen):
		return "--store memory needs --listen on a loopback IP address, such as 127.0.0.1:8787 or [::1]:8787: the memory store is for development and its audit chain does not survive a restart"
	}
	for _, r := range o.repositories {
		if !positiveDecimal.MatchString(r) {
			return "--repository must be a positive number: the repository's numeric ID, not its name"
		}
	}
	for _, name := range []string{o.apiURL, o.graphqlURL} {
		if name == "" {
			continue
		}
		if u, err := url.Parse(name); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return "the GitHub URLs must be absolute http or https URLs"
		}
	}
	u, err := url.Parse(o.apiURL)
	if err != nil || !strings.HasSuffix(u.Path, "/") {
		return "--github-api-url needs a trailing slash"
	}
	if o.graphqlURL != "" {
		// The installation token is sent to the API origin only, so a GraphQL endpoint elsewhere would either be
		// refused at run time or carry the token to another host.
		if g, gerr := url.Parse(o.graphqlURL); gerr != nil || g.Scheme != u.Scheme || g.Host != u.Host {
			return "--github-graphql-url must have the same scheme and host as --github-api-url"
		}
	}
	return ""
}

// loopbackListen reports whether addr is host:port with a host that is a loopback IP literal. The empty host (all
// interfaces), 0.0.0.0, :: and names, "localhost" included, are not.
func loopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// readSecretFile reads a file the operator named, at most [maxSecretFile] bytes. An error names the file, never its
// contents.
func readSecretFile(name string) ([]byte, error) {
	f, err := os.Open(name) //nolint:gosec // the operator names the secret file on the command line; this CLI reads whichever file it is told to
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, errors.Unwrap(err))
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSecretFile+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if len(data) > maxSecretFile {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, maxSecretFile)
	}
	return data, nil
}

// staticSecrets serves the webhook secrets loaded at startup. Callers never log them.
type staticSecrets struct {
	forge   string
	secrets [][]byte
}

func (s staticSecrets) WebhookSecrets(_ context.Context, name string) ([][]byte, error) {
	if name != s.forge {
		return nil, fmt.Errorf("no webhook secrets for forge %q", name)
	}
	out := make([][]byte, len(s.secrets))
	for i, v := range s.secrets {
		out[i] = bytes.Clone(v)
	}
	return out, nil
}

// serveSecrets are the secrets read from files.
type serveSecrets struct {
	pgURL   string
	pem     []byte
	webhook [][]byte
	// auditorPEM is the ruleset auditor's key, set only when its flags are.
	auditorPEM []byte
}

func loadServeSecrets(o *serveOptions) (serveSecrets, error) {
	var s serveSecrets
	var err error
	if o.store == storePostgres {
		raw, rerr := readSecretFile(o.postgresURLFile)
		if rerr != nil {
			return s, rerr
		}
		if s.pgURL = strings.TrimSpace(string(raw)); s.pgURL == "" {
			return s, fmt.Errorf("%s is empty", o.postgresURLFile)
		}
	}
	if s.pem, err = readSecretFile(o.privateKeyFile); err != nil {
		return s, err
	}
	if o.auditorConfigured() {
		if s.auditorPEM, err = readSecretFile(o.auditorKeyFile); err != nil {
			return s, err
		}
	}
	for _, name := range o.webhookSecretFiles {
		raw, rerr := readSecretFile(name)
		if rerr != nil {
			return s, rerr
		}
		raw = bytes.TrimSuffix(bytes.TrimSuffix(raw, []byte("\n")), []byte("\r"))
		if len(raw) == 0 {
			return s, fmt.Errorf("webhook secret file %s is empty", name)
		}
		s.webhook = append(s.webhook, raw)
	}
	return s, nil
}

// redact replaces every secret in err's text. The wrapped error is dropped when the text changed, so a driver that
// echoes a connection string cannot carry it out.
func redact(err error, secrets ...string) error {
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}

// buildServe builds the control plane, in an order that opens the listener last: configuration, store, GitHub
// credentials (the installation's permissions and events are checked first, then the read, write and label tokens are
// minted now, so a bad key, a missing grant, a missing event subscription or a wrong App ID stops the start; the
// merge-queue token is minted on its first use), then the loop and the HTTP surface. server.Run then verifies the audit
// chains before it listens.
func buildServe(ctx context.Context, o serveOptions, env serveEnv) (*serveApp, error) {
	startedAt := env.Now()
	// (a) the install config, the secrets and the store.
	cfg, err := loadInstall(env.Stderr, o.installFile)
	if err != nil {
		return nil, err
	}
	if cfg, err = cfg.WithRevision(o.installRevision); err != nil {
		return nil, err
	}
	inst := cfg.Installation()
	if inst.Forge != githubForgeName {
		return nil, fmt.Errorf("the install config is for forge %q, serve supports only %s", inst.Forge, githubForgeName)
	}
	// The App key signs a JWT for the API URL, so that URL must be the forge the install config names. This runs
	// before any network call.
	if au, perr := url.Parse(o.apiURL); perr != nil || !cfg.IsForgeHost(au.Host) {
		return nil, errors.New("--github-api-url must name a public GitHub host or a host listed in installation.forgeHosts in the install config")
	}
	// The installation must say where its admins halt and resume it (SEC-6), and that place must be one the factory
	// serves: a halt that nobody can post could not be undone.
	ctl, ok := cfg.ControlIssue()
	if !ok {
		return nil, errors.New("the install config needs halt.controlIssue (SEC-6): the issue where admins post /lightsout halt and /lightsout resume")
	}
	if !slices.Contains([]string(o.repositories), ctl.Repo) {
		return nil, fmt.Errorf("halt.controlIssue.repo %q (SEC-6) is not one of the --repository IDs", ctl.Repo)
	}
	// An advisory repository is one the install config says needs no required check yet (verify.advisoryRepos): it must be
	// one the factory serves, or the declaration would silently do nothing, and a typo would hide it (SEC-2).
	for _, r := range cfg.AdvisoryRepos() {
		if !slices.Contains([]string(o.repositories), r) {
			return nil, fmt.Errorf("verify.advisoryRepos names repository %q (SEC-2), which is not one of the --repository IDs", r)
		}
	}
	// Advisory mode is only safe when the auditor shows the bypass list; without it the install is refused anyway, so
	// refuse the start instead of running a mode that cannot take effect (SEC-2, SEC-11).
	if len(cfg.AdvisoryRepos()) > 0 && !o.auditorConfigured() {
		return nil, errors.New("verify.advisoryRepos needs the ruleset auditor (SEC-2, SEC-11): set --github-auditor-app-id, --github-auditor-installation-id and --github-auditor-private-key-file")
	}
	if adv := cfg.AdvisoryRepos(); len(adv) > 0 {
		env.Logger.WarnContext(ctx, "verify_advisory_repos", "repositories", adv)
	}
	installationID, err := strconv.ParseInt(inst.ID, 10, 64)
	if err != nil || installationID <= 0 || strconv.FormatInt(installationID, 10) != inst.ID {
		return nil, errors.New("the installation ID in the install config must be a positive decimal number: it is the GitHub installation ID")
	}
	secrets, err := loadServeSecrets(&o)
	if err != nil {
		return nil, err
	}
	key, err := github.ParsePrivateKey(secrets.pem)
	if err != nil {
		return nil, err
	}
	repos := make([]int64, len(o.repositories))
	for i, r := range o.repositories {
		if repos[i], err = strconv.ParseInt(r, 10, 64); err != nil || repos[i] <= 0 {
			return nil, fmt.Errorf("repository %q is not a positive number", r)
		}
	}
	st, err := openStore(ctx, o.store, secrets.pgURL, env)
	if err != nil {
		return nil, err
	}
	// The checkpoint directory is checked before the first request to GitHub, so a bad one stops the start with
	// no token minted.
	sink, err := checkpoint.NewFile(o.checkpointDir)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	if o.store == storeMemory {
		if err = requireEmptyCheckpoints(ctx, sink); err != nil {
			_ = st.Close()
			return nil, err
		}
	}
	app, err := wire(ctx, &o, env, &wiring{cfg: cfg, installationID: installationID, repos: repos, key: key, secrets: secrets, st: st, sink: sink, startedAt: startedAt})
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	return app, nil
}

// requireEmptyCheckpoints refuses a checkpoint directory that already holds a checkpoint for either chain. The memory
// store starts with empty chains, so a leftover checkpoint would make the startup verify fail with a chain that ends
// before its checkpoint (NFR-4).
func requireEmptyCheckpoints(ctx context.Context, sink *checkpoint.File) error {
	for _, chain := range store.Chains() {
		_, ok, err := sink.Load(ctx, chain)
		if err != nil {
			return fmt.Errorf("read the %s checkpoint: %w", chain, err)
		}
		if ok {
			return fmt.Errorf("the memory store needs an empty --checkpoint-dir: it already holds a checkpoint for the %s chain", chain)
		}
	}
	return nil
}

func openStore(ctx context.Context, kind, pgURL string, env serveEnv) (store.Store, error) {
	if kind == storeMemory {
		env.Logger.WarnContext(ctx, "memory_store_development_only: nothing is kept across a restart, so the checkpoint directory must be empty at every start")
		st, err := memstore.New(env.Now)
		if err != nil {
			return nil, fmt.Errorf("open memory store: %w", err)
		}
		return st, nil
	}
	st, err := pgstore.Open(ctx, pgstore.Config{URL: pgURL, Clock: env.Now, Logger: env.Logger})
	if err != nil {
		return nil, redact(fmt.Errorf("open postgres store: %w", err), pgURL)
	}
	return st, nil
}

// wiring is what buildServe has read and opened before it touches the network.
type wiring struct {
	cfg            *install.Config
	installationID int64
	repos          []int64
	key            crypto.Signer
	secrets        serveSecrets
	st             store.Store
	sink           *checkpoint.File
	// startedAt is when buildServe began: the verifier watches every repository from no later than it (SEC-2).
	startedAt time.Time
}

// githubClients are the GitHub clients: the reader holds the read token, the writer the write token, the label writer
// the label token (pull_requests:write, behind a route allowlist) and the queue writer the merge-queue token (both
// read through the reader).
type githubClients struct {
	reader, writer *github.Client
	labels         *github.LabelWriter
	queue          *github.QueueWriter
	appID          string
	// botID is the forge ID of the App's bot account: the author of every comment the factory posts.
	botID string
}

// connectGitHub proves the credentials and builds the clients. It reads the installation and refuses it unless it
// grants every permission and subscribes to every event the factory needs, and none of the permissions that could write
// code (SEC-3), then it mints the read, write and label tokens, so a bad key, a missing or downgraded grant, a revoked
// or suspended installation or a wrong App ID stops the start here, before anything listens. The merge-queue token is
// not minted here (see below), but the installation must already grant merge_queues at read.
func connectGitHub(ctx context.Context, o *serveOptions, env serveEnv, w *wiring) (*githubClients, error) {
	ts, err := github.NewTokenSources(github.TokenConfig{
		AppID: o.appID, Key: w.key, BaseURL: o.apiURL, HTTPClient: env.HTTPClient, Clock: env.Now, Logger: env.Logger,
	})
	if err != nil {
		return nil, err
	}
	app, err := ts.App(ctx)
	if err != nil {
		return nil, err
	}
	if strconv.FormatInt(app.ID, 10) != o.appID {
		return nil, fmt.Errorf("the credentials belong to GitHub App %d, not %s", app.ID, o.appID)
	}
	inst, err := ts.Installation(ctx, w.installationID)
	if err != nil {
		return nil, fmt.Errorf("read the factory installation: %w", err)
	}
	if err = github.CheckInstallation(inst, github.FactoryNeeds()); err != nil {
		return nil, fmt.Errorf("the factory installation: %w", err)
	}
	env.Logger.InfoContext(ctx, "github_installation_checked", "installation_id", inst.ID)
	read, err := ts.Source(github.TokenSpec{InstallationID: w.installationID, RepoIDs: w.repos, Permissions: github.ReadPermissions()})
	if err != nil {
		return nil, err
	}
	write, err := ts.Source(github.TokenSpec{InstallationID: w.installationID, RepoIDs: w.repos, Permissions: github.WritePermissions()})
	if err != nil {
		return nil, err
	}
	label, err := ts.Source(github.TokenSpec{InstallationID: w.installationID, RepoIDs: w.repos, Permissions: github.LabelPermissions()})
	if err != nil {
		return nil, err
	}
	queue, err := ts.Source(github.TokenSpec{InstallationID: w.installationID, RepoIDs: w.repos, Permissions: github.QueuePermissions()})
	if err != nil {
		return nil, err
	}
	// The queue token is minted on first use, not here: Enqueue has no reachable caller until WI-19a, so a startup mint
	// would stop a start that nothing needs. The installation check above requires merge_queues only at read (for the
	// merge_group subscription), so a missing write grant is not caught at startup. WI-19a must add QueuePermissions
	// to FactoryNeeds and "queue" to this loop when it wires Enqueue.
	for name, src := range map[string]*github.TokenSource{permRead: read, "write": write, "label": label} {
		if _, err = src.Token(ctx); err != nil {
			return nil, fmt.Errorf("mint the %s token: %w", name, err)
		}
	}
	mk := func(tokens github.TokenProvider, f github.Factory, lookup github.CommitLookup) (*github.Client, error) {
		return github.New(github.Config{
			BaseURL: o.apiURL, GraphQLURL: o.graphqlURL, HTTPClient: env.HTTPClient, Tokens: tokens, Factory: f,
			CommitLookup: lookup, Clock: env.Now, Logger: env.Logger,
		})
	}
	appIDText := strconv.FormatInt(app.ID, 10)
	// The reader carries no bot ID, so its write methods fail before any request: only the writer, which holds the
	// write token, can post (SEC-3).
	reader, err := mk(read, github.Factory{AppID: appIDText}, nil)
	if err != nil {
		return nil, err
	}
	bot, err := reader.ResolveBot(ctx, app.Slug)
	if err != nil {
		return nil, fmt.Errorf("resolve the bot account of the App: %w", err)
	}
	c := &githubClients{appID: appIDText, reader: reader, botID: bot.ID}
	// The write token has no contents grant, so the reader answers "does this commit exist" for a 422 on a check run.
	if c.writer, err = mk(write, github.Factory{AppID: appIDText, BotID: bot.ID, BotLogin: bot.Login}, reader); err != nil {
		return nil, err
	}
	if c.labels, err = github.NewLabelWriter(github.LabelWriterConfig{
		BaseURL: o.apiURL, Tokens: label, Reader: reader, HTTPClient: env.HTTPClient, Clock: env.Now, Logger: env.Logger,
		Factory: github.Factory{AppID: appIDText, BotID: bot.ID, BotLogin: bot.Login}, Prefix: verify.LabelPrefix,
	}); err != nil {
		return nil, err
	}
	if c.queue, err = github.NewQueueWriter(github.QueueWriterConfig{
		BaseURL: o.apiURL, GraphQLURL: o.graphqlURL, Tokens: queue, Reader: reader, HTTPClient: env.HTTPClient, Clock: env.Now, Logger: env.Logger,
	}); err != nil {
		return nil, err
	}
	return c, nil
}

// wire connects to GitHub and builds the loop, the HTTP surface and the server.
func wire(ctx context.Context, o *serveOptions, env serveEnv, w *wiring) (*serveApp, error) {
	gc, err := connectGitHub(ctx, o, env, w)
	if err != nil {
		return nil, err
	}
	installationID := strconv.FormatInt(w.installationID, 10)
	scope, err := loop.NewStaticScope(githubForgeName, []string{installationID}, o.repositories)
	if err != nil {
		return nil, err
	}
	auditLog, err := audit.New(w.st.Denials(), env.Now)
	if err != nil {
		return nil, fmt.Errorf("audit log: %w", err)
	}
	az, err := authz.New(w.cfg.AuthzConfig(), w.cfg.RoleSource(), auditLog, env.Now)
	if err != nil {
		return nil, fmt.Errorf("authorizer: %w", err)
	}
	ctl, _ := w.cfg.ControlIssue() // buildServe refused a config without one
	if cerr := checkControlIssue(ctx, gc.reader, ctl); cerr != nil {
		return nil, cerr
	}
	// Halt and resume (SEC-6). The gate fences the loop here. The session fence (WI-31, WI-33a adds the quota
	// scheduler to Fencers) joins when it is wired into serve. Verify's revocation of published passes is a task of the
	// loop below; the merge queue itself is never dequeued (docs/design/halt.md).
	gate := halt.NewGate(w.st, w.cfg.Installation().ID)
	svc, err := halt.New(halt.Deps{
		Gate: gate, Store: w.st, Install: staticInstall{cfg: w.cfg}, Denials: auditLog, Comments: gc.reader, Poster: gc.writer,
		Now: env.Now, Rand: rand.Reader, Logger: env.Logger,
	}, halt.Config{InstallID: w.cfg.Installation().ID, Forge: githubForgeName, FactoryActorID: gc.botID})
	if err != nil {
		return nil, fmt.Errorf("halt service: %w", err)
	}
	if err = svc.Ensure(ctx); err != nil {
		return nil, fmt.Errorf("create the halt state: %w", err)
	}
	verifier, err := newVerifier(ctx, o, env, w, gc, verifyParts{audit: auditLog, gate: gate, scope: scope})
	if err != nil {
		return nil, err
	}
	// Only the halt verbs are registered. verifier.Verbs() (the lights-on and path-exception approvals) and
	// activation.Verb() wait for WI-36c (#123): a non-control verb must not be wired until halted command comments stop
	// polling GetComment every 30s (halt.md "Open items"). Until then lights-on approvals are unreachable. WI-19 adds
	// the issue verbs.
	router, err := loop.NewRouter(loop.RouterDeps{Authz: az, Reader: gc.reader, Now: env.Now, Logger: env.Logger, IssueVerbs: svc.Verbs(), Fence: gate},
		loop.RouterConfig{Forge: githubForgeName})
	if err != nil {
		return nil, err
	}
	events, err := loop.NewEvents(loop.EventsDeps{Store: w.st, Scope: scope, Reader: gc.reader, Commands: router, Logger: env.Logger, Fence: gate, Verify: verifier},
		loop.EventsConfig{Forge: githubForgeName, InstallationID: installationID})
	if err != nil {
		return nil, err
	}
	tasks := serveTasks(events, svc, verifier)
	host, _ := os.Hostname() // only names the lease owner
	lp, err := loop.New(loop.Deps{
		Store: w.st, Now: env.Now, Sleep: env.Sleep, Jitter: mrand.Float64, Logger: env.Logger,
		Handlers: events.Handlers(), Tasks: tasks,
	}, loop.Config{Owner: fmt.Sprintf("%s/%d", host, os.Getpid())})
	if err != nil {
		return nil, err
	}
	ready, err := server.NewReadiness(env.Now, readinessTTL, func(ctx context.Context) error {
		return w.st.Tx(ctx, func(context.Context, store.Txn) error { return nil })
	})
	if err != nil {
		return nil, err
	}
	handler, err := api.New(api.Deps{
		Logger: env.Logger, Receipts: api.StoreReceipts{Store: w.st}, Readiness: ready,
		Secrets: staticSecrets{forge: githubForgeName, secrets: w.secrets.webhook}, Scope: scope, Audit: auditLog,
		Identity: "github-app:" + gc.appID, Version: version.String(),
		Parsers: map[string]forge.EventParser{githubForgeName: github.Parse},
	})
	if err != nil {
		return nil, err
	}
	srv, err := server.New(server.Deps{
		Store: w.st, Sink: w.sink, Handler: handler, Readiness: ready, Loop: lp, Sleep: env.Sleep, Logger: env.Logger, Listener: env.Listener,
	}, server.Config{Addr: o.listen, Bootstrap: o.bootstrap})
	if err != nil {
		return nil, err
	}
	return &serveApp{srv: srv, writer: gc.writer, labels: gc.labels, reader: gc.reader, queue: gc.queue, st: w.st, tasks: tasks}, nil
}

// staticInstall serves the install config loaded at startup, as the halt service's source of the current config.
type staticInstall struct{ cfg *install.Config }

func (s staticInstall) Current(context.Context) (*install.Config, error) { return s.cfg, nil }

// InstallRevision is the revision of the install config loaded at startup, the same for every repository.
func (s staticInstall) InstallRevision(context.Context, forge.RepoID) (string, error) {
	return s.cfg.Revision(), nil
}

// checkControlIssue refuses to start unless the control issue exists and is an issue, not a pull request (SEC-6): a
// halt command on a pull request is denied, so a control issue that is one could never halt anything. Another error
// (the forge is down) is a startup error too.
func checkControlIssue(ctx context.Context, r interface {
	GetIssue(ctx context.Context, repo forge.RepoID, number int) (forge.Issue, error)
}, ctl install.ControlIssue,
) error {
	is, err := r.GetIssue(ctx, forge.RepoID(ctl.Repo), ctl.Number)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		return fmt.Errorf("halt.controlIssue (SEC-6): issue %d in repository %s does not exist", ctl.Number, ctl.Repo)
	case err != nil:
		return fmt.Errorf("read halt.controlIssue (SEC-6): %w", err)
	case is.IsPullRequest:
		return fmt.Errorf("halt.controlIssue (SEC-6): %d in repository %s is a pull request, not an issue", ctl.Number, ctl.Repo)
	}
	return nil
}
