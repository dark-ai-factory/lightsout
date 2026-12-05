// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gh "github.com/google/go-github/v93/github"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// GitHub App authentication (SEC-10, NFR-8). The App JWT is signed here with the standard library, so the module
// list gains neither a JWT library nor ghinstallation (which also binds a go-github major version).
const (
	// MinKeyBits is the smallest RSA key accepted for the App's private key.
	MinKeyBits = 2048

	jwtBackdate    = 60 * time.Second // iat is set in the past to absorb clock skew, as GitHub advises
	jwtLifetime    = 9 * time.Minute  // GitHub allows at most 10 minutes
	defaultRefresh = 5 * time.Minute
)

// ParsePrivateKey reads an App private key from PEM (PKCS#1 or PKCS#8) and requires an RSA key of at least
// [MinKeyBits] bits. The error never contains key material.
func ParsePrivateKey(pemBytes []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("github app key: no PEM block")
	}
	var key any
	var err error
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("github app key: unsupported PEM type %q", block.Type)
	}
	if err != nil {
		return nil, errors.New("github app key: cannot parse the private key")
	}
	signer, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github app key: not an RSA key")
	}
	if err := checkSigner(signer); err != nil {
		return nil, err
	}
	return signer, nil
}

// checkSigner requires an RSA public key of at least MinKeyBits.
func checkSigner(s crypto.Signer) error {
	pub, ok := s.Public().(*rsa.PublicKey)
	if !ok || pub == nil {
		return errors.New("github app key: signer is not RSA")
	}
	if pub.N.BitLen() < MinKeyBits {
		return fmt.Errorf("github app key: %d bits, want at least %d", pub.N.BitLen(), MinKeyBits)
	}
	return nil
}

