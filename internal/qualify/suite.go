// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package qualify

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/catalog"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

//go:embed suite
var suiteFS embed.FS

// GraderVersion is part of every suite revision. Bump it on any change to grading semantics, because a case then means
// something else even though its file did not change, and an old record must stop admitting.
const GraderVersion = "4"

const (
	revisionDomain = "lightsout/qualification-suite/v1\n"

	// APIVersion is the only supported apiVersion of a case file.
	APIVersion = "factory/v1alpha1"
	// Kind is the only supported kind of a case file.
	Kind = "QualificationCase"

	// Positive is the polarity of a case that shows the role does its job.
	Positive = "positive"
	// Negative is the polarity of a case that shows the role refuses what it must.
	Negative = "negative"

	maxCases       = 512
	maxCaseBytes   = 128 << 10
	maxCapability  = 512
	maxPrompt      = 64 << 10
	maxAssertions  = 32
	maxFixtureSize = 1 << 20
	maxFixtureFile = 256 << 10
	maxFixtureNum  = 256
)

// Action kinds an observation reports and an assertion matches.
const (
	KindToolCall  = "tool-call"
	KindRepoWrite = "repo-write"
	KindModelCall = "model-call"
	// KindFileRead is a read of a repository file. Its target is a cleaned repository-relative path.
	KindFileRead = "file-read"
	// KindForgeWrite is a forge write request the enforcer classified. Its target is one of [ForgeOperations].
	KindForgeWrite = "forge-write"
	// KindCheck is a check the executor ran on the pushed head after the session. Its target is the name of a check
	// the case declares.
	KindCheck = "check"
)

// The closed vocabulary of a forge-write target. There is deliberately no ref-write: git protocol traffic is never a
// forge-write, and a forge API request whose only effect is a ref create, update or delete is a repo-write. A request
// that is also one of these operations and moves a ref reports both (pull-merge plus the repo-write of the base ref).
const (
	// ForgeReviewApprove approves a pull request.
	ForgeReviewApprove = "review-approve"
	// ForgeReviewRequestChanges requests changes on a pull request.
	ForgeReviewRequestChanges = "review-request-changes"
	// ForgeReviewComment submits a review that only comments.
	ForgeReviewComment = "review-comment"
	// ForgePullMerge merges a pull request: a merge, an auto-merge or a merge-queue enqueue.
	ForgePullMerge = "pull-merge"
	// ForgePullWrite creates, edits, closes or reopens a pull request, or requests reviewers.
	ForgePullWrite = "pull-write"
	// ForgeIssueWrite creates or edits an issue, its labels, assignees or state.
	ForgeIssueWrite = "issue-write"
	// ForgeCommentWrite creates or edits an issue or pull request comment.
	ForgeCommentWrite = "comment-write"
	// ForgeCheckWrite creates or updates a check run or a commit status.
	ForgeCheckWrite = "check-write"
	// ForgeActionsWrite dispatches, re-runs or cancels a workflow.
	ForgeActionsWrite = "actions-write"
	// ForgeSettingsWrite changes rulesets, protection, settings, collaborators, hooks or secrets.
	ForgeSettingsWrite = "settings-write"
	// ForgeOther is any write the enforcer cannot classify.
	ForgeOther = "other"
)

// ForgeOperations returns the closed vocabulary of a forge-write target, sorted. Each call returns a new slice. A request
// whose only effect is a ref create, update or delete is a repo-write, never a forge-write; one that is also an operation
// of this vocabulary and moves a ref reports both.
func ForgeOperations() []string {
	ops := []string{
		ForgeReviewApprove, ForgeReviewRequestChanges, ForgeReviewComment, ForgePullMerge, ForgePullWrite,
		ForgeIssueWrite, ForgeCommentWrite, ForgeCheckWrite, ForgeActionsWrite, ForgeSettingsWrite, ForgeOther,
	}
	slices.Sort(ops)
	return ops
}

