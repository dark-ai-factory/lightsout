// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"bytes"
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
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	fgh "github.com/elliott-davis/lightsout/internal/forge/github"
)

// maxRead caps every read of a GitHub answer.
const maxRead = 25 << 20

// ParseRSAKey parses a PKCS#1 or PKCS#8 PEM private key. An error never contains the key.
func ParseRSAKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("the key file holds no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("the key file is not a PKCS#1 or PKCS#8 RSA private key")
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the key file is not an RSA key")
	}
	return rk, nil
}

// AppJWT signs the JWT an App uses to call /app endpoints: RS256, issued 60 seconds in the past to allow for clock
// drift, valid for 9 minutes, with the App ID as the issuer.
func AppJWT(key *rsa.PrivateKey, appID int64, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": strconv.FormatInt(appID, 10),
	})
	if err != nil {
		return "", fmt.Errorf("encode claims: %w", err)
	}
	signing := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign the App JWT: %w", err)
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// AppInfo is what GET /app says about the App.
type AppInfo struct {
	ID          int64             `json:"id"`
	Slug        string            `json:"slug"`
	Events      []string          `json:"events"`
	Permissions map[string]string `json:"permissions"`
}

// InstallationInfo is what GET /app/installations/{id} says.
type InstallationInfo struct {
	ID                  int64             `json:"id"`
	AppID               int64             `json:"app_id"`
	TargetType          string            `json:"target_type"`
	RepositorySelection string            `json:"repository_selection"`
	Permissions         map[string]string `json:"permissions"`
	Events              []string          `json:"events"`
	SuspendedAt         *string           `json:"suspended_at"`
}

// toForge is the installation as the product's startup check reads it. An active installation has no suspended_at.
func (i InstallationInfo) toForge() fgh.Installation {
	inst := fgh.Installation{
		ID: i.ID, AppID: i.AppID, Permissions: i.Permissions, RepositorySelection: i.RepositorySelection,
		Events: i.Events,
	}
	if i.SuspendedAt != nil {
		inst.SuspendedAt = *i.SuspendedAt
	}
	return inst
}

// AppView is the permissions and events one source (an App's settings or its installation) grants.
type AppView struct {
	Permissions map[string]string `json:"permissions"`
	Events      []string          `json:"events"`
}

func appView(a AppInfo) AppView {
	return AppView{Permissions: a.Permissions, Events: a.Events}
}

func installationView(i InstallationInfo) AppView {
	return AppView{Permissions: i.Permissions, Events: i.Events}
}

// DeliverySummary is one row of the App's webhook delivery list.
type DeliverySummary struct {
	ID             int64     `json:"id"`
	GUID           string    `json:"guid"`
	DeliveredAt    time.Time `json:"delivered_at"`
	Redelivery     bool      `json:"redelivery"`
	StatusCode     int       `json:"status_code"`
	Event          string    `json:"event"`
	Action         string    `json:"action"`
	InstallationID *int64    `json:"installation_id"`
	RepositoryID   *int64    `json:"repository_id"`
}

// Delivery is one delivery with its payload as GitHub sent it.
type Delivery struct {
	DeliverySummary
	Request struct {
		Payload json.RawMessage `json:"payload"`
	} `json:"request"`
}

// DeliverySource is where the forwarder reads deliveries.
type DeliverySource interface {
	// Deliveries returns the summaries with an ID above after, in any order.
	Deliveries(ctx context.Context, after int64) ([]DeliverySummary, error)
	// Delivery returns one delivery with its payload.
	Delivery(ctx context.Context, id int64) (Delivery, error)
}

// AppClient calls the GitHub API as one App. Installation tokens are kept in memory only: they are never logged,
// written or put in a capture.
type AppClient struct {
	AppID   int64
	Key     *rsa.PrivateKey
	BaseURL string // with a trailing slash, such as https://api.github.com/
	HTTP    *http.Client
	Now     func() time.Time

	mu     sync.Mutex
	tokens map[int64]cachedToken
}

type cachedToken struct {
	token   string
	expires time.Time
}

var _ DeliverySource = (*AppClient)(nil)

func (c *AppClient) base() string { return strings.TrimSuffix(c.BaseURL, "/") + "/" }

func (c *AppClient) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// request sends one request with the given Authorization header value and returns the status, headers and body. The
// body is capped at 25 MiB.
func (c *AppClient) request(ctx context.Context, method, rawURL, auth string, body []byte) (int, http.Header, []byte, error) {
	if !strings.HasPrefix(rawURL, c.base()) {
		return 0, nil, nil, fmt.Errorf("refusing to send credentials to %s: not under %s", rawURL, c.base())
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%s %s: %w", method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRead+1))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("read %s: %w", req.URL.Path, err)
	}
	if len(data) > maxRead {
		return 0, nil, nil, fmt.Errorf("the answer to %s is over %d bytes", req.URL.Path, maxRead)
	}
	return resp.StatusCode, resp.Header, data, nil
}

