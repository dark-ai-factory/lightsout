// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package onboard

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/elliott-davis/lightsout/internal/contract"
	"github.com/elliott-davis/lightsout/internal/forge"
	"github.com/elliott-davis/lightsout/internal/yamlsafe"
)

// Bounds of the workflows read. The files are untrusted (SEC-1).
const (
	workflowsDir     = ".github/workflows"
	maxWorkflowFiles = 64
	maxWorkflowBytes = 512 << 10
	maxWorkflowDepth = 32
	maxWorkflowNodes = 50_000

	// maxRepoLookups bounds the distinct repositories one Prepare asks the resolver about. The workflows are untrusted
	// (SEC-1), and each distinct "owner/name" in a uses is a call to the forge.
	maxRepoLookups = 64
)

// Reasons of an unsuitable job that are not about the job's own shape.
const (
	reasonNotTriggered      = "not-triggered-on-merge-group"
	reasonUsesNameInvalid   = "uses-name-invalid"
	reasonDuplicateName     = "duplicate-check-name"
	reasonCallerInputs      = "caller-inputs"
	reasonTooManyRepository = "too-many-repositories"
)

type workflowFile struct {
	path string
	data []byte
}

// readWorkflows reads the YAML files of .github/workflows in sorted order. A symlink as the directory or as a file is
// an error ([forge.ErrSymlink]): the factory never follows one.
func readWorkflows(tree fs.FS) ([]workflowFile, error) {
	for _, dir := range []string{".github", workflowsDir} {
		info, err := fs.Lstat(tree, dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, nil
		case err != nil:
			return nil, fmt.Errorf("look at %s: %w", dir, err)
		case info.Mode()&fs.ModeSymlink != 0:
			return nil, fmt.Errorf("%s: %w", dir, forge.ErrSymlink)
		case !info.IsDir():
			return nil, nil
		}
	}
	entries, err := fs.ReadDir(tree, workflowsDir)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", workflowsDir, err)
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".yml") || strings.HasSuffix(n, ".yaml") {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	if len(names) > maxWorkflowFiles {
		return nil, fmt.Errorf("%s has %d workflow files, limit is %d: %w", workflowsDir, len(names), maxWorkflowFiles, forge.ErrTooLarge)
	}
	var out []workflowFile
	for _, n := range names {
		p := workflowsDir + "/" + n
		info, err := fs.Lstat(tree, p)
		switch {
		case err != nil:
			return nil, fmt.Errorf("look at %s: %w", p, err)
		case info.Mode()&fs.ModeSymlink != 0:
			return nil, fmt.Errorf("%s: %w", p, forge.ErrSymlink)
		case !info.Mode().IsRegular():
			continue
		case info.Size() > maxWorkflowBytes:
			return nil, fmt.Errorf("%s is %d bytes, limit is %d: %w", p, info.Size(), maxWorkflowBytes, forge.ErrTooLarge)
		}
		data, err := fs.ReadFile(tree, p)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", p, err)
		}
		if len(data) > maxWorkflowBytes {
			return nil, fmt.Errorf("%s is %d bytes, limit is %d: %w", p, len(data), maxWorkflowBytes, forge.ErrTooLarge)
		}
		out = append(out, workflowFile{path: p, data: data})
	}
	return out, nil
}

type repoLookup struct {
	id    forge.RepoID
	found bool
}

type mapper struct {
	rr    RepoResolver
	req   Request
	repos map[string]repoLookup
	// names counts the rendered job names over every workflow of the repository: a check name is not scoped to its
	// workflow, so two jobs with one name are one gate to the forge.
	names map[string]int
}

// errTooManyRepos means resolve would exceed [maxRepoLookups].
var errTooManyRepos = errors.New("too many distinct repositories")

