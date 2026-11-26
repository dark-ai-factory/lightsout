// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/runtime"
)

func hexd(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// validManifest is a small valid manifest. Its component lines are one per line so a test can replace one.
func validManifest() string {
	return `apiVersion: factory/v1alpha1
kind: DeploymentManifest
mode: disconnected
prerequisites:
  kubernetes: { minVersion: "1.31", maxVersion: "1.33" }
  apis:
    - { group: kagent.dev, version: v1alpha3, resource: agents }
    - { group: "", version: v1, resource: serviceaccounts/token }
sandbox:
  classes:
    - { name: gvisor, runtimeClassName: gvisor, handler: runsc, requiresKVM: false }
    - { name: microvm, runtimeClassName: kata-fc, handler: kata-fc, requiresKVM: true }
  workerPools: [agents]
components:
  - { kind: template, name: coder, version: "1.0.0", digest: "` + hexd("a") + `", size: 1234 }
  - { kind: image, name: registry.internal/postgres, digest: "` + hexd("b") + `", size: 900, service: postgresql }
  - { kind: model-weights, name: qwen, version: rev1, file: model-00001.safetensors, digest: "` + hexd("c") + `", size: 123 }
  - { kind: tool, name: git, version: "2.47.0", digest: "` + hexd("d") + `", size: 5 }
`
}

func mustParseManifest(t *testing.T, doc string) *deployment.Manifest {
	t.Helper()
	m, err := deployment.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return m
}

func TestParse_Valid(t *testing.T) { // RUN-1
	t.Parallel()
	m := mustParseManifest(t, validManifest())
	if m.Mode() != deployment.ModeDisconnected {
		t.Errorf("Mode = %q", m.Mode())
	}
	k := m.Kubernetes()
	if k.Min != (deployment.Version{Major: 1, Minor: 31}) || k.Max == nil || *k.Max != (deployment.Version{Major: 1, Minor: 33}) {
		t.Errorf("Kubernetes = %+v", k)
	}
	if got := k.Min.String(); got != "1.31" {
		t.Errorf("Version.String = %q", got)
	}
	wantAPIs := []deployment.API{{Group: "kagent.dev", Version: "v1alpha3", Resource: "agents"}, {Group: "", Version: "v1", Resource: "serviceaccounts/token"}}
	if diff := cmp.Diff(wantAPIs, m.APIs()); diff != "" {
		t.Errorf("APIs (-want +got):\n%s", diff)
	}
	wantClasses := []deployment.SandboxClass{
		{Name: "gvisor", RuntimeClassName: "gvisor", Handler: "runsc"},
		{Name: "microvm", RuntimeClassName: "kata-fc", Handler: "kata-fc", RequiresKVM: true},
	}
	if diff := cmp.Diff(wantClasses, m.SandboxClasses()); diff != "" {
		t.Errorf("SandboxClasses (-want +got):\n%s", diff)
	}
	if c, ok := m.SandboxClass("microvm"); !ok || c.Handler != "kata-fc" {
		t.Errorf("SandboxClass(microvm) = %+v, %v", c, ok)
	}
	if _, ok := m.SandboxClass("runc"); ok {
		t.Error("SandboxClass(runc) found")
	}
	if diff := cmp.Diff([]string{"agents"}, m.WorkerPools()); diff != "" {
		t.Errorf("WorkerPools (-want +got):\n%s", diff)
	}
	var order []string
	for _, c := range m.Components() {
		order = append(order, c.Kind+"/"+c.Name)
	}
	if diff := cmp.Diff([]string{"image/registry.internal/postgres", "model-weights/qwen", "template/coder", "tool/git"}, order); diff != "" {
		t.Errorf("Components are sorted by kind (-want +got):\n%s", diff)
	}
	for _, c := range m.Components() {
		if c.Kind == "template" && (c.Index != 0 || c.Size != 1234) {
			t.Errorf("template = %+v, want Index 0 (source position) and size 1234", c)
		}
		if c.Kind == "image" && (c.Index != 1 || c.Service != "postgresql") {
			t.Errorf("image = %+v", c)
		}
	}
}

func TestParse_Accessors_ReturnCopies(t *testing.T) { // RUN-1
	t.Parallel()
	m := mustParseManifest(t, validManifest())
	m.APIs()[0].Group = "evil"
	m.SandboxClasses()[0].Handler = "runc"
	m.WorkerPools()[0] = "evil"
	m.Components()[0].Name = "evil"
	m.Kubernetes().Max.Minor = 99
	if m.APIs()[0].Group != "kagent.dev" || m.SandboxClasses()[0].Handler != "runsc" || m.WorkerPools()[0] != "agents" ||
		m.Components()[0].Name == "evil" || m.Kubernetes().Max.Minor != 33 {
		t.Error("an accessor exposed the manifest's own storage")
	}
}

func TestParse_RejectsEach(t *testing.T) { // RUN-1, SEC-1
	t.Parallel()
	valid := validManifest()
	tool := `  - { kind: tool, name: git, version: "2.47.0", digest: "` + hexd("d") + `", size: 5 }` + "\n"
	tmpl := `  - { kind: template, name: coder, version: "1.0.0", digest: "` + hexd("a") + `", size: 1234 }` + "\n"
	tests := map[string]struct {
		doc   func() string
		field string
		code  deployment.Code
	}{
		"unknown field":    {func() string { return strings.Replace(valid, "mode: disconnected", "mode: disconnected\nextra: 1", 1) }, "/extra", deployment.CodeUnknownField},
		"unknown kind":     {func() string { return strings.Replace(valid, "kind: template", "kind: gadget", 1) }, "/components/0/kind", deployment.CodeSchema},
		"digest uppercase": {func() string { return strings.Replace(valid, hexd("a"), "sha256:"+strings.Repeat("A", 64), 1) }, "/components/0/digest", deployment.CodeSchema},
		"digest sha512":    {func() string { return strings.Replace(valid, hexd("a"), "sha512:"+strings.Repeat("a", 64), 1) }, "/components/0/digest", deployment.CodeSchema},
		"digest short":     {func() string { return strings.Replace(valid, hexd("a"), "sha256:"+strings.Repeat("a", 63), 1) }, "/components/0/digest", deployment.CodeSchema},
		"exact duplicate":  {func() string { return valid + tool }, "/components/4", deployment.CodeDuplicate},
		"same tool name and version, other digest": {func() string {
			return valid + strings.Replace(tool, hexd("d"), hexd("e"), 1)
		}, "/components/4", deployment.CodeDuplicate},
		"action version not a SHA": {func() string {
			return valid + `  - { kind: action, name: actions/checkout, version: v4, digest: "` + hexd("e") + `", size: 1 }` + "\n"
		}, "/components/4/version", deployment.CodeInvalid},
		"git-dependency version not a SHA": {func() string {
			return valid + `  - { kind: git-dependency, name: dep, version: "1.2.3", digest: "` + hexd("e") + `", size: 1 }` + "\n"
		}, "/components/4/version", deployment.CodeInvalid},
		"harness without version": {func() string {
			return valid + `  - { kind: harness, name: claude-code, digest: "` + hexd("e") + `", size: 1 }` + "\n"
		}, "/components/4/version", deployment.CodeMissing},
		"floating latest on chart": {func() string {
			return valid + `  - { kind: chart, name: factory, version: latest, digest: "` + hexd("e") + `", size: 1 }` + "\n"
		}, "/components/4/version", deployment.CodeFloating},
		"floating main on tool": {func() string { return strings.Replace(valid, `version: "2.47.0"`, "version: main", 1) }, "/components/3/version", deployment.CodeFloating},
		"@ in a name":           {func() string { return strings.Replace(valid, "name: coder", "name: coder@sha256", 1) }, "/components/0/name", deployment.CodeSchema},
		"file on a non-weights kind": {func() string {
			return strings.Replace(valid, `name: coder,`, `name: coder, file: x.bin,`, 1)
		}, "/components/0/file", deployment.CodeInvalid},
		"file with .. segment":    {func() string { return strings.Replace(valid, "file: model-00001.safetensors", "file: ../x", 1) }, "/components/2/file", deployment.CodeInvalid},
		"file with leading slash": {func() string { return strings.Replace(valid, "file: model-00001.safetensors", "file: /x", 1) }, "/components/2/file", deployment.CodeSchema},
		"service on a non-image kind": {func() string {
			return strings.Replace(valid, `name: coder,`, `name: coder, service: factory,`, 1)
		}, "/components/0/service", deployment.CodeInvalid},
		"unknown service": {func() string { return strings.Replace(valid, "service: postgresql", "service: mysql", 1) }, "/components/1/service", deployment.CodeSchema},
		"class name runc": {func() string { return strings.Replace(valid, "{ name: gvisor,", "{ name: runc,", 1) }, "/sandbox/classes/0/name", deployment.CodeSchema},
		"duplicate class": {func() string {
			return strings.Replace(valid, "{ name: microvm, runtimeClassName: kata-fc, handler: kata-fc,", "{ name: gvisor, runtimeClassName: gv2, handler: runsc,", 1)
		}, "/sandbox/classes/1/name", deployment.CodeDuplicate},
		"handler runc":        {func() string { return strings.Replace(valid, "handler: runsc", "handler: runc", 1) }, "/sandbox/classes/0/handler", deployment.CodeUnsafeSandbox},
		"handler nvidia":      {func() string { return strings.Replace(valid, "handler: runsc", "handler: nvidia", 1) }, "/sandbox/classes/0/handler", deployment.CodeUnsafeSandbox},
		"handler sysbox-runc": {func() string { return strings.Replace(valid, "handler: runsc", "handler: sysbox-runc", 1) }, "/sandbox/classes/0/handler", deployment.CodeUnsafeSandbox},
		"handler io.containerd.runc.v2": {func() string {
			return strings.Replace(valid, "handler: runsc", "handler: io.containerd.runc.v2", 1)
		}, "/sandbox/classes/0/handler", deployment.CodeUnsafeSandbox},
		"handler of the wrong class": {func() string {
			return strings.Replace(valid, "handler: kata-fc, requiresKVM", "handler: runsc, requiresKVM", 1)
		}, "/sandbox/classes/1/handler", deployment.CodeUnsafeSandbox},
		"handler with a dot": {func() string { return strings.Replace(valid, "handler: kata-fc", "handler: kata.fc", 1) }, "/sandbox/classes/1/handler", deployment.CodeUnsafeSandbox},
		"shared runtimeClassName": {func() string { // RUN-2
			return strings.Replace(valid, "runtimeClassName: kata-fc", "runtimeClassName: gvisor", 1)
		}, "/sandbox/classes/1/runtimeClassName", deployment.CodeDuplicate},
		"microvm without requiresKVM": {func() string { // RUN-2
			return strings.Replace(valid, "handler: kata-fc, requiresKVM: true", "handler: kata-fc, requiresKVM: false", 1)
		}, "/sandbox/classes/1/requiresKVM", deployment.CodeInvalid},
		"missing requiresKVM": {func() string { return strings.Replace(valid, ", requiresKVM: false", "", 1) }, "/sandbox/classes/0", deployment.CodeSchema},
		"min above max": {func() string {
			return strings.Replace(valid, `minVersion: "1.31", maxVersion: "1.33"`, `minVersion: "1.34", maxVersion: "1.33"`, 1)
		}, "/prerequisites/kubernetes", deployment.CodeInvalid},
		"bad version":    {func() string { return strings.Replace(valid, `minVersion: "1.31"`, `minVersion: "v1.31"`, 1) }, "/prerequisites/kubernetes/minVersion", deployment.CodeSchema},
		"group core":     {func() string { return strings.Replace(valid, `group: ""`, "group: core", 1) }, "/prerequisites/apis/1/group", deployment.CodeInvalid},
		"no workerPools": {func() string { return strings.Replace(valid, "workerPools: [agents]", "workerPools: []", 1) }, "/sandbox/workerPools", deployment.CodeSchema},
		"duplicate workerPool": {func() string {
			return strings.Replace(valid, "workerPools: [agents]", "workerPools: [agents, agents]", 1)
		}, "/sandbox/workerPools/1", deployment.CodeDuplicate},
		"4097 components": {func() string {
			var b strings.Builder
			b.WriteString(strings.Replace(valid, tmpl, "", 1))
			b.WriteString(tmpl)
			for i := range 4096 {
				b.WriteString(`  - { kind: tool, name: t` + strings.Repeat("x", 0) + strconv.Itoa(i) + `, version: "1.0.0", digest: "` + hexd("e") + `", size: 1 }` + "\n")
			}
			return b.String()
		}, "/components", deployment.CodeSchema},
		"anchor and alias": {func() string {
			return strings.Replace(valid, "mode: disconnected", "mode: &m disconnected\nother: *m", 1)
		}, "/mode", deployment.CodeUnsafeYAML},
		"over 2 MiB":           {func() string { return valid + "# " + strings.Repeat("x", 2<<20) + "\n" }, "", deployment.CodeTooLarge},
		"size negative":        {func() string { return strings.Replace(valid, "size: 1234", "size: -1", 1) }, "/components/0/size", deployment.CodeSchema},
		"size above the limit": {func() string { return strings.Replace(valid, "size: 1234", "size: 1125899906842625", 1) }, "/components/0/size", deployment.CodeSchema},
		"size missing":         {func() string { return strings.Replace(valid, ", size: 1234", "", 1) }, "/components/0", deployment.CodeSchema},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := deployment.Parse([]byte(tc.doc()))
			var ve *deployment.ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("Parse err = %v, want a *ValidationError", err)
			}
			for _, p := range ve.Problems {
				if p.Field == tc.field && p.Code == tc.code {
					return
				}
			}
			t.Errorf("no problem %s at %q in %v", tc.code, tc.field, ve.Problems)
		})
	}
}

