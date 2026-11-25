// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package specplan

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Errors.
var (
	// ErrInvalid is wrapped by every [Error]. Nothing of the offending value is echoed: plans and scenarios are
	// untrusted (SEC-1).
	ErrInvalid = errors.New("specplan: invalid")
	// ErrSwitchIntroduction is wrapped by [CheckSwitchIntroduction] failures.
	ErrSwitchIntroduction = errors.New("specplan: wrong switch introduction")
)

// Error says which field is invalid and why. It never echoes the field's value.
type Error struct {
	Field  string
	Reason string
	// Cause is the error of a nested check, such as a non-switchable declaration. It is wrapped too.
	Cause error
}

func (e *Error) Error() string {
	s := "specplan: invalid: " + e.Field + ": " + e.Reason
	if e.Cause != nil {
		s += ": " + e.Cause.Error()
	}
	return s
}

// Unwrap returns [ErrInvalid] and the cause.
func (e *Error) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrInvalid}
	}
	return []error{ErrInvalid, e.Cause}
}

func bad(field, reason string) error { return &Error{Field: field, Reason: reason} }

// validLine accepts one printable line: valid UTF-8 of 1 to limit bytes, no control or format characters, no newline
// and no line or paragraph separator.
func validLine(s string, limit int) bool {
	if s == "" || len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029 {
			return false
		}
	}
	return true
}

// validText accepts text of 1 to limit bytes that may span lines: valid UTF-8, no control character other than the
// newline, no format character and no line or paragraph separator.
func validText(s string, limit int) bool {
	if s == "" || len(s) > limit || !utf8.ValidString(s) || strings.TrimSpace(s) == "" {
		return false
	}
	for _, r := range s {
		if r == '\n' {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029 {
			return false
		}
	}
	return true
}
