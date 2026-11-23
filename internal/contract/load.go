// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// maxContracts is the most contract files one Load reads.
const maxContracts = 1000

// misnamedFile is the near-miss spelling that is reported rather than skipped.
const misnamedFile = ".factory.yml"

// foreignTreeMessage explains a .git entry below the root.
const foreignTreeMessage = "nested repository or submodule metadata; contracts must be read from the tracked tree"

// revisionPattern is a full lowercase commit ID, SHA-1 or SHA-256.
var revisionPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func checkRevision(revision string) error {
	if !revisionPattern.MatchString(revision) {
		return fmt.Errorf("revision %s is not a full commit ID", quote(revision))
	}
	return nil
}

// Set is the collection of contracts read from one revision of a repo. The
// contracts it returns are shared: treat them as read-only.
type Set struct {
	revision string
	byDir    map[string]*Contract
	digests  map[string]string // dir -> SHA-256 of the raw file bytes; empty for NewSet
}

// File identifies one contract file of a Set by its raw bytes (CON-2).
type File struct {
	// Path is the repo-relative path of the contract file, as discovered.
	Path string
	// SHA256 is the lowercase hex SHA-256 of the raw bytes that were read.
	// It is "" for a Set built by NewSet, which has no raw bytes.
	SHA256 string
}

// NewSet builds a Set for revision, a full commit ID. It rejects a nil
// contract, an invalid Dir and two contracts in one directory.
//
// A Set from NewSet has no raw bytes, so its Files have an empty SHA256. Callers
// that compare digests must use sets produced by Load and treat "" as unknown.
func NewSet(revision string, contracts ...*Contract) (*Set, error) {
	return newSet(revision, nil, contracts)
}

// newSet is NewSet with the raw-byte digest of each contract file, keyed by
// the contract's directory. A missing digest is "".
func newSet(revision string, digests map[string]string, contracts []*Contract) (*Set, error) {
	if err := checkRevision(revision); err != nil {
		return nil, fmt.Errorf("new contract set: %w", err)
	}
	s := &Set{revision: revision, byDir: make(map[string]*Contract, len(contracts)), digests: make(map[string]string, len(contracts))}
	for _, c := range contracts {
		if c == nil {
			return nil, errors.New("new contract set: nil contract")
		}
		if c.Dir != "" {
			if err := pathglob.ValidatePath(c.Dir); err != nil {
				return nil, fmt.Errorf("new contract set: %w", err)
			}
		}
		if _, dup := s.byDir[c.Dir]; dup {
			return nil, fmt.Errorf("new contract set: duplicate contract for directory %s", quote(c.Dir))
		}
		s.byDir[c.Dir] = c
		s.digests[c.Dir] = digests[c.Dir]
	}
	return s, nil
}

// Revision is the commit the set was read from, which is the policy revision.
func (s *Set) Revision() string { return s.revision }

// Get returns the contract in dir ("" for the repo root). The result is
// shared with the Set: do not modify it.
func (s *Set) Get(dir string) (*Contract, bool) {
	c, ok := s.byDir[dir]
	return c, ok
}

// Dirs returns the directories that hold a contract, sorted.
func (s *Set) Dirs() []string {
	return slices.Sorted(maps.Keys(s.byDir))
}

// Files returns one File per contract in the set, sorted by Path. The result
// is a copy.
func (s *Set) Files() []File {
	files := make([]File, 0, len(s.byDir))
	for dir := range s.byDir {
		files = append(files, File{Path: filePath(dir), SHA256: s.digests[dir]})
	}
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return files
}

// IsContractFileName reports whether name, one path segment, is a contract
// file name. exact is true for FileName and for ".factory.yml" (Load loads only
// the former and reports the latter as misnamed). variant is true for any other
// name that equals FileName or the misnamed ".factory.yml" in any of the
// folded forms the protected-path matcher compares (case, normalization,
// invisible characters, trailing dots and spaces), so a name the matcher
// protects is never silently ignored by discovery (CON-6).
func IsContractFileName(name string) (exact, variant bool) {
	if name == FileName || name == misnamedFile {
		return true, false
	}
	for k := range nForms {
		t := transform(k, name)
		if t == transform(k, FileName) || t == transform(k, misnamedFile) {
			return false, true
		}
	}
	return false, false
}

