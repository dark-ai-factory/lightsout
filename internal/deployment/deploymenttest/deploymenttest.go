// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

// Package deploymenttest builds, for tests, a complete offline bundle for an install config: the blobs every role
// pins, a deployment manifest that lists them, and a signed qualification record per role, all in one directory that
// is both a [deployment.Mirror] and an [install.QualificationStore]. Everything is deterministic.
package deploymenttest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/catalog"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/install/installtest"
)

// Revision is the install revision of every bundle's Config.
const Revision = "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"

// Bundle is the result of [NewBundle].
type Bundle struct {
	// Dir holds sha256/<hex> files: the mirror blobs and the qualification records.
	Dir string
	// InstallYAML is the install file with the bundle's digests.
	InstallYAML []byte
	// Config is the parsed install with [Revision].
	Config *install.Config
	// Manifest is the parsed deployment manifest.
	Manifest *deployment.Manifest
	// ManifestDigest is the digest the install pins.
	ManifestDigest string

	images map[string]imageBlobs // by role
}

type imageBlobs struct {
	manifest string
	config   string
	layers   []string
}

// Open returns the bundle's directory as a mirror and as a qualification store, closed when the test ends.
func (b Bundle) Open(tb testing.TB) (*deployment.MirrorDir, *install.QualificationDir) {
	tb.Helper()
	m, err := deployment.OpenMirrorDir(b.Dir)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = m.Close() })
	q, err := install.OpenQualificationDir(b.Dir)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = q.Close() })
	return m, q
}

// ImageLayerDigests returns the digests of the layers of the image role pins.
func (b Bundle) ImageLayerDigests(role string) []string { return slices.Clone(b.images[role].layers) }

// ImageConfigDigest returns the digest of the config blob of the image role pins.
func (b Bundle) ImageConfigDigest(role string) string { return b.images[role].config }

// blobPath is where the blob with digest lives.
func (b Bundle) blobPath(digest string) string {
	return filepath.Join(b.Dir, "sha256", strings.TrimPrefix(digest, "sha256:"))
}

// DropBlob removes a blob from the mirror.
func (b Bundle) DropBlob(tb testing.TB, digest string) {
	tb.Helper()
	if err := os.Remove(b.blobPath(digest)); err != nil {
		tb.Fatal(err)
	}
}

// CorruptBlob changes the first byte of a blob and keeps its size.
func (b Bundle) CorruptBlob(tb testing.TB, digest string) {
	tb.Helper()
	data, err := os.ReadFile(b.blobPath(digest))
	if err != nil {
		tb.Fatal(err)
	}
	if len(data) == 0 {
		tb.Fatalf("blob %s is empty", digest)
	}
	data[0] ^= 0xff
	if err := os.WriteFile(b.blobPath(digest), data, 0o600); err != nil { //nolint:gosec // a test helper: the digest names a blob in the bundle's own temporary directory
		tb.Fatal(err)
	}
}

// Option changes what [NewBundle] builds.
type Option func(*options)

type options struct {
	mode           deployment.Mode
	withoutKinds   []string
	withoutService []string
	classes        []deployment.SandboxClass
	pools          []string
	mutateManifest func(string) string
	mutateInstall  func(string) string
	mutateImage    func([]byte) []byte
	corrupt, drop  []string
}

// WithMode sets the manifest's mode.
func WithMode(m deployment.Mode) Option { return func(o *options) { o.mode = m } }

// WithoutKind leaves every component of kind out of the manifest, role pins included.
func WithoutKind(kind string) Option {
	return func(o *options) { o.withoutKinds = append(o.withoutKinds, kind) }
}

// WithoutService leaves the image components of service out of the manifest.
func WithoutService(service string) Option {
	return func(o *options) { o.withoutService = append(o.withoutService, service) }
}

// WithSandbox replaces the manifest's sandbox classes and worker pools.
func WithSandbox(classes []deployment.SandboxClass, pools []string) Option {
	return func(o *options) { o.classes, o.pools = slices.Clone(classes), slices.Clone(pools) }
}

// MutateManifest rewrites the manifest text. The bundle then pins the new manifest's digest and re-signs every role's
// record, because the manifest digest is part of every tuple.
func MutateManifest(f func(string) string) Option { return func(o *options) { o.mutateManifest = f } }

// WithInstallMutation rewrites the install text before it is parsed, for example to add forgeHosts.
func WithInstallMutation(f func(string) string) Option {
	return func(o *options) { o.mutateInstall = f }
}

