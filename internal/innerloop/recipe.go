// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package innerloop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elliott-davis/lightsout/internal/forge"
)

// ErrInvalid means a recipe or an argument is malformed.
var ErrInvalid = errors.New("innerloop: invalid input")

// Source says where a recipe came from.
type Source string

// Recipe sources.
const (
	SourceDevcontainer Source = "devcontainer"
	SourceOnboarder    Source = "onboarder"
)

// Phase is the part of the inner loop a step belongs to.
type Phase string

// Recipe phases.
const (
	PhaseSetup Phase = "setup"
	PhaseBuild Phase = "build"
	PhaseTest  Phase = "test"
)

// Limits.
const (
	maxSteps   = 32
	maxCommand = 1024
	maxBranch  = 255
	maxReason  = 512
)

// Step is one command of a recipe.
type Step struct {
	Phase   Phase  `json:"phase"`
	Command string `json:"command"`
}

// Recipe is how to build and test a repository in a coder's sandbox. It is data: the coder is shown the commands, and the
// harness's own sandbox decides what they can do.
type Recipe struct {
	Repo   forge.RepoID `json:"repo"`
	Branch string       `json:"branch"`
	Source Source       `json:"source"`
	Steps  []Step       `json:"steps"`
}

var refPattern = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

func validBranch(s string) bool {
	return len(s) <= maxBranch && refPattern.MatchString(s) && !strings.Contains(s, "..") && !strings.Contains(s, "//") &&
		!strings.HasPrefix(s, "-") && !strings.HasPrefix(s, "/") && !strings.HasSuffix(s, "/") && !strings.HasSuffix(s, ".") &&
		!strings.HasSuffix(s, ".lock") && !strings.Contains(s, "/.")
}

// validLine says s is one printable line of at most limit bytes. It may be empty only if allowEmpty.
func validLine(s string, limit int, allowEmpty bool) bool {
	if (s == "" && !allowEmpty) || len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}

func validForgeKey(s string) bool {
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

// Validate checks the recipe.
func (r Recipe) Validate() error {
	switch {
	case !validForgeKey(string(r.Repo)):
		return fmt.Errorf("%w: repo %q", ErrInvalid, string(r.Repo))
	case r.Branch == "" || !validBranch(r.Branch):
		return fmt.Errorf("%w: branch %q", ErrInvalid, r.Branch)
	case r.Source != SourceDevcontainer && r.Source != SourceOnboarder:
		return fmt.Errorf("%w: source %q", ErrInvalid, string(r.Source))
	case len(r.Steps) < 1 || len(r.Steps) > maxSteps:
		return fmt.Errorf("%w: %d steps, want 1 to %d", ErrInvalid, len(r.Steps), maxSteps)
	}
	for i, s := range r.Steps {
		if s.Phase != PhaseSetup && s.Phase != PhaseBuild && s.Phase != PhaseTest {
			return fmt.Errorf("%w: step %d phase %q", ErrInvalid, i, string(s.Phase))
		}
		if !validLine(s.Command, maxCommand, false) {
			return fmt.Errorf("%w: step %d command is not one printable line of 1 to %d bytes", ErrInvalid, i, maxCommand)
		}
	}
	return nil
}

// Digest is the 64-hex SHA-256 of the recipe's canonical JSON.
func (r Recipe) Digest() string {
	data, err := json.Marshal(r)
	if err != nil {
		panic(fmt.Sprintf("innerloop: marshal recipe: %v", err)) // strings and slices only
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (r Recipe) clone() Recipe {
	r.Steps = append([]Step(nil), r.Steps...)
	return r
}
