// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliott-davis/lightsout/internal/forge/github"
)

const (
	gitRepoNode = "R_kgDOtest"
	modeFile    = "100644"
	modeExec    = "100755"
	modeLink    = "120000"
	modeGitlink = "160000"
)

var zeroOID = strings.Repeat("0", 40)

// gitFile is one file of a stored tree.
type gitFile struct {
	Mode string
	SHA  string
}

type gitCommit struct {
	Tree    string
	Parents []string
	Message string
}

// gf is a file to seed.
type gf struct {
	Data string
	Mode string
}

// gitReq is one recorded request.
type gitReq struct {
	Method, Path, Query, Body, Auth, Accept string
}

// gitMutation is one parsed updateRefs request.
type gitMutation struct {
	Repo, Name, Before, After string
	Force                     bool
	Accept                    string
}

// gitFaults are the ways the server misreports what it stored.
type gitFaults struct {
	StoreNonExec bool // store 100644 for a requested 100755
	ExtraFile    bool // add a file to every created tree
	WrongBlobSHA bool // answer a blob under another ID
	TwoParents   bool // answer a commit with a second parent
	ZeroCommit   bool // answer a commit with an all-zero ID
	Blob401      int  // answer the first n blob creates with 401

	BranchNoProtected bool // omit "protected" from a branch answer
	BranchWrongName   bool // answer a branch under another name
	RefRead500        bool // answer every ref read with 500

	WrongTreeListing bool // answer a tree listing under another tree's ID
	NoDefaultBranch  bool // answer a repository without a default branch
	NoTreeKey        bool // answer every tree listing without its "tree" key
	DuplicateStored  bool // list a created tree with its first file twice, the second time as a symlink
}

type mutKind int

const (
	mutOK              mutKind = iota // compare-and-swap, answer as GitHub does
	mut500Applied                     // apply, then answer 500
	mut500NotApplied                  // answer 500 without applying
	mutBlock                          // wait until the request's context is done
	mut401                            // answer 401
	mutForbidden                      // FORBIDDEN at the root, not applied
	mutUnprocessable                  // UNPROCESSABLE at the root, not applied
	mutRateLimited                    // RATE_LIMITED
	mutTypelessApplied                // apply, answer a root error with no type
	mutFieldError                     // apply, answer an error below the root
	mutOversized                      // apply, answer a body over the client's cap
	mutNullNoError                    // apply, answer data.updateRefs null and no error

	mut403                     // answer HTTP 403 "Resource not accessible by integration" without applying
	mut403RateLimit            // answer HTTP 403 "API rate limit exceeded" without applying
	mut403RetryAfter           // answer HTTP 403 {"message":"nope"} with Retry-After: 30, without applying
	mut403RemainingZero        // answer HTTP 403 with X-RateLimit-Remaining: 0 and an unparseable body, without applying
	mutForbiddenWithResult     // apply, answer a result together with FORBIDDEN at [updateRefs]
	mutUnprocessableWithResult // apply, answer a result together with UNPROCESSABLE at [updateRefs]
	mutForbiddenForeignPath    // answer FORBIDDEN at ["other"] without applying
	mutResultFalse             // apply, answer data.updateRefs false
	mutResultEmptyObject       // apply, answer data.updateRefs {}
	mutOversizedValid          // apply, answer a complete success, then spaces past the answer cap, then garbage
)

type mutReply struct {
	Kind   mutKind
	Before func() // runs before the reply is sent, with the server unlocked
}

// gitServer is a GitHub-shaped git-data server with real compare-and-swap semantics for updateRefs.
type gitServer struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	blobs       map[string][]byte
	trees       map[string]map[string]gitFile
	commits     map[string]gitCommit
	refs        map[string]string
	protected   map[string]bool
	transitions []string
	reqs        []gitReq
	muts        []gitMutation
	script      []mutReply
	faults      gitFaults
	created     map[string]bool // trees made by a POST, as opposed to seeded
	blob401     int
	barrierN    int
	arrived     int
	barrierCh   chan struct{}
	entered     chan struct{} // signalled when a mutation arrives, if set

	defaultBranch string
	nodeID        string
	repoID        string
	readOnlyToken string // a bearer value that GitHub answers 403 on every write, when set
}

