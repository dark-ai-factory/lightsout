// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	gh "github.com/google/go-github/v93/github"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
)

// ForgeName is the Forge field of every actor this adapter returns.
const ForgeName = "github"

const (
	stateClosed         = "closed"
	stateAll            = "all"
	typeBlob            = "blob"
	typeCommit          = "commit"
	typeTree            = "tree"
	jsonNull            = "null"
	perPage             = 100
	defaultMaxPages     = 50
	defaultTreeRequests = 2000
	defaultPushBlobs    = 50
	defaultPushBytes    = 32 << 20
	defaultRetryAfter   = time.Minute
	defaultTimeout      = 30 * time.Second
	defaultMaxBody      = 32 << 20
	userAgent           = "lightsout-factory"
)

// Compile-time checks that Client implements the read capabilities and the check writer. Client is the read half of
// the merge queue (QueueEntries, MergeGroups, ObservedMerges): [QueueWriter] is the [forge.MergeQueue], with its own
// token for Enqueue and Dequeue. BranchPusher lives on [*Pusher], bound by [Client.Pusher].
var (
	_ forge.CheckWriter      = (*Client)(nil)
	_ forge.IdentityReader   = (*Client)(nil)
	_ forge.PermissionReader = (*Client)(nil)
	_ forge.IssueReader      = (*Client)(nil)
	_ forge.IssueWriter      = (*Client)(nil)
	_ forge.IssueLocator     = (*Client)(nil)
	_ forge.PRReader         = (*Client)(nil)
	_ forge.DiffReader       = (*Client)(nil)
	_ forge.TreeReader       = (*Client)(nil)
	_ forge.RulesReader      = (*Client)(nil)
	_ forge.CheckReader      = (*Client)(nil)
)

// TokenProvider supplies the installation access token for a request. A [*TokenSource] is one.
type TokenProvider interface {
	Token(ctx context.Context) (string, error)
}

// Config configures a [Client]. Everything is injected: the client has no package-level state.
type Config struct {
	// BaseURL is the REST API root with a trailing slash: "https://api.github.com/" or, for GitHub Enterprise
	// Server (the disconnected profile), "https://ghe.example.com/api/v3/". It is used exactly as given.
	BaseURL string
	// GraphQLURL overrides the GraphQL endpoint, which is otherwise derived from BaseURL.
	GraphQLURL string
	// HTTPClient carries the requests. Its Transport and Timeout are kept, its redirect policy is replaced (the
	// client never follows a redirect) and authentication is added by the client. Nil means a client with a 30
	// second timeout.
	HTTPClient *http.Client
	// Tokens supplies the installation token: a read-only one for a reading client, a write token (see
	// [WritePermissions]) for a writing one. It is sent only to the origin of BaseURL.
	Tokens TokenProvider
	// Factory names the factory's own identity. The write methods check every answer against it and fail before
	// any request when it is not set.
	Factory Factory
	// CommitLookup is optional. A writing client has no read grant on contents, so when GitHub answers a check run
	// create with 422 it uses this narrow lookup, backed by another client's token, to tell a commit that does not
	// exist from input that was refused. Nil keeps the 422 as [forge.ErrInvalid].
	CommitLookup CommitLookup
	Clock        func() time.Time
	Logger       *slog.Logger
	// MaxPages bounds every paginated list. Reaching it with more pages to come is [forge.ErrIncomplete].
	// Zero means 50 pages of 100.
	MaxPages int
	// MaxTreeRequests bounds the requests spent walking one truncated tree. Zero means 2000.
	MaxTreeRequests int
	// TreeLimits bound the trees [Client.Tree] builds. Zero fields mean gittree's defaults.
	TreeLimits gittree.Limits
	// MaxPushBlobs bounds the distinct new blobs one push uploads, so a single push stays under GitHub's
	// content-creation limit (80 a minute). It is a per-push bound: nothing limits pushes per minute, and a
	// per-installation budget is future work (COST-3). Zero means 50.
	MaxPushBlobs int
	// MaxPushBytes bounds the total raw bytes of the distinct new blobs of one push. Zero means 32 MiB.
	MaxPushBytes int64
	// MaxBodyBytes caps every REST answer. Zero means 32 MiB.
	MaxBodyBytes int64
	// DefaultRetryAfter is used when a rate-limit answer names no wait. Zero means one minute.
	DefaultRetryAfter time.Duration
}

