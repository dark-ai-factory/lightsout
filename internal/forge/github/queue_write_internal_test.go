// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

type fixedTokens string

func (f fixedTokens) Token(context.Context) (string, error) { return string(f), nil }

// countingRT counts what reaches it and answers with an empty JSON object.
type countingRT struct{ n atomic.Int32 }

func (c *countingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: req}, nil
}

// NewQueueWriter must install the mutation-only transport, whatever HTTP client it is given (SEC-2): this checks the
// wiring, which the transport's own test cannot.
func TestNewQueueWriter_InstallsMutationOnlyTransport_SEC2(t *testing.T) {
	t.Parallel()
	clock := func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }
	const merge = `mutation($id:ID!){mergePullRequest(input:{pullRequestId:$id}){clientMutationId}}`
	tests := []struct {
		name   string
		client func(inner http.RoundTripper) *http.Client
	}{
		{"no HTTP client, over the default transport", func(http.RoundTripper) *http.Client { return nil }},
		{"a counting transport", func(inner http.RoundTripper) *http.Client { return &http.Client{Transport: inner} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(w, `{}`)
			}))
			t.Cleanup(srv.Close)
			counting := &countingRT{}
			reader, err := New(Config{BaseURL: srv.URL + "/", Tokens: fixedTokens("read"), Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			w, err := NewQueueWriter(QueueWriterConfig{BaseURL: srv.URL + "/", Tokens: fixedTokens("queue"), Reader: reader, HTTPClient: tc.client(counting), Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			_, _, _, err = w.write.graphqlDo(t.Context(), `query{viewer{login}}`, nil) //nolint:bodyclose // the request is refused: there is no response
			if !errors.Is(err, ErrQueueWriterScope) {
				t.Errorf("a GraphQL query: err = %v, want ErrQueueWriterScope", err)
			}
			_, _, _, err = w.write.graphqlDo(t.Context(), merge, map[string]any{"id": "x"}) //nolint:bodyclose // the request is refused: there is no response
			if !errors.Is(err, ErrQueueWriterScope) {
				t.Errorf("mergePullRequest: err = %v, want ErrQueueWriterScope", err)
			}
			if _, err = w.write.GetRepo(t.Context(), forge.RepoID("1000")); !errors.Is(err, ErrQueueWriterScope) {
				t.Errorf("a REST read: err = %v, want ErrQueueWriterScope", err)
			}
			if n := hits.Load() + counting.n.Load(); n != 0 {
				t.Errorf("%d requests reached the network or the inner transport, want 0", n)
			}
		})
	}
}
