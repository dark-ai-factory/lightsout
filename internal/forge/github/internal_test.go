// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

type countingTokens struct{ calls int }

func (c *countingTokens) Token(context.Context) (string, error) { c.calls++; return "secret", nil }

type recordingTransport struct{ auth []string }

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
}

// The installation token is sent to the API origin only (SEC-9). This tests the transport itself, because a client
// that never follows redirects can't be made to reach another origin from outside.
func TestAuthTransportOnlyAuthorizesTheAPIOrigin(t *testing.T) {
	t.Parallel()
	origin, _ := url.Parse("https://api.example.com/")
	inner := &recordingTransport{}
	tokens := &countingTokens{}
	tr := &authTransport{inner: inner, origin: origin, tokens: tokens, maxBody: 1 << 20, clock: time.Now}
	for _, target := range []string{
		"https://evil.example.com/steal", "http://api.example.com/downgrade", "https://api.example.com:8443/port",
		"https://api.example.com.evil.net/x", "https://API.EXAMPLE.COM.evil/x",
	} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if tokens.calls != 0 {
		t.Fatalf("a token was fetched for another origin %d times", tokens.calls)
	}
	for _, a := range inner.auth {
		if a != "" {
			t.Fatalf("Authorization %q sent to another origin", a)
		}
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/user/5", http.NoBody)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := inner.auth[len(inner.auth)-1]; got != "Bearer secret" {
		t.Fatalf("Authorization to the API origin = %q", got)
	}
}

func TestHTTPClientAlwaysHasATimeout(t *testing.T) {
	t.Parallel()
	if got := newHTTPClient(nil).Timeout; got != defaultTimeout {
		t.Errorf("nil client timeout = %v", got)
	}
	if got := newHTTPClient(&http.Client{}).Timeout; got != defaultTimeout {
		t.Errorf("zero-timeout client got %v, want the default", got)
	}
	if got := newHTTPClient(&http.Client{Timeout: 5 * time.Second}).Timeout; got != 5*time.Second {
		t.Errorf("explicit timeout = %v", got)
	}
}

type seqTokens struct {
	mu  sync.Mutex
	tok string
	n   int
}

func (s *seqTokens) Token(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok == "" {
		s.n++
		s.tok = "t" + strconv.Itoa(s.n)
	}
	return s.tok, nil
}

func (s *seqTokens) Invalidate(tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok == tok {
		s.tok = ""
	}
}

// bodyRecorder refuses the first token and records every body it was sent.
type bodyRecorder struct{ bodies []string }

func (b *bodyRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	var got []byte
	if req.Body != nil {
		got, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	b.bodies = append(b.bodies, string(got))
	code := http.StatusOK
	if req.Header.Get("Authorization") == "Bearer t1" {
		code = http.StatusUnauthorized
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
}

func TestRetryAfter401ReplaysTheBody(t *testing.T) {
	t.Parallel()
	origin, _ := url.Parse("https://api.example.com/")
	inner := &bodyRecorder{}
	tr := &authTransport{inner: inner, origin: origin, tokens: &seqTokens{}, maxBody: 1 << 20, clock: time.Now}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com/graphql", bytes.NewReader([]byte(`{"q":1}`)))
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(inner.bodies) != 2 || inner.bodies[0] != `{"q":1}` || inner.bodies[1] != `{"q":1}` || resp.StatusCode != http.StatusOK {
		t.Fatalf("bodies = %q, status %d", inner.bodies, resp.StatusCode)
	}
}

// A body that cannot be replayed is never retried: the refused request is returned as it is.
func TestNoRetryForABodyThatCannotBeReplayed(t *testing.T) {
	t.Parallel()
	origin, _ := url.Parse("https://api.example.com/")
	inner := &bodyRecorder{}
	tokens := &seqTokens{}
	tr := &authTransport{inner: inner, origin: origin, tokens: tokens, maxBody: 1 << 20, clock: time.Now}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example.com/x", io.NopCloser(strings.NewReader("data")))
	req.GetBody = nil
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(inner.bodies) != 1 || resp.StatusCode != http.StatusUnauthorized || tokens.n != 1 {
		t.Fatalf("bodies = %q, status %d, %d tokens: a body that can't be replayed was retried", inner.bodies, resp.StatusCode, tokens.n)
	}
}

func TestEsc_RefusesDotSegments_SEC11(t *testing.T) {
	t.Parallel()
	for _, s := range []string{".", ".."} {
		if _, err := esc("a", s); !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("esc(%q): err = %v", s, err)
		}
	}
	if got, err := esc("a/b c", "..x"); err != nil || got != "a%2Fb%20c/..x" {
		t.Errorf("esc ordinary = %q, %v", got, err)
	}
}
