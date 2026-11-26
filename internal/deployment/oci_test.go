// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
)

// imageField returns the field of the component the roles' image pin resolves to.
func imageField(t *testing.T, b deploymenttest.Bundle) string {
	t.Helper()
	coder, _ := b.Config.Role("coder")
	_, digest, _ := strings.Cut(coder.Profile.Runtime.Image, "@")
	for _, c := range b.Manifest.Components() {
		if c.Kind == deployment.KindImage && c.Digest == digest {
			return "/components/" + strconv.Itoa(c.Index)
		}
	}
	t.Fatal("no image component for the coder's image")
	return ""
}

func TestVerify_OCIImageMissingLayerFails(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	layers := b.ImageLayerDigests("coder")
	if len(layers) != 1 {
		t.Fatalf("layers = %v", layers)
	}
	b.DropBlob(t, layers[0])
	p := wantProblem(t, verifyBundle(t, b).Problems, imageField(t, b), deployment.CodeImageBlobMissing)
	if p.Item != layers[0] {
		t.Errorf("Item = %q, want the layer digest %q", p.Item, layers[0])
	}
}

func TestVerify_OCIImageTamperedConfigFails(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	cfg := b.ImageConfigDigest("coder")
	b.CorruptBlob(t, cfg)
	p := wantProblem(t, verifyBundle(t, b).Problems, imageField(t, b), deployment.CodeImageBlobMismatch)
	if p.Item != cfg {
		t.Errorf("Item = %q, want the config digest %q", p.Item, cfg)
	}
}

func TestVerify_OCIImageNotAManifest(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte("hello") }))
	out := verifyBundle(t, b)
	wantProblem(t, out.Problems, imageField(t, b), deployment.CodeImageInvalid)
	for _, p := range out.Problems {
		if p.Code == deployment.CodeSizeMismatch || p.Code == deployment.CodeDigestMismatch {
			t.Errorf("the blob was resized correctly, but: %s", p)
		}
	}
}

func TestVerify_OCIImageInvalidShapes(t *testing.T) { // RUN-1, SEC-1
	t.Parallel()
	const manifestType = "application/vnd.oci.image.manifest.v1+json"
	missing := hexd("9")
	tests := map[string]string{
		"not json":             `{"mediaType":`,
		"unknown media type":   `{"mediaType":"application/x-tar"}`,
		"no config":            `{"schemaVersion":2,"mediaType":"` + manifestType + `"}`,
		"descriptor urls":      fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1,"urls":["https://x.example/blob"]},"layers":[]}`, manifestType, missing),
		"bad descriptor":       fmt.Sprintf(`{"mediaType":%q,"config":{"digest":"sha512:abc","size":1},"layers":[]}`, manifestType),
		"negative size":        fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":-1},"layers":[]}`, manifestType, missing),
		"size above limit":     fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1125899906842625},"layers":[]}`, manifestType, missing),
		"too many descriptors": manyDescriptors(),
	}
	for name, doc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
			wantProblem(t, verifyBundle(t, b).Problems, imageField(t, b), deployment.CodeImageInvalid)
		})
	}
}

// manyDescriptors returns an index that lists more descriptors than an image may have.
func manyDescriptors() string {
	child := `{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"` + hexd("9") + `","size":1},`
	return `{"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Repeat(child, 1030) + child[:len(child)-1] + `]}`
}

func TestVerify_OCIIndexChildMissing(t *testing.T) { // RUN-1
	t.Parallel()
	child := hexd("9")
	doc := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":10}]}`, child)
	b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
	p := wantProblem(t, verifyBundle(t, b).Problems, imageField(t, b), deployment.CodeImageBlobMissing)
	if p.Item != child {
		t.Errorf("Item = %q, want %q", p.Item, child)
	}
}

