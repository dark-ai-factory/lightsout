// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/elliott-davis/lightsout/internal/activation"
	"github.com/elliott-davis/lightsout/internal/codeowners"
	"github.com/elliott-davis/lightsout/internal/cost"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/install"
	"github.com/elliott-davis/lightsout/internal/intake"
	"github.com/elliott-davis/lightsout/internal/markdown"
	"github.com/elliott-davis/lightsout/internal/pathglob"
	"github.com/elliott-davis/lightsout/internal/runrecord"
	"github.com/elliott-davis/lightsout/internal/specplan"
)

const (
	// maxMentions bounds the people a notice mentions; the rest are counted.
	maxMentions = 10
	noOwners    = "No code owner could be resolved for these paths."
	// repoTeamPrefix starts the team key of a repo no team lists.
	repoTeamPrefix = "_repo:"
)

var (
	loginPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	teamSlugPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// view is everything a body shows.
type view struct {
	scope     string
	rowID     string
	team      string
	period    string
	milestone string
	est       *specplan.Estimate // nil: no estimate
	budget    *install.Budget    // team notices only
	actual    runrecord.Usage
	failed    runrecord.Usage
	over      []cost.Dimension
	cc        string
}

func ceilMinutes(seconds int64) int64 { return seconds/60 + min(seconds%60, 1) }

func dimName(d cost.Dimension) string {
	switch d {
	case cost.DimTokens:
		return "tokens"
	case cost.DimGPUSeconds:
		return "GPU seconds"
	case cost.DimCIMinutes:
		return "CI minutes"
	}
	return "unknown"
}

func num(v int64) string { return strconv.FormatInt(v, 10) }

func optNum(v *int64, none string) string {
	if v == nil {
		return none
	}
	return num(*v)
}

func teamLabel(team string) string {
	if strings.HasPrefix(team, repoTeamPrefix) {
		return "this repository's team"
	}
	return markdown.Code(team, 200)
}

// render is the body of a notice: the marker line first, then a heading and the table of estimated or budgeted,
// actual and failed usage.
func render(v view) string {
	var b strings.Builder
	b.WriteString(markerLine(v.rowID))
	b.WriteString("\n")
	switch v.scope {
	case scopeFeature:
		b.WriteString("**Lightsout: this feature is over its cost estimate**\n\n")
	case scopeTeam:
		fmt.Fprintf(&b, "**Lightsout: %s is over its monthly budget for %s**\n\n", teamLabel(v.team), markdown.Escape(v.period, 16))
	default:
		fmt.Fprintf(&b, "**Lightsout cost report: %s**\n\n", markdown.Escape(v.milestone, 300))
	}
	b.WriteString("| | Tokens | GPU seconds | CI minutes |\n|---|---:|---:|---:|\n")
	switch {
	case v.budget != nil:
		fmt.Fprintf(&b, "| Budget | %s | %s | %s |\n", optNum(v.budget.Tokens, "no limit"), optNum(v.budget.GPUSeconds, "no limit"), optNum(v.budget.CIMinutes, "no limit"))
	case v.est != nil:
		fmt.Fprintf(&b, "| Estimated | %d | %d | %d |\n", v.est.Tokens, v.est.GPUSeconds, v.est.CIMinutes)
	default:
		b.WriteString("| Estimated | no estimate | no estimate | no estimate |\n")
	}
	fmt.Fprintf(&b, "| Actual | %d | %d | %d |\n", v.actual.Tokens, v.actual.GPUSeconds, ceilMinutes(v.actual.CISeconds))
	fmt.Fprintf(&b, "| Failed attempts | %d | %d | %d |\n", v.failed.Tokens, v.failed.GPUSeconds, ceilMinutes(v.failed.CISeconds))
	if len(v.over) > 0 {
		names := make([]string, len(v.over))
		for i, d := range v.over {
			names[i] = dimName(d)
		}
		fmt.Fprintf(&b, "\nOver: %s.\n", strings.Join(names, ", "))
	}
	if v.scope != scopeReport {
		b.WriteString("\nWork continues: budgets are informational (COST-1).\n")
	}
	if v.cc != "" {
		b.WriteString("\n" + v.cc + "\n")
	}
	return b.String()
}

// markerLine is the first line of every notice. A notice is recognized by the factory's authorship, this marker and its
// exact stored text, so a comment that merely quotes or imitates it is not mistaken for one.
func markerLine(rowID string) string { return "<!-- lightsout:cost:" + rowID + " -->" }

// attrs are the audit attributes of a notice. Keys are lower-case, values non-empty and bounded.
func attrs(v view, planRevision string) map[string]string {
	out := map[string]string{"scope": v.scope}
	set := func(k, val string) {
		if val != "" {
			out[k] = val
		}
	}
	set("plan_revision", planRevision)
	set("milestone", v.milestone)
	set("team", v.team)
	set("period", v.period)
	if v.est != nil {
		out["est_tokens"], out["est_gpu_seconds"], out["est_ci_minutes"] = num(v.est.Tokens), num(v.est.GPUSeconds), num(v.est.CIMinutes)
	}
	if v.budget != nil {
		set("budget_tokens", optNum(v.budget.Tokens, ""))
		set("budget_gpu_seconds", optNum(v.budget.GPUSeconds, ""))
		set("budget_ci_minutes", optNum(v.budget.CIMinutes, ""))
	}
	out["actual_tokens"], out["actual_gpu_seconds"], out["actual_ci_minutes"] = num(v.actual.Tokens), num(v.actual.GPUSeconds), num(ceilMinutes(v.actual.CISeconds))
	out["failed_tokens"], out["failed_gpu_seconds"], out["failed_ci_minutes"] = num(v.failed.Tokens), num(v.failed.GPUSeconds), num(ceilMinutes(v.failed.CISeconds))
	names := make([]string, len(v.over))
	for i, d := range v.over {
		names[i] = string(d)
	}
	set("over", strings.Join(names, ","))
	return out
}

// ccLine names who is told, from the subject of the issue (which the caller has checked is current): the ideator, if
// the forge still knows them, and the code owners of the paths of the issue's classification that may be mentioned. A person is mentioned only if their login has the shape of a GitHub
// login, so no text of the forge or of CODEOWNERS can inject another mention. The no-owner line is added when no owner
// could be resolved or none of them passes the login/slug format check. It returns an error only for a failed lookup
// that a retry may clear.
func (n *Notifier) ccLine(ctx context.Context, issue forge.Issue, subj intake.NoticeSubject, installForge string) (string, error) {
	var mentions []string
	seen := map[string]bool{}
	add := func(m string) {
		if k := strings.ToLower(m); !seen[k] {
			seen[k] = true
			mentions = append(mentions, m)
		}
	}
	if p := subj.Ideator; p != nil && p.Forge == installForge {
		actor, aerr := n.cfg.Forge.GetActor(ctx, p.ID)
		switch {
		case errors.Is(aerr, forge.ErrNotFound):
		case aerr != nil:
			return "", fmt.Errorf("get ideator: %w", aerr)
		case actor.ID == p.ID && actor.Kind == forge.ActorUser && loginPattern.MatchString(actor.Login):
			add("@" + actor.Login)
		}
	}
	owners, err := n.owners(ctx, issue.Repo, subj.Paths)
	if err != nil {
		return "", err
	}
	ownerShown := false
	for _, o := range owners {
		switch {
		case o.Kind == codeowners.OwnerUser && loginPattern.MatchString(o.Login):
			ownerShown = true
			add("@" + o.Login)
		case o.Kind == codeowners.OwnerTeam && loginPattern.MatchString(o.Org) && teamSlugPattern.MatchString(o.Team):
			ownerShown = true
			add("@" + o.Org + "/" + o.Team)
		}
	}
	var lines []string
	if len(mentions) > 0 {
		shown := mentions[:min(len(mentions), maxMentions)]
		line := "cc " + strings.Join(shown, " ")
		if more := len(mentions) - len(shown); more > 0 {
			line += fmt.Sprintf(" and %d more", more)
		}
		lines = append(lines, line)
	}
	if !ownerShown {
		lines = append(lines, noOwners)
	}
	return strings.Join(lines, "\n\n"), nil
}

// owners resolves the mentionable code owners of paths under the repository's active policy. An empty list means no
// owner could be resolved: no active policy, a blocked one, untrusted CODEOWNERS, no or invalid paths, a team too
// large to vet, or no mentionable owner. Other failures are errors.
func (n *Notifier) owners(ctx context.Context, repo forge.RepoID, paths []string) ([]codeowners.Owner, error) {
	if len(paths) == 0 || slices.ContainsFunc(paths, func(p string) bool { return pathglob.ValidatePath(p) != nil }) {
		return nil, nil
	}
	act, err := n.cfg.Policy.Active(ctx, repo)
	var blocked *activation.BlockedError
	if unavailable := errors.Is(err, activation.ErrNoActivePolicy) || errors.As(err, &blocked); unavailable {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read active policy: %w", err)
	}
	if trusted := act != nil && act.Owners != nil && act.OwnersErr == nil; !trusted {
		return nil, nil
	}
	list, err := n.cfg.Owners(ctx, act).MentionableOwners(ctx, paths)
	if errors.Is(err, forge.ErrTooLarge) {
		// A team too large to vet is a fact about the owners, not a failure: the notice still posts, with no owner.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resolve code owners: %w", err)
	}
	return list, nil
}
