// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
)

var appKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// fakeClock is a settable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// tokenServer answers installation token requests and records them.
type tokenServer struct {
	*fixtureServer
	requests atomic.Int32
	bodies   chan []byte
	issue    func(n int32) (token string, expires time.Time)
	reply    func(n int32, req tokenReq) any
	gate     chan struct{} // when set, answers wait for it to close
	arrived  chan struct{} // receives one value per request that reached the handler
}

type tokenReq struct {
	RepositoryIDs []int64           `json:"repository_ids"`
	Permissions   map[string]string `json:"permissions"`
}

func newTokenServer(t *testing.T, clock *fakeClock) *tokenServer {
	t.Helper()
	ts := &tokenServer{fixtureServer: newFixtureServer(t), bodies: make(chan []byte, 100), arrived: make(chan struct{}, 100)}
	ts.issue = func(n int32) (string, time.Time) { return fmt.Sprintf("ghs_token%d", n), clock.now().Add(time.Hour) }
	ts.on("/app/installations/42/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		n := ts.requests.Add(1)
		body, _ := io.ReadAll(r.Body)
		ts.bodies <- body
		ts.arrived <- struct{}{}
		ts.mu.Lock()
		ts.auth = append(ts.auth, r.Header.Get("Authorization"))
		ts.mu.Unlock()
		if ts.gate != nil {
			<-ts.gate
		}
		var req tokenReq
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("token request body: %v", err)
		}
		var out any
		if ts.reply != nil {
			out = ts.reply(n, req)
		} else {
			tok, exp := ts.issue(n)
			repos := make([]map[string]int64, len(req.RepositoryIDs))
			for i, id := range req.RepositoryIDs {
				repos[i] = map[string]int64{"id": id}
			}
			out = map[string]any{
				"token": tok, "expires_at": exp.UTC().Format(time.RFC3339), "permissions": req.Permissions,
				"repository_selection": "selected", "repositories": repos,
			}
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(out)
	})
	return ts
}

