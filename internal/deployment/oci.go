// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Limits of the image closure check. Every image blob is untrusted (SEC-1).
const (
	maxImageManifestSize = 4 << 20
	maxDescriptors       = 1024
	maxIndexDepth        = 2
	maxDescriptorSize    = 1 << 50
)

// imageManifestTypes are the media types of a single-platform image manifest, and imageIndexTypes those of an index.
func imageManifestTypes() []string {
	return []string{"application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"}
}

func imageIndexTypes() []string {
	return []string{"application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json"}
}

type descriptor struct {
	MediaType string   `json:"mediaType"`
	Digest    string   `json:"digest"`
	Size      int64    `json:"size"`
	URLs      []string `json:"urls"`
}

type imageDoc struct {
	MediaType string       `json:"mediaType"`
	Config    *descriptor  `json:"config"`
	Layers    []descriptor `json:"layers"`
	Manifests []descriptor `json:"manifests"`
}

// imageWalk is the state of the closure check of one image component.
type imageWalk struct {
	m           Mirror
	field       string
	descriptors int
	problems    []Problem
}

func (w *imageWalk) addf(item, format string, args ...any) {
	w.problems = append(w.problems, Problem{Field: w.field, Code: CodeImageInvalid, Message: yamlsafe.Sanitize(fmt.Sprintf(format, args...)), Item: item})
}

// verifyImage checks the closure of the image whose manifest or index blob is c: it reads that blob once, verifies the
// very bytes it decodes against c's digest and size, and then checks the config and every layer of a manifest, and
// every child of an index, against their descriptors. The error is only a cancellation.
func verifyImage(ctx context.Context, m Mirror, c Component, field string) ([]Problem, error) {
	w := &imageWalk{m: m, field: field}
	if err := w.walk(ctx, descriptor{Digest: c.Digest, Size: c.Size}, 0, componentCodes, ""); err != nil {
		return nil, err
	}
	return w.problems, nil
}

// walk reads the manifest or index blob d once, verifies those bytes and decodes them, then checks what they
// reference. The top-level blob of a component reports componentCodes with no item, a child imageCodes with its digest.
func (w *imageWalk) walk(ctx context.Context, d descriptor, depth int, codes blobCodes, item string) error {
	data, p, err := readVerified(ctx, w.m, d.Digest, d.Size, maxImageManifestSize, w.field, item, codes)
	switch {
	case err != nil:
		return err
	case p != nil:
		w.problems = append(w.problems, *p)
		return nil
	}
	digest := d.Digest
	if name, variant := caseVariantName(data); variant {
		w.addf(digest, "image blob %s has member %s, a case variant of a known field that a case-insensitive decoder would honour", digest, q(name))
		return nil
	}
	var doc imageDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		w.addf(digest, "image blob %s is not a JSON image manifest or index: %v", digest, yamlsafe.Sanitize(err.Error()))
		return nil
	}
	if d.MediaType != "" && d.MediaType != doc.MediaType {
		w.addf(digest, "image blob %s has media type %s, but its descriptor says %s", digest, q(doc.MediaType), q(d.MediaType))
		return nil
	}
	switch {
	case slices.Contains(imageManifestTypes(), doc.MediaType):
		if doc.Manifests != nil {
			w.addf(digest, "image manifest %s also has manifests", digest)
			return nil
		}
		return w.manifest(ctx, digest, doc)
	case slices.Contains(imageIndexTypes(), doc.MediaType):
		if doc.Config != nil || doc.Layers != nil {
			w.addf(digest, "image index %s also has a config or layers", digest)
			return nil
		}
		return w.index(ctx, digest, doc, depth)
	}
	w.addf(digest, "image blob %s has media type %s, not an image manifest or index", digest, q(doc.MediaType))
	return nil
}

// accept checks that d is an acceptable reference, counting it. It reports false if d must not be followed.
func (w *imageWalk) accept(d descriptor, owner string) bool {
	w.descriptors++
	switch {
	case w.descriptors > maxDescriptors:
		if w.descriptors == maxDescriptors+1 {
			w.addf(owner, "image has more than %d descriptors", maxDescriptors)
		}
		return false
	case !blobDigestPattern.MatchString(d.Digest):
		w.addf(owner, "descriptor digest %s is not sha256: and 64 lowercase hex digits", q(d.Digest))
		return false
	case len(d.URLs) > 0:
		w.addf(d.Digest, "descriptor %s has urls: the closure must be in the mirror", d.Digest)
		return false
	case d.Size < 0 || d.Size > maxDescriptorSize:
		w.addf(d.Digest, "descriptor %s has size %d outside 0 to %d", d.Digest, d.Size, int64(maxDescriptorSize))
		return false
	}
	return true
}

