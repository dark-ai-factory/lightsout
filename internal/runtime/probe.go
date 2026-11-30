// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// ProbeRequestPrefix starts the runtime request ID of every probe. [Launcher.Start] refuses a request ID with it, so a
// probe can never collide with, or be mistaken for, a change's or issue's session.
const ProbeRequestPrefix = "preflight-probe."

// ErrRevisionMismatch means the install source's current config is not the revision and digest a probe was asked about.
var ErrRevisionMismatch = errors.New("runtime: install revision is not the one requested")

// ProbeRequest asks for a preflight probe of one role (RUN-9).
type ProbeRequest struct {
	// RequestID identifies the probe to the runtime, like [StartRequest.RequestID]. The runtime sees it as
	// [ProbeRequestPrefix] plus RequestID, which must fit the request ID pattern.
	RequestID string
	// Role is the install role to probe.
	Role string
	// InstallRevision is the revision the caller verified. The probe runs only if it is the active one.
	InstallRevision string
	// InstallDigest is the digest of the install config the caller verified. It is required: the revision is only a
	// claim of the operator, and the digest binds the bytes. The probe runs only if it is the active config's.
	InstallDigest string
}

// ProbeResult is what a probe observed. The Launcher has validated the sandbox class, the image and the identity
// shapes, but the caller compares the rest with what it expects.
type ProbeResult struct {
	Session         SessionID
	Principal       string
	Isolation       Isolation
	RuntimeRevision string
	// InstallRevision and TupleDigest are the revision of the config the probe ran under and the tuple digest of the
	// role it admitted.
	InstallRevision string
	TupleDigest     string
}

// Probe launches a throwaway session of the role through the same admitted, sandboxed, audited path as [Launcher.Start]
// and stops it at once (RUN-9). It proves the whole launch path works on this cluster before the factory depends on it.
// The probe carries a bundle too: [harness.ProbeTask], a fixed inert task, rendered for the admitted profile and handed
// to the runtime through the same delivery path as any session's, so a runtime that cannot deliver a harness bundle
// fails the probe, not the first real session (SEC-9).
//
// The probe runs only against the active install: if the install source's current config has not req.InstallRevision
// and req.InstallDigest, it returns [ErrRevisionMismatch] before any admission or runtime call. Its audit entries carry
// the installation as subject (no change or issue exists yet) and the stop reason "preflight-probe". It never returns
// the [Session]: nothing can use a probe session. If the stop fails, the result is still returned, joined with the error,
// so the caller can name the session that may still run.
func (l *Launcher) Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error) {
	switch {
	case req.RequestID == "" || !requestIDPattern.MatchString(ProbeRequestPrefix+req.RequestID):
		return ProbeResult{}, fmt.Errorf("probe session: %w: request id %s", ErrInvalidRequest, yamlsafe.Quote(req.RequestID))
	case !rolePattern.MatchString(req.Role):
		return ProbeResult{}, fmt.Errorf("probe session: %w: role %s", ErrInvalidRequest, yamlsafe.Quote(req.Role))
	case req.InstallRevision == "":
		return ProbeResult{}, fmt.Errorf("probe session: %w: empty install revision", ErrInvalidRequest)
	case req.InstallDigest == "":
		return ProbeResult{}, fmt.Errorf("probe session: %w: empty install digest", ErrInvalidRequest)
	}
	if l.cfg.Harness == (harness.Sandbox{}) {
		return ProbeResult{}, fmt.Errorf("probe session: %w: no harness sandbox is configured", ErrInvalidRequest)
	}
	cfg, err := l.current(ctx)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("probe session: %w", err)
	}
	if cfg.Revision() != req.InstallRevision {
		return ProbeResult{}, fmt.Errorf("probe session: %w: the active revision is %s, not %s", ErrRevisionMismatch,
			yamlsafe.Quote(cfg.Revision()), yamlsafe.Quote(req.InstallRevision))
	}
	if cfg.Digest() != req.InstallDigest {
		return ProbeResult{}, fmt.Errorf("probe session: %w: the active install config has digest %s, not %s", ErrRevisionMismatch,
			yamlsafe.Quote(cfg.Digest()), yamlsafe.Quote(req.InstallDigest))
	}
	subject := audit.Subject{Kind: audit.SubjectInstall, ID: cfg.Installation().ID}
	if err = validateInstallSubject(subject); err != nil {
		return ProbeResult{}, fmt.Errorf("probe session: %w", err)
	}
	sess, profile, err := l.launch(ctx, cfg, subject, ProbeRequestPrefix+req.RequestID, req.Role, harness.ProbeTask(), true)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("probe session: %w", err)
	}
	res := ProbeResult{
		Session:         sess.started.ID,
		Principal:       sess.started.Principal,
		Isolation:       sess.started.Isolation,
		RuntimeRevision: sess.started.RuntimeRevision,
		InstallRevision: cfg.Revision(),
		TupleDigest:     profile.TupleDigest(),
	}
	if err = sess.stop(ctx, reasonPreflightProbe); err != nil {
		return res, fmt.Errorf("probe session: %w", err)
	}
	return res, nil
}