func TestVerify_OCIIndexResolvesChildren(t *testing.T) { // RUN-1
	t.Parallel()
	// The index points at the manifest the bundle wrote for a service image, which is in the mirror with its closure.
	plain := newBundle(t)
	var svcImage deployment.Component
	for _, c := range plain.Manifest.Components() {
		if c.Kind == deployment.KindImage && c.Service == deployment.ServiceRegistry {
			svcImage = c
		}
	}
	doc := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":%d}]}`, svcImage.Digest, svcImage.Size)
	b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
	if out := verifyBundle(t, b); len(out.Problems) != 0 {
		t.Errorf("problems:\n%s", joinProblems(out.Problems))
	}
}

// openCounter wraps the bundle's mirror: it counts the Opens of each digest and, if swap has an entry for a digest,
// serves that content on every Open after the first. A Verify that reads an image manifest twice decodes the swap.
type openCounter struct {
	inner deployment.Mirror
	swap  map[string][]byte

	mu    sync.Mutex
	opens map[string]int
}

func newOpenCounter(inner deployment.Mirror, swap map[string][]byte) *openCounter {
	return &openCounter{inner: inner, swap: swap, opens: map[string]int{}}
}

func (o *openCounter) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	o.mu.Lock()
	o.opens[digest]++
	n := o.opens[digest]
	o.mu.Unlock()
	if data, ok := o.swap[digest]; ok && n > 1 {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return o.inner.Open(ctx, digest)
}

func (o *openCounter) count(digest string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opens[digest]
}

func blobSize(t *testing.T, b deploymenttest.Bundle, digest string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(b.Dir, "sha256", strings.TrimPrefix(digest, "sha256:")))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// swappedManifest is a manifest of config that has no layers: what a TOCTOU swap would serve in place of a genuine one.
func swappedManifest(config string, size int64) []byte {
	return []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q,"size":%d},"layers":[]}`, config, size))
}

func verifyWith(t *testing.T, b deploymenttest.Bundle, wrap func(deployment.Mirror) deployment.Mirror) deployment.Outcome {
	t.Helper()
	m, q := b.Open(t)
	out, err := deployment.Verify(t.Context(), b.Config, wrap(m), q)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return out
}

func TestVerify_OCIManifestSwappedBetweenReadsFails(t *testing.T) { // RUN-1, SEC-11
	t.Parallel()
	b := newBundle(t)
	field := imageField(t, b)
	coder, _ := b.Config.Role("coder")
	_, manifest, _ := strings.Cut(coder.Profile.Runtime.Image, "@")
	cfg := b.ImageConfigDigest("coder")
	b.DropBlob(t, b.ImageLayerDigests("coder")[0])
	swap := map[string][]byte{manifest: swappedManifest(cfg, blobSize(t, b, cfg))}

	out := verifyWith(t, b, func(m deployment.Mirror) deployment.Mirror { return newOpenCounter(m, swap) })
	if out.Verified != nil {
		t.Error("Verified is set although the image's layer is not in the mirror")
	}
	wantProblem(t, out.Problems, field, deployment.CodeImageBlobMissing)
}

func TestVerify_OCIIndexChildSwappedBetweenReadsFails(t *testing.T) { // RUN-1, SEC-11
	t.Parallel()
	plain := newBundle(t)
	var svc deployment.Component
	for _, c := range plain.Manifest.Components() {
		if c.Kind == deployment.KindImage && c.Service == deployment.ServiceRegistry {
			svc = c
		}
	}
	doc := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":%d}]}`, svc.Digest, svc.Size)
	b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
	// The child's only layer, which ociImage derived from the service name.
	layer := sha256.Sum256([]byte("layer of service " + deployment.ServiceRegistry))
	b.DropBlob(t, "sha256:"+hex.EncodeToString(layer[:]))
	cfgSum := sha256.Sum256([]byte(`{"architecture":"amd64","os":"linux","seed":"service ` + deployment.ServiceRegistry + `"}`))
	cfg := "sha256:" + hex.EncodeToString(cfgSum[:])
	swap := map[string][]byte{svc.Digest: swappedManifest(cfg, blobSize(t, b, cfg))}

	out := verifyWith(t, b, func(m deployment.Mirror) deployment.Mirror { return newOpenCounter(m, swap) })
	if out.Verified != nil {
		t.Error("Verified is set although the child's layer is not in the mirror")
	}
	wantProblem(t, out.Problems, imageField(t, b), deployment.CodeImageBlobMissing)
}

