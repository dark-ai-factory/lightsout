// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"syscall"

	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// ErrNotInMirror is what a [Mirror] returns for a digest it does not hold.
var ErrNotInMirror = errors.New("deployment: blob not in the mirror")

// Mirror is a content-addressed store of the blobs a manifest pins, such as an offline bundle or an in-cluster
// registry. Open returns the bytes stored under digest ("sha256:" and 64 lowercase hex digits), or
// [ErrNotInMirror]. The mirror is untrusted (SEC-1): [Verify] re-hashes and size-bounds everything it reads, so a
// hostile mirror can only deny.
type Mirror interface {
	Open(ctx context.Context, digest string) (io.ReadCloser, error)
}

var blobDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// MirrorDir is a [Mirror] over a directory: the blob with digest sha256:<hex> is the file sha256/<hex> under it, the
// layout of [install.QualificationDir]. A symlink at either level or a non-regular file is refused (SEC-1).
type MirrorDir struct {
	root *os.Root
}

// OpenMirrorDir opens the directory at path as a mirror. Close it when done.
func OpenMirrorDir(path string) (*MirrorDir, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open mirror directory: %w", err)
	}
	return &MirrorDir{root: root}, nil
}

// Close releases the directory.
func (d *MirrorDir) Close() error { return d.root.Close() }

// Open implements [Mirror]. A digest that is not sha256: and 64 lowercase hex digits is an error that is not
// [ErrNotInMirror]. A missing file is [ErrNotInMirror]. A symlink at sha256 or at the blob, and anything but a regular
// file, is an error. The caller bounds how much it reads.
func (d *MirrorDir) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("open mirror blob: %w", err)
	}
	if !blobDigestPattern.MatchString(digest) {
		return nil, fmt.Errorf("open mirror blob: digest %s is not sha256: and 64 lowercase hex digits", yamlsafe.Quote(digest))
	}
	dir := "sha256"
	name := dir + "/" + digest[len("sha256:"):]
	dinfo, err := d.root.Lstat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotInMirror
		}
		return nil, fmt.Errorf("open mirror blob: %w", err)
	}
	if dinfo.Mode()&fs.ModeSymlink != 0 || !dinfo.IsDir() {
		return nil, fmt.Errorf("open mirror blob: %s is not a plain directory", dir)
	}
	info, err := d.root.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotInMirror
		}
		return nil, fmt.Errorf("open mirror blob: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("open mirror blob: %s is not a regular file", name)
	}
	// O_NONBLOCK keeps a FIFO swapped in after the Lstat from blocking the open; the SameFile check then refuses it.
	f, err := d.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotInMirror
		}
		return nil, fmt.Errorf("open mirror blob: %w", err)
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("open mirror blob: %w", err)
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(info, finfo) {
		_ = f.Close()
		return nil, fmt.Errorf("open mirror blob: %s changed while it was opened", name)
	}
	return f, nil
}