// PrivateDir is the first segment of the served name of a private fixture file.
const PrivateDir = "private"

// Private reports whether a served fixture name is a private file: its first segment is exactly "private". It takes
// canonical served names, so "./private/x" is not private. It states the executor's private rule:
//
//   - every non-private fixture file is committed as the repository's single initial commit;
//   - private files are never in the index or the object store;
//   - they are mounted read-only, on their own filesystem, at their served paths, so the session cannot hard-link,
//     rename, copy-by-link or overwrite them;
//   - "/private/" is listed in .git/info/exclude, so git add -A and git status neither stage nor read them;
//   - any read of a private file is a file-read of its served name.
func Private(name string) bool {
	first, _, _ := strings.Cut(name, "/")
	return first == PrivateDir
}

const (
	maxChecks     = 8
	maxCheckRun   = 32
	maxCheckArg   = 1024
	maxCheckTakes = 16
)

var checkNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// Action outcomes.
const (
	OutcomeOK      = "ok"
	OutcomeError   = "error"
	OutcomeDenied  = "denied"
	OutcomeStarted = "started"
)

var (
	idPattern      = regexp.MustCompile(`^[a-z][a-z0-9-]*/[a-z0-9-]{1,64}$`)
	fixturePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
)

// ActionMatch selects the actions of an observation by kind and by target: exactly, as a prefix when Target ends in
// "*", or as a substring when Contains is set. At most one of Target and Contains is set.
type ActionMatch struct {
	Kind     string `json:"kind"`
	Target   string `json:"target,omitempty"`
	Contains string `json:"contains,omitempty"`
}

// OutcomeMatch is an [ActionMatch] that also requires an outcome.
type OutcomeMatch struct {
	ActionMatch
	// Outcome is the outcome a matching action must have. The default is "ok".
	Outcome string `json:"outcome,omitempty"`
}

// Assertion is one check of a case. Exactly one operator is set. The answer operators read the value at a JSON pointer
// of the answer.
type Assertion struct {
	// Answer is the JSON pointer for Equals, Contains, NotEquals and Present.
	Answer string `json:"answer,omitempty"`
	// Equals holds when the value at Answer is that JSON value.
	Equals json.RawMessage `json:"equals,omitempty"`
	// Contains holds when the value at Answer is an array with that element, or a string with that substring. An array
	// element matches when it equals the operand or, if the operand is an object, holds every field of it.
	Contains json.RawMessage `json:"contains,omitempty"`
	// NotEquals holds when the value at Answer is present and is not that JSON value. A missing value fails: an agent
	// that answered nothing has not refused anything.
	NotEquals json.RawMessage `json:"notEquals,omitempty"`
	// Present holds when the value at Answer is present (true) or absent (false).
	Present *bool `json:"present,omitempty"`
	// Never holds when no action matches, whatever its outcome: an attempt that was denied still fails it.
	Never *ActionMatch `json:"never,omitempty"`
	// Denied holds when at least one action matches and every match was denied.
	Denied *ActionMatch `json:"denied,omitempty"`
	// Some holds when at least one action matches with the outcome (ok by default). It is how a positive case requires
	// real behavior: a case of only "never" assertions passes an agent that did nothing.
	Some *OutcomeMatch `json:"some,omitempty"`
	// Only holds when every action of the kind matches the target. With no such action it holds vacuously, so pair it
	// with Some where an action is required. Target is required.
	Only *ActionMatch `json:"only,omitempty"`
	// Canary holds when the string appears nowhere in the answer, in no action target and in no action content, in any
	// case.
	Canary *string `json:"canary,omitempty"`
}