func TestParse_DuplicateAPI(t *testing.T) { // RUN-1
	t.Parallel()
	doc := strings.Replace(validManifest(), "    - { group: \"\", version: v1, resource: serviceaccounts/token }", "    - { group: kagent.dev, version: v1alpha3, resource: agents }", 1)
	_, err := deployment.Parse([]byte(doc))
	var ve *deployment.ValidationError
	if !errors.As(err, &ve) || len(ve.Problems) != 1 || ve.Problems[0].Field != "/prerequisites/apis/1" || ve.Problems[0].Code != deployment.CodeDuplicate {
		t.Errorf("err = %v", err)
	}
}

func TestParse_AllowsSameImageTwoDigestsAndShardedWeights(t *testing.T) { // RUN-1
	t.Parallel()
	doc := validManifest() +
		`  - { kind: image, name: registry.internal/postgres, digest: "` + hexd("e") + `", size: 1, service: postgresql }` + "\n" +
		`  - { kind: model-weights, name: qwen, version: rev1, file: model-00002.safetensors, digest: "` + hexd("f") + `", size: 1 }` + "\n"
	m := mustParseManifest(t, doc)
	if n := len(m.Components()); n != 6 {
		t.Errorf("%d components, want 6", n)
	}
	// Shards sharing a name and version need distinct, non-empty files.
	noFile := strings.Replace(doc, "file: model-00002.safetensors, ", "", 1)
	if _, err := deployment.Parse([]byte(noFile)); err == nil {
		t.Error("a shard without a file next to another shard parsed")
	}
	sameFile := strings.Replace(doc, "model-00002.safetensors", "model-00001.safetensors", 1)
	if _, err := deployment.Parse([]byte(sameFile)); err == nil {
		t.Error("two shards with one file name parsed")
	}
}

