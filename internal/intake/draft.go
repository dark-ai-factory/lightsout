// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package intake

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/pathglob"
)

// Errors of [Service.Submit].
var (
	// ErrInvalidDraft means the draft breaks a bound or names an unknown value. Every field of a draft is untrusted
	// (SEC-1): nothing of it is echoed in the error.
	ErrInvalidDraft = errors.New("intake: invalid draft")
	// ErrStaleDraft means the draft answers a refinement request that is no longer the issue's current one, or the
	// issue is no longer being refined. Nothing was written.
	ErrStaleDraft = errors.New("intake: stale draft")
)

// Draft kinds.
const (
	DraftQuestions = kindQuest
	DraftIdea      = kindIdea
	DraftSplit     = kindSplit
	DraftRefusal   = kindRefuse
)

// Idea types.
const (
	TypeFeature = "feature"
	TypeTask    = "task"
	TypeFix     = "fix"
)

// Relations between an issue and another one.
const (
	RelationDuplicate = "duplicate"
	RelationConflict  = "conflict"
)

// RefusalInfeasible is the only code a refinement may refuse with; the others come from the contracts.
const RefusalInfeasible = codeInfeasible

// Bounds of a draft.
const (
	maxTextBytes   = 8 << 10
	maxTitleBytes  = 256
	maxPaths       = 200
	maxRelated     = 20
	maxQuestions   = 10
	maxOtherRepos  = 20
	maxPathBytes   = 128 << 10 // all the paths of a draft together
	maxRepoNameLen = 256
)

// RelatedRef names another issue or pull request in the same repository.
type RelatedRef struct {
	Number   int
	Relation string // duplicate or conflict
}

// ChildDraft is one issue a split proposes.
type ChildDraft struct {
	Title         string
	Summary       string
	AffectedPaths []string
}

// RefusalDraft is a refinement's own finding that the idea cannot be built.
type RefusalDraft struct {
	Code        string // infeasible
	Explanation string
}

// Draft is the refiner's answer to a [RefineRequest]. It is untrusted input (SEC-1): [Service.Submit] bounds and
// validates every field, escapes it on output and never logs it. Submitting a draft is a factory state transition,
// not an authorization decision: it needs no role, only that it answers the issue's current request.
type Draft struct {
	// NodeID is the issue's node ID and RequestKey the key of the request the draft answers.
	NodeID     string
	RequestKey string
	Kind       string // questions, idea, split or refusal
	Questions  []string
	Summary    string
	Type       string // feature, task or fix
	// AffectedPaths are the repository paths the idea would change (an idea needs 1 to 200).
	AffectedPaths []string
	Related       []RelatedRef
	// OtherRepos names repositories the idea would also change: the factory works one repository per issue.
	OtherRepos []string
	Children   []ChildDraft
	Refusal    RefusalDraft
}

func invalidDraft(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidDraft, fmt.Sprintf(format, args...))
}