// CommitLookup answers whether a commit exists in a repository.
type CommitLookup interface {
	CommitExists(ctx context.Context, repo forge.RepoID, sha string) (bool, error)
}

// Factory is the factory's identity on GitHub, both as numeric strings: the App's ID (the producer of its check
// runs) and the numeric account ID of its bot user (the author of its comments). Authorship is compared by ID, never by login.
type Factory struct {
	AppID string
	BotID string
	// BotLogin is the bot account's login, ending in "[bot]". It is used only as the key lookup's creator filter and a
	// fail-closed consistency check; authorship is decided by BotID.
	BotLogin string
}

// Client reads from GitHub. It implements the read side of the forge interfaces, and is safe for concurrent use.
type Client struct {
	gh         *gh.Client
	http       *http.Client
	cfg        Config
	graphqlURL string
	log        *slog.Logger
}

// CommitExists implements [CommitLookup] with this client's own token: 200 means the commit exists, a 404 means it
// does not, and any other failure is returned.
func (c *Client) CommitExists(ctx context.Context, repo forge.RepoID, sha string) (bool, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return false, err
	}
	if !isFullSHA(sha) {
		return false, fmt.Errorf("commit lookup needs a full commit SHA, got %q: %w", sha, forge.ErrInvalid)
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if _, err := c.get(ctx, "get commit", rp+"/git/commits/"+sha, nil, &commit); err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if commit.SHA != sha {
		return false, fmt.Errorf("commit lookup answered sha %q for %q: %w", commit.SHA, sha, forge.ErrIncomplete)
	}
	return true, nil
}

// APIError is an unmapped, non-successful answer, such as a 5xx. It is retryable by the caller and never partial
// data.
type APIError struct {
	Op     string
	Status int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github: %s: unexpected status %d", e.Op, e.Status)
}

