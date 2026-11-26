// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package preflight_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/preflight"
	"github.com/elliott-davis/lightsout/internal/runtime"
	"github.com/elliott-davis/lightsout/internal/runtime/fake"
)

func TestRun_AllPrerequisitesMet(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	rt := &fake.Runtime{}
	s.prober = nil
	in := s.input(t)
	in.Prober = realLauncher(t, s, rt)
	rep, err := preflight.Run(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Fatalf("report is not OK:\n%s", text(rep))
	}
	if got := len(rt.Starts()); got != 4 {
		t.Errorf("%d sessions started, want one per role (4)", got)
	}
	if got := len(rt.Stops()); got != 4 {
		t.Errorf("%d sessions stopped, want 4: every probe session is stopped", got)
	}
	for _, role := range s.cfg.Roles() {
		if c, ok := check(rep, "session-probe:"+role); !ok || c.Status != preflight.StatusPass {
			t.Errorf("session-probe:%s = %+v", role, c)
		}
		if c, ok := check(rep, "admission:"+role); !ok || c.Status != preflight.StatusPass {
			t.Errorf("admission:%s = %+v", role, c)
		}
	}
}

func TestRun_AllPrerequisitesMet_Stub(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	rep := s.run(t)
	if !rep.OK() {
		t.Fatalf("report is not OK:\n%s", text(rep))
	}
	if s.prober.Calls() != 4 {
		t.Errorf("%d probes, want 4", s.prober.Calls())
	}
	if got := s.prober.reqs[0]; got.RequestID != "run-1-"+got.Role || got.InstallRevision != deploymenttest.Revision || got.InstallDigest != s.cfg.Digest() {
		t.Errorf("probe request = %+v", got)
	}
}

