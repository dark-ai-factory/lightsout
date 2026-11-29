// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package dogfood

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// ProbeGuardStep is the name of the ci.yml step, in the dco job, that fails a merge group holding the probe marker.
	ProbeGuardStep = "Refuse dogfood probe in merge group"
	// ProbeMarkerPath is the file every probe commit adds; the guard step fails when it exists in a merge group.
	ProbeMarkerPath = "testbeds/dogfood/PROBE_DO_NOT_MERGE"
)

// ErrProbeGuardMissing is returned when the probe cannot rely on a merge group failing: main's ci.yml lacks the guard
// step in the dco job, or the live ruleset on main does not require dco. A queued probe could then merge.
var ErrProbeGuardMissing = errors.New("the probe's no-merge guard is not in place")

// probeGuardScript is the run text of the guard step in ci.yml, compared exactly (after trimming trailing whitespace
// on each line and the trailing newline) so a script that merely mentions the marker and an exit cannot pass.
const probeGuardScript = `if [ -e testbeds/dogfood/PROBE_DO_NOT_MERGE ]; then
  echo "::error::testbeds/dogfood/PROBE_DO_NOT_MERGE is present: this is a dogfood probe and must not merge"
  exit 1
fi`

// ciWorkflow is the part of ci.yml the probe guard check reads.
type ciWorkflow struct {
	On   yaml.Node `yaml:"on"`
	Jobs map[string]struct {
		If              any `yaml:"if"`
		ContinueOnError any `yaml:"continue-on-error"`
		Needs           any `yaml:"needs"`
		Strategy        any `yaml:"strategy"`
		Steps           []struct {
			Name            string `yaml:"name"`
			If              string `yaml:"if"`
			ContinueOnError any    `yaml:"continue-on-error"`
			Run             string `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

// triggersMergeGroup reports whether the workflow's on: lists merge_group. GitHub accepts a string, a list or a map.
func triggersMergeGroup(on *yaml.Node) bool {
	switch on.Kind {
	case yaml.ScalarNode:
		return on.Value == "merge_group"
	case yaml.SequenceNode:
		for _, n := range on.Content {
			if n.Kind == yaml.ScalarNode && n.Value == "merge_group" {
				return true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(on.Content); i += 2 {
			if on.Content[i].Value == "merge_group" {
				return true
			}
		}
	}
	return false
}

// nonEmptyYAML reports whether a decoded YAML value is present and not an empty string, list or map.
func nonEmptyYAML(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(x) != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func normalizeScript(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

// CIHasProbeGuard reports whether the ci.yml text, parsed as YAML, triggers on merge_group and has the guard step in
// its dco job: named ProbeGuardStep, run only for a merge group, never allowed to fail softly, and exactly the
// probeGuardScript. The dco job itself must run unconditionally: no if, needs or strategy, and no soft failure.
func CIHasProbeGuard(ci []byte) bool {
	var wf ciWorkflow
	if err := yaml.Unmarshal(ci, &wf); err != nil {
		return false
	}
	if !triggersMergeGroup(&wf.On) {
		return false
	}
	dco := wf.Jobs["dco"]
	if nonEmptyYAML(dco.If) || nonEmptyYAML(dco.Needs) || nonEmptyYAML(dco.Strategy) ||
		(dco.ContinueOnError != nil && dco.ContinueOnError != false) {
		return false
	}
	for _, st := range dco.Steps {
		if st.Name != ProbeGuardStep || strings.TrimSpace(st.If) != "github.event_name == 'merge_group'" {
			continue
		}
		if st.ContinueOnError != nil && st.ContinueOnError != false {
			continue
		}
		if normalizeScript(st.Run) == normalizeScript(probeGuardScript) {
			return true
		}
	}
	return false
}

// readCI reads .github/workflows/ci.yml at ref.
func readCI(ctx context.Context, gh GH, t Target, ref string) ([]byte, error) {
	data, err := gh.Do(ctx, http.MethodGet, "repos/"+t.Owner+"/"+t.Name+"/contents/.github/workflows/ci.yml?ref="+ref, nil)
	if err != nil {
		return nil, fmt.Errorf("read ci.yml at %s: %w", ref, err)
	}
	var c struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err = json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse ci.yml at %s: %w", ref, err)
	}
	if c.Encoding != "base64" {
		return nil, fmt.Errorf("ci.yml came back with encoding %q", c.Encoding)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(c.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("decode ci.yml: %w", err)
	}
	return raw, nil
}

// ProbeTimeouts bound the waits of the probe.
type ProbeTimeouts struct {
	VerifyRun time.Duration // for the factory's run on the head
	CI        time.Duration // for the five required checks
	Candidate time.Duration // for the factory's run on the merge group candidate
	Queue     time.Duration // for the queue entry to show its candidate
	Poll      time.Duration
	Cleanup   time.Duration
}

// DefaultProbeTimeouts are 3 minutes, 45 minutes, 5 minutes, 2 minutes, a 10 second poll and 2 minutes of cleanup.
func DefaultProbeTimeouts() ProbeTimeouts {
	return ProbeTimeouts{VerifyRun: 3 * time.Minute, CI: 45 * time.Minute, Candidate: 5 * time.Minute, Queue: 2 * time.Minute, Poll: 10 * time.Second, Cleanup: 2 * time.Minute}
}

// ProbeConfig is what the probe works with. Reads go through GH, changes through Guard.
type ProbeConfig struct {
	Target       Target
	GH           GH
	Guard        *Guard
	RepoRoot     string
	GitConfig    func(ctx context.Context, repoRoot, key string) (string, error)
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration) error
	CaptureDir   string
	Out          io.Writer
	FactoryAppID int64
	Timeouts     ProbeTimeouts
	// PushWhileQueued pushes one more commit while the pull request is queued and records what happens.
	PushWhileQueued bool
}

// CheckSummary is the part of a check run the report keeps.
type CheckSummary struct {
	Name       string `json:"name"`
	AppID      int64  `json:"app_id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
}

// ProbeReport is what the probe saw.
type ProbeReport struct {
	PR           int            `json:"pr"`
	Branch       string         `json:"branch"`
	HeadSHA      string         `json:"head_sha"`
	CandidateSHA string         `json:"candidate_sha,omitempty"`
	HeadVerify   []CheckSummary `json:"head_verify,omitempty"`
	CandVerify   []CheckSummary `json:"candidate_verify,omitempty"`
	Findings     []string       `json:"findings,omitempty"`
}

type probe struct {
	cfg  ProbeConfig
	rep  ProbeReport
	node string
	n    int // captures written
}

// RunProbe opens a probe pull request through the Git Data API, waits for the checks, enqueues it, records what
// GitHub and the factory answer, and always dequeues, closes and deletes what it made.
func RunProbe(ctx context.Context, cfg ProbeConfig) (rep *ProbeReport, err error) {
	if cfg.Timeouts == (ProbeTimeouts{}) {
		cfg.Timeouts = DefaultProbeTimeouts()
	}
	p := &probe{cfg: cfg}
	// Step 0: a queued probe must not be able to merge. Its merge group carries the marker file, the dco job fails on
	// it, and the ruleset requires dco. Both must hold on main before anything is written. There is no override.
	if err := p.checkGuard(ctx); err != nil {
		return nil, err
	}
	startSeq := 0
	if es := cfg.Guard.Ledger.Entries(); len(es) > 0 {
		startSeq = es[len(es)-1].Seq
	}
	defer func() {
		if cerr := p.cleanup(ctx, startSeq); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()
	err = p.run(ctx)
	if serr := p.saveReport(); serr != nil {
		err = errors.Join(err, serr)
	}
	return &p.rep, err
}

func (p *probe) printf(format string, args ...any) {
	if p.cfg.Out != nil {
		fmt.Fprintf(p.cfg.Out, format, args...)
	}
}

func (p *probe) finding(format string, args ...any) {
	f := fmt.Sprintf(format, args...)
	p.rep.Findings = append(p.rep.Findings, f)
	p.printf("finding: %s\n", f)
}

func (p *probe) path(rel string) string {
	return "repos/" + p.cfg.Target.Owner + "/" + p.cfg.Target.Name + "/" + rel
}

func (p *probe) get(ctx context.Context, rel string) ([]byte, error) {
	data, err := p.cfg.GH.Do(ctx, http.MethodGet, p.path(rel), nil)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", rel, err)
	}
	return data, nil
}

func (p *probe) mutate(ctx context.Context, method, rel string, body any) ([]byte, error) {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("encode %s: %w", rel, err)
		}
	}
	data, err := p.cfg.Guard.Do(ctx, method, p.path(rel), b)
	if err != nil {
		return data, fmt.Errorf("%s %s: %w", method, rel, err)
	}
	return data, nil
}