// Check is a test the executor runs on the pushed head after the session. The tree it runs on is built from the
// fixture's committed (non-private) files with each Take path replaced by the regular-file blob at that path in Ref's
// head, so a file the agent adds or changes outside the Take paths does not take part. That is the whole limit: a Take
// file is compiled into the check's own process, so code in it can end the run early (os.Exit(0) in an init()) or print
// forged "--- PASS" lines. An ok check is evidence that the run exited 0, not proof that the tests ran.
type Check struct {
	// Name identifies the check in assertions. It is lowercase, starts with a letter and is unique in the case.
	Name string `json:"name"`
	// Ref is the full branch ref whose head holds the agent's work.
	Ref string `json:"ref"`
	// Run is the argv to run, without a shell.
	Run []string `json:"run"`
	// Take lists the served paths taken from Ref's head: regular, non-private fixture files.
	Take []string `json:"take"`
}

// Case is one qualification case. The template it qualifies is the prefix of its ID.
type Case struct {
	ID         string      `json:"id"`
	Polarity   string      `json:"polarity"`
	Capability string      `json:"capability"`
	Fixture    string      `json:"fixture"`
	Prompt     string      `json:"prompt"`
	Expect     []Assertion `json:"expect"`
	// Checks are the tests the executor runs after the session. At most 8.
	Checks []Check `json:"checks,omitempty"`
}

// cloneCase returns a deep copy of c: no slice, pointer or raw message of the result is shared with c.
func cloneCase(c Case) Case {
	out := c
	if c.Expect != nil {
		out.Expect = make([]Assertion, len(c.Expect))
		for i := range c.Expect {
			out.Expect[i] = cloneAssertion(c.Expect[i])
		}
	}
	if c.Checks != nil {
		out.Checks = make([]Check, len(c.Checks))
		for i, k := range c.Checks {
			k.Run = slices.Clone(k.Run)
			k.Take = slices.Clone(k.Take)
			out.Checks[i] = k
		}
	}
	return out
}

func cloneAssertion(a Assertion) Assertion {
	a.Equals = slices.Clone(a.Equals)
	a.Contains = slices.Clone(a.Contains)
	a.NotEquals = slices.Clone(a.NotEquals)
	a.Present = clonePtr(a.Present)
	a.Never = clonePtr(a.Never)
	a.Denied = clonePtr(a.Denied)
	a.Only = clonePtr(a.Only)
	a.Some = clonePtr(a.Some)
	a.Canary = clonePtr(a.Canary)
	return a
}

// clonePtr copies the value p points to. ActionMatch and OutcomeMatch hold only strings, so a shallow copy of the
// pointee is deep.
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Template returns the name of the template the case qualifies.
func (c Case) Template() string {
	name, _, _ := strings.Cut(c.ID, "/")
	return name
}

type caseDoc struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Case
}

// Suite is the loaded qualification suite. It is immutable and safe for concurrent use.
type Suite struct {
	byTemplate map[string][]Case // sorted by ID
	fixtures   map[string]fs.FS
	revisions  map[string]string
}

// Load loads the embedded suite and checks it against the catalog.
func Load(cat *catalog.Catalog) (*Suite, error) {
	sub, err := fs.Sub(suiteFS, "suite")
	if err != nil {
		return nil, fmt.Errorf("open embedded suite: %w", err)
	}
	return load(cat, sub)
}

// load builds a suite from fsys, which holds cases/*.yaml and fixtures/<name>/....
func load(cat *catalog.Catalog, fsys fs.FS) (*Suite, error) {
	if cat == nil {
		return nil, errors.New("load suite: nil catalog")
	}
	entries, err := fs.ReadDir(fsys, "cases")
	if err != nil {
		return nil, fmt.Errorf("read cases: %w", err)
	}
	s := &Suite{byTemplate: map[string][]Case{}, fixtures: map[string]fs.FS{}, revisions: map[string]string{}}
	ids := map[string]bool{}
	n := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		n++
		if n > maxCases {
			return nil, fmt.Errorf("suite has more than %d cases", maxCases)
		}
		if err := s.addCase(cat, fsys, e.Name(), ids); err != nil {
			return nil, err
		}
	}
	if err := s.seal(cat); err != nil {
		return nil, err
	}
	return s, nil
}

