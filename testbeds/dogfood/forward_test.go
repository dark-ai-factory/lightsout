// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/api"
	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/github"
	"github.com/elliott-davis/lightsout/internal/store/memstore"
	"github.com/elliott-davis/lightsout/testbeds/dogfood"
)

const (
	testSecret = "dogfood-webhook-secret"
	instID     = 187156627
	repoID     = 1467020095
)

var epoch = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// fakeSource is a DeliverySource.
type fakeSource struct {
	mu       sync.Mutex
	sums     []dogfood.DeliverySummary
	payloads map[int64]string
	listErr  error
}

func (s *fakeSource) add(id int64, guid, event string, inst, repo *int64, payload string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.payloads == nil {
		s.payloads = map[int64]string{}
	}
	s.sums = append(s.sums, dogfood.DeliverySummary{ID: id, GUID: guid, Event: event, DeliveredAt: epoch.Add(time.Duration(id) * time.Second), InstallationID: inst, RepositoryID: repo})
	s.payloads[id] = payload
}

func (s *fakeSource) Deliveries(_ context.Context, after int64) ([]dogfood.DeliverySummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []dogfood.DeliverySummary
	for i := len(s.sums) - 1; i >= 0; i-- { // newest first, as GitHub lists them
		if s.sums[i].ID > after {
			out = append(out, s.sums[i])
		}
	}
	return out, nil
}

func (s *fakeSource) Delivery(_ context.Context, id int64) (dogfood.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var d dogfood.Delivery
	for _, sum := range s.sums {
		if sum.ID == id {
			d.DeliverySummary = sum
		}
	}
	d.Request.Payload = json.RawMessage(s.payloads[id])
	return d, nil
}

func ptr(n int64) *int64 { return &n }

const issuePayload = `{
  "action": "opened",
  "installation": {"id": 187156627},
  "repository": {"id": 1467020095},
  "issue": {"id": 1001, "number": 5}
}`

// target is a receiver that records requests and answers from a queue of status codes (then 202).
type target struct {
	srv     *httptest.Server
	mu      sync.Mutex
	bodies  [][]byte
	headers []http.Header
	codes   []int
}

func newTarget(t *testing.T, codes ...int) *target {
	t.Helper()
	tg := &target{codes: codes}
	tg.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		tg.mu.Lock()
		tg.bodies, tg.headers = append(tg.bodies, b), append(tg.headers, r.Header.Clone())
		code := http.StatusAccepted
		if len(tg.codes) > 0 {
			code, tg.codes = tg.codes[0], tg.codes[1:]
		}
		tg.mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(tg.srv.Close)
	return tg
}

func (tg *target) count() int {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	return len(tg.bodies)
}