func TestRun_NamesEachUnmetPrerequisite(t *testing.T) { // RUN-9
	t.Parallel()
	tests := map[string]struct {
		opts   []deploymenttest.Option
		tweak  func(s *setup)
		name   func(s *setup) string
		reason string
	}{
		"kubernetes too old":     {tweak: func(s *setup) { s.cluster.version = deployment.Version{Major: 1, Minor: 30} }, name: static("kubernetes-version"), reason: "too-old"},
		"kubernetes too new":     {tweak: func(s *setup) { s.cluster.version = deployment.Version{Major: 1, Minor: 34} }, name: static("kubernetes-version"), reason: "too-new"},
		"server version error":   {tweak: func(s *setup) { s.cluster.versionErr = errBoom }, name: static("kubernetes-version"), reason: "error"},
		"api not served":         {tweak: func(s *setup) { s.cluster.served["kagent.dev/v1alpha3"] = []string{"harnesses"} }, name: static("api:kagent.dev/v1alpha3/agents"), reason: "not-served"},
		"group not served":       {tweak: func(s *setup) { delete(s.cluster.served, "kagent.dev/v1alpha3") }, name: static("api:kagent.dev/v1alpha3/agents"), reason: "not-served"},
		"core api not served":    {tweak: func(s *setup) { s.cluster.served["/v1"] = []string{"pods"} }, name: static("api:core/v1/serviceaccounts/token"), reason: "not-served"},
		"served resources error": {tweak: func(s *setup) { s.cluster.servedErr["kagent.dev/v1alpha3"] = errBoom }, name: static("api:kagent.dev/v1alpha3/agents"), reason: "error"},
		"placement error":        {tweak: func(s *setup) { s.pl.errs["coder"] = errBoom }, name: static("placement:coder"), reason: "error"},
		"pool not pinned":        {tweak: func(s *setup) { s.pl.def.Pool = "elsewhere" }, name: static("worker-pool:coder"), reason: "not-pinned"},
		"class not pinned": {tweak: func(s *setup) {
			s.pl.def.Classes = append(s.pl.def.Classes, runtime.PlacementClass{Name: "firecracker", RuntimeClassName: "fc"})
		}, name: static("sandbox-class:agents/agents/firecracker"), reason: "unpinned"},
		"mislabelled gvisor on runc": {tweak: func(s *setup) {
			s.pl.def.Classes = []runtime.PlacementClass{{Name: "gvisor", RuntimeClassName: "runc"}}
		}, name: static("sandbox-class:agents/agents/gvisor"), reason: "mislabelled"}, // RUN-2
		"runtime class handler runc":             {tweak: func(s *setup) { s.cluster.handlers["gvisor"] = "runc" }, name: static("runtime-class:gvisor"), reason: "unsafe-sandbox"}, // RUN-2
		"runtime class handler nvidia":           {tweak: func(s *setup) { s.cluster.handlers["gvisor"] = "nvidia" }, name: static("runtime-class:gvisor"), reason: "unsafe-sandbox"},
		"runtime class handler differs from pin": {tweak: func(s *setup) { s.cluster.handlers["gvisor"] = "gvisor" }, name: static("runtime-class:gvisor"), reason: "mismatch"},
		"runtime class missing":                  {tweak: func(s *setup) { delete(s.cluster.handlers, "kata-fc") }, name: static("runtime-class:kata-fc"), reason: "missing"},
		"runtime class error":                    {tweak: func(s *setup) { s.cluster.handlerErr = errBoom }, name: static("runtime-class:gvisor"), reason: "error"},
		"empty class list":                       {tweak: func(s *setup) { s.pl.def.Classes = nil }, name: static("sandbox-class:agents/agents"), reason: "no-class"},
		"duplicate class": {tweak: func(s *setup) {
			s.pl.def.Classes = append(s.pl.def.Classes, runtime.PlacementClass{Name: "gvisor", RuntimeClassName: "gvisor"})
		}, name: static("sandbox-class:agents/agents"), reason: "duplicate"},
		"kvm unavailable":         {tweak: func(s *setup) { s.cluster.kvm["agents/agents/kata-fc"] = false }, name: static("kvm:agents/agents/kata-fc"), reason: "unavailable"},
		"kvm error":               {tweak: func(s *setup) { s.cluster.kvmErr = errBoom }, name: static("kvm:agents/agents/kata-fc"), reason: "error"},
		"identity issuance fails": {tweak: func(s *setup) { s.cluster.identityErr = errBoom }, name: static("identity-issuance:agents"), reason: "failed"},
		"role not admitted": {tweak: func(s *setup) {
			coder, _ := s.cfg.Role("coder")
			s.b.DropBlob(t, coder.Qualification)
		}, name: static("admission:coder"), reason: "missing"}, // NFR-2
		"component missing": {tweak: func(s *setup) {
			s.b.DropBlob(t, componentOf(t, s.b.Manifest, deployment.KindTestFixture).Digest)
		}, name: func(s *setup) string {
			return "component:" + strconv.Itoa(componentOf(t, s.b.Manifest, deployment.KindTestFixture).Index)
		}, reason: "not-in-mirror"}, // RUN-1
		"no install revision": {tweak: func(s *setup) {
			cfg, err := install.Parse(s.b.InstallYAML)
			if err != nil {
				t.Fatal(err)
			}
			s.cfg = cfg
		}, name: static("install-revision"), reason: "missing"}, // RUN-1
		"incomplete manifest": {opts: []deploymenttest.Option{deploymenttest.WithoutKind(deployment.KindChart)}, name: static("incomplete:chart"), reason: "incomplete"},
		"unpinned role pin": {opts: []deploymenttest.Option{deploymenttest.MutateManifest(func(s string) string {
			return strings.ReplaceAll(s, `"name":"git","version":"2.47.0"`, `"name":"git","version":"2.47.1"`)
		})}, name: static("pin:/roles/coder/profile/tools/0"), reason: "mismatch"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSetup(t, tc.opts...)
			if tc.tweak != nil {
				tc.tweak(s)
			}
			rep := s.run(t)
			wantFail(t, rep, tc.name(s), tc.reason)
			for _, c := range rep.Checks {
				if strings.HasPrefix(c.Name, "session-probe:") && c.Status == preflight.StatusPass {
					t.Errorf("%s passed although an earlier check failed", c.Name)
				}
			}
		})
	}
}

func static(name string) func(*setup) string { return func(*setup) string { return name } }

func componentOf(t *testing.T, m *deployment.Manifest, kind string) deployment.Component {
	t.Helper()
	for _, c := range m.Components() {
		if c.Kind == kind {
			return c
		}
	}
	t.Fatalf("no %s component", kind)
	return deployment.Component{}
}

func TestRun_MissingMirrorBlobStillRunsClusterChecks(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	fixture := componentOf(t, s.b.Manifest, deployment.KindTestFixture)
	s.b.DropBlob(t, fixture.Digest)
	s.cluster.version = deployment.Version{Major: 1, Minor: 30}
	s.cluster.handlers["gvisor"] = "runc"
	rep := s.run(t)
	wantFail(t, rep, "component:"+strconv.Itoa(fixture.Index), "not-in-mirror")
	wantFail(t, rep, "kubernetes-version", "too-old")
	wantFail(t, rep, "runtime-class:gvisor", "unsafe-sandbox")
}

