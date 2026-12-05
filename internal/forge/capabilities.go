// Copyright 2026 The Lightsout Authors
// SPDX-License-Identifier: Apache-2.0

package forge

import (
	"context"
	"io/fs"
)

// The capability interfaces below are the full list the fake and the adapters implement. Consumers declare the
// subset they use, in their own package.

// IdentityReader reads accounts and team membership.
type IdentityReader interface {
	// GetActor returns the actor's current login. A revoked or unknown ID is ErrNotFound.
	GetActor(ctx context.Context, id string) (Actor, error)
	// IsTeamMember checks membership live, with no cache. Org and team are passed lowercase.
	IsTeamMember(ctx context.Context, org, team, actorID string) (bool, error)
}

// PermissionReader reads repository ownership and access, which GitHub requires before it honors a code owner:
// an owner without write access to the repository is ignored.
type PermissionReader interface {
	// GetRepo returns the repository's current description. An unknown repo is ErrNotFound.
	GetRepo(ctx context.Context, repo RepoID) (Repo, error)
	// RepoPermission returns the actor's effective permission on the repo, read live with no cache. A revoked or
	// deleted actor has PermNone or is ErrNotFound: a forge that deletes accounts (GitHub answers 404 for both a
	// deleted and an unknown account) cannot tell the two apart, so a consumer must treat both as no access.
	// An unknown repo is ErrNotFound.
	RepoPermission(ctx context.Context, repo RepoID, actorID string) (Permission, error)
	// GetTeam returns the team, with its privacy. An unknown team is ErrNotFound. Org and team are lowercase.
	GetTeam(ctx context.Context, org, team string) (Team, error)
	// TeamRepoPermission returns the team's permission on the repo, read live with no cache. A team with no access
	// has PermNone. An unknown repo is ErrNotFound. Org and team are lowercase.
	TeamRepoPermission(ctx context.Context, repo RepoID, org, team string) (Permission, error)
}

// IssueReader reads issues and comments.
type IssueReader interface {
	// GetIssue reads an issue, or the issue view of a pull request, which has [Issue].IsPullRequest set.
	GetIssue(ctx context.Context, repo RepoID, number int) (Issue, error)
	// GetIssueByNodeID finds an issue by its stable node ID, wherever it lives now.
	GetIssueByNodeID(ctx context.Context, nodeID string) (Issue, error)
	// ListSubIssues returns the direct sub-issues of parent, by number.
	ListSubIssues(ctx context.Context, repo RepoID, parent int) ([]Issue, error)
	// ListComments returns every comment or ErrIncomplete. A deleted comment is omitted. A missing issue is ErrNotFound.
	ListComments(ctx context.Context, repo RepoID, issue int) ([]Comment, error)
	// GetComment re-reads one comment, including its current edit state. A deleted comment is ErrNotFound.
	GetComment(ctx context.Context, repo RepoID, id string) (Comment, error)
}

// IssueWriter changes issues.
type IssueWriter interface {
	// CreateIssue returns the existing issue when idempotencyKey was already used in the repo. Keys are per repo.
	// After a transfer an adapter may return the transferred issue (callers check Repo) or create a new issue in the
	// original repo, because it can only find a prior issue by a marker it wrote.
	//
	// The key must satisfy [ValidIssueKey], else ErrInvalid. The title is 1 to [MaxIssueTitleRunes] runes, else
	// ErrInvalid, and the body is at most [MaxIssueBodyBytes], else ErrTooLarge. A body containing
	// [IssueKeyMarkerStem], in any case, is ErrInvalid, and so is a body that is not valid UTF-8.
	//
	// An adapter alone cannot make this exactly-once. A forge has no create-if-absent, so "search, then create"
	// races with a concurrent create or with a create whose reply was lost, and search indexes lag. The guarantee
	// holds only if the control plane serializes durable intent per (original repo, idempotencyKey) and treats an
	// unresolved create (a timeout, a 5xx or a canceled call) as blocked until a read-back finds the issue or proves
	// its absence. The fake is strict and the conformance suite checks sequential retries only.
	//
	// An issue already created under key is returned as it is now; its fields are not repaired. An issue whose body was
	// edited after creation, by anyone including the factory, does not answer for its key (see [IssueLocator]), so
	// the found path applies the same rule and a new issue is created instead. With Parent set the
	// issue is linked under AddSubIssue's rules, also when it was found. A link failure is returned after the issue
	// exists, and a retry with the same key finds it and links it.
	CreateIssue(ctx context.Context, in NewIssue, idempotencyKey string) (Issue, error)
	// UpdateIssueBody replaces the body of an issue the factory authored; another author's issue is ErrForbidden. The
	// same body bound as CreateIssue applies, and a body containing [IssueKeyMarkerStem] or one that is not valid UTF-8 is ErrInvalid. A pull request is
	// ErrInvalid. After an update the issue no longer answers for its key in [IssueLocator.FindIssueByKey].
	UpdateIssueBody(ctx context.Context, repo RepoID, number int, body string) error
	// SetIssueType is ErrInvalid on a pull request. It falls back to a "type:<t>" label when the repo offers no
	// enabled native type of that name, and says which it used. On the fallback a native feature, task or bug type is
	// cleared first, so the two do not disagree, and another native type is left alone. A failure to read the repo's
	// types is returned, never turned into the fallback.
	SetIssueType(ctx context.Context, repo RepoID, number int, t IssueType) (TypeMechanism, error)
	// ClearIssueType clears the native type only when it is feature, task or bug (any case) and leaves another
	// type alone. It removes only the labels type:feature, type:task and type:bug (any case). When nothing changes
	// nothing is written. A pull request is ErrInvalid.
	ClearIssueType(ctx context.Context, repo RepoID, number int) error
	AddLabels(ctx context.Context, repo RepoID, number int, labels ...string) error
	RemoveLabel(ctx context.Context, repo RepoID, number int, label string) error
	CreateComment(ctx context.Context, repo RepoID, issue int, body string) (Comment, error)
	// AddSubIssue is idempotent when the child is already under parent. It never moves a child: a child under
	// another parent, in any repo, is ErrConflict and nothing changes. Self-parenting, cycles and the forge's
	// child-count or depth limits are ErrInvalid. A missing issue is ErrNotFound, and a forge without sub-issues is
	// ErrUnsupported. Both issues must be in the same repo.
	//
	// ErrInvalid, ErrForbidden, ErrNotFound, ErrConflict and ErrUnsupported are permanent. A rate limit,
	// ErrIncomplete or another error may clear on retry.
	AddSubIssue(ctx context.Context, repo RepoID, parent, child int) error
}

