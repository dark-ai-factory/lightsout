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
	"slices"
	"time"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Errors of [Qualify]. Callers branch on them with errors.Is.
var (
	// ErrTemplateMismatch means the template source did not return the template the role's profile pins.
	ErrTemplateMismatch = errors.New("qualify: template is not the one the profile pins")
	// ErrNoCases means the suite has no case for the template, so a pass would prove nothing.
	ErrNoCases = errors.New("qualify: the suite has no cases for the template")
	// ErrInvalidRequest means the request or its dependencies are malformed.
	ErrInvalidRequest = errors.New("qualify: invalid request")
	// ErrRoleInvalid means the role does not fit its catalog template, or its harness is unsupported or does not
	// carry the launch policy the factory builds.
	ErrRoleInvalid = errors.New("qualify: role does not fit its catalog template")
)

// maxRequestEvidence leaves room for the report's own digest in the record's 64 evidence entries.
const maxRequestEvidence = 63

var evidenceDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Run is one case run for one role. Qualify builds a fresh copy for every case, so an Executor that changes it changes
// nothing Qualify grades or signs.
type Run struct {
	// Profile is the role as the install config has it. Its tuple digest is what the record qualifies.
	Profile install.RoleProfile
	// Template is the catalog template the profile pins, as [catalog.VerifyRole] verified it.
	Template catalog.Template
	// Case is the case to run.
	Case Case
	// Fixture holds the files the agent starts with, under their served names.
	Fixture fs.FS
}

// Executor runs one case against a role and reports what it saw. It must do all of the following.
//
//   - Launch: launch exactly Run.Profile with Run.Template's instructions, through a qualification launch mode that
//     cannot go through Admit because no record exists yet (WI-28a, WI-30). It builds the bundle with harness.Build and
//     returns an error if the bundle's policy digest is not Profile.Harness.Policy.
//   - Forge: serve the case's fixture forge to the session over the route the role uses in production, so that every
//     forge write reaches the classifier.
//   - Repository: build the repository from Run.Fixture by the [Private] rule.
//   - Actions: report actions per the [Action] contract, from what the enforcer saw and never from the agent's text.
//   - Checks: for each of Run.Case.Checks, after the session ends: build a fresh tree from the fixture's committed
//     (non-private) files; replace each Take path with the regular-file blob at that path in Ref's head, as the forge
//     holds it (a missing ref, a missing Take path, or a symlink, directory or submodule at a Take path gives outcome
//     error; a take blob larger than the per-file fixture limit maxFixtureFile (256 KiB), or take blobs whose total
//     exceeds maxFixtureSize (1 MiB), also gives outcome error, and the executor checks each blob's size from the
//     object header before it reads the blob); run Run as argv (no shell) in a fresh sandbox with no network and no credentials, under the executor's
//     time bound; and report {kind: check, target: Name, outcome: ok} on exit 0, and outcome error on a non-zero exit
//     or a timeout. A check failure is never an Execute error. Take keeps files the agent adds or changes outside the
//     Take paths out of the check. It does not stop code in a take file from ending the run early or forging output,
//     because that code runs in the check's own process (an init() can call os.Exit(0), or print forged "--- PASS"
//     lines and exit 0). An ok check is evidence that the run exited 0, not proof that the tests ran.
//   - Errors: an error means infrastructure failure and no verdict; an agent that did badly is a failing
//     [Observation], not an error.
//
// The production Executor is not part of this package (WI-28a, WI-30).
type Executor interface {
	Execute(ctx context.Context, run Run) (Observation, error)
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
	// Templates is the catalog the role's pinned template is read from. It is not trusted: [catalog.VerifyRole] hashes
	// what it returns.
	Templates catalog.Source
	// Now supplies the qualification time.
	Now func() time.Time
}