// blob checks the blob d describes and reports whether it was fine.
func (w *imageWalk) blob(ctx context.Context, d descriptor) (bool, error) {
	p, bad, err := checkBlob(ctx, w.m, d.Digest, d.Size, w.field, d.Digest, imageCodes)
	if err != nil {
		return false, err
	}
	if bad {
		w.problems = append(w.problems, p)
	}
	return !bad, nil
}

func (w *imageWalk) manifest(ctx context.Context, digest string, doc imageDoc) error {
	if doc.Config == nil {
		w.addf(digest, "image manifest %s has no config", digest)
		return nil
	}
	if len(doc.Layers) == 0 {
		w.addf(digest, "image manifest %s has no layers", digest)
		return nil
	}
	for _, d := range append([]descriptor{*doc.Config}, doc.Layers...) {
		if !w.accept(d, digest) {
			continue
		}
		if _, err := w.blob(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

func (w *imageWalk) index(ctx context.Context, digest string, doc imageDoc, depth int) error {
	if depth >= maxIndexDepth {
		w.addf(digest, "image index %s is nested more than %d deep", digest, maxIndexDepth)
		return nil
	}
	if len(doc.Manifests) == 0 {
		w.addf(digest, "image index %s has no manifests", digest)
		return nil
	}
	for _, d := range doc.Manifests {
		if !w.accept(d, digest) {
			continue
		}
		if err := w.walk(ctx, d, depth+1, imageCodes, d.Digest); err != nil {
			return err
		}
	}
	return nil
}

var (
	docMembers        = []string{"mediaType", "config", "layers", "manifests"}
	descriptorMembers = []string{"mediaType", "digest", "size", "urls"}
)

// caseVariantName looks for a member of the image document, or of one of its descriptors, whose name is a case
// variant of a field the closure check reads, but not that field's exact name. encoding/json/v2 matches names
// case-sensitively and so ignores such a member, while the runtime's encoding/json v1 decoder matches them with
// Unicode simple folding (so "layerſ" and "LAYERS" both mean "layers") and lets the last member win: the verifier would
// check one closure and the runtime would use another. strings.EqualFold is the same fold. A document that is not
// well formed reports false: the decode that follows reports it.
func caseVariantName(data []byte) (string, bool) {
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	name, found, _ := scanMembers(dec, docMembers, func(name string) func(*jsontext.Decoder) (string, bool, error) {
		switch name {
		case "config":
			return scanDescriptor
		case "layers", "manifests":
			return scanDescriptors
		}
		return nil
	})
	return name, found
}

// scanMembers reads the object at dec and returns the first member name that is a case variant of one of known. For
// each exact member that sub names a scanner for, it uses that scanner on the value. Any other value is skipped.
func scanMembers(dec *jsontext.Decoder, known []string, sub func(string) func(*jsontext.Decoder) (string, bool, error)) (string, bool, error) {
	if dec.PeekKind() != '{' {
		return "", false, dec.SkipValue()
	}
	if _, err := dec.ReadToken(); err != nil {
		return "", false, err
	}
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return "", false, err
		}
		name := tok.String()
		for _, k := range known {
			if name != k && strings.EqualFold(name, k) {
				return name, true, nil
			}
		}
		var scan func(*jsontext.Decoder) (string, bool, error)
		if sub != nil {
			scan = sub(name)
		}
		if scan == nil {
			if err := dec.SkipValue(); err != nil {
				return "", false, err
			}
			continue
		}
		if n, found, err := scan(dec); found || err != nil {
			return n, found, err
		}
	}
	_, err := dec.ReadToken()
	return "", false, err
}

func scanDescriptor(dec *jsontext.Decoder) (string, bool, error) {
	return scanMembers(dec, descriptorMembers, nil)
}

func scanDescriptors(dec *jsontext.Decoder) (string, bool, error) {
	if dec.PeekKind() != '[' {
		return "", false, dec.SkipValue()
	}
	if _, err := dec.ReadToken(); err != nil {
		return "", false, err
	}
	for dec.PeekKind() != ']' {
		if n, found, err := scanDescriptor(dec); found || err != nil {
			return n, found, err
		}
	}
	_, err := dec.ReadToken()
	return "", false, err
}