func newGitServer(t *testing.T) *gitServer {
	t.Helper()
	s := &gitServer{
		t: t, blobs: map[string][]byte{}, trees: map[string]map[string]gitFile{}, commits: map[string]gitCommit{},
		created: map[string]bool{}, refs: map[string]string{}, protected: map[string]bool{}, defaultBranch: "main", nodeID: gitRepoNode, repoID: repoID,
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func sha1hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (s *gitServer) putBlobLocked(data []byte) string {
	id := gitBlobSHA(string(data))
	s.blobs[id] = slices.Clone(data)
	return id
}

func treeID(files map[string]gitFile) string {
	var b strings.Builder
	for _, p := range slices.Sorted(mapKeys(files)) {
		fmt.Fprintf(&b, "%s %s %s\n", files[p].Mode, p, files[p].SHA)
	}
	return sha1hex("tree\n" + b.String())
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func (s *gitServer) putTreeLocked(files map[string]gitFile) string {
	id := treeID(files)
	s.trees[id] = files
	return id
}

func commitID(c gitCommit) string {
	return sha1hex("commit\ntree " + c.Tree + "\nparents " + strings.Join(c.Parents, ",") + "\n" + c.Message)
}

func (s *gitServer) putCommitLocked(c gitCommit) string {
	id := commitID(c)
	s.commits[id] = c
	return id
}

// seed stores a commit on top of parent (none when empty) whose tree holds exactly files, and returns its ID.
func (s *gitServer) seed(parent, msg string, files map[string]gf) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tree := map[string]gitFile{}
	for p, f := range files {
		mode := f.Mode
		if mode == "" {
			mode = modeFile
		}
		tree[p] = gitFile{Mode: mode, SHA: s.putBlobLocked([]byte(f.Data))}
	}
	c := gitCommit{Tree: s.putTreeLocked(tree), Message: msg}
	if parent != "" {
		c.Parents = []string{parent}
	}
	return s.putCommitLocked(c)
}

// seedOn stores a commit on top of parent that changes files of the parent's tree: a nil entry deletes the path.
func (s *gitServer) seedOn(parent, msg string, files map[string]*gf) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tree := map[string]gitFile{}
	for p, f := range s.trees[s.commits[parent].Tree] {
		tree[p] = f
	}
	for p, f := range files {
		if f == nil {
			delete(tree, p)
			continue
		}
		mode := f.Mode
		if mode == "" {
			mode = modeFile
		}
		tree[p] = gitFile{Mode: mode, SHA: s.putBlobLocked([]byte(f.Data))}
	}
	return s.putCommitLocked(gitCommit{Tree: s.putTreeLocked(tree), Parents: []string{parent}, Message: msg})
}

func (s *gitServer) setRef(name, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refs[name] = sha
}

func (s *gitServer) ref(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sha, ok := s.refs[name]
	return sha, ok
}

func (s *gitServer) protect(branch string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.protected[branch] = true
}

func (s *gitServer) setFaults(f gitFaults) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = f
	s.blob401 = f.Blob401
}

func (s *gitServer) setScript(r ...mutReply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = r
}

// holdPreReads makes the first n reads of a ref wait until n have arrived.
func (s *gitServer) holdPreReads(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.barrierN, s.arrived, s.barrierCh = n, 0, make(chan struct{})
}

func (s *gitServer) mutations() []gitMutation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.muts)
}

func (s *gitServer) transitionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.transitions)
}

// posts counts the POST requests to the server, GraphQL included.
func (s *gitServer) posts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.reqs {
		if r.Method == http.MethodPost {
			n++
		}
	}
	return n
}

func (s *gitServer) requests() []gitReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

// postBodies returns the recorded bodies of the POSTs whose path ends with suffix.
func (s *gitServer) postBodies(suffix string) []string {
	var out []string
	for _, r := range s.requests() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, suffix) {
			out = append(out, r.Body)
		}
	}
	return out
}

