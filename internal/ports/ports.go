// Package ports isolates external CLI dependencies behind interfaces.
// See docs/rfc-22-language-migration.md §5 for the design rationale.
package ports

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// IssueSummary is a single row of `gh issue list`.
type IssueSummary struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	UpdatedAt time.Time `json:"updatedAt"`
	// Parent is the tracking/parent issue number (gh `parent`); 0 = none.
	Parent int `json:"parent,omitempty"`
	// BlockedBy lists this issue's dependency blockers (gh `blockedBy`);
	// open entries defer dispatch (issue #207).
	BlockedBy []IssueDependency `json:"blockedBy,omitempty"`
}

// IssueDependency is one node of gh's blockedBy/blocking JSON.
type IssueDependency struct {
	Number int    `json:"number"`
	State  string `json:"state"` // OPEN / CLOSED
}

// SubIssueList is a parent issue's ordered sub-issues plus its own state
// (dispatch ordering, issue #207).
type SubIssueList struct {
	State   string
	Numbers []int // sub-issue numbers in display order
}

// MergedIssue is a recently merged/closed issue with its resolution time.
type MergedIssue struct {
	Number   int       `json:"number"`
	Title    string    `json:"title"`
	MergedAt time.Time `json:"mergedAt"`
}

// Issue is the detail of `gh issue view`.
type Issue struct {
	Number        int
	Title         string
	Body          string
	State         string
	UpdatedAt     time.Time
	BlockedReason string
	// Labels are the issue's label names (queue and readiness metadata;
	// merge gating is computed from CI/scenarios/protected paths, #278).
	Labels []string
}