// resolve returns the forge's ID of fullName. A repository the resolver does not know is not found; any other
// resolver error is returned. At most [maxRepoLookups] distinct names reach the resolver: past that it is not called
// and the error is errTooManyRepos.
func (m *mapper) resolve(ctx context.Context, fullName string) (repoLookup, error) {
	if l, ok := m.repos[fullName]; ok {
		return l, nil
	}
	if len(m.repos) >= maxRepoLookups {
		return repoLookup{}, errTooManyRepos
	}
	id, err := m.rr.RepoID(ctx, fullName)
	switch {
	case errors.Is(err, forge.ErrNotFound):
		l := repoLookup{}
		m.repos[fullName] = l
		return l, nil
	case err != nil:
		return repoLookup{}, fmt.Errorf("resolve repository %s: %w", yamlsafe.Quote(fullName), err)
	case id == "" || strings.Contains(string(id), "/"):
		return repoLookup{}, fmt.Errorf("resolve repository %s: the resolver returned a malformed ID: %w", yamlsafe.Quote(fullName), forge.ErrInvalid)
	}
	l := repoLookup{id: id, found: true}
	m.repos[fullName] = l
	return l, nil
}

// decodeWorkflow decodes a workflow under the limits. why is the escaped reason it could not, or "".
func decodeWorkflow(data []byte) (doc map[string]any, why string) {
	value, yerr := yamlsafe.Decode(data, yamlsafe.Limits{MaxBytes: maxWorkflowBytes, MaxDepth: maxWorkflowDepth, MaxNodes: maxWorkflowNodes, Name: "workflow"})
	if yerr != nil {
		return nil, yamlsafe.Escape(yerr.Message, maxDetail)
	}
	doc, _ = value.(map[string]any)
	return doc, ""
}

// countNames fills m.names with the rendered name of every job of files whose name is static: the name field, or the
// key. A file that does not parse has none.
func (m *mapper) countNames(files []workflowFile) {
	m.names = map[string]int{}
	for _, f := range files {
		doc, why := decodeWorkflow(f.data)
		jobs, _ := doc["jobs"].(map[string]any)
		if why != "" || jobs == nil {
			continue
		}
		for key, v := range jobs {
			job, _ := v.(map[string]any)
			if name, ok := renderedName(key, job); ok {
				m.names[name]++
			}
		}
	}
}

// renderedName is the name a job's check has: its name field if it has one, else its key. It is not static, and so
// not usable, when the name field is not a plain string.
func renderedName(key string, job map[string]any) (string, bool) {
	raw, has := job["name"]
	if !has {
		return key, true
	}
	s, isString := raw.(string)
	if !isString || s == "" || strings.Contains(s, "${{") {
		return "", false
	}
	return s, true
}

// triggersMergeGroup reports whether the workflow's on: runs it for merge_group with the default types. The gates of
// the factory are evaluated on the merge queue's candidate (gates.md), so a job that does not run there never reports.
func triggersMergeGroup(doc map[string]any) bool {
	on, has := doc["on"]
	if !has {
		on, has = doc["true"] // a YAML 1.1 reader reads the key on as the boolean true
	}
	if !has {
		return false
	}
	switch t := on.(type) {
	case string:
		return t == "merge_group"
	case []any:
		return slices.Contains(t, any("merge_group"))
	case map[string]any:
		mg, has := t["merge_group"]
		if !has {
			return false
		}
		switch c := mg.(type) {
		case nil:
			return true
		case map[string]any:
			// A branch filter means the workflow may not run for the default branch's queue: the owner maps it by hand.
			if _, has := c["branches"]; has {
				return false
			}
			if _, has := c["branches-ignore"]; has {
				return false
			}
			types, has := c["types"]
			if !has {
				return true
			}
			switch ty := types.(type) {
			case string:
				return ty == "checks_requested"
			case []any:
				return len(ty) == 1 && ty[0] == "checks_requested"
			}
		}
	}
	return false
}

