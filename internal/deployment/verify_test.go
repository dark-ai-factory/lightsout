// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/elliott-davis/lightsout/internal/deployment"
	"github.com/elliott-davis/lightsout/internal/deployment/deploymenttest"
	"github.com/elliott-davis/lightsout/internal/install"
)

func TestVerify_FreshInstallResolvesEveryPin(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	out := verifyBundle(t, b)
	if len(out.Problems) != 0 {
		t.Fatalf("problems:\n%s", joinProblems(out.Problems))
	}
	if out.Manifest == nil || out.Verified == nil {
		t.Fatalf("Manifest = %v, Verified = %v", out.Manifest, out.Verified)
	}
	if out.Manifest.Digest() != b.ManifestDigest {
		t.Errorf("manifest digest = %s, want %s", out.Manifest.Digest(), b.ManifestDigest)
	}
	if got := len(out.Verified.Admitted()); got != 4 {
		t.Errorf("%d admitted records, want 4", got)
	}
	if out.Verified.Manifest() != out.Manifest || out.Verified.Config() != b.Config {
		t.Error("Verified does not carry the verified manifest and config")
	}
}

func TestVerify_NilArgumentsAreErrors(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	m, q := b.Open(t)
	for name, f := range map[string]func() error{
		"config": func() error { _, err := deployment.Verify(t.Context(), nil, m, q); return err },
		"mirror": func() error { _, err := deployment.Verify(t.Context(), b.Config, nil, q); return err },
		"quals":  func() error { _, err := deployment.Verify(t.Context(), b.Config, m, nil); return err },
	} {
		if err := f(); err == nil {
			t.Errorf("nil %s: no error", name)
		}
	}
}

func TestVerify_ManifestMissing(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	b.DropBlob(t, b.ManifestDigest)
	out := verifyBundle(t, b)
	wantProblem(t, out.Problems, "/deploymentManifest", deployment.CodeManifestMissing)
	if out.Manifest != nil || out.Verified != nil {
		t.Error("a missing manifest returned a Manifest or Verified")
	}
}

func TestVerify_ManifestTampered(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	overwriteBlob(t, b.Dir, b.ManifestDigest, []byte("apiVersion: factory/v1alpha1\n"))
	out := verifyBundle(t, b)
	wantProblem(t, out.Problems, "/deploymentManifest", deployment.CodeManifestDigestMismatch)
	if out.Manifest != nil {
		t.Error("a tampered manifest was returned")
	}
}

func TestVerify_ManifestInvalid(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t, deploymenttest.MutateManifest(func(s string) string { return strings.Replace(s, "mode: disconnected", "mode: bogus", 1) }))
	out := verifyBundle(t, b)
	p := wantProblem(t, out.Problems, "/deploymentManifest", deployment.CodeManifestInvalid)
	if !strings.Contains(p.Message, "/mode") {
		t.Errorf("message %q does not name the first problem", p.Message)
	}
	if out.Manifest != nil {
		t.Error("an invalid manifest was returned")
	}
}

func TestVerify_ManifestMirrorErrorIsEscaped(t *testing.T) { // SEC-1
	t.Parallel()
	b := newBundle(t)
	_, q := b.Open(t)
	m := fakeMirror{override: func(context.Context, string) (io.ReadCloser, bool, error) {
		return nil, true, errors.New("boom\n##[error] forged")
	}}
	out, err := deployment.Verify(t.Context(), b.Config, m, q)
	if err != nil {
		t.Fatal(err)
	}
	p := wantProblem(t, out.Problems, "/deploymentManifest", deployment.CodeMirrorError)
	if strings.ContainsAny(p.Message, "\n#") {
		t.Errorf("message %q has raw control or # characters", p.Message)
	}
}

func TestVerify_ComponentMissing(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	c := componentOf(t, b.Manifest, deployment.KindTestFixture)
	b.DropBlob(t, c.Digest)
	out := verifyBundle(t, b)
	wantProblem(t, out.Problems, "/components/"+strconv.Itoa(c.Index), deployment.CodeNotInMirror)
	if out.Manifest == nil {
		t.Error("no Manifest")
	}
}

func TestVerify_ComponentDigestMismatch(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	c := componentOf(t, b.Manifest, deployment.KindTestFixture)
	b.CorruptBlob(t, c.Digest)
	out := verifyBundle(t, b)
	wantProblem(t, out.Problems, "/components/"+strconv.Itoa(c.Index), deployment.CodeDigestMismatch)
}

