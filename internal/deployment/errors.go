// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// maxProblems is the most problems one ValidationError reports, including the "omitted" note.
const maxProblems = 100

// Code classifies a Problem. It is an open string type. The first five values equal the install package's codes of
// the same meaning.
type Code string

// Parse problem codes.
const (
	CodeSyntax       Code = "syntax"
	CodeUnsafeYAML   Code = "unsafe-yaml"
	CodeTooLarge     Code = "too-large"
	CodeSchema       Code = "schema"
	CodeUnknownField Code = "unknown-field"
	CodeTooMany      Code = "too-many"
	// CodeInvalid marks a value that passed the schema but breaks a rule.
	CodeInvalid Code = "invalid"
	// CodeDuplicate marks a value that must be unique and is not.
	CodeDuplicate Code = "duplicate"
	// CodeMissing marks something that must be present and is not.
	CodeMissing Code = "missing"
	// CodeFloating marks a version that pins nothing (RUN-6).
	CodeFloating Code = "floating"
	// CodeUnsafeSandbox marks a sandbox handler that is not on the allowlist (RUN-2).
	CodeUnsafeSandbox Code = "unsafe-sandbox"
)

// Verify problem codes.
const (
	CodeManifestMissing        Code = "manifest-missing"         // the mirror does not hold the pinned manifest
	CodeMirrorError            Code = "mirror-error"             // the mirror failed for another reason
	CodeManifestDigestMismatch Code = "manifest-digest-mismatch" // the manifest bytes do not hash to the pin
	CodeManifestInvalid        Code = "manifest-invalid"         // the manifest does not parse
	CodeUnpinned               Code = "unpinned"                 // a role pin has no component
	CodeMismatch               Code = "mismatch"                 // a role pin differs from the component of that name
	CodeModeMismatch           Code = "mode-mismatch"            // the mode does not fit the install
	CodeIncomplete             Code = "incomplete"               // a disconnected manifest lacks a kind or service (NFR-8)
	CodeNotAdmitted            Code = "not-admitted"             // a role has no genuine, current pass (NFR-2)
	CodeQualificationError     Code = "qualification-error"      // the qualification store failed
	CodeNotInMirror            Code = "not-in-mirror"            // a component blob is not in the mirror
	CodeSizeMismatch           Code = "size-mismatch"            // a component blob's size differs from the manifest
	CodeDigestMismatch         Code = "digest-mismatch"          // a component blob does not hash to its digest
	CodeImageInvalid           Code = "image-invalid"            // an image blob is not a valid OCI image or index
	CodeImageBlobMissing       Code = "image-blob-missing"       // an image's config, layer or child is not in the mirror
	CodeImageBlobMismatch      Code = "image-blob-mismatch"      // an image's config, layer or child differs from its descriptor
)

// Problem is one finding of Parse or Verify. Field, Message and Item are escaped and bounded: they carry untrusted
// text.
type Problem struct {
	Field   string // JSON pointer of the offending value, if any
	Code    Code
	Message string
	// Item says which thing the problem is about when the Field alone does not: a missing kind, a blob digest. It is
	// empty for parse problems.
	Item string
}

// String renders the problem as `"field": [code] message`, with an empty Field left out. Field is quoted so that
// attacker text cannot pass for the code.
func (p Problem) String() string {
	s := fmt.Sprintf("[%s] %s", p.Code, p.Message)
	if p.Field != "" {
		s = `"` + strings.ReplaceAll(p.Field, `"`, `\"`) + `": ` + s
	}
	if p.Item != "" {
		s += " (" + p.Item + ")"
	}
	return s
}

// ValidationError carries every problem found by Parse. Callers branch on Problem.Code with errors.As.
type ValidationError struct {
	Problems []Problem
}

// Error summarizes the first problem and the total count.
func (e *ValidationError) Error() string {
	switch len(e.Problems) {
	case 0:
		return "deployment manifest validation failed"
	case 1:
		return e.Problems[0].String()
	default:
		return fmt.Sprintf("%s (and %d more problems)", e.Problems[0], len(e.Problems)-1)
	}
}

// sortProblems sorts by Field, Code, Item and Message and drops repeats.
func sortProblems(problems []Problem) []Problem {
	slices.SortStableFunc(problems, func(a, b Problem) int {
		return cmp.Or(cmp.Compare(a.Field, b.Field), cmp.Compare(a.Code, b.Code), cmp.Compare(a.Item, b.Item), cmp.Compare(a.Message, b.Message))
	})
	return slices.CompactFunc(problems, func(a, b Problem) bool { return a == b })
}

// newValidationError sorts the problems and keeps at most maxProblems: the first maxProblems-1 and a final note of
// how many were omitted.
func newValidationError(problems []Problem) *ValidationError {
	problems = sortProblems(problems)
	if len(problems) > maxProblems {
		omitted := len(problems) - (maxProblems - 1)
		problems = append(problems[:maxProblems-1:maxProblems-1], Problem{
			Code:    CodeTooMany,
			Message: fmt.Sprintf("%d more problems omitted", omitted),
		})
	}
	return &ValidationError{Problems: problems}
}

// collector gathers problems with escaped fields and messages.
type collector struct {
	problems []Problem
}

// addf records a problem at the pointer made of parts. Untrusted values in args must go through q first.
func (c *collector) addf(code Code, parts []string, format string, args ...any) {
	c.problems = append(c.problems, Problem{
		Field:   yamlsafe.Pointer(parts),
		Code:    code,
		Message: yamlsafe.Sanitize(fmt.Sprintf(format, args...)),
	})
}

// q renders untrusted text for a message.
func q(s string) string { return yamlsafe.Quote(s) }

// at builds pointer parts.
func at(parts ...string) []string { return parts }