func (ts *tokenServer) sources(t *testing.T, clock *fakeClock, mut ...func(*github.TokenConfig)) *github.TokenSources {
	t.Helper()
	cfg := github.TokenConfig{AppID: "12345", Key: appKey(), BaseURL: ts.srv.URL + "/", Clock: clock.now}
	for _, m := range mut {
		m(&cfg)
	}
	s, err := github.NewTokenSources(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func readSpec() github.TokenSpec {
	return github.TokenSpec{InstallationID: 42, RepoIDs: []int64{9, 3, 5}, Permissions: github.ReadPermissions()}
}

func writeSpec() github.TokenSpec {
	return github.TokenSpec{InstallationID: 42, RepoIDs: []int64{3, 5, 9}, Permissions: map[string]string{"contents": "write", "metadata": "read"}}
}

func TestAppJWT(t *testing.T) { // SEC-10, NFR-8
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	tok, err := ts.sources(t, clock).Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tok.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	authz := ts.auth[0]
	jwt, ok := strings.CutPrefix(authz, "Bearer ")
	parts := strings.Split(jwt, ".")
	if !ok || len(parts) != 3 {
		t.Fatalf("Authorization = %q, want a Bearer JWT", authz)
	}
	enc := base64.RawURLEncoding
	var header map[string]string
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	for i, dst := range []any{&header, &claims} {
		raw, decErr := enc.DecodeString(parts[i])
		if decErr != nil || json.Unmarshal(raw, dst) != nil {
			t.Fatalf("JWT part %d is not base64url JSON: %v", i, decErr)
		}
	}
	if header["alg"] != "RS256" || header["typ"] != "JWT" {
		t.Fatalf("header = %v", header)
	}
	if claims.Iss != "12345" {
		t.Errorf("iss = %q", claims.Iss)
	}
	if skew := testNow.Unix() - claims.Iat; skew < 1 || skew > 60 {
		t.Errorf("iat is %ds before now, want backdated by at most 60s for clock skew", skew)
	}
	if life := claims.Exp - testNow.Unix(); life <= 0 || life > 600 {
		t.Errorf("exp is %ds after now, want at most 10 minutes", life)
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&appKey().PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("signature does not verify with the public key: %v", err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	if rsa.VerifyPKCS1v15(&other.PublicKey, crypto.SHA256, digest[:], sig) == nil {
		t.Fatal("signature verifies with an unrelated key")
	}
}

func TestTokenRequestIsExplicit(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	src, err := ts.sources(t, clock).Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	var req tokenReq
	if err := json.Unmarshal(<-ts.bodies, &req); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(tokenReq{RepositoryIDs: []int64{3, 5, 9}, Permissions: github.ReadPermissions()}, req); diff != "" {
		t.Fatalf("request (-want +got):\n%s", diff)
	}
	for name, level := range req.Permissions {
		if level != "read" {
			t.Errorf("the read token asks for %s=%s", name, level)
		}
	}
}

func TestTokenRefreshesBeforeExpiry(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	src, err := ts.sources(t, clock).Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	get := func() string {
		t.Helper()
		tok, err := src.Token(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	first := get()
	clock.advance(54 * time.Minute) // 6 minutes left: outside the 5 minute margin
	if get() != first || ts.requests.Load() != 1 {
		t.Fatalf("a token with more than the margin left was replaced (%d requests)", ts.requests.Load())
	}
	clock.advance(2 * time.Minute) // 4 minutes left: inside it
	second := get()
	if second == first || ts.requests.Load() != 2 {
		t.Fatalf("a token inside the refresh margin was reused: %q (%d requests)", second, ts.requests.Load())
	}
	if get() != second || ts.requests.Load() != 2 {
		t.Fatal("the refreshed token was not reused")
	}
}

func TestConcurrentCallersShareOneRefresh(t *testing.T) { // SEC-10
	t.Parallel()
	const callers = 24
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.gate = make(chan struct{})
	waiting := make(chan struct{}, callers)
	src, err := ts.sources(t, clock, func(c *github.TokenConfig) { github.SetOnWait(c, func() { waiting <- struct{}{} }) }).Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan string, callers)
	for range callers {
		wg.Go(func() {
			tok, err := src.Token(t.Context())
			if err != nil {
				t.Error(err)
			}
			results <- tok
		})
	}
	<-ts.arrived // the leader's request is at the server
	for range callers - 1 {
		<-waiting // every other caller is waiting on that request
	}
	close(ts.gate)
	wg.Wait()
	close(results)
	if n := ts.requests.Load(); n != 1 {
		t.Fatalf("%d token requests for %d concurrent callers, want 1", n, callers)
	}
	for tok := range results {
		if tok != "ghs_token1" {
			t.Fatalf("a caller got %q", tok)
		}
	}
}

func TestCanceledLeaderDoesNotFailOtherCallers(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	gate := make(chan struct{})
	ts.gate = gate
	waiting := make(chan struct{}, 1)
	src, err := ts.sources(t, clock, func(c *github.TokenConfig) { github.SetOnWait(c, func() { waiting <- struct{}{} }) }).Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	leaderCtx, cancel := context.WithCancel(t.Context())
	leaderErr := make(chan error, 1)
	go func() { _, err := src.Token(leaderCtx); leaderErr <- err }()
	<-ts.arrived
	followerTok := make(chan string, 1)
	go func() {
		tok, err := src.Token(t.Context())
		if err != nil {
			t.Error(err)
		}
		followerTok <- tok
	}()
	<-waiting // the follower waits on the leader's refresh
	cancel()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v", err)
	}
	close(gate)
	if tok := <-followerTok; tok == "" {
		t.Fatal("the follower failed with the leader")
	}
}

func TestReadAndWriteSourcesAreIsolated(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	sources := ts.sources(t, clock)
	read, err := sources.Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	write, err := sources.Source(writeSpec())
	if err != nil {
		t.Fatal(err)
	}
	if read == write {
		t.Fatal("read and write specs share a source")
	}
	// The same installation, repository set and permissions, in another order, is the same source.
	again, err := sources.Source(github.TokenSpec{InstallationID: 42, RepoIDs: []int64{5, 9, 3, 3}, Permissions: github.ReadPermissions()})
	if err != nil || again != read {
		t.Fatalf("an equal spec gave another source: %v", err)
	}
	// A different repository set is a different source, even with equal permissions.
	narrower, err := sources.Source(github.TokenSpec{InstallationID: 42, RepoIDs: []int64{3}, Permissions: github.ReadPermissions()})
	if err != nil || narrower == read {
		t.Fatalf("a narrower repository set shares the broader source: %v", err)
	}
	rt, _ := read.Token(t.Context())
	wt, _ := write.Token(t.Context())
	if rt == wt || ts.requests.Load() != 2 {
		t.Fatalf("read and write tokens: %q, %q (%d requests)", rt, wt, ts.requests.Load())
	}
	// Mutating the caller's maps afterwards cannot widen an existing source.
	perms := map[string]string{"contents": "read"}
	held, err := sources.Source(github.TokenSpec{InstallationID: 42, RepoIDs: []int64{3}, Permissions: perms})
	if err != nil {
		t.Fatal(err)
	}
	_ = narrower
	perms["administration"] = "write"
	if _, err := held.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	var req tokenReq
	for range 3 { // the read, write and held sources each asked once; the last body is the held source's
		body := <-ts.bodies
		req = tokenReq{}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
	}
	if len(req.Permissions) != 1 || req.Permissions["contents"] != "read" {
		t.Fatalf("held source asked for %v after its spec's map was changed", req.Permissions)
	}
}

func TestSpecsMustBeExplicit(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	sources := newTokenServer(t, clock).sources(t, clock)
	for name, spec := range map[string]github.TokenSpec{
		"no installation":    {RepoIDs: []int64{1}, Permissions: map[string]string{"contents": "read"}},
		"no repositories":    {InstallationID: 1, Permissions: map[string]string{"contents": "read"}},
		"no permissions":     {InstallationID: 1, RepoIDs: []int64{1}},
		"unknown level":      {InstallationID: 1, RepoIDs: []int64{1}, Permissions: map[string]string{"contents": "owner"}},
		"empty level":        {InstallationID: 1, RepoIDs: []int64{1}, Permissions: map[string]string{"contents": ""}},
		"negative repo":      {InstallationID: 1, RepoIDs: []int64{-1}, Permissions: map[string]string{"contents": "read"}},
		"separator in name":  {InstallationID: 1, RepoIDs: []int64{1}, Permissions: map[string]string{"a,b": "read"}},
		"empty perm name":    {InstallationID: 1, RepoIDs: []int64{1}, Permissions: map[string]string{"": "read"}},
		"zero repository ID": {InstallationID: 1, RepoIDs: []int64{0}, Permissions: map[string]string{"contents": "read"}},
	} {
		if _, err := sources.Source(spec); err == nil {
			t.Errorf("%s: Source succeeded", name)
		}
	}
}

func TestTokenAnswerMustNotGrantMore(t *testing.T) { // SEC-10
	t.Parallel()
	good := func(req tokenReq) map[string]any {
		repos := []map[string]int64{}
		for _, id := range req.RepositoryIDs {
			repos = append(repos, map[string]int64{"id": id})
		}
		return map[string]any{
			"token": "ghs_x", "expires_at": testNow.Add(time.Hour).Format(time.RFC3339), "permissions": req.Permissions,
			"repository_selection": "selected", "repositories": repos,
		}
	}
	tests := map[string]func(n int32, req tokenReq) any{
		"a higher permission level": func(_ int32, req tokenReq) any {
			a := good(req)
			a["permissions"] = map[string]string{"contents": "write"}
			return a
		},
		"a permission not asked for": func(_ int32, req tokenReq) any {
			a := good(req)
			a["permissions"] = map[string]string{"workflows": "read"}
			return a
		},
		"all repositories": func(_ int32, req tokenReq) any {
			a := good(req)
			a["repository_selection"] = "all"
			return a
		},
		"other repositories": func(_ int32, req tokenReq) any {
			a := good(req)
			a["repositories"] = []map[string]int64{{"id": 3}, {"id": 5}, {"id": 99}}
			return a
		},
		"no token": func(_ int32, req tokenReq) any {
			a := good(req)
			a["token"] = ""
			return a
		},
		"no expiry": func(_ int32, req tokenReq) any {
			a := good(req)
			delete(a, "expires_at")
			return a
		},
	}
	for name, reply := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clock := &fakeClock{t: testNow}
			ts := newTokenServer(t, clock)
			ts.reply = reply
			src, err := ts.sources(t, clock).Source(github.TokenSpec{InstallationID: 42, RepoIDs: []int64{3, 5}, Permissions: map[string]string{"contents": "read"}})
			if err != nil {
				t.Fatal(err)
			}
			if tok, err := src.Token(t.Context()); err == nil || tok != "" {
				t.Fatalf("Token = %q, %v, want a refusal", tok, err)
			}
		})
	}
}

func TestKeyValidation(t *testing.T) { // SEC-10, NFR-8
	t.Parallel()
	pemOf := func(typ string, der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}) }
	k := appKey()
	pkcs8, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = github.ParsePrivateKey(pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(k))); err != nil {
		t.Errorf("PKCS#1 key refused: %v", err)
	}
	if _, err = github.ParsePrivateKey(pemOf("PRIVATE KEY", pkcs8)); err != nil {
		t.Errorf("PKCS#8 key refused: %v", err)
	}
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	edDER, _ := x509.MarshalPKCS8PrivateKey(edKey)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecDER, _ := x509.MarshalECPrivateKey(ecKey)
	for name, in := range map[string][]byte{
		"1024-bit RSA":   pemOf("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(small)),
		"ed25519":        pemOf("PRIVATE KEY", edDER),
		"EC":             pemOf("EC PRIVATE KEY", ecDER),
		"not PEM":        []byte("hello"),
		"corrupt PKCS#1": pemOf("RSA PRIVATE KEY", []byte("junk")),
		"public key":     pemOf("PUBLIC KEY", x509.MarshalPKCS1PublicKey(&k.PublicKey)),
	} {
		if _, perr := github.ParsePrivateKey(in); perr == nil {
			t.Errorf("%s: ParsePrivateKey succeeded", name)
		}
	}
	// An injected signer is checked as well.
	clock := &fakeClock{t: testNow}
	for name, signer := range map[string]crypto.Signer{"1024-bit signer": small, "ecdsa signer": ecKey} {
		_, serr := github.NewTokenSources(github.TokenConfig{AppID: "1", Key: signer, BaseURL: "https://api.github.com/", Clock: clock.now})
		if serr == nil {
			t.Errorf("%s: NewTokenSources succeeded", name)
		}
	}
	_, err = github.ParsePrivateKey(pemOf("RSA PRIVATE KEY", []byte("junk-with-secret-token-material")))
	if err != nil && strings.Contains(err.Error(), "secret-token-material") {
		t.Errorf("error echoes key bytes: %v", err)
	}
}