// New builds a client.
func New(cfg Config) (*Client, error) {
	base, err := parseBase(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	if cfg.Tokens == nil || cfg.Clock == nil {
		return nil, errors.New("github: Tokens and Clock are required")
	}
	if cfg.MaxPages <= 0 {
		cfg.MaxPages = defaultMaxPages
	}
	if cfg.MaxTreeRequests <= 0 {
		cfg.MaxTreeRequests = defaultTreeRequests
	}
	if cfg.MaxPushBlobs <= 0 {
		cfg.MaxPushBlobs = defaultPushBlobs
	}
	if cfg.MaxPushBytes <= 0 {
		cfg.MaxPushBytes = defaultPushBytes
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxBody
	}
	if cfg.DefaultRetryAfter <= 0 {
		cfg.DefaultRetryAfter = defaultRetryAfter
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	hc := newHTTPClient(cfg.HTTPClient)
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	inner := hc.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	hc.Transport = &authTransport{inner: inner, origin: base, tokens: cfg.Tokens, maxBody: cfg.MaxBodyBytes, clock: cfg.Clock}

	g, err := gh.NewClient(gh.WithHTTPClient(hc), gh.WithURLs(&cfg.BaseURL, &cfg.BaseURL), gh.WithDisableRateLimitCheck(), gh.WithUserAgent(userAgent))
	if err != nil {
		return nil, fmt.Errorf("github: build client: %w", err)
	}
	gql := cfg.GraphQLURL
	if gql == "" {
		gql = graphqlURL(base)
	}
	return &Client{gh: g, http: hc, cfg: cfg, graphqlURL: gql, log: cfg.Logger}, nil
}

// parseBase requires an absolute https URL with a trailing slash. Plain http is allowed only for a loopback host,
// which is how tests reach an httptest server: a token must not cross a network in clear text.
func parseBase(raw string) (*url.URL, error) {
	base, err := url.Parse(raw)
	if err != nil || base.Host == "" || !strings.HasSuffix(base.Path, "/") {
		return nil, fmt.Errorf("github: BaseURL %q must be an absolute URL with a trailing slash", raw)
	}
	switch base.Scheme {
	case "https":
	case "http":
		if ip := net.ParseIP(base.Hostname()); base.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, fmt.Errorf("github: BaseURL %q: plain http is allowed only for a loopback host", raw)
		}
	default:
		return nil, fmt.Errorf("github: BaseURL %q must use https", raw)
	}
	return base, nil
}

// newHTTPClient copies the transport of a supplied client and always bounds a request in time: a client with no
// timeout gets 30 seconds.
func newHTTPClient(in *http.Client) *http.Client {
	hc := &http.Client{Timeout: defaultTimeout}
	if in != nil {
		hc.Transport, hc.Jar = in.Transport, in.Jar
		if in.Timeout > 0 {
			hc.Timeout = in.Timeout
		}
	}
	return hc
}

// graphqlURL derives the GraphQL endpoint: GitHub Enterprise Server serves REST under /api/v3/ and GraphQL at
// /api/graphql, and github.com serves both at the API root.
func graphqlURL(base *url.URL) string {
	u := *base
	if p, ok := strings.CutSuffix(u.Path, "/api/v3/"); ok {
		u.Path = p + "/api/graphql"
	} else {
		u.Path += "graphql"
	}
	return u.String()
}

// Invalidator is implemented by a [TokenProvider] that can drop a token the forge refused.
type Invalidator interface {
	Invalidate(token string)
}

// authTransport adds the installation token, only to the API origin, so a URL the forge names in a response can
// never receive it. It caps response bodies, and on a 401 drops the token and retries once with a fresh one.
type authTransport struct {
	inner   http.RoundTripper
	origin  *url.URL
	tokens  TokenProvider
	maxBody int64
	clock   func() time.Time

	mu        sync.Mutex
	noRetryTo time.Time // until then a 401 is returned as it is: a fresh token was just refused as well
}

// refusedBackoff is how long a 401 is not retried after a freshly minted token was refused too.
const refusedBackoff = 30 * time.Second

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.origin.Scheme || req.URL.Host != t.origin.Host {
		return t.inner.RoundTrip(req)
	}
	resp, tok, err := t.send(req)
	if err != nil {
		return nil, err
	}
	// The replay runs only for a request with no body or a replayable one. The pusher's ref mutation sets
	// req.GetBody to nil on purpose, so that a 401 is never replayed: a second send after an unclear first one could
	// win a race that the first lost, or move the ref twice (see Pusher.updateRef).
	if inv, ok := t.tokens.(Invalidator); ok && resp.StatusCode == http.StatusUnauthorized && (req.Body == nil || req.GetBody != nil) && !t.backingOff() {
		_ = resp.Body.Close()
		inv.Invalidate(tok)
		if req.GetBody != nil {
			body, berr := req.GetBody()
			if berr != nil {
				return nil, fmt.Errorf("replay request body: %w", berr)
			}
			req = req.Clone(req.Context())
			req.Body = body
		}
		resp, _, err = t.send(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			// A fresh token was refused as well: stop minting one per call for a while.
			t.mu.Lock()
			t.noRetryTo = t.clock().Add(refusedBackoff)
			t.mu.Unlock()
		}
	}
	resp.Body = &cappedBody{rc: resp.Body, left: t.maxBody}
	return resp, nil
}

func (t *authTransport) backingOff() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.clock().Before(t.noRetryTo)
}

// tokenError is a failure to get the installation token. Its text can echo GitHub's answer, so a caller that
// reports it names only its kind.
type tokenError struct{ err error }