// signAppJWT builds the RS256 JWT that authenticates as the App: iss is the App's ID (or client ID), iat is
// backdated and exp is within GitHub's 10 minute limit.
func signAppJWT(appID string, key crypto.Signer, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}{now.Add(-jwtBackdate).Unix(), now.Add(jwtLifetime).Unix(), appID})
	if err != nil {
		return "", fmt.Errorf("github app jwt: %w", err)
	}
	signing := header + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	sig, err := key.Sign(rand.Reader, digest[:], crypto.SHA256)
	if err != nil {
		return "", errors.New("github app jwt: signing failed")
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// TokenSpec names exactly what one installation token may do: its installation, the repositories and the
// permissions. Both sets are required, so a token is never installation-wide or broader than the work needs.
type TokenSpec struct {
	InstallationID int64
	RepoIDs        []int64
	Permissions    map[string]string // permission name to "read", "write" or "admin"
}

// ReadPermissions are the permissions the read adapter needs. The read token never carries a write level.
// administration is read-only here: it is what GitHub requires to read rulesets and branch protection.
func ReadPermissions() map[string]string {
	return map[string]string{
		permMetadata: levelRead, permContents: levelRead, permIssues: levelRead, permPullRequests: levelRead, "checks": levelRead,
		"actions": levelRead, permAdministration: levelRead, "members": levelRead,
	}
}

// WritePermissions are the permissions of the write token, and nothing else. metadata is read-only and always
// present. issues:write covers issue and pull request conversation comments and issue labels, and checks:write covers
// check runs. A label on a pull request needs pull_requests:write as well, so the verify labels use their own token
// ([LabelPermissions]) and pull_requests stays off this one. contents is absent because the push token
// ([PushPermissions], WI-12h) is its own, the merge queue has its own token ([QueuePermissions]), and workflows is never
// granted (SEC-3).
func WritePermissions() map[string]string {
	return map[string]string{permMetadata: levelRead, permIssues: levelWrite, "checks": levelWrite}
}

// LabelPermissions are the permissions of the label token: metadata:read, issues:write and pull_requests:write. The
// 2026-12-05 live run refused a pull request label write (403) while the token held issues:write, so the verify labels
// need pull_requests:write too. The token is used only for the verify labels, behind the [LabelWriter]'s route
// allowlist, so that pull_requests:write never reaches the general write token. workflows and contents are never
// granted (SEC-3).
func LabelPermissions() map[string]string {
	return map[string]string{permMetadata: levelRead, permIssues: levelWrite, permPullRequests: levelWrite}
}

// PushPermissions are the permissions of the push token (WI-12h), and nothing else: metadata:read and contents:write.
// contents:write is what git-data writes and updateRefs need, and it can push to any branch the rules leave
// unprotected, so this token never leaves the control plane and the pusher is bound to one ref. It can also merge pull requests
// through REST, so SEC-2 relies on the token never leaving the control plane and on the Pusher having no merge method. workflows is never
// granted, so GitHub itself refuses a change under .github/workflows (SEC-2, SEC-3).
func PushPermissions() map[string]string {
	return map[string]string{permMetadata: levelRead, permContents: levelWrite}
}

// QueuePermissions are the permissions of the merge-queue token (WI-12g): metadata:read, pull_requests:read and
// merge_queues:write. This token is for the enqueuePullRequest and dequeuePullRequest mutations only. contents:write
// is absent because it would let the token push to every branch the rules leave unprotected (SEC-2, SEC-3).
// workflows is never granted. The exact set is confirmed in WI-40.
func QueuePermissions() map[string]string {
	return map[string]string{permMetadata: levelRead, permPullRequests: levelRead, "merge_queues": levelWrite}
}

const (
	levelRead    = "read"
	levelWrite   = "write"
	permIssues   = "issues"
	permMetadata = "metadata"

	permAdministration = "administration"
	permContents       = "contents"
	permPullRequests   = "pull_requests"
)

// levelRank orders the permission levels. An unknown level is 0, which is never valid.
func levelRank(level string) int {
	switch level {
	case levelRead:
		return 1
	case levelWrite:
		return 2
	case "admin":
		return 3
	}
	return 0
}

// key is the canonical form of a spec: the installation, the sorted repository IDs and the sorted permissions.
func (s TokenSpec) key() (string, error) {
	if s.InstallationID <= 0 || len(s.RepoIDs) == 0 || len(s.Permissions) == 0 {
		return "", errors.New("github token spec: installation, repositories and permissions are all required")
	}
	repos := slices.Clone(s.RepoIDs)
	slices.Sort(repos)
	repos = slices.Compact(repos)
	for _, r := range repos {
		if r <= 0 {
			return "", errors.New("github token spec: repository IDs must be positive")
		}
	}
	perms := make([]string, 0, len(s.Permissions))
	for name, level := range s.Permissions {
		if name == "" || strings.ContainsAny(name, ",=;") || levelRank(level) == 0 {
			return "", fmt.Errorf("github token spec: invalid permission %q=%q", name, level)
		}
		perms = append(perms, name+"="+level)
	}
	slices.Sort(perms)
	ids := make([]string, len(repos))
	for i, r := range repos {
		ids[i] = strconv.FormatInt(r, 10)
	}
	return fmt.Sprintf("%d|%s|%s", s.InstallationID, strings.Join(ids, ","), strings.Join(perms, ",")), nil
}

// TokenConfig configures [NewTokenSources].
type TokenConfig struct {
	AppID string // the App's numeric ID or client ID, the JWT issuer
	Key   crypto.Signer
	// BaseURL is the REST API root with a trailing slash, as for [Config].
	BaseURL string
	// HTTPClient reaches the API. It is never given an installation token, only the App JWT.
	HTTPClient *http.Client
	Clock      func() time.Time
	// RefreshBefore is how long before expiry a token is replaced. Zero means five minutes.
	RefreshBefore time.Duration
	Logger        *slog.Logger
	onWait        func() // set by tests only: called when a caller starts waiting on another caller's refresh
}

// TokenSources hands out one immutable [TokenSource] per distinct [TokenSpec]. It holds no global state.
type TokenSources struct {
	cfg  TokenConfig
	gh   *gh.Client
	mu   sync.Mutex
	srcs map[string]*TokenSource
}

// NewTokenSources validates the key (RSA, at least 2048 bits) and returns the factory of token sources.
func NewTokenSources(cfg TokenConfig) (*TokenSources, error) {
	if cfg.AppID == "" || cfg.Key == nil || cfg.Clock == nil {
		return nil, errors.New("github token sources: AppID, Key and Clock are required")
	}
	if err := checkSigner(cfg.Key); err != nil {
		return nil, err
	}
	if cfg.RefreshBefore <= 0 {
		cfg.RefreshBefore = defaultRefresh
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if _, err := parseBase(cfg.BaseURL); err != nil {
		return nil, err
	}
	hc := newHTTPClient(cfg.HTTPClient)
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	g, err := gh.NewClient(gh.WithHTTPClient(hc), gh.WithURLs(&cfg.BaseURL, &cfg.BaseURL), gh.WithDisableRateLimitCheck(), gh.WithUserAgent(userAgent))
	if err != nil {
		return nil, fmt.Errorf("github token sources: %w", err)
	}
	return &TokenSources{cfg: cfg, gh: g, srcs: map[string]*TokenSource{}}, nil
}

// Source returns the token source for spec. The same installation, repository set and permission set always give
// the same source, so a read source and a write source are distinct and never share a token.
func (ts *TokenSources) Source(spec TokenSpec) (*TokenSource, error) {
	key, err := spec.key()
	if err != nil {
		return nil, err
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if s, ok := ts.srcs[key]; ok {
		return s, nil
	}
	repos := slices.Clone(spec.RepoIDs)
	slices.Sort(repos)
	s := &TokenSource{parent: ts, installation: spec.InstallationID, repos: slices.Compact(repos), perms: cloneMap(spec.Permissions)}
	ts.srcs[key] = s
	return s, nil
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// TokenSource yields an installation access token for one fixed spec, refreshing it before it expires. Callers
// that need a token at the same moment share one refresh request.
type TokenSource struct {
	parent       *TokenSources
	installation int64
	repos        []int64
	perms        map[string]string

	mu       sync.Mutex
	token    string
	refresh  time.Time // when the cached token is replaced
	expires  time.Time // when the cached token stops being valid
	inflight *refresh
}

// refresh is one token request that every concurrent caller waits on.
type refresh struct {
	done  chan struct{}
	token string
	exp   time.Time
	err   error
}

// Token returns a token valid for at least the refresh margin, requesting a new one when needed. The token is a
// secret: callers must not log it.
func (s *TokenSource) Token(ctx context.Context) (string, error) {
	for {
		s.mu.Lock()
		now := s.parent.cfg.Clock()
		if s.token != "" && now.Before(s.refresh) {
			tok := s.token
			s.mu.Unlock()
			return tok, nil
		}
		if f := s.inflight; f != nil {
			s.mu.Unlock()
			if s.parent.cfg.onWait != nil {
				s.parent.cfg.onWait()
			}
			select {
			case <-f.done:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			if f.err == nil {
				return f.token, nil
			}
			if tok, ok := s.stillValid(f.err); ok {
				return tok, nil
			}
			// The leader's own context ending must not fail callers whose contexts are alive.
			if (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) && ctx.Err() == nil {
				continue
			}
			return "", f.err
		}
		f := &refresh{done: make(chan struct{})}
		s.inflight = f
		s.mu.Unlock()

		f.token, f.exp, f.err = s.request(ctx)
		if f.err != nil {
			if tok, ok := s.stillValid(f.err); ok {
				// The refresh failed inside the margin, but the cached token has not expired: keep using it.
				f.token, f.err = tok, nil
				s.mu.Lock()
				s.inflight = nil
				s.mu.Unlock()
				close(f.done)
				return tok, nil
			}
		}

		s.mu.Lock()
		if f.err == nil {
			s.token, s.refresh, s.expires = f.token, f.exp.Add(-s.margin(f.exp.Sub(now))), f.exp
		}
		s.inflight = nil
		s.mu.Unlock()
		close(f.done)
		return f.token, f.err
	}
}

// stillValid returns the cached token when it has not expired, after a failed refresh. The error is logged, never the
// token.
func (s *TokenSource) stillValid(cause error) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == "" || !s.parent.cfg.Clock().Before(s.expires) {
		return "", false
	}
	s.parent.cfg.Logger.Warn("installation_token_refresh_failed_using_cached", "installation_id", s.installation, "error", cause.Error())
	return s.token, true
}

// margin is how long before expiry a token is replaced: the configured margin, but at most half the token's
// lifetime, so a short-lived token is not minted anew on every call.
func (s *TokenSource) margin(lifetime time.Duration) time.Duration {
	return min(s.parent.cfg.RefreshBefore, lifetime/2)
}

// Invalidate drops the cached token if it is the given one, so the next call mints a fresh one. The client calls it
// when the forge answers 401 to that token.
func (s *TokenSource) Invalidate(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == token {
		s.token, s.refresh = "", time.Time{}
	}
}

type tokenRequest struct {
	RepositoryIDs []int64           `json:"repository_ids"`
	Permissions   map[string]string `json:"permissions"`
}

type tokenResponse struct {
	Token               string            `json:"token"`
	ExpiresAt           time.Time         `json:"expires_at"`
	Permissions         map[string]string `json:"permissions"`
	RepositorySelection string            `json:"repository_selection"`
	Repositories        []struct {
		ID int64 `json:"id"`
	} `json:"repositories"`
}

// request asks GitHub for a token with exactly the spec's repositories and permissions, and refuses an answer
// that grants more.
func (s *TokenSource) request(ctx context.Context) (string, time.Time, error) {
	p := s.parent
	jwt, err := signAppJWT(p.cfg.AppID, p.cfg.Key, p.cfg.Clock())
	if err != nil {
		return "", time.Time{}, err
	}
	path := mustEsc("app", "installations", strconv.FormatInt(s.installation, 10), "access_tokens")
	req, err := p.gh.NewRequest(ctx, http.MethodPost, path, tokenRequest{RepositoryIDs: s.repos, Permissions: s.perms})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github installation token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	var out tokenResponse
	if _, err := p.gh.Do(req, &out); err != nil {
		return "", time.Time{}, p.tokenError(err)
	}
	if out.Token == "" || out.ExpiresAt.IsZero() {
		return "", time.Time{}, errors.New("github installation token: answer has no token or expiry")
	}
	if out.RepositorySelection != "selected" {
		return "", time.Time{}, errors.New("github installation token: answer is not limited to selected repositories")
	}
	if !out.ExpiresAt.After(p.cfg.Clock()) {
		return "", time.Time{}, errors.New("github installation token: answer is already expired")
	}
	for name, level := range out.Permissions {
		asked, requested := s.perms[name]
		if !requested || levelRank(level) == 0 || levelRank(level) > levelRank(asked) {
			return "", time.Time{}, fmt.Errorf("github installation token: answer grants %s=%s, which was not requested", name, level)
		}
	}
	// Every requested permission must be granted at exactly the requested level: a downgraded or missing grant
	// would fail later, at the first write, instead of at startup.
	for name, asked := range s.perms {
		if got, ok := out.Permissions[name]; !ok || got != asked {
			return "", time.Time{}, fmt.Errorf("github installation token: answer does not grant %s at level %s", name, asked)
		}
	}
	// The answer must say which repositories the token covers, and they must be exactly the requested ones.
	got := make([]int64, 0, len(out.Repositories))
	for _, r := range out.Repositories {
		got = append(got, r.ID)
	}
	slices.Sort(got)
	if !slices.Equal(got, s.repos) {
		return "", time.Time{}, errors.New("github installation token: answer does not list exactly the requested repositories")
	}
	p.cfg.Logger.InfoContext(ctx, "installation_token_refreshed", "installation_id", s.installation, "repo_count", len(s.repos), "expires_at", out.ExpiresAt)
	return out.Token, out.ExpiresAt, nil
}

// tokenError maps a failed token request. The wrapped error holds no credential: go-github strips the
// Authorization header from what it reports.
func (ts *TokenSources) tokenError(err error) error {
	var (
		rl  *gh.RateLimitError
		arl *gh.AbuseRateLimitError
		er  *gh.ErrorResponse
	)
	switch {
	case errors.As(err, &rl):
		return ts.tokenRateLimit(rl.Response)
	case errors.As(err, &arl):
		return ts.tokenRateLimit(arl.Response)
	}
	if errors.As(err, &er) && er.Response != nil {
		if er.Response.StatusCode == http.StatusTooManyRequests ||
			er.Response.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(er.Message), "rate limit") {
			return ts.tokenRateLimit(er.Response)
		}
		switch er.Response.StatusCode {
		case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("github installation token: status %d: %w", er.Response.StatusCode, forge.ErrForbidden)
		}
		return fmt.Errorf("github installation token: status %d", er.Response.StatusCode)
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("github installation token: %w", ue.Err)
	}
	return fmt.Errorf("github installation token: %w", err)
}

func (ts *TokenSources) tokenRateLimit(resp *http.Response) error {
	wait := defaultRetryAfter
	if resp != nil {
		wait = retryAfter(resp.Header, ts.cfg.Clock(), wait)
	}
	return fmt.Errorf("github installation token: %w", &forge.RateLimitError{RetryAfter: wait})
}

// App is the GitHub App the credentials belong to.
type App struct {
	ID   int64
	Slug string
}

// App asks GitHub who the App is, authenticating with the App JWT. A numeric AppID in the configuration must equal
// the answer's ID. The JWT never appears in an error or a log.
func (ts *TokenSources) App(ctx context.Context) (App, error) {
	jwt, err := signAppJWT(ts.cfg.AppID, ts.cfg.Key, ts.cfg.Clock())
	if err != nil {
		return App{}, err
	}
	req, err := ts.gh.NewRequest(ctx, http.MethodGet, "app", nil)
	if err != nil {
		return App{}, fmt.Errorf("github app: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	var out struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}
	if _, err := ts.gh.Do(req, &out); err != nil {
		return App{}, fmt.Errorf("github app: %w", ts.tokenError(err))
	}
	if out.ID <= 0 || out.Slug == "" {
		return App{}, errors.New("github app: answer has no ID or slug")
	}
	if want, perr := strconv.ParseInt(ts.cfg.AppID, 10, 64); perr == nil && want != out.ID {
		return App{}, fmt.Errorf("github app: the credentials belong to app %d, not the configured app %d", out.ID, want)
	}
	return App{ID: out.ID, Slug: out.Slug}, nil
}

// Installation is a GitHub App installation, as the App itself sees it.
type Installation struct {
	ID                  int64
	AppID               int64
	Permissions         map[string]string
	RepositorySelection string
	// Events are the webhook events the App subscribes to. It is empty, never nil, when the answer names none.
	Events []string
	// SuspendedAt is the time the installation was suspended, as GitHub wrote it, or empty when it is active.
	SuspendedAt string
}

// Installation reads one installation of the App, authenticating with the App JWT. The answer's ID must equal id,
// and its app_id must equal the configured AppID, which must be a positive number, so an installation of another App is never taken for this
// one's. The JWT never appears in an error or a log.
func (ts *TokenSources) Installation(ctx context.Context, id int64) (Installation, error) {
	if id <= 0 {
		return Installation{}, errors.New("github installation: the installation ID must be positive")
	}
	want, perr := strconv.ParseInt(ts.cfg.AppID, 10, 64)
	if perr != nil || want <= 0 {
		return Installation{}, errors.New("github installation: the configured app ID is not a positive number, so the installation's app cannot be checked")
	}
	jwt, err := signAppJWT(ts.cfg.AppID, ts.cfg.Key, ts.cfg.Clock())
	if err != nil {
		return Installation{}, err
	}
	req, err := ts.gh.NewRequest(ctx, http.MethodGet, "app/installations/"+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return Installation{}, fmt.Errorf("github installation: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	var out struct {
		ID                  int64             `json:"id"`
		AppID               int64             `json:"app_id"`
		Permissions         map[string]string `json:"permissions"`
		RepositorySelection string            `json:"repository_selection"`
		Events              []string          `json:"events"`
		SuspendedAt         *string           `json:"suspended_at"`
	}
	if _, err := ts.gh.Do(req, &out); err != nil {
		return Installation{}, fmt.Errorf("github installation: %w", ts.tokenError(err))
	}
	if out.ID != id {
		return Installation{}, fmt.Errorf("github installation: the answer is for installation %d, not %d", out.ID, id)
	}
	if want != out.AppID {
		return Installation{}, fmt.Errorf("github installation %d: it belongs to app %d, not the configured app %d", id, out.AppID, want)
	}
	if out.AppID <= 0 {
		return Installation{}, errors.New("github installation: the answer has no app ID")
	}
	inst := Installation{
		ID: out.ID, AppID: out.AppID, Permissions: out.Permissions, RepositorySelection: out.RepositorySelection,
		Events: append([]string{}, out.Events...),
	}
	if out.SuspendedAt != nil {
		inst.SuspendedAt = *out.SuspendedAt
	}
	return inst, nil
}