// files returns the tree of a commit.
func (s *gitServer) files(commit string) map[string]gitFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trees[s.commits[commit].Tree]
}

func (s *gitServer) ancestorsLocked(sha string) map[string]bool {
	seen := map[string]bool{}
	for q := []string{sha}; len(q) > 0; q = q[1:] {
		if seen[q[0]] {
			continue
		}
		seen[q[0]] = true
		q = append(q, s.commits[q[0]].Parents...)
	}
	return seen
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

func (s *gitServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path := r.URL.EscapedPath()
	s.mu.Lock()
	s.reqs = append(s.reqs, gitReq{Method: r.Method, Path: path, Query: r.URL.RawQuery, Body: string(body), Auth: r.Header.Get("Authorization"), Accept: r.Header.Get("Accept")})
	s.mu.Unlock()
	api := "/repositories/" + s.repoID
	s.mu.Lock()
	roToken := s.readOnlyToken
	s.mu.Unlock()
	if roToken != "" && r.Header.Get("Authorization") == "Bearer "+roToken && r.Method == http.MethodPost &&
		(path == "/graphql" || strings.HasPrefix(path, api+"/git/")) {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	switch {
	case r.Method == http.MethodPost && path == "/graphql":
		s.graphql(w, r, body)
	case r.Method == http.MethodGet && path == api:
		s.mu.Lock()
		repo := map[string]any{"id": 1000, "node_id": s.nodeID, "name": "repo", "owner": map[string]string{"login": "acme"}, "default_branch": s.defaultBranch}
		if s.faults.NoDefaultBranch {
			delete(repo, "default_branch")
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, repo)
	case r.Method == http.MethodGet && strings.HasPrefix(path, api+"/git/ref/"):
		s.getRef(w, r, strings.TrimPrefix(path, api+"/git/ref/"))
	case r.Method == http.MethodGet && strings.HasPrefix(path, api+"/branches/"):
		name, _ := url.PathUnescape(strings.TrimPrefix(path, api+"/branches/"))
		s.mu.Lock()
		_, ok := s.refs["refs/heads/"+name]
		prot := s.protected[name]
		s.mu.Unlock()
		if !ok {
			notFound(w)
			return
		}
		answer := map[string]any{"name": name, "protected": prot}
		s.mu.Lock()
		f := s.faults
		s.mu.Unlock()
		if f.BranchNoProtected {
			delete(answer, "protected")
		}
		if f.BranchWrongName {
			answer["name"] = name + "-other"
		}
		writeJSON(w, http.StatusOK, answer)
	case r.Method == http.MethodGet && strings.HasPrefix(path, api+"/git/commits/"):
		s.getCommit(w, strings.TrimPrefix(path, api+"/git/commits/"))
	case r.Method == http.MethodGet && strings.HasPrefix(path, api+"/git/trees/"):
		s.getTree(w, strings.TrimPrefix(path, api+"/git/trees/"))
	case r.Method == http.MethodGet && strings.HasPrefix(path, api+"/git/blobs/"):
		s.mu.Lock()
		data, ok := s.blobs[strings.TrimPrefix(path, api+"/git/blobs/")]
		s.mu.Unlock()
		if !ok {
			notFound(w)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"sha": strings.TrimPrefix(path, api+"/git/blobs/"), "encoding": "base64", "size": len(data), "content": base64.StdEncoding.EncodeToString(data)})
	case r.Method == http.MethodGet && strings.HasPrefix(path, api+"/compare/"):
		s.compare(w, strings.TrimPrefix(path, api+"/compare/"))
	case r.Method == http.MethodPost && path == api+"/git/blobs":
		s.postBlob(w, body)
	case r.Method == http.MethodPost && path == api+"/git/trees":
		s.postTree(w, body)
	case r.Method == http.MethodPost && path == api+"/git/commits":
		s.postCommit(w, body)
	default:
		notFound(w)
	}
}

func (s *gitServer) getRef(w http.ResponseWriter, r *http.Request, rest string) {
	name, _ := url.PathUnescape(rest)
	name = "refs/" + name
	s.mu.Lock()
	sha, ok := s.refs[name]
	var ch chan struct{}
	if s.barrierN > 0 && s.arrived < s.barrierN {
		s.arrived++
		ch = s.barrierCh
		if s.arrived == s.barrierN {
			close(ch)
		}
	}
	fail := s.faults.RefRead500
	s.mu.Unlock()
	if fail {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "boom"})
		return
	}
	if ch != nil {
		select {
		case <-ch:
		case <-r.Context().Done():
			return
		case <-time.After(10 * time.Second):
			s.t.Error("barrier never filled")
			return
		}
	}
	if !ok {
		notFound(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ref": name, "object": map[string]string{"type": "commit", "sha": sha}})
}

func (s *gitServer) getCommit(w http.ResponseWriter, sha string) {
	s.mu.Lock()
	c, ok := s.commits[sha]
	s.mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	writeJSON(w, http.StatusOK, commitJSON(sha, c.Tree, c.Parents))
}

func commitJSON(sha, tree string, parents []string) map[string]any {
	ps := make([]map[string]string, len(parents))
	for i, p := range parents {
		ps[i] = map[string]string{"sha": p}
	}
	return map[string]any{"sha": sha, "tree": map[string]string{"sha": tree}, "parents": ps}
}

func (s *gitServer) getTree(w http.ResponseWriter, id string) {
	s.mu.Lock()
	files, ok := s.trees[id]
	answerID := id
	if s.faults.WrongTreeListing {
		answerID = strings.Repeat("c", 40)
	}
	// As GitHub does in a recursive listing, every directory prefix is a tree entry of its own.
	dirs := map[string]bool{}
	for p := range files {
		for i := range len(p) {
			if p[i] == '/' {
				dirs[p[:i]] = true
			}
		}
	}
	all := slices.Sorted(mapKeys(files))
	first := ""
	if len(all) > 0 {
		first = all[0]
	}
	all = append(all, slices.Collect(mapKeys(dirs))...)
	slices.Sort(all)
	var entries []map[string]any
	for _, p := range all {
		if dirs[p] {
			entries = append(entries, map[string]any{"path": p, "mode": "040000", "type": "tree", "sha": sha1hex("dir\n" + p)})
			continue
		}
		f := files[p]
		typ := "blob"
		if f.Mode == modeGitlink {
			typ = "commit"
		}
		entries = append(entries, map[string]any{"path": p, "mode": f.Mode, "type": typ, "sha": f.SHA, "size": len(s.blobs[f.SHA])})
		if s.faults.DuplicateStored && s.created[id] && p == first {
			entries = append(entries, map[string]any{"path": p, "mode": modeLink, "type": "blob", "sha": f.SHA, "size": len(s.blobs[f.SHA])})
		}
	}
	noKey := s.faults.NoTreeKey
	s.mu.Unlock()
	if !ok {
		notFound(w)
		return
	}
	answer := map[string]any{"sha": answerID, "truncated": false, "tree": entries}
	if noKey {
		delete(answer, "tree")
	}
	writeJSON(w, http.StatusOK, answer)
}

func (s *gitServer) compare(w http.ResponseWriter, spec string) {
	a, b, ok := strings.Cut(spec, "...")
	s.mu.Lock()
	defer s.mu.Unlock()
	_, okA := s.commits[a]
	_, okB := s.commits[b]
	if !ok || !okA || !okB {
		notFound(w)
		return
	}
	anc := s.ancestorsLocked(a)
	for q := []string{b}; len(q) > 0; q = q[1:] {
		if anc[q[0]] {
			writeJSON(w, http.StatusOK, map[string]any{"merge_base_commit": map[string]string{"sha": q[0]}, "total_commits": 0, "commits": []any{}, "files": []any{}})
			return
		}
		q = append(q, s.commits[q[0]].Parents...)
	}
	notFound(w)
}

func (s *gitServer) postBlob(w http.ResponseWriter, body []byte) {
	s.mu.Lock()
	if s.blob401 > 0 {
		s.blob401--
		s.mu.Unlock()
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	defer s.mu.Unlock()
	var in struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if json.Unmarshal(body, &in) != nil || in.Encoding != "base64" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "bad blob"})
		return
	}
	data, err := base64.StdEncoding.DecodeString(in.Content)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "bad base64"})
		return
	}
	id := s.putBlobLocked(data)
	if s.faults.WrongBlobSHA {
		id = strings.Repeat("e", 40)
	}
	writeJSON(w, http.StatusCreated, map[string]string{"sha": id})
}