func TestSecretsAreNeverLoggedOrReturnedInErrors(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sources := ts.sources(t, clock, func(c *github.TokenConfig) { c.Logger = log })
	src, _ := sources.Source(readSpec())
	tok, err := src.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	jwt := strings.TrimPrefix(ts.auth[0], "Bearer ")
	if logs.Len() == 0 {
		t.Fatal("nothing was logged: the check below proves nothing")
	}
	for _, secret := range []string{tok, jwt, "PRIVATE KEY"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("log contains a secret: %q", secret)
		}
	}
	// A failing request names no credential either.
	ts.on("/app/installations/42/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"A JSON web token could not be decoded"}`))
	})
	clock.advance(2 * time.Hour)
	_, err = src.Token(t.Context())
	if !errors.Is(err, forge.ErrForbidden) || strings.Contains(err.Error(), jwt) || strings.Contains(err.Error(), "Bearer") {
		t.Fatalf("error = %v", err)
	}
}

// The client sends the installation token and nothing else to the API.
func TestClientUsesTheInstallationToken(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.json("/user/5", userJSON)
	src, err := ts.sources(t, clock).Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	c, err := github.New(github.Config{BaseURL: ts.srv.URL + "/", Tokens: src, Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetActor(t.Context(), "5"); err != nil {
		t.Fatal(err)
	}
	last := ts.auth[len(ts.auth)-1]
	if last != "Bearer ghs_token1" {
		t.Fatalf("API Authorization = %q, want the installation token", last)
	}
}

func TestTokenAnswerRejectionsMore(t *testing.T) { // SEC-10
	t.Parallel()
	base := func(req tokenReq) map[string]any {
		repos := []map[string]int64{}
		for _, id := range req.RepositoryIDs {
			repos = append(repos, map[string]int64{"id": id})
		}
		return map[string]any{
			"token": "ghs_x", "expires_at": testNow.Add(time.Hour).Format(time.RFC3339), "permissions": req.Permissions,
			"repository_selection": "selected", "repositories": repos,
		}
	}
	tests := map[string]func(req tokenReq) any{
		"an unknown level": func(req tokenReq) any {
			a := base(req)
			a["permissions"] = map[string]string{"contents": "superuser"}
			return a
		},
		"an empty level": func(req tokenReq) any {
			a := base(req)
			a["permissions"] = map[string]string{"contents": ""}
			return a
		},
		"repositories missing from the answer": func(req tokenReq) any {
			a := base(req)
			delete(a, "repositories")
			return a
		},
		"repositories empty": func(req tokenReq) any {
			a := base(req)
			a["repositories"] = []map[string]int64{}
			return a
		},
		"already expired": func(req tokenReq) any {
			a := base(req)
			a["expires_at"] = testNow.Add(-time.Minute).Format(time.RFC3339)
			return a
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clock := &fakeClock{t: testNow}
			ts := newTokenServer(t, clock)
			ts.reply = func(_ int32, req tokenReq) any { return mutate(req) }
			src, err := ts.sources(t, clock).Source(github.TokenSpec{InstallationID: 42, RepoIDs: []int64{3}, Permissions: map[string]string{"contents": "read"}})
			if err != nil {
				t.Fatal(err)
			}
			if tok, err := src.Token(t.Context()); err == nil || tok != "" {
				t.Fatalf("Token = %q, %v, want a refusal", tok, err)
			}
		})
	}
}

// A token that lives less than the refresh margin is not minted anew on every call.
func TestShortLivedTokenIsReused(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.issue = func(n int32) (string, time.Time) {
		return fmt.Sprintf("ghs_short%d", n), clock.now().Add(2 * time.Minute)
	}
	src, err := ts.sources(t, clock).Source(readSpec()) // the default margin is 5 minutes
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := src.Token(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := ts.requests.Load(); n != 1 {
		t.Fatalf("%d requests for 5 calls within the lifetime of a 2 minute token, want 1", n)
	}
	clock.advance(90 * time.Second) // past half the lifetime
	if _, err := src.Token(t.Context()); err != nil || ts.requests.Load() != 2 {
		t.Fatalf("the token was not replaced after half its life: %d requests, %v", ts.requests.Load(), err)
	}
}

func TestTokenRequestRateLimit(t *testing.T) { // SEC-10, INTG-1
	t.Parallel()
	for name, tt := range map[string]struct {
		code    int
		headers map[string]string
		body    string
		wait    time.Duration
	}{
		"429":                   {429, map[string]string{"Retry-After": "7"}, `{"message":"slow"}`, 7 * time.Second},
		"403 secondary limit":   {403, map[string]string{"Retry-After": "11"}, `{"message":"x","documentation_url":"https://docs.github.com/rest#about-secondary-rate-limits"}`, 11 * time.Second},
		"403 saying rate limit": {403, nil, `{"message":"You have exceeded a rate limit"}`, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clock := &fakeClock{t: testNow}
			ts := newTokenServer(t, clock)
			ts.status("/app/installations/42/access_tokens", tt.code, tt.body, tt.headers)
			src, _ := ts.sources(t, clock).Source(readSpec())
			_, err := src.Token(t.Context())
			var rl *forge.RateLimitError
			if !errors.As(err, &rl) || rl.RetryAfter != tt.wait {
				t.Fatalf("error = %v, want a RateLimitError with %v", err, tt.wait)
			}
		})
	}
}

// A 401 from the API drops the cached token and retries once with a fresh one.
func TestUnauthorizedAnswerRefreshesTheToken(t *testing.T) { // SEC-10
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.on("/user/5", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer ghs_token1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		_, _ = w.Write([]byte(userJSON))
	})
	src, err := ts.sources(t, clock).Source(readSpec())
	if err != nil {
		t.Fatal(err)
	}
	c, err := github.New(github.Config{BaseURL: ts.srv.URL + "/", Tokens: src, Clock: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	a, err := c.GetActor(t.Context(), "5")
	if err != nil || a.ID != "5" || ts.requests.Load() != 2 {
		t.Fatalf("GetActor = %+v, %v after %d token requests, want a retry with a second token", a, err, ts.requests.Load())
	}
	// A token that keeps being refused is not retried forever.
	ts.status("/user/6", 401, `{"message":"Bad credentials"}`, nil)
	if _, err := c.GetActor(t.Context(), "6"); !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("error = %v, want ErrForbidden after one retry", err)
	}
	if n := ts.requests.Load(); n > 3 {
		t.Fatalf("%d token requests: the retry is not bounded", n)
	}
}

func TestQueuePermissions_MergeQueuesOnly_SEC3(t *testing.T) {
	t.Parallel()
	got := github.QueuePermissions()
	want := map[string]string{"metadata": "read", "pull_requests": "read", "merge_queues": "write"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("QueuePermissions mismatch (-want +got):\n%s", diff)
	}
	for _, never := range []string{"contents", "workflows", "issues", "checks"} {
		if _, ok := got[never]; ok {
			t.Errorf("the queue token asks for %s", never)
		}
	}
	if got["merge_queues"] != "write" {
		t.Errorf("merge_queues = %q, want write", got["merge_queues"])
	}
}

func TestWritePermissions_ExactLeastPrivilege_SEC3(t *testing.T) {
	t.Parallel()
	want := map[string]string{"metadata": "read", "issues": "write", "checks": "write"}
	if diff := cmp.Diff(want, github.WritePermissions()); diff != "" {
		t.Errorf("WritePermissions mismatch (-want +got):\n%s", diff)
	}
	for _, never := range []string{"workflows", "contents", "pull_requests", "administration", "actions"} {
		if _, ok := github.WritePermissions()[never]; ok {
			t.Errorf("the write token asks for %s", never)
		}
	}
	// The read set never grows a write level.
	for name, level := range github.ReadPermissions() {
		if level != "read" {
			t.Errorf("read permission %s=%s", name, level)
		}
	}
}

func TestPushPermissions_ExactLeastPrivilege_SEC3(t *testing.T) {
	t.Parallel()
	want := map[string]string{"metadata": "read", "contents": "write"}
	if diff := cmp.Diff(want, github.PushPermissions()); diff != "" {
		t.Errorf("PushPermissions mismatch (-want +got):\n%s", diff)
	}
	if _, ok := github.PushPermissions()["workflows"]; ok {
		t.Error("the push token asks for workflows")
	}
}

func TestToken_MissingOrDowngradedGrantRefused_SEC3(t *testing.T) {
	t.Parallel()
	good := func(req tokenReq) map[string]any {
		repos := []map[string]int64{}
		for _, id := range req.RepositoryIDs {
			repos = append(repos, map[string]int64{"id": id})
		}
		return map[string]any{
			"token": "ghs_secret_token", "expires_at": testNow.Add(time.Hour).Format(time.RFC3339), "permissions": req.Permissions,
			"repository_selection": "selected", "repositories": repos,
		}
	}
	tests := map[string]map[string]string{
		"a missing grant":    {"metadata": "read", "issues": "write"},
		"a downgraded grant": {"metadata": "read", "issues": "read", "checks": "write"},
	}
	for name, granted := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clock := &fakeClock{t: testNow}
			ts := newTokenServer(t, clock)
			ts.reply = func(_ int32, req tokenReq) any {
				a := good(req)
				a["permissions"] = granted
				return a
			}
			src, err := ts.sources(t, clock).Source(github.TokenSpec{InstallationID: 42, RepoIDs: []int64{3}, Permissions: github.WritePermissions()})
			if err != nil {
				t.Fatal(err)
			}
			tok, err := src.Token(t.Context())
			if err == nil || tok != "" {
				t.Fatalf("Token = %q, %v, want a refusal", tok, err)
			}
			if !strings.Contains(err.Error(), "checks") && !strings.Contains(err.Error(), "issues") {
				t.Errorf("error does not name the permission: %v", err)
			}
			if strings.Contains(err.Error(), "ghs_secret_token") {
				t.Errorf("error holds the token: %v", err)
			}
		})
	}
}

