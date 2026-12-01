// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Problem codes of [CheckRole].
const (
	CodeTemplateUnknown        = "template-unknown"
	CodeTemplateDigestMismatch = "template-digest-mismatch"
	CodeTemplateRole           = "template-role"
	CodePermissionExceeds      = "permission-exceeds"
	CodeReviewerTemplate       = "reviewer-template"
	CodeSuiteMissing           = "suite-missing"
)

// Problem is one way a role does not fit its pinned template.
type Problem struct {
	Role string
	Code string
	// Message is escaped and bounded.
	Message string
}

func problem(role, code, format string, args ...any) Problem {
	return Problem{Role: role, Code: code, Message: yamlsafe.Escape(fmt.Sprintf(format, args...), 300)}
}

// CheckRole checks that role is an enabled role of cfg whose pinned template is a genuine template of the catalog
// and that the role fits it (AGD-1, AGD-3, NFR-2):
//
//   - template-unknown: src has no template for the role's pinned digest;
//   - template-digest-mismatch: what src returned is not the pinned template (its blob does not hash to its digest, or
//     its digest is not the pinned one). src is not trusted;
//   - template-role: a non-specialist role is not named like its template, or a specialist role is not a known agent;
//   - permission-exceeds: the role's tools hold a permission the template does not allow;
//   - reviewer-template: the baseline's PR or security reviewer role is not on its own template;
//   - suite-missing: the install accepts no qualification suite for the role's pinned template, so no record of it can
//     admit (admission denies it as suite-not-accepted). This reports it offline.
//
// A known agent (the baseline's knownAgents) must run the specialist template: template-role otherwise (AGD-3).
//
// The error is non-nil only for a nil argument. The config needs no install revision, so a candidate config can be
// checked; the launcher refuses a config without one itself. Problems are sorted by code.
func CheckRole(cfg *install.Config, role string, src Source) ([]Problem, error) {
	_, out, err := VerifyRole(cfg, role, src)
	return out, err
}

// VerifyRole is [CheckRole] that also returns the template it verified: exactly the value that was hashed and
// compared with the pin. A caller that uses the template must use this value and not ask src again, because src is
// not trusted to answer the same way twice (NFR-2, AGT-7). The template is the zero value when a problem of code
// template-unknown or template-digest-mismatch is returned. It needs no install revision.
func VerifyRole(cfg *install.Config, role string, src Source) (Template, []Problem, error) {
	if cfg == nil {
		return Template{}, nil, errors.New("check role: nil install config")
	}
	if src == nil {
		return Template{}, nil, errors.New("check role: nil template source")
	}
	roster := cfg.Roster()
	profile, ok := cfg.Role(role)
	if !ok {
		return Template{}, []Problem{problem(role, CodeTemplateUnknown, "the role is not enabled")}, nil
	}
	pinned := profile.Profile.Template.Digest
	tmpl, ok := src.Template(pinned)
	if !ok {
		return Template{}, []Problem{problem(role, CodeTemplateUnknown, "no template has digest %s", pinned)}, nil
	}
	sum := sha256.Sum256(tmpl.Blob())
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != tmpl.Digest() || tmpl.Digest() != pinned {
		return Template{}, []Problem{problem(role, CodeTemplateDigestMismatch, "the source returned a template that is not %s", pinned)}, nil
	}

	var out []Problem
	known := slices.Contains(roster.KnownAgents, role)
	switch {
	case tmpl.Class() == ClassSpecialistReviewer:
		if !known {
			out = append(out, problem(role, CodeTemplateRole, "a role on the specialist template must be a known agent"))
		}
	case role != tmpl.Name():
		out = append(out, problem(role, CodeTemplateRole, "the role is on template %s: a role runs only the template of its own name", tmpl.Name()))
	case known:
		out = append(out, problem(role, CodeTemplateRole, "a known agent must run the specialist template, not %s", tmpl.Name()))
	}
	allowed := tmpl.Permissions()
	for _, tool := range profile.Profile.Tools {
		for _, p := range tool.Permissions {
			if !slices.Contains(allowed, p) {
				out = append(out, problem(role, CodePermissionExceeds, "tool %s holds %s, which template %s does not allow", tool.Name, p, tmpl.Name()))
			}
		}
	}
	if role == roster.PRReviewer && tmpl.Name() != NamePRReviewer {
		out = append(out, problem(role, CodeReviewerTemplate, "the PR reviewer must run template %s", NamePRReviewer))
	}
	if role == roster.SecurityReviewer && tmpl.Name() != NameSecurityReviewer {
		out = append(out, problem(role, CodeReviewerTemplate, "the security reviewer must run template %s", NameSecurityReviewer))
	}
	if !slices.ContainsFunc(cfg.QualificationSuites(), func(s install.AcceptedSuite) bool { return s.Template == pinned }) {
		out = append(out, problem(role, CodeSuiteMissing, "the install accepts no qualification suite for template %s", pinned))
	}
	sortProblems(out)
	return tmpl, out, nil
}

func sortProblems(ps []Problem) {
	slices.SortStableFunc(ps, func(a, b Problem) int { return cmp.Or(cmp.Compare(a.Role, b.Role), cmp.Compare(a.Code, b.Code)) })
}

// CheckInstall runs [CheckRole] over every enabled role. Problems are sorted by role, then code. A bad role does not
// hide problems of another role. Each enabled known agent that is not on the specialist template gets template-role
// from [CheckRole].
func CheckInstall(cfg *install.Config, src Source) ([]Problem, error) {
	if cfg == nil {
		return nil, errors.New("check install: nil install config")
	}
	if src == nil {
		return nil, errors.New("check install: nil template source")
	}
	var out []Problem
	for _, role := range cfg.Roles() {
		ps, err := CheckRole(cfg, role, src)
		if err != nil {
			return nil, fmt.Errorf("check install: %w", err)
		}
		out = append(out, ps...)
	}
	sortProblems(out)
	return out, nil
}