func TestVerify_OCIEachManifestOpenedOnce(t *testing.T) { // RUN-1, SEC-11
	t.Parallel()
	plain := newBundle(t)
	var svc deployment.Component
	for _, c := range plain.Manifest.Components() {
		if c.Kind == deployment.KindImage && c.Service == deployment.ServiceRegistry {
			svc = c
		}
	}
	doc := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":%d}]}`, svc.Digest, svc.Size)
	for name, opts := range map[string][]deploymenttest.Option{
		"manifests": nil,
		"index":     {deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) })},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBundle(t, opts...)
			var counter *openCounter
			out := verifyWith(t, b, func(m deployment.Mirror) deployment.Mirror {
				counter = newOpenCounter(m, nil)
				return counter
			})
			if len(out.Problems) != 0 {
				t.Fatalf("problems:\n%s", joinProblems(out.Problems))
			}
			images := 0
			for _, c := range out.Manifest.Components() {
				if c.Kind != deployment.KindImage {
					continue
				}
				images++
				// In the index case the registry image is also a child of the coder's index: once per reference.
				want := 1
				if name == "index" && c.Digest == svc.Digest {
					want = 2
				}
				if n := counter.count(c.Digest); n != want {
					t.Errorf("image %s was opened %d times, want %d", c.Digest, n, want)
				}
			}
			if images == 0 {
				t.Fatal("no image components")
			}
		})
	}
}

func TestVerify_OCIImageAboveManifestLimitNotRead(t *testing.T) { // RUN-1, SEC-1, SEC-11
	t.Parallel()
	plain := newBundle(t)
	coder, _ := plain.Config.Role("coder")
	_, digest, _ := strings.Cut(coder.Profile.Runtime.Image, "@")
	var size int
	for _, c := range plain.Manifest.Components() {
		if c.Kind == deployment.KindImage && c.Digest == digest {
			size = int(c.Size)
		}
	}
	old := fmt.Sprintf(`"digest":%q,"size":%d`, digest, size)
	b := newBundle(t, deploymenttest.MutateManifest(func(s string) string {
		if !strings.Contains(s, old) {
			t.Fatalf("manifest has no %s", old)
		}
		return strings.ReplaceAll(s, old, fmt.Sprintf(`"digest":%q,"size":%d`, digest, 5<<20))
	}))
	var counter *openCounter
	out := verifyWith(t, b, func(m deployment.Mirror) deployment.Mirror {
		counter = newOpenCounter(m, nil)
		return counter
	})
	p := wantProblem(t, out.Problems, imageField(t, b), deployment.CodeImageInvalid)
	if !strings.Contains(p.Message, "larger than") {
		t.Errorf("Message = %q, want it to say larger than", p.Message)
	}
	if n := counter.count(digest); n != 0 {
		t.Errorf("the oversized image blob was opened %d times, want 0", n)
	}
}

func TestVerify_OCIImageJSONStrictness(t *testing.T) { // RUN-1, SEC-1
	t.Parallel()
	const (
		manifestType = "application/vnd.oci.image.manifest.v1+json"
		indexType    = "application/vnd.oci.image.index.v1+json"
	)
	cfgDigest := hexd("9")
	tests := map[string]struct {
		doc     string
		invalid bool
	}{
		"duplicate layers key": {
			fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1},"layers":[],"layers":[]}`, manifestType, cfgDigest), true,
		},
		"manifest with manifests": {
			fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1},"layers":[],"manifests":[]}`, manifestType, cfgDigest), true,
		},
		"index with layers": {
			fmt.Sprintf(`{"mediaType":%q,"manifests":[],"layers":[]}`, indexType), true,
		},
		"index with config": {
			fmt.Sprintf(`{"mediaType":%q,"manifests":[],"config":{"digest":%q,"size":1}}`, indexType, cfgDigest), true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(tc.doc) }))
			wantProblem(t, verifyBundle(t, b).Problems, imageField(t, b), deployment.CodeImageInvalid)
		})
	}
}