func (s *gitServer) postTree(w http.ResponseWriter, body []byte) {
	var in struct {
		BaseTree string `json:"base_tree"`
		Tree     []struct {
			Path string  `json:"path"`
			Mode string  `json:"mode"`
			Type string  `json:"type"`
			SHA  *string `json:"sha"`
		} `json:"tree"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "bad tree"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	base, ok := s.trees[in.BaseTree]
	if !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "no base tree"})
		return
	}
	files := map[string]gitFile{}
	for p, f := range base {
		files[p] = f
	}
	for _, e := range in.Tree {
		if e.SHA == nil {
			// Items apply in order, and deleting a path removes everything below it.
			for p := range files {
				if p == e.Path || strings.HasPrefix(p, e.Path+"/") {
					delete(files, p)
				}
			}
			continue
		}
		if _, ok := s.blobs[*e.SHA]; !ok {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "no such blob"})
			return
		}
		mode := e.Mode
		if s.faults.StoreNonExec && mode == modeExec {
			mode = modeFile
		}
		files[e.Path] = gitFile{Mode: mode, SHA: *e.SHA}
	}
	if s.faults.ExtraFile {
		files["extra.txt"] = gitFile{Mode: modeFile, SHA: s.putBlobLocked([]byte("extra"))}
	}
	id := s.putTreeLocked(files)
	s.created[id] = true
	writeJSON(w, http.StatusCreated, map[string]string{"sha": id})
}

func (s *gitServer) postCommit(w http.ResponseWriter, body []byte) {
	var in struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "bad commit"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.trees[in.Tree]; !ok {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "no such tree"})
		return
	}
	for _, p := range in.Parents {
		if _, ok := s.commits[p]; !ok {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "no such parent"})
			return
		}
	}
	id := s.putCommitLocked(gitCommit{Tree: in.Tree, Parents: in.Parents, Message: in.Message})
	parents := in.Parents
	if s.faults.TwoParents {
		parents = append(slices.Clone(parents), strings.Repeat("d", 40))
	}
	if s.faults.ZeroCommit {
		id = zeroOID
	}
	writeJSON(w, http.StatusCreated, commitJSON(id, in.Tree, parents))
}

func (s *gitServer) graphql(w http.ResponseWriter, r *http.Request, body []byte) {
	var in struct {
		Variables struct {
			R string `json:"r"`
			U []struct {
				Name   string `json:"name"`
				Before string `json:"beforeOid"`
				After  string `json:"afterOid"`
				Force  bool   `json:"force"`
			} `json:"u"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(body, &in); err != nil || len(in.Variables.U) != 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad mutation"})
		return
	}
	u := in.Variables.U[0]
	s.mu.Lock()
	s.muts = append(s.muts, gitMutation{Repo: in.Variables.R, Name: u.Name, Before: u.Before, After: u.After, Force: u.Force, Accept: r.Header.Get("Accept")})
	reply := mutReply{Kind: mutOK}
	if len(s.script) > 0 {
		reply, s.script = s.script[0], s.script[1:]
	}
	entered := s.entered
	apply := func() bool {
		cur, exists := s.refs[u.Name]
		short := strings.TrimPrefix(u.Name, "refs/heads/")
		_, known := s.commits[u.After]
		if s.protected[short] || !known || u.Force || (u.Before == zeroOID && exists) || (u.Before != zeroOID && (!exists || cur != u.Before)) {
			return false
		}
		s.refs[u.Name] = u.After
		s.transitions = append(s.transitions, u.Name+" "+u.After)
		return true
	}
	var applied bool
	switch reply.Kind {
	case mutOK, mut500Applied, mutTypelessApplied, mutFieldError, mutOversized, mutNullNoError,
		mutForbiddenWithResult, mutUnprocessableWithResult, mutResultFalse, mutResultEmptyObject, mutOversizedValid:
		applied = apply()
	case mut500NotApplied, mutBlock, mut401, mutForbidden, mutUnprocessable, mutRateLimited,
		mut403, mut403RateLimit, mut403RetryAfter, mut403RemainingZero, mutForbiddenForeignPath:
		// answered without applying
	}
	s.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if reply.Before != nil {
		reply.Before()
	}
	unprocessable := map[string]any{"data": map[string]any{"updateRefs": nil}, "errors": []map[string]any{{"type": "UNPROCESSABLE", "path": []string{"updateRefs"}, "message": "ref moved SECRET-TEXT"}}}
	switch reply.Kind {
	case mutOK:
		if applied {
			writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": map[string]any{"clientMutationId": nil}}})
		} else {
			writeJSON(w, http.StatusOK, unprocessable)
		}
	case mut500Applied, mut500NotApplied:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "boom"})
	case mutBlock:
		<-r.Context().Done()
	case mut401:
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
	case mutForbidden:
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": nil}, "errors": []map[string]any{{"type": "FORBIDDEN", "path": []string{"updateRefs"}, "message": "no"}}})
	case mutUnprocessable:
		writeJSON(w, http.StatusOK, unprocessable)
	case mutRateLimited:
		writeJSON(w, http.StatusOK, map[string]any{"data": nil, "errors": []map[string]any{{"type": "RATE_LIMITED", "message": "slow down"}}})
	case mutTypelessApplied:
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": nil}, "errors": []map[string]any{{"message": "something went wrong"}}})
	case mutFieldError:
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": map[string]any{"clientMutationId": nil}}, "errors": []map[string]any{{"type": "INTERNAL", "path": []any{"updateRefs", "clientMutationId"}}}})
	case mutOversized:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"updateRefs":{"clientMutationId":"` + strings.Repeat("a", 200<<10) + `"}}}`))
	case mutNullNoError:
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": nil}})
	case mut403:
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
	case mut403RetryAfter:
		w.Header().Set("Retry-After", "30")
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "nope"})
	case mut403RemainingZero:
		w.Header().Set("X-Ratelimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html>not json"))
	case mut403RateLimit:
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "API rate limit exceeded for installation 1"})
	case mutForbiddenWithResult, mutUnprocessableWithResult:
		typ := "FORBIDDEN"
		if reply.Kind == mutUnprocessableWithResult {
			typ = "UNPROCESSABLE"
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": map[string]any{"clientMutationId": nil}}, "errors": []map[string]any{{"type": typ, "path": []string{"updateRefs"}, "message": "SECRET-TEXT"}}})
	case mutForbiddenForeignPath:
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": nil}, "errors": []map[string]any{{"type": "FORBIDDEN", "path": []string{"other"}, "message": "no"}}})
	case mutResultFalse:
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": false}})
	case mutResultEmptyObject:
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"updateRefs": map[string]any{}}})
	case mutOversizedValid:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"updateRefs":{"clientMutationId":null}}}`))
		chunk := []byte(strings.Repeat(" ", 1<<20))
		for range 16 {
			_, _ = w.Write(chunk)
		}
		_, _ = w.Write([]byte("  garbage"))
	}
}

// invalidatingToken is a token provider that, like a TokenSource, can drop a refused token, which is what lets the
// transport replay a request after a 401.
type invalidatingToken struct {
	mu          sync.Mutex
	value       string
	invalidated int
}

func (t *invalidatingToken) Token(context.Context) (string, error) { return t.value, nil }

func (t *invalidatingToken) Invalidate(string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.invalidated++
}

func (t *invalidatingToken) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.invalidated
}

var _ github.Invalidator = (*invalidatingToken)(nil)
