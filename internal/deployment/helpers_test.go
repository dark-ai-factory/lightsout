// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
)

func installYAML(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "install", "testdata", "valid.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newBundle(t *testing.T, opts ...deploymenttest.Option) deploymenttest.Bundle {
	t.Helper()
	return deploymenttest.NewBundle(t, installYAML(t), opts...)
}

// verifyBundle runs Verify over the bundle's directory.
func verifyBundle(t *testing.T, b deploymenttest.Bundle) deployment.Outcome {
	t.Helper()
	m, q := b.Open(t)
	out, err := deployment.Verify(t.Context(), b.Config, m, q)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return out
}

// find returns the problem with field and code, if there is one.
func find(problems []deployment.Problem, field string, code deployment.Code) (deployment.Problem, bool) {
	for _, p := range problems {
		if p.Field == field && p.Code == code {
			return p, true
		}
	}
	return deployment.Problem{}, false
}

func wantProblem(t *testing.T, problems []deployment.Problem, field string, code deployment.Code) deployment.Problem {
	t.Helper()
	p, ok := find(problems, field, code)
	if !ok {
		t.Fatalf("no problem %s at %q in:\n%s", code, field, joinProblems(problems))
	}
	return p
}

func joinProblems(problems []deployment.Problem) string {
	var b strings.Builder
	for _, p := range problems {
		b.WriteString("  " + p.String() + "\n")
	}
	return b.String()
}

// editLines applies edit to each line of text that contains marker.
func editLines(text, marker string, edit func(string) string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.Contains(l, marker) {
			lines[i] = edit(l)
		}
	}
	return strings.Join(lines, "\n")
}

// dropLines removes each line of text that contains marker.
func dropLines(text, marker string) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if !strings.Contains(l, marker) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

var digestRE = regexp.MustCompile(`"digest":"sha256:[0-9a-f]{64}"`)

// otherDigest replaces the digest of a component line.
func otherDigest(line string) string {
	return digestRE.ReplaceAllString(line, `"digest":"`+hexd("f")+`"`)
}

// overwriteBlob replaces the file of a blob in the bundle's directory.
func overwriteBlob(t *testing.T, dir, digest string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "sha256", strings.TrimPrefix(digest, "sha256:")), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeMirror serves from inner unless open has an override for the digest.
type fakeMirror struct {
	inner    deployment.Mirror
	override func(ctx context.Context, digest string) (io.ReadCloser, bool, error)
}

func (f fakeMirror) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	if f.override != nil {
		if rc, ok, err := f.override(ctx, digest); ok {
			return rc, err
		}
	}
	return f.inner.Open(ctx, digest)
}

// componentOf returns the first component of kind.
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