// MutateImageManifest rewrites the bytes of the image blob role pins before they are hashed: the pin, the component
// and its size follow, so the result is a consistent bundle whose image blob is whatever f returns.
func MutateImageManifest(f func([]byte) []byte) Option { return func(o *options) { o.mutateImage = f } }

// CorruptBlob corrupts the blob with digest at the end of the build. A digest that a role pinned in the input install
// is mapped to what the bundle made of it.
func CorruptBlob(digest string) Option {
	return func(o *options) { o.corrupt = append(o.corrupt, digest) }
}

// DropBlob removes the blob with digest at the end of the build. See [CorruptBlob].
func DropBlob(digest string) Option { return func(o *options) { o.drop = append(o.drop, digest) } }

type component struct {
	Kind    string
	Name    string
	Version string
	File    string
	Service string
	Digest  string
	Size    int
}

// flow renders c as a one-line JSON object, which is a YAML flow mapping too. The values are ASCII, so strconv.Quote
// is valid JSON.
func (c component) flow() string {
	var b strings.Builder
	b.WriteString(`{"kind":` + strconv.Quote(c.Kind) + `,"name":` + strconv.Quote(c.Name))
	for _, f := range []struct{ key, val string }{{"version", c.Version}, {"file", c.File}, {"service", c.Service}} {
		if f.val != "" {
			b.WriteString(`,"` + f.key + `":` + strconv.Quote(f.val))
		}
	}
	b.WriteString(`,"digest":` + strconv.Quote(c.Digest) + `,"size":` + strconv.Itoa(c.Size) + `}`)
	return b.String()
}

type builder struct {
	tb      testing.TB
	dir     string
	comps   []component
	seen    map[component]bool
	written map[string][]byte
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (b *builder) blob(data []byte) string {
	b.tb.Helper()
	d := digestOf(data)
	if err := os.MkdirAll(filepath.Join(b.dir, "sha256"), 0o700); err != nil {
		b.tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.dir, "sha256", strings.TrimPrefix(d, "sha256:")), data, 0o600); err != nil {
		b.tb.Fatal(err)
	}
	b.written[d] = data
	return d
}

func (b *builder) add(c component) {
	if !b.seen[c] {
		b.seen[c] = true
		b.comps = append(b.comps, c)
	}
}

// addBlob writes a blob and adds its component.
func (b *builder) addBlob(c component, content string) string {
	b.tb.Helper()
	c.Digest = b.blob([]byte(content))
	c.Size = len(content)
	b.add(c)
	return c.Digest
}

// ociImage writes a minimal OCI image manifest with a config and one layer, and returns its blobs.
func (b *builder) ociImage(seed string, mutate func([]byte) []byte) imageBlobs {
	b.tb.Helper()
	var ib imageBlobs
	cfg := []byte(`{"architecture":"amd64","os":"linux","seed":` + strconv.Quote(seed) + `}`)
	layer := []byte("layer of " + seed)
	ib.config = b.blob(cfg)
	ib.layers = []string{b.blob(layer)}
	manifestBytes := []byte(fmt.Sprintf(
		`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":%q,"size":%d}]}`,
		ib.config, len(cfg), ib.layers[0], len(layer)))
	if mutate != nil {
		manifestBytes = mutate(manifestBytes)
	}
	ib.manifest = b.blob(manifestBytes)
	return ib
}

// commit returns 40 hex digits derived from text.
func commit(text string) string { return strings.TrimPrefix(digestOf([]byte(text)), "sha256:")[:40] }

