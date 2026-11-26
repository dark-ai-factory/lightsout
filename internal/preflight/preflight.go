// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// ErrNotFound is what a [Cluster] returns for an object, group or version the cluster does not have.
var ErrNotFound = errors.New("preflight: not found")

// Cluster is what preflight asks of the Kubernetes cluster. An implementation talks to the API server. Everything it
// returns is untrusted.
type Cluster interface {
	// ServerVersion returns the API server's Kubernetes version.
	ServerVersion(ctx context.Context) (deployment.Version, error)
	// ServedResources returns the resource names the cluster serves for group and version, subresources written
	// "resource/sub", or [ErrNotFound] if it does not serve the group version.
	ServedResources(ctx context.Context, group, version string) ([]string, error)
	// RuntimeClassHandler returns the handler of the RuntimeClass called name, or [ErrNotFound].
	RuntimeClassHandler(ctx context.Context, name string) (string, error)
	// KVMAvailable reports whether the nodes of the worker pool in namespace that run runtimeClassName have /dev/kvm.
	KVMAvailable(ctx context.Context, namespace, pool, runtimeClassName string) (bool, error)
	// IdentityIssuance checks that the cluster issues workload identity tokens in namespace.
	IdentityIssuance(ctx context.Context, namespace string) error
}

// Placements reports where the runtime places a role's sessions. The kagent adapter implements it.
type Placements interface {
	Placement(ctx context.Context, role string) (runtime.Placement, error)
}

// Prober runs one throwaway session of a role. *runtime.Launcher implements it.
type Prober interface {
	Probe(ctx context.Context, req runtime.ProbeRequest) (runtime.ProbeResult, error)
}