// GhClient abstracts `gh issue list/view` (transparent auth via gh CLI)
// plus the PR/CI operations `finish` needs (issue #41).
type GhClient interface {
	ListOpen(ctx context.Context) ([]IssueSummary, error)
	View(ctx context.Context, number int) (Issue, error)
	// PrChecks mirrors `gh pr checks <pr> --json bucket,name,state`.
	PrChecks(ctx context.Context, pr int) ([]PRCheck, error)
	// PrInfo mirrors `gh pr view <pr> --json number,state,mergeable,mergeStateStatus`.
	PrInfo(ctx context.Context, pr int) (PRInfo, error)
	// PrHeadBranch mirrors `gh pr view <pr> --json headRefName`.
	PrHeadBranch(ctx context.Context, pr int) (string, error)
	// PrBody mirrors `gh pr view <pr> --json body`.
	PrBody(ctx context.Context, pr int) (string, error)
	// PrDiff mirrors `gh pr diff <pr>`.
	PrDiff(ctx context.Context, pr int) (string, error)
	// PrHeadSHA mirrors `gh pr view <pr> --json headRefOid` (review gate
	// bound to the reviewed commit, issue #249).
	PrHeadSHA(ctx context.Context, pr int) (string, error)
	// PrMergeCommit mirrors `gh pr view <pr> --json mergeCommit` and
	// returns the commit the merge landed on main ("" when not merged).
	// The post-merge smoke reverts this commit (issue #275).
	PrMergeCommit(ctx context.Context, pr int) (string, error)
	// PrComments mirrors `gh pr view <pr> --json comments` (review verdict
	// markers, issue #249).
	PrComments(ctx context.Context, pr int) ([]Comment, error)
	// PrLabels mirrors `gh pr view <pr> --json labels --jq '.labels[].name'`
	// (independent review gate, issue #246).
	PrLabels(ctx context.Context, pr int) ([]string, error)
	// PrComment mirrors `gh pr comment <pr> --body-file -` with body on
	// stdin (independent review gate, issue #246).
	PrComment(ctx context.Context, pr int, body string) error
	// PrMerge mirrors `gh pr merge <pr> --squash --delete-branch` and pins
	// the head with --match-head-commit when headSHA is non-empty (TOCTOU
	// between the review gate and the merge, issue #250).
	PrMerge(ctx context.Context, pr int, headSHA string) error
	// PrCreate mirrors `gh pr create --head <head> --base <base> --title <t>
	// --body <b>` and returns the new PR number. The post-merge revert uses
	// it because protected main rejects direct pushes (issue #275).
	PrCreate(ctx context.Context, head, base, title, body string) (int, error)
	// PrAutoMerge mirrors `gh pr merge <pr> --auto --squash --delete-branch`:
	// the PR merges once its checks pass.
	PrAutoMerge(ctx context.Context, pr int) error
	// RepoAllowsAutoMerge mirrors `gh api repos/<owner>/<repo> --jq .allow_auto_merge`.
	RepoAllowsAutoMerge(ctx context.Context, repo string) (bool, error)
	// IssueClose mirrors `gh issue close <n>`.
	IssueClose(ctx context.Context, number int) error
	// IssueComment mirrors `gh issue comment <n> --body <body>`.
	IssueComment(ctx context.Context, number int, body string) error
	// AuthStatus mirrors `gh auth status` (exit 0 = authenticated).
	AuthStatus(ctx context.Context) error
	// ApiUser mirrors `gh api user --jq .login` (reachability probe).
	ApiUser(ctx context.Context) (string, error)
	// LatestReleaseTag mirrors `gh api repos/<repo>/releases/latest --jq .tag_name`.
	LatestReleaseTag(ctx context.Context, repo string) (string, error)
	// BrowseIssue opens issue <n> in a browser. Implementations fetch
	// the URL (`gh issue view <n> --json url`) and pick the opener
	// themselves (issue #217).
	BrowseIssue(ctx context.Context, number int) error
	// ListByLabel mirrors `gh issue list --state open --label <l> --json number,title,updatedAt,parent,blockedBy`
	// (dispatch queue: docs/rfc-inbox-ux.md §7; parent/blockedBy drive ordering, issue #207).
	ListByLabel(ctx context.Context, label string) ([]IssueSummary, error)
	// SubIssues mirrors `gh issue view <n> --json state,subIssues` and
	// returns the issue's state with its sub-issue numbers in display
	// order (dispatch ordering, issue #207).
	SubIssues(ctx context.Context, number int) (SubIssueList, error)
	// ListMergedSince mirrors `gh issue list --state closed --json number,title,closedAt --limit 50`
	// and returns closed issues with closedAt mapped to MergedAt.
	ListMergedSince(ctx context.Context, since time.Time) ([]MergedIssue, error)
	// IssueAddLabel mirrors `gh issue edit <n> --add-label <l>`.
	IssueAddLabel(ctx context.Context, number int, label string) error
	// IssueRemoveLabel mirrors `gh issue edit <n> --remove-label <l>`.
	IssueRemoveLabel(ctx context.Context, number int, label string) error
	// IssueEditBody mirrors `gh issue edit <n> --body-file -` with body on
	// stdin (inbox `e`: docs/rfc-inbox-ux.md §5.2). stdin keeps arbitrary
	// bodies — leading dashes, huge text — out of argv.
	IssueEditBody(ctx context.Context, number int, body string) error
	// PrFiles mirrors `gh pr view <pr> --json files --jq '.files[].path'`
	// (guardrail: docs/rfc-inbox-ux.md §7).
	PrFiles(ctx context.Context, pr int) ([]string, error)
	// PrNumberForBranch mirrors `gh pr list --head <branch> --state open
	// --json number --jq '.[0].number'` and returns 0 when no open PR
	// exists (finish discovery for dispatch records, issue #230).
	PrNumberForBranch(ctx context.Context, branch string) (int, error)
	// RepoDefaultBranch mirrors `gh api repos/<repo> --jq .default_branch`.
	RepoDefaultBranch(ctx context.Context, repo string) (string, error)
	// BranchProtection mirrors `gh api repos/<repo>/branches/<branch>/protection`
	// (404 = no classic protection) merged with the rulesets that apply to the
	// branch (`gh api repos/<repo>/rules/branches/<branch>`). Issue #67.
	BranchProtection(ctx context.Context, repo, branch string) (BranchProtection, error)
	// IssueCreate mirrors `gh issue create --title <t> --body <b> --label <l>...`
	// and returns the created issue (number parsed from the printed URL).
	// Spec AI: docs/rfc-inbox-ux.md §8.
	IssueCreate(ctx context.Context, title, body string, labels []string) (IssueRef, error)
	// IssueComments mirrors `gh issue view <n> --json comments`.
	IssueComments(ctx context.Context, number int) ([]Comment, error)
	// IssueEdit mirrors `gh issue edit <n> --title <t> --body-file <f>`.
	IssueEdit(ctx context.Context, number int, title, body string) error
	// RepoLabels mirrors `gh label list --json name` and returns the
	// repository's label names. repo is "owner/repo"; empty means the
	// current repository (`gh` resolves it). `lead enable` checks the
	// required workflow labels against it (issue #172).
	RepoLabels(ctx context.Context, repo string) ([]string, error)
	// RepoCreateLabel mirrors `gh label create <name> --color <c>
	// --description <d>` (+ `--repo <repo>` when repo is non-empty).
	// `lead enable` creates missing required labels (issue #174).
	RepoCreateLabel(ctx context.Context, repo string, label LabelDefinition) error
}