// Load discovers and parses every contract in fsys (CON-1). fsys must be the
// repository's tracked tree at revision, a full commit ID: production callers
// pass a git-tree reader, never a working tree, because a working tree holds
// untracked and ignored files that were never reviewed. As a second line of
// defense, any .git entry below the root (a submodule or nested repository)
// is a problem: its contracts are another trust domain, and skipping them
// would silently loosen access.
//
// Load fails closed: if any file is invalid it returns a *ValidationError
// listing the problems (at most 100, the last possibly a note of how many were
// omitted) and no Set. At most 1000 contract files are read.
func Load(ctx context.Context, fsys fs.FS, p *Parser, revision string) (*Set, error) {
	if err := checkRevision(revision); err != nil {
		return nil, fmt.Errorf("load contracts: %w", err)
	}
	var (
		problems  []Problem
		contracts []*Contract
		digests   = map[string]string{}
		files     int
	)
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			// A directory that cannot be read is a problem, not an I/O
			// error: the PathError text would carry the raw path. Skipping it
			// without a problem could hide a contract, so Load fails.
			var pe *fs.PathError
			if name != "." && errors.As(err, &pe) {
				problems = append(problems, Problem{File: name, Code: CodeInvalidPath, Message: sanitize("cannot read directory: " + pe.Err.Error())})
				return fs.SkipDir
			}
			return ioError("walk", name, err)
		}
		if d.Name() == ".git" {
			ps, serr := foreignTree(name, d)
			problems = append(problems, ps...)
			return serr
		}
		if d.IsDir() {
			return nil
		}
		exact, variant := IsContractFileName(d.Name())
		switch {
		case d.Name() == FileName:
			files++
			if files > maxContracts {
				problems = append(problems, Problem{Code: CodeTooMany, Message: fmt.Sprintf("more than %d contract files", maxContracts)})
				return fs.SkipAll
			}
			c, sum, ps, err := loadFile(fsys, p, name, d)
			if err != nil {
				return err
			}
			problems = append(problems, ps...)
			if c != nil {
				contracts = append(contracts, c)
				digests[c.Dir] = sum
			}
		case variant || exact:
			problems = append(problems, Problem{File: name, Code: CodeMisnamed, Message: "rename to " + FileName})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("load contracts: %w", err)
	}
	if len(problems) > 0 {
		return nil, newValidationError(problems)
	}
	set, err := newSet(revision, digests, contracts)
	if err != nil {
		return nil, fmt.Errorf("load contracts: %w", err)
	}
	return set, nil
}

// ioError wraps an I/O failure on name. A *fs.PathError prints its Path raw,
// and a path comes from the repository, so only its cause is wrapped and the
// name is quoted.
func ioError(op, name string, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return fmt.Errorf("%s %s: %w", op, quote(name), err)
}

// foreignTree handles a .git entry. The root's own .git is skipped. Below the
// root it is a problem, because skipping a contract can only loosen access.
func foreignTree(name string, d fs.DirEntry) ([]Problem, error) {
	var ps []Problem
	if name != ".git" {
		ps = []Problem{{File: name, Code: CodeForeignTree, Message: foreignTreeMessage}}
	}
	if d.IsDir() {
		return ps, fs.SkipDir
	}
	return ps, nil
}

// loadFile reads and parses one contract file and returns the SHA-256 of its
// raw bytes. Contract problems come back as
// Problems; only I/O failures are errors.
func loadFile(fsys fs.FS, p *Parser, name string, d fs.DirEntry) (*Contract, string, []Problem, error) {
	one := func(code Code, msg string) (*Contract, string, []Problem, error) {
		return nil, "", []Problem{{File: name, Code: code, Message: msg}}, nil
	}
	typ := d.Type()
	if typ&fs.ModeSymlink != 0 {
		return one(CodeSymlink, "contract file must not be a symlink")
	}
	if !typ.IsRegular() {
		return one(CodeNotRegular, "contract file must be a regular file")
	}
	f, err := fsys.Open(name)
	if err != nil {
		return nil, "", nil, ioError("open", name, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", nil, ioError("stat", name, err)
	}
	if !info.Mode().IsRegular() {
		return one(CodeNotRegular, "contract file must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxFileSize+1))
	if err != nil {
		return nil, "", nil, ioError("read", name, err)
	}
	if len(data) > MaxFileSize {
		return one(CodeTooLarge, fmt.Sprintf("contract exceeds %d bytes", MaxFileSize))
	}
	dir := path.Dir(name)
	if dir == "." {
		dir = ""
	}
	if dir != "" {
		if err := pathglob.ValidatePath(dir); err != nil {
			return one(CodeInvalidPath, sanitize(err.Error()))
		}
	}
	c, ps := p.parse(dir, data)
	sum := sha256.Sum256(data)
	return c, hex.EncodeToString(sum[:]), ps, nil
}