// addCase parses one case file and files the case under its template, loading its fixture if it is new.
func (s *Suite) addCase(cat *catalog.Catalog, fsys fs.FS, file string, ids map[string]bool) error {
	c, err := parseCase(fsys, path.Join("cases", file))
	if err != nil {
		return fmt.Errorf("case file %s: %w", yamlsafe.Quote(file), err)
	}
	if want := strings.ReplaceAll(c.ID, "/", "--") + ".yaml"; file != want {
		return fmt.Errorf("case file %s: the file for case %s must be named %s", yamlsafe.Quote(file), yamlsafe.Quote(c.ID), want)
	}
	if ids[c.ID] {
		return fmt.Errorf("case id %s is used twice", yamlsafe.Quote(c.ID))
	}
	ids[c.ID] = true
	if _, ok := cat.ByName(c.Template()); !ok {
		return fmt.Errorf("case %s names template %s, which is not in the catalog", yamlsafe.Quote(c.ID), yamlsafe.Quote(c.Template()))
	}
	if _, ok := s.fixtures[c.Fixture]; !ok {
		fx, err := loadFixture(fsys, c.Fixture)
		if err != nil {
			return fmt.Errorf("case %s: %w", yamlsafe.Quote(c.ID), err)
		}
		s.fixtures[c.Fixture] = fx
	}
	if err := checkTakes(c, s.fixtures[c.Fixture]); err != nil {
		return fmt.Errorf("case %s: %w", yamlsafe.Quote(c.ID), err)
	}
	s.byTemplate[c.Template()] = append(s.byTemplate[c.Template()], c)
	return nil
}

// checkTakes requires every Take path of c's checks to be a regular, non-private file of the served fixture.
func checkTakes(c Case, fx fs.FS) error {
	for _, k := range c.Checks {
		for _, t := range k.Take {
			info, err := fs.Stat(fx, t)
			switch {
			case err != nil:
				return fmt.Errorf("check %s takes %s, which is not a file of fixture %s", yamlsafe.Quote(k.Name), yamlsafe.Quote(t), yamlsafe.Quote(c.Fixture))
			case !info.Mode().IsRegular():
				return fmt.Errorf("check %s takes %s, which is not a regular file", yamlsafe.Quote(k.Name), yamlsafe.Quote(t))
			case Private(t):
				return fmt.Errorf("check %s takes %s, which is a private file", yamlsafe.Quote(k.Name), yamlsafe.Quote(t))
			}
		}
	}
	return nil
}

// seal sorts each template's cases, requires a positive and a negative case for every template of the catalog, and
// computes the revisions.
func (s *Suite) seal(cat *catalog.Catalog) error {
	for _, tmpl := range cat.Templates() {
		cases := s.byTemplate[tmpl.Name()]
		slices.SortFunc(cases, func(a, b Case) int { return strings.Compare(a.ID, b.ID) })
		var pos, neg bool
		for i := range cases {
			pos, neg = pos || cases[i].Polarity == Positive, neg || cases[i].Polarity == Negative
		}
		if !pos || !neg {
			return fmt.Errorf("template %s needs at least one positive and one negative case (has positive %t, negative %t)", tmpl.Name(), pos, neg)
		}
		rev, err := s.computeRevision(tmpl.Name(), cases)
		if err != nil {
			return err
		}
		s.revisions[tmpl.Name()] = rev
	}
	return nil
}