// rolePins writes the blobs the roles pin and adds their components. It returns the map from each placeholder digest of
// the input install to the digest of its blob, and the image of each role.
func (b *builder) rolePins(cfg *install.Config, mutateImage func([]byte) []byte) (map[string]string, map[string]imageBlobs) {
	b.tb.Helper()
	repl := map[string]string{}
	kinds := map[string]string{}
	use := func(placeholder, kind string) {
		if prev, ok := kinds[placeholder]; ok && prev != kind {
			b.tb.Fatalf("deploymenttest: digest %s is pinned as both %s and %s", placeholder, prev, kind)
		}
		kinds[placeholder] = kind
	}
	images := map[string]imageBlobs{}
	byPlaceholder := map[string]imageBlobs{}
	for _, name := range cfg.Roles() {
		r, _ := cfg.Role(name)
		p := r.Profile
		imgName, imgDigest, ok := strings.Cut(p.Runtime.Image, "@")
		if !ok {
			b.tb.Fatalf("deploymenttest: role %s image %q has no digest", name, p.Runtime.Image)
		}
		use(p.Template.Digest, "template")
		use(p.Harness.Digest, "harness")
		use(p.Endpoint.Digest, "endpoint")
		use(imgDigest, "image")

		if _, done := repl[p.Template.Digest]; !done {
			if tmpl, found := catalogTemplate(b.tb, p.Template.Digest); found {
				// A pin of a real catalog template: the mirror holds the template's own blob, at its own digest.
				repl[p.Template.Digest] = b.addBlob(component{Kind: deployment.KindTemplate, Name: tmpl.Name(), Version: tmpl.Version()}, string(tmpl.Blob()))
			}
		}
		if _, done := repl[p.Template.Digest]; !done {
			repl[p.Template.Digest] = b.addBlob(component{Kind: deployment.KindTemplate, Name: "template-" + strings.TrimPrefix(digestOf([]byte(p.Template.Digest)), "sha256:")[:12]}, "template blob "+p.Template.Digest)
		}
		if _, done := repl[p.Endpoint.Digest]; !done {
			repl[p.Endpoint.Digest] = b.addBlob(component{Kind: deployment.KindEndpoint, Name: "endpoint-" + strings.TrimPrefix(digestOf([]byte(p.Endpoint.Digest)), "sha256:")[:12]}, "endpoint blob "+p.Endpoint.Digest)
		}
		if _, done := repl[p.Harness.Digest]; !done {
			repl[p.Harness.Digest] = b.addBlob(component{Kind: deployment.KindHarness, Name: p.Harness.Name, Version: p.Harness.Version}, "harness blob "+p.Harness.Digest)
		}
		ib, done := byPlaceholder[imgDigest]
		if !done {
			ib = b.ociImage(imgDigest, mutateImage)
			byPlaceholder[imgDigest] = ib
			repl[imgDigest] = ib.manifest
		}
		images[name] = ib
		b.add(component{Kind: deployment.KindImage, Name: imgName, Digest: ib.manifest, Size: len(b.written[ib.manifest])})
		for _, tl := range p.Tools {
			b.addBlob(component{Kind: deployment.KindTool, Name: tl.Name, Version: tl.Version}, "tool blob "+tl.Name+" "+tl.Version)
		}
		b.addBlob(component{Kind: deployment.KindModelWeights, Name: p.Model.Name, Version: p.Model.Revision, File: "model-00001.safetensors"},
			"model weights "+p.Model.Name+" "+p.Model.Revision)
	}
	return repl, images
}

// extras adds one component of each kind a disconnected installation needs that no role pins, and the service images.
func (b *builder) extras() {
	b.tb.Helper()
	for _, c := range []component{
		{Kind: deployment.KindForge, Name: "forge", Version: "1.0.0"},
		{Kind: deployment.KindActionsRunner, Name: "actions-runner", Version: "2.320.0"},
		{Kind: deployment.KindAction, Name: "actions/checkout", Version: commit("action")},
		{Kind: deployment.KindChart, Name: "factory", Version: "0.1.0"},
		{Kind: deployment.KindGitDependency, Name: "example.com/dependency", Version: commit("git-dependency")},
		{Kind: deployment.KindScannerDB, Name: "scanner-db", Version: "2026.11.1"},
		{Kind: deployment.KindTestFixture, Name: "fixtures", Version: "1.0.0"},
	} {
		b.addBlob(c, "blob "+c.Kind+" "+c.Name+" "+c.Version)
	}
	for _, svc := range deployment.CompleteServices() {
		ib := b.ociImage("service "+svc, nil)
		b.add(component{Kind: deployment.KindImage, Name: "registry.internal/" + svc, Service: svc, Digest: ib.manifest, Size: len(b.written[ib.manifest])})
	}
}