func newForwarder(t *testing.T, src dogfood.DeliverySource, target string, mod ...func(*dogfood.ForwarderConfig)) *dogfood.Forwarder {
	t.Helper()
	cfg := dogfood.ForwarderConfig{
		Source: src, Target: target, Secret: []byte(testSecret), Since: epoch, InstallationID: instID, RepositoryID: repoID,
		Logger: slog.New(slog.DiscardHandler),
		Sleep:  func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
	for _, m := range mod {
		m(&cfg)
	}
	f, err := dogfood.NewForwarder(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

type fakeScope struct{}

func (fakeScope) Allowed(_ context.Context, name, inst, repo string) (bool, error) {
	return name == "github" && inst == "187156627" && (repo == "" || repo == "1467020095"), nil
}

type fakeSecrets struct{}

func (fakeSecrets) WebhookSecrets(context.Context, string) ([][]byte, error) {
	return [][]byte{[]byte(testSecret)}, nil
}

type fakeReady struct{}

func (fakeReady) Ready(context.Context) error { return nil }

// statusRecorder wraps a handler and records the status codes it answered.
type statusRecorder struct {
	http.Handler
	mu    sync.Mutex
	codes []int
}

type codeWriter struct {
	http.ResponseWriter
	code int
}

func (c *codeWriter) WriteHeader(code int) { c.code = code; c.ResponseWriter.WriteHeader(code) }

func (s *statusRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cw := &codeWriter{ResponseWriter: w, code: http.StatusOK}
	s.Handler.ServeHTTP(cw, r)
	s.mu.Lock()
	s.codes = append(s.codes, cw.code)
	s.mu.Unlock()
}

func TestForwarder_ResignedDeliveryAcceptedByRealReceiver(t *testing.T) {
	t.Parallel()
	st, err := memstore.New(func() time.Time { return epoch })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log, err := audit.New(audit.NewMemory(), func() time.Time { return epoch })
	if err != nil {
		t.Fatal(err)
	}
	h, err := api.New(api.Deps{
		Logger: slog.New(slog.DiscardHandler), Receipts: api.StoreReceipts{Store: st}, Readiness: fakeReady{}, Secrets: fakeSecrets{},
		Scope: fakeScope{}, Audit: log, Identity: "github-app:5978872", Version: "test",
		Parsers: map[string]forge.EventParser{"github": github.Parse},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := &statusRecorder{Handler: h}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	src := &fakeSource{}
	src.add(10, "00000000-0000-0000-0000-000000000010", "issues", ptr(instID), ptr(repoID), issuePayload)
	f := newForwarder(t, src, srv.URL)
	n, err := f.Poll(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("Poll = %d, %v, want one forwarded delivery", n, err)
	}
	if len(rec.codes) != 1 || rec.codes[0] != http.StatusAccepted {
		t.Fatalf("the real receiver answered %v, want 202", rec.codes)
	}
}

func TestForwarder_SameDeliveryIdenticalBytes(t *testing.T) {
	t.Parallel()
	tg := newTarget(t)
	src := &fakeSource{}
	// The same payload twice (a redelivery has its own ID and the same GUID is skipped, so use two GUIDs), once pretty
	// printed and once compact: the receiver keys receipts by the digest of the body, so the bytes must match.
	src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
	src.add(11, "g-11", "issues", ptr(instID), ptr(repoID), strings.Join(strings.Fields(issuePayload), ""))
	f := newForwarder(t, src, tg.srv.URL)
	if n, err := f.Poll(t.Context()); err != nil || n != 2 {
		t.Fatalf("Poll = %d, %v", n, err)
	}
	if !bytes.Equal(tg.bodies[0], tg.bodies[1]) {
		t.Fatalf("the bodies differ:\n%s\n%s", tg.bodies[0], tg.bodies[1])
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(issuePayload)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(tg.bodies[0], compact.Bytes()) {
		t.Fatalf("body = %s, want json.Compact of the payload", tg.bodies[0])
	}
	h := tg.headers[0]
	if h.Get("X-GitHub-Event") != "issues" || h.Get("X-GitHub-Delivery") != "g-10" || h.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", h)
	}
	if got, want := h.Get("X-Hub-Signature-256"), dogfood.Sign([]byte(testSecret), tg.bodies[0]); got != want || !strings.HasPrefix(got, "sha256=") {
		t.Errorf("signature = %q, want %q", got, want)
	}
}

func TestForwarder_ForwardsEachGuidOnce(t *testing.T) {
	t.Parallel()
	tg := newTarget(t)
	src := &fakeSource{}
	src.add(10, "same", "issues", ptr(instID), ptr(repoID), issuePayload)
	src.add(11, "same", "issues", ptr(instID), ptr(repoID), issuePayload) // a redelivery
	f := newForwarder(t, src, tg.srv.URL)
	for range 2 {
		if _, err := f.Poll(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if tg.count() != 1 {
		t.Fatalf("%d posts, want 1", tg.count())
	}
}

func TestForwarder_RetriesOn5xx(t *testing.T) {
	t.Parallel()
	tg := newTarget(t, 500, 502)
	src := &fakeSource{}
	src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
	src.add(11, "g-11", "issues", ptr(instID), ptr(repoID), issuePayload)
	f := newForwarder(t, src, tg.srv.URL)
	if n, err := f.Poll(t.Context()); err == nil || n != 0 {
		t.Fatalf("first Poll = %d, %v, want an error and nothing forwarded", n, err)
	}
	if n, err := f.Poll(t.Context()); err == nil || n != 0 {
		t.Fatalf("second Poll = %d, %v, want an error again", n, err)
	}
	if n, err := f.Poll(t.Context()); err != nil || n != 2 {
		t.Fatalf("third Poll = %d, %v, want both forwarded", n, err)
	}
	// The order is ascending: the first post of the third pass is delivery 10.
	if got := tg.headers[2].Get("X-GitHub-Delivery"); got != "g-10" {
		t.Errorf("first retried delivery = %s, want g-10", got)
	}
}

func TestForwarder_StopsOn401And403(t *testing.T) {
	t.Parallel()
	for _, code := range []int{401, 403} {
		tg := newTarget(t, code)
		src := &fakeSource{}
		src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
		sleeps := 0
		f := newForwarder(t, src, tg.srv.URL, func(c *dogfood.ForwarderConfig) {
			c.Sleep = func(context.Context, time.Duration) error { sleeps++; return nil }
		})
		if _, err := f.Poll(t.Context()); !errors.Is(err, dogfood.ErrForwardRejected) {
			t.Fatalf("Poll after %d = %v, want ErrForwardRejected", code, err)
		}
		// Run stops at once instead of polling on.
		f2 := newForwarder(t, src, newTarget(t, code).srv.URL, func(c *dogfood.ForwarderConfig) {
			c.Sleep = func(context.Context, time.Duration) error { sleeps++; return nil }
		})
		if err := f2.Run(t.Context(), time.Second); !errors.Is(err, dogfood.ErrForwardRejected) {
			t.Fatalf("Run after %d = %v, want ErrForwardRejected", code, err)
		}
		if sleeps != 0 {
			t.Errorf("Run slept %d times after a rejection", sleeps)
		}
	}
}

func TestForwarder_409IsDone(t *testing.T) {
	t.Parallel()
	tg := newTarget(t, 409, 400)
	src := &fakeSource{}
	src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
	src.add(11, "g-11", "issues", ptr(instID), ptr(repoID), issuePayload)
	f := newForwarder(t, src, tg.srv.URL)
	if n, err := f.Poll(t.Context()); err != nil || n != 2 {
		t.Fatalf("Poll = %d, %v, want both done", n, err)
	}
	if _, err := f.Poll(t.Context()); err != nil || tg.count() != 2 {
		t.Fatalf("a done delivery was sent again: %d posts, %v", tg.count(), err)
	}
}

func TestForwarder_SkipsForeignInstallationAndRepo(t *testing.T) {
	t.Parallel()
	tg := newTarget(t)
	src := &fakeSource{}
	src.add(10, "g-10", "issues", ptr(999), ptr(repoID), issuePayload) // another installation
	src.add(11, "g-11", "issues", ptr(instID), ptr(123), issuePayload) // another repository
	src.add(12, "g-12", "ping", ptr(instID), nil, `{"zen":"x"}`)       // no repository: judged on the installation
	src.add(13, "g-13", "issues", nil, ptr(repoID), issuePayload)      // no installation
	src.sums = append(src.sums, dogfood.DeliverySummary{ID: 1, GUID: "old", DeliveredAt: epoch.Add(-time.Hour), InstallationID: ptr(instID), RepositoryID: ptr(repoID)})
	src.payloads[1] = issuePayload
	f := newForwarder(t, src, tg.srv.URL)
	n, err := f.Poll(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("Poll = %d, %v, want only the ping", n, err)
	}
	if got := tg.headers[0].Get("X-GitHub-Delivery"); got != "g-12" {
		t.Errorf("forwarded %s, want g-12", got)
	}
}

func TestForwarder_RefusesNonLoopbackTarget(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"http://example.com:8787", "http://0.0.0.0:8787", "http://localhost:8787", "http://192.168.1.2:8787", "http://[::]:8787", "ftp://127.0.0.1", "127.0.0.1:8787", ""} {
		_, err := dogfood.NewForwarder(dogfood.ForwarderConfig{
			Source: &fakeSource{}, Target: target, Secret: []byte("s"), Logger: slog.New(slog.DiscardHandler),
			Sleep: func(context.Context, time.Duration) error { return nil },
		})
		if err == nil {
			t.Errorf("target %q was accepted", target)
		}
	}
	for _, target := range []string{"http://127.0.0.1:8787", "http://[::1]:8787"} {
		if _, err := dogfood.NewForwarder(dogfood.ForwarderConfig{
			Source: &fakeSource{}, Target: target, Secret: []byte("s"), Logger: slog.New(slog.DiscardHandler),
			Sleep: func(context.Context, time.Duration) error { return nil },
		}); err != nil {
			t.Errorf("target %q was refused: %v", target, err)
		}
	}
}

func TestForwarder_StateSurvivesARestart(t *testing.T) {
	t.Parallel()
	tg := newTarget(t)
	src := &fakeSource{}
	src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
	state := t.TempDir() + "/state/forwarder.json"
	mod := func(c *dogfood.ForwarderConfig) { c.StatePath = state }
	if n, err := newForwarder(t, src, tg.srv.URL, mod).Poll(t.Context()); err != nil || n != 1 {
		t.Fatalf("Poll = %d, %v", n, err)
	}
	if n, err := newForwarder(t, src, tg.srv.URL, mod).Poll(t.Context()); err != nil || n != 0 || tg.count() != 1 {
		t.Fatalf("restarted Poll = %d, %v, %d posts, want nothing new", n, err, tg.count())
	}
}

func TestAppJWT_Claims(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwt, err := dogfood.AppJWT(key, 5978872, epoch)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d parts", len(parts))
	}
	dec := func(s string) []byte {
		b, derr := base64.RawURLEncoding.DecodeString(s)
		if derr != nil {
			t.Fatal(derr)
		}
		return b
	}
	var header map[string]string
	if err = json.Unmarshal(dec(parts[0]), &header); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(map[string]string{"alg": "RS256", "typ": "JWT"}, header); diff != "" {
		t.Errorf("header (-want +got):\n%s", diff)
	}
	var claims struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
	if err = json.Unmarshal(dec(parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Iat != epoch.Add(-60*time.Second).Unix() || claims.Exp != epoch.Add(9*time.Minute).Unix() || claims.Iss != "5978872" {
		t.Errorf("claims = %+v, want iat now-60s, exp now+9m, iss the App ID", claims)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err = rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], dec(parts[2])); err != nil {
		t.Errorf("signature does not verify: %v", err)
	}
}

// A 404 means the receiver is not the factory: stop, and do not remember the delivery.
func TestForwarder_404StopsAndIsNotRemembered(t *testing.T) { // WI-40 dogfood
	t.Parallel()
	tg := newTarget(t, 404)
	src := &fakeSource{}
	src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
	state := t.TempDir() + "/forwarder.json"
	mod := func(c *dogfood.ForwarderConfig) { c.StatePath = state }
	if _, err := newForwarder(t, src, tg.srv.URL, mod).Poll(t.Context()); !errors.Is(err, dogfood.ErrForwardRejected) {
		t.Fatalf("Poll after 404 = %v, want ErrForwardRejected", err)
	}
	// A restart with a working receiver gets the same delivery again.
	if n, err := newForwarder(t, src, tg.srv.URL, mod).Poll(t.Context()); err != nil || n != 1 || tg.count() != 2 {
		t.Fatalf("Poll after restart = %d, %v, %d posts, want the delivery sent again", n, err, tg.count())
	}
}

// Any other 4xx is the receiver refusing that one delivery: it is logged and remembered.
func TestForwarder_400IsRememberedAndWarned(t *testing.T) { // WI-40 dogfood
	t.Parallel()
	tg := newTarget(t, 400)
	src := &fakeSource{}
	src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
	var logs strings.Builder
	f := newForwarder(t, src, tg.srv.URL, func(c *dogfood.ForwarderConfig) {
		c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	if _, err := f.Poll(t.Context()); err != nil {
		t.Fatalf("Poll after 400 = %v", err)
	}
	if _, err := f.Poll(t.Context()); err != nil || tg.count() != 1 {
		t.Fatalf("a refused delivery was sent again: %d posts, %v", tg.count(), err)
	}
	if !strings.Contains(logs.String(), "delivery_refused") || !strings.Contains(logs.String(), "status=400") || !strings.Contains(logs.String(), "delivery_id=10") {
		t.Errorf("log = %q, want a delivery_refused warning with the delivery and status", logs.String())
	}
}

func TestForwarder_StateFileIsAtomic(t *testing.T) { // WI-40 dogfood
	t.Parallel()
	tg := newTarget(t)
	src := &fakeSource{}
	src.add(10, "g-10", "issues", ptr(instID), ptr(repoID), issuePayload)
	dir := t.TempDir()
	state := filepath.Join(dir, "forwarder.json")
	if _, err := newForwarder(t, src, tg.srv.URL, func(c *dogfood.ForwarderConfig) { c.StatePath = state }).Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		LastID int64    `json:"last_id"`
		GUIDs  []string `json:"guids"`
	}
	if err = json.Unmarshal(data, &st); err != nil || st.LastID != 10 {
		t.Fatalf("state %q: %v, %+v, want last ID 10", data, err, st)
	}
	if info, serr := os.Stat(state); serr != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("state file = %v, %v, want mode 0600", info, serr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("directory holds %d files, want only forwarder.json", len(entries))
	}
}