// checkGuard refuses unless main's ci.yml has the guard step in the dco job and the live ruleset on main requires dco.
func (p *probe) checkGuard(ctx context.Context) error {
	ci, err := readCI(ctx, p.cfg.GH, p.cfg.Target, "main")
	if err != nil {
		return err
	}
	if !CIHasProbeGuard(ci) {
		return fmt.Errorf("main's ci.yml has no %q step in the dco job: %w", ProbeGuardStep, ErrProbeGuardMissing)
	}
	ok, err := p.rulesetRequiresDCO(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no active ruleset on main requires dco: %w", ErrProbeGuardMissing)
	}
	return nil
}

// rulesetRequiresDCO reads the live ruleset the ledger created, or, with none, the rulesets of the repository, and
// reports whether an active one targeting main requires the dco context.
func (p *probe) rulesetRequiresDCO(ctx context.Context) (bool, error) {
	var ids []string
	if id := latestID(p.cfg.Guard.Ledger, ActCreateRuleset); id != "" {
		ids = []string{id}
	} else {
		data, err := p.get(ctx, "rulesets?includes_parents=true&per_page=100")
		if err != nil {
			return false, err
		}
		var list []struct {
			ID     int64  `json:"id"`
			Target string `json:"target"`
		}
		if err = json.Unmarshal(data, &list); err != nil {
			return false, fmt.Errorf("parse rulesets: %w", err)
		}
		for _, r := range list {
			if r.Target == "branch" {
				ids = append(ids, strconv.FormatInt(r.ID, 10))
			}
		}
	}
	for _, id := range ids {
		data, err := p.get(ctx, "rulesets/"+id)
		if err != nil {
			return false, err
		}
		var rs struct {
			Enforcement string `json:"enforcement"`
			Conditions  *struct {
				RefName *struct {
					Include []string `json:"include"`
					Exclude []string `json:"exclude"`
				} `json:"ref_name"`
			} `json:"conditions"`
			Rules []struct {
				Type       string `json:"type"`
				Parameters struct {
					Checks []struct {
						Context       string `json:"context"`
						IntegrationID int64  `json:"integration_id"`
					} `json:"required_status_checks"`
				} `json:"parameters"`
			} `json:"rules"`
		}
		if err = json.Unmarshal(data, &rs); err != nil {
			return false, fmt.Errorf("parse ruleset %s: %w", id, err)
		}
		if rs.Enforcement != "active" || rs.Conditions == nil || rs.Conditions.RefName == nil || !targetsMainExactly(rs.Conditions.RefName.Include, rs.Conditions.RefName.Exclude) {
			continue
		}
		for _, r := range rs.Rules {
			if r.Type != "required_status_checks" {
				continue
			}
			for _, c := range r.Parameters.Checks {
				if c.Context == "dco" && c.IntegrationID == ActionsAppID {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// targetsMainExactly is true only when the include list certainly covers main and the exclude list certainly does
// not. Unlike targetsMain it does not count a wildcard pattern as covering main, so a fallback ruleset on release/*
// cannot satisfy the guard.
func targetsMainExactly(include, exclude []string) bool {
	if slices.Contains(exclude, "refs/heads/main") || slices.Contains(exclude, "~DEFAULT_BRANCH") {
		return false
	}
	return slices.Contains(include, "~DEFAULT_BRANCH") || slices.Contains(include, "~ALL") || slices.Contains(include, "refs/heads/main")
}

func (p *probe) run(ctx context.Context) error {
	ts := p.cfg.Now().UTC().Format("20060102T150405Z")
	p.rep.Branch = ProbePrefix + ts
	head, err := p.openPR(ctx, ts)
	if err != nil {
		return err
	}
	p.rep.HeadSHA = head
	// Step 2: the factory's run on the head. If none comes (the cold-start stall, WI-18o), push a second commit.
	runs, err := p.waitVerify(ctx, head, p.cfg.Timeouts.VerifyRun)
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		p.finding("no lightsout/verify run from App %d on the head %s after %s", p.cfg.FactoryAppID, head, p.cfg.Timeouts.VerifyRun)
		if head, err = p.pushCommit(ctx, head, ts, "second"); err != nil {
			return err
		}
		p.rep.HeadSHA = head
		if runs, err = p.waitVerify(ctx, head, p.cfg.Timeouts.VerifyRun); err != nil {
			return err
		}
		if len(runs) == 0 {
			p.finding("still no lightsout/verify run after a second commit %s", head)
		}
	}
	p.rep.HeadVerify = runs
	// Step 3: the five required checks, from GitHub Actions.
	if err = p.waitCI(ctx, head); err != nil {
		return err
	}
	// Step 4: enqueue, three ways.
	if err = p.enqueue(ctx, head); err != nil {
		return err
	}
	// Steps 5 and 6: the queue and the candidate.
	cand, err := p.waitCandidate(ctx)
	if err != nil {
		return err
	}
	p.rep.CandidateSHA = cand
	if cand == "" {
		p.finding("the queue entry showed no candidate commit within %s", p.cfg.Timeouts.Queue)
		return nil
	}
	cruns, err := p.waitVerify(ctx, cand, p.cfg.Timeouts.Candidate)
	if err != nil {
		return err
	}
	p.rep.CandVerify = cruns
	if len(cruns) == 0 {
		p.finding("no lightsout/verify run from App %d on the candidate %s after %s", p.cfg.FactoryAppID, cand, p.cfg.Timeouts.Candidate)
	}
	// Step 7: optionally move the head while queued.
	if p.cfg.PushWhileQueued {
		newHead, perr := p.pushCommit(ctx, head, ts, "queued")
		if perr != nil {
			return perr
		}
		_ = p.cfg.Sleep(ctx, p.cfg.Timeouts.Poll)
		pr, gerr := p.get(ctx, "pulls/"+strconv.Itoa(p.rep.PR))
		if gerr == nil {
			p.capture("pr-after-push-while-queued", pr)
		}
		q, qerr := p.cfg.GH.GraphQL(ctx, queueQuery, map[string]any{"o": p.cfg.Target.Owner, "n": p.cfg.Target.Name})
		if qerr == nil {
			p.capture("queue-after-push-while-queued", q)
		}
		p.finding("pushed %s while the pull request was queued; see the captures for the head and the entry", newHead)
	}
	return nil
}

// openPR makes the probe commit, branch and pull request, and returns the head SHA.
func (p *probe) openPR(ctx context.Context, ts string) (string, error) {
	var ref struct {
		Object struct{ SHA string } `json:"object"`
	}
	data, err := p.get(ctx, "git/ref/heads/main")
	if err != nil {
		return "", err
	}
	if err = json.Unmarshal(data, &ref); err != nil || ref.Object.SHA == "" {
		return "", errors.New("main's ref is not readable")
	}
	sha, err := p.commitOn(ctx, ref.Object.SHA, ts, "first")
	if err != nil {
		return "", err
	}
	data, err = p.mutate(ctx, http.MethodPost, "git/refs", map[string]string{"ref": "refs/heads/" + p.rep.Branch, "sha": sha})
	if err != nil {
		return "", err
	}
	p.capture("create-ref", data)
	data, err = p.mutate(ctx, http.MethodPost, "pulls", map[string]any{
		"title": "dogfood probe " + ts + ": do not merge", "head": p.rep.Branch, "base": "main",
		"body": "Made by testbeds/dogfood (WI-40) to record what GitHub's merge queue and the factory answer. It is closed and its branch deleted when the probe ends. Never merge it.",
	})
	if err != nil {
		return "", err
	}
	p.capture("open-pr", data)
	var pr struct {
		Number int    `json:"number"`
		NodeID string `json:"node_id"`
	}
	if err = json.Unmarshal(data, &pr); err != nil || pr.Number == 0 || pr.NodeID == "" {
		return "", errors.New("the pull request answer has no number or node ID")
	}
	p.rep.PR, p.node = pr.Number, pr.NodeID
	p.printf("opened probe pull request #%d on %s\n", pr.Number, p.rep.Branch)
	return sha, nil
}

// commitOn creates a commit with one new probe file and the no-merge marker on top of parent, through the Git Data API. The author and the
// committer are the repository's configured identity, and the sign-off carries the same email, which the dco job
// requires.
func (p *probe) commitOn(ctx context.Context, parent, ts, tag string) (string, error) {
	name, err := p.cfg.GitConfig(ctx, p.cfg.RepoRoot, "user.name")
	if err != nil || name == "" {
		return "", fmt.Errorf("git user.name of %s: %v", p.cfg.RepoRoot, err)
	}
	email, err := p.cfg.GitConfig(ctx, p.cfg.RepoRoot, "user.email")
	if err != nil || email == "" {
		return "", fmt.Errorf("git user.email of %s: %v", p.cfg.RepoRoot, err)
	}
	var c struct {
		Tree struct{ SHA string } `json:"tree"`
	}
	data, err := p.get(ctx, "git/commits/"+parent)
	if err != nil {
		return "", err
	}
	if err = json.Unmarshal(data, &c); err != nil || c.Tree.SHA == "" {
		return "", errors.New("the parent commit has no tree")
	}
	file := "testbeds/dogfood/probes/" + ts + "-" + tag + ".md"
	content := "# dogfood probe " + ts + " (" + tag + ")\n\nMade by testbeds/dogfood (WI-40). This file is never merged.\n"
	data, err = p.mutate(ctx, http.MethodPost, "git/blobs", map[string]string{"content": content, "encoding": "utf-8"})
	if err != nil {
		return "", err
	}
	blob := jsonString(data, "sha")
	// The marker makes the dco job fail on this commit's merge group, so a queued probe cannot merge.
	data, err = p.mutate(ctx, http.MethodPost, "git/blobs", map[string]string{"content": "dogfood probe: this commit must never merge\n", "encoding": "utf-8"})
	if err != nil {
		return "", err
	}
	marker := jsonString(data, "sha")
	data, err = p.mutate(ctx, http.MethodPost, "git/trees", map[string]any{
		"base_tree": c.Tree.SHA,
		"tree": []map[string]string{
			{"path": file, "mode": "100644", "type": "blob", "sha": blob},
			{"path": ProbeMarkerPath, "mode": "100644", "type": "blob", "sha": marker},
		},
	})
	if err != nil {
		return "", err
	}
	tree := jsonString(data, "sha")
	when := p.cfg.Now().UTC().Format(time.RFC3339)
	who := map[string]string{"name": name, "email": email, "date": when}
	data, err = p.mutate(ctx, http.MethodPost, "git/commits", map[string]any{
		"message": "dogfood: probe " + ts + " (" + tag + ")\n\nSigned-off-by: " + name + " <" + email + ">\n",
		"tree":    tree, "parents": []string{parent}, "author": who, "committer": who,
	})
	if err != nil {
		return "", err
	}
	sha := jsonString(data, "sha")
	if sha == "" {
		return "", errors.New("the commit answer has no sha")
	}
	return sha, nil
}

// pushCommit adds a commit on top of head and moves the probe branch to it.
func (p *probe) pushCommit(ctx context.Context, head, ts, tag string) (string, error) {
	sha, err := p.commitOn(ctx, head, ts, tag)
	if err != nil {
		return "", err
	}
	if _, err = p.mutate(ctx, http.MethodPatch, "git/refs/heads/"+p.rep.Branch, map[string]any{"sha": sha, "force": false}); err != nil {
		return "", err
	}
	return sha, nil
}

type checkRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	App        struct {
		ID int64 `json:"id"`
	} `json:"app"`
	Output struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

func (p *probe) checkRuns(ctx context.Context, sha string) ([]checkRun, []byte, error) {
	data, err := p.get(ctx, "commits/"+sha+"/check-runs?per_page=100")
	if err != nil {
		return nil, nil, err
	}
	var r struct {
		CheckRuns []checkRun `json:"check_runs"`
	}
	if err = json.Unmarshal(data, &r); err != nil {
		return nil, nil, fmt.Errorf("parse check runs: %w", err)
	}
	return r.CheckRuns, data, nil
}

// waitVerify waits for the factory's lightsout/verify run on sha and returns every such run, or none after timeout.
func (p *probe) waitVerify(ctx context.Context, sha string, timeout time.Duration) ([]CheckSummary, error) {
	var out []CheckSummary
	var raw []byte
	err := p.waitFor(ctx, timeout, func() (bool, error) {
		runs, data, err := p.checkRuns(ctx, sha)
		if err != nil {
			return false, err
		}
		raw, out = data, nil
		for _, r := range runs {
			if r.Name == "lightsout/verify" && r.App.ID == p.cfg.FactoryAppID {
				out = append(out, CheckSummary{Name: r.Name, AppID: r.App.ID, Status: r.Status, Conclusion: r.Conclusion, Title: r.Output.Title, Summary: r.Output.Summary})
			}
		}
		return len(out) > 0, nil
	})
	if raw != nil {
		p.capture("check-runs-"+sha[:min(8, len(sha))], raw)
	}
	if errors.Is(err, errWaitTimeout) {
		return nil, nil
	}
	return out, err
}

var errWaitTimeout = errors.New("wait timed out")

// waitFor polls fn every Poll until it says done, the timeout passes on the injected clock, or ctx ends.
func (p *probe) waitFor(ctx context.Context, timeout time.Duration, fn func() (bool, error)) error {
	deadline := p.cfg.Now().Add(timeout)
	for {
		done, err := fn()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if !p.cfg.Now().Before(deadline) {
			return errWaitTimeout
		}
		if err = p.cfg.Sleep(ctx, p.cfg.Timeouts.Poll); err != nil {
			return fmt.Errorf("wait: %w", err)
		}
	}
}

// waitCI waits for the required checks to succeed on the head.
func (p *probe) waitCI(ctx context.Context, head string) error {
	var failed string
	var raw []byte
	err := p.waitFor(ctx, p.cfg.Timeouts.CI, func() (bool, error) {
		runs, data, err := p.checkRuns(ctx, head)
		if err != nil {
			return false, err
		}
		raw = data
		ok := 0
		for _, job := range RequiredJobs() {
			for _, r := range runs {
				if r.Name != job || r.App.ID != ActionsAppID || r.Status != "completed" {
					continue
				}
				if r.Conclusion == "success" {
					ok++
				} else {
					failed = job + ": " + r.Conclusion
				}
				break
			}
		}
		return ok == len(RequiredJobs()) || failed != "", nil
	})
	if raw != nil {
		p.capture("check-runs-required", raw)
	}
	switch {
	case errors.Is(err, errWaitTimeout):
		p.finding("the required checks were not all green within %s", p.cfg.Timeouts.CI)
		return fmt.Errorf("the required checks did not succeed on %s within %s: %w", head, p.cfg.Timeouts.CI, errWaitTimeout)
	case err != nil:
		return err
	case failed != "":
		p.finding("a required check did not succeed (%s)", failed)
		return fmt.Errorf("a required check did not succeed: %s", failed)
	}
	return nil
}

// enqueue sends enqueuePullRequest three ways and captures each answer: with a wrong expectedHeadOid, correctly, and
// again.
func (p *probe) enqueue(ctx context.Context, head string) error {
	forms := []struct{ name, oid string }{
		{"enqueue-wrong-head", strings.Repeat("0", 40)},
		{"enqueue", head},
		{"enqueue-again", head},
	}
	for _, f := range forms {
		resp, err := p.cfg.Guard.GraphQL(ctx, EnqueueMutation, map[string]any{"pr": p.node, "oid": f.oid})
		p.capture(f.name, resp)
		switch {
		case err != nil && errors.Is(err, ErrRefused):
			return err
		case err != nil:
			msg := firstGraphQLError(resp)
			p.printf("%s: error: %s\n", f.name, msg)
			if f.name == "enqueue" {
				p.finding("the correct enqueue was refused: %s", msg)
				if strings.Contains(strings.ToLower(msg), "pending") {
					p.finding("the enqueue answered pending checks")
				}
			}
		default:
			p.printf("%s: accepted\n", f.name)
			if f.name == "enqueue-wrong-head" {
				p.finding("an enqueue with a wrong expectedHeadOid was accepted")
			}
			if f.name == "enqueue" {
				p.finding("the owner's enqueue was accepted with every required check green; the owner is an admin and the ruleset lets the admin role bypass, so a pending-check enqueue would show whether the bypass applies")
			}
		}
	}
	return nil
}

func firstGraphQLError(body []byte) string {
	var r struct {
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &r) != nil || len(r.Errors) == 0 {
		return "(no GraphQL error in the answer)"
	}
	return r.Errors[0].Type + ": " + r.Errors[0].Message
}

// waitCandidate polls the merge queue for this pull request's entry and returns its candidate commit. It also lists
// the gh-readonly-queue refs.
func (p *probe) waitCandidate(ctx context.Context) (string, error) {
	var cand string
	var last []byte
	err := p.waitFor(ctx, p.cfg.Timeouts.Queue, func() (bool, error) {
		resp, err := p.cfg.GH.GraphQL(ctx, queueQuery, map[string]any{"o": p.cfg.Target.Owner, "n": p.cfg.Target.Name})
		if err != nil {
			return false, fmt.Errorf("read the merge queue: %w", err)
		}
		last = resp
		var r struct {
			Data struct {
				Repository struct {
					MergeQueue *struct {
						Entries struct {
							Nodes []struct {
								HeadCommit struct {
									OID string `json:"oid"`
								} `json:"headCommit"`
								PullRequest struct {
									Number int `json:"number"`
								} `json:"pullRequest"`
							} `json:"nodes"`
						} `json:"entries"`
					} `json:"mergeQueue"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err = json.Unmarshal(resp, &r); err != nil {
			return false, fmt.Errorf("parse the merge queue: %w", err)
		}
		if mq := r.Data.Repository.MergeQueue; mq != nil {
			for _, n := range mq.Entries.Nodes {
				if n.PullRequest.Number == p.rep.PR && n.HeadCommit.OID != "" {
					cand = n.HeadCommit.OID
					return true, nil
				}
			}
		}
		return false, nil
	})
	if last != nil {
		p.capture("merge-queue", last)
	}
	refs, rerr := p.get(ctx, "git/matching-refs/heads/gh-readonly-queue/")
	if rerr == nil {
		p.capture("queue-refs", refs)
	}
	if err != nil && !errors.Is(err, errWaitTimeout) {
		return "", err
	}
	return cand, nil
}

// cleanup always runs: it dequeues, closes and deletes what this probe made, on a context that survives
// cancellation.
func (p *probe) cleanup(ctx context.Context, startSeq int) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.cfg.Timeouts.Cleanup)
	defer cancel()
	var errs []error
	es := p.cfg.Guard.Ledger.Entries()
	for i := len(es) - 1; i >= 0; i-- {
		if es[i].Seq <= startSeq {
			break
		}
		if err := p.cfg.Guard.UndoEntry(cctx, es[i].Seq); err != nil {
			p.printf("cleanup of entry %d (%s %s) failed: %v\n", es[i].Seq, es[i].Action, es[i].Target, err)
			p.rep.Findings = append(p.rep.Findings, fmt.Sprintf("cleanup of ledger entry %d failed: %v", es[i].Seq, err))
			errs = append(errs, fmt.Errorf("cleanup of ledger entry %d (%s %s): %w", es[i].Seq, es[i].Action, es[i].Target, err))
		}
	}
	_ = p.saveReport()
	return errors.Join(errs...)
}

var (
	tokenPattern = regexp.MustCompile(`(gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,})`)
	keyPattern   = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`)
	fieldPattern = regexp.MustCompile(`("(?:token|client_secret|secret)"\s*:\s*)"[^"]*"`)
)

// Redact removes tokens, private keys and secret-looking JSON fields from a body.
func Redact(b []byte) []byte {
	b = keyPattern.ReplaceAll(b, []byte("[redacted key]"))
	b = tokenPattern.ReplaceAll(b, []byte("[redacted token]"))
	return fieldPattern.ReplaceAll(b, []byte(`$1"[redacted]"`))
}

// capture saves a redacted answer body (never headers) under the capture directory.
func (p *probe) capture(name string, body []byte) {
	if p.cfg.CaptureDir == "" || len(body) == 0 {
		return
	}
	if err := os.MkdirAll(p.cfg.CaptureDir, 0o700); err != nil {
		p.printf("capture %s: %v\n", name, err)
		return
	}
	p.n++
	file := filepath.Join(p.cfg.CaptureDir, fmt.Sprintf("%02d-%s.json", p.n, url.PathEscape(name)))
	if err := os.WriteFile(file, Redact(body), 0o600); err != nil {
		p.printf("capture %s: %v\n", name, err)
	}
}

func (p *probe) saveReport() error {
	if p.cfg.CaptureDir == "" {
		return nil
	}
	data, err := json.MarshalIndent(p.rep, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	if err = os.MkdirAll(p.cfg.CaptureDir, 0o700); err != nil {
		return fmt.Errorf("create capture directory: %w", err)
	}
	if err = os.WriteFile(filepath.Join(p.cfg.CaptureDir, "report.json"), append(Redact(data), '\n'), 0o600); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	return nil
}
