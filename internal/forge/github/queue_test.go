// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package github_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/elliott-davis/lightsout/internal/forge"
)

const (
	qBase   = "0000000000000000000000000000000000000001"
	qMerge1 = "1111111111111111111111111111111111111111"
	qMerge2 = "2222222222222222222222222222222222222222"
	qMerge3 = "6666666666666666666666666666666666666666"
	qHead1  = "3333333333333333333333333333333333333333"
	qHead2  = "4444444444444444444444444444444444444444"
	qHead3  = "5555555555555555555555555555555555555555"
)

// qEntry renders one queue entry. A zero head means no built merge commit.
func qEntry(pos int, state string, pr int, head, base, merge string, parents ...string) string {
	hc := "null"
	if merge != "" {
		ps := make([]string, len(parents))
		for i, p := range parents {
			ps[i] = `{"oid":"` + p + `"}`
		}
		hc = fmt.Sprintf(`{"oid":%q,"parents":{"nodes":[%s]}}`, merge, strings.Join(ps, ","))
	}
	bc := "null"
	if base != "" {
		bc = fmt.Sprintf(`{"oid":%q}`, base)
	}
	return fmt.Sprintf(`{"position":%d,"state":%q,"pullRequest":{"number":%d,"headRefOid":%q},"baseCommit":%s,"headCommit":%s}`, pos, state, pr, head, bc, hc)
}

func queueFixture(t *testing.T, dbID, total int, nodes ...string) *queueRig {
	t.Helper()
	f := newFixtureServer(t)
	f.json(repoAPI, `{"id":1000,"name":"app","owner":{"login":"acme"},"default_branch":"main"}`)
	count := fmt.Sprintf(`"totalCount":%d,`, total)
	if total < 0 { // the count is left out of the answer
		count = ""
	}
	f.json("/graphql", fmt.Sprintf(`{"data":{"repository":{"databaseId":%d,"mergeQueue":{"entries":{%s"nodes":[%s]}}}}}`, dbID, count, strings.Join(nodes, ",")))
	return &queueRig{f}
}

type queueRig struct{ f *fixtureServer }

func TestMergeGroups_ChainOfTwoIsOneGroup_PIP2(t *testing.T) {
	t.Parallel()
	q := queueFixture(t, 1000, 2,
		qEntry(2, "AWAITING_CHECKS", 8, qHead2, qMerge1, qMerge2, qMerge1, qHead2),
		qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead1))
	got, err := q.f.client().MergeGroups(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.MergeGroup{{
		Repo: repoID, BaseSHA: qBase, CandidateSHA: qMerge2, State: forge.GroupActive,
		Members: []forge.QueueMember{{PR: 7, HeadSHA: qHead1, CandidateSHA: qMerge1}, {PR: 8, HeadSHA: qHead2, CandidateSHA: qMerge2}},
	}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("groups (-want +got):\n%s", diff)
	}
}

func TestMergeGroups_TwoChainsAreTwoGroups(t *testing.T) {
	t.Parallel()
	q := queueFixture(t, 1000, 2,
		qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead1),
		qEntry(2, "AWAITING_CHECKS", 8, qHead2, qBase, qMerge2, qBase, qHead2))
	got, err := q.f.client().MergeGroups(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].CandidateSHA != qMerge1 || got[1].CandidateSHA != qMerge2 || len(got[0].Members) != 1 {
		t.Fatalf("groups = %+v, want two single-member groups", got)
	}
}

func TestMergeGroups_QueuedUnbuiltEntryExcluded(t *testing.T) {
	t.Parallel()
	q := queueFixture(t, 1000, 2,
		qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead1),
		qEntry(2, "QUEUED", 8, qHead2, "", ""))
	got, err := q.f.client().MergeGroups(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].Members) != 1 || got[0].Members[0].PR != 7 {
		t.Fatalf("groups = %+v, want only PR 7", got)
	}
}

