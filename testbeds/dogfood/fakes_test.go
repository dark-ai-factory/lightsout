// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

type call struct {
	Method, Path string
	Body         string
	Query        string // the GraphQL query, for a GraphQL call
}

// fakeGH is a hand-written GH. Handlers answer by path; every call is recorded.
type fakeGH struct {
	mu      sync.Mutex
	calls   []call
	rest    func(ctx context.Context, method, path string, body []byte) ([]byte, error)
	graphql func(ctx context.Context, query string, vars map[string]any) ([]byte, error)
	// before runs ahead of every change, with the lock released.
	before func(method, path string)
}

func (f *fakeGH) Do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fake gh: %w", err)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call{Method: method, Path: path, Body: string(body)})
	f.mu.Unlock()
	if method != http.MethodGet && f.before != nil {
		f.before(method, path)
	}
	if f.rest == nil {
		return nil, errors.New("fake gh: no handler")
	}
	return f.rest(ctx, method, path, body)
}

func (f *fakeGH) GraphQL(ctx context.Context, query string, vars map[string]any) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fake gh: %w", err)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call{Method: "GRAPHQL", Query: query})
	f.mu.Unlock()
	if f.graphql == nil {
		return []byte(`{"data":{}}`), nil
	}
	return f.graphql(ctx, query, vars)
}

// mutations are the recorded calls that are not reads.
func (f *fakeGH) mutations() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		switch {
		case c.Method == http.MethodGet:
		case c.Method == "GRAPHQL" && !strings.Contains(c.Query, "mutation"):
		default:
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeGH) all() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call(nil), f.calls...)
}

func newLedger(t *testing.T) (*dogfood.Ledger, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	clock := fixedClock()
	l, err := dogfood.OpenLedger(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	return l, dir
}

func fixedClock() func() time.Time {
	var mu sync.Mutex
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}
}

const repoBase = "repos/dark-ai-factory/lightsout/"

func jsonBody(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// guardScript is the guard step's script exactly as ci.yml has it.
const guardScript = `if [ -e testbeds/dogfood/PROBE_DO_NOT_MERGE ]; then
  echo "::error::testbeds/dogfood/PROBE_DO_NOT_MERGE is present: this is a dogfood probe and must not merge"
  exit 1
fi`

// guardRunYAML is guardScript as a block scalar for a step at the indent ciText uses.
func guardRunYAML(script string) string {
	return "|\n          " + strings.ReplaceAll(script, "\n", "\n          ")
}

// ciText is a ci.yml whose dco job has the probe's guard step or not.
func ciText(guard bool) string {
	s := "name: ci\n\non:\n  push:\n    branches: [main]\n  pull_request:\n  merge_group:\n\njobs:\n  lint:\n    runs-on: ubuntu-latest\n  dco:\n    runs-on: ubuntu-latest\n    steps:\n"
	if guard {
		s += "      - name: " + dogfood.ProbeGuardStep + "\n        if: github.event_name == 'merge_group'\n        run: " + guardRunYAML(guardScript) + "\n"
	}
	return s + "      - name: Check sign-off\n        run: scripts/check-dco.sh\n  vuln:\n    runs-on: ubuntu-latest\n"
}

func contentsAnswer(text string) []byte {
	b, _ := json.Marshal(map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(text))})
	return b
}

// fakeApp is an AppAPI.
type fakeApp struct {
	app      dogfood.AppInfo
	insts    map[int64]dogfood.InstallationInfo
	gqlBody  string
	gqlCode  int
	gqlCalls int
	// gqlQueries is every query text received; gqlErrAfter, when positive, makes every call after that many a GraphQL error.
	gqlQueries  []string
	gqlErrAfter int
}

func (a *fakeApp) App(context.Context) (dogfood.AppInfo, error) { return a.app, nil }

func (a *fakeApp) Installation(_ context.Context, id int64) (dogfood.InstallationInfo, error) {
	in, ok := a.insts[id]
	if !ok {
		return dogfood.InstallationInfo{}, errors.New("no such installation")
	}
	return in, nil
}

func (a *fakeApp) GraphQL(_ context.Context, _ int64, query string, _ map[string]any) (int, []byte, error) {
	a.gqlCalls++
	a.gqlQueries = append(a.gqlQueries, query)
	if a.gqlErrAfter > 0 && a.gqlCalls > a.gqlErrAfter {
		return http.StatusOK, []byte(`{"errors":[{"type":"FORBIDDEN"}]}`), nil
	}
	return a.gqlCode, []byte(a.gqlBody), nil
}

func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }
