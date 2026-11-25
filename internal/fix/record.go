// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package fix

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/oracle"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// Bounds of a record.
const (
	// MaxText bounds the report's observed and expected text and the correction.
	MaxText = 4096
	// MaxCallers and MaxDeltas bound the lists of a record.
	MaxCallers = 64
	MaxDeltas  = 64
	// MaxRecordBytes bounds an encoded record that [Decode] accepts.
	MaxRecordBytes = 64 << 10
	maxPath        = 512
	maxSymbol      = 256
	maxReliance    = 1024
)

// ErrInvalid is wrapped by every [Error]. Nothing of the offending value is echoed: a record is untrusted (SEC-1).
var ErrInvalid = errors.New("fix: invalid")

// Error says which field is invalid and why. It never echoes the field's value.
type Error struct {
	Field  string
	Reason string
}

func (e *Error) Error() string { return "fix: invalid: " + e.Field + ": " + e.Reason }

// Unwrap returns [ErrInvalid].
func (e *Error) Unwrap() error { return ErrInvalid }

func bad(field, reason string) error { return &Error{Field: field, Reason: reason} }

// Record is what QE writes for a Fix (INT-17). The JSON member names are snake_case, except that the nested oracle
// object is a [contract.GateRef] and so uses its keys: producerId, workflowId, workflowRevision and checkId. Every
// member must be present, except that callers[].reliance and deltas[].record, operation and field may be omitted
// because they decode as empty; only those may be empty, and every other text member has a minimum length (see [Record.Validate]). Unknown and duplicate members are
// rejected.
type Record struct {
	Report     Report     `json:"report"`
	Callers    []Caller   `json:"callers"`
	Correction string     `json:"correction"`
	Reproducer Reproducer `json:"reproducer"`
	// Oracle is the oracle the deltas were observed with, pinned to its workflow revision, and CaseManifest the
	// lowercase hex SHA-256 of its case manifest (PIP-13).
	Oracle       contract.GateRef `json:"oracle"`
	CaseManifest string           `json:"case_manifest"`
	// Deltas are the differences the correction is expected to cause, one per difference. An empty list is a Task.
	Deltas []Delta `json:"deltas"`
}

// Report is the defect as reported: what happens, and what should.
type Report struct {
	Observed string `json:"observed"`
	Expected string `json:"expected"`
}

// Caller is code or a client that relies on the old behavior, and how.
type Caller struct {
	Path     string `json:"path"`
	Symbol   string `json:"symbol"`
	Reliance string `json:"reliance"`
}

// Reproducer names the visible test that fails on the baseline and passes with the correction.
type Reproducer struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// Delta is one expected oracle difference.
type Delta struct {
	Case      string `json:"case"`
	Boundary  string `json:"boundary"`
	Record    string `json:"record"`
	Operation string `json:"operation"`
	Field     string `json:"field"`
	Before    Scalar `json:"before"`
	After     Scalar `json:"after"`
}

// Scalar kinds.
const (
	KindNull   = "null"
	KindBool   = "bool"
	KindString = "string"
	KindNumber = "number"
)

// Scalar is a JSON scalar of an oracle difference: a null (empty Text), a bool ("true" or "false"), a string, or a
// number in JSON syntax.
type Scalar struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

var (
	hex64   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hex4064 = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	number  = regexp.MustCompile(`^-?(0|[1-9]\d*)(\.\d+)?$`)
)

// validText accepts text of min to limit bytes: valid UTF-8, no NUL, no control character other than newline and tab.
func validText(s string, minLen, limit int) bool {
	if len(s) < minLen || len(s) > limit || !utf8.ValidString(s) || (minLen > 0 && strings.TrimSpace(s) == "") {
		return false
	}
	for _, r := range s {
		if r == 0 || (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

// ValidText reports whether s is text a record or a note about a fix may hold: 1 to [MaxText] bytes, valid UTF-8, no
// NUL and no control character other than newline and tab.
func ValidText(s string) bool { return validText(s, 1, MaxText) }

// printable accepts printable ASCII of 1 to limit bytes.
func printable(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func validPath(s string) bool { return len(s) <= maxPath && pathglob.ValidatePath(s) == nil }

// validReproducerPath is a valid path that is also printable ASCII, exactly what specplan.RenderFixSpec requires, so
// a record that validates always renders into the fix spec.
func validReproducerPath(s string) bool { return validPath(s) && printable(s, maxPath) }

// scalarText accepts a string of at most oracle.MaxScalar bytes without NUL.
func scalarText(s string) bool { return len(s) <= oracle.MaxScalar && !strings.ContainsRune(s, 0) }

// Validate checks every bound of the record. The error is a *Error wrapping [ErrInvalid] and never echoes a value.
func (r *Record) Validate() error {
	if !validText(r.Report.Observed, 1, MaxText) {
		return bad("report.observed", "want 1 to 4096 bytes of text")
	}
	if !validText(r.Report.Expected, 1, MaxText) {
		return bad("report.expected", "want 1 to 4096 bytes of text")
	}
	if !validText(r.Correction, 1, MaxText) {
		return bad("correction", "want 1 to 4096 bytes of text")
	}
	if len(r.Callers) < 1 || len(r.Callers) > MaxCallers {
		return bad("callers", "want 1 to 64 callers")
	}
	for i := range r.Callers {
		c := &r.Callers[i]
		switch {
		case !validPath(c.Path):
			return bad("callers.path", "must be a valid repository path of at most 512 bytes")
		case !printable(c.Symbol, maxSymbol):
			return bad("callers.symbol", "want 1 to 256 printable ASCII bytes")
		case !validText(c.Reliance, 0, maxReliance):
			return bad("callers.reliance", "want at most 1024 bytes of text")
		}
	}
	if !validReproducerPath(r.Reproducer.Path) {
		return bad("reproducer.path", "must be a printable ASCII repository path of at most 512 bytes")
	}
	if !printable(r.Reproducer.Name, maxSymbol) {
		return bad("reproducer.name", "want 1 to 256 printable ASCII bytes")
	}
	if err := validGateRef(r.Oracle); err != nil {
		return err
	}
	if !hex64.MatchString(r.CaseManifest) {
		return bad("case_manifest", "must be 64 lowercase hex digits")
	}
	if len(r.Deltas) < 1 || len(r.Deltas) > MaxDeltas {
		return bad("deltas", "want 1 to 64 deltas; no delta is a Task")
	}
	for i := range r.Deltas {
		if err := r.Deltas[i].validate(); err != nil {
			return err
		}
	}
	return nil
}

func validGateRef(g contract.GateRef) error {
	if g.ProducerID == "" || g.WorkflowID == "" || g.CheckID == "" {
		return bad("oracle", "producer, workflow and check IDs must not be empty")
	}
	for _, s := range []string{g.ProducerID, string(g.WorkflowID), g.CheckID} {
		if !scalarText(s) || !utf8.ValidString(s) {
			return bad("oracle", "an ID is too long or holds a NUL")
		}
	}
	if !hex4064.MatchString(g.WorkflowRevision) {
		return bad("oracle.workflowRevision", "must be 40 or 64 lowercase hex digits")
	}
	return nil
}

func (d *Delta) validate() error {
	if d.Case == "" || d.Boundary == "" {
		return bad("deltas", "case and boundary must not be empty")
	}
	for _, s := range []string{d.Case, d.Boundary, d.Record, d.Operation, d.Field} {
		if !scalarText(s) || !utf8.ValidString(s) {
			return bad("deltas", "a value is longer than 1024 bytes or holds a NUL")
		}
	}
	if err := d.Before.validate(); err != nil {
		return bad("deltas.before", err.Error())
	}
	if err := d.After.validate(); err != nil {
		return bad("deltas.after", err.Error())
	}
	return nil
}

func (s *Scalar) validate() error {
	switch s.Kind {
	case KindNull:
		if s.Text != "" {
			return errors.New("a null has no text")
		}
	case KindBool:
		if s.Text != "true" && s.Text != "false" {
			return errors.New("a bool is true or false")
		}
	case KindString:
		if !scalarText(s.Text) || !utf8.ValidString(s.Text) {
			return errors.New("a string is at most 1024 bytes without NUL")
		}
	case KindNumber:
		if len(s.Text) > oracle.MaxScalar || !number.MatchString(s.Text) {
			return errors.New("a number is plain JSON number syntax")
		}
	default:
		return errors.New("kind must be null, bool, string or number")
	}
	return nil
}

// Decode reads a record strictly: an unknown member, a duplicate member name, a value of the wrong type, anything
// after the record, or more than 64 KiB is an error (SEC-1). The record is then validated.
func Decode(data []byte) (*Record, error) {
	if len(data) > MaxRecordBytes {
		return nil, bad("record", "larger than 64 KiB")
	}
	var r Record
	if err := json.Unmarshal(data, &r, json.RejectUnknownMembers(true)); err != nil {
		// The json error names members and values of the input, which is untrusted.
		return nil, bad("record", "malformed document, or an unknown or duplicate member")
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// Encode is the canonical encoding of a record: members in the order of the struct. [Decode] reads it back.
func Encode(r *Record) ([]byte, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("encode fix record: %w", err)
	}
	return bytes.Clone(b), nil
}

// Clone returns a deep copy of the record.
func (r *Record) Clone() Record {
	c := *r
	c.Callers = slices.Clone(r.Callers)
	c.Deltas = slices.Clone(r.Deltas)
	return c
}