func TestVerify_OCIImageCaseVariantKeyRefused(t *testing.T) { // RUN-1, SEC-11
	t.Parallel()
	// encoding/json/v2 matches names case-sensitively, but containerd decodes with encoding/json v1, which folds case
	// (Unicode simple folding) and lets the last member win. A case variant of a field the closure check reads is
	// invisible to the verifier and used by the runtime, so it must be refused, not ignored.
	const (
		manifestType = "application/vnd.oci.image.manifest.v1+json"
		indexType    = "application/vnd.oci.image.index.v1+json"
	)
	cfg, layer, foreign := hexd("9"), hexd("8"), hexd("7")
	m := func(extra string) string { // a manifest with config and one layer, plus extra members
		return fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1},"layers":[{"digest":%q,"size":1}]%s}`, manifestType, cfg, layer, extra)
	}
	idx := func(child string) string {
		return fmt.Sprintf(`{"mediaType":%q,"manifests":[%s]}`, indexType, child)
	}
	tests := map[string]string{
		"layers and LAYERS":   m(fmt.Sprintf(`,"LAYERS":[{"digest":%q,"size":1,"urls":["https://x.example/b"]}]`, foreign)),
		"lone Layers":         fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1},"Layers":[{"digest":%q,"size":1}]}`, manifestType, cfg, layer),
		"long s":              m(`,"layer` + "\u017f" + `":[]`),
		"top-level MediaType": fmt.Sprintf(`{"MediaType":%q,"mediaType":%q,"config":{"digest":%q,"size":1},"layers":[{"digest":%q,"size":1}]}`, indexType, manifestType, cfg, layer),
		"index Manifests":     fmt.Sprintf(`{"mediaType":%q,"manifests":[],"Manifests":[]}`, indexType),
		"layer DIGEST":        fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1},"layers":[{"digest":%q,"DIGEST":%q,"size":1}]}`, manifestType, cfg, layer, foreign),
		"layer URLS":          fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1},"layers":[{"digest":%q,"size":1,"URLS":["https://x.example/b"]}]}`, manifestType, cfg, layer),
		"config Size":         fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"Size":1},"layers":[{"digest":%q,"size":1}]}`, manifestType, cfg, layer),
		"index child Digest":  idx(fmt.Sprintf(`{"mediaType":%q,"digest":%q,"Digest":%q,"size":1}`, manifestType, layer, foreign)),
	}
	for name, doc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
			out := verifyBundle(t, b)
			p := wantProblem(t, out.Problems, imageField(t, b), deployment.CodeImageInvalid)
			if !strings.Contains(p.Message, "case variant") {
				t.Errorf("Message = %q, want it to name the case variant", p.Message)
			}
			if out.Verified != nil {
				t.Error("Verified is set")
			}
		})
	}
	t.Run("unrelated unknown members are accepted", func(t *testing.T) {
		t.Parallel()
		doc := fmt.Sprintf(`{"mediaType":%q,"config":{"digest":%q,"size":1,"annotations":{"a":"b"}},"layers":[],"annotations":{"x":"y"},"media_type":"z"}`, manifestType, cfg)
		b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
		for _, p := range verifyBundle(t, b).Problems {
			if p.Code == deployment.CodeImageInvalid && strings.Contains(p.Message, "case variant") {
				t.Errorf("an unrelated member was refused: %s", p)
			}
		}
	})
}

func TestVerify_OCIIndexChildMediaTypeMismatch(t *testing.T) { // RUN-1
	t.Parallel()
	const (
		manifestType = "application/vnd.oci.image.manifest.v1+json"
		indexType    = "application/vnd.oci.image.index.v1+json"
	)
	plain := newBundle(t)
	var svc deployment.Component
	for _, c := range plain.Manifest.Components() {
		if c.Kind == deployment.KindImage && c.Service == deployment.ServiceRegistry {
			svc = c
		}
	}
	tests := map[string]struct {
		declared string
		ok       bool
	}{
		"matching type":              {manifestType, true},
		"empty type":                 {"", true},
		"declared an index":          {indexType, false},
		"declared a Docker manifest": {"application/vnd.docker.distribution.manifest.v2+json", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mt := ""
			if tc.declared != "" {
				mt = fmt.Sprintf(`"mediaType":%q,`, tc.declared)
			}
			doc := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[{%s"digest":%q,"size":%d}]}`, indexType, mt, svc.Digest, svc.Size)
			b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
			out := verifyBundle(t, b)
			if tc.ok {
				if len(out.Problems) != 0 {
					t.Errorf("problems:\n%s", joinProblems(out.Problems))
				}
				return
			}
			p := wantProblem(t, out.Problems, imageField(t, b), deployment.CodeImageInvalid)
			if p.Item != svc.Digest {
				t.Errorf("Item = %q, want the child digest %q", p.Item, svc.Digest)
			}
		})
	}
}