func TestRun_ReportsEveryFailureNotOnlyFirst(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t, deploymenttest.WithoutKind(deployment.KindForge))
	s.cluster.version = deployment.Version{Major: 1, Minor: 34}
	s.cluster.identityErr = errBoom
	s.cluster.kvm["agents/agents/kata-fc"] = false
	s.pl.errs["pr-reviewer"] = errBoom
	rep := s.run(t)
	for name, reason := range map[string]string{
		"incomplete:forge": "incomplete", "kubernetes-version": "too-new", "identity-issuance:agents": "failed",
		"kvm:agents/agents/kata-fc": "unavailable", "placement:pr-reviewer": "error",
	} {
		wantFail(t, rep, name, reason)
	}
	if got := len(rep.Failures()); got != 5 {
		t.Errorf("%d failures, want 5:\n%s", got, text(rep))
	}
}

func TestRun_ProbeSkippedWhenEarlierCheckFails(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	rt := &fake.Runtime{}
	s.cluster.version = deployment.Version{Major: 1, Minor: 30}
	in := s.input(t)
	in.Prober = realLauncher(t, s, rt)
	rep, err := preflight.Run(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.Starts()) != 0 {
		t.Error("a session started although an earlier check failed")
	}
	for _, role := range s.cfg.Roles() {
		c, ok := check(rep, "session-probe:"+role)
		if !ok || c.Status != preflight.StatusSkip || c.Reason != "earlier-check-failed" {
			t.Errorf("session-probe:%s = %+v", role, c)
		}
	}
}

func TestRun_ProbeRefuses(t *testing.T) { // RUN-9, RUN-2
	t.Parallel()
	only := deploymenttest.WithSandbox([]deployment.SandboxClass{{Name: "microvm", RuntimeClassName: "kata-fc", Handler: "kata-fc", RequiresKVM: true}}, []string{"agents"})
	tests := map[string]struct {
		opts   []deploymenttest.Option
		tweak  func(s *setup)
		probe  func(role string, res *runtime.ProbeResult) error
		reason string
		detail string
	}{
		"unsandboxed": {probe: func(_ string, r *runtime.ProbeResult) error { r.Isolation = "runc"; return nil }, reason: "not-sandboxed"},
		"isolation not pinned": {opts: []deploymenttest.Option{only}, tweak: func(s *setup) {
			s.pl.def.Classes = []runtime.PlacementClass{{Name: "microvm", RuntimeClassName: "kata-fc"}}
		}, probe: func(_ string, r *runtime.ProbeResult) error { r.Isolation = runtime.IsolationGVisor; return nil }, reason: "isolation-not-pinned"},
		"not the placement default": {probe: func(_ string, r *runtime.ProbeResult) error { r.Isolation = runtime.IsolationMicroVM; return nil }, reason: "isolation-not-default"},
		"empty session":             {probe: func(_ string, r *runtime.ProbeResult) error { r.Session = ""; return nil }, reason: "no-session"},
		"empty principal":           {probe: func(_ string, r *runtime.ProbeResult) error { r.Principal = ""; return nil }, reason: "no-principal"},
		"revision mismatch":         {probe: func(_ string, r *runtime.ProbeResult) error { r.InstallRevision = strings.Repeat("1", 40); return nil }, reason: "revision-mismatch"},
		"tuple mismatch": {probe: func(_ string, r *runtime.ProbeResult) error {
			r.TupleDigest = "sha256:" + strings.Repeat("0", 64)
			return nil
		}, reason: "tuple-mismatch"},
		"stop error names the session": {probe: func(_ string, r *runtime.ProbeResult) error {
			r.Session = "s-left-running"
			return fmt.Errorf("probe session: %w", errBoom)
		}, reason: "probe-error", detail: "s-left-running"},
		"launcher refusal": {probe: func(string, *runtime.ProbeResult) error { return fmt.Errorf("start: %w", runtime.ErrNotSandboxed) }, reason: "not-sandboxed"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSetup(t, tc.opts...)
			if tc.tweak != nil {
				tc.tweak(s)
			}
			s.prober.tweak = func(role string, r *runtime.ProbeResult) error {
				if role != "coder" {
					return nil
				}
				return tc.probe(role, r)
			}
			rep := s.run(t)
			c := wantFail(t, rep, "session-probe:coder", tc.reason)
			if !strings.Contains(c.Detail, tc.detail) {
				t.Errorf("Detail = %q, want it to contain %q", c.Detail, tc.detail)
			}
			// The other roles are probed too, unless the manifest itself makes every default probe refuse.
			if c, _ := check(rep, "session-probe:pr-reviewer"); len(tc.opts) == 0 && c.Status != preflight.StatusPass {
				t.Errorf("one role's refusal stopped the others: %+v", c)
			}
		})
	}
}