func TestTokenSourcesApp_IDMismatchRefused(t *testing.T) {
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.json("/app", `{"id":12345,"slug":"lightsout-factory"}`)
	app, err := ts.sources(t, clock).App(t.Context())
	if err != nil || app.ID != 12345 || app.Slug != "lightsout-factory" {
		t.Fatalf("App = %+v, %v", app, err)
	}
	if got := ts.auth[len(ts.auth)-1]; !strings.HasPrefix(got, "Bearer ") {
		t.Errorf("App did not authenticate with a JWT: %q", got)
	}
	ts.json("/app", `{"id":999,"slug":"other"}`)
	if _, err = ts.sources(t, clock).App(t.Context()); err == nil {
		t.Fatal("an app with another ID was accepted")
	}
	// A client ID (not numeric) cannot be compared, so the answer is taken.
	ts.json("/app", `{"id":999,"slug":"other"}`)
	if _, err = ts.sources(t, clock, func(c *github.TokenConfig) { c.AppID = "Iv1.abcdef" }).App(t.Context()); err != nil {
		t.Errorf("client ID: %v", err)
	}
	ts.json("/app", `{"id":0,"slug":""}`)
	if _, err = ts.sources(t, clock).App(t.Context()); err == nil {
		t.Fatal("an empty answer was accepted")
	}
}

