// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge"
)

const (
	// maxLabelBody caps the request body the label transport inspects.
	maxLabelBody = 4 << 10
	// maxLabelsPerAdd is how many labels one add may carry.
	maxLabelsPerAdd = 10
)

// ErrLabelWriterScope is returned, before anything is sent, when a request that is not a verify label add or removal
// reaches the label writer's transport (SEC-3).
var ErrLabelWriterScope = errors.New("github: the label writer sends only verify label additions and removals")

// LabelWriterConfig configures a [LabelWriter]. Tokens must mint the label token (see [LabelPermissions]).
type LabelWriterConfig struct {
	BaseURL string
	// Tokens must mint the label token. It is used only for the label routes the transport allows.
	Tokens TokenProvider
	// Reader is the factory's read client. It does the read-back after a 404, so the label token never reads. It is
	// required.
	Reader     *Client
	HTTPClient *http.Client
	Clock      func() time.Time
	Logger     *slog.Logger
	// Factory names the factory's own identity. BotID is required.
	Factory Factory
	// Prefix is what every label the writer touches starts with. It is required.
	Prefix string
}

// LabelWriter adds and removes the verify labels of pull requests. It holds the token with pull_requests:write
// ([LabelPermissions]), so its transport refuses every request but a label add or removal whose labels start with the
// prefix: that grant never reaches the general write client (SEC-3).
type LabelWriter struct {
	write  *Client
	reader *Client
}

// NewLabelWriter builds the label writer.
func NewLabelWriter(cfg LabelWriterConfig) (*LabelWriter, error) {
	switch {
	case cfg.Tokens == nil:
		return nil, errors.New("github: the label writer needs a TokenProvider")
	case cfg.Reader == nil:
		return nil, errors.New("github: the label writer needs a Reader")
	case cfg.Prefix == "":
		return nil, errors.New("github: the label writer needs a label prefix")
	case !numeric.MatchString(cfg.Factory.BotID):
		return nil, errors.New("github: the label writer needs the factory's numeric BotID")
	}
	base, err := parseBase(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	only := newLabelsOnly(nil, base.Path, cfg.Prefix)
	hc := &http.Client{}
	if cfg.HTTPClient != nil {
		hc.Timeout, hc.Jar = cfg.HTTPClient.Timeout, cfg.HTTPClient.Jar
		only.inner = cfg.HTTPClient.Transport
	}
	hc.Transport = only
	c, err := New(Config{BaseURL: cfg.BaseURL, HTTPClient: hc, Tokens: cfg.Tokens, Clock: cfg.Clock, Logger: cfg.Logger, Factory: cfg.Factory})
	if err != nil {
		return nil, fmt.Errorf("build label writer: %w", err)
	}
	return &LabelWriter{write: c, reader: cfg.Reader}, nil
}

// AddLabels adds labels to a pull request through the label token.
func (w *LabelWriter) AddLabels(ctx context.Context, repo forge.RepoID, number int, labels ...string) error {
	return w.write.AddLabels(ctx, repo, number, labels...)
}

// RemoveLabel removes one label through the label token. A 404 is read back through the Reader, never the label token.
func (w *LabelWriter) RemoveLabel(ctx context.Context, repo forge.RepoID, number int, label string) error {
	return removeLabel(ctx, w.write, w.reader, repo, number, label)
}

// labelsOnly is a transport that sends verify label additions and removals and nothing else. It guards against a
// mistake in this package's code, not against a compromised process: the token is still in the process.
type labelsOnly struct {
	inner    http.RoundTripper
	basePath string // the API root's path, with a trailing slash
	prefix   string
	add      *regexp.Regexp // the add route, compiled once
	remove   *regexp.Regexp // the removal route, compiled once
}

func newLabelsOnly(inner http.RoundTripper, basePath, prefix string) labelsOnly {
	root := regexp.QuoteMeta(basePath) + `repositories/[1-9][0-9]*/issues/[1-9][0-9]*/labels`
	return labelsOnly{
		inner: inner, basePath: basePath, prefix: prefix,
		add:    regexp.MustCompile(`^` + root + `$`),
		remove: regexp.MustCompile(`^` + root + `/([^/]+)$`),
	}
}

func (l labelsOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	deny := func() (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, ErrLabelWriterScope)
	}
	add, remove := l.add, l.remove
	path := req.URL.EscapedPath()
	if req.URL.RawQuery != "" || req.URL.Fragment != "" {
		return deny()
	}
	out := req
	switch {
	case req.Method == http.MethodPost && add.MatchString(path):
		if req.Body == nil {
			return deny()
		}
		raw, err := io.ReadAll(io.LimitReader(req.Body, maxLabelBody+1))
		_ = req.Body.Close()
		if err != nil || len(raw) > maxLabelBody {
			return deny()
		}
		// What is sent is a fresh encoding of what was checked, never the bytes that were read.
		body, ok := l.canonicalAdd(raw)
		if !ok {
			return deny()
		}
		out = req.Clone(req.Context())
		out.Body = io.NopCloser(bytes.NewReader(body))
		out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		out.ContentLength = int64(len(body))
	case req.Method == http.MethodDelete && remove.MatchString(path):
		if (req.Body != nil && req.Body != http.NoBody) || req.ContentLength > 0 {
			return deny()
		}
		seg := remove.FindStringSubmatch(path)[1]
		label, err := url.PathUnescape(seg)
		if err != nil || !strings.HasPrefix(label, l.prefix) || !validLabel(label) {
			return deny()
		}
	default:
		return deny()
	}
	inner := l.inner
	if inner == nil {
		inner = http.DefaultTransport
	}
	return inner.RoundTrip(out)
}

// canonicalAdd returns the canonical encoding of body when it is exactly {"labels": [...]} with one to ten strings that
// all start with the prefix. A duplicate or unknown key, a trailing value or any other shape is refused.
func (l labelsOnly) canonicalAdd(body []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if !expectDelim(dec, '{') {
		return nil, false
	}
	var labels []string
	seen := map[string]bool{}
	for dec.More() {
		if _, ok := strictKey(dec, seen, "labels"); !ok {
			return nil, false
		}
		if !expectDelim(dec, '[') {
			return nil, false
		}
		labels = []string{}
		for dec.More() {
			tok, err := dec.Token()
			s, isStr := tok.(string)
			if err != nil || !isStr || !strings.HasPrefix(s, l.prefix) || !validLabel(s) {
				return nil, false
			}
			labels = append(labels, s)
		}
		if !expectDelim(dec, ']') {
			return nil, false
		}
	}
	if !expectDelim(dec, '}') {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	if len(labels) < 1 || len(labels) > maxLabelsPerAdd {
		return nil, false
	}
	out, err := json.Marshal(struct {
		Labels []string `json:"labels"`
	}{labels})
	if err != nil {
		return nil, false
	}
	return out, true
}