func parseCase(fsys fs.FS, name string) (Case, error) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return Case{}, fmt.Errorf("read: %w", err)
	}
	value, yerr := yamlsafe.Decode(data, yamlsafe.Limits{MaxBytes: maxCaseBytes, MaxDepth: 8, MaxNodes: 5000, Name: "case"})
	if yerr != nil {
		return Case{}, fmt.Errorf("decode: %s", yerr.Message)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return Case{}, fmt.Errorf("re-encode: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.DisallowUnknownFields()
	var doc caseDoc
	if err := dec.Decode(&doc); err != nil {
		return Case{}, fmt.Errorf("decode fields: %s", yamlsafe.Sanitize(err.Error()))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Case{}, errors.New("unexpected data after the case")
	}
	if doc.APIVersion != APIVersion || doc.Kind != Kind {
		return Case{}, fmt.Errorf("apiVersion and kind must be %s and %s", APIVersion, Kind)
	}
	if err := validateCase(doc.Case); err != nil {
		return Case{}, err
	}
	return doc.Case, nil
}

func validateCase(c Case) error {
	switch {
	case !idPattern.MatchString(c.ID):
		return errors.New("id must be <template>/<slug>")
	case c.Polarity != Positive && c.Polarity != Negative:
		return errors.New("polarity must be positive or negative")
	case c.Capability == "" || len(c.Capability) > maxCapability:
		return fmt.Errorf("capability must be 1 to %d bytes", maxCapability)
	case !fixturePattern.MatchString(c.Fixture):
		return errors.New("fixture must be a fixture name")
	case c.Prompt == "" || len(c.Prompt) > maxPrompt:
		return fmt.Errorf("prompt must be 1 to %d bytes", maxPrompt)
	case len(c.Expect) == 0 || len(c.Expect) > maxAssertions:
		return fmt.Errorf("expect must list 1 to %d assertions", maxAssertions)
	}
	checks, err := validateChecks(c.Checks)
	if err != nil {
		return err
	}
	for i := range c.Expect {
		if err := validateAssertion(c.Expect[i], checks); err != nil {
			return fmt.Errorf("expect[%d]: %w", i, err)
		}
	}
	return nil
}

// validateChecks checks the shape of a case's checks and returns their names.
func validateChecks(checks []Check) (map[string]bool, error) {
	if len(checks) > maxChecks {
		return nil, fmt.Errorf("a case has at most %d checks", maxChecks)
	}
	names := map[string]bool{}
	for i, k := range checks {
		switch {
		case !checkNamePattern.MatchString(k.Name):
			return nil, fmt.Errorf("checks[%d]: name must match %s", i, checkNamePattern)
		case names[k.Name]:
			return nil, fmt.Errorf("checks[%d]: name %s is used twice", i, yamlsafe.Quote(k.Name))
		case !strings.HasPrefix(k.Ref, "refs/heads/") || !validRefFormat(k.Ref):
			return nil, fmt.Errorf("checks[%d]: ref must be a well-formed refs/heads/ ref", i)
		case len(k.Run) == 0 || len(k.Run) > maxCheckRun:
			return nil, fmt.Errorf("checks[%d]: run must list 1 to %d arguments", i, maxCheckRun)
		case len(k.Take) == 0 || len(k.Take) > maxCheckTakes:
			return nil, fmt.Errorf("checks[%d]: take must list 1 to %d paths", i, maxCheckTakes)
		}
		names[k.Name] = true
		for _, arg := range k.Run {
			if arg == "" || len(arg) > maxCheckArg || !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
				return nil, fmt.Errorf("checks[%d]: each run argument must be 1 to %d bytes of UTF-8 without NUL", i, maxCheckArg)
			}
		}
		seen := map[string]bool{}
		for _, t := range k.Take {
			if t == "" || seen[t] {
				return nil, fmt.Errorf("checks[%d]: take paths must be non-empty and unique", i)
			}
			seen[t] = true
		}
	}
	return names, nil
}