func TestVerify_ComponentSizeMismatch(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	c := componentOf(t, b.Manifest, deployment.KindTestFixture)
	field := "/components/" + strconv.Itoa(c.Index)
	overwriteBlob(t, b.Dir, c.Digest, []byte(strings.Repeat("x", int(c.Size)+1)))
	wantProblem(t, verifyBundle(t, b).Problems, field, deployment.CodeSizeMismatch)
	overwriteBlob(t, b.Dir, c.Digest, []byte("x"))
	wantProblem(t, verifyBundle(t, b).Problems, field, deployment.CodeSizeMismatch)
}

// countingReader is an endless reader that counts what it hands out.
type countingReader struct{ n *atomic.Int64 }

func (c countingReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	c.n.Add(int64(len(p)))
	return len(p), nil
}
func (countingReader) Close() error { return nil }

func TestVerify_OversizeBlobReadsAtMostSizePlusOne(t *testing.T) { // SEC-1
	t.Parallel()
	b := newBundle(t)
	dir, q := b.Open(t)
	c := componentOf(t, b.Manifest, deployment.KindTestFixture)
	var n atomic.Int64
	m := fakeMirror{inner: dir, override: func(_ context.Context, digest string) (io.ReadCloser, bool, error) {
		if digest == c.Digest {
			return countingReader{&n}, true, nil
		}
		return nil, false, nil
	}}
	out, err := deployment.Verify(t.Context(), b.Config, m, q)
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, out.Problems, "/components/"+strconv.Itoa(c.Index), deployment.CodeSizeMismatch)
	if got := n.Load(); got > c.Size+1 {
		t.Errorf("Verify read %d bytes of a %d-byte component, want at most %d", got, c.Size, c.Size+1)
	}
}

func TestVerify_NotAdmittedIsProblem(t *testing.T) { // NFR-2
	t.Parallel()
	t.Run("missing record", func(t *testing.T) {
		t.Parallel()
		b := newBundle(t)
		coder, _ := b.Config.Role("coder")
		b.DropBlob(t, coder.Qualification)
		out := verifyBundle(t, b)
		p := wantProblem(t, out.Problems, "/roles/coder/qualification", deployment.CodeNotAdmitted)
		if p.Item != string(install.ReasonMissing) {
			t.Errorf("Item = %q, want %q", p.Item, install.ReasonMissing)
		}
		if out.Verified != nil {
			t.Error("Verified is set")
		}
	})
	t.Run("tuple mismatch", func(t *testing.T) {
		t.Parallel()
		b := newBundle(t)
		doc := strings.Replace(string(b.InstallYAML), `"repo:read", "branch:push-own"`, `"repo:read"`, 1)
		cfg, err := install.Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if cfg, err = cfg.WithRevision(deploymenttest.Revision); err != nil {
			t.Fatal(err)
		}
		m, q := b.Open(t)
		out, err := deployment.Verify(t.Context(), cfg, m, q)
		if err != nil {
			t.Fatal(err)
		}
		p := wantProblem(t, out.Problems, "/roles/coder/qualification", deployment.CodeNotAdmitted)
		if p.Item != string(install.ReasonTupleMismatch) {
			t.Errorf("Item = %q, want %q", p.Item, install.ReasonTupleMismatch)
		}
	})
}

func TestVerify_QualificationStoreErrorIsProblem(t *testing.T) { // NFR-2
	t.Parallel()
	b := newBundle(t)
	m, _ := b.Open(t)
	out, err := deployment.Verify(t.Context(), b.Config, m, failingStore{})
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, out.Problems, "/roles/coder/qualification", deployment.CodeQualificationError)
}

type failingStore struct{}

func (failingStore) Get(context.Context, string) ([]byte, error) {
	return nil, errors.New("disk on fire")
}

func TestVerify_ReportsEveryProblem(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	fixture := componentOf(t, b.Manifest, deployment.KindTestFixture)
	chart := componentOf(t, b.Manifest, deployment.KindChart)
	coder, _ := b.Config.Role("coder")
	b.DropBlob(t, fixture.Digest)
	b.CorruptBlob(t, chart.Digest)
	b.DropBlob(t, coder.Qualification)
	out := verifyBundle(t, b)
	wantProblem(t, out.Problems, "/components/"+strconv.Itoa(fixture.Index), deployment.CodeNotInMirror)
	wantProblem(t, out.Problems, "/components/"+strconv.Itoa(chart.Index), deployment.CodeDigestMismatch)
	wantProblem(t, out.Problems, "/roles/coder/qualification", deployment.CodeNotAdmitted)
}