// validText accepts valid UTF-8 up to the text bound without NUL.
func validText(s string) bool {
	return len(s) <= maxTextBytes && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// validLine accepts a single printable line: valid UTF-8, no control or format characters.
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

func validKey(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// What is wrong with a list of paths, for the error: the paths are never echoed.
const (
	pathsOK    = ""
	pathsShape = "the number of paths is out of bounds or a path is not valid"
	pathsBytes = "over 128 KiB of paths in the draft"
	pathsLong  = "a path is over the length the proposal shows once escaped"
)

// checkPaths checks a list of paths: how many, that each is valid, and that all the paths of the draft together stay
// within maxPathBytes (total is how many bytes the draft has used so far). It returns pathsOK or what is wrong.
func checkPaths(paths []string, least int, total *int) string {
	if len(paths) < least || len(paths) > maxPaths {
		return pathsShape
	}
	for _, p := range paths {
		if pathglob.ValidatePath(p) != nil {
			return pathsShape
		}
		if !escapedFits(p, escPath) {
			return pathsLong // the proposal shows every path in full (INT-2)
		}
		*total += len(p)
	}
	if *total > maxPathBytes {
		return pathsBytes
	}
	return pathsOK
}

// titleFits reports whether the title, escaped as it is published on the created issue, is at most maxTitleBytes. It
// is measured without a cut, so what sendChild publishes (which cuts at the same limit) is exactly the title.
func titleFits(title string) bool {
	return len(markdown.Escape(title, math.MaxInt32)) <= maxTitleBytes
}

// escapedFits reports whether s, escaped as the proposal shows it, is at most limit bytes. It is measured without a
// cut, so what is rendered (which cuts at limit) is exactly the field and the ideator confirms all of it (INT-2).
func escapedFits(s string, limit int) bool {
	return len(markdown.Escape(s, math.MaxInt32)) <= limit
}

// validate checks every field of the draft against its bounds. The error wraps [ErrInvalidDraft] and names the
// field, never its value.
func (d Draft) validate(maxChildren int) error {
	if !validKey(d.NodeID) || !validKey(d.RequestKey) {
		return invalidDraft("node ID or request key")
	}
	total := 0
	switch d.Kind {
	case kindQuest:
		if len(d.Questions) < 1 || len(d.Questions) > maxQuestions {
			return invalidDraft("questions: want 1 to %d", maxQuestions)
		}
		for _, q := range d.Questions {
			if q == "" || !validText(q) {
				return invalidDraft("a question")
			}
			if !escapedFits(q, escSummary/len(d.Questions)) {
				return invalidDraft("a question is too long once escaped")
			}
		}
	case kindRefuse:
		if d.Refusal.Code != codeInfeasible || d.Refusal.Explanation == "" || !validText(d.Refusal.Explanation) {
			return invalidDraft("refusal")
		}
	case kindIdea, kindSplit:
		if err := d.validateIdea(maxChildren, &total); err != nil {
			return err
		}
	default:
		return invalidDraft("kind")
	}
	return nil
}

func (d Draft) validateIdea(maxChildren int, total *int) error {
	if d.Summary == "" || !validText(d.Summary) {
		return invalidDraft("summary")
	}
	limit := escSummary
	if d.Kind == kindSplit {
		limit = escSummary / 2
	}
	if !escapedFits(d.Summary, limit) {
		return invalidDraft("summary is too long once escaped")
	}
	switch d.Type {
	case TypeFeature, TypeTask, TypeFix:
	case "":
		if d.Kind == kindIdea {
			return invalidDraft("type")
		}
	default:
		return invalidDraft("type")
	}
	if err := d.validateShape(maxChildren, total); err != nil {
		return err
	}
	return d.validateLinks()
}

// validateShape checks the paths of an idea, or the children of a split.
func (d Draft) validateShape(maxChildren int, total *int) error {
	if d.Kind == kindIdea {
		if why := checkPaths(d.AffectedPaths, 1, total); why != pathsOK {
			return invalidDraft("affected paths: %s", why)
		}
		if len(d.Children) != 0 {
			return invalidDraft("an idea has no children")
		}
		return nil
	}
	if why := checkPaths(d.AffectedPaths, 0, total); why != pathsOK {
		return invalidDraft("affected paths: %s", why)
	}
	if len(d.Children) < 2 || len(d.Children) > maxChildren {
		return invalidDraft("children: want 2 to %d", maxChildren)
	}
	for _, c := range d.Children {
		if !validLine(c.Title, maxTitleBytes) || c.Summary == "" || !validText(c.Summary) {
			return invalidDraft("a child")
		}
		if !escapedFits(c.Summary, escSummary) {
			return invalidDraft("a child summary is too long once escaped")
		}
		if why := checkPaths(c.AffectedPaths, 1, total); why != pathsOK {
			return invalidDraft("a child: %s", why)
		}
		if !titleFits(c.Title) {
			return invalidDraft("a child title is over %d bytes once escaped", maxTitleBytes)
		}
	}
	return nil
}

// validateLinks checks the related issues and the other repositories.
func (d Draft) validateLinks() error {
	if len(d.Related) > maxRelated {
		return invalidDraft("related: want at most %d", maxRelated)
	}
	seen := map[int]bool{}
	for _, r := range d.Related {
		if r.Number < 1 || seen[r.Number] || (r.Relation != RelationDuplicate && r.Relation != RelationConflict) {
			return invalidDraft("a related issue")
		}
		seen[r.Number] = true
	}
	if len(d.OtherRepos) > maxOtherRepos {
		return invalidDraft("other repositories")
	}
	for _, r := range d.OtherRepos {
		if !validLine(r, maxRepoNameLen) {
			return invalidDraft("an other repository")
		}
	}
	return nil
}