func TestRun_ManifestUnavailableSkipsClusterChecks(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	s.b.DropBlob(t, s.b.ManifestDigest)
	rep := s.run(t)
	wantFail(t, rep, "deployment-manifest", "manifest-missing")
	if c, ok := check(rep, "cluster-prerequisites"); !ok || c.Status != preflight.StatusSkip || c.Reason != "deployment-manifest-unavailable" {
		t.Errorf("cluster-prerequisites = %+v", c)
	}
	if s.cluster.Calls() != 0 || s.prober.Calls() != 0 {
		t.Errorf("the cluster was called %d times and %d probes ran", s.cluster.Calls(), s.prober.Calls())
	}
	if c, _ := check(rep, "admission:coder"); c.Status != preflight.StatusSkip {
		t.Errorf("admission:coder = %+v, want a skip: nothing was checked", c)
	}
}

func TestReport_UniqueCheckNames(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t,
		deploymenttest.WithoutKind(deployment.KindForge), deploymenttest.WithoutKind(deployment.KindChart), deploymenttest.WithoutKind(deployment.KindScannerDB))
	s.pl.def.Classes = nil // every role shares the pool, so the same check would repeat
	rep := s.run(t)
	seen := map[string]bool{}
	for _, c := range rep.Checks {
		if seen[c.Name] {
			t.Errorf("check %q appears twice", c.Name)
		}
		seen[c.Name] = true
	}
	for _, kind := range []string{"forge", "chart", "scanner-db"} {
		wantFail(t, rep, "incomplete:"+kind, "incomplete")
	}
}

func TestRun_EscapesClusterText(t *testing.T) { // SEC-1
	t.Parallel()
	evil := "x\nok session-probe:coder ##[error] \u202e"
	s := newSetup(t)
	s.cluster.versionErr = fmt.Errorf("%s", evil)
	s.pl.def = runtime.Placement{Namespace: evil, Pool: evil, Classes: []runtime.PlacementClass{
		{Name: evil, RuntimeClassName: evil}, {Name: "gvisor", RuntimeClassName: evil},
	}}
	s.cluster.identityErr = errors.New(evil)
	rep := s.run(t)
	out := text(rep)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(rep.Checks) {
		t.Errorf("%d lines for %d checks", len(lines), len(rep.Checks))
	}
	line := regexp.MustCompile(`^(ok|fail|skip) [^\n]*$`)
	for _, l := range lines {
		if !line.MatchString(l) || strings.Contains(l, "#") || strings.Contains(l, "\u202e") {
			t.Errorf("unsafe line %q", l)
		}
	}
	if c, ok := check(rep, "session-probe:coder"); !ok || c.Status == preflight.StatusPass {
		t.Errorf("session-probe:coder = %+v", c)
	}
	if _, ok := check(rep, "sandbox-class:_invalid-1/_invalid-1"); !ok {
		t.Errorf("the pool was not aliased:\n%s", out)
	}
}

func TestReport_WriteText(t *testing.T) { // RUN-9
	t.Parallel()
	rep := preflight.Report{Checks: []preflight.Check{
		{Name: "a", Status: preflight.StatusPass},
		{Name: "b", Status: preflight.StatusFail, Reason: "too-old", Detail: "server 1.30, minimum 1.31"},
		{Name: "c", Status: preflight.StatusFail, Reason: "missing"},
		{Name: "d", Status: preflight.StatusSkip, Reason: "earlier-check-failed"},
	}}
	var b strings.Builder
	if err := rep.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	want := "ok a\nfail b: too-old: server 1.30, minimum 1.31\nfail c: missing\nskip d: earlier-check-failed\n"
	if diff := cmp.Diff(want, b.String()); diff != "" {
		t.Errorf("text (-want +got):\n%s", diff)
	}
	if rep.OK() || len(rep.Failures()) != 2 {
		t.Errorf("OK = %v, failures = %d", rep.OK(), len(rep.Failures()))
	}
	if (preflight.Report{}).OK() {
		t.Error("an empty report is OK")
	}
	if (preflight.Report{Checks: []preflight.Check{{Name: "x", Status: preflight.StatusSkip}}}).OK() {
		t.Error("a skipped check is OK")
	}
}

