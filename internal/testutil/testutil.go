// Package testutil is the shared test foundation (issue #38):
// dummy-command PATH injection, ports fakes, and golden-file comparison.
// See docs/testing.md for the testing policy.
package testutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuwa72/lead-cli/internal/ports"
)

// TempBin creates a temp dir and prepends it to PATH for the test.
// Dummy executables placed there take precedence over real CLIs.
func TempBin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// EmptyBin creates an empty temp dir and sets it as the ONLY PATH entry
// for the test. Use it for missing-binary tests: no real CLI can leak
// through (unlike TempBin, which prepends and keeps the real PATH).
func EmptyBin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	return dir
}

// InstallDummy creates an executable dummy `name` in a fresh temp bin dir
// (prepended to PATH) and returns its arg-log path. Every invocation appends
// one `<arg>` line per argv to the log, then runs body — a shell fragment
// whose exit status becomes the dummy's. Use LogLines/LogText to assert
// the received args (AGENTS.md rule: assert behavior, not source text).
func InstallDummy(t *testing.T, name, body string) (logPath string) {
	t.Helper()
	dir := TempBin(t)
	logPath = filepath.Join(dir, name+".args.log")
	script := "#!/bin/sh\n" +
		"printf '<%s>\\n' \"$@\" >> " + shellQuote(logPath) + "\n" +
		body + "\n"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("InstallDummy %s: %v", name, err)
	}
	return logPath
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// ClearLog truncates the arg log.
func ClearLog(t *testing.T, logPath string) {
	t.Helper()
	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		t.Fatalf("ClearLog: %v", err)
	}
}

// LogText returns the raw arg log (empty when the dummy never ran).
func LogText(t *testing.T, logPath string) string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatalf("LogText: %v", err)
	}
	return string(b)
}