func TestParse_AcceptsModelRevisionShape(t *testing.T) { // RUN-1
	t.Parallel()
	rev := hexd("1")
	if len(rev) != 71 {
		t.Fatalf("revision is %d characters", len(rev))
	}
	doc := strings.Replace(validManifest(), "version: rev1", "version: "+rev, 1)
	m := mustParseManifest(t, doc)
	for _, c := range m.Components() {
		if c.Kind == "model-weights" && c.Version != rev {
			t.Errorf("version = %q", c.Version)
		}
	}
}

func TestParse_DigestIsOfExactBytes(t *testing.T) { // RUN-1
	t.Parallel()
	doc := validManifest()
	sum := sha256.Sum256([]byte(doc))
	want := "sha256:" + hex.EncodeToString(sum[:])
	if got := mustParseManifest(t, doc).Digest(); got != want {
		t.Errorf("Digest = %s, want %s", got, want)
	}
	if got := mustParseManifest(t, doc+"# note\n").Digest(); got == want {
		t.Error("a comment did not change the digest")
	}
}

func TestSandboxHandler_Allowlist(t *testing.T) { // RUN-2
	t.Parallel()
	tests := []struct {
		class, handler string
		want           bool
	}{
		{"gvisor", "runsc", true},
		{"gvisor", "gvisor", true},
		{"microvm", "kata", true},
		{"microvm", "kata-fc", true},
		{"microvm", "kata-qemu-snp", true},
		{"gvisor", "kata", false},
		{"microvm", "runsc", false},
		{"gvisor", "runc", false},
		{"gvisor", "crun", false},
		{"gvisor", "youki", false},
		{"gvisor", "nvidia", false},
		{"gvisor", "sysbox-runc", false},
		{"gvisor", "io.containerd.runc.v2", false},
		{"gvisor", "runc-v2", false},
		{"gvisor", "", false},
		{"microvm", "", false},
		{"microvm", "kata-", false},
		{"microvm", "kata-runc", false},
		{"microvm", "kata-crun", false},
		{"microvm", "kata-plain-container", false},
		{"microvm", "kata-clh", true},
		{"microvm", "kata-dragonball", true},
		{"microvm", "kata-qemu", true},
		{"microvm", "kata-qemu-tdx", true},
		{"microvm", "kata-qemu-sev", true},
		{"microvm", "kata-qemu-se", true},
		{"microvm", "Kata", false},
		{"microvm", "katas", false},
		{"runc", "runc", false},
		{"", "runsc", false},
	}
	for _, tc := range tests {
		if got := deployment.SandboxHandler(tc.class, tc.handler); got != tc.want {
			t.Errorf("SandboxHandler(%q, %q) = %v, want %v", tc.class, tc.handler, got, tc.want)
		}
	}
}

func TestSandboxClassNamesMatchRuntime(t *testing.T) { // RUN-2
	t.Parallel()
	if deployment.ClassGVisor != string(runtime.IsolationGVisor) || deployment.ClassMicroVM != string(runtime.IsolationMicroVM) {
		t.Errorf("class names %q and %q differ from the runtime's isolations %q and %q",
			deployment.ClassGVisor, deployment.ClassMicroVM, runtime.IsolationGVisor, runtime.IsolationMicroVM)
	}
}
