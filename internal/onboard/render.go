// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package onboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/forge/gittree"
	"github.com/elliott-davis/lightsout/internal/pathglob"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

const (
	maxGitattributesBytes = 64 << 10
	maxGenerated          = 256 // the contract schema's limit for a pattern list
	maxPatternEcho        = 128
)

// readGenerated reads .gitattributes and returns the patterns marked linguist-generated as contract path globs, and the
// patterns that cannot be one (escaped). Only the first 64 KiB are read. If any line unsets or negates
// linguist-generated, nothing is returned as generated and every pattern that sets or unsets it is skipped.
func readGenerated(tree fs.FS) (generated, skipped []string, err error) {
	info, err := fs.Lstat(tree, ".gitattributes")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("look at .gitattributes: %w", err)
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, nil, fmt.Errorf(".gitattributes: %w", forge.ErrSymlink)
	case !info.Mode().IsRegular():
		return nil, nil, nil
	}
	f, err := tree.Open(".gitattributes")
	if err != nil {
		return nil, nil, fmt.Errorf("open .gitattributes: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxGitattributesBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read .gitattributes: %w", err)
	}
	if len(data) > maxGitattributesBytes {
		// Drop the line the limit cut in two: a truncated pattern could name something else.
		data = data[:maxGitattributesBytes]
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			data = data[:i]
		} else {
			data = nil
		}
	}
	seen := map[string]bool{}
	var set, touched []string // patterns that set linguist-generated, and every pattern that sets or unsets it
	negated := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), maxGitattributesBytes)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		sets := slices.ContainsFunc(fields[1:], isGeneratedAttr)
		unsets := slices.ContainsFunc(fields[1:], isUngeneratedAttr)
		if !sets && !unsets {
			continue
		}
		pattern := fields[0]
		negated = negated || unsets
		if seen[pattern] {
			continue
		}
		seen[pattern] = true
		touched = append(touched, pattern)
		if sets {
			set = append(set, pattern)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, fmt.Errorf("read .gitattributes: %w", err)
	}
	if negated {
		// A later line can take a path out of an earlier pattern, and that is not a path glob. Drafting only what is
		// set would put a path the repository says is not generated into paths.generated, so draft nothing: omitting
		// generated paths is the conservative direction. The owner maps them by hand.
		for _, p := range touched {
			skipped = append(skipped, yamlsafe.Escape(p, maxPatternEcho)+" (linguist-generated is unset or negated in .gitattributes: map the generated paths by hand)")
		}
		return nil, skipped, nil
	}
	for _, pattern := range set {
		glob := contractPattern(pattern)
		if _, err := pathglob.Compile(glob); err == nil && len(glob) <= 512 && len(generated) < maxGenerated {
			generated = append(generated, glob)
		} else {
			skipped = append(skipped, yamlsafe.Escape(pattern, maxPatternEcho))
		}
	}
	return generated, skipped, nil
}

// contractPattern translates a gitattributes pattern to the path glob of a contract. A pattern without a slash matches
// at any depth in gitattributes, so it becomes "**/<pattern>". A leading slash anchors the pattern at the root, so it
// is stripped.
func contractPattern(p string) string {
	if rest, ok := strings.CutPrefix(p, "/"); ok {
		return rest
	}
	if !strings.Contains(p, "/") {
		return "**/" + p
	}
	return p
}

func isGeneratedAttr(a string) bool {
	return a == "linguist-generated" || a == "linguist-generated=true"
}

// isUngeneratedAttr reports whether a unsets, negates or falsifies linguist-generated.
func isUngeneratedAttr(a string) bool {
	return a == "-linguist-generated" || a == "!linguist-generated" || a == "linguist-generated=false"
}

// scalar returns s as a double-quoted YAML scalar. A JSON string is one, so every control character, quote and
// backslash is escaped and a value can never end its line early or start another.
func scalar(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		panic("onboard: encode scalar: " + err.Error()) // cannot happen: a string always encodes
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// gateName derives a display name from a check ID: lowercase letters, digits, dots and dashes, unique among the names
// already used.
func gateName(checkID string, used map[string]bool) string {
	var b strings.Builder
	dash := true
	for _, r := range strings.ToLower(checkID) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	name := strings.Trim(b.String(), "-.")
	if name == "" {
		name = "gate"
	}
	if len(name) > 64 {
		name = strings.TrimRight(name[:64], "-.")
	}
	unique := name
	for n := 2; used[unique]; n++ {
		unique = name + "-" + strconv.Itoa(n)
	}
	used[unique] = true
	return unique
}

// render writes the draft contract: a fixed header, then the gates and generated paths. Every scalar is quoted. The
// gates come from the registry, and the generated globs are derived from .gitattributes (translated and validated
// before they get here) and quoted.
func render(gates []contract.GateRef, generated []string) []byte {
	var b bytes.Buffer
	b.WriteString("# Draft contract proposed by the Lightsout contract onboarder (CON-10).\n")
	b.WriteString("# It is a draft: it needs a current owner to sponsor it and to activate it through the protected review path.\n")
	b.WriteString("# The gates are the registered gates of the reusable workflows this repository calls, pinned at full commit SHAs.\n")
	b.WriteString("apiVersion: " + scalar(contract.APIVersion) + "\n")
	b.WriteString("kind: " + scalar(contract.Kind) + "\n")
	b.WriteString("paths:\n  writable: []\n")
	if len(generated) == 0 {
		b.WriteString("  generated: []\n")
	} else {
		b.WriteString("  generated:\n")
		for _, g := range generated {
			b.WriteString("    - " + scalar(g) + "\n")
		}
	}
	b.WriteString("gates:\n  verify:\n")
	used := map[string]bool{}
	for _, g := range gates {
		b.WriteString("    - name: " + scalar(gateName(g.CheckID, used)) + "\n")
		b.WriteString("      producerId: " + scalar(g.ProducerID) + "\n")
		b.WriteString("      workflowId: " + scalar(string(g.WorkflowID)) + "\n")
		b.WriteString("      workflowRevision: " + scalar(g.WorkflowRevision) + "\n")
		b.WriteString("      checkId: " + scalar(g.CheckID) + "\n")
		b.WriteString("      mandatory: true\n")
	}
	return b.Bytes()
}

// selfCheck applies to the draft what the factory applies to any contract: the parser, the loader and the compiler
// against the baseline and defaults. A draft that fails is a bug here or a registry the install should not have, and
// is never offered to an owner.
func selfCheck(ctx context.Context, data []byte, req Request) error {
	parser, err := contract.NewParser()
	if err != nil {
		return fmt.Errorf("new contract parser: %w", err)
	}
	if _, err = parser.Parse("", data); err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	tree, err := gittree.New([]gittree.Entry{{Path: contract.FileName, Mode: gittree.ModeBlob, Data: data}}, gittree.Limits{})
	if err != nil {
		return fmt.Errorf("build tree: %w", err)
	}
	set, err := contract.Load(ctx, tree, parser, req.SHA)
	if err != nil {
		return fmt.Errorf("load: %w", err)
	}
	if _, err = contract.Compile(set, req.Baseline, req.Defaults); err != nil {
		return fmt.Errorf("compile: %w", err)
	}
	return nil
}