// mapFile classifies every job of one workflow file.
func (m *mapper) mapFile(ctx context.Context, f workflowFile) ([]Mapping, error) {
	base := Mapping{Workflow: f.path}
	doc, why := decodeWorkflow(f.data)
	if why != "" {
		base.Status, base.Reason = StatusUnparseable, why
		return []Mapping{base}, nil
	}
	rawJobs, has := doc["jobs"]
	if !has {
		return nil, nil
	}
	jobs, ok := rawJobs.(map[string]any)
	if !ok {
		base.Status, base.Reason = StatusUnparseable, "jobs is not a mapping"
		return []Mapping{base}, nil
	}
	triggered := triggersMergeGroup(doc)
	var out []Mapping
	for _, key := range slices.Sorted(mapKeys(jobs)) {
		mp := base
		mp.Job = yamlsafe.Escape(key, maxName)
		if !triggered {
			mp.Status, mp.Reason = StatusUnsuitable, reasonNotTriggered
			if job, ok := jobs[key].(map[string]any); ok {
				if uses, ok := job["uses"].(string); ok {
					mp.Uses = yamlsafe.Escape(uses, maxName*2)
				}
			}
			out = append(out, mp)
			continue
		}
		job, ok := jobs[key].(map[string]any)
		if !ok {
			mp.Status, mp.Reason = StatusUnparseable, "the job is not a mapping"
			out = append(out, mp)
			continue
		}
		if err := m.classify(ctx, &mp, f.path, key, job); err != nil {
			return nil, err
		}
		out = append(out, mp)
	}
	return out, nil
}

func mapKeys(m map[string]any) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// unsuitable reports why a job cannot be a gate, or "" if its shape is fine. A gate's rendered name must be static and
// the job must always run and always count (gates.md "Pinning").
func unsuitable(job map[string]any) (callerName, reason string) {
	callerName = ""
	if raw, has := job["name"]; has {
		s, isString := raw.(string)
		if !isString || s == "" || strings.Contains(s, "${{") {
			return "", "name-not-static"
		}
		callerName = s
	}
	if strategy, ok := job["strategy"].(map[string]any); ok {
		if _, has := strategy["matrix"]; has {
			return "", "matrix-needs-owner-mapping"
		}
	}
	if _, has := job["if"]; has {
		return "", "job-if"
	}
	if _, has := job["continue-on-error"]; has {
		return "", "continue-on-error"
	}
	// A caller's with and secrets are inputs the check depends on, and the gate does not pin them (gates.md "Known
	// limitation"): the owner maps such a job by hand.
	if _, has := job["with"]; has {
		return "", reasonCallerInputs
	}
	if _, has := job["secrets"]; has {
		return "", reasonCallerInputs
	}
	if steps, ok := job["steps"].([]any); ok {
		for _, s := range steps {
			if step, ok := s.(map[string]any); ok {
				if _, has := step["continue-on-error"]; has {
					return "", "continue-on-error"
				}
			}
		}
	}
	return callerName, ""
}

// classify decides one job's status and, when it maps, its gates.
func (m *mapper) classify(ctx context.Context, mp *Mapping, path, key string, job map[string]any) error {
	name, why := unsuitable(job)
	rawUses, hasUses := job["uses"]
	var uses string
	if hasUses {
		s, isString := rawUses.(string)
		if !isString {
			why = cmpFirst(why, "uses-not-a-string")
		} else {
			uses = s
			mp.Uses = yamlsafe.Escape(s, maxName*2)
		}
	}
	if why == "" && hasUses {
		why = usesProblem(uses)
	}
	if why != "" {
		mp.Status, mp.Reason = StatusUnsuitable, why
		return nil
	}
	if name == "" {
		name = key
	}
	if m.names[name] > 1 {
		mp.Status, mp.Reason = StatusUnsuitable, reasonDuplicateName
		return nil
	}
	if !hasUses {
		return m.classifyInRepo(mp, path, name)
	}
	return m.classifyReusable(ctx, mp, uses, name)
}