func TestTokenSourcesApp_JWTNeverInLogsOrErrors(t *testing.T) {
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var jwt string
	ts.on("/app", func(w http.ResponseWriter, r *http.Request) {
		jwt = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"A JSON web token could not be decoded"}`))
	})
	_, err := ts.sources(t, clock, func(c *github.TokenConfig) { c.Logger = log }).App(t.Context())
	if !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("error = %v", err)
	}
	if jwt == "" || strings.Contains(err.Error(), jwt) || strings.Contains(err.Error(), "Bearer") || strings.Contains(logs.String(), jwt) {
		t.Errorf("the JWT leaked: %v / %s", err, logs.String())
	}
}

func TestTokenSourcesInstallation_EventsAndSuspension(t *testing.T) { // SEC-3, INTG-1
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.json("/app/installations/42", `{"id":42,"app_id":12345,"repository_selection":"selected","permissions":{"metadata":"read"},`+
		`"events":["pull_request","merge_group"],"suspended_at":"2026-12-05T10:00:00Z"}`)
	got, err := ts.sources(t, clock).Installation(t.Context(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"pull_request", "merge_group"}, got.Events); diff != "" {
		t.Errorf("Events (-want +got):\n%s", diff)
	}
	if got.SuspendedAt != "2026-12-05T10:00:00Z" {
		t.Errorf("SuspendedAt = %q", got.SuspendedAt)
	}
	ts.json("/app/installations/42", `{"id":42,"app_id":12345,"suspended_at":null}`)
	got, err = ts.sources(t, clock).Installation(t.Context(), 42)
	if err != nil || got.SuspendedAt != "" || got.Events == nil || len(got.Events) != 0 {
		t.Errorf("an active installation = %+v, %v, want no suspension and empty (not nil) events", got, err)
	}
}

func TestTokenSourcesInstallation(t *testing.T) { // SEC-2 #25
	t.Parallel()
	clock := &fakeClock{t: testNow}
	ts := newTokenServer(t, clock)
	ts.json("/app/installations/42", `{"id":42,"app_id":12345,"repository_selection":"selected","permissions":{"metadata":"read","administration":"write"}}`)
	got, err := ts.sources(t, clock).Installation(t.Context(), 42)
	want := github.Installation{
		ID: 42, AppID: 12345, RepositorySelection: "selected", Permissions: map[string]string{"metadata": "read", "administration": "write"},
		Events: []string{},
	}
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("Installation (-want +got):\n%s", diff)
	}
	if a := ts.auth[len(ts.auth)-1]; !strings.HasPrefix(a, "Bearer ") {
		t.Errorf("Installation did not authenticate with a JWT: %q", a)
	}
	for name, body := range map[string]string{
		"another installation": `{"id":43,"app_id":12345}`,
		"another app":          `{"id":42,"app_id":999}`,
		"no app":               `{"id":42}`,
	} {
		ts.json("/app/installations/42", body)
		if _, err := ts.sources(t, clock).Installation(t.Context(), 42); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTokenSourcesInstallation_NonNumericAppIDRefused(t *testing.T) { // SEC-2 #25
	t.Parallel()
	for _, appID := range []string{"Iv1.client-id", "0", "-5"} {
		t.Run(appID, func(t *testing.T) {
			t.Parallel()
			clock := &fakeClock{t: testNow}
			ts := newTokenServer(t, clock)
			ts.json("/app/installations/42", `{"id":42,"app_id":12345,"permissions":{"metadata":"read"}}`)
			src := ts.sources(t, clock, func(c *github.TokenConfig) { c.AppID = appID })
			if got, err := src.Installation(t.Context(), 42); err == nil {
				t.Errorf("Installation = %+v, want an error: the app ID cannot be compared", got)
			}
		})
	}
}