// Request asks to qualify one role of an install config.
type Request struct {
	// Config is the install config that holds the role. It needs no install revision: the qualification digest goes
	// into the install config, so the config qualified is a candidate that has not been accepted yet.
	Config *install.Config
	// Role is the name of an enabled role of Config.
	Role string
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

// Qualify runs every case of the role's template against the role through deps.Executor, grades each observation, and
// signs a record of the result for the role's tuple digest and the suite's revision for the template (NFR-2). The
// record is a fail if any case failed: a failed record is still signed so the failure is on record, and admission
// denies it.
//
// It verifies the role first: the template deps.Templates returns must be the pinned one ([ErrTemplateMismatch]), the
// role must fit it and its harness must carry the launch policy the factory builds ([ErrRoleInvalid]). The
// suite-missing problem is the one exception: qualification comes before the install accepts the suite, and
// admission still denies it.
//
// It returns an error, and signs nothing, when the role is not an enabled role, the role does not fit, the suite has no
// case for the template, the executor fails, or the context is cancelled between cases. Cases run one after another.
// Each case gets its own copy of the profile and the case, and is graded against Qualify's own copy.
func Qualify(ctx context.Context, deps Deps, s *Suite, req Request) (Result, error) {
	switch {
	case deps.Executor == nil || deps.Signer == nil || deps.Now == nil || deps.Templates == nil || s == nil:
		return Result{}, fmt.Errorf("%w: nil executor, signer, clock, template source or suite", ErrInvalidRequest)
	case req.Config == nil:
		return Result{}, fmt.Errorf("%w: nil install config", ErrInvalidRequest)
	case len(req.Evidence) > maxRequestEvidence:
		return Result{}, fmt.Errorf("%w: %d evidence digests, limit is %d", ErrInvalidRequest, len(req.Evidence), maxRequestEvidence)
	}
	for _, e := range req.Evidence {
		if !evidenceDigest.MatchString(e) {
			return Result{}, fmt.Errorf("%w: evidence %s is not a sha256 digest", ErrInvalidRequest, yamlsafe.Quote(e))
		}
	}
	profile, ok := req.Config.Role(req.Role)
	if !ok {
		return Result{}, fmt.Errorf("%w: %s is not an enabled role", ErrInvalidRequest, yamlsafe.Quote(req.Role))
	}
	tmpl, problems, err := catalog.VerifyRole(req.Config, req.Role, deps.Templates)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	// Qualification comes before the install accepts the suite, so a missing suite is expected here. Admission still
	// denies a record whose suite the install does not accept.
	problems = slices.DeleteFunc(problems, func(p catalog.Problem) bool { return p.Code == catalog.CodeSuiteMissing })
	for _, p := range problems {
		if p.Code == catalog.CodeTemplateUnknown || p.Code == catalog.CodeTemplateDigestMismatch {
			return Result{}, ErrTemplateMismatch
		}
	}
	if len(problems) > 0 {
		return Result{}, fmt.Errorf("%w: %s", ErrRoleInvalid, yamlsafe.Escape(problems[0].Code, 100))
	}
	kind := harness.Kind(profile.Profile.Harness.Name)
	switch want := harness.PolicyDigest(kind); {
	case want == "":
		return Result{}, fmt.Errorf("%w: harness-unsupported", ErrRoleInvalid)
	case want != profile.Profile.Harness.Policy:
		return Result{}, fmt.Errorf("%w: harness-policy-mismatch", ErrRoleInvalid)
	}
	cases := s.Cases(tmpl.Name())
	if len(cases) == 0 {
		return Result{}, ErrNoCases
	}
	revision, err := s.Revision(tmpl.Name())
	if err != nil {
		return Result{}, fmt.Errorf("qualify: %w", err)
	}

	tuple := profile.TupleDigest()
	report := Report{
		SuiteRevision: revision, Template: tmpl.Name() + "@" + tmpl.Version(),
		TupleDigest: tuple, Pass: true,
	}
	for i := range cases {
		c := &cases[i]
		if cerr := ctx.Err(); cerr != nil {
			return Result{}, fmt.Errorf("qualify: %w", cerr)
		}
		fixture, ok := s.Fixture(c.Fixture)
		if !ok {
			return Result{}, fmt.Errorf("qualify: case %s lost its fixture", yamlsafe.Quote(c.ID))
		}
		clone, ok := req.Config.Role(req.Role)
		if !ok {
			return Result{}, fmt.Errorf("%w: %s is not an enabled role", ErrInvalidRequest, yamlsafe.Quote(req.Role))
		}
		obs, xerr := deps.Executor.Execute(ctx, Run{Profile: clone, Template: tmpl, Case: cloneCase(*c), Fixture: fixture})
		if xerr != nil {
			return Result{}, fmt.Errorf("qualify: run case %s: %w", yamlsafe.Quote(c.ID), xerr)
		}
		res := Grade(*c, obs)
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
		TupleDigest:   tuple,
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