func (e *tokenError) Error() string { return "installation token: " + e.err.Error() }
func (e *tokenError) Unwrap() error { return e.err }

func (t *authTransport) send(req *http.Request) (*http.Response, string, error) {
	tok, err := t.tokens.Token(req.Context())
	if err != nil {
		return nil, "", &tokenError{err: err}
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := t.inner.RoundTrip(req)
	return resp, tok, err
}

// errBodyTooLarge is returned by a read past the body cap.
var errBodyTooLarge = fmt.Errorf("answer is larger than the cap: %w", forge.ErrTooLarge)

// cappedBody fails the read that would go past the cap, so an oversized answer is an error and not a prefix.
type cappedBody struct {
	rc   io.ReadCloser
	left int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, errBodyTooLarge
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.rc.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return max(n-1, 0), errBodyTooLarge
	}
	return n, err
}

func (b *cappedBody) Close() error { return b.rc.Close() }

// esc joins path segments, escaping every one with [url.PathEscape] so an identity value such as a login, a
// workflow ID or a ref can never add a segment, a query or a traversal. An empty segment is refused.
func esc(segs ...string) (string, error) {
	out := make([]string, len(segs))
	for i, s := range segs {
		if s == "" {
			return "", fmt.Errorf("empty path segment: %w", forge.ErrInvalid)
		}
		if s == "." || s == ".." {
			// url.PathEscape leaves dots alone, and a dot segment is resolved away by the server or a proxy, which
			// would address a different resource than the one asked for.
			return "", fmt.Errorf("dot path segment %q: %w", s, forge.ErrInvalid)
		}
		out[i] = url.PathEscape(s)
	}
	return strings.Join(out, "/"), nil
}

// mustEsc is [esc] for segments that are constants or already validated numbers.
func mustEsc(segs ...string) string {
	p, err := esc(segs...)
	if err != nil {
		panic(err) // programmer error: a constant segment is empty
	}
	return p
}

var numeric = regexp.MustCompile(`^[1-9]\d{0,18}$`)

// repoPath returns "repositories/<id>", the stable-ID form of a repository path. A RepoID that is not a number
// cannot name a repository.
func repoPath(repo forge.RepoID) (string, error) {
	if !numeric.MatchString(string(repo)) {
		return "", fmt.Errorf("repository %q: %w", repo, forge.ErrNotFound)
	}
	return "repositories/" + string(repo), nil
}

// refPath escapes a ref segment by segment, keeping its slashes, which are how GitHub's ref routes work.
func refPath(ref string) (string, error) {
	return esc(strings.Split(ref, "/")...)
}

// get decodes the JSON answer of one GET into out. A nil out discards the body.
func (c *Client) get(ctx context.Context, op, path string, q url.Values, out any, opts ...gh.RequestOption) (*gh.Response, error) {
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	req, err := c.gh.NewRequest(ctx, http.MethodGet, path, nil, opts...)
	if err != nil {
		return nil, c.mapError(op, err)
	}
	resp, err := c.gh.Do(req, out)
	if err != nil {
		return resp, c.mapError(op, err)
	}
	return resp, nil
}

// send performs one request with an optional JSON body and decodes the JSON answer into out (nil discards it).
func (c *Client) send(ctx context.Context, op, method, path string, body, out any) error {
	req, err := c.gh.NewRequest(ctx, method, path, body)
	if err != nil {
		return c.mapError(op, err)
	}
	if _, err = c.gh.Do(req, out); err != nil {
		return c.mapError(op, err)
	}
	return nil
}

// requireFactory is checked by every write method before its first request: without the factory's identity an
// answer could not be tied to the factory.
func (c *Client) requireFactory() error {
	if !numeric.MatchString(c.cfg.Factory.AppID) || !numeric.MatchString(c.cfg.Factory.BotID) {
		return errors.New("github: writes need numeric Factory.AppID and Factory.BotID")
	}
	return nil
}