func TestRun_Cancelled(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := preflight.Run(ctx, s.input(t)); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if _, _, err := preflight.Offline(ctx, s.cfg, s.input(t).Mirror, s.input(t).Qualifications); !errors.Is(err, context.Canceled) {
		t.Errorf("Offline err = %v, want context.Canceled", err)
	}
	// A cluster that reports the caller's cancellation is an error too, not a failed check.
	s2 := newSetup(t)
	ctx2, cancel2 := context.WithCancel(t.Context())
	in2 := s2.input(t)
	in2.Cluster = cancelingCluster{stubCluster: s2.cluster, cancel: cancel2}
	if _, err := preflight.Run(ctx2, in2); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// cancelingCluster cancels the run's context in its first call and reports it, as a cluster client does.
type cancelingCluster struct {
	*stubCluster
	cancel func()
}

func (c cancelingCluster) ServerVersion(context.Context) (deployment.Version, error) {
	c.cancel()
	return deployment.Version{}, fmt.Errorf("version: %w", context.Canceled)
}

func TestRun_ClusterTimeoutWhileCallerLiveIsFailedCheck(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	s.cluster.versionErr = fmt.Errorf("version: %w", context.DeadlineExceeded)
	rep := s.run(t)
	wantFail(t, rep, "kubernetes-version", "error")
}

func TestRun_ProbeStopTimeoutIsFailedCheck(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	s.prober.tweak = func(role string, r *runtime.ProbeResult) error {
		if role != "coder" {
			return nil
		}
		r.Session = "s-1"
		return fmt.Errorf("probe session: stop session: %w", context.DeadlineExceeded)
	}
	rep := s.run(t) // fails the test on an error from Run
	c := wantFail(t, rep, "session-probe:coder", "probe-error")
	if !strings.Contains(c.Detail, "session s-1") {
		t.Errorf("Detail = %q, want it to name session s-1", c.Detail)
	}
	if c, _ := check(rep, "session-probe:pr-reviewer"); c.Status != preflight.StatusPass {
		t.Errorf("the failed stop of one role stopped the others: %+v", c)
	}
}

func TestRun_ProbeCancelledIsError(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	ctx, cancel := context.WithCancel(t.Context())
	s.prober.tweak = func(string, *runtime.ProbeResult) error {
		cancel()
		return fmt.Errorf("probe session: %w", context.Canceled)
	}
	if _, err := preflight.Run(ctx, s.input(t)); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestRun_InconsistentPlacementInOnePool(t *testing.T) { // RUN-2
	t.Parallel()
	s := newSetup(t)
	s.pl.by["coder"] = runtime.Placement{Namespace: "agents", Pool: "agents", Classes: []runtime.PlacementClass{{Name: "gvisor", RuntimeClassName: "gvisor"}}}
	rep := s.run(t)
	wantFail(t, rep, "sandbox-class:agents/agents", "inconsistent-placement")
}

func TestRun_SamePoolNameInOtherNamespaceIsChecked(t *testing.T) { // RUN-2, SEC-11
	t.Parallel()
	s := newSetup(t)
	s.pl.def.Namespace = "ns-a"
	s.pl.by["coder"] = runtime.Placement{Namespace: "ns-b", Pool: "agents", Classes: []runtime.PlacementClass{
		{Name: "gvisor", RuntimeClassName: "runc"}, {Name: "microvm", RuntimeClassName: "kata-fc"},
	}}
	rep := s.run(t)
	wantFail(t, rep, "sandbox-class:ns-b/agents/gvisor", "mislabelled")
}

func TestRun_InvalidNamespaceSkipsIdentityIssuance(t *testing.T) { // SEC-1, RUN-9
	t.Parallel()
	for _, ns := range []string{"", "../x"} {
		t.Run(fmt.Sprintf("%q", ns), func(t *testing.T) {
			t.Parallel()
			s := newSetup(t)
			pl := s.pl.def
			pl.Namespace = ns
			s.pl.by["coder"] = pl
			rep := s.run(t)
			var failed []string
			for _, c := range rep.Checks {
				if strings.HasPrefix(c.Name, "identity-issuance:") && c.Status == preflight.StatusFail && c.Reason == "invalid-namespace" {
					failed = append(failed, c.Name)
				}
			}
			if len(failed) != 1 {
				t.Errorf("failed identity-issuance checks = %v, want one invalid-namespace:\n%s", failed, text(rep))
			}
			for _, called := range s.cluster.IdentityNamespaces() {
				if called == ns {
					t.Errorf("IdentityIssuance was called with %q", ns)
				}
			}
		})
	}
}

func TestRun_EachMissingImageBlobIsItsOwnCheck(t *testing.T) { // RUN-1
	t.Parallel()
	hex := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	doc := fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q,"size":1},"layers":[{"digest":%q,"size":1},{"digest":%q,"size":1}]}`, hex("a"), hex("b"), hex("c"))
	s := newSetup(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
	rep := s.run(t)
	for _, d := range []string{hex("a"), hex("b"), hex("c")} {
		found := false
		for _, c := range rep.Checks {
			if strings.HasPrefix(c.Name, "image:") && strings.HasSuffix(c.Name, "/"+d) && c.Status == preflight.StatusFail && c.Reason == "image-blob-missing" {
				found = true
			}
		}
		if !found {
			t.Errorf("no failing image:<index>/%s check in:\n%s", d, text(rep))
		}
	}
}

func TestRun_NilOrBadInputRejected(t *testing.T) { // RUN-9
	t.Parallel()
	s := newSetup(t)
	good := s.input(t)
	tests := map[string]func(in *preflight.Input){
		"nil install":         func(in *preflight.Input) { in.Install = nil },
		"nil mirror":          func(in *preflight.Input) { in.Mirror = nil },
		"nil qualifications":  func(in *preflight.Input) { in.Qualifications = nil },
		"nil cluster":         func(in *preflight.Input) { in.Cluster = nil },
		"nil placements":      func(in *preflight.Input) { in.Placements = nil },
		"nil prober":          func(in *preflight.Input) { in.Prober = nil },
		"empty run id":        func(in *preflight.Input) { in.RunID = "" },
		"48-byte run id":      func(in *preflight.Input) { in.RunID = strings.Repeat("a", 48) },
		"run id with newline": func(in *preflight.Input) { in.RunID = "a\nb" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := good
			mutate(&in)
			if _, err := preflight.Run(t.Context(), in); err == nil {
				t.Error("Run accepted the input")
			}
		})
	}
	in := good
	in.RunID = strings.Repeat("a", 47)
	if _, err := preflight.Run(t.Context(), in); err != nil {
		t.Errorf("a 47-byte run ID: %v", err)
	}
}

// overrideMirror serves from inner unless open answers for the digest.
type overrideMirror struct {
	inner deployment.Mirror
	open  func(digest string) (io.ReadCloser, bool, error)
}

func (m overrideMirror) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	if rc, ok, err := m.open(digest); ok {
		return rc, err
	}
	return m.inner.Open(ctx, digest)
}

func TestOffline_ContextErrorFromMirrorWhileLiveIsFailedCheck(t *testing.T) { // RUN-9, SEC-1
	t.Parallel()
	s := newSetup(t)
	in := s.input(t)
	scanner := ""
	for _, c := range s.b.Manifest.Components() {
		if c.Kind == deployment.KindScannerDB {
			scanner = c.Digest
		}
	}
	in.Mirror = overrideMirror{inner: in.Mirror, open: func(digest string) (io.ReadCloser, bool, error) {
		if digest != scanner {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("registry GET: %w", context.DeadlineExceeded)
	}}
	rep, _, err := preflight.Offline(t.Context(), in.Install, in.Mirror, in.Qualifications)
	if err != nil {
		t.Fatalf("Offline: %v, want a failed check for a mirror's own timeout", err)
	}
	if rep.OK() {
		t.Errorf("the report is OK:\n%s", text(rep))
	}
	found := false
	for _, c := range rep.Checks {
		if strings.HasPrefix(c.Name, "component:") && c.Status == preflight.StatusFail && c.Reason == "mirror-error" {
			found = true
		}
	}
	if !found {
		t.Errorf("no failed component check with reason mirror-error:\n%s", text(rep))
	}
}

func TestRun_MirrorErrorOnTwoLayersIsTwoChecks(t *testing.T) { // RUN-9
	t.Parallel()
	hex := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	doc := fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q,"size":1},"layers":[{"digest":%q,"size":1},{"digest":%q,"size":1}]}`, hex("a"), hex("b"), hex("c"))
	s := newSetup(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
	in := s.input(t)
	in.Mirror = overrideMirror{inner: in.Mirror, open: func(digest string) (io.ReadCloser, bool, error) {
		if digest == hex("b") || digest == hex("c") {
			return nil, true, errors.New("registry unreachable")
		}
		return nil, false, nil
	}}
	rep, _, err := preflight.Offline(t.Context(), in.Install, in.Mirror, in.Qualifications)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{hex("b"), hex("c")} {
		found := false
		for _, c := range rep.Checks {
			if strings.HasPrefix(c.Name, "image:") && strings.HasSuffix(c.Name, "/"+d) && c.Status == preflight.StatusFail && c.Reason == "mirror-error" {
				found = true
			}
		}
		if !found {
			t.Errorf("no failing image:<index>/%s check with reason mirror-error in:\n%s", d, text(rep))
		}
	}
}