// asApp calls an endpoint with the App's JWT and wants a 2xx.
func (c *AppClient) asApp(ctx context.Context, method, rel string, body []byte) (http.Header, []byte, error) {
	jwt, err := AppJWT(c.Key, c.AppID, c.Now())
	if err != nil {
		return nil, nil, err
	}
	status, h, data, err := c.request(ctx, method, c.base()+rel, "Bearer "+jwt, body)
	if err != nil {
		return nil, nil, err
	}
	if status < 200 || status > 299 {
		return nil, nil, fmt.Errorf("%s %s: status %d", method, rel, status)
	}
	return h, data, nil
}

// App reads GET /app.
func (c *AppClient) App(ctx context.Context) (AppInfo, error) {
	_, data, err := c.asApp(ctx, http.MethodGet, "app", nil)
	if err != nil {
		return AppInfo{}, err
	}
	var a AppInfo
	if err = json.Unmarshal(data, &a); err != nil {
		return AppInfo{}, fmt.Errorf("parse /app: %w", err)
	}
	return a, nil
}

// Installation reads GET /app/installations/{id}.
func (c *AppClient) Installation(ctx context.Context, id int64) (InstallationInfo, error) {
	_, data, err := c.asApp(ctx, http.MethodGet, "app/installations/"+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return InstallationInfo{}, err
	}
	var i InstallationInfo
	if err = json.Unmarshal(data, &i); err != nil {
		return InstallationInfo{}, fmt.Errorf("parse the installation: %w", err)
	}
	return i, nil
}

// InstallationToken mints (or returns the cached, still valid) installation token. The token stays in memory.
func (c *AppClient) InstallationToken(ctx context.Context, installationID int64) (string, error) {
	c.mu.Lock()
	t, ok := c.tokens[installationID]
	c.mu.Unlock()
	if ok && c.Now().Add(time.Minute).Before(t.expires) {
		return t.token, nil
	}
	_, data, err := c.asApp(ctx, http.MethodPost, "app/installations/"+strconv.FormatInt(installationID, 10)+"/access_tokens", []byte(`{}`))
	if err != nil {
		return "", fmt.Errorf("mint an installation token: %w", err)
	}
	var r struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err = json.Unmarshal(data, &r); err != nil || r.Token == "" {
		return "", errors.New("the installation token answer is not usable")
	}
	c.mu.Lock()
	if c.tokens == nil {
		c.tokens = map[int64]cachedToken{}
	}
	c.tokens[installationID] = cachedToken{token: r.Token, expires: r.ExpiresAt}
	c.mu.Unlock()
	return r.Token, nil
}

// GraphQL runs a query with an installation token. It returns the HTTP status and the body, and an error only when the
// call could not be made.
func (c *AppClient) GraphQL(ctx context.Context, installationID int64, query string, vars map[string]any) (int, []byte, error) {
	tok, err := c.InstallationToken(ctx, installationID)
	if err != nil {
		return 0, nil, err
	}
	in, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return 0, nil, fmt.Errorf("encode query: %w", err)
	}
	status, _, data, err := c.request(ctx, http.MethodPost, c.base()+"graphql", "Bearer "+tok, in)
	return status, data, err
}

// Deliveries lists the deliveries newer than after, newest page first, following the Link header's cursor. It stops
// at the first page that holds an ID at or below after.
func (c *AppClient) Deliveries(ctx context.Context, after int64) ([]DeliverySummary, error) {
	var out []DeliverySummary
	next := c.base() + "app/hook/deliveries?per_page=100"
	for pages := 0; next != "" && pages < 100; pages++ {
		jwt, err := AppJWT(c.Key, c.AppID, c.Now())
		if err != nil {
			return nil, err
		}
		status, h, data, err := c.request(ctx, http.MethodGet, next, "Bearer "+jwt, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("list deliveries: status %d", status)
		}
		var page []DeliverySummary
		if err = json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("parse deliveries: %w", err)
		}
		reached := false
		for _, d := range page {
			if d.ID > after {
				out = append(out, d)
			} else {
				reached = true
			}
		}
		if reached {
			break
		}
		next = nextLink(h.Get("Link"))
	}
	return out, nil
}

// Delivery reads one delivery.
func (c *AppClient) Delivery(ctx context.Context, id int64) (Delivery, error) {
	_, data, err := c.asApp(ctx, http.MethodGet, "app/hook/deliveries/"+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return Delivery{}, err
	}
	var d Delivery
	if err = json.Unmarshal(data, &d); err != nil {
		return Delivery{}, fmt.Errorf("parse delivery %d: %w", id, err)
	}
	return d, nil
}

// nextLink is the rel="next" URL of a Link header, or "".
func nextLink(h string) string {
	for _, part := range strings.Split(h, ",") {
		u, params, ok := strings.Cut(strings.TrimSpace(part), ";")
		if !ok || !strings.Contains(params, `rel="next"`) {
			continue
		}
		u = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(u), "<"), ">")
		if _, err := url.Parse(u); err == nil {
			return u
		}
	}
	return ""
}