// LabelDefinition is a GitHub issue label `lead enable` ensures exists
// (issue #174). Color is a 6-digit hex value without '#'.
type LabelDefinition struct {
	Name        string
	Color       string
	Description string
}

// BranchProtection is what `lead doctor` / `lead dispatch` need to know
// about a branch: is any protection in force, and which status checks
// must pass before merging.
type BranchProtection struct {
	// Protected is true when classic protection or at least one ruleset
	// (pull_request / required_status_checks) applies to the branch.
	Protected bool
	// RequiredChecks lists the required status-check contexts (deduplicated).
	RequiredChecks []string
	// RequiresPR is true when direct pushes are blocked (PR required).
	RequiresPR bool
}

// IssueRef identifies a created issue.
type IssueRef struct {
	Number int
	URL    string
}

// Comment is one row of `gh issue view --json comments`.
type Comment struct {
	Author    string
	Body      string
	CreatedAt string
}

// PRCheck is one CI check row. Bucket is pass/fail/pending/skipping/cancel.
type PRCheck struct {
	Name   string
	Bucket string
	State  string
}

// PRInfo is the subset of `gh pr view` finish needs.
type PRInfo struct {
	Number           int
	State            string
	Mergeable        string
	MergeStateStatus string
	HeadRefName      string
}

// AgentLauncher runs a coding agent directly in the current terminal.
type AgentLauncher interface {
	Launch(ctx context.Context, agent string, prompt string) error
}

// BinaryNotFoundError reports a missing external binary on PATH.
// Callers use it to fall back gracefully (e.g. InlineRunner).
type BinaryNotFoundError struct {
	Binary string
}

func (e *BinaryNotFoundError) Error() string {
	return fmt.Sprintf("%s: executable not found on PATH", e.Binary)
}

// IsBinaryNotFound reports whether err wraps a *BinaryNotFoundError.
func IsBinaryNotFound(err error) bool {
	var target *BinaryNotFoundError
	return errors.As(err, &target)
}

// ErrMergeConflict indicates a PR cannot be cleanly merged (GitHub reported
// CONFLICTING or a clean auto-rebase aborted on text conflicts).
var ErrMergeConflict = errors.New("merge conflict")

// IsMergeConflictError reports whether err indicates an unresolved merge
// conflict (either wrapping ErrMergeConflict or carrying GitHub/git conflict markers).
func IsMergeConflictError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrMergeConflict) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not mergeable") ||
		strings.Contains(msg, "merge commit cannot be cleanly created") ||
		strings.Contains(msg, "merge conflict") ||
		strings.Contains(msg, "is dirty")
}
