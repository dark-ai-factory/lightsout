// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package candidate

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Errors.
var (
	// ErrInvalidInput means [Build] was called with a malformed input. No verifier or tree was consulted.
	ErrInvalidInput = errors.New("candidate: invalid input")
	// ErrUnverifiedArtifact is what an [ArtifactVerifier] wraps when it denies the source-to-digest mapping.
	ErrUnverifiedArtifact = errors.New("candidate: artifact is not verified for its source")
	// ErrInvalidEnvelope means an [Envelope] is not exactly what [Manifest.Envelope] produced: it was damaged or
	// altered, and nothing may be judged on it.
	ErrInvalidEnvelope = errors.New("candidate: invalid envelope")
)

// Code classifies a [Reason].
type Code string

// Reason codes.
const (
	CodeFlagProblems        Code = "flag-problems"
	CodeMissingFlagValue    Code = "missing-flag-value"
	CodeUnknownFlag         Code = "unknown-flag"
	CodeUnknownVariant      Code = "unknown-variant"
	CodeNotConfigurable     Code = "not-configurable"
	CodeInvalidDependency   Code = "invalid-dependency"
	CodeUnsatisfiedDep      Code = "unsatisfied-dependency"
	CodeTooManyDependencies Code = "too-many-dependencies"
	CodeTooManyProposals    Code = "too-many-proposals"
	CodeUnverifiedArtifact  Code = "unverified-artifact"
	CodePolicyConflict      Code = "policy-conflict"
)

// Reason is one reason [Build] rejected an input. Key and Detail may hold repository-derived text.
type Reason struct {
	Code   Code
	Key    string
	Detail string
	// Dependency is the dependency that caused the reason. It is zero for codes other than
	// [CodeInvalidDependency] and [CodeUnsatisfiedDep].
	Dependency Dependency
}

// maxShown is the most reasons [RejectError.Error] prints.
const maxShown = 10

// maxShownText is the most bytes of one Key or Detail that [RejectError.Error] prints.
const maxShownText = 128

// clip cuts s to [maxShownText] bytes at a rune boundary and marks the cut.
func clip(s string) string {
	if len(s) <= maxShownText {
		return s
	}
	n := maxShownText
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// RejectError is returned by [Build] when the input must not become a candidate. Reasons are sorted by priority
// and capped at [MaxReasons]; Omitted counts the rest. The order is: the input-scoped codes first
// ([CodeUnverifiedArtifact], [CodePolicyConflict], [CodeFlagProblems], [CodeTooManyProposals],
// [CodeTooManyDependencies]), so that truncation never drops them, then the per-key codes by code, then key,
// dependency and detail.
type RejectError struct {
	Reasons []Reason
	Omitted int
}

// Error prints the first reasons. Every repository-derived string is cut to [maxShownText] bytes and quoted, so
// it cannot break the line. Quoting is not markup escaping: forge renderers must escape markup themselves.
func (e *RejectError) Error() string {
	var b strings.Builder
	b.WriteString("candidate rejected")
	for i, r := range e.Reasons {
		if i == maxShown {
			break
		}
		b.WriteString("; ")
		b.WriteString(string(r.Code))
		if r.Key != "" {
			b.WriteString(" key=")
			b.WriteString(strconv.QuoteToASCII(clip(r.Key)))
		}
		if r.Dependency != (Dependency{}) {
			b.WriteString(" when=" + strconv.QuoteToASCII(clip(r.Dependency.When)))
			b.WriteString(" requires=" + strconv.QuoteToASCII(clip(r.Dependency.Requires)))
			b.WriteString(" is=" + strconv.QuoteToASCII(clip(r.Dependency.Is)))
		}
		if r.Detail != "" {
			b.WriteString(" detail=")
			b.WriteString(strconv.QuoteToASCII(clip(r.Detail)))
		}
	}
	if more := len(e.Reasons) + e.Omitted - maxShown; more > 0 {
		b.WriteString("; and " + strconv.Itoa(more) + " more")
	}
	return b.String()
}

// Has reports whether any kept reason has the code.
func (e *RejectError) Has(c Code) bool {
	return slices.ContainsFunc(e.Reasons, func(r Reason) bool { return r.Code == c })
}

// reasons collects reasons during a build.
type reasons []Reason

func (rs *reasons) add(c Code, key, detail string) {
	*rs = append(*rs, Reason{Code: c, Key: key, Detail: detail})
}

func (rs *reasons) addDep(c Code, d Dependency, detail string) {
	*rs = append(*rs, Reason{Code: c, Key: d.Switch, Detail: detail, Dependency: d})
}

// inputScoped lists the codes that describe the whole input, in priority order.
var inputScoped = []Code{CodeUnverifiedArtifact, CodePolicyConflict, CodeFlagProblems, CodeTooManyProposals, CodeTooManyDependencies}

// priority is the sort rank of a code: its index in [inputScoped], or len(inputScoped) for a per-key code.
func priority(c Code) int {
	if i := slices.Index(inputScoped, c); i >= 0 {
		return i
	}
	return len(inputScoped)
}

// err returns nil for no reasons, else a sorted, capped [RejectError].
func (rs *reasons) err() error {
	if len(*rs) == 0 {
		return nil
	}
	out := slices.Clone(*rs)
	slices.SortFunc(out, func(a, b Reason) int {
		return cmp.Or(
			cmp.Compare(priority(a.Code), priority(b.Code)), cmp.Compare(a.Code, b.Code), cmp.Compare(a.Key, b.Key),
			cmp.Compare(a.Dependency.When, b.Dependency.When), cmp.Compare(a.Dependency.Requires, b.Dependency.Requires),
			cmp.Compare(a.Dependency.Is, b.Dependency.Is), cmp.Compare(a.Detail, b.Detail),
		)
	})
	e := &RejectError{Reasons: out}
	if len(out) > MaxReasons {
		e.Reasons, e.Omitted = out[:MaxReasons], len(out)-MaxReasons
	}
	return e
}