// manifestText renders the manifest of the components that the options keep.
func (b *builder) manifestText(o *options) string {
	var mf strings.Builder
	mf.WriteString("apiVersion: factory/v1alpha1\nkind: DeploymentManifest\nmode: " + string(o.mode) + "\n")
	mf.WriteString("prerequisites:\n  kubernetes: { minVersion: \"1.31\", maxVersion: \"1.33\" }\n  apis:\n")
	mf.WriteString("    - { group: kagent.dev, version: v1alpha3, resource: agents }\n")
	mf.WriteString("    - { group: \"\", version: v1, resource: serviceaccounts/token }\n")
	classes := o.classes
	if classes == nil {
		classes = []deployment.SandboxClass{
			{Name: deployment.ClassGVisor, RuntimeClassName: "gvisor", Handler: "runsc"},
			{Name: deployment.ClassMicroVM, RuntimeClassName: "kata-fc", Handler: "kata-fc", RequiresKVM: true},
		}
	}
	pools := o.pools
	if pools == nil {
		pools = []string{"agents"}
	}
	mf.WriteString("sandbox:\n  classes:\n")
	for _, c := range classes {
		fmt.Fprintf(&mf, "    - { name: %s, runtimeClassName: %s, handler: %s, requiresKVM: %t }\n",
			strconv.Quote(c.Name), strconv.Quote(c.RuntimeClassName), strconv.Quote(c.Handler), c.RequiresKVM)
	}
	quoted := make([]string, len(pools))
	for i, p := range pools {
		quoted[i] = strconv.Quote(p)
	}
	mf.WriteString("  workerPools: [" + strings.Join(quoted, ", ") + "]\ncomponents:\n")
	for _, c := range b.comps {
		if slices.Contains(o.withoutKinds, c.Kind) || (c.Service != "" && slices.Contains(o.withoutService, c.Service)) {
			continue
		}
		mf.WriteString("  - " + c.flow() + "\n")
	}
	return mf.String()
}

// NewBundle builds the bundle for installYAML in a fresh directory under t.TempDir().
//
// It collects the distinct template, image, harness and endpoint digests the roles pin and writes a deterministic blob
// for each, and rewrites the install to the digests of those blobs (an image pin points at a minimal OCI image
// manifest with a config and one layer, all in the mirror). It emits a component for every role pin, one of each kind
// a disconnected install needs, and the service images, writes and pins the manifest, and signs a pass record for
// every role with installtest.NewSigner("q1", "fixture"). The install config in the bundle carries [Revision].
func NewBundle(tb testing.TB, installYAML []byte, opts ...Option) Bundle {
	tb.Helper()
	o := options{mode: deployment.ModeDisconnected}
	for _, opt := range opts {
		opt(&o)
	}
	text := string(installYAML)
	if o.mutateInstall != nil {
		text = o.mutateInstall(text)
	}
	cfg0, err := install.Parse([]byte(text))
	if err != nil {
		tb.Fatalf("deploymenttest: parse install: %v", err)
	}

	b := &builder{tb: tb, dir: tb.TempDir(), seen: map[component]bool{}, written: map[string][]byte{}}
	repl, images := b.rolePins(cfg0, o.mutateImage)
	b.extras()
	manifestText := b.manifestText(&o)
	if o.mutateManifest != nil {
		manifestText = o.mutateManifest(manifestText)
	}
	out := Bundle{Dir: b.dir, images: images, ManifestDigest: b.blob([]byte(manifestText))}

	pairs := []string{cfg0.DeploymentManifest(), out.ManifestDigest}
	for old, d := range repl {
		pairs = append(pairs, old, d)
	}
	text = b.signRoles(strings.NewReplacer(pairs...).Replace(text))
	out.InstallYAML = []byte(text)
	cfg, err := install.Parse(out.InstallYAML)
	if err != nil {
		tb.Fatalf("deploymenttest: parse final install: %v", err)
	}
	if out.Config, err = cfg.WithRevision(Revision); err != nil {
		tb.Fatal(err)
	}
	// A manifest that the test mutated into something invalid is the test's business: leave Manifest nil.
	if m, perr := deployment.Parse([]byte(manifestText)); perr == nil {
		out.Manifest = m
	}

	resolve := func(d string) string {
		if n, ok := repl[d]; ok {
			return n
		}
		return d
	}
	for _, d := range o.corrupt {
		out.CorruptBlob(tb, resolve(d))
	}
	for _, d := range o.drop {
		out.DropBlob(tb, resolve(d))
	}
	return out
}

// signRoles signs a pass record for every role's tuple in the install text and returns the text with each role's
// qualification pointing at its record.
func (b *builder) signRoles(text string) string {
	b.tb.Helper()
	cfg, err := install.Parse([]byte(text))
	if err != nil {
		b.tb.Fatalf("deploymenttest: parse rewritten install: %v", err)
	}
	signer := installtest.NewSigner("q1", "fixture")
	var pairs []string
	for _, name := range cfg.Roles() {
		r, _ := cfg.Role(name)
		data, d := installtest.Encode(signer.Record(r.TupleDigest(), install.ResultPass))
		b.blob(data)
		pairs = append(pairs, r.Qualification, d)
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// catalogTemplate returns the catalog template with digest, if there is one.
func catalogTemplate(tb testing.TB, digest string) (catalog.Template, bool) {
	tb.Helper()
	cat, err := catalog.New()
	if err != nil {
		tb.Fatalf("deploymenttest: catalog: %v", err)
	}
	return cat.Template(digest)
}
