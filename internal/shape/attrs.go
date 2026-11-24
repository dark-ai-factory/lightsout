// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package shape

import (
	"bytes"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// attrState is what the attributes say about linguist-generated for a path.
type attrState int

const (
	attrUnspecified attrState = iota
	attrTrue
	attrFalse
)

// attrLine is a .gitattributes line that mentions linguist-generated, with its pattern translated to a glob over the
// path relative to the file's directory.
type attrLine struct {
	pat   pathglob.Pattern
	state attrState
}

// attrFile is the part of a .gitattributes file this package understands.
type attrFile struct {
	lines []attrLine
}

const (
	attrName = "linguist-generated"
	// headerLines and headerBytes bound where a "generated" header may be.
	headerLines = 10
	headerBytes = 4096
	// binaryProbe is how much of a file is searched for a NUL byte.
	binaryProbe = 8192
)

// parseAttributes reads the supported subset of a .gitattributes file: "pattern attr..." lines whose attributes
// include linguist-generated, linguist-generated=true, -linguist-generated, linguist-generated=false or
// !linguist-generated. Comments, blank lines, [attr] macros, quoted or negated patterns, character classes, escapes
// and non-ASCII patterns are skipped: not matching is the conservative answer, because attributes only ever remove
// lines from the budget and add independent evidence. ok is false when the file has more than maxLines lines.
func parseAttributes(data []byte, maxLines int) (f attrFile, ok bool) {
	if countLines(data) > maxLines {
		return attrFile{}, false
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(strings.TrimRight(line, "\r"))
		if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		state, mentioned := attrUnspecified, false
		for _, tok := range fields[1:] {
			switch tok {
			case attrName, attrName + "=true":
				state, mentioned = attrTrue, true
			case "-" + attrName, attrName + "=false":
				state, mentioned = attrFalse, true
			case "!" + attrName:
				state, mentioned = attrUnspecified, true
			}
		}
		if !mentioned {
			continue
		}
		glob, ok := translateAttrPattern(fields[0])
		if !ok {
			continue
		}
		pat, err := pathglob.Compile(glob)
		if err != nil {
			continue
		}
		f.lines = append(f.lines, attrLine{pat: pat, state: state})
	}
	return f, true
}

// translateAttrPattern turns a gitattributes pattern into a pathglob over the path relative to the file's directory.
// A pattern without a "/" matches the base name at any depth, one with a "/" (or a leading one) is anchored at the
// directory, and one with a trailing "/" names directories only, which are never files.
func translateAttrPattern(pat string) (string, bool) {
	switch {
	case pat == "", pat[0] == '"', pat[0] == '!', strings.HasSuffix(pat, "/"), strings.ContainsAny(pat, `\[]{}`):
		return "", false
	}
	for i := range len(pat) {
		if pat[i] < 0x21 || pat[i] > 0x7e {
			return "", false
		}
	}
	anchored := strings.HasPrefix(pat, "/")
	pat = strings.TrimPrefix(pat, "/")
	if pat == "" {
		return "", false
	}
	if anchored || strings.Contains(pat, "/") {
		return pat, true
	}
	return "**/" + pat, true
}

// apply returns the state after the file's lines for rel (the path relative to the file's directory): the last
// matching line wins, and a path no line matches keeps cur.
//
// Each match attempt is charged through spend, at the size of the pattern times the size of the path. When spend
// reports the budget gone it stops, and ok is false.
func (f attrFile) apply(rel string, cur attrState, spend func(steps int) bool) (state attrState, ok bool) {
	runes := utf8.RuneCountInString(rel)
	for _, l := range f.lines {
		if !spend((l.pat.Runes()+1)*(runes+1) + 16) {
			return cur, false
		}
		if l.pat.Match(rel) {
			cur = l.state
		}
	}
	return cur, true
}

// commentPrefixes start a comment line in the languages generators write for.
var commentPrefixes = []string{"//", "#", "/*", "*", "--", "<!--"}

// hasGeneratedHeader reports the generator convention within the first headerLines lines or headerBytes bytes: a
// comment line with "Code generated" and "DO NOT EDIT", both case-sensitive, as Go's "// Code generated ... DO NOT
// EDIT." header has. Prose that only mentions "DO NOT EDIT" is not a header.
func hasGeneratedHeader(data []byte) bool {
	if len(data) > headerBytes {
		data = data[:headerBytes]
	}
	for i, line := range strings.SplitN(string(data), "\n", headerLines+1) {
		if i >= headerLines {
			break
		}
		line = strings.TrimSpace(line)
		isComment := slices.ContainsFunc(commentPrefixes, func(p string) bool { return strings.HasPrefix(line, p) })
		if isComment && strings.Contains(line, "Code generated") && strings.Contains(line, "DO NOT EDIT") {
			return true
		}
	}
	return false
}

// hasBinaryMagic reports that the leading bytes of a blob are the signature of a binary format: PNG, JPEG, GIF, WebP,
// ICO, PDF, ZIP (and so JAR, XLSX, DOCX), gzip, bzip2, xz, zstd, 7z, WASM, ELF, Mach-O (both byte orders and fat), PE
// ("MZ" with a NUL in its first 64 bytes), WOFF, WOFF2, OTF, TTF and SQLite. Text never starts with one of these.
func hasBinaryMagic(head []byte) bool {
	for _, m := range binaryMagics {
		if bytes.HasPrefix(head, m) {
			return true
		}
	}
	switch {
	case len(head) >= 12 && bytes.HasPrefix(head, []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return true
	case bytes.HasPrefix(head, []byte("MZ")):
		return hasNUL(head[:min(len(head), 64)])
	}
	return false
}

var binaryMagics = [][]byte{
	{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'},
	{0xff, 0xd8, 0xff},
	[]byte("GIF87a"), []byte("GIF89a"),
	{0, 0, 1, 0},
	[]byte("%PDF-"),
	{'P', 'K', 3, 4},
	{0x1f, 0x8b},
	[]byte("BZh"),
	{0xfd, '7', 'z', 'X', 'Z', 0},
	{0x28, 0xb5, 0x2f, 0xfd},
	{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c},
	{0, 'a', 's', 'm'},
	{0x7f, 'E', 'L', 'F'},
	{0xfe, 0xed, 0xfa, 0xce},
	{0xfe, 0xed, 0xfa, 0xcf},
	{0xce, 0xfa, 0xed, 0xfe},
	{0xcf, 0xfa, 0xed, 0xfe},
	{0xca, 0xfe, 0xba, 0xbe},
	[]byte("wOFF"), []byte("wOF2"), []byte("OTTO"),
	{0, 1, 0, 0},
	[]byte("SQLite format 3\x00"),
}

// hasNUL reports a NUL byte in the first binaryProbe bytes.
func hasNUL(head []byte) bool {
	if len(head) > binaryProbe {
		head = head[:binaryProbe]
	}
	for _, b := range head {
		if b == 0 {
			return true
		}
	}
	return false
}
