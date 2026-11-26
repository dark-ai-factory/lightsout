// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Outcome is what [Verify] found. Manifest is non-nil whenever the manifest resolved and parsed. Verified is non-nil
// only when Problems is empty.
type Outcome struct {
	Manifest *Manifest
	Problems []Problem
	Verified *Verified
}

// Verified is the proof that an install config, its deployment manifest, the mirror's blobs and every enabled role's
// qualification record agree (RUN-1, NFR-2, NFR-8). Only [Verify] makes one. It is the input of [Verified.BOM].
type Verified struct {
	manifest *Manifest
	cfg      *install.Config
	admitted []install.AdmittedRecord
}

// Manifest returns the verified manifest.
func (v *Verified) Manifest() *Manifest { return v.manifest }

// Config returns the verified install config.
func (v *Verified) Config() *install.Config { return v.cfg }

// Admitted returns the verified qualification record of every enabled role, sorted by role.
func (v *Verified) Admitted() []install.AdmittedRecord {
	out := slices.Clone(v.admitted)
	for i := range out {
		out[i].Evidence = slices.Clone(out[i].Evidence)
	}
	return out
}

// isCancel reports whether err is a context error and ctx is itself done. A context error while ctx is live comes
// from the untrusted mirror or store (a registry client's own timeout, say), so it is a finding, not a cancellation
// (SEC-1).
func isCancel(ctx context.Context, err error) bool {
	return (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && ctx.Err() != nil
}

// readFunc adapts a function to io.Reader.
type readFunc func(p []byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// ctxReader returns a reader that fails once ctx is done, so a hostile endless blob cannot outlive a cancellation.
func ctxReader(ctx context.Context, r io.Reader) io.Reader {
	return readFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return r.Read(p)
	})
}

// Verify checks, against the mirror, that the install config's deployment manifest and everything it pins is there
// and genuine, that every enabled role's pins appear in it, and that every enabled role is admitted (RUN-1, NFR-2,
// NFR-8). The mirror and the qualification store are untrusted: every blob is re-hashed and size-bounded, so they can
// only deny. Findings are Problems in the Outcome. An error means the check itself could not run: a nil argument, or
// a cancelled context, which is never reported as a Problem.
func Verify(ctx context.Context, cfg *install.Config, m Mirror, quals install.QualificationStore) (Outcome, error) {
	switch {
	case cfg == nil:
		return Outcome{}, errors.New("verify deployment: nil install config")
	case m == nil:
		return Outcome{}, errors.New("verify deployment: nil mirror")
	case quals == nil:
		return Outcome{}, errors.New("verify deployment: nil qualification store")
	}
	if err := ctx.Err(); err != nil {
		return Outcome{}, fmt.Errorf("verify deployment: %w", err)
	}
	wrap := func(err error) error { return fmt.Errorf("verify deployment: %w", err) }

	manifest, problem, err := resolve(ctx, cfg, m)
	if err != nil {
		return Outcome{}, wrap(err)
	}
	if problem != nil {
		return Outcome{Problems: []Problem{*problem}}, nil
	}
	out := Outcome{Manifest: manifest}
	problems := manifest.Check(cfg)

	var admitted []install.AdmittedRecord
	for _, role := range cfg.Roles() {
		rec, aerr := cfg.AdmitRecord(ctx, role, quals)
		var ae *install.AdmissionError
		switch {
		case aerr == nil:
			admitted = append(admitted, rec)
		case isCancel(ctx, aerr):
			return Outcome{}, wrap(aerr)
		case errors.As(aerr, &ae):
			problems = append(problems, Problem{
				Field: yamlsafe.Pointer(at("roles", role, "qualification")), Code: CodeNotAdmitted,
				Message: yamlsafe.Sanitize(ae.Error()), Item: string(ae.Reason),
			})
		default:
			problems = append(problems, Problem{
				Field: yamlsafe.Pointer(at("roles", role, "qualification")), Code: CodeQualificationError,
				Message: yamlsafe.Sanitize("qualification store: " + aerr.Error()),
			})
		}
	}

	comps := manifest.Components()
	slices.SortFunc(comps, func(a, b Component) int { return a.Index - b.Index })
	for _, c := range comps {
		field := yamlsafe.Pointer(at("components", strconv.Itoa(c.Index)))
		if c.Kind == KindImage {
			// An image's manifest is read once: the bytes verifyImage hashes are the bytes it decodes.
			ips, err := verifyImage(ctx, m, c, field)
			if err != nil {
				return Outcome{}, wrap(err)
			}
			problems = append(problems, ips...)
			continue
		}
		cp, bad, err := checkBlob(ctx, m, c.Digest, c.Size, field, "", componentCodes)
		if err != nil {
			return Outcome{}, wrap(err)
		}
		if bad {
			problems = append(problems, cp)
		}
	}

	out.Problems = sortProblems(problems)
	if len(out.Problems) == 0 {
		slices.SortFunc(admitted, func(a, b install.AdmittedRecord) int { return strings.Compare(a.Role, b.Role) })
		out.Verified = &Verified{manifest: manifest, cfg: cfg, admitted: admitted}
	}
	return out, nil
}