func cmpFirst(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// usesProblem reports why a job's uses cannot be a pinned reusable workflow of another repository.
func usesProblem(uses string) string {
	if strings.HasPrefix(uses, "./") || strings.HasPrefix(uses, "../") {
		return "uses-local"
	}
	target, ref, ok := strings.Cut(uses, "@")
	if !ok || !fullSHA(ref) {
		return "uses-not-pinned-to-a-full-sha"
	}
	parts := strings.SplitN(target, "/", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "uses-not-a-reusable-workflow"
	}
	if !usesOwnerPattern.MatchString(parts[0]) || !usesRepoPattern.MatchString(parts[1]) || parts[1] == "." || parts[1] == ".." ||
		!usesWorkflowPathOK(parts[2]) {
		return reasonUsesNameInvalid
	}
	return ""
}

// The owner and repository of a uses are untrusted repository content, and are handed to the resolver, so they are
// validated as a GitHub owner and repository name before any lookup. The patterns are compiled once and never change.
var (
	usesOwnerPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	usesRepoPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// usesWorkflowPathOK reports whether the path of a uses is a plain file path under .github/workflows/, with no empty,
// "." or ".." segment and none of the characters that change the meaning of a URL or a name.
func usesWorkflowPathOK(p string) bool {
	if !strings.HasPrefix(p, ".github/workflows/") || strings.ContainsAny(p, "?#%") || strings.IndexFunc(p, unicode.IsSpace) >= 0 {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// classifyInRepo handles a job with steps. Even a registered in-repo job is never drafted: it runs the workflow of the
// candidate commit, so no pin can match it (gates.md "Pinning").
func (m *mapper) classifyInRepo(mp *Mapping, path, name string) error {
	workflowID := contract.WorkflowID(string(m.req.Repo) + "/" + path)
	for _, g := range m.req.Gates {
		if g.WorkflowID == workflowID && g.CheckID == name {
			mp.Status = StatusInRepoUnpinned
			mp.Reason = "an in-repo workflow always runs at the candidate commit, so it can never match a pinned gate: see docs/design/gates.md \"Pinning\". Call a reusable workflow pinned at a full commit SHA instead"
			return nil
		}
	}
	mp.Status, mp.Reason = StatusUnregistered, "no registered gate has this workflow and job"
	return nil
}

// classifyReusable handles a caller job of a reusable workflow pinned at a full SHA.
func (m *mapper) classifyReusable(ctx context.Context, mp *Mapping, uses, name string) error {
	target, sha, _ := strings.Cut(uses, "@")
	parts := strings.SplitN(target, "/", 3)
	repo, err := m.resolve(ctx, parts[0]+"/"+parts[1])
	if errors.Is(err, errTooManyRepos) {
		mp.Status, mp.Reason = StatusUnsuitable, reasonTooManyRepository
		return nil
	}
	if err != nil {
		return err
	}
	if !repo.found {
		mp.Status, mp.Reason = StatusUnregistered, "the repository of the reusable workflow is not known to the forge"
		return nil
	}
	workflowID := contract.WorkflowID(string(repo.id) + "/" + parts[2])
	prefix := name + " / "
	var candidates []contract.GateRef
	otherRevisions := map[string]bool{}
	for _, g := range m.req.Gates {
		if g.WorkflowID != workflowID || !strings.HasPrefix(g.CheckID, prefix) {
			continue
		}
		if g.WorkflowRevision == sha {
			candidates = append(candidates, g)
		} else {
			otherRevisions[g.WorkflowRevision] = true
		}
	}
	if len(candidates) == 0 {
		mp.Status = StatusUnregistered
		mp.Reason = "no registered gate has this workflow at the pinned commit and a check named for this job"
		if n := len(otherRevisions); n > 0 {
			mp.Reason = fmt.Sprintf("%d other registered revision(s) of this workflow have a check named for this job, none at the pinned commit", n)
		}
		return nil
	}
	slices.SortFunc(candidates, compareGates)
	seen := map[string]bool{}
	for _, c := range candidates {
		if seen[c.CheckID] {
			mp.Status, mp.Reason = StatusAmbiguous, "two registered gates have the same check ID"
			return nil
		}
		seen[c.CheckID] = true
	}
	mp.Status, mp.Gates = StatusMapped, candidates
	return nil
}

func compareGates(a, b contract.GateRef) int {
	for _, c := range []int{
		strings.Compare(a.CheckID, b.CheckID), strings.Compare(string(a.WorkflowID), string(b.WorkflowID)),
		strings.Compare(a.WorkflowRevision, b.WorkflowRevision), strings.Compare(a.ProducerID, b.ProducerID),
	} {
		if c != 0 {
			return c
		}
	}
	return 0
}

func dedupeGates(gates []contract.GateRef) []contract.GateRef {
	slices.SortFunc(gates, compareGates)
	return slices.Compact(gates)
}
