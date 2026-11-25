// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package switches

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// ErrUnusableSet means a [Set] cannot be digested: it is not the result of a successful [Detect], or it has
// problems, so it does not say which switches the repository defines.
var ErrUnusableSet = errors.New("switches: set is not a complete, problem-free Detect result")

const setDigestDomain = "lightsout/switches/set/v1\n"

// Digest returns "sha256:" and the lowercase hex SHA-256 of the runtime view of the set (PIP-14): every
// definition of every switch with everything that changes what flagd serves, and every opaque entry. Description
// is left out because it has no runtime effect. Two sets with the same digest serve the same flag values.
//
// The digest has its own encoder and is independent of the signatures [Compare] uses. Object keys are sorted, and
// numbers are encoded as their source text, so 1 and 1.0 differ. That is deliberate and conservative: a digest
// that changes needlessly only costs a fresh result, while one that hid a change would not.
//
// A set that is not complete, or has problems, returns [ErrUnusableSet].
func (s Set) Digest() (string, error) {
	b, err := s.digestBytes()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

type digestDoc struct {
	Switches []digestSwitch `json:"switches"`
	Files    []digestFile   `json:"files"`
	Opaque   []digestOpaque `json:"opaque"`
}

// digestFile is what one flagd file says outside its flags. Every definition from the file shares it, so it is
// written once per file rather than once per flag.
type digestFile struct {
	Path          string `json:"path"`
	HasEvaluators bool   `json:"hasEvaluators"`
	Evaluators    any    `json:"evaluators"`
	HasMetadata   bool   `json:"hasMetadata"`
	Metadata      any    `json:"metadata"`
}

// fileKey identifies a file entry. Path alone is not enough: an embedded source's path can equal a real file's.
type fileKey struct{ path, sig string }

type digestSwitch struct {
	Key         string             `json:"key"`
	Definitions []digestDefinition `json:"definitions"`
}

type digestDefinition struct {
	Path              string         `json:"path"`
	File              int            `json:"file"` // index into Files of the file entry this definition uses, or -1
	Kind              Kind           `json:"kind"`
	Type              Type           `json:"type"`
	State             State          `json:"state"`
	Variants          map[string]any `json:"variants"`
	HasDefaultVariant bool           `json:"hasDefaultVariant"`
	DefaultVariant    string         `json:"defaultVariant"`
	HasDefault        bool           `json:"hasDefault"`
	Default           any            `json:"default"`
	HasTargeting      bool           `json:"hasTargeting"`
	Targeting         any            `json:"targeting"`
	HasMetadata       bool           `json:"hasMetadata"`
	Metadata          any            `json:"metadata"`
}

// digestOpaque carries Path and Target hex-encoded, so paths and targets that are not valid UTF-8 stay distinct
// (JSON encoding would replace invalid bytes with U+FFFD).
type digestOpaque struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Target string `json:"target"`
}

// digestBytes returns the bytes [Set.Digest] hashes: the domain prefix and the JSON encoding without HTML
// escaping.
func (s Set) digestBytes() ([]byte, error) {
	if !s.complete || len(s.Problems) > 0 {
		return nil, ErrUnusableSet
	}
	doc := digestDoc{Switches: []digestSwitch{}, Files: []digestFile{}, Opaque: []digestOpaque{}}
	files := map[fileKey]digestFile{}
	type pending struct{ sw, def int }
	flagdAt := map[fileKey][]pending{}
	for _, key := range s.Keys() {
		defs := slices.Clone(s.Switches[key].Definitions)
		slices.SortStableFunc(defs, func(a, b Definition) int {
			return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Kind, b.Kind))
		})
		sw := digestSwitch{Key: key, Definitions: make([]digestDefinition, 0, len(defs))}
		for i := range defs {
			d := &defs[i]
			sw.Definitions = append(sw.Definitions, digestDefinition{
				Path: d.Path, File: -1, Kind: d.Kind, Type: d.Type, State: d.State, Variants: d.Variants,
				HasDefaultVariant: d.HasDefaultVariant, DefaultVariant: d.DefaultVariant,
				HasDefault: d.HasDefault, Default: d.Default,
				HasTargeting: d.HasTargeting, Targeting: d.targeting,
				HasMetadata: d.hasMeta, Metadata: d.meta,
			})
			if d.Kind != KindFlagd {
				continue
			}
			fk := fileKey{d.Path, d.fileSig}
			flagdAt[fk] = append(flagdAt[fk], pending{len(doc.Switches), i})
			if _, seen := files[fk]; !seen {
				files[fk] = digestFile{
					Path: d.Path, HasEvaluators: d.hasEvaluators, Evaluators: d.evaluators,
					HasMetadata: d.hasFileMeta, Metadata: d.fileMeta,
				}
			}
		}
		doc.Switches = append(doc.Switches, sw)
	}
	fks := slices.SortedFunc(maps.Keys(files), func(a, b fileKey) int {
		return cmp.Or(cmp.Compare(a.path, b.path), cmp.Compare(a.sig, b.sig))
	})
	for i, fk := range fks {
		doc.Files = append(doc.Files, files[fk])
		for _, p := range flagdAt[fk] {
			doc.Switches[p.sw].Definitions[p.def].File = i
		}
	}
	for _, o := range s.Opaque {
		doc.Opaque = append(doc.Opaque, digestOpaque{
			Path: hex.EncodeToString([]byte(o.raw)), Kind: o.Kind, Target: hex.EncodeToString([]byte(o.target)),
		})
	}
	slices.SortStableFunc(doc.Opaque, func(a, b digestOpaque) int { return cmp.Compare(a.Path, b.Path) })

	var buf bytes.Buffer
	buf.WriteString(setDigestDomain)
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode switch set: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