func TestMergeGroups_FailsClosed_PIP2(t *testing.T) {
	t.Parallel()
	good1 := qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead1)
	tests := []struct {
		name  string
		dbID  int
		total int
		nodes []string
	}{
		{"one parent", 1000, 1, []string{qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase)}},
		{"parent 0 is not the base", 1000, 1, []string{qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qHead1, qHead1)}},
		{"parent 1 is not the head", 1000, 1, []string{qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead2)}},
		{"null pull request", 1000, 1, []string{`{"position":1,"state":"QUEUED","pullRequest":null,"baseCommit":null,"headCommit":null}`}},
		{"null head commit awaiting checks", 1000, 1, []string{qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, "")}},
		{"duplicate PR", 1000, 2, []string{good1, qEntry(2, "AWAITING_CHECKS", 7, qHead1, qMerge1, qMerge2, qMerge1, qHead1)}},
		{"fork", 1000, 2, []string{good1, qEntry(2, "AWAITING_CHECKS", 8, qHead2, qBase, qMerge1, qBase, qHead2)}},
		{"fork off earlier candidate", 1000, 3, []string{
			good1,
			qEntry(2, "AWAITING_CHECKS", 8, qHead2, qMerge1, qMerge2, qMerge1, qHead2),
			qEntry(3, "AWAITING_CHECKS", 9, qHead3, qMerge1, qMerge3, qMerge1, qHead3),
		}},
		{"position zero", 1000, 1, []string{qEntry(0, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead1)}},
		{"negative position", 1000, 1, []string{qEntry(-1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead1)}},
		{"duplicate position", 1000, 2, []string{good1, qEntry(1, "AWAITING_CHECKS", 8, qHead2, qMerge1, qMerge2, qMerge1, qHead2)}},
		{"total 3 with 2 nodes", 1000, 3, []string{good1, qEntry(2, "AWAITING_CHECKS", 8, qHead2, qMerge1, qMerge2, qMerge1, qHead2)}},
		{"total missing on a page of entries", 1000, -1, []string{good1}},
		{"total less than the nodes", 1000, 1, []string{good1, qEntry(2, "AWAITING_CHECKS", 8, qHead2, qMerge1, qMerge2, qMerge1, qHead2)}},
		{"total over the cap", 1000, 101, []string{good1}},
		{"database id mismatch", 999, 1, []string{good1}},
		{"malformed sha", 1000, 1, []string{qEntry(1, "AWAITING_CHECKS", 7, "ABC", qBase, qMerge1, qBase, "ABC")}},
		{"null base commit", 1000, 1, []string{qEntry(1, "AWAITING_CHECKS", 7, qHead1, "", qMerge1, qBase, qHead1)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q := queueFixture(t, tc.dbID, tc.total, tc.nodes...)
			if got, err := q.f.client().MergeGroups(t.Context(), repoID); !errors.Is(err, forge.ErrIncomplete) {
				t.Fatalf("MergeGroups = %+v, %v, want ErrIncomplete", got, err)
			}
		})
	}
}

func TestMergeGroups_NoQueue(t *testing.T) {
	t.Parallel()
	f := newFixtureServer(t)
	f.json(repoAPI, `{"id":1000,"name":"app","owner":{"login":"acme"},"default_branch":"main"}`)
	f.json("/graphql", `{"data":{"repository":{"databaseId":1000,"mergeQueue":null}}}`)
	got, err := f.client().MergeGroups(t.Context(), repoID)
	if err != nil || len(got) != 0 {
		t.Fatalf("MergeGroups = %+v, %v, want empty", got, err)
	}
}

func observedFixture(t *testing.T, dbID int, nodes string) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	f.json(repoAPI, `{"id":1000,"name":"app","owner":{"login":"acme"},"default_branch":"main"}`)
	f.json("/graphql", fmt.Sprintf(`{"data":{"repository":{"databaseId":%d,"pullRequests":{"nodes":[%s]}}}}`, dbID, nodes))
	return f
}