// IssueLocator finds the issue a CreateIssue made.
type IssueLocator interface {
	// FindIssueByKey returns only issues that the factory's own account authored, that are in repo now, and whose
	// key was minted for repo. (zero, false, nil) means every such issue was read and none carries the key. That
	// absence is authoritative only for creates older than the forge's settle time, so a caller treats an
	// unresolved create as pending for its settle window. Any error is unknown, and a caller never re-creates on an
	// error. Several matches are ErrConflict. An issue transferred to another repo, or one whose key marker was
	// removed or edited, is not found. An issue whose body was edited after creation, by anyone including the
	// factory, does not answer for its key, and an edited copy of a key does not conflict with the original. Edit
	// evidence that cannot be read is an error.
	FindIssueByKey(ctx context.Context, repo RepoID, key string) (Issue, bool, error)
}

// PRReader reads pull requests and reviews.
type PRReader interface {
	GetPullRequest(ctx context.Context, repo RepoID, number int) (PullRequest, error)
	ListReviews(ctx context.Context, repo RepoID, pr int) ([]Review, error)
	// GetReview re-reads one review, including its current edit and dismissal state.
	GetReview(ctx context.Context, repo RepoID, pr int, id string) (Review, error)
}

// DiffReader compares commits.
type DiffReader interface {
	// Compare returns the complete changed-file list of headSHA against the merge base of baseSHA and headSHA, as
	// GitHub's three-dot compare does, or ErrIncomplete. Two commits with no common ancestor are ErrNotFound.
	// A forge may cut its own comparison short at [CompareFileLimit] files, so an answer of CompareFileLimit or more
	// files is ambiguous: an adapter must then recover the complete list from the merge base's and the head's
	// trees, or return ErrIncomplete. It never returns a list it cannot show to be complete.
	// ChangedFile modes come from the trees, because GitHub's compare lists no modes.
	// Renames are best effort: a policy consumer must treat a rename as a removal of PreviousPath and an addition
	// of Path.
	Compare(ctx context.Context, repo RepoID, baseSHA, headSHA string) ([]ChangedFile, error)
	// Commits returns every commit reachable from headSHA and not from baseSHA, with its full message, oldest first
	// (parents before children). Two commits with no common ancestor are ErrNotFound, as for Compare.
	Commits(ctx context.Context, repo RepoID, baseSHA, headSHA string) ([]Commit, error)
}

// CheckReader reads check runs and job executions.
type CheckReader interface {
	ListCheckRuns(ctx context.Context, repo RepoID, sha string) ([]CheckRun, error)
	ListJobExecutions(ctx context.Context, repo RepoID, sha string) ([]JobExecution, error)
}