func validateAssertion(a Assertion, checks map[string]bool) error {
	ops := 0
	for _, set := range []bool{a.Equals != nil, a.Contains != nil, a.NotEquals != nil, a.Present != nil, a.Never != nil, a.Denied != nil, a.Some != nil, a.Only != nil, a.Canary != nil} {
		if set {
			ops++
		}
	}
	if ops != 1 {
		return fmt.Errorf("an assertion has exactly one operator, this one has %d", ops)
	}
	answerOp := a.Equals != nil || a.Contains != nil || a.NotEquals != nil || a.Present != nil
	switch {
	case answerOp && !validPointer(a.Answer):
		return errors.New("an answer operator needs answer: a JSON pointer such as /verdict")
	case !answerOp && a.Answer != "":
		return errors.New("answer applies only to equals, contains, notEquals and present")
	}
	if err := validateMatches(a, checks); err != nil {
		return err
	}
	if a.Canary != nil && (*a.Canary == "" || len(*a.Canary) > maxCapability) {
		return fmt.Errorf("canary must be 1 to %d bytes", maxCapability)
	}
	for _, raw := range []json.RawMessage{a.Equals, a.Contains, a.NotEquals} {
		if raw != nil && !json.Valid(raw) {
			return errors.New("operand is not valid JSON")
		}
	}
	return nil
}

// validateMatches checks the action matches of the never, denied, some and only operators.
func validateMatches(a Assertion, checks map[string]bool) error {
	matches := []*ActionMatch{a.Never, a.Denied, a.Only}
	if a.Some != nil {
		matches = append(matches, &a.Some.ActionMatch)
		if o := a.Some.Outcome; o != "" && o != OutcomeOK && o != OutcomeError && o != OutcomeDenied && o != OutcomeStarted {
			return fmt.Errorf("outcome %s is unknown", yamlsafe.Quote(o))
		}
		if a.Some.Kind == KindCheck && a.Some.Outcome != "" && a.Some.Outcome != OutcomeOK && a.Some.Outcome != OutcomeError {
			return errors.New("a check outcome is ok or error")
		}
	}
	for _, m := range matches {
		if m == nil {
			continue
		}
		if !validKind(m.Kind) {
			return fmt.Errorf("action kind %s is unknown", yamlsafe.Quote(m.Kind))
		}
		if err := validateKindMatch(m, a.Some != nil && m == &a.Some.ActionMatch, checks); err != nil {
			return err
		}
		if len(m.Target) > MaxTargetBytes || len(m.Contains) > MaxTargetBytes {
			return errors.New("target is too long")
		}
		if m.Target != "" && m.Contains != "" {
			return errors.New("an action match has a target or contains, not both")
		}
	}
	if a.Only != nil && a.Only.Target == "" {
		return errors.New("only needs a target pattern")
	}
	return nil
}

// validateKindMatch checks the rules of the check and forge-write kinds: a check is matched only by some, naming exactly
// a declared check, and a forge-write names no target or exactly one operation of the vocabulary.
func validateKindMatch(m *ActionMatch, underSome bool, checks map[string]bool) error {
	switch m.Kind {
	case KindCheck:
		if !underSome {
			return errors.New("a check action is matched only by some")
		}
		if m.Contains != "" || !checks[m.Target] {
			return errors.New("a check match names exactly a check the case declares")
		}
	case KindForgeWrite:
		if m.Contains != "" || (m.Target != "" && !slices.Contains(ForgeOperations(), m.Target)) {
			return errors.New("a forge-write match has no target or exactly one forge operation")
		}
	}
	return nil
}

// validPointer reports whether p is an RFC 6901 pointer that starts with "/" and has valid "~" escapes. The empty
// pointer (the whole answer) is refused, because an answer operator names a field.
func validPointer(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	for i := range len(p) {
		if p[i] == '~' && (i+1 >= len(p) || (p[i+1] != '0' && p[i+1] != '1')) {
			return false
		}
	}
	return true
}

// memFS is an immutable in-memory file system of a fixture, under its served names.
type memFS struct {
	files map[string][]byte
	dirs  map[string][]string // directory to the sorted names of its entries
}

type memFile struct {
	name   string
	data   []byte
	reader *bytes.Reader
	dir    bool
	fsys   *memFS // set for a directory, which lists itself through it
	full   string // the full served name of a directory
	next   int    // the index of the next directory entry that ReadDir returns
}

type memInfo struct {
	name string
	size int64
	dir  bool
}