func TestObservedMerges_MapsFields(t *testing.T) {
	t.Parallel()
	f := observedFixture(t, 1000, fmt.Sprintf(
		`{"number":7,"headRefOid":%q,"mergedAt":"2026-06-01T10:00:00Z","mergeCommit":{"oid":%q},"mergedBy":{"__typename":"User","databaseId":42}},`+
			`{"number":8,"headRefOid":%q,"mergedAt":"2026-06-01T11:00:00Z","mergeCommit":{"oid":%q},"mergedBy":{"__typename":"Bot","databaseId":43}},`+
			`{"number":9,"headRefOid":%q,"mergedAt":"2026-06-01T12:00:00Z","mergeCommit":{"oid":%q},"mergedBy":{"__typename":"Mannequin"}},`+
			`{"number":10,"headRefOid":%q,"mergedAt":"2026-06-01T13:00:00Z","mergeCommit":{"oid":%q},"mergedBy":null}`,
		qHead1, qMerge1, qHead2, qMerge2, qHead3, qMerge1, qHead1, qMerge2))
	got, err := f.client().ObservedMerges(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d merges, want 4", len(got))
	}
	if g := got[0]; g.PR != 7 || g.HeadSHA != qHead1 || g.MergedCommit != qMerge1 || g.Repo != repoID ||
		g.MergedBy != (forge.Actor{Forge: "github", ID: "42", Kind: forge.ActorUser}) || g.At.Format("2006-01-02T15:04:05Z") != "2026-06-01T10:00:00Z" {
		t.Errorf("merge 0 = %+v", g)
	}
	if got[1].MergedBy != (forge.Actor{Forge: "github", ID: "43", Kind: forge.ActorBot}) {
		t.Errorf("bot = %+v", got[1].MergedBy)
	}
	if got[2].MergedBy.Kind != forge.ActorUnknown || got[2].MergedBy.ID != "" {
		t.Errorf("unknown typename = %+v", got[2].MergedBy)
	}
	if got[3].MergedBy != (forge.Actor{}) {
		t.Errorf("null mergedBy = %+v, want zero Actor", got[3].MergedBy)
	}
}

func TestObservedMerges_RepoIDMismatchIncomplete_SEC2(t *testing.T) {
	t.Parallel()
	f := observedFixture(t, 999, "")
	if got, err := f.client().ObservedMerges(t.Context(), repoID); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("ObservedMerges = %+v, %v, want ErrIncomplete", got, err)
	}
}

func TestObservedMerges_NullMergeCommitIncomplete(t *testing.T) {
	t.Parallel()
	f := observedFixture(t, 1000, fmt.Sprintf(`{"number":7,"headRefOid":%q,"mergedAt":"2026-06-01T10:00:00Z","mergeCommit":null,"mergedBy":null}`, qHead1))
	if got, err := f.client().ObservedMerges(t.Context(), repoID); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("ObservedMerges = %+v, %v, want ErrIncomplete", got, err)
	}
}

// graphqlFixture serves a repository (default branch as given) and a literal GraphQL answer.
func graphqlFixture(t *testing.T, defaultBranch, answer string) *fixtureServer {
	t.Helper()
	f := newFixtureServer(t)
	f.json(repoAPI, fmt.Sprintf(`{"id":1000,"name":"app","owner":{"login":"acme"},"default_branch":%q}`, defaultBranch))
	f.json("/graphql", answer)
	return f
}