// LogLines returns the arg log split into lines (no trailing empty entry).
func LogLines(t *testing.T, logPath string) []string {
	t.Helper()
	text := strings.TrimSuffix(LogText(t, logPath), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// IssueComment records one FakeGhClient.IssueComment call.
type IssueComment struct {
	Number int
	Body   string
}

// FakeGhClient is an in-memory ports.GhClient for core-logic unit tests.
type FakeGhClient struct {
	mu sync.Mutex

	Summaries []ports.IssueSummary
	Issues    map[int]ports.Issue
	ListErr   error
	ViewErr   error

	// Checks is returned by every PrChecks call; ChecksSeq (when non-empty)
	// returns ChecksSeq[min(call,last)] to model pending→pass transitions.
	Checks    []ports.PRCheck
	ChecksSeq [][]ports.PRCheck
	ChecksErr error

	PR    ports.PRInfo
	PRErr error

	// PrBodies feeds PrBody: pr number → body.
	PrBodies    map[int]string
	PrBodyErr   error
	PrBodyCalls []int

	// PrDiffs feeds PrDiff: pr number → diff string.
	PrDiffs     map[int]string
	PrDiffErr   error
	PrDiffCalls []int

	// PRLabels feeds PrLabels (independent review gate, issue #246);
	// PRLabelsErr fails every call.
	PRLabels     []string
	PRLabelsErr  error
	PRLabelCalls []int
	// PRHeadSHA feeds PrHeadSHA (review gate head binding, issue #249);
	// PRHeadSHAErr fails every call.
	PRHeadSHA      string
	PRHeadSHAErr   error
	PRHeadSHACalls []int
	// PRMergeCommit feeds PrMergeCommit (post-merge smoke, issue #275);
	// PRMergeCommitErr fails every call.
	PRMergeCommit    string
	PRMergeCommitErr error
	// PRThread feeds PrComments (the PR's existing comments); PRThreadErr
	// fails every call.
	PRThread      []ports.Comment
	PRThreadErr   error
	PRThreadCalls []int
	// PRComments records PrComment calls; PRCommentErr fails every call.
	PRComments   []IssueComment
	PRCommentErr error

	MergeErr error

	// AutoMergeAllowed gates policy auto (repo setting).
	AutoMergeAllowed bool
	AutoMergeErr     error
	AutoMergeRepos   []string // repo slugs asked

	CloseErr   error
	CommentErr error

	AuthErr      error
	ApiUserLogin string
	ApiUserErr   error
	LatestTag    string
	LatestErr    error
	BrowseErr    error

	// CallOrder records the order of calls whose sequencing matters
	// (review head binding, issue #249).
	CallOrder []string

	ListCalls   int
	ViewCalls   []int
	ChecksCalls int
	PRCalls     []int
	MergeCalls  []int
	// MergeHeads parallels MergeCalls with each --match-head-commit value
	// (issue #250).
	MergeHeads []string
	// PRCreates records PrCreate calls; NextPR is the returned number.
	PRCreates      []PrCreateCall
	PRCreateErr    error
	NextPR         int
	AutoMergeCalls []int
	PRAutoMergeErr error
	Closed         []int
	Browsed        []int
	Comments       []IssueComment

	// Labeled feeds ListByLabel: label → summaries.
	Labeled        map[string][]ports.IssueSummary
	LabelListErr   error
	LabelListCalls []string
	LabelErr       error

	// SubIssueLists feeds SubIssues: parent issue → ordered children
	// (issue #207). SubIssuesErr fails every call.
	SubIssueLists  map[int]ports.SubIssueList
	SubIssuesErr   error
	SubIssuesCalls []int

	// Merged feeds ListMergedSince.
	Merged        []ports.MergedIssue
	MergedErr     error
	MergedSince   []time.Time
	MergedCalls   int
	AddedLabels   []LabelCall
	RemovedLabels []LabelCall

	EditBodyErr  error
	EditedBodies []BodyEdit

	// Files is returned by every PrFiles call (guardrail input).
	Files      []string
	FilesErr   error
	FilesCalls []int

	// PRByBranch feeds PrNumberForBranch: branch → open PR number
	// (issue #230; missing entry means no open PR).
	PRByBranch      map[string]int
	PRByBranchErr   error
	PRByBranchCalls []string

	// DefaultBranch feeds RepoDefaultBranch ("" means "main").
	DefaultBranch    string
	DefaultBranchErr error
	// Protection feeds BranchProtection; ProtectionCalls records "repo@branch".
	Protection      ports.BranchProtection
	ProtectionErr   error
	ProtectionCalls []string

	// RepoLabelNames feeds RepoLabels (issue #172); RepoLabelsCalls records
	// the requested repo slugs.
	RepoLabelNames    []string
	RepoLabelNamesErr error
	RepoLabelsCalls   []string

	// CreatedLabels records RepoCreateLabel calls (issue #174);
	// CreateLabelErr fails every creation.
	CreatedLabels  []ports.LabelDefinition
	CreateLabelErr error

	// Spec AI (issue #94). Created issues are numbered from NextNumber
	// (default 101) upward; CreateErr fails every IssueCreate.
	NextNumber    int
	CreateErr     error
	Created       []CreateCall
	CommentsByNo  map[int][]ports.Comment
	CommentsErr   error
	CommentsCalls []int
	EditErr       error
	Edits         []EditCall
}

// CreateCall records one IssueCreate invocation.
type CreateCall struct {
	Title  string
	Body   string
	Labels []string
}

// PrCreateCall records one PrCreate invocation.
type PrCreateCall struct {
	Head  string
	Base  string
	Title string
	Body  string
}

// EditCall records one IssueEdit invocation.
type EditCall struct {
	Number int
	Title  string
	Body   string
}

// WithLock runs fn while holding f's internal mutex so concurrent tests can
// safely inspect or mutate canned state alongside running dispatchers.
func (f *FakeGhClient) WithLock(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// IssueCreate records the call and returns a sequential number/URL
// (or CreateErr).
func (f *FakeGhClient) IssueCreate(ctx context.Context, title, body string, labels []string) (ports.IssueRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Created = append(f.Created, CreateCall{Title: title, Body: body, Labels: append([]string(nil), labels...)})
	if f.CreateErr != nil {
		return ports.IssueRef{}, f.CreateErr
	}
	if f.NextNumber <= 0 {
		f.NextNumber = 101
	}
	n := f.NextNumber
	f.NextNumber++
	return ports.IssueRef{Number: n, URL: fmt.Sprintf("https://github.com/o/r/issues/%d", n)}, nil
}

// IssueComments returns CommentsByNo[number] (or CommentsErr) and records the call.
func (f *FakeGhClient) IssueComments(ctx context.Context, number int) ([]ports.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.CommentsCalls = append(f.CommentsCalls, number)
	if f.CommentsErr != nil {
		return nil, f.CommentsErr
	}
	return slices.Clone(f.CommentsByNo[number]), nil
}

// IssueEdit records the call (or returns EditErr).
func (f *FakeGhClient) IssueEdit(ctx context.Context, number int, title, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Edits = append(f.Edits, EditCall{Number: number, Title: title, Body: body})
	return f.EditErr
}

// BodyEdit records one IssueEditBody invocation.
type BodyEdit struct {
	Number int
	Body   string
}

// IssueEditBody records the call (or returns EditBodyErr).
func (f *FakeGhClient) IssueEditBody(ctx context.Context, number int, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.EditedBodies = append(f.EditedBodies, BodyEdit{Number: number, Body: body})
	return f.EditBodyErr
}

// LabelCall records one IssueAddLabel / IssueRemoveLabel invocation.
type LabelCall struct {
	Number int
	Label  string
}

var _ ports.GhClient = (*FakeGhClient)(nil)

// ListByLabel returns Labeled[label] (or LabelListErr) and records the call.
func (f *FakeGhClient) ListByLabel(ctx context.Context, label string) ([]ports.IssueSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LabelListCalls = append(f.LabelListCalls, label)
	if f.LabelListErr != nil {
		return nil, f.LabelListErr
	}
	return slices.Clone(f.Labeled[label]), nil
}

// SubIssues returns SubIssueLists[number] (or SubIssuesErr) and records the call.
func (f *FakeGhClient) SubIssues(ctx context.Context, number int) (ports.SubIssueList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.SubIssuesCalls = append(f.SubIssuesCalls, number)
	if f.SubIssuesErr != nil {
		return ports.SubIssueList{}, f.SubIssuesErr
	}
	return f.SubIssueLists[number], nil
}

// ListMergedSince returns Merged (or MergedErr) and records the call.
func (f *FakeGhClient) ListMergedSince(ctx context.Context, since time.Time) ([]ports.MergedIssue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.MergedCalls++
	f.MergedSince = append(f.MergedSince, since)
	if f.MergedErr != nil {
		return nil, f.MergedErr
	}
	return slices.Clone(f.Merged), nil
}

// IssueAddLabel records the call (or returns LabelErr).
func (f *FakeGhClient) IssueAddLabel(ctx context.Context, number int, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.AddedLabels = append(f.AddedLabels, LabelCall{Number: number, Label: label})
	return f.LabelErr
}

// IssueRemoveLabel records the call (or returns LabelErr).
func (f *FakeGhClient) IssueRemoveLabel(ctx context.Context, number int, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.RemovedLabels = append(f.RemovedLabels, LabelCall{Number: number, Label: label})
	return f.LabelErr
}

// PrFiles returns Files (or FilesErr) and records the call.
func (f *FakeGhClient) PrFiles(ctx context.Context, pr int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.FilesCalls = append(f.FilesCalls, pr)
	if f.FilesErr != nil {
		return nil, f.FilesErr
	}
	return slices.Clone(f.Files), nil
}

// PrNumberForBranch returns PRByBranch[branch] (0 = no open PR) or
// PRByBranchErr and records the lookup.
func (f *FakeGhClient) PrNumberForBranch(ctx context.Context, branch string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PRByBranchCalls = append(f.PRByBranchCalls, branch)
	if f.PRByBranchErr != nil {
		return 0, f.PRByBranchErr
	}
	return f.PRByBranch[branch], nil
}

// RepoDefaultBranch returns DefaultBranch ("main" when empty) or DefaultBranchErr.
func (f *FakeGhClient) RepoDefaultBranch(ctx context.Context, repo string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DefaultBranchErr != nil {
		return "", f.DefaultBranchErr
	}
	if f.DefaultBranch == "" {
		return "main", nil
	}
	return f.DefaultBranch, nil
}

// RepoLabels returns RepoLabelNames (or RepoLabelNamesErr) and records the call.
func (f *FakeGhClient) RepoLabels(ctx context.Context, repo string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.RepoLabelsCalls = append(f.RepoLabelsCalls, repo)
	if f.RepoLabelNamesErr != nil {
		return nil, f.RepoLabelNamesErr
	}
	return slices.Clone(f.RepoLabelNames), nil
}

// RepoCreateLabel records the call (or returns CreateLabelErr).
func (f *FakeGhClient) RepoCreateLabel(ctx context.Context, repo string, label ports.LabelDefinition) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.CreatedLabels = append(f.CreatedLabels, label)
	return f.CreateLabelErr
}

// BranchProtection returns Protection (or ProtectionErr) and records the call.
func (f *FakeGhClient) BranchProtection(ctx context.Context, repo, branch string) (ports.BranchProtection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ProtectionCalls = append(f.ProtectionCalls, repo+"@"+branch)
	if f.ProtectionErr != nil {
		return ports.BranchProtection{}, f.ProtectionErr
	}
	return f.Protection, nil
}

// ListOpen returns Summaries (or ListErr) and records the call.
func (f *FakeGhClient) ListOpen(ctx context.Context) ([]ports.IssueSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ListCalls++
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	return slices.Clone(f.Summaries), nil
}

// View returns Issues[number] (or ViewErr / unknown-number error)
// and records the call.
func (f *FakeGhClient) View(ctx context.Context, number int) (ports.Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ViewCalls = append(f.ViewCalls, number)
	if f.ViewErr != nil {
		return ports.Issue{}, f.ViewErr
	}
	iss, ok := f.Issues[number]
	if !ok {
		return ports.Issue{}, fmt.Errorf("fake gh: issue #%d not found", number)
	}
	return iss, nil
}

// PrChecks returns the sequenced or static checks and records the call.
func (f *FakeGhClient) PrChecks(ctx context.Context, pr int) ([]ports.PRCheck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := f.ChecksCalls
	f.ChecksCalls++
	if f.ChecksErr != nil {
		return nil, f.ChecksErr
	}
	if len(f.ChecksSeq) > 0 {
		if call >= len(f.ChecksSeq) {
			call = len(f.ChecksSeq) - 1
		}
		return slices.Clone(f.ChecksSeq[call]), nil
	}
	return slices.Clone(f.Checks), nil
}

// PrInfo returns the canned PR and records the call.
func (f *FakeGhClient) PrInfo(ctx context.Context, pr int) (ports.PRInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PRCalls = append(f.PRCalls, pr)
	if f.PRErr != nil {
		return ports.PRInfo{}, f.PRErr
	}
	return f.PR, nil
}

// PrHeadBranch returns PR.HeadRefName.
func (f *FakeGhClient) PrHeadBranch(ctx context.Context, pr int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.PRErr != nil {
		return "", f.PRErr
	}
	if f.PR.Number == pr && f.PR.HeadRefName != "" {
		return f.PR.HeadRefName, nil
	}
	return f.PR.HeadRefName, nil
}

// PrBody returns PrBodies[pr] (or PrBodyErr / unknown-number error)
// and records the call.
func (f *FakeGhClient) PrBody(ctx context.Context, pr int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PrBodyCalls = append(f.PrBodyCalls, pr)
	if f.PrBodyErr != nil {
		return "", f.PrBodyErr
	}
	if body, ok := f.PrBodies[pr]; ok {
		return body, nil
	}
	return "", fmt.Errorf("fake gh: PR #%d not found", pr)
}

// PrDiff returns PrDiffs[pr] (or PrDiffErr / unknown-number error)
// and records the call.
func (f *FakeGhClient) PrDiff(ctx context.Context, pr int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PrDiffCalls = append(f.PrDiffCalls, pr)
	f.CallOrder = append(f.CallOrder, "PrDiff")
	if f.PrDiffErr != nil {
		return "", f.PrDiffErr
	}
	if diff, ok := f.PrDiffs[pr]; ok {
		return diff, nil
	}
	return "", fmt.Errorf("fake gh: PR #%d diff not found", pr)
}

// PrHeadSHA returns PRHeadSHA (or PRHeadSHAErr) and records the call.
func (f *FakeGhClient) PrHeadSHA(ctx context.Context, pr int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PRHeadSHACalls = append(f.PRHeadSHACalls, pr)
	f.CallOrder = append(f.CallOrder, "PrHeadSHA")
	if f.PRHeadSHAErr != nil {
		return "", f.PRHeadSHAErr
	}
	return f.PRHeadSHA, nil
}

// PrMergeCommit returns PRMergeCommit (or PRMergeCommitErr).
func (f *FakeGhClient) PrMergeCommit(ctx context.Context, pr int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.PRMergeCommitErr != nil {
		return "", f.PRMergeCommitErr
	}
	return f.PRMergeCommit, nil
}

// PrComments returns PRThread (or PRThreadErr) and records the call.
func (f *FakeGhClient) PrComments(ctx context.Context, pr int) ([]ports.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PRThreadCalls = append(f.PRThreadCalls, pr)
	if f.PRThreadErr != nil {
		return nil, f.PRThreadErr
	}
	return slices.Clone(f.PRThread), nil
}

// PrLabels returns PRLabels (or PRLabelsErr) and records the call.
func (f *FakeGhClient) PrLabels(ctx context.Context, pr int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PRLabelCalls = append(f.PRLabelCalls, pr)
	if f.PRLabelsErr != nil {
		return nil, f.PRLabelsErr
	}
	return slices.Clone(f.PRLabels), nil
}

// PrComment records the call (or returns PRCommentErr).
func (f *FakeGhClient) PrComment(ctx context.Context, pr int, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PRComments = append(f.PRComments, IssueComment{Number: pr, Body: body})
	return f.PRCommentErr
}

// PrMerge records the call (or returns MergeErr). MergeHeads records the
// --match-head-commit value for each merge (issue #250).
func (f *FakeGhClient) PrMerge(ctx context.Context, pr int, headSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.MergeCalls = append(f.MergeCalls, pr)
	f.MergeHeads = append(f.MergeHeads, headSHA)
	return f.MergeErr
}

// PrCreate records the call and returns NextPR (default 201).
func (f *FakeGhClient) PrCreate(ctx context.Context, head, base, title, body string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PRCreates = append(f.PRCreates, PrCreateCall{Head: head, Base: base, Title: title, Body: body})
	if f.PRCreateErr != nil {
		return 0, f.PRCreateErr
	}
	if f.NextPR <= 0 {
		f.NextPR = 201
	}
	return f.NextPR, nil
}

// PrAutoMerge records the call.
func (f *FakeGhClient) PrAutoMerge(ctx context.Context, pr int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.AutoMergeCalls = append(f.AutoMergeCalls, pr)
	return f.PRAutoMergeErr
}

// RepoAllowsAutoMerge returns the canned repo setting.
func (f *FakeGhClient) RepoAllowsAutoMerge(ctx context.Context, repo string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.AutoMergeRepos = append(f.AutoMergeRepos, repo)
	return f.AutoMergeAllowed, f.AutoMergeErr
}

// IssueClose records the call (or returns CloseErr).
func (f *FakeGhClient) IssueClose(ctx context.Context, number int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Closed = append(f.Closed, number)
	return f.CloseErr
}

// IssueComment records the call (or returns CommentErr).
func (f *FakeGhClient) IssueComment(ctx context.Context, number int, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Comments = append(f.Comments, IssueComment{Number: number, Body: body})
	return f.CommentErr
}

// AuthStatus returns AuthErr (nil = authenticated).
func (f *FakeGhClient) AuthStatus(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.AuthErr
}

// ApiUser returns the canned login (or ApiUserErr).
func (f *FakeGhClient) ApiUser(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ApiUserLogin, f.ApiUserErr
}

// LatestReleaseTag returns the canned tag (or LatestErr).
func (f *FakeGhClient) LatestReleaseTag(ctx context.Context, repo string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.LatestTag, f.LatestErr
}

// BrowseIssue records the call (or returns BrowseErr).
func (f *FakeGhClient) BrowseIssue(ctx context.Context, number int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Browsed = append(f.Browsed, number)
	return f.BrowseErr
}

// LaunchCall records one FakeAgentLauncher.Launch invocation.
type LaunchCall struct {
	Agent  string
	Prompt string
}

// FakeAgentLauncher is an in-memory ports.AgentLauncher.
type FakeAgentLauncher struct {
	LaunchErr error

	Launches []LaunchCall
}

var _ ports.AgentLauncher = (*FakeAgentLauncher)(nil)

// Launch records the call (or returns LaunchErr).
func (f *FakeAgentLauncher) Launch(ctx context.Context, agent string, prompt string) error {
	f.Launches = append(f.Launches, LaunchCall{Agent: agent, Prompt: prompt})
	return f.LaunchErr
}

// CheckGolden compares got against the golden file at goldenPath.
// With UPDATE_GOLDEN=1 it (re)writes the file — including missing parents —
// and returns nil. Without it, a missing file or any byte difference is
// an error (missing files hint at UPDATE_GOLDEN=1).
func CheckGolden(goldenPath string, got []byte) error {
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if dir := filepath.Dir(goldenPath); dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("golden %s: mkdir: %w", goldenPath, err)
			}
		}
		if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
			return fmt.Errorf("golden %s: update: %w", goldenPath, err)
		}
		return nil
	}
	want, err := os.ReadFile(goldenPath)
	if os.IsNotExist(err) {
		return fmt.Errorf("golden %s: file missing; run with UPDATE_GOLDEN=1 to create it", goldenPath)
	}
	if err != nil {
		return fmt.Errorf("golden %s: read: %w", goldenPath, err)
	}
	if string(want) != string(got) {
		return fmt.Errorf("golden mismatch %s: want %d bytes, got %d bytes; diff (-want +got):\n%s",
			goldenPath, len(want), len(got), lineDiff(string(want), string(got)))
	}
	return nil
}

// AssertGolden fails the test when CheckGolden reports a difference.
func AssertGolden(t *testing.T, goldenPath string, got []byte) {
	t.Helper()
	if err := CheckGolden(goldenPath, got); err != nil {
		t.Fatal(err)
	}
}

// AssertGoldenString is AssertGolden for string content.
func AssertGoldenString(t *testing.T, goldenPath, got string) {
	t.Helper()
	AssertGolden(t, goldenPath, []byte(got))
}

func lineDiff(want, got string) string {
	wLines := strings.Split(want, "\n")
	gLines := strings.Split(got, "\n")
	var sb strings.Builder
	n := len(wLines)
	if len(gLines) > n {
		n = len(gLines)
	}
	if n > 20 {
		n = 20 // keep failure output readable; byte counts already pinpoint size
	}
	for i := 0; i < n; i++ {
		var w, g string
		if i < len(wLines) {
			w = wLines[i]
		}
		if i < len(gLines) {
			g = gLines[i]
		}
		mark := " "
		if w != g {
			mark = "!"
		}
		fmt.Fprintf(&sb, "%s L%d want=%q got=%q\n", mark, i+1, w, g)
	}
	return sb.String()
}
