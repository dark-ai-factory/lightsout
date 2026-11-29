// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// WebhookPath is where `factory serve` receives GitHub webhooks.
const WebhookPath = "/v1/webhooks/github"

// maxRememberedGUIDs bounds the forwarded-GUID memory.
const maxRememberedGUIDs = 5000

// ErrForwardRejected means the receiver answered 401 or 403: the secret or the scope is wrong. Going on would drop
// every delivery without anyone noticing, so the forwarder stops.
var ErrForwardRejected = errors.New("dogfood: the receiver rejected a delivery (401 or 403): wrong webhook secret or scope")

// ForwarderConfig configures a [Forwarder].
type ForwarderConfig struct {
	Source DeliverySource
	// Target is the base URL of `factory serve`. It must be a loopback address.
	Target string
	// Secret is the webhook secret the receiver is configured with. It is never logged.
	Secret []byte
	HTTP   *http.Client
	// Since: deliveries before it are not forwarded.
	Since time.Time
	// InstallationID and RepositoryID are the only ones forwarded. A delivery with no repository is judged on the
	// installation alone.
	InstallationID int64
	RepositoryID   int64
	// StatePath keeps the last ID and the forwarded GUIDs. Empty keeps them in memory only.
	StatePath string
	Logger    *slog.Logger
	// Sleep waits for d or until ctx is done. It is injected so Run is testable without sleeping.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Forwarder re-signs the App's webhook deliveries with the receiver's secret and posts them to a local receiver. The
// App's webhook URL is a placeholder, so the deliveries are pulled from the App API.
type Forwarder struct {
	cfg    ForwarderConfig
	url    string
	lastID int64
	guids  []string
}

type forwarderState struct {
	LastID int64    `json:"last_id"`
	GUIDs  []string `json:"guids"`
}

// NewForwarder checks the configuration and loads the saved state.
func NewForwarder(cfg ForwarderConfig) (*Forwarder, error) {
	switch {
	case cfg.Source == nil:
		return nil, errors.New("dogfood: nil delivery source")
	case len(cfg.Secret) == 0:
		return nil, errors.New("dogfood: empty webhook secret")
	case cfg.Logger == nil:
		return nil, errors.New("dogfood: nil logger")
	case cfg.Sleep == nil:
		return nil, errors.New("dogfood: nil sleep")
	}
	u, err := url.Parse(cfg.Target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("dogfood: the target %q is not an http or https URL", cfg.Target)
	}
	if ip, perr := netip.ParseAddr(u.Hostname()); perr != nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("dogfood: the target host %q is not a loopback IP: deliveries carry repository events and are signed with the webhook secret", u.Hostname())
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	f := &Forwarder{cfg: cfg, url: strings.TrimSuffix(cfg.Target, "/") + WebhookPath}
	if cfg.StatePath != "" {
		data, rerr := os.ReadFile(cfg.StatePath)
		switch {
		case errors.Is(rerr, os.ErrNotExist):
		case rerr != nil:
			return nil, fmt.Errorf("read forwarder state: %w", rerr)
		default:
			var s forwarderState
			if err = json.Unmarshal(data, &s); err != nil {
				return nil, fmt.Errorf("parse forwarder state: %w", err)
			}
			f.lastID, f.guids = s.LastID, s.GUIDs
		}
	}
	return f, nil
}

// Sign is the X-Hub-Signature-256 value of body.
func Sign(secret, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// Poll forwards the new deliveries in ascending ID order and returns how many reached the receiver. A delivery that
// was skipped or that the receiver answered with a 2xx, 409 or other 4xx counts as done; any 4xx other than 409 is
// also logged at warn. A 401, 403 or 404 returns [ErrForwardRejected] and the delivery is not remembered, since
// 404 means the receiver is not the factory (a wrong address). A 5xx or a transport error stops the pass with an error and is retried by the next one.
func (f *Forwarder) Poll(ctx context.Context) (int, error) {
	list, err := f.cfg.Source.Deliveries(ctx, f.lastID)
	if err != nil {
		return 0, fmt.Errorf("list deliveries: %w", err)
	}
	slices.SortFunc(list, func(a, b DeliverySummary) int { return int(a.ID - b.ID) })
	sent := 0
	for _, d := range list {
		if d.ID <= f.lastID {
			continue
		}
		if reason := f.skip(d); reason != "" {
			f.cfg.Logger.DebugContext(ctx, "delivery_skipped", "delivery_id", d.ID, "reason", reason)
			if err = f.done(d); err != nil {
				return sent, err
			}
			continue
		}
		full, derr := f.cfg.Source.Delivery(ctx, d.ID)
		if derr != nil {
			return sent, derr
		}
		var body bytes.Buffer
		if cerr := json.Compact(&body, full.Request.Payload); cerr != nil {
			f.cfg.Logger.WarnContext(ctx, "delivery_payload_unusable", "delivery_id", d.ID)
			if err = f.done(d); err != nil {
				return sent, err
			}
			continue
		}
		status, perr := f.post(ctx, full, body.Bytes())
		switch {
		case perr != nil:
			return sent, perr
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			return sent, fmt.Errorf("delivery %d answered %d: %w", d.ID, status, ErrForwardRejected)
		case status == http.StatusNotFound:
			return sent, fmt.Errorf("delivery %d answered 404: %w", d.ID, ErrForwardRejected)
		case status >= 500:
			return sent, fmt.Errorf("delivery %d: the receiver answered %d, retrying on the next pass", d.ID, status)
		}
		if status >= 400 && status < 500 && status != http.StatusConflict {
			// The receiver refused this one delivery; retrying the same bytes cannot help, so it is remembered and skipped.
			f.cfg.Logger.WarnContext(ctx, "delivery_refused", "delivery_id", d.ID, "status", status)
		}
		f.cfg.Logger.InfoContext(ctx, "delivery_forwarded", "delivery_id", d.ID, "event", d.Event, "status", status)
		f.cfg.Logger.DebugContext(ctx, "delivery_payload", "delivery_id", d.ID, "payload", body.String())
		sent++
		if err = f.done(d); err != nil {
			return sent, err
		}
	}
	return sent, nil
}

func (f *Forwarder) skip(d DeliverySummary) string {
	switch {
	case d.DeliveredAt.Before(f.cfg.Since):
		return "before-since"
	case slices.Contains(f.guids, d.GUID):
		return "already-forwarded"
	case d.InstallationID == nil || *d.InstallationID != f.cfg.InstallationID:
		return "foreign-installation"
	case d.RepositoryID != nil && *d.RepositoryID != f.cfg.RepositoryID:
		return "foreign-repository"
	}
	return ""
}

// done remembers the delivery and saves the state.
func (f *Forwarder) done(d DeliverySummary) error {
	f.lastID = max(f.lastID, d.ID)
	if d.GUID != "" && !slices.Contains(f.guids, d.GUID) {
		f.guids = append(f.guids, d.GUID)
		if over := len(f.guids) - maxRememberedGUIDs; over > 0 {
			f.guids = f.guids[over:]
		}
	}
	if f.cfg.StatePath == "" {
		return nil
	}
	data, err := json.Marshal(forwarderState{LastID: f.lastID, GUIDs: f.guids})
	if err != nil {
		return fmt.Errorf("encode forwarder state: %w", err)
	}
	if err = os.MkdirAll(filepath.Dir(f.cfg.StatePath), 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err = writeFileAtomic(f.cfg.StatePath, data, ".forwarder-*"); err != nil {
		return fmt.Errorf("write forwarder state: %w", err)
	}
	return nil
}

// post sends the delivery. The body is the compacted payload, never re-marshaled: the receiver keys its receipts by
// the digest of the body bytes.
func (f *Forwarder) post(ctx context.Context, d Delivery, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.url, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", d.Event)
	req.Header.Set("X-GitHub-Delivery", d.GUID)
	req.Header.Set("X-Hub-Signature-256", Sign(f.cfg.Secret, body))
	resp, err := f.cfg.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("post delivery %d: %w", d.ID, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, nil
}

// Run polls every interval until ctx is done or the receiver rejects a delivery. Other errors are logged and the
// next pass retries them.
func (f *Forwarder) Run(ctx context.Context, every time.Duration) error {
	for {
		_, err := f.Poll(ctx)
		switch {
		case errors.Is(err, ErrForwardRejected):
			return err
		case ctx.Err() != nil:
			return nil
		case err != nil:
			f.cfg.Logger.WarnContext(ctx, "forward_pass_failed", "error", err.Error())
		}
		if err = f.cfg.Sleep(ctx, every); err != nil {
			return nil
		}
	}
}
