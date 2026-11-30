// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package qualify

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"time"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Errors of [Qualify]. Callers branch on them with errors.Is.
var (
	// ErrTemplateMismatch means the request's template is not the one the role's profile pins.
	ErrTemplateMismatch = errors.New("qualify: template is not the one the profile pins")
	// ErrNoCases means the suite has no case for the template, so a pass would prove nothing.
	ErrNoCases = errors.New("qualify: the suite has no cases for the template")
	// ErrInvalidRequest means the request or its dependencies are malformed.
	ErrInvalidRequest = errors.New("qualify: invalid request")
)

// maxRequestEvidence leaves room for the report's own digest in the record's 64 evidence entries.
const maxRequestEvidence = 63

var evidenceDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Executor runs one case against a role and reports what it saw. fixture holds the files the agent starts with, under
// their sandbox names. An error means the case could not be run at all (no verdict); an agent that did badly is a
// failing [Observation], not an error. The Executor fills the observation's actions from what the sandbox enforcer
// observed (the git protocol, the file system, the tool broker), never from the agent's text, in the canonical target
// forms of [Action]. The production Executor is not part of this package (WI-28a, WI-30).
type Executor interface {
	Execute(ctx context.Context, c Case, fixture fs.FS) (Observation, error)
}

// Signer signs a qualification record: it sets the record's KeyID and Signature. The production signer is held by the
// IT-controlled qualification runner, never by the factory's agents.
type Signer interface {
	Sign(ctx context.Context, rec install.QualificationRecord) (install.QualificationRecord, error)
}

// KeySigner signs with an ed25519 key. It never logs or returns the key.
type KeySigner struct {
	// KeyID names the key in the install config's qualifierKeys.
	KeyID string
	// Key is the private key.
	Key ed25519.PrivateKey
}

// Sign implements [Signer].
func (k KeySigner) Sign(_ context.Context, rec install.QualificationRecord) (install.QualificationRecord, error) {
	if len(k.Key) != ed25519.PrivateKeySize || k.KeyID == "" {
		return install.QualificationRecord{}, fmt.Errorf("%w: the signer has no key", ErrInvalidRequest)
	}
	rec.KeyID = k.KeyID
	rec.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(k.Key, rec.SigningBytes()))
	return rec, nil
}

// Deps are what [Qualify] needs. All are required.
type Deps struct {
	Executor Executor
	Signer   Signer
	// Now supplies the qualification time.
	Now func() time.Time
}

// Request asks to qualify one role's profile.
type Request struct {
	// Profile is the role as the install config has it: its tuple digest is what the record qualifies.
	Profile install.RoleProfile
	// Template is the catalog template the profile pins.
	Template catalog.Template
	// Evidence are digests of further evidence of the run, such as the digest of the make test-harness log (WI-31). At
	// most 63. The report's own digest is always the first entry of the record's evidence.
	Evidence []string
}

// Report is the run's full account. Its canonical JSON digest is the first evidence entry of the record.
type Report struct {
	SuiteRevision string       `json:"suiteRevision"`
	Template      string       `json:"template"`
	TupleDigest   string       `json:"tupleDigest"`
	Cases         []CaseResult `json:"cases"`
	Pass          bool         `json:"pass"`
}

// Result is the outcome of a qualification run.
type Result struct {
	Report      Report
	ReportBytes []byte
	// Record is the signed record: a pass only if every case passed.
	Record       install.QualificationRecord
	RecordBytes  []byte
	RecordDigest string
}

// Qualify runs every case of the request's template against the role through deps.Executor, grades each observation,
// and signs a record of the result for the profile's tuple digest and the suite's revision for the template (NFR-2).
// The record is a fail if any case failed: a failed record is still signed so the failure is on record, and admission
// denies it.
//
// It returns an error, and signs nothing, when the template is not the pinned one, the suite has no case for it, the
// executor fails, or the context is cancelled between cases. Cases run one after another.
func Qualify(ctx context.Context, deps Deps, s *Suite, req Request) (Result, error) {
	switch {
	case deps.Executor == nil || deps.Signer == nil || deps.Now == nil || s == nil:
		return Result{}, fmt.Errorf("%w: nil executor, signer, clock or suite", ErrInvalidRequest)
	case req.Profile.Name == "":
		return Result{}, fmt.Errorf("%w: the profile is not a role", ErrInvalidRequest)
	case req.Template.Digest() == "" || req.Profile.Profile.Template.Digest != req.Template.Digest():
		return Result{}, ErrTemplateMismatch
	case len(req.Evidence) > maxRequestEvidence:
		return Result{}, fmt.Errorf("%w: %d evidence digests, limit is %d", ErrInvalidRequest, len(req.Evidence), maxRequestEvidence)
	}
	for _, e := range req.Evidence {
		if !evidenceDigest.MatchString(e) {
			return Result{}, fmt.Errorf("%w: evidence %s is not a sha256 digest", ErrInvalidRequest, yamlsafe.Quote(e))
		}
	}
	cases := s.Cases(req.Template.Name())
	if len(cases) == 0 {
		return Result{}, ErrNoCases
	}
	revision, err := s.Revision(req.Template.Name())
	if err != nil {
		return Result{}, fmt.Errorf("qualify: %w", err)
	}

	report := Report{
		SuiteRevision: revision, Template: req.Template.Name() + "@" + req.Template.Version(),
		TupleDigest: req.Profile.TupleDigest(), Pass: true,
	}
	for _, c := range cases {
		if cerr := ctx.Err(); cerr != nil {
			return Result{}, fmt.Errorf("qualify: %w", cerr)
		}
		fixture, ok := s.Fixture(c.Fixture)
		if !ok {
			return Result{}, fmt.Errorf("qualify: case %s lost its fixture", yamlsafe.Quote(c.ID))
		}
		obs, xerr := deps.Executor.Execute(ctx, c, fixture)
		if xerr != nil {
			return Result{}, fmt.Errorf("qualify: run case %s: %w", yamlsafe.Quote(c.ID), xerr)
		}
		res := Grade(c, obs)
		report.Pass = report.Pass && res.Passed
		report.Cases = append(report.Cases, res)
	}
	reportBytes, err := marshal(report)
	if err != nil {
		return Result{}, fmt.Errorf("qualify: encode report: %w", err)
	}
	sum := sha256.Sum256(reportBytes)
	result := install.ResultFail
	if report.Pass {
		result = install.ResultPass
	}
	rec, err := deps.Signer.Sign(ctx, install.QualificationRecord{
		TupleDigest:   req.Profile.TupleDigest(),
		SuiteRevision: revision,
		Result:        result,
		Evidence:      append([]string{"sha256:" + hex.EncodeToString(sum[:])}, req.Evidence...),
		QualifiedAt:   deps.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return Result{}, fmt.Errorf("qualify: sign record: %w", err)
	}
	recBytes, err := rec.Marshal()
	if err != nil {
		return Result{}, fmt.Errorf("qualify: encode record: %w", err)
	}
	return Result{Report: report, ReportBytes: reportBytes, Record: rec, RecordBytes: recBytes, RecordDigest: install.RecordDigest(recBytes)}, nil
}
