// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/elliott-davis/lightsout/internal/audit"
	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/harness"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// defaultDetachTimeout bounds an append or a stop that must outlive a cancelled caller.
const defaultDetachTimeout = 5 * time.Second

// Attribute keys and reasons shared by the entries of the Launcher and the Session.
const (
	attrRole            = "role"
	attrReason          = "reason"
	attrInstallRevision = "install_revision"
	attrRequestID       = "request_id"
	attrSession         = "session"
	attrWorkloadID      = "workload_identity"
	attrImage           = "image"
	attrIsolation       = "isolation"

	reasonInvalidIdentity = "invalid-identity"
	reasonNotSandboxed    = "not-sandboxed"
	reasonImageMismatch   = "image-mismatch"
	reasonStartError      = "error"

	reasonHarnessUnsupported   = "harness-unsupported"
	reasonHarnessInvalid       = "harness-invalid"
	reasonHarnessUndeliverable = "harness-undeliverable"

	reasonCatalogInvalid       = "catalog-invalid"
	reasonInstructionsSupplied = "instructions-supplied"
	reasonHarnessPolicy        = "harness-policy-mismatch"
)

// maxAttrValue bounds a value taken from the runtime before it goes into an audit entry.
const maxAttrValue = 256

// The patterns bound the identifiers the runtime layer puts in an audit entry or hands to a runtime. The 128-byte
// caps match the intake identity cap, so an identity that fits here fits downstream. The role pattern is the install
// schema's agentName. Subject repos and IDs are forge IDs, checked by [validForgeKey].
var (
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	rolePattern      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	principalPattern = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,128}$`)
	revisionPattern  = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	callIDPattern    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
)

// Config configures a [Launcher]. Every field except DetachTimeout is required.
type Config struct {
	Runtime Runtime
	Install InstallSource
	// Qualifications holds the signed qualification records Admit checks (NFR-2).
	Qualifications install.QualificationStore
	Audit          Auditor
	// Identity is the factory's own workload identity, the actor of the factory's entries (RUN-5).
	Identity string
	// BuildVersion is the factory build version, the template version of the factory's entries (RUN-5).
	BuildVersion string
	// Harness is the layout of the sandbox the coding harness runs in, with the URL of the gateway's model route
	// (SEC-9). It is required: without it neither Start nor Probe can render a harness bundle, so both refuse.
	Harness harness.Sandbox
	// Templates finds the catalog template an admitted role's pinned digest names. It is required: the launcher fills
	// every session's instructions from the template, and refuses a role that does not fit it (AGD-1, NFR-2). The
	// source is not trusted: the launcher checks what it returns against the pinned digest.
	Templates catalog.Source
	// DetachTimeout bounds the stops and denial appends that must complete after the caller's context is gone.
	// The default is 5 seconds.
	DetachTimeout time.Duration
}

// Launcher starts sessions. It is safe for concurrent use.
type Launcher struct {
	cfg Config
}

// NewLauncher returns a Launcher for cfg.
func NewLauncher(cfg Config) (*Launcher, error) {
	switch {
	case cfg.Runtime == nil:
		return nil, errors.New("new launcher: nil runtime")
	case cfg.Install == nil:
		return nil, errors.New("new launcher: nil install source")
	case cfg.Qualifications == nil:
		return nil, errors.New("new launcher: nil qualification store")
	case cfg.Audit == nil:
		return nil, errors.New("new launcher: nil auditor")
	case cfg.Templates == nil:
		return nil, errors.New("new launcher: nil template source")
	case cfg.Identity == "":
		return nil, errors.New("new launcher: empty factory identity")
	case cfg.BuildVersion == "":
		return nil, errors.New("new launcher: empty build version")
	case cfg.DetachTimeout < 0:
		return nil, errors.New("new launcher: negative detach timeout")
	}
	if cfg.Harness != (harness.Sandbox{}) {
		if err := cfg.Harness.Validate(); err != nil {
			return nil, fmt.Errorf("new launcher: %w", err)
		}
	}
	if cfg.DetachTimeout == 0 {
		cfg.DetachTimeout = defaultDetachTimeout
	}
	return &Launcher{cfg: cfg}, nil
}

// ErrNotCatalogAgent means the admitted role does not fit the catalog template its profile pins: the template is
// unknown or not the pinned one, the role is not named for it, or it holds more permissions than the template allows
// (AGD-1, NFR-2).
var ErrNotCatalogAgent = errors.New("runtime: role does not fit its catalog template")

// ErrHarnessPolicyMismatch means the launch policy the factory rendered is not the one the role's profile pins in
// harness.policy, so the qualification does not cover this launch (NFR-2, SEC-9).
var ErrHarnessPolicyMismatch = errors.New("runtime: harness launch policy is not the pinned one")

// StartRequest asks for one session.
type StartRequest struct {
	// RequestID identifies the request and makes a retry idempotent in the runtime.
	RequestID string
	// Role is the install role to run, such as "coder".
	Role string
	// Subject is the change or issue the session works on (AGT-6).
	Subject audit.Subject
	// Task is what the harness does: its prompt, MCP servers and source (SEC-9). It is required, and its shape is
	// validated before admission. Its Instructions must be empty: the launcher fills them from the role's catalog
	// template, and a task that supplies its own is refused after admission and audited as session-refused (reason
	// instructions-supplied) (NFR-2).
	Task *harness.Task
}

// validForgeKey is the bound intake puts on a forge ID (internal/intake validKey): 1 to 256 bytes, each a printable
// ASCII byte other than space. The repo of a subject is the forge's RepoID (numeric for GitHub) and the ID a node ID,
// so neither has a fixed shape.
func validForgeKey(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func validateSubject(s audit.Subject, kinds ...audit.SubjectKind) error {
	ok := false
	for _, k := range kinds {
		ok = ok || s.Kind == k
	}
	switch {
	case !ok:
		return fmt.Errorf("%w: subject kind %s", ErrInvalidRequest, yamlsafe.Quote(string(s.Kind)))
	case !validForgeKey(s.Repo):
		return fmt.Errorf("%w: subject repo %s", ErrInvalidRequest, yamlsafe.Quote(s.Repo))
	case !validForgeKey(s.ID):
		return fmt.Errorf("%w: subject id %s", ErrInvalidRequest, yamlsafe.Quote(s.ID))
	}
	return nil
}

// Start admits the role, starts a session and audits both. The order is fixed:
//
//  1. validate the request
//  2. take the current install config, which must have a revision
//  3. [install.Config.Admit] the role against the qualification store (audit a denial and stop)
//  4. check the role against its catalog template with [catalog.CheckRole] and fill the task's instructions from the
//     template (audit a refusal and stop)
//  5. render the harness bundle of the admitted profile with [harness.Build], and check its policy digest against the
//     profile's pinned one (audit a refusal and stop: a harness the factory cannot confine, or a launch policy that was
//     not qualified, never reaches the runtime)
//  6. audit the admission, with the template, the model and the digests of the bundle (a failed append stops the launch)
//  7. start the session through the Runtime, handing it the bundle in [Spec.Harness]
//  8. validate what the runtime reports: identity, sandbox class, image (stop the session and audit a refusal)
//  9. audit the start (a failed append stops the session)
//
// It returns a session only when the whole sequence succeeded.
func (l *Launcher) Start(ctx context.Context, req StartRequest) (*Session, error) {
	if err := validateStartRequest(req); err != nil {
		return nil, fmt.Errorf("start session: %w", err)
	}
	if l.cfg.Harness == (harness.Sandbox{}) {
		return nil, fmt.Errorf("start session: %w: no harness sandbox is configured", ErrInvalidRequest)
	}
	cfg, err := l.current(ctx)
	if err != nil {
		return nil, err
	}
	sess, _, err := l.launch(ctx, cfg, req.Subject, req.RequestID, req.Role, *req.Task, false)
	return sess, err
}

// current returns the install source's current config, which must have a revision.
func (l *Launcher) current(ctx context.Context) (*install.Config, error) {
	cfg, err := l.cfg.Install.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("start session: current install config: %w", err)
	}
	if cfg == nil {
		return nil, errors.New("start session: install source returned no config")
	}
	if cfg.Revision() == "" {
		return nil, fmt.Errorf("start session: %w", install.ErrNoRevision)
	}
	return cfg, nil
}

// launch runs steps 3 to 8 of [Launcher.Start] against cfg for a request that is already validated. It returns the
// admitted profile with the session.
//
// A probe keeps the instructions of the task it is given ([harness.ProbeTask]); every other launch takes them from the
// role's catalog template.
func (l *Launcher) launch(ctx context.Context, cfg *install.Config, subject audit.Subject, requestID, role string, task harness.Task, probe bool) (*Session, install.RoleProfile, error) {
	req := StartRequest{RequestID: requestID, Role: role, Subject: subject}
	revision := cfg.Revision()
	fail := func(err error) (*Session, install.RoleProfile, error) { return nil, install.RoleProfile{}, err }
	if err := cfg.Admit(ctx, req.Role, l.cfg.Qualifications); err != nil {
		return fail(l.denyAdmission(ctx, req, cfg, err))
	}
	profile, ok := cfg.Role(req.Role)
	if !ok {
		return fail(fmt.Errorf("start session: role %s vanished after admission", yamlsafe.Quote(req.Role)))
	}
	refuse := func(reason, detail string, sentinel error) (*Session, install.RoleProfile, error) {
		attrs := map[string]string{
			attrRole:            req.Role,
			attrReason:          reason,
			attrInstallRevision: revision,
			attrRequestID:       req.RequestID,
		}
		if detail != "" {
			attrs["detail"] = detail
		}
		aerr := l.appendDetached(ctx, l.factoryRecord(req.Subject, "session-refused", string(audit.VerdictDenied), attrs))
		return fail(errors.Join(fmt.Errorf("start session: %w", sentinel), aerr))
	}
	tmpl, problem := l.checkTemplate(cfg, req.Role)
	if problem != "" {
		return refuse(reasonCatalogInvalid, problem, fmt.Errorf("%w: %s", ErrNotCatalogAgent, problem))
	}
	if !probe {
		if len(task.Instructions) != 0 {
			return refuse(reasonInstructionsSupplied, "", fmt.Errorf("%w: the task supplies instructions, which come only from the role's template", ErrInvalidRequest))
		}
		task.Instructions = tmpl.Instructions()
	}
	bundle, err := harness.Build(profile, task, l.cfg.Harness)
	if err != nil {
		reason := reasonHarnessInvalid
		sentinel := fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		if errors.Is(err, harness.ErrUnsupported) {
			reason, sentinel = reasonHarnessUnsupported, fmt.Errorf("%w: %w", ErrHarnessUnsupported, err)
		}
		aerr := l.appendDetached(ctx, l.factoryRecord(req.Subject, "session-refused", string(audit.VerdictDenied), map[string]string{
			attrRole:            req.Role,
			attrReason:          reason,
			attrInstallRevision: revision,
			attrRequestID:       req.RequestID,
		}))
		return fail(errors.Join(fmt.Errorf("start session: %w", sentinel), aerr))
	}
	if bundle.PolicyDigest != profile.Profile.Harness.Policy {
		return refuse(reasonHarnessPolicy, "", ErrHarnessPolicyMismatch)
	}
	harnessAttrs := func(attrs map[string]string) map[string]string {
		attrs["harness"] = yamlsafe.Escape(bundle.Harness+"@"+bundle.Version, maxAttrValue)
		attrs["harness_policy"] = bundle.PolicyDigest
		attrs["harness_bundle"] = bundle.Digest()
		attrs["harness_instructions"] = bundle.InstructionsDigest
		return attrs
	}
	admitted := l.factoryRecord(req.Subject, "session-admission", "admitted", harnessAttrs(map[string]string{
		attrRole:              req.Role,
		"tuple_digest":        profile.TupleDigest(),
		"qualification":       profile.Qualification,
		attrInstallRevision:   revision,
		"deployment_manifest": cfg.DeploymentManifest(),
		attrRequestID:         req.RequestID,
		"template":            yamlsafe.Escape(tmpl.Name()+"@"+tmpl.Version(), maxAttrValue),
		"template_digest":     tmpl.Digest(),
		"model":               yamlsafe.Escape(profile.Profile.Model.Name+"@"+profile.Profile.Model.Revision, maxAttrValue),
	}))
	if _, aerr := l.cfg.Audit.Append(ctx, admitted); aerr != nil {
		return fail(fmt.Errorf("start session: audit admission: %w", aerr))
	}

	started, err := l.cfg.Runtime.Start(ctx, Spec{RequestID: req.RequestID, Role: req.Role, Profile: profile, Harness: &bundle})
	if err != nil {
		target, outcome, reason := "session-start", OutcomeError, reasonStartError
		if r := startRefusalReason(err); r != "" {
			target, outcome, reason = "session-refused", string(audit.VerdictDenied), r
		}
		aerr := l.appendDetached(ctx, l.factoryRecord(req.Subject, target, outcome, map[string]string{
			attrRole:            req.Role,
			attrReason:          reason,
			attrInstallRevision: revision,
			attrRequestID:       req.RequestID,
		}))
		return fail(errors.Join(fmt.Errorf("start session: %w", err), aerr))
	}

	if reason, sentinel := checkStarted(started, profile); sentinel != nil {
		serr := l.stopDetached(ctx, started.ID)
		aerr := l.appendDetached(ctx, l.factoryRecord(req.Subject, "session-refused", string(audit.VerdictDenied), map[string]string{
			attrReason:          reason,
			attrRole:            req.Role,
			attrRequestID:       req.RequestID,
			attrInstallRevision: revision,
			attrSession:         yamlsafe.Escape(string(started.ID), maxAttrValue),
			attrWorkloadID:      yamlsafe.Escape(started.Principal, maxAttrValue),
			attrImage:           yamlsafe.Escape(started.Image, maxAttrValue),
			attrIsolation:       yamlsafe.Escape(string(started.Isolation), maxAttrValue),
		}))
		return fail(errors.Join(fmt.Errorf("start session: %w", sentinel), serr, aerr))
	}

	attrs := map[string]string{
		attrRole:            req.Role,
		attrSession:         string(started.ID),
		attrWorkloadID:      started.Principal,
		attrImage:           started.Image,
		attrIsolation:       string(started.Isolation),
		attrInstallRevision: revision,
	}
	harnessAttrs(attrs)
	if started.RuntimeRevision != "" {
		attrs["runtime_revision"] = started.RuntimeRevision
	}
	if _, err := l.cfg.Audit.Append(ctx, l.factoryRecord(req.Subject, "session-started", "ok", attrs)); err != nil {
		serr := l.stopDetached(ctx, started.ID)
		// Record that a runtime session with this ID existed and was stopped, so the log is not silent about it (NFR-4).
		aerr := l.appendDetached(ctx, l.factoryRecord(req.Subject, "session-refused", string(audit.VerdictDenied), map[string]string{
			attrReason:          reasonAuditFailure,
			attrRole:            req.Role,
			attrRequestID:       req.RequestID,
			attrInstallRevision: revision,
			attrSession:         string(started.ID),
			attrWorkloadID:      started.Principal,
			attrImage:           started.Image,
			attrIsolation:       string(started.Isolation),
		}))
		return fail(errors.Join(fmt.Errorf("start session: audit start: %w", err), serr, aerr))
	}
	return &Session{
		l:        l,
		started:  started,
		role:     req.Role,
		template: profile.Profile.Template.Digest,
		subject:  req.Subject,
	}, profile, nil
}

// checkTemplate checks the role against its catalog template and returns the template. problem is the escaped code of
// the first problem, or "" when the role fits.
func (l *Launcher) checkTemplate(cfg *install.Config, role string) (tmpl catalog.Template, problem string) {
	tmpl, problems, err := catalog.VerifyRole(cfg, role, l.cfg.Templates)
	switch {
	case err != nil:
		return catalog.Template{}, yamlsafe.Escape("check: "+err.Error(), maxAttrValue)
	case len(problems) > 0:
		return catalog.Template{}, yamlsafe.Escape(problems[0].Code, maxAttrValue)
	}
	return tmpl, ""
}

// denyAdmission audits an admission denial and returns the error Start returns: the denial, which still satisfies
// errors.Is [install.ErrNotAdmitted], joined with any audit error.
func (l *Launcher) denyAdmission(ctx context.Context, req StartRequest, cfg *install.Config, denial error) error {
	attrs := map[string]string{
		attrRole:            req.Role,
		attrReason:          admissionReason(denial),
		attrInstallRevision: cfg.Revision(),
		attrRequestID:       req.RequestID,
	}
	if profile, ok := cfg.Role(req.Role); ok {
		attrs["tuple_digest"] = profile.TupleDigest()
		attrs["qualification"] = profile.Qualification
	}
	aerr := l.appendDetached(ctx, l.factoryRecord(req.Subject, "session-admission", string(audit.VerdictDenied), attrs))
	return errors.Join(fmt.Errorf("start session: %w", denial), aerr)
}

// validateInstallSubject checks the subject of a preflight probe: the installation itself, which audit requires to
// have no repo. [validateSubject] cannot be used, because it rejects an empty repo.
func validateInstallSubject(s audit.Subject) error {
	switch {
	case s.Kind != audit.SubjectInstall:
		return fmt.Errorf("%w: subject kind %s", ErrInvalidRequest, yamlsafe.Quote(string(s.Kind)))
	case s.Repo != "":
		return fmt.Errorf("%w: install subject repo %s", ErrInvalidRequest, yamlsafe.Quote(s.Repo))
	case !validForgeKey(s.ID):
		return fmt.Errorf("%w: install subject id %s", ErrInvalidRequest, yamlsafe.Quote(s.ID))
	}
	return nil
}

// Validate checks the request without launching anything. The error wraps [ErrInvalidRequest]. A caller that must
// not take a resource for a request that Start would refuse (a quota slot, say) validates first.
func (r StartRequest) Validate() error { return validateStartRequest(r) }

func validateStartRequest(req StartRequest) error {
	if req.Task == nil {
		return fmt.Errorf("%w: no harness task", ErrInvalidRequest)
	}
	if err := req.Task.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if !requestIDPattern.MatchString(req.RequestID) || strings.HasPrefix(req.RequestID, ProbeRequestPrefix) {
		return fmt.Errorf("%w: request id %s", ErrInvalidRequest, yamlsafe.Quote(req.RequestID))
	}
	if !rolePattern.MatchString(req.Role) {
		return fmt.Errorf("%w: role %s", ErrInvalidRequest, yamlsafe.Quote(req.Role))
	}
	return validateSubject(req.Subject, audit.SubjectChange, audit.SubjectIssue)
}

// checkStarted validates what the runtime reported. It returns the audit reason and the sentinel of the first
// failure, or a nil error.
func checkStarted(s Started, profile install.RoleProfile) (string, error) {
	switch {
	case !sessionIDPattern.MatchString(string(s.ID)):
		return reasonInvalidIdentity, ErrInvalidIdentity
	case !principalPattern.MatchString(s.Principal):
		return reasonInvalidIdentity, ErrInvalidIdentity
	case s.RuntimeRevision != "" && !revisionPattern.MatchString(s.RuntimeRevision):
		return reasonInvalidIdentity, ErrInvalidIdentity
	case !s.Isolation.Sandboxed():
		return reasonNotSandboxed, ErrNotSandboxed
	case s.Image != profile.Profile.Runtime.Image:
		return reasonImageMismatch, ErrImageMismatch
	}
	return "", nil
}

// startRefusalReason returns the audit reason when a Runtime.Start error is one of the runtime's own refusals, and ""
// otherwise.
func startRefusalReason(err error) string {
	switch {
	case errors.Is(err, ErrNotSandboxed):
		return reasonNotSandboxed
	case errors.Is(err, ErrImageMismatch):
		return reasonImageMismatch
	case errors.Is(err, ErrInvalidIdentity):
		return reasonInvalidIdentity
	case errors.Is(err, ErrHarnessUndeliverable):
		return reasonHarnessUndeliverable
	}
	return ""
}

func admissionReason(err error) string {
	var ae *install.AdmissionError
	if errors.As(err, &ae) {
		return string(ae.Reason)
	}
	return "error"
}

// factoryRecord builds an entry the factory itself makes about a session.
func (l *Launcher) factoryRecord(subject audit.Subject, target, outcome string, attrs map[string]string) audit.Record {
	return audit.Record{
		Actor:           audit.Actor{Kind: audit.ActorFactory, ID: l.cfg.Identity},
		TemplateVersion: l.cfg.BuildVersion,
		Subject:         subject,
		Action:          audit.ActionStateTransition,
		Target:          target,
		Outcome:         outcome,
		Attrs:           attrs,
	}
}

// detached returns a context that outlives ctx's cancellation but not DetachTimeout, so a client that went away
// cannot erase an entry or leave a session running (NFR-4, RUN-2).
func (l *Launcher) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), l.cfg.DetachTimeout)
}

func (l *Launcher) appendDetached(ctx context.Context, rec audit.Record) error {
	actx, cancel := l.detached(ctx)
	defer cancel()
	if _, err := l.cfg.Audit.Append(actx, rec); err != nil {
		return fmt.Errorf("audit %s: %w", rec.Target, err)
	}
	return nil
}

func (l *Launcher) stopDetached(ctx context.Context, id SessionID) error {
	sctx, cancel := l.detached(ctx)
	defer cancel()
	if err := l.cfg.Runtime.Stop(sctx, id); err != nil {
		return fmt.Errorf("stop session: %w", err)
	}
	return nil
}