func TestVerify_OCIEmptyIndexOrLayerlessManifestFails(t *testing.T) { // RUN-1, NFR-8
	t.Parallel()
	const (
		manifestType = "application/vnd.oci.image.manifest.v1+json"
		indexType    = "application/vnd.oci.image.index.v1+json"
	)
	cfg := hexd("9")
	tests := map[string]string{
		"index with empty manifests": `{"schemaVersion":2,"mediaType":"` + indexType + `","manifests":[]}`,
		"index without manifests":    `{"schemaVersion":2,"mediaType":"` + indexType + `"}`,
		"manifest with empty layers": fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"digest":%q,"size":1},"layers":[]}`, manifestType, cfg),
		"manifest without layers":    fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"digest":%q,"size":1}}`, manifestType, cfg),
	}
	for name, doc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return []byte(doc) }))
			out := verifyBundle(t, b)
			wantProblem(t, out.Problems, imageField(t, b), deployment.CodeImageInvalid)
			if out.Verified != nil {
				t.Error("Verified is set")
			}
		})
	}
}

// putBlob writes data into the bundle's mirror directory and returns its digest and size.
func putBlob(t *testing.T, b deploymenttest.Bundle, data []byte) (string, int) {
	t.Helper()
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	overwriteBlob(t, b.Dir, digest, data)
	return digest, len(data)
}

func TestVerify_OCIIndexNestedTooDeep(t *testing.T) { // SEC-11
	t.Parallel()
	const (
		manifestType = "application/vnd.oci.image.manifest.v1+json"
		indexType    = "application/vnd.oci.image.index.v1+json"
	)
	indexOf := func(childType, digest string, size int) []byte {
		return []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":%d}]}`, indexType, childType, digest, size))
	}
	// A leaf is the registry service image, which is in every bundle's mirror with its whole closure.
	plain := newBundle(t)
	var leaf deployment.Component
	for _, c := range plain.Manifest.Components() {
		if c.Kind == deployment.KindImage && c.Service == deployment.ServiceRegistry {
			leaf = c
		}
	}
	for name, levels := range map[string]int{"two levels verify": 2, "three levels fail": 3} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Build the chain from the leaf up. The innermost levels go into the mirror, the outermost is the image
			// component's blob.
			var mid [][]byte
			childType, digest, size := manifestType, leaf.Digest, int(leaf.Size)
			for range levels - 1 {
				doc := indexOf(childType, digest, size)
				mid = append(mid, doc)
				sum := sha256.Sum256(doc)
				childType, digest, size = indexType, "sha256:"+hex.EncodeToString(sum[:]), len(doc)
			}
			top := indexOf(childType, digest, size)
			b := newBundle(t, deploymenttest.MutateImageManifest(func([]byte) []byte { return top }))
			for _, doc := range mid {
				putBlob(t, b, doc)
			}
			out := verifyBundle(t, b)
			if levels == 2 {
				if len(out.Problems) != 0 {
					t.Errorf("problems:\n%s", joinProblems(out.Problems))
				}
				return
			}
			p := wantProblem(t, out.Problems, imageField(t, b), deployment.CodeImageInvalid)
			if !strings.Contains(p.Message, "nested more than 2 deep") {
				t.Errorf("Message = %q", p.Message)
			}
		})
	}
}