// requireIssueKeys is checked, after requireFactory, by the operations that create or look up an issue by its key: the
// lookup lists issues by the bot's login, and a login that is not a bot's would list another account's issues.
func (c *Client) requireIssueKeys() error {
	if l := c.cfg.Factory.BotLogin; len(l) <= len("[bot]") || !strings.HasSuffix(l, "[bot]") {
		return errors.New("github: issue keys need Factory.BotLogin, a login ending in [bot]")
	}
	return nil
}

// ResolveBot returns the bot account of the GitHub App with the given slug, with its numeric account ID (the ID
// that authors the App's comments, which is not the App's ID). The answer must be a Bot whose login is the slug
// plus "[bot]", compared ignoring ASCII case.
func (c *Client) ResolveBot(ctx context.Context, slug string) (forge.Actor, error) {
	login := slug + "[bot]"
	path, err := esc("users", login)
	if err != nil || slug == "" {
		return forge.Actor{}, fmt.Errorf("app slug %q: %w", slug, forge.ErrInvalid)
	}
	var u userDTO
	if _, err = c.get(ctx, "resolve bot", path, nil, &u); err != nil {
		return forge.Actor{}, err
	}
	if u.ID <= 0 || u.Type != typeBot || !asciiFold(u.Login, login) {
		return forge.Actor{}, fmt.Errorf("github: resolve bot: the answer is not the bot account of %q: %w", slug, forge.ErrIncomplete)
	}
	return u.actor(), nil
}

// asciiFold reports whether a and b are equal ignoring ASCII case only.
func asciiFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

func isNotFound(err error) bool { return errors.Is(err, forge.ErrNotFound) }

// accept overrides the Accept header, for the few routes that return their useful body only for a media type.
func accept(mediaType string) gh.RequestOption {
	return func(req *http.Request) { req.Header.Set("Accept", mediaType) }
}

// mapError turns a go-github error into the forge's vocabulary. A rate limit is never an ordinary error, and a
// 404 is ErrNotFound, whatever the cause: GitHub also answers 404 for an object the token cannot see.
func (c *Client) mapError(op string, err error) error {
	var (
		rl  *gh.RateLimitError
		arl *gh.AbuseRateLimitError
		er  *gh.ErrorResponse
		red *gh.RedirectionError
		acc *gh.AcceptedError
	)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("github: %s: %w", op, err)
	case errors.As(err, &rl):
		return c.rateLimited(op, rl.Response)
	case errors.As(err, &arl):
		return c.rateLimited(op, arl.Response)
	case errors.As(err, &red):
		// A moved resource, such as an issue transferred to another repository, is not the one asked for.
		return fmt.Errorf("github: %s: moved: %w", op, forge.ErrNotFound)
	case errors.As(err, &acc):
		return fmt.Errorf("github: %s: still being computed: %w", op, forge.ErrIncomplete)
	case errors.Is(err, gh.ErrPathForbidden):
		return fmt.Errorf("github: %s: %w", op, forge.ErrInvalid)
	case errors.As(err, &er):
		return c.statusError(op, er)
	}
	return fmt.Errorf("github: %s: %w", op, err)
}

// statusCodeError is the HTTP status behind a mapped error, for callers that must tell a 422 from a 400.
type statusCodeError int

func (s statusCodeError) Error() string { return "status " + strconv.Itoa(int(s)) }

// notFoundError carries GitHub's message of a 404, for the few places where it says why.
type notFoundError struct{ Message string }

func (e *notFoundError) Error() string { return "message: " + e.Message }

