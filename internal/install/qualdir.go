// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package install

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

var recordDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// QualificationDir is a [QualificationStore] over a directory, for an on-prem install and an offline bundle. A record
// with digest sha256:<hex> is the file sha256/<hex> under the directory.
//
// The store is untrusted: [Config.Admit] re-hashes every record it gets, so a directory that holds tampered bytes, a
// wrong file or a hostile symlink can only deny a role, never admit one (NFR-2). The refusals here are hardening on
// top of that: the directory is opened as an [os.Root], a symlink at either level or a non-regular file is refused
// (SEC-1), and a record is read without blocking and with a bound.
type QualificationDir struct {
	root *os.Root
}

// OpenQualificationDir opens the directory at path as a qualification store. Close it when done.
func OpenQualificationDir(path string) (*QualificationDir, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open qualification directory: %w", err)
	}
	return &QualificationDir{root: root}, nil
}

// Close releases the directory.
func (d *QualificationDir) Close() error { return d.root.Close() }

// Get implements [QualificationStore]. A digest that is not sha256: and 64 lowercase hex digits is an error that is
// not [ErrRecordNotFound]. A missing file is [ErrRecordNotFound]. A symlink at sha256 or at the record, and anything
// but a regular file, is an error. At most maxRecordSize+1 bytes are returned, so Admit reports an oversize record as
// malformed without hashing it.
func (d *QualificationDir) Get(ctx context.Context, digest string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("get qualification record: %w", err)
	}
	if !recordDigestPattern.MatchString(digest) {
		return nil, fmt.Errorf("get qualification record: digest %s is not sha256: and 64 lowercase hex digits", yamlsafe.Quote(digest))
	}
	dir := "sha256"
	name := dir + "/" + digest[len("sha256:"):]
	dinfo, err := d.root.Lstat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrRecordNotFound
		}
		return nil, fmt.Errorf("get qualification record: %w", err)
	}
	if dinfo.Mode()&fs.ModeSymlink != 0 || !dinfo.IsDir() {
		return nil, fmt.Errorf("get qualification record: %s is not a plain directory", dir)
	}
	info, err := d.root.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrRecordNotFound
		}
		return nil, fmt.Errorf("get qualification record: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("get qualification record: %s is not a regular file", name)
	}
	// O_NONBLOCK keeps a FIFO swapped in after the Lstat from blocking the open; the SameFile check then refuses it.
	f, err := d.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrRecordNotFound
		}
		return nil, fmt.Errorf("get qualification record: %w", err)
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("get qualification record: %w", err)
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(info, finfo) {
		return nil, fmt.Errorf("get qualification record: %s changed while it was opened", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRecordSize+1))
	if err != nil {
		return nil, fmt.Errorf("get qualification record: %w", err)
	}
	return data, nil
}