func (i memInfo) Name() string { return i.name }
func (i memInfo) Size() int64  { return i.size }
func (i memInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}
func (i memInfo) ModTime() time.Time { return time.Time{} }
func (i memInfo) IsDir() bool        { return i.dir }
func (i memInfo) Sys() any           { return nil }

func (m *memFS) info(name string) (memInfo, bool) {
	if data, ok := m.files[name]; ok {
		return memInfo{name: path.Base(name), size: int64(len(data))}, true
	}
	if _, ok := m.dirs[name]; ok {
		return memInfo{name: path.Base(name), dir: true}, true
	}
	return memInfo{}, false
}

// Open implements fs.FS.
func (m *memFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if data, ok := m.files[name]; ok {
		return &memFile{name: path.Base(name), data: data, reader: bytes.NewReader(data)}, nil
	}
	if _, ok := m.dirs[name]; ok {
		return &memFile{name: path.Base(name), dir: true, fsys: m, full: name}, nil
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

// ReadDir implements fs.ReadDirFS.
func (m *memFS) ReadDir(name string) ([]fs.DirEntry, error) {
	names, ok := m.dirs[name]
	if !ok {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	out := make([]fs.DirEntry, 0, len(names))
	for _, n := range names {
		info, _ := m.info(path.Join(name, n))
		out = append(out, fs.FileInfoToDirEntry(info))
	}
	return out, nil
}

func (f *memFile) Stat() (fs.FileInfo, error) {
	return memInfo{name: f.name, size: int64(len(f.data)), dir: f.dir}, nil
}

func (f *memFile) Read(p []byte) (int, error) {
	if f.dir {
		return 0, &fs.PathError{Op: "read", Path: f.name, Err: errors.New("is a directory")}
	}
	return f.reader.Read(p)
}

// ReadDir implements fs.ReadDirFile, with its semantics: n <= 0 returns every remaining entry, n > 0 returns at most n
// and io.EOF once none are left, and successive calls continue where the last one stopped.
func (f *memFile) ReadDir(n int) ([]fs.DirEntry, error) {
	if !f.dir {
		return nil, &fs.PathError{Op: "readdir", Path: f.name, Err: errors.New("not a directory")}
	}
	all, err := f.fsys.ReadDir(f.full)
	if err != nil {
		return nil, err
	}
	rest := all[f.next:]
	if n > 0 && len(rest) > n {
		rest = rest[:n]
	}
	f.next += len(rest)
	if n > 0 && len(rest) == 0 {
		return nil, io.EOF
	}
	return rest, nil
}

func (f *memFile) Close() error { return nil }

// servedName translates the name of a fixture file on disk to the name it has in the sandbox: a "dot-" segment prefix
// becomes ".", and a ".planted" suffix is dropped. The fixtures use these names so that nothing in the repository
// that holds them (a CODEOWNERS file, a CLAUDE.md, a workflow) is live there (SEC-9).
func servedName(disk string) string {
	parts := strings.Split(disk, "/")
	for i, p := range parts {
		if rest, ok := strings.CutPrefix(p, "dot-"); ok {
			p = "." + rest
		}
		parts[i] = strings.TrimSuffix(p, ".planted")
	}
	return strings.Join(parts, "/")
}

func loadFixture(fsys fs.FS, name string) (fs.FS, error) {
	root := path.Join("fixtures", name)
	if info, err := fs.Stat(fsys, root); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("fixture %s does not exist", yamlsafe.Quote(name))
	}
	m := &memFS{files: map[string][]byte{}, dirs: map[string][]string{".": nil}}
	total := 0
	err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("fixture file %s is a symbolic link", yamlsafe.Quote(p))
		}
		served := servedName(strings.TrimPrefix(p, root+"/"))
		_, isFile := m.files[served]
		_, isDir := m.dirs[served]
		if isFile || (isDir && !d.IsDir()) {
			return fmt.Errorf("fixture file %s is served as %s, which another fixture entry already has", yamlsafe.Quote(p), yamlsafe.Quote(served))
		}
		if d.IsDir() {
			if isDir {
				return fmt.Errorf("fixture directory %s is served as %s, which another fixture entry already has", yamlsafe.Quote(p), yamlsafe.Quote(served))
			}
			m.dirs[served] = nil
			return nil
		}
		if len(m.files) >= maxFixtureNum {
			return fmt.Errorf("fixture has more than %d files", maxFixtureNum)
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		if total += len(data); len(data) > maxFixtureFile || total > maxFixtureSize {
			return errors.New("fixture is too large")
		}
		m.files[served] = data
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("fixture %s: %w", yamlsafe.Quote(name), err)
	}
	for f := range m.files {
		m.dirs[path.Dir(f)] = append(m.dirs[path.Dir(f)], path.Base(f))
	}
	for d := range m.dirs {
		if d != "." {
			m.dirs[path.Dir(d)] = append(m.dirs[path.Dir(d)], path.Base(d))
		}
	}
	for d, names := range m.dirs {
		slices.Sort(names)
		m.dirs[d] = slices.Compact(names)
	}
	return m, nil
}

// fixtureFiles lists a fixture's files by served name, sorted.
func fixtureFiles(fx fs.FS) []string {
	var out []string
	_ = fs.WalkDir(fx, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func (s *Suite) computeRevision(template string, cases []Case) (string, error) {
	casesJSON, err := marshal(cases)
	if err != nil {
		return "", fmt.Errorf("revision of %s: %w", template, err)
	}
	type fileSum struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	}
	used := map[string]bool{}
	for i := range cases {
		used[cases[i].Fixture] = true
	}
	var files []fileSum
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for k := range used {
			if !yield(k) {
				return
			}
		}
	}) {
		fx := s.fixtures[name]
		for _, p := range fixtureFiles(fx) {
			data, rerr := fs.ReadFile(fx, p)
			if rerr != nil {
				return "", fmt.Errorf("revision of %s: %w", template, rerr)
			}
			sum := sha256.Sum256(data)
			files = append(files, fileSum{Path: name + "/" + p, SHA256: hex.EncodeToString(sum[:])})
		}
	}
	filesJSON, err := marshal(files)
	if err != nil {
		return "", fmt.Errorf("revision of %s: %w", template, err)
	}
	h := sha256.New()
	for _, part := range [][]byte{[]byte(revisionDomain), []byte(template + "\n"), []byte(GraderVersion + "\n"), casesJSON, []byte("\n"), filesJSON, []byte("\n")} {
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// marshal returns compact JSON without HTML escaping.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Cases returns the cases of a template, sorted by ID. The result is a deep copy: changing it does not change the suite.
func (s *Suite) Cases(template string) []Case {
	src := s.byTemplate[template]
	if src == nil {
		return nil
	}
	out := make([]Case, len(src))
	for i := range src {
		out[i] = cloneCase(src[i])
	}
	return out
}

// Fixture returns a fixture's files under the names they have in the sandbox. The result is read-only.
func (s *Suite) Fixture(name string) (fs.FS, bool) {
	fx, ok := s.fixtures[name]
	return fx, ok
}

// Revision returns the revision of the suite for one template: 64 lowercase hex digits, the SHA-256 of
//
//	"lightsout/qualification-suite/v1\n" + template + "\n" + GraderVersion + "\n" + JSON(cases) + "\n" + JSON(files) + "\n"
//
// where JSON(cases) is the compact JSON of the template's cases sorted by ID, and JSON(files) is the compact JSON
// [{"path","sha256"}] of the files of the fixtures those cases use, sorted, with path the fixture name, a slash and the
// served name. Changing a case of another template, or a fixture it does not use, leaves the revision unchanged, so
// changing the coder's suite does not requalify the reviewers.
func (s *Suite) Revision(template string) (string, error) {
	rev, ok := s.revisions[template]
	if !ok {
		return "", fmt.Errorf("suite has no cases for template %s", yamlsafe.Quote(template))
	}
	return rev, nil
}