// cancelled reports whether err means the caller's ctx is done: err is a context error and ctx has ended. A context
// error while ctx is live is a timeout inside a Cluster or Prober call, such as the probe's own stop deadline, and is a
// failed check, not a cancellation of the run.
func cancelled(ctx context.Context, err error) bool {
	return (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && ctx.Err() != nil
}

// Offline runs the checks that need no cluster: it verifies the install config against the mirror, the deployment
// manifest and the qualification store with [deployment.Verify] and maps every finding to a named check. The Outcome is
// returned for callers that go on to build a bill of materials. An error means the check could not run, such as a
// cancelled context.
func Offline(ctx context.Context, cfg *install.Config, mirror deployment.Mirror, quals install.QualificationStore) (Report, deployment.Outcome, error) {
	b := newBuilder()
	out, err := offline(ctx, b, cfg, mirror, quals)
	if err != nil {
		return Report{}, deployment.Outcome{}, err
	}
	return b.report(), out, nil
}

func offline(ctx context.Context, b *builder, cfg *install.Config, mirror deployment.Mirror, quals install.QualificationStore) (deployment.Outcome, error) {
	out, err := deployment.Verify(ctx, cfg, mirror, quals)
	if err != nil {
		return deployment.Outcome{}, fmt.Errorf("preflight: %w", err)
	}
	if cfg.Revision() == "" {
		b.fail("install-revision", "missing", "the install config has no install revision (RUN-1)")
	} else {
		b.pass("install-revision")
	}

	byField := map[string][]deployment.Problem{}
	for _, p := range out.Problems {
		byField[p.Field] = append(byField[p.Field], p)
	}
	if ps := byField["/deploymentManifest"]; len(ps) > 0 {
		b.fail("deployment-manifest", string(ps[0].Code), ps[0].Message)
	} else {
		b.pass("deployment-manifest")
	}
	if out.Manifest == nil {
		for _, role := range cfg.Roles() {
			b.skip("admission:"+role, "deployment-manifest-unavailable")
		}
		b.skip("mode", "deployment-manifest-unavailable")
		return out, nil
	}

	mapped := map[string]bool{"/deploymentManifest": true, "/mode": true}
	for _, role := range cfg.Roles() {
		field := yamlsafe.Pointer([]string{"roles", role, "qualification"})
		mapped[field] = true
		admissionCheck(b, role, byField[field])
	}
	if ps := byField["/mode"]; len(ps) > 0 {
		b.fail("mode", string(ps[0].Code), ps[0].Message)
	} else {
		b.pass("mode")
	}
	problemChecks(b, out, mapped)
	return out, nil
}

// admissionCheck reports the admission of one role from the problems at its qualification field.
func admissionCheck(b *builder, role string, ps []deployment.Problem) {
	name := "admission:" + role
	if len(ps) == 0 {
		b.pass(name)
		return
	}
	reason := string(ps[0].Code)
	if ps[0].Code == deployment.CodeNotAdmitted {
		reason = ps[0].Item
	}
	b.fail(name, reason, ps[0].Message)
}

// problemChecks maps the pin, completeness and component problems that no earlier check took to named checks, and adds
// a pass for each group that has no problem.
func problemChecks(b *builder, out deployment.Outcome, mapped map[string]bool) {
	pinFailed, incompleteFailed, componentFailed := false, false, false
	comps := out.Manifest.Components()
	for _, p := range out.Problems {
		switch {
		case mapped[p.Field]:
		case p.Code == deployment.CodeUnpinned || p.Code == deployment.CodeMismatch:
			b.fail("pin:"+p.Field, string(p.Code), p.Message)
			pinFailed = true
		case p.Code == deployment.CodeIncomplete:
			b.fail("incomplete:"+p.Item, string(p.Code), p.Message)
			incompleteFailed = true
		case strings.HasPrefix(p.Field, "/components/"):
			componentCheck(b, comps, p)
			componentFailed = true
		default:
			b.fail("verify:"+string(p.Code)+":"+p.Field, string(p.Code), p.Message)
		}
	}
	if !pinFailed {
		b.pass("pins")
	}
	if !incompleteFailed {
		b.pass("completeness")
	}
	if !componentFailed {
		b.pass("components")
	}
}

var blobDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// componentCheck reports a component problem as component:<index> and an image problem as image:<index>, or
// image:<index>/<digest> when it names the image blob it is about, so each missing or tampered blob of one image is its
// own check.
func componentCheck(b *builder, comps []deployment.Component, p deployment.Problem) {
	index := strings.TrimPrefix(p.Field, "/components/")
	// An image problem is image:<index>, or image:<index>/<item> when it names the blob it is about, so each missing,
	// tampered or unreachable blob of one image is its own check, whatever the code. A problem with no item stays a
	// component check.
	isImage := strings.HasPrefix(string(p.Code), "image-")
	if idx, err := strconv.Atoi(index); err == nil && p.Item != "" {
		isImage = isImage || slices.ContainsFunc(comps, func(c deployment.Component) bool { return c.Index == idx && c.Kind == deployment.KindImage })
	}
	name := "component:" + index
	if isImage {
		name = "image:" + index
	}
	if isImage && p.Item != "" {
		item := p.Item
		if !blobDigest.MatchString(item) {
			item, _ = b.names.part(item)
		}
		name += "/" + item
	}
	detail := p.Item
	if idx, err := strconv.Atoi(index); err == nil {
		if i := slices.IndexFunc(comps, func(c deployment.Component) bool { return c.Index == idx }); i >= 0 {
			detail = comps[i].Kind + "/" + comps[i].Name + "/" + comps[i].Version
			if p.Item != "" {
				detail += "/" + p.Item
			}
		}
	}
	b.fail(name, string(p.Code), joinDetail(detail, p.Message))
}

// Input is everything [Run] needs. Every field is required.
type Input struct {
	Install        *install.Config
	Mirror         deployment.Mirror
	Qualifications install.QualificationStore
	Cluster        Cluster
	Placements     Placements
	Prober         Prober
	// RunID names this run in the probes' request IDs: 1 to 47 of letters, digits, . _ : and -. It must be fresh for each
	// run: the runtime sees [runtime.ProbeRequestPrefix] + RunID + "-" + role, and a reused ID may be taken for a retry
	// of the earlier probe's session.
	RunID string
}

// runIDPattern bounds RunID so that ProbeRequestPrefix (16) + RunID + "-" + a role of up to 64 fits the 128-byte request
// ID of the runtime.
var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,47}$`)

func (in Input) validate() error {
	switch {
	case in.Install == nil:
		return errors.New("preflight: nil install config")
	case in.Mirror == nil:
		return errors.New("preflight: nil mirror")
	case in.Qualifications == nil:
		return errors.New("preflight: nil qualification store")
	case in.Cluster == nil:
		return errors.New("preflight: nil cluster")
	case in.Placements == nil:
		return errors.New("preflight: nil placements")
	case in.Prober == nil:
		return errors.New("preflight: nil prober")
	case !runIDPattern.MatchString(in.RunID):
		return fmt.Errorf("preflight: run ID %s must match %s", yamlsafe.Quote(in.RunID), runIDPattern)
	}
	return nil
}

// Run runs every check and returns the report, in this order: the [Offline] checks, the cluster checks, and then a
// session probe of every enabled role. The cluster checks need the deployment manifest and are skipped without it. A
// probe starts a real session, so it runs only if every earlier check passed. Run never stops at the first failure,
// starts no goroutine, and returns ctx's error if the context is cancelled.
//
// The offline checks name a missing, resized or tampered top-level image blob component:<index> (not-in-mirror,
// size-mismatch or digest-mismatch). A malformed blob, the top-level one included, and each missing, tampered or
// malformed child are image:<index>/<digest>.
//
// The cluster checks are, in order: kubernetes-version, one api:<group>/<version>/<resource> per required API,
// and per enabled role placement:<role> and worker-pool:<role>. Per distinct worker pool (namespace and name)
// sandbox-class:<namespace>/<pool> and per distinct class in it sandbox-class:<namespace>/<pool>/<class> (each part
// escaped), then runtime-class:<name>, kvm:<namespace>/<pool>/<name> (each part escaped) and
// identity-issuance:<namespace> for what the placements use.
func Run(ctx context.Context, in Input) (Report, error) {
	if err := in.validate(); err != nil {
		return Report{}, err
	}
	b := newBuilder()
	out, err := offline(ctx, b, in.Install, in.Mirror, in.Qualifications)
	if err != nil {
		return Report{}, err
	}
	var placements map[string]runtime.Placement
	if out.Manifest == nil {
		b.skip("cluster-prerequisites", "deployment-manifest-unavailable")
	} else if placements, err = clusterChecks(ctx, b, in, out.Manifest); err != nil {
		return Report{}, err
	}

	ready := b.allPassed()
	for _, role := range in.Install.Roles() {
		name := "session-probe:" + role
		if !ready {
			b.skip(name, "earlier-check-failed")
			continue
		}
		if err := probe(ctx, b, in, out.Manifest, role, placements[role]); err != nil {
			return Report{}, err
		}
	}
	return b.report(), nil
}

// clusterChecks runs the checks against the cluster and the placements. It returns the placement of every role that
// has one.
func clusterChecks(ctx context.Context, b *builder, in Input, m *deployment.Manifest) (map[string]runtime.Placement, error) {
	checkCtx := func() error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("preflight: %w", err)
		}
		return nil
	}
	if err := checkCtx(); err != nil {
		return nil, err
	}

	// Kubernetes version.
	switch ver, err := in.Cluster.ServerVersion(ctx); {
	case err != nil && cancelled(ctx, err):
		return nil, fmt.Errorf("preflight: %w", err)
	case err != nil:
		b.fail("kubernetes-version", "error", err.Error())
	default:
		k := m.Kubernetes()
		switch {
		case ver.Compare(k.Min) < 0:
			b.fail("kubernetes-version", "too-old", fmt.Sprintf("server %s, minimum %s", ver, k.Min))
		case k.Max != nil && ver.Compare(*k.Max) > 0:
			b.fail("kubernetes-version", "too-new", fmt.Sprintf("server %s, maximum %s", ver, k.Max))
		default:
			b.pass("kubernetes-version")
		}
	}

	// Served APIs.
	for _, a := range m.APIs() {
		group := a.Group
		if group == "" {
			group = "core"
		}
		name := "api:" + group + "/" + a.Version + "/" + a.Resource
		res, err := in.Cluster.ServedResources(ctx, a.Group, a.Version)
		switch {
		case err != nil && cancelled(ctx, err):
			return nil, fmt.Errorf("preflight: %w", err)
		case errors.Is(err, ErrNotFound):
			b.fail(name, "not-served", "the cluster does not serve "+group+"/"+a.Version)
		case err != nil:
			b.fail(name, "error", err.Error())
		case !slices.Contains(res, a.Resource):
			b.fail(name, "not-served", "the cluster serves no "+a.Resource+" in "+group+"/"+a.Version)
		default:
			b.pass(name)
		}
	}

	// Placements.
	placements := map[string]runtime.Placement{}
	for _, role := range in.Install.Roles() {
		if err := checkCtx(); err != nil {
			return nil, err
		}
		p, err := in.Placements.Placement(ctx, role)
		switch {
		case err != nil && cancelled(ctx, err):
			return nil, fmt.Errorf("preflight: %w", err)
		case err != nil:
			b.fail("placement:"+role, "error", err.Error())
			b.skip("worker-pool:"+role, "placement-unavailable")
			continue
		}
		b.pass("placement:" + role)
		placements[role] = p
		_, detail := b.names.part(p.Pool)
		if slices.Contains(m.WorkerPools(), p.Pool) {
			b.pass("worker-pool:" + role)
		} else {
			b.fail("worker-pool:"+role, "not-pinned", joinDetail(detail, "pool "+p.Pool+" is not in the manifest's workerPools"))
		}
	}

	if err := sandboxChecks(ctx, b, in, m, placements); err != nil {
		return nil, err
	}
	return placements, nil
}

var namespaceLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// inUse is a pinned sandbox class that a pool offers.
type inUse struct {
	namespace, pool string
	cls             deployment.SandboxClass
}

// sandboxChecks checks the classes of every distinct pool, the RuntimeClasses and KVM they need and the identity
// issuance of their namespaces.
func sandboxChecks(ctx context.Context, b *builder, in Input, m *deployment.Manifest, placements map[string]runtime.Placement) error {
	var used []inUse
	var namespaces []string
	// A pool is a namespace and a name: the same name in another namespace is another pool, with its own classes.
	type poolKey struct{ namespace, pool string }
	seenPool := map[poolKey][]runtime.PlacementClass{}
	for _, role := range in.Install.Roles() {
		p, ok := placements[role]
		if !ok {
			continue
		}
		if !slices.Contains(namespaces, p.Namespace) {
			namespaces = append(namespaces, p.Namespace)
		}
		key := poolKey{p.Namespace, p.Pool}
		first, seen := seenPool[key]
		if !seen {
			seenPool[key] = p.Classes
			in := poolChecks(b, m, p)
			// Only a pinned pool name reaches the host checks: the schema makes those DNS-1123 labels, while an
			// unpinned name is untrusted text from the placement (SEC-1).
			if slices.Contains(m.WorkerPools(), p.Pool) {
				used = append(used, in...)
			}
			continue
		}
		if !slices.Equal(first, p.Classes) {
			ns, nsdetail := b.names.part(p.Namespace)
			pool, pdetail := b.names.part(p.Pool)
			b.fail("sandbox-class:"+ns+"/"+pool, "inconsistent-placement", joinDetail(nsdetail, pdetail, "roles in pool "+p.Pool+" of namespace "+p.Namespace+" report different sandbox classes"))
		}
	}
	if err := hostChecks(ctx, b, in.Cluster, used); err != nil {
		return err
	}
	for _, ns := range namespaces {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("preflight: %w", err)
		}
		part, detail := b.names.part(ns)
		name := "identity-issuance:" + part
		if !namespaceLabel.MatchString(ns) {
			b.fail(name, "invalid-namespace", joinDetail(detail, "the placement's namespace is not a DNS-1123 label"))
			continue
		}
		switch err := in.Cluster.IdentityIssuance(ctx, ns); {
		case err != nil && cancelled(ctx, err):
			return fmt.Errorf("preflight: %w", err)
		case err != nil:
			b.fail(name, "failed", joinDetail(detail, err.Error()))
		default:
			b.pass(name)
		}
	}
	return nil
}

// poolChecks checks the sandbox classes one placement lists against the manifest and returns the pinned ones.
func poolChecks(b *builder, m *deployment.Manifest, p runtime.Placement) []inUse {
	ns, nsdetail := b.names.part(p.Namespace)
	pool, pdetail := b.names.part(p.Pool)
	pdetail = joinDetail(nsdetail, pdetail)
	poolCheck := "sandbox-class:" + ns + "/" + pool
	names := map[string]bool{}
	dup := ""
	for _, c := range p.Classes {
		if names[c.Name] && dup == "" {
			dup = c.Name
		}
		names[c.Name] = true
	}
	switch {
	case len(p.Classes) == 0:
		b.fail(poolCheck, "no-class", joinDetail(pdetail, "the worker pool lists no sandbox class"))
	case dup != "":
		b.fail(poolCheck, "duplicate", joinDetail(pdetail, "class "+dup+" is listed twice"))
	default:
		b.pass(poolCheck)
	}

	var used []inUse
	// Every listed class is checked, a repeated one too: the builder keeps the worst result for a name, so a
	// mislabelled second entry cannot hide behind a correct first one.
	for _, c := range p.Classes {
		cls, cdetail := b.names.part(c.Name)
		name := poolCheck + "/" + cls
		pin, pinned := m.SandboxClass(c.Name)
		switch {
		case !pinned:
			b.fail(name, "unpinned", joinDetail(pdetail, cdetail, "class "+c.Name+" is not pinned by the manifest"))
		case pin.RuntimeClassName != c.RuntimeClassName:
			b.fail(name, "mislabelled", joinDetail(pdetail, cdetail, "class "+c.Name+" uses RuntimeClass "+c.RuntimeClassName+", the manifest pins "+pin.RuntimeClassName+" (RUN-2)"))
		default:
			b.pass(name)
		}
		if pinned {
			used = append(used, inUse{p.Namespace, p.Pool, pin})
		}
	}
	return used
}

// hostChecks checks the RuntimeClass of every pinned class in use, once, and the KVM of those that need it.
func hostChecks(ctx context.Context, b *builder, cluster Cluster, used []inUse) error {
	seenRC := map[string]bool{}
	type kvmKey struct{ namespace, pool, runtimeClass string }
	seenKVM := map[kvmKey]bool{}
	for _, u := range used {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("preflight: %w", err)
		}
		rc := u.cls.RuntimeClassName
		// Keyed by class too: every pinned class's handler goes through the sandbox check, even if the manifest were to
		// pin two classes on one RuntimeClass (the parser refuses that, but the check must not rely on it). The check
		// name is the RuntimeClass, and the builder keeps the worst result.
		if key := u.cls.Name + "/" + rc; !seenRC[key] {
			seenRC[key] = true
			if err := runtimeClassCheck(ctx, b, cluster, u.cls); err != nil {
				return err
			}
		}
		// A microVM always needs /dev/kvm, whatever the manifest says (RUN-2).
		if !u.cls.RequiresKVM && u.cls.Name != deployment.ClassMicroVM {
			continue
		}
		ns, nsdetail := b.names.part(u.namespace)
		pool, pdetail := b.names.part(u.pool)
		rcPart, rcdetail := b.names.part(rc)
		name := "kvm:" + ns + "/" + pool + "/" + rcPart
		key := kvmKey{u.namespace, u.pool, rc}
		if seenKVM[key] {
			continue
		}
		seenKVM[key] = true
		pdetail = joinDetail(nsdetail, pdetail, rcdetail)
		if !namespaceLabel.MatchString(u.pool) || !namespaceLabel.MatchString(u.namespace) {
			b.fail(name, "invalid-pool", joinDetail(pdetail, "the namespace or pool is not a DNS-1123 label"))
			continue
		}
		ok, err := cluster.KVMAvailable(ctx, u.namespace, u.pool, rc)
		switch {
		case err != nil && cancelled(ctx, err):
			return fmt.Errorf("preflight: %w", err)
		case err != nil:
			b.fail(name, "error", joinDetail(pdetail, err.Error()))
		case !ok:
			b.fail(name, "unavailable", joinDetail(pdetail, "the nodes have no /dev/kvm"))
		default:
			b.pass(name)
		}
	}
	return nil
}

// runtimeClassCheck checks that the cluster's RuntimeClass for a pinned class exists, is a sandbox handler of the class
// and is the handler the manifest pins (RUN-2). A handler that is not a sandbox at all is reported before a plain
// difference from the pin.
func runtimeClassCheck(ctx context.Context, b *builder, cluster Cluster, cls deployment.SandboxClass) error {
	name := "runtime-class:" + cls.RuntimeClassName
	handler, err := cluster.RuntimeClassHandler(ctx, cls.RuntimeClassName)
	switch {
	case err != nil && cancelled(ctx, err):
		return fmt.Errorf("preflight: %w", err)
	case errors.Is(err, ErrNotFound):
		b.fail(name, "missing", "the cluster has no RuntimeClass "+cls.RuntimeClassName)
	case err != nil:
		b.fail(name, "error", err.Error())
	case !deployment.SandboxHandler(cls.Name, handler):
		b.fail(name, "unsafe-sandbox", "handler "+handler+" is not a sandbox handler of class "+cls.Name+" (RUN-2)")
	case handler != cls.Handler:
		b.fail(name, "mismatch", "handler is "+handler+", the manifest pins "+cls.Handler)
	default:
		b.pass(name)
	}
	return nil
}

// probe runs the session probe of one role and checks what it reports against the manifest and the placement.
func probe(ctx context.Context, b *builder, in Input, m *deployment.Manifest, role string, place runtime.Placement) error {
	name := "session-probe:" + role
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("preflight: %w", err)
	}
	profile, ok := in.Install.Role(role)
	if !ok {
		b.fail(name, "error", "the role is not enabled")
		return nil
	}
	res, err := in.Prober.Probe(ctx, runtime.ProbeRequest{RequestID: in.RunID + "-" + role, Role: role, InstallRevision: in.Install.Revision(), InstallDigest: in.Install.Digest()})
	session := ""
	if res.Session != "" {
		session = "session " + string(res.Session)
	}
	if err != nil {
		if cancelled(ctx, err) {
			return fmt.Errorf("preflight: %w", err)
		}
		reason := "probe-error"
		switch {
		case errors.Is(err, runtime.ErrNotSandboxed):
			reason = "not-sandboxed"
		case errors.Is(err, runtime.ErrRevisionMismatch):
			reason = "revision-mismatch"
		}
		b.fail(name, reason, joinDetail(session, err.Error()))
		return nil
	}
	_, pinned := m.SandboxClass(string(res.Isolation))
	switch {
	case res.Session == "":
		b.fail(name, "no-session", "the probe returned no session ID")
	case !res.Isolation.Sandboxed():
		b.fail(name, "not-sandboxed", joinDetail(session, "isolation "+string(res.Isolation)+" is not a sandbox"))
	case !pinned:
		b.fail(name, "isolation-not-pinned", joinDetail(session, "isolation "+string(res.Isolation)+" is not a class the manifest pins"))
	case len(place.Classes) == 0 || place.Classes[0].Name != string(res.Isolation):
		b.fail(name, "isolation-not-default", joinDetail(session, "isolation "+string(res.Isolation)+" is not the placement's default class"))
	case res.Principal == "":
		b.fail(name, "no-principal", joinDetail(session, "the session has no workload identity"))
	case res.InstallRevision != in.Install.Revision():
		b.fail(name, "revision-mismatch", joinDetail(session, "the probe ran under install revision "+res.InstallRevision))
	case res.TupleDigest != profile.TupleDigest():
		b.fail(name, "tuple-mismatch", joinDetail(session, "the probe admitted tuple "+res.TupleDigest))
	default:
		b.pass(name)
	}
	return nil
}