func (c *Client) statusError(op string, er *gh.ErrorResponse) error {
	status := 0
	if er.Response != nil {
		status = er.Response.StatusCode
	}
	switch {
	case status == http.StatusNotFound:
		return fmt.Errorf("github: %s: %w: %w", op, forge.ErrNotFound, &notFoundError{er.Message})
	case status == http.StatusTooManyRequests,
		status == http.StatusForbidden && strings.Contains(strings.ToLower(er.Message), "rate limit"):
		return c.rateLimited(op, er.Response)
	case status == http.StatusForbidden || status == http.StatusUnauthorized:
		// 401 means the token was refused: the caller may not do this with this identity.
		return fmt.Errorf("github: %s: %w", op, forge.ErrForbidden)
	case status == http.StatusConflict:
		return fmt.Errorf("github: %s: %w", op, forge.ErrConflict)
	case status == http.StatusUnprocessableEntity, status == http.StatusBadRequest:
		return fmt.Errorf("github: %s: %w: %w", op, forge.ErrInvalid, statusCodeError(status))
	}
	return &APIError{Op: op, Status: status}
}

// rateLimited builds the RateLimitError for a primary or secondary limit. The wait is Retry-After if sent, else the
// time until x-ratelimit-reset on the injected clock, else the configured default. It is never negative.
func (c *Client) rateLimited(op string, resp *http.Response) error {
	wait := c.cfg.DefaultRetryAfter
	if resp != nil {
		wait = retryAfter(resp.Header, c.cfg.Clock(), wait)
	}
	return fmt.Errorf("github: %s: %w", op, &forge.RateLimitError{RetryAfter: wait})
}

func retryAfter(h http.Header, now time.Time, def time.Duration) time.Duration {
	if v := h.Get("Retry-After"); v != "" {
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
			return max(time.Duration(secs)*time.Second, 0)
		}
		if t, err := http.ParseTime(v); err == nil {
			return max(t.Sub(now), 0)
		}
	}
	if v := h.Get("X-Ratelimit-Reset"); v != "" {
		if epoch, err := strconv.ParseInt(v, 10, 64); err == nil {
			return max(time.Unix(epoch, 0).Sub(now), 0)
		}
	}
	return def
}

// pageAll fetches every page of a list and returns all items, or an error: never a partial list. items extracts
// the page's items from the decoded body R, and total, when not nil, reads a total count that the collected
// number must equal. The page links must advance one page at a time and end within MaxPages.
func pageAll[R, T any](ctx context.Context, c *Client, op, path string, q url.Values, items func(*R) []T, total func(*R) int) ([]T, error) {
	return pageAllSame(ctx, c, op, path, q, items, total, nil)
}

// pageAllSame is [pageAll] with a custom comparison for the re-read of the first and last page: same reports whether
// two reads of a page are the same page. nil means reflect.DeepEqual over the whole item.
func pageAllSame[R, T any](ctx context.Context, c *Client, op, path string, q url.Values, items func(*R) []T, total func(*R) int, same func(a, b []T) bool) ([]T, error) {
	var all, first, last []T
	if q == nil {
		q = url.Values{}
	}
	q.Set("per_page", strconv.Itoa(perPage))
	page, pages := 1, 0
	for {
		if pages >= c.cfg.MaxPages {
			return nil, fmt.Errorf("github: %s: more than %d pages: %w", op, c.cfg.MaxPages, forge.ErrIncomplete)
		}
		var body R
		resp, err := c.getPage(ctx, op, path, q, page, &body)
		if err != nil {
			return nil, err
		}
		pages++
		got := items(&body)
		all = append(all, got...)
		if pages == 1 {
			first = got
		}
		if total != nil && len(all) > total(&body) {
			return nil, fmt.Errorf("github: %s: %d items exceed the reported total %d: %w", op, len(all), total(&body), forge.ErrIncomplete)
		}
		if resp.NextPage == 0 {
			if total != nil && len(all) != total(&body) {
				return nil, fmt.Errorf("github: %s: collected %d of %d items: %w", op, len(all), total(&body), forge.ErrIncomplete)
			}
			last = got
			break
		}
		page = resp.NextPage
	}
	if pages > 1 {
		// Offset pages are not a snapshot: deleting an item while the list is read moves later items up a page, and
		// one of them is skipped. The first and the last page are read again and must be unchanged, and the last
		// must still be last. This does not catch a deletion on a middle page made after that page was read and
		// before the last page was (WI-12d, #28).
		if err := recheckPage(ctx, c, op, path, q, 1, first, items, same); err != nil {
			return nil, err
		}
		if err := recheckPage(ctx, c, op, path, q, page, last, items, same); err != nil {
			return nil, err
		}
	}
	return all, nil
}