func TestVerify_ManifestStillReturnedWhenComponentFails(t *testing.T) { // RUN-9
	t.Parallel()
	b := newBundle(t)
	b.DropBlob(t, componentOf(t, b.Manifest, deployment.KindForge).Digest)
	out := verifyBundle(t, b)
	if len(out.Problems) == 0 || out.Manifest == nil || out.Verified != nil {
		t.Errorf("problems = %d, Manifest = %v, Verified = %v", len(out.Problems), out.Manifest, out.Verified)
	}
}

func TestVerify_Cancelled(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	m, q := b.Open(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := deployment.Verify(ctx, b.Config, m, q)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(out.Problems) != 0 {
		t.Errorf("a cancellation was reported as problems: %v", out.Problems)
	}
}

type cancellingMirror struct{ cancel context.CancelFunc }

func (c cancellingMirror) Open(ctx context.Context, _ string) (io.ReadCloser, error) {
	c.cancel()
	return nil, fmt.Errorf("open: %w", ctx.Err())
}

func TestVerify_CancelWrappedByMirrorIsError(t *testing.T) { // RUN-1
	t.Parallel()
	b := newBundle(t)
	_, q := b.Open(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out, err := deployment.Verify(ctx, b.Config, cancellingMirror{cancel}, q)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if len(out.Problems) != 0 {
		t.Errorf("a cancellation was reported as problems: %v", out.Problems)
	}
}

func TestVerify_NoVerifiedOnProblems(t *testing.T) { // NFR-8
	t.Parallel()
	t.Run("not admitted", func(t *testing.T) {
		t.Parallel()
		b := newBundle(t)
		coder, _ := b.Config.Role("coder")
		b.DropBlob(t, coder.Qualification)
		if verifyBundle(t, b).Verified != nil {
			t.Error("Verified is set")
		}
	})
	t.Run("missing component", func(t *testing.T) {
		t.Parallel()
		b := newBundle(t)
		b.DropBlob(t, componentOf(t, b.Manifest, deployment.KindScannerDB).Digest)
		if verifyBundle(t, b).Verified != nil {
			t.Error("Verified is set")
		}
	})
	t.Run("incomplete", func(t *testing.T) {
		t.Parallel()
		b := newBundle(t, deploymenttest.WithoutKind(deployment.KindForge))
		if verifyBundle(t, b).Verified != nil {
			t.Error("Verified is set")
		}
	})
}

type errStore struct{ err error }

func (s errStore) Get(context.Context, string) ([]byte, error) { return nil, s.err }

func TestVerify_ContextErrorFromMirrorWhileLiveIsProblem(t *testing.T) { // RUN-9, SEC-1
	t.Parallel()
	b := newBundle(t)
	m, q := b.Open(t)
	c := componentOf(t, b.Manifest, deployment.KindScannerDB)
	wrapped := fakeMirror{inner: m, override: func(_ context.Context, digest string) (io.ReadCloser, bool, error) {
		if digest != c.Digest {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("registry GET: %w", context.DeadlineExceeded)
	}}
	out, err := deployment.Verify(t.Context(), b.Config, wrapped, q)
	if err != nil {
		t.Fatalf("Verify: %v, want a Problem for a mirror's own timeout while the context is live", err)
	}
	wantProblem(t, out.Problems, "/components/"+strconv.Itoa(c.Index), deployment.CodeMirrorError)
	if out.Verified != nil {
		t.Error("Verified is set")
	}
}

func TestVerify_ContextErrorFromStoreWhileLiveIsProblem(t *testing.T) { // RUN-9, SEC-1
	t.Parallel()
	b := newBundle(t)
	m, _ := b.Open(t)
	store := errStore{fmt.Errorf("store GET: %w", context.DeadlineExceeded)}
	out, err := deployment.Verify(t.Context(), b.Config, m, store)
	if err != nil {
		t.Fatalf("Verify: %v, want a Problem for a store's own timeout while the context is live", err)
	}
	wantProblem(t, out.Problems, "/roles/coder/qualification", deployment.CodeQualificationError)
}