func TestMergeGroups_EmptyDefaultBranchAndNullEntriesIncomplete_PIP2(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, branch, answer string
	}{
		{"no default branch", "", `{"data":{"repository":{"databaseId":1000,"mergeQueue":null}}}`},
		{"queue without an entries connection", "main", `{"data":{"repository":{"databaseId":1000,"mergeQueue":{"entries":null}}}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := graphqlFixture(t, tc.branch, tc.answer)
			if got, err := f.client().MergeGroups(t.Context(), repoID); !errors.Is(err, forge.ErrIncomplete) {
				t.Fatalf("MergeGroups = %+v, %v, want ErrIncomplete", got, err)
			}
		})
	}
}

func TestObservedMerges_EmptyDefaultBranchIncomplete_SEC2(t *testing.T) {
	t.Parallel()
	f := graphqlFixture(t, "", `{"data":{"repository":{"databaseId":1000,"pullRequests":{"nodes":[]}}}}`)
	if got, err := f.client().ObservedMerges(t.Context(), repoID); !errors.Is(err, forge.ErrIncomplete) {
		t.Fatalf("ObservedMerges = %+v, %v, want ErrIncomplete", got, err)
	}
}

// TestGraphQLErrors_FailClosed_PIP2 checks that a GraphQL error never reads as an empty queue or list (the nulls it
// leaves would), that a rate limit stays a rate limit, and that a malformed answer is incomplete.
func TestGraphQLErrors_FailClosed_PIP2(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, answer string
		rateLimited  bool
	}{
		{"forbidden with a null queue", `{"errors":[{"type":"FORBIDDEN"}],"data":{"repository":{"databaseId":1000,"mergeQueue":null,"pullRequests":null}}}`, false},
		{"not found with null data", `{"errors":[{"type":"NOT_FOUND"}],"data":null}`, false},
		{"rate limited", `{"errors":[{"type":"RATE_LIMITED"}],"data":null}`, true},
		{"malformed json", `{"data":`, false},
	}
	for _, tc := range tests {
		for _, op := range []string{"MergeGroups", "ObservedMerges"} {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				c := graphqlFixture(t, "main", tc.answer).client()
				var err error
				if op == "MergeGroups" {
					_, err = c.MergeGroups(t.Context(), repoID)
				} else {
					_, err = c.ObservedMerges(t.Context(), repoID)
				}
				var rl *forge.RateLimitError
				switch {
				case tc.rateLimited:
					if !errors.As(err, &rl) || errors.Is(err, forge.ErrIncomplete) {
						t.Fatalf("err = %v, want a rate limit error", err)
					}
				case !errors.Is(err, forge.ErrIncomplete):
					t.Fatalf("err = %v, want ErrIncomplete", err)
				}
			})
		}
	}
}

func TestObservedMerges_FailsClosed_SEC2(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, node string }{
		{"null mergedAt", fmt.Sprintf(`{"number":7,"headRefOid":%q,"mergedAt":null,"mergeCommit":{"oid":%q},"mergedBy":null}`, qHead1, qMerge1)},
		{"short merge commit sha", fmt.Sprintf(`{"number":7,"headRefOid":%q,"mergedAt":"2026-06-01T10:00:00Z","mergeCommit":{"oid":"abc123"},"mergedBy":null}`, qHead1)},
		{"short head sha", fmt.Sprintf(`{"number":7,"headRefOid":"abc123","mergedAt":"2026-06-01T10:00:00Z","mergeCommit":{"oid":%q},"mergedBy":null}`, qMerge1)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := observedFixture(t, 1000, tc.node)
			if got, err := f.client().ObservedMerges(t.Context(), repoID); !errors.Is(err, forge.ErrIncomplete) {
				t.Fatalf("ObservedMerges = %+v, %v, want ErrIncomplete", got, err)
			}
		})
	}
}

func TestObservedMerges_MergedByWithoutDatabaseIDIsUnknown_SEC2(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"User", "Bot"} {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			f := observedFixture(t, 1000, fmt.Sprintf(
				`{"number":7,"headRefOid":%q,"mergedAt":"2026-06-01T10:00:00Z","mergeCommit":{"oid":%q},"mergedBy":{"__typename":%q}}`, qHead1, qMerge1, typ))
			got, err := f.client().ObservedMerges(t.Context(), repoID)
			if err != nil || len(got) != 1 {
				t.Fatalf("ObservedMerges = %+v, %v", got, err)
			}
			if by := got[0].MergedBy; by.Kind != forge.ActorUnknown || by.ID == "0" || by.ID != "" {
				t.Errorf("MergedBy = %+v, want an unknown actor with no ID", by)
			}
		})
	}
}

func TestObservedMerges_NullOrMissingNodesIncomplete_SEC2(t *testing.T) {
	t.Parallel()
	for name, pulls := range map[string]string{"null nodes": `{"nodes":null}`, "missing nodes": `{}`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := graphqlFixture(t, "main", `{"data":{"repository":{"databaseId":1000,"pullRequests":`+pulls+`}}}`)
			if got, err := f.client().ObservedMerges(t.Context(), repoID); !errors.Is(err, forge.ErrIncomplete) {
				t.Fatalf("ObservedMerges = %+v, %v, want ErrIncomplete", got, err)
			}
		})
	}
	t.Run("empty list", func(t *testing.T) {
		t.Parallel()
		f := graphqlFixture(t, "main", `{"data":{"repository":{"databaseId":1000,"pullRequests":{"nodes":[]}}}}`)
		if got, err := f.client().ObservedMerges(t.Context(), repoID); err != nil || len(got) != 0 {
			t.Fatalf("ObservedMerges = %+v, %v, want empty and nil", got, err)
		}
	})
}

func TestQueueEntries_StatesAndOrder_INTG1(t *testing.T) {
	t.Parallel()
	q := queueFixture(t, 1000, 3,
		qEntry(2, "AWAITING_CHECKS", 9, qHead2, qMerge1, qMerge2, qMerge1, qHead2),
		qEntry(3, "QUEUED", 12, qHead3, "", ""),
		qEntry(1, "MERGEABLE", 7, qHead1, qBase, qMerge1, qBase, qHead1))
	got, err := q.f.client().QueueEntries(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.QueueEntry{
		{Repo: repoID, PR: 7, HeadSHA: qHead1, State: forge.QueueInGroup},
		{Repo: repoID, PR: 9, HeadSHA: qHead2, State: forge.QueueInGroup},
		{Repo: repoID, PR: 12, HeadSHA: qHead3, State: forge.QueueQueued},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("entries (-want +got):\n%s", diff)
	}

	f := graphqlFixture(t, "main", `{"data":{"repository":{"databaseId":1000,"mergeQueue":null}}}`)
	got, err = f.client().QueueEntries(t.Context(), repoID)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("QueueEntries with no queue = %#v, %v, want an empty non-nil list", got, err)
	}
}

func TestQueueEntries_RefusesWhatMergeGroupsRefuses_PIP2(t *testing.T) {
	t.Parallel()
	good1 := qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead1)
	tests := []struct {
		name  string
		dbID  int
		total int
		nodes []string
	}{
		{"parent 1 is not the head", 1000, 1, []string{qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, qMerge1, qBase, qHead2)}},
		{"null pull request", 1000, 1, []string{`{"position":1,"state":"QUEUED","pullRequest":null,"baseCommit":null,"headCommit":null}`}},
		{"null head commit awaiting checks", 1000, 1, []string{qEntry(1, "AWAITING_CHECKS", 7, qHead1, qBase, "")}},
		{"duplicate PR", 1000, 2, []string{good1, qEntry(2, "AWAITING_CHECKS", 7, qHead1, qMerge1, qMerge2, qMerge1, qHead1)}},
		{"position zero", 1000, 1, []string{qEntry(0, "QUEUED", 7, qHead1, "", "")}},
		{"total missing", 1000, -1, []string{good1}},
		{"total over the cap", 1000, 101, []string{good1}},
		{"database id mismatch", 999, 1, []string{good1}},
		{"malformed head", 1000, 1, []string{qEntry(1, "QUEUED", 7, "ABC", "", "")}},
		{"built entry in an unknown state", 1000, 1, []string{qEntry(1, "WEIRD", 7, qHead1, qBase, qMerge1, qBase, qHead1)}},
		{"two entries share a merge commit", 1000, 2, []string{good1, qEntry(2, "AWAITING_CHECKS", 8, qHead2, qMerge1, qMerge1, qMerge1, qHead2)}},
		{"an entry based on an earlier candidate that is not the previous one", 1000, 3, []string{
			good1,
			qEntry(2, "AWAITING_CHECKS", 8, qHead2, qMerge1, qMerge2, qMerge1, qHead2),
			qEntry(3, "AWAITING_CHECKS", 9, qHead3, qMerge1, qMerge3, qMerge1, qHead3),
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q := queueFixture(t, tc.dbID, tc.total, tc.nodes...)
			if got, err := q.f.client().QueueEntries(t.Context(), repoID); !errors.Is(err, forge.ErrIncomplete) {
				t.Fatalf("QueueEntries = %+v, %v, want ErrIncomplete", got, err)
			}
		})
	}
}