func (c *Client) getPage(ctx context.Context, op, path string, q url.Values, page int, out any) (*gh.Response, error) {
	q.Set("page", strconv.Itoa(page))
	resp, err := c.get(ctx, op, path, q, out)
	if err != nil {
		return nil, err
	}
	if err := checkLinks(resp, op, page); err != nil {
		return nil, err
	}
	return resp, nil
}

func recheckPage[R, T any](ctx context.Context, c *Client, op, path string, q url.Values, page int, want []T, items func(*R) []T, same func(a, b []T) bool) error {
	var body R
	resp, err := c.getPage(ctx, op, path, q, page, &body)
	if err != nil {
		return err
	}
	got := items(&body)
	var equal bool
	if same != nil {
		equal = same(want, got)
	} else {
		equal = reflect.DeepEqual(want, got)
	}
	if !equal || (page > 1 && resp.NextPage != 0) {
		return fmt.Errorf("github: %s: the list changed while it was read (page %d): %w", op, page, forge.ErrIncomplete)
	}
	return nil
}

// relNext matches any rel parameter that names next: quoted or not, alone or in a list such as "prev next".
var relNext = regexp.MustCompile(`(?i)\brel\s*=\s*(?:"[^"]*\bnext\b[^"]*"|next\b)`)

// checkLinks refuses a Link header this adapter cannot follow completely: a second header, and a "next" link that
// is not the next numbered page (a cursor, an after token, a skipped or repeated page).
func checkLinks(resp *gh.Response, op string, page int) error {
	links := resp.Header.Values("Link")
	if len(links) > 1 {
		return fmt.Errorf("github: %s: %d Link headers: %w", op, len(links), forge.ErrIncomplete)
	}
	hasNext := len(links) == 1 && relNext.MatchString(links[0])
	if hasNext && (resp.NextPage != page+1 || resp.NextPageToken != "" || resp.Cursor != "" || resp.After != "") {
		return fmt.Errorf("github: %s: page %d is followed by something other than page %d: %w", op, page, page+1, forge.ErrIncomplete)
	}
	if !hasNext && resp.NextPage != 0 {
		return fmt.Errorf("github: %s: a next page without a next link: %w", op, forge.ErrIncomplete)
	}
	return nil
}

// listArray is [pageAll] for an endpoint whose body is a JSON array.
func listArray[T any](ctx context.Context, c *Client, op, path string, q url.Values) ([]T, error) {
	return pageAll(ctx, c, op, path, q, func(r *[]T) []T { return *r }, nil)
}

// listArraySame is [listArray] whose first-page and last-page re-reads compare with same instead of the whole item.
func listArraySame[T any](ctx context.Context, c *Client, op, path string, q url.Values, same func(a, b []T) bool) ([]T, error) {
	return pageAllSame(ctx, c, op, path, q, func(r *[]T) []T { return *r }, nil, same)
}

// userDTO is the account object embedded in most answers. A deleted account is null or "ghost" with a zero ID.
type userDTO struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
	// SuspendedAt is set on a suspended account (GitHub Enterprise Server). It is no longer a live identity.
	SuspendedAt *time.Time `json:"suspended_at"`
}

func (u *userDTO) actor() forge.Actor {
	if u == nil || u.ID == 0 {
		return forge.Actor{Forge: ForgeName}
	}
	kind := forge.ActorUnknown
	switch u.Type {
	case "User":
		kind = forge.ActorUser
	case typeBot:
		kind = forge.ActorBot
	}
	return forge.Actor{Forge: ForgeName, ID: strconv.FormatInt(u.ID, 10), Login: u.Login, Kind: kind}
}