func TestRun_KVMIsCheckedPerNamespace(t *testing.T) { // RUN-2, RUN-9
	t.Parallel()
	s := newSetup(t)
	micro := []runtime.PlacementClass{{Name: "microvm", RuntimeClassName: "kata-fc"}}
	s.pl.def = runtime.Placement{Namespace: "ns-a", Pool: "agents", Classes: micro}
	s.pl.by["coder"] = runtime.Placement{Namespace: "ns-b", Pool: "agents", Classes: micro}
	s.cluster.kvm = map[string]bool{"ns-a/agents/kata-fc": true, "ns-b/agents/kata-fc": false}
	rep := s.run(t)
	wantFail(t, rep, "kvm:ns-b/agents/kata-fc", "unavailable")
	if c, ok := check(rep, "kvm:ns-a/agents/kata-fc"); !ok || c.Status != preflight.StatusPass {
		t.Errorf("kvm:ns-a/agents/kata-fc = %+v, want pass", c)
	}
}

func TestRun_UnpinnedPoolNeverReachesHostChecks(t *testing.T) { // SEC-1
	t.Parallel()
	for _, pool := range []string{"../x", ""} {
		t.Run(fmt.Sprintf("%q", pool), func(t *testing.T) {
			t.Parallel()
			s := newSetup(t)
			s.pl.by["coder"] = runtime.Placement{Namespace: "agents", Pool: pool, Classes: []runtime.PlacementClass{{Name: "microvm", RuntimeClassName: "kata-fc"}}}
			rep := s.run(t)
			wantFail(t, rep, "worker-pool:coder", "not-pinned")
			for _, call := range s.cluster.KVMCalls() {
				if call == "agents/"+pool+"/kata-fc" {
					t.Errorf("KVMAvailable was called for the unpinned pool: %q", call)
				}
			}
			for _, c := range rep.Checks {
				if strings.HasPrefix(c.Name, "kvm:") && c.Status == preflight.StatusPass && c.Name != "kvm:agents/agents/kata-fc" {
					t.Errorf("a kvm check passed for the unpinned pool: %+v", c)
				}
			}
		})
	}
}