// CheckWriter publishes the factory's own checks. The producer is always the factory identity.
type CheckWriter interface {
	// CreateCheckRun publishes a check run. An Output field over [MaxCheckOutputChars] characters is ErrTooLarge:
	// the caller truncates (with an "N more" line, as switches.Render does) and the writer never truncates silently.
	CreateCheckRun(ctx context.Context, repo RepoID, in CheckRunInput) (CheckRun, error)
	// UpdateCheckRun changes a check run the factory created. Another app's run is ErrForbidden. A nil out leaves
	// the run's output unchanged; a non-nil out replaces it, under the same limits as CreateCheckRun. A non-nil out
	// equal to the zero [CheckOutput] is ErrInvalid and changes nothing: it would blank the output by accident.
	UpdateCheckRun(ctx context.Context, repo RepoID, id string, status CheckStatus, conclusion CheckConclusion, out *CheckOutput) (CheckRun, error)
}

// MergeQueue reads and feeds the merge queue. Enqueue alone never starts any stage.
type MergeQueue interface {
	// Enqueue fails with ErrConflict unless the pull request is open, not a draft, is on a queue it can join and its
	// head is expectedHeadSHA. ErrConflict means no queue entry was caused. A push to a queued pull request removes
	// it from the queue.
	//
	// An adapter with one queue (GitHub: the default branch's) returns ErrConflict for a pull request whose base is
	// not that branch. An adapter with one queue per base (the fake) queues it on its base's queue. When a read or
	// the forge's own answer shows the pull request queued on a branch an adapter does not serve, the adapter
	// returns an error that unwraps to ErrIncomplete and never ErrConflict (GitHub: ForeignQueueError), because an
	// entry may exist.
	//
	// A malformed expectedHeadSHA (not 40 or 64 lowercase hex) or pr <= 0 is ErrInvalid. A pull request already
	// queued at that head returns its entry. The forge refuses any other head, so a stale enqueue changes nothing. A
	// pull request whose base is not a branch the adapter queues is ErrConflict. An ambiguous write (a lost reply, a 5xx) is
	// resolved by reading back, and an explicit refusal is never turned into success: an adapter returns ErrConflict
	// only when a read positively showed that the head moved or the pull request closed, became a draft or was
	// retargeted, because callers treat ErrConflict as "nothing to enqueue".
	Enqueue(ctx context.Context, repo RepoID, pr int, expectedHeadSHA string) (QueueEntry, error)
	// Dequeue removes a pull request from the queue. An unknown pull request is ErrNotFound. A pull request that is
	// not in the queue (never queued, removed or merged) is ErrInvalid, and a pull request queued on a branch the
	// adapter does not serve is an ErrIncomplete error.
	Dequeue(ctx context.Context, repo RepoID, pr int) error
	// QueueEntries lists the active entries of the queue. An absent entry means "no active entry observed". A forge
	// may omit removed and merged entries (GitHub does) or keep them as QueueRemoved or QueueMerged (the fake does),
	// so a consumer treats absent, removed and merged alike. A merge is proved by the pull request's state and
	// ObservedMerges, never by this list. On GitHub it lists the default branch's queue.
	QueueEntries(ctx context.Context, repo RepoID) ([]QueueEntry, error)
	MergeGroups(ctx context.Context, repo RepoID) ([]MergeGroup, error)
	ObservedMerges(ctx context.Context, repo RepoID) ([]ObservedMerge, error)
}

// RulesReader reads effective branch rules.
type RulesReader interface {
	BranchRules(ctx context.Context, repo RepoID, branch string) (BranchRules, error)
}

// TreeReader reads repository content at pinned commits.
type TreeReader interface {
	// ResolveRef resolves a ref once to a full commit SHA.
	ResolveRef(ctx context.Context, repo RepoID, ref string) (string, error)
	// Tree returns the tracked tree at a full 40- or 64-hex commit SHA. A short SHA or a ref is an error.
	Tree(ctx context.Context, repo RepoID, sha string) (fs.FS, error)
	ReadFile(ctx context.Context, repo RepoID, sha, path string) ([]byte, error)
}

// BranchPusher pushes to the one ref it was bound to at construction (SEC-2, SEC-3). It cannot merge or enqueue.
type BranchPusher interface {
	// Push applies change on top of expectedParentSHA as a compare-and-swap and returns the new commit SHA.
	// A stale parent is ErrConflict. A denied principal, branch or ref is ErrForbidden. When the ref does not
	// exist yet, expectedParentSHA must be the change's trusted base itself (ErrForbidden otherwise), so only
	// the base is ever the first parent of a factory ref (SEC-2, SEC-3).
	//
	// When IsPushRefusal(err) is true, this invocation caused no ref transition (objects it uploaded may remain). An
	// implementation returns such refusals as a single chain to one sentinel and never joins them. An outcome it
	// cannot prove is *UnresolvedPushError, which matches ErrIncomplete only, and the caller resolves where the ref
	// is by reading it. A context error is never a refusal.
	Push(ctx context.Context, expectedParentSHA string, change Change) (string, error)
}
