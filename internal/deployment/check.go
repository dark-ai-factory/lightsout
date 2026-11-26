// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/install"
)

// Check compares the manifest with the install config and returns what does not agree, sorted. It reads no mirror. For
// every enabled role each pin must appear in the manifest: the template and endpoint digests, the image name and
// digest, the harness name, version and digest, each tool's name and version and, for a disconnected manifest, the
// model name and revision. It then applies the mode rules: a hosted manifest needs public GitHub, and a disconnected
// one must list every NFR-8 kind and service image (RUN-1, NFR-8).
func (m *Manifest) Check(cfg *install.Config) []Problem {
	var out []Problem
	for _, role := range cfg.Roles() {
		r, _ := cfg.Role(role)
		out = append(out, m.checkRole(role, r.Profile)...)
	}
	out = append(out, m.checkMode(cfg)...)
	return sortProblems(out)
}

// finding builds a Problem with an Item.
func finding(code Code, field []string, item, format string, args ...any) Problem {
	var c collector
	c.addf(code, field, format, args...)
	p := c.problems[0]
	p.Item = item
	return p
}

// has reports whether some component of kind satisfies f.
func (m *Manifest) has(kind string, f func(Component) bool) bool {
	return slices.ContainsFunc(m.components, func(c Component) bool { return c.Kind == kind && f(c) })
}

// named reports whether some component of kind has the name.
func (m *Manifest) named(kind, name string) bool {
	return m.has(kind, func(c Component) bool { return c.Name == name })
}

// pinCode returns the code of a pin that has no exact component: mismatch if the name is listed, else unpinned.
func (m *Manifest) pinCode(kind, name string, found bool) Code {
	switch {
	case found:
		return ""
	case m.named(kind, name):
		return CodeMismatch
	}
	return CodeUnpinned
}

// checkRole checks one role's pins.
func (m *Manifest) checkRole(role string, p install.Profile) []Problem {
	var out []Problem
	base := at("roles", role, "profile")
	sub := func(parts ...string) []string { return append(slices.Clone(base), parts...) }

	if !m.has(KindTemplate, func(c Component) bool { return c.Digest == p.Template.Digest }) {
		out = append(out, finding(CodeUnpinned, sub("template", "digest"), "template",
			"template digest %s is not a template component of the deployment manifest", q(p.Template.Digest)))
	}
	if !m.has(KindEndpoint, func(c Component) bool { return c.Digest == p.Endpoint.Digest }) {
		out = append(out, finding(CodeUnpinned, sub("endpoint", "digest"), "endpoint",
			"endpoint digest %s is not an endpoint component of the deployment manifest", q(p.Endpoint.Digest)))
	}

	name, digest, _ := strings.Cut(p.Runtime.Image, "@")
	found := m.has(KindImage, func(c Component) bool { return c.Name == name && c.Digest == digest })
	if code := m.pinCode(KindImage, name, found); code != "" {
		out = append(out, finding(code, sub("runtime", "image"), "image",
			"image %s is not pinned at that digest by the deployment manifest", q(p.Runtime.Image)))
	}

	h := p.Harness
	found = m.has(KindHarness, func(c Component) bool { return c.Name == h.Name && c.Version == h.Version && c.Digest == h.Digest })
	if code := m.pinCode(KindHarness, h.Name, found); code != "" {
		out = append(out, finding(code, sub("harness"), "harness",
			"harness %s %s %s is not pinned by the deployment manifest", q(h.Name), q(h.Version), q(h.Digest)))
	}

	for i, tl := range p.Tools {
		found = m.has(KindTool, func(c Component) bool { return c.Name == tl.Name && c.Version == tl.Version })
		if code := m.pinCode(KindTool, tl.Name, found); code != "" {
			out = append(out, finding(code, sub("tools", strconv.Itoa(i)), "tool",
				"tool %s %s is not pinned by the deployment manifest", q(tl.Name), q(tl.Version)))
		}
	}

	if m.mode == ModeDisconnected {
		found = m.has(KindModelWeights, func(c Component) bool { return c.Name == p.Model.Name && c.Version == p.Model.Revision })
		if code := m.pinCode(KindModelWeights, p.Model.Name, found); code != "" {
			out = append(out, finding(code, sub("model"), "model",
				"model %s revision %s has no model-weights component", q(p.Model.Name), q(p.Model.Revision)))
		}
	}
	return out
}

// checkMode applies the rules of the manifest's mode.
func (m *Manifest) checkMode(cfg *install.Config) []Problem {
	var out []Problem
	switch m.mode {
	case ModeHosted:
		if inst := cfg.Installation(); inst.Forge != "github" || len(inst.ForgeHosts) > 0 {
			out = append(out, finding(CodeModeMismatch, at("mode"), "",
				"a hosted manifest needs the public GitHub forge: this install uses forge %s with %d extra forge hosts", q(inst.Forge), len(inst.ForgeHosts)))
		}
	case ModeDisconnected:
		for _, kind := range CompleteKinds() {
			if !slices.ContainsFunc(m.components, func(c Component) bool { return c.Kind == kind }) {
				out = append(out, finding(CodeIncomplete, at("components"), kind, "a disconnected manifest needs at least one %s component (NFR-8)", kind))
			}
		}
		for _, svc := range CompleteServices() {
			if !slices.ContainsFunc(m.components, func(c Component) bool { return c.Kind == KindImage && c.Service == svc }) {
				out = append(out, finding(CodeIncomplete, at("components"), "image/"+svc, "a disconnected manifest needs an image for service %s (NFR-8)", svc))
			}
		}
	}
	return out
}