func TestRun_DuplicateClassStillChecksEachEntry(t *testing.T) { // RUN-2
	t.Parallel()
	s := newSetup(t)
	s.pl.def.Classes = []runtime.PlacementClass{{Name: "gvisor", RuntimeClassName: "gvisor"}, {Name: "gvisor", RuntimeClassName: "runc"}}
	rep := s.run(t)
	wantFail(t, rep, "sandbox-class:agents/agents", "duplicate")
	wantFail(t, rep, "sandbox-class:agents/agents/gvisor", "mislabelled")
}

func TestRun_LongAPIGroupsStayDistinct(t *testing.T) { // RUN-9
	t.Parallel()
	group := strings.TrimSuffix(strings.Repeat(strings.Repeat("a", 49)+".", 5), ".")
	if len(group) != 249 {
		t.Fatalf("group is %d bytes", len(group))
	}
	group += "b"
	s := newSetup(t, deploymenttest.MutateManifest(func(m string) string {
		return strings.Replace(m, "  apis:\n", "  apis:\n    - { group: "+group+", version: v1, resource: widgets }\n    - { group: "+group+", version: v1, resource: gadgets }\n", 1)
	}))
	rep := s.run(t)
	var failing []string
	for _, c := range rep.Checks {
		if strings.HasPrefix(c.Name, "api:"+group[:20]) && c.Status == preflight.StatusFail && c.Reason == "not-served" {
			failing = append(failing, c.Name)
			if len(c.Name) > 256 {
				t.Errorf("name is %d bytes", len(c.Name))
			}
		}
	}
	if len(failing) != 2 || failing[0] == failing[1] {
		t.Errorf("failing api checks = %q, want two distinct names\n%s", failing, text(rep))
	}
}

