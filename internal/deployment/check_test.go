// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment_test

import (
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
)

func TestCheck_RoleNotPinned(t *testing.T) { // RUN-1
	t.Parallel()
	tests := map[string]struct {
		mutate func(string) string
		field  string
		code   deployment.Code
	}{
		"template": {func(s string) string { return dropLines(s, `"kind":"template"`) }, "/roles/coder/profile/template/digest", deployment.CodeUnpinned},
		"image name": {func(s string) string {
			return strings.ReplaceAll(s, `"name":"registry.internal/agent"`, `"name":"registry.internal/other"`)
		}, "/roles/coder/profile/runtime/image", deployment.CodeUnpinned},
		"image digest": {func(s string) string { return editLines(s, `"name":"registry.internal/agent"`, otherDigest) }, "/roles/coder/profile/runtime/image", deployment.CodeMismatch},
		"harness version": {func(s string) string {
			return strings.ReplaceAll(s, `"name":"claude-code","version":"2.1.0"`, `"name":"claude-code","version":"2.1.1"`)
		}, "/roles/coder/profile/harness", deployment.CodeMismatch},
		"harness digest": {func(s string) string { return editLines(s, `"kind":"harness"`, otherDigest) }, "/roles/coder/profile/harness", deployment.CodeMismatch},
		"harness name": {func(s string) string {
			return strings.ReplaceAll(s, `"name":"claude-code"`, `"name":"other-harness"`)
		}, "/roles/coder/profile/harness", deployment.CodeUnpinned},
		"endpoint": {func(s string) string { return dropLines(s, `"kind":"endpoint"`) }, "/roles/coder/profile/endpoint/digest", deployment.CodeUnpinned},
		"tool version": {func(s string) string {
			return strings.ReplaceAll(s, `"name":"git","version":"2.47.0"`, `"name":"git","version":"2.47.1"`)
		}, "/roles/coder/profile/tools/0", deployment.CodeMismatch},
		"tool name": {func(s string) string { return dropLines(s, `"name":"go"`) }, "/roles/coder/profile/tools/1", deployment.CodeUnpinned},
		"model revision": {func(s string) string {
			return strings.ReplaceAll(s, `"version":"2026-10-01"`, `"version":"2026-10-02"`)
		}, "/roles/coder/profile/model", deployment.CodeMismatch},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBundle(t, deploymenttest.MutateManifest(tc.mutate))
			if b.Manifest == nil {
				t.Fatal("the mutated manifest does not parse")
			}
			wantProblem(t, b.Manifest.Check(b.Config), tc.field, tc.code)
			// And Verify reports it too, with no Verified.
			out := verifyBundle(t, b)
			wantProblem(t, out.Problems, tc.field, tc.code)
		})
	}
}

func TestCheck_DisconnectedRequiresEveryKind(t *testing.T) { // NFR-8
	t.Parallel()
	for _, kind := range deployment.CompleteKinds() {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			b := newBundle(t, deploymenttest.WithoutKind(kind))
			p := wantProblem(t, b.Manifest.Check(b.Config), "/components", deployment.CodeIncomplete)
			var got []string
			for _, p := range b.Manifest.Check(b.Config) {
				if p.Code == deployment.CodeIncomplete {
					got = append(got, p.Item)
				}
			}
			if !contains(got, kind) {
				t.Errorf("incomplete items = %v (first %q), want %q among them", got, p.Item, kind)
			}
		})
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestCheck_DisconnectedRequiresServiceImages(t *testing.T) { // NFR-8
	t.Parallel()
	for _, svc := range []string{deployment.ServiceKagent, deployment.ServiceAgentgateway} {
		if !contains(deployment.CompleteServices(), svc) {
			t.Errorf("CompleteServices() lacks the runtime image %s", svc)
		}
	}
	for _, svc := range deployment.CompleteServices() {
		t.Run(svc, func(t *testing.T) {
			t.Parallel()
			b := newBundle(t, deploymenttest.WithoutService(svc))
			problems := b.Manifest.Check(b.Config)
			if len(problems) != 1 || problems[0].Code != deployment.CodeIncomplete || problems[0].Item != "image/"+svc || problems[0].Field != "/components" {
				t.Errorf("problems:\n%s", joinProblems(problems))
			}
		})
	}
}

func hostedOptions(extra ...deploymenttest.Option) []deploymenttest.Option {
	opts := []deploymenttest.Option{deploymenttest.WithMode(deployment.ModeHosted)}
	for _, k := range []string{
		deployment.KindForge, deployment.KindActionsRunner, deployment.KindAction, deployment.KindChart,
		deployment.KindGitDependency, deployment.KindScannerDB, deployment.KindTestFixture,
	} {
		opts = append(opts, deploymenttest.WithoutKind(k))
	}
	for _, s := range deployment.CompleteServices() {
		opts = append(opts, deploymenttest.WithoutService(s))
	}
	return append(opts, extra...)
}

func TestCheck_HostedExemptsCompleteness(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t, hostedOptions()...)
	out := verifyBundle(t, b)
	if len(out.Problems) != 0 || out.Verified == nil {
		t.Errorf("a hosted bundle with only role pins:\n%s", joinProblems(out.Problems))
	}
}

func TestCheck_HostedRejectedForSelfHostedForge(t *testing.T) { // NFR-8
	t.Parallel()
	b := newBundle(t, hostedOptions(deploymenttest.WithInstallMutation(func(s string) string {
		return strings.Replace(s, `installation: { id: "inst-1", forge: github }`, `installation: { id: "inst-1", forge: github, forgeHosts: ["ghe.internal:443"] }`, 1)
	}))...)
	wantProblem(t, verifyBundle(t, b).Problems, "/mode", deployment.CodeModeMismatch)
}
