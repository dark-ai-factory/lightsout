// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github

import "net/http"

// SetOnWait sets the hook that tests use to learn that a caller is waiting on another caller's token refresh.
func SetOnWait(cfg *TokenConfig, fn func()) { cfg.onWait = fn }

// GetOnlyTransport exposes the auditor's transport to tests.
func GetOnlyTransport(inner http.RoundTripper) http.RoundTripper { return getOnly{inner: inner} }

// AuditorHTTPClient exposes the HTTP client the auditor's API client sends through, so tests can try a write.
func AuditorHTTPClient(a *RulesAuditor) *http.Client { return a.admin.http }

// The queue writer's documents and transport, for tests that try to send something else through it.
const (
	EnqueueMutation = enqueueMutation
	DequeueMutation = dequeueMutation
)

// MutationOnlyTransport exposes the queue writer's transport to tests.
func MutationOnlyTransport(inner http.RoundTripper, path string) http.RoundTripper {
	return mutationOnly{inner: inner, path: path}
}

// LabelsOnlyTransport exposes the label writer's transport to tests.
func LabelsOnlyTransport(inner http.RoundTripper, basePath, prefix string) http.RoundTripper {
	return newLabelsOnly(inner, basePath, prefix)
}