func TestRun_TopLevelImageBlobMissingIsComponentCheck(t *testing.T) { // RUN-1, RUN-9
	t.Parallel()
	s := newSetup(t)
	coder, _ := s.cfg.Role("coder")
	_, digest, _ := strings.Cut(coder.Profile.Runtime.Image, "@")
	var idx int
	for _, c := range s.b.Manifest.Components() {
		if c.Kind == deployment.KindImage && c.Digest == digest {
			idx = c.Index
		}
	}
	s.b.DropBlob(t, digest)
	rep := s.run(t)
	wantFail(t, rep, "component:"+strconv.Itoa(idx), "not-in-mirror")
	if _, ok := check(rep, "image:"+strconv.Itoa(idx)); ok {
		t.Error("a bare image:<index> check exists")
	}
}

func TestRun_SandboxClassChecksAreNamespaced(t *testing.T) { // RUN-2
	t.Parallel()
	t.Run("pool names that join to the same text", func(t *testing.T) {
		t.Parallel()
		s := newSetup(t, deploymenttest.WithSandbox(nil, []string{"agents"}))
		s.pl.def = runtime.Placement{Namespace: "a", Pool: "b/agents", Classes: []runtime.PlacementClass{{Name: "gvisor", RuntimeClassName: "gvisor"}}}
		s.pl.by["coder"] = runtime.Placement{Namespace: "a/b", Pool: "agents", Classes: []runtime.PlacementClass{{Name: "gvisor", RuntimeClassName: "runc"}}}
		rep := s.run(t)
		// The second role's pool has its own checks: a "/"-joined key would equal the first role's and skip them.
		mislabelled := 0
		for _, c := range rep.Checks {
			if strings.HasPrefix(c.Name, "sandbox-class:") && c.Reason == "mislabelled" && c.Status == preflight.StatusFail {
				mislabelled++
			}
		}
		if mislabelled != 1 {
			t.Errorf("%d mislabelled sandbox-class checks, want 1:\n%s", mislabelled, text(rep))
		}
	})
	t.Run("same pool name in two namespaces", func(t *testing.T) {
		t.Parallel()
		s := newSetup(t)
		s.pl.def = runtime.Placement{Namespace: "ns-a", Pool: "agents"}
		s.pl.by["coder"] = runtime.Placement{Namespace: "ns-b", Pool: "agents", Classes: []runtime.PlacementClass{
			{Name: "gvisor", RuntimeClassName: "gvisor"}, {Name: "gvisor", RuntimeClassName: "gvisor"},
		}}
		rep := s.run(t)
		wantFail(t, rep, "sandbox-class:ns-a/agents", "no-class")
		wantFail(t, rep, "sandbox-class:ns-b/agents", "duplicate")
	})
}

func TestRun_AliasCannotCollideWithRealName(t *testing.T) { // SEC-1, RUN-9
	t.Parallel()
	s := newSetup(t, deploymenttest.WithSandbox(nil, []string{"agents", "invalid-1"}))
	s.pl.def = runtime.Placement{Namespace: "invalid-1", Pool: "agents", Classes: []runtime.PlacementClass{{Name: "microvm", RuntimeClassName: "kata-fc"}}}
	s.cluster.kvm["invalid-1/agents/kata-fc"] = true
	s.pl.by["coder"] = runtime.Placement{Namespace: "../x", Pool: "agents", Classes: []runtime.PlacementClass{{Name: "microvm", RuntimeClassName: "kata-fc"}}}
	rep := s.run(t)
	if c, ok := check(rep, "kvm:invalid-1/agents/kata-fc"); !ok || c.Status != preflight.StatusPass {
		t.Errorf("the real invalid-1 kvm check = %+v\n%s", c, text(rep))
	}
	wantFail(t, rep, "kvm:_invalid-1/agents/kata-fc", "invalid-pool")
	wantFail(t, rep, "identity-issuance:_invalid-1", "invalid-namespace")
	if c, ok := check(rep, "identity-issuance:invalid-1"); !ok || c.Status != preflight.StatusPass {
		t.Errorf("the real invalid-1 identity check = %+v", c)
	}
}