// resolve opens, bounds, re-hashes and parses the manifest the config pins. A finding comes back as the problem.
func resolve(ctx context.Context, cfg *install.Config, m Mirror) (*Manifest, *Problem, error) {
	const field = "/deploymentManifest"
	digest := cfg.DeploymentManifest()
	fail := func(code Code, format string, args ...any) (*Manifest, *Problem, error) {
		return nil, &Problem{Field: field, Code: code, Message: yamlsafe.Sanitize(fmt.Sprintf(format, args...)), Item: digest}, nil
	}
	rc, err := m.Open(ctx, digest)
	if err != nil {
		switch {
		case isCancel(ctx, err):
			return nil, nil, err
		case errors.Is(err, ErrNotInMirror):
			return fail(CodeManifestMissing, "the mirror does not hold the deployment manifest")
		}
		return fail(CodeMirrorError, "open the deployment manifest: %s", err.Error())
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(ctxReader(ctx, rc), MaxFileSize+1))
	if err != nil {
		if isCancel(ctx, err) {
			return nil, nil, err
		}
		return fail(CodeMirrorError, "read the deployment manifest: %s", err.Error())
	}
	if len(data) > MaxFileSize {
		return fail(CodeManifestInvalid, "the deployment manifest is larger than %d bytes", MaxFileSize)
	}
	sum := sha256.Sum256(data)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != digest {
		return fail(CodeManifestDigestMismatch, "the mirror's manifest hashes to %s, the install pins %s", got, digest)
	}
	manifest, perr := Parse(data)
	if perr != nil {
		var ve *ValidationError
		if !errors.As(perr, &ve) {
			return nil, nil, perr
		}
		var parts []string
		for i, p := range ve.Problems {
			if i == 3 {
				break
			}
			parts = append(parts, p.String())
		}
		return fail(CodeManifestInvalid, "the deployment manifest does not parse (%d problems): %s", len(ve.Problems), strings.Join(parts, "; "))
	}
	return manifest, nil, nil
}

// blobCodes are the problem codes checkBlob reports.
type blobCodes struct{ missing, size, digest Code }

var (
	componentCodes = blobCodes{CodeNotInMirror, CodeSizeMismatch, CodeDigestMismatch}
	imageCodes     = blobCodes{CodeImageBlobMissing, CodeImageBlobMismatch, CodeImageBlobMismatch}
)

// checkBlob streams the blob with digest through a hash, reading at most size+1 bytes, and returns a problem (and
// true) if it is missing, has another size or hashes to another digest. It never reads the blob into memory. The error
// is only a cancellation.
func checkBlob(ctx context.Context, m Mirror, digest string, size int64, field, item string, codes blobCodes) (Problem, bool, error) {
	mk := func(code Code, format string, args ...any) (Problem, bool, error) {
		return Problem{Field: field, Code: code, Message: yamlsafe.Sanitize(fmt.Sprintf(format, args...)), Item: item}, true, nil
	}
	rc, err := m.Open(ctx, digest)
	if err != nil {
		switch {
		case isCancel(ctx, err):
			return Problem{}, false, err
		case errors.Is(err, ErrNotInMirror):
			return mk(codes.missing, "the mirror does not hold blob %s", digest)
		}
		return mk(CodeMirrorError, "open blob %s: %s", digest, err.Error())
	}
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(ctxReader(ctx, rc), size+1))
	if err != nil {
		if isCancel(ctx, err) {
			return Problem{}, false, err
		}
		return mk(CodeMirrorError, "read blob %s: %s", digest, err.Error())
	}
	switch {
	case n > size:
		return mk(codes.size, "blob %s has more than the %d bytes its descriptor gives", digest, size)
	case n < size:
		return mk(codes.size, "blob %s has %d bytes, its descriptor gives %d", digest, n, size)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != digest {
		return mk(codes.digest, "blob %s hashes to %s", digest, got)
	}
	return Problem{}, false, nil
}

// readVerified opens the blob with digest once, reads at most size+1 bytes of it and checks that those exact bytes have
// the descriptor's size and digest, so the caller can decode them without trusting a second read. A size above limit is
// a problem before anything is read. A finding comes back as the problem. The error is only a cancellation.
func readVerified(ctx context.Context, m Mirror, digest string, size, limit int64, field, item string, codes blobCodes) ([]byte, *Problem, error) {
	mk := func(code Code, format string, args ...any) ([]byte, *Problem, error) {
		return nil, &Problem{Field: field, Code: code, Message: yamlsafe.Sanitize(fmt.Sprintf(format, args...)), Item: item}, nil
	}
	if size > limit {
		return mk(CodeImageInvalid, "image blob %s is larger than %d bytes", digest, limit)
	}
	rc, err := m.Open(ctx, digest)
	if err != nil {
		switch {
		case isCancel(ctx, err):
			return nil, nil, err
		case errors.Is(err, ErrNotInMirror):
			return mk(codes.missing, "the mirror does not hold blob %s", digest)
		}
		return mk(CodeMirrorError, "open blob %s: %s", digest, err.Error())
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(ctxReader(ctx, rc), size+1))
	if err != nil {
		if isCancel(ctx, err) {
			return nil, nil, err
		}
		return mk(CodeMirrorError, "read blob %s: %s", digest, err.Error())
	}
	switch n := int64(len(data)); {
	case n > size:
		return mk(codes.size, "blob %s has more than the %d bytes its descriptor gives", digest, size)
	case n < size:
		return mk(codes.size, "blob %s has %d bytes, its descriptor gives %d", digest, n, size)
	}
	sum := sha256.Sum256(data)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != digest {
		return mk(codes.digest, "blob %s hashes to %s", digest, got)
	}
	return data, nil, nil
}
