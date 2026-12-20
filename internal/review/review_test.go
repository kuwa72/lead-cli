package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

type fakeAgent struct {
	out        []byte
	err        error
	calls      int
	dir        string
	argv       []string
	logPath    string
	prompt     string
	promptPath string
}

func (a *fakeAgent) Run(_ context.Context, dir string, argv []string, logPath string) ([]byte, error) {
	a.calls++
	a.dir, a.argv, a.logPath = dir, argv, logPath
	if len(argv) > 0 {
		last := argv[len(argv)-1]
		if i := strings.LastIndex(last, "file: "); i >= 0 {
			a.promptPath = strings.TrimSpace(last[i+len("file: "):])
			if b, err := os.ReadFile(a.promptPath); err == nil {
				a.prompt = string(b)
			}
		}
	}
	return a.out, a.err
}

// scenarioAgent answers the reviewer on the first call and generates a
// throwaway test runner on the second (issue #277).
type scenarioAgent struct {
	call   int
	review []byte
	runner string
	genErr error
}

func (a *scenarioAgent) Run(_ context.Context, dir string, argv []string, logPath string) ([]byte, error) {
	a.call++
	if a.call == 1 {
		return a.review, nil
	}
	if a.genErr != nil {
		return nil, a.genErr
	}
	if len(argv) == 0 {
		return nil, errors.New("no argv")
	}
	last := argv[len(argv)-1]
	i := strings.Index(last, "file: ")
	if i < 0 {
		return nil, errors.New("no prompt")
	}
	b, err := os.ReadFile(strings.TrimSpace(last[i+len("file: "):]))
	if err != nil {
		return nil, err
	}
	out := ""
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "- 出力先: "); ok {
			out = strings.TrimSpace(v)
			break
		}
	}
	if out == "" {
		return nil, errors.New("no output dir in prompt")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(out, "run.sh"), []byte(a.runner), 0o755); err != nil {
		return nil, err
	}
	return nil, nil
}

type fakeGit struct {
	head    string
	main    string
	headErr error
	addErr  error
	ensured []string
	added   []string
	removed []string
}

func (g *fakeGit) HeadSHA(string) (string, error) { return g.head, g.headErr }
func (g *fakeGit) MainWorktree(string) (string, error) {
	return g.main, nil
}
func (g *fakeGit) EnsureCommit(_, sha string) error {
	g.ensured = append(g.ensured, sha)
	return nil
}
func (g *fakeGit) WorktreeAddDetached(_, path, commit string) error {
	g.added = append(g.added, path+"@"+commit)
	return g.addErr
}
func (g *fakeGit) WorktreeRemove(_, path string, _ bool) error {
	g.removed = append(g.removed, path)
	return nil
}

const testSHA = "0123456789abcdef0123456789abcdef01234567"

func reviewGh() *testutil.FakeGhClient {
	return &testutil.FakeGhClient{
		PrBodies:       map[int]string{7: "Closes #246"},
		PrDiffs:        map[int]string{7: "diff --git a/x b/x\n+new"},
		Checks:         []ports.PRCheck{{Name: "test", Bucket: "pass", State: "SUCCESS"}},
		PRHeadSHA:      testSHA,
		RepoLabelNames: []string{state.ReviewPassLabel, state.ReviewNeedsWorkLabel},
		Issues: map[int]ports.Issue{246: {
			Number: 246, Title: "feat(review): gate", Body: "## 受入条件\n- review:pass",
		}},
	}
}

func newRunner(t *testing.T, gh ports.GhClient, a AgentRunner) *Runner {
	t.Helper()
	dir := t.TempDir()
	return &Runner{
		Gh: gh, Agent: a,
		Git:  &fakeGit{head: testSHA, main: dir},
		Opts: Options{PR: 7, Agent: "claude", LogDir: dir, WorkDir: dir, Repository: "o/r", RepoSlug: "o/r"},
	}
}

func TestReview_PassLabelsPRAndPostsComment(t *testing.T) {
	gh := reviewGh()
	agent := &fakeAgent{out: []byte("## 所見\n受入条件は満たしている\nVERDICT: pass")}
	r := newRunner(t, gh, agent)

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if !res.Passed || res.Verdict != VerdictPass {
		t.Fatalf("Result = %+v, want pass", res)
	}
	if res.Issue != 246 {
		t.Errorf("issue = %d, want 246 derived from the PR body", res.Issue)
	}
	if len(gh.PRComments) != 1 || gh.PRComments[0].Number != 7 {
		t.Fatalf("PR comments = %+v, want one on PR 7", gh.PRComments)
	}
	if !strings.Contains(gh.PRComments[0].Body, "受入条件は満たしている") {
		t.Errorf("comment does not carry the review body:\n%s", gh.PRComments[0].Body)
	}
	if want := MarkerLine(testSHA, "pass", "0/0"); !strings.Contains(gh.PRComments[0].Body, want) {
		t.Errorf("comment missing the machine-readable marker %q:\n%s", want, gh.PRComments[0].Body)
	}
	if res.HeadSHA != testSHA {
		t.Errorf("HeadSHA = %q, want the reviewed head %q", res.HeadSHA, testSHA)
	}
	if want := []testutil.LabelCall{{Number: 7, Label: state.ReviewPassLabel}}; !reflect.DeepEqual(gh.AddedLabels, want) {
		t.Errorf("added labels = %+v, want %+v", gh.AddedLabels, want)
	}
	if agent.calls != 1 || len(agent.argv) == 0 || agent.argv[0] != "claude" {
		t.Errorf("agent calls = %d argv = %v, want one claude run", agent.calls, agent.argv)
	}
	if agent.dir != r.Opts.WorkDir {
		t.Errorf("agent dir = %q, want %q", agent.dir, r.Opts.WorkDir)
	}
}

// The head must be captured before the diff: a push between the two calls
// would otherwise let the marker claim a commit the reviewer never saw
// (issue #249).
func TestReview_BindsHeadBeforeReadingDiff(t *testing.T) {
	gh := reviewGh()
	r := newRunner(t, gh, &fakeAgent{out: []byte("VERDICT: pass")})

	if _, err := r.Review(context.Background()); err != nil {
		t.Fatalf("Review: %v", err)
	}
	headIdx, diffIdx := -1, -1
	for i, call := range gh.CallOrder {
		switch call {
		case "PrHeadSHA":
			headIdx = i
		case "PrDiff":
			diffIdx = i
		}
	}
	if headIdx < 0 || diffIdx < 0 || headIdx > diffIdx {
		t.Fatalf("CallOrder = %v; want PrHeadSHA before PrDiff", gh.CallOrder)
	}
}

// issue #250: when the cwd is not the PR head, the reviewer runs in a
// temporary worktree under <repo>/.worktrees and the worktree is removed.
func TestReview_RunsInPRHeadWorktreeWhenCwdDiffers(t *testing.T) {
	gh := reviewGh()
	agent := &fakeAgent{out: []byte("VERDICT: pass")}
	mainRoot := t.TempDir()
	g := &fakeGit{head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", main: mainRoot}
	r := &Runner{
		Gh: gh, Agent: agent, Git: g,
		Opts: Options{PR: 7, Agent: "claude", LogDir: t.TempDir(), WorkDir: "/elsewhere", Repository: "o/r", RepoSlug: "o/r"},
	}

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	wantDir := filepath.Join(mainRoot, ".worktrees", "review-pr7")
	if agent.dir != wantDir {
		t.Errorf("agent dir = %q, want the PR-head worktree %q", agent.dir, wantDir)
	}
	if want := []string{wantDir + "@" + testSHA}; !reflect.DeepEqual(g.added, want) {
		t.Errorf("added worktrees = %v, want %v", g.added, want)
	}
	if want := []string{testSHA}; !reflect.DeepEqual(g.ensured, want) {
		t.Errorf("ensured commits = %v, want %v", g.ensured, want)
	}
	if want := []string{wantDir, wantDir}; !reflect.DeepEqual(g.removed, want) {
		t.Errorf("removed worktrees = %v, want the stale-cleanup and post-review removals %v", g.removed, want)
	}
	if res.HeadSHA != testSHA {
		t.Errorf("HeadSHA = %q, want %q", res.HeadSHA, testSHA)
	}
}

// issue #250: a cwd already at the PR head is reused as-is.
func TestReview_ReusesCwdWhenHeadMatches(t *testing.T) {
	gh := reviewGh()
	agent := &fakeAgent{out: []byte("VERDICT: pass")}
	g := &fakeGit{head: testSHA, main: t.TempDir()}
	dir := t.TempDir()
	r := &Runner{
		Gh: gh, Agent: agent, Git: g,
		Opts: Options{PR: 7, Agent: "claude", LogDir: dir, WorkDir: dir, Repository: "o/r", RepoSlug: "o/r"},
	}

	if _, err := r.Review(context.Background()); err != nil {
		t.Fatalf("Review: %v", err)
	}
	if agent.dir != dir {
		t.Errorf("agent dir = %q, want the existing cwd %q", agent.dir, dir)
	}
	if len(g.added) != 0 || len(g.removed) != 0 {
		t.Errorf("worktrees added = %v removed = %v, want no worktree churn", g.added, g.removed)
	}
}

func TestReview_WorktreeFailureStopsBeforeAgent(t *testing.T) {
	gh := reviewGh()
	agent := &fakeAgent{out: []byte("VERDICT: pass")}
	g := &fakeGit{head: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", main: t.TempDir(), addErr: errors.New("add boom")}
	r := &Runner{
		Gh: gh, Agent: agent, Git: g,
		Opts: Options{PR: 7, Agent: "claude", LogDir: t.TempDir(), WorkDir: "/elsewhere", Repository: "o/r", RepoSlug: "o/r"},
	}

	if _, err := r.Review(context.Background()); err == nil || !strings.Contains(err.Error(), "add boom") {
		t.Fatalf("err = %v, want the worktree failure", err)
	}
	if agent.calls != 0 {
		t.Errorf("agent calls = %d, want none when the worktree cannot be created", agent.calls)
	}
	if len(gh.PRComments) != 0 || len(gh.AddedLabels) != 0 {
		t.Errorf("comments = %+v labels = %+v, want no publication", gh.PRComments, gh.AddedLabels)
	}
}

// issue #250: the prompt goes through a temporary file, so a diff larger
// than Linux's MAX_ARG_STRLEN (128 KiB) still starts the agent.
func TestReview_PromptPassedViaFileForLargeDiff(t *testing.T) {
	gh := reviewGh()
	big := "diff --git a/big b/big\n+" + strings.Repeat("x", 200*1024) + "\n"
	gh.PrDiffs[7] = big
	agent := &fakeAgent{out: []byte("VERDICT: pass")}
	r := newRunner(t, gh, agent)

	if _, err := r.Review(context.Background()); err != nil {
		t.Fatalf("Review with a 200 KiB diff: %v", err)
	}
	if !strings.Contains(agent.prompt, "diff --git a/big b/big") {
		t.Errorf("prompt file missing the diff header")
	}
	if len(agent.prompt) < 128*1024 {
		t.Errorf("prompt file is %d bytes, want the full diff", len(agent.prompt))
	}
	for _, arg := range agent.argv {
		if len(arg) > 128*1024 {
			t.Errorf("argv contains a %d-byte argument; the prompt must not be in argv", len(arg))
		}
	}
	if _, err := os.Stat(agent.promptPath); !os.IsNotExist(err) {
		t.Errorf("prompt file %q was not removed after the review", agent.promptPath)
	}
}

// issue #250: a repository without the verdict labels gets them created
// before the label is applied.
func TestReview_CreatesMissingVerdictLabel(t *testing.T) {
	gh := reviewGh()
	gh.RepoLabelNames = []string{"needs-review"}
	r := newRunner(t, gh, &fakeAgent{out: []byte("VERDICT: pass")})

	if _, err := r.Review(context.Background()); err != nil {
		t.Fatalf("Review: %v", err)
	}
	want := []ports.LabelDefinition{{Name: state.ReviewPassLabel, Color: "0E8A16", Description: "Independent review passed"}}
	if !reflect.DeepEqual(gh.CreatedLabels, want) {
		t.Errorf("created labels = %+v, want %+v", gh.CreatedLabels, want)
	}
	if want := []testutil.LabelCall{{Number: 7, Label: state.ReviewPassLabel}}; !reflect.DeepEqual(gh.AddedLabels, want) {
		t.Errorf("added labels = %+v, want %+v", gh.AddedLabels, want)
	}
}

func TestReview_ExistingVerdictLabelIsNotRecreated(t *testing.T) {
	gh := reviewGh()
	r := newRunner(t, gh, &fakeAgent{out: []byte("VERDICT: pass")})

	if _, err := r.Review(context.Background()); err != nil {
		t.Fatalf("Review: %v", err)
	}
	if len(gh.CreatedLabels) != 0 {
		t.Errorf("created labels = %+v, want none when the label already exists", gh.CreatedLabels)
	}
}

// issue #250: label creation failure must stop before the PR comment so a
// comment never claims a verdict that was not labelled.
func TestReview_LabelCreationFailureStopsBeforeComment(t *testing.T) {
	gh := reviewGh()
	gh.RepoLabelNames = nil
	gh.CreateLabelErr = errors.New("create boom")
	r := newRunner(t, gh, &fakeAgent{out: []byte("VERDICT: pass")})

	_, err := r.Review(context.Background())
	if err == nil || !strings.Contains(err.Error(), "create boom") {
		t.Fatalf("err = %v, want the label creation failure", err)
	}
	if len(gh.PRComments) != 0 {
		t.Errorf("PR comments = %+v, want none before the label exists", gh.PRComments)
	}
	if len(gh.AddedLabels) != 0 {
		t.Errorf("added labels = %+v, want none", gh.AddedLabels)
	}
}

func TestReview_NeedsWorkLabelsAndPostsComment(t *testing.T) {
	gh := reviewGh()
	agent := &fakeAgent{out: []byte("## 所見\n- テストが実装の写経\nVERDICT: needs-work")}
	r := newRunner(t, gh, agent)

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review needs-work returned an error (the CLI turns it into exit 1): %v", err)
	}
	if res.Passed || res.Verdict != VerdictNeedsWork {
		t.Fatalf("Result = %+v, want needs-work", res)
	}
	if len(gh.PRComments) != 1 || !strings.Contains(gh.PRComments[0].Body, "写経") {
		t.Fatalf("PR comments = %+v, want the findings", gh.PRComments)
	}
	if want := []testutil.LabelCall{{Number: 7, Label: state.ReviewNeedsWorkLabel}}; !reflect.DeepEqual(gh.AddedLabels, want) {
		t.Errorf("added labels = %+v, want %+v", gh.AddedLabels, want)
	}
}

// Rerunning a review must drop the stale opposite label: a pass followed by
// needs-work would otherwise keep review:pass and let finish merge.
func TestReview_SwapsStaleVerdictLabel(t *testing.T) {
	gh := reviewGh()
	gh.PRLabels = []string{state.ReviewPassLabel}
	agent := &fakeAgent{out: []byte("VERDICT: needs-work")}
	r := newRunner(t, gh, agent)

	if _, err := r.Review(context.Background()); err != nil {
		t.Fatalf("Review: %v", err)
	}
	if want := []testutil.LabelCall{{Number: 7, Label: state.ReviewPassLabel}}; !reflect.DeepEqual(gh.RemovedLabels, want) {
		t.Errorf("removed labels = %+v, want stale review:pass removed", gh.RemovedLabels)
	}
	if want := []testutil.LabelCall{{Number: 7, Label: state.ReviewNeedsWorkLabel}}; !reflect.DeepEqual(gh.AddedLabels, want) {
		t.Errorf("added labels = %+v, want %+v", gh.AddedLabels, want)
	}
}

// A missing or ambiguous verdict line must never pass.
func TestReview_InvalidVerdictFailsClosed(t *testing.T) {
	for _, out := range []string{"looks good to me", "VERDICT: LGTM", "VERDICT: pass\n```", ""} {
		gh := reviewGh()
		agent := &fakeAgent{out: []byte(out)}
		r := newRunner(t, gh, agent)

		res, err := r.Review(context.Background())
		if err == nil || !errors.Is(err, ErrInvalidVerdict) {
			t.Fatalf("output %q: err = %v, want ErrInvalidVerdict", out, err)
		}
		if res.Passed {
			t.Errorf("output %q: Passed = true, want fail", out)
		}
		for _, call := range gh.AddedLabels {
			if call.Label == state.ReviewPassLabel {
				t.Errorf("output %q: review:pass added on an invalid verdict", out)
			}
		}
	}
}

func TestReview_AgentFailureIsAnError(t *testing.T) {
	gh := reviewGh()
	agent := &fakeAgent{err: errors.New("agent boom")}
	r := newRunner(t, gh, agent)

	res, err := r.Review(context.Background())
	if err == nil || !strings.Contains(err.Error(), "agent boom") {
		t.Fatalf("err = %v, want the agent failure surfaced", err)
	}
	if res.Passed {
		t.Error("agent failure must not pass")
	}
	if len(gh.AddedLabels) != 0 || len(gh.PRComments) != 0 {
		t.Errorf("labels = %+v comments = %+v, want no verdict published on agent failure", gh.AddedLabels, gh.PRComments)
	}
}

func TestReview_DerivesIssueFromBranchWhenBodyHasNoCloser(t *testing.T) {
	gh := reviewGh()
	gh.PrBodies[7] = "no issue reference"
	gh.PR.HeadRefName = "issue/246-feat-review"
	r := newRunner(t, gh, &fakeAgent{out: []byte("VERDICT: pass")})

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if res.Issue != 246 {
		t.Errorf("issue = %d, want 246 from the branch", res.Issue)
	}
}

func TestReview_UnknownIssueFails(t *testing.T) {
	gh := reviewGh()
	gh.PrBodies[7] = "no issue reference"
	gh.PR.HeadRefName = "topic/foo"
	r := newRunner(t, gh, &fakeAgent{out: []byte("VERDICT: pass")})

	if _, err := r.Review(context.Background()); err == nil || !strings.Contains(err.Error(), "--issue") {
		t.Fatalf("err = %v, want guidance to pass --issue", err)
	}
}

func TestParseVerdict_OnlyLooksAtTheLastLine(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{"pass", "findings\nVERDICT: pass", VerdictPass, true},
		{"needs-work", "findings\nVERDICT: needs-work", VerdictNeedsWork, true},
		{"trailing blanks", "findings\nVERDICT: pass\n\n \n", VerdictPass, true},
		{"crlf", "findings\r\nVERDICT: needs-work\r\n", VerdictNeedsWork, true},
		{"earlier verdict ignored", "VERDICT: pass\nfindings\nVERDICT: needs-work", VerdictNeedsWork, true},
		{"prose after verdict", "VERDICT: pass\nthanks", "", false},
		{"no space", "VERDICT:pass", "", false},
		{"wrong case", "verdict: pass", "", false},
		{"fenced", "findings\n```\nVERDICT: pass\n```", "", false},
		{"empty", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseVerdict([]byte(tc.in))
			if got != tc.want || ok != tc.ok {
				t.Errorf("ParseVerdict(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// The marker is machine-readable and must round-trip the reviewed head.
// Since issue #250 only the first marker in the newest comment counts:
// a reviewer quoting a marker from the diff must not override the real
// verdict that CommentBody writes first.
func TestLatestMarker_TakesTheNewestOccurrence(t *testing.T) {
	older := testSHA
	newer := "fedcba9876543210fedcba9876543210fedcba98"
	cases := []struct {
		name     string
		comments []ports.Comment
		want     Marker
		ok       bool
	}{
		{"none", nil, Marker{}, false},
		{"plain comments only", []ports.Comment{{Body: "LGTM"}}, Marker{}, false},
		{"single", []ports.Comment{{Body: "<!-- lead-review sha=" + older + " verdict=pass -->"}},
			Marker{SHA: older, Verdict: VerdictPass}, true},
		{"newest comment wins", []ports.Comment{
			{Body: "<!-- lead-review sha=" + older + " verdict=pass -->"},
			{Body: "<!-- lead-review sha=" + newer + " verdict=needs-work -->"},
		}, Marker{SHA: newer, Verdict: VerdictNeedsWork}, true},
		{"first marker within a comment wins", []ports.Comment{
			{Body: "<!-- lead-review sha=" + older + " verdict=needs-work -->\n<!-- lead-review sha=" + newer + " verdict=pass -->"},
		}, Marker{SHA: older, Verdict: VerdictNeedsWork}, true},
		{"quoted marker cannot spoof", []ports.Comment{
			{Body: "<!-- lead-review sha=" + older + " verdict=needs-work -->\n\n" +
				"diff の引用:\n<!-- lead-review sha=" + older + " verdict=pass -->"},
		}, Marker{SHA: older, Verdict: VerdictNeedsWork}, true},
		{"malformed sha is ignored", []ports.Comment{{Body: "<!-- lead-review sha=abc verdict=pass -->"}}, Marker{}, false},
		{"unknown verdict still supersedes", []ports.Comment{{Body: "<!-- lead-review sha=" + older + " verdict=lgtm -->"}},
			Marker{SHA: older, Verdict: "lgtm"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := LatestMarker(tc.comments)
			if got != tc.want || ok != tc.ok {
				t.Errorf("LatestMarker = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// issue #250: markers posted by another gh user are ignored when the
// current login is known; comments without an author (older gh output)
// are still accepted.
func TestLatestMarkerFor_FiltersOtherAuthors(t *testing.T) {
	older := testSHA
	newer := "fedcba9876543210fedcba9876543210fedcba98"
	comments := []ports.Comment{
		{Author: "octocat", Body: "<!-- lead-review sha=" + older + " verdict=pass -->"},
		{Author: "mallory", Body: "<!-- lead-review sha=" + newer + " verdict=needs-work -->"},
	}
	if got, ok := LatestMarkerFor(comments, "octocat"); !ok || got.Verdict != VerdictPass || got.SHA != older {
		t.Errorf("LatestMarkerFor(octocat) = %+v, %v; want octocat's pass", got, ok)
	}
	if got, ok := LatestMarkerFor(comments, ""); !ok || got.SHA != newer {
		t.Errorf("LatestMarkerFor(no filter) = %+v, %v; want the newest comment", got, ok)
	}
	unknown := []ports.Comment{{Body: "<!-- lead-review sha=" + older + " verdict=pass -->"}}
	if got, ok := LatestMarkerFor(unknown, "octocat"); !ok || got.Verdict != VerdictPass {
		t.Errorf("LatestMarkerFor with an author-less comment = %+v, %v; want pass", got, ok)
	}
}

func TestBuildPrompt_CarriesInputsAndChecklist(t *testing.T) {
	prompt, err := BuildPrompt(PromptInput{
		Repository: "o/r",
		PR:         7,
		Issue:      ports.Issue{Number: 246, Title: "feat(review): gate", Body: "## 受入条件\n- review:pass"},
		PRBody:     "Closes #246",
		Diff:       "diff --git a/x b/x\n+new",
		Checks:     []ports.PRCheck{{Name: "test", Bucket: "pass", State: "SUCCESS"}},
	})
	if err != nil {
		t.Fatalf("BuildPrompt: %v", err)
	}
	for _, want := range []string{
		"o/r", "PR #7", "#246", "受入条件", "review:pass",
		"diff --git a/x b/x", "test: pass",
		"受入条件を実際に検証したか",
		"スコープ外の差分",
		"テストが実装の写経になっていないか",
		"エラーハンドリング",
		"秘密情報",
		"マイグレーションの後方互換",
		"新規依存の妥当性",
		"ついで",
		"根本原因と再発防止",
		"読み取り専用",
		"VERDICT: pass", "VERDICT: needs-work",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestParseScenarioScore(t *testing.T) {
	if p, tt, ok := ParseScenarioScore([]byte("SCENARIOS: 2/3\nVERDICT: pass\n")); !ok || p != 2 || tt != 3 {
		t.Fatalf("ParseScenarioScore = %d/%d,%v, want 2/3,true", p, tt, ok)
	}
	if _, _, ok := ParseScenarioScore([]byte("no score here")); ok {
		t.Fatal("ParseScenarioScore accepted a missing score")
	}
	if _, _, ok := ParseScenarioScore([]byte("SCENARIOS: 4/3")); ok {
		t.Fatal("ParseScenarioScore accepted passed > total")
	}
}

// issue #277: the generated scenario tests decide the verdict; a passing
// diff review cannot rescue a failing scenario.
func TestReview_ScenarioFailureNeedsWork(t *testing.T) {
	stateDir := t.TempDir()
	if err := scenario.Save(scenario.Path(stateDir, "o/r", 246), "## Steps\n1. works\n"); err != nil {
		t.Fatal(err)
	}
	gh := reviewGh()
	r := newRunner(t, gh, &scenarioAgent{
		review: []byte("## 所見\nno blocking findings\nVERDICT: pass"),
		runner: "#!/bin/sh\necho 'SCENARIO 1: fail'\n",
	})
	r.Opts.StateDir = stateDir

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if res.Passed || res.Verdict != VerdictNeedsWork {
		t.Fatalf("Result = %+v, want needs-work", res)
	}
	if res.ScenariosPassed != 0 || res.ScenariosTotal != 1 {
		t.Fatalf("scenarios = %d/%d, want 0/1", res.ScenariosPassed, res.ScenariosTotal)
	}
	if want := []testutil.LabelCall{{Number: 7, Label: state.ReviewNeedsWorkLabel}}; !reflect.DeepEqual(gh.AddedLabels, want) {
		t.Errorf("added labels = %+v, want %+v", gh.AddedLabels, want)
	}
	if !strings.Contains(gh.PRComments[0].Body, "SCENARIO 1: fail") {
		t.Errorf("comment lacks the per-step result:\n%s", gh.PRComments[0].Body)
	}
}

func TestReview_ScenarioPassKeepsPass(t *testing.T) {
	stateDir := t.TempDir()
	if err := scenario.Save(scenario.Path(stateDir, "o/r", 246), "## Steps\n1. works\n"); err != nil {
		t.Fatal(err)
	}
	gh := reviewGh()
	r := newRunner(t, gh, &scenarioAgent{
		review: []byte("VERDICT: pass"),
		runner: "#!/bin/sh\necho 'SCENARIO 1: pass'\n",
	})
	r.Opts.StateDir = stateDir

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if !res.Passed || res.ScenariosPassed != 1 || res.ScenariosTotal != 1 {
		t.Fatalf("Result = %+v, want pass with 1/1", res)
	}
	if !strings.Contains(gh.PRComments[0].Body, "SCENARIOS: 1/1") {
		t.Errorf("comment lacks the scenario score:\n%s", gh.PRComments[0].Body)
	}
}

// issue #278: a scenario harness failure must be recorded as an error score,
// never as 0/0 (which finish would treat as "no scenario").
func TestReview_ScenarioHarnessErrorWritesErrorScore(t *testing.T) {
	stateDir := t.TempDir()
	if err := scenario.Save(scenario.Path(stateDir, "o/r", 246), "## Steps\n1. works\n"); err != nil {
		t.Fatal(err)
	}
	gh := reviewGh()
	r := newRunner(t, gh, &scenarioAgent{
		review: []byte("VERDICT: pass"),
		genErr: errors.New("agent failed"),
	})
	r.Opts.StateDir = stateDir

	res, err := r.Review(context.Background())
	if err == nil {
		t.Fatal("Review succeeded despite the scenario harness failure")
	}
	if !res.ScenarioError {
		t.Fatalf("Result = %+v, want ScenarioError", res)
	}
	if !strings.Contains(gh.PRComments[0].Body, "SCENARIOS: error") ||
		!strings.Contains(gh.PRComments[0].Body, "scenarios=error") {
		t.Errorf("comment lacks the error marker:\n%s", gh.PRComments[0].Body)
	}
}

func TestAnalyzeDiff_StatsAndTamperingSignals(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/pkg/app.go b/pkg/app.go",
		"index 1111111..2222222 100644",
		"--- a/pkg/app.go",
		"+++ b/pkg/app.go",
		"@@ -1,3 +1,5 @@",
		" package pkg",
		"-func old() {}",
		"+func new1() {}",
		"+func new2() {}",
		"diff --git a/pkg/deleted_test.go b/pkg/deleted_test.go",
		"deleted file mode 100644",
		"index 1111111..0000000",
		"--- a/pkg/deleted_test.go",
		"+++ /dev/null",
		"@@ -1,3 +0,0 @@",
		"-package pkg",
		"-func TestDeletedFile(t *testing.T) {}",
		"diff --git a/pkg/app_test.go b/pkg/app_test.go",
		"index 1111111..2222222 100644",
		"--- a/pkg/app_test.go",
		"+++ b/pkg/app_test.go",
		"@@ -1,5 +1,6 @@",
		" package pkg",
		"-func TestRemoved(t *testing.T) {",
		"-	t.Fatal(\"boom\")",
		"-}",
		"+func TestSkipped(t *testing.T) {",
		"+	t.Skip(\"flaky\")",
		"+}",
		"diff --git a/ui/app.spec.ts b/ui/app.spec.ts",
		"index 1111111..2222222 100644",
		"--- a/ui/app.spec.ts",
		"+++ b/ui/app.spec.ts",
		"@@ -1,2 +1,3 @@",
		"+it.skip('works', () => {});",
		"+xit('old', () => {});",
		"diff --git a/py/test_mod.py b/py/test_mod.py",
		"index 1111111..2222222 100644",
		"--- a/py/test_mod.py",
		"+++ b/py/test_mod.py",
		"@@ -1,2 +1,3 @@",
		"+@pytest.mark.skip(reason='wip')",
	}, "\n") + "\n"

	a := AnalyzeDiff(diff, 0)
	if a.FilesChanged != 5 {
		t.Errorf("FilesChanged = %d, want 5", a.FilesChanged)
	}
	if a.AddedLines != 8 {
		t.Errorf("AddedLines = %d, want 8", a.AddedLines)
	}
	if a.RemovedLines != 6 {
		t.Errorf("RemovedLines = %d, want 6", a.RemovedLines)
	}
	wantFiles := []string{"pkg/app.go", "pkg/deleted_test.go", "pkg/app_test.go", "ui/app.spec.ts", "py/test_mod.py"}
	if !reflect.DeepEqual(a.Files, wantFiles) {
		t.Errorf("Files = %v, want %v", a.Files, wantFiles)
	}
	joined := strings.Join(a.TamperingSignals, "\n")
	for _, want := range []string{
		"pkg/deleted_test.go",
		"TestRemoved",
		"t.Skip",
		"it.skip",
		"xit(",
		"@pytest.mark.skip",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("TamperingSignals missing %q; got:\n%s", want, joined)
		}
	}
}

func TestAnalyzeDiff_DoesNotFlagNonTestCodeOrRewrittenSameTestFunc(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/internal/review/review.go b/internal/review/review.go",
		"index 1111111..2222222 100644",
		"--- a/internal/review/review.go",
		"+++ b/internal/review/review.go",
		"@@ -1,1 +1,2 @@",
		"+var patterns = []string{\"t.Skip\", \".skip(\", \"@pytest.mark.skip\", \"xit(\"}",
		"diff --git a/pkg/app_test.go b/pkg/app_test.go",
		"index 1111111..2222222 100644",
		"--- a/pkg/app_test.go",
		"+++ b/pkg/app_test.go",
		"@@ -1,3 +1,3 @@",
		"-func TestKeep(t *testing.T) {",
		"+func TestKeep(t *testing.T) { // updated",
		" 	t.Helper()",
		" }",
	}, "\n") + "\n"

	a := AnalyzeDiff(diff, 0)
	if len(a.TamperingSignals) != 0 {
		t.Errorf("unexpected TamperingSignals: %v", a.TamperingSignals)
	}
}

func TestAnalyzeDiff_TruncatesGeneratedBeforeSourceAndTest(t *testing.T) {
	sumDiff := strings.Join([]string{
		"diff --git a/go.sum b/go.sum",
		"index 1111111..2222222 100644",
		"--- a/go.sum",
		"+++ b/go.sum",
		"@@ -1,1 +1,20 @@",
		"+" + strings.Repeat("github.com/example/dep v1.0.0 h1:abc=\n+", 19) + "github.com/example/dep v1.0.0 h1:end=",
	}, "\n") + "\n"
	pbDiff := strings.Join([]string{
		"diff --git a/api/msg.pb.go b/api/msg.pb.go",
		"index 1111111..2222222 100644",
		"--- a/api/msg.pb.go",
		"+++ b/api/msg.pb.go",
		"@@ -1,1 +1,10 @@",
		"+" + strings.Repeat("var generatedLine int\n+", 9) + "var end int",
	}, "\n") + "\n"
	srcDiff := strings.Join([]string{
		"diff --git a/internal/core.go b/internal/core.go",
		"index 1111111..2222222 100644",
		"--- a/internal/core.go",
		"+++ b/internal/core.go",
		"@@ -1,1 +1,2 @@",
		"+func Core() int { return 42 }",
	}, "\n") + "\n"
	testDiff := strings.Join([]string{
		"diff --git a/internal/core_test.go b/internal/core_test.go",
		"index 1111111..2222222 100644",
		"--- a/internal/core_test.go",
		"+++ b/internal/core_test.go",
		"@@ -1,1 +1,2 @@",
		"+func TestCore(t *testing.T) {}",
	}, "\n") + "\n"

	// Put generated/lockfiles FIRST in the diff, with a budget that fits src+test
	// (~350 bytes) but cannot fit go.sum or msg.pb.go.
	full := sumDiff + pbDiff + srcDiff + testDiff
	a := AnalyzeDiff(full, len(srcDiff)+len(testDiff)+100)
	if !a.Truncated {
		t.Fatal("Truncated = false, want true")
	}
	if !strings.Contains(a.BudgetDiff, "func Core() int { return 42 }") {
		t.Errorf("BudgetDiff dropped source file:\n%s", a.BudgetDiff)
	}
	if !strings.Contains(a.BudgetDiff, "func TestCore(t *testing.T) {}") {
		t.Errorf("BudgetDiff dropped test file:\n%s", a.BudgetDiff)
	}
	if strings.Contains(a.BudgetDiff, "github.com/example/dep") || strings.Contains(a.BudgetDiff, "var generatedLine int") {
		t.Errorf("BudgetDiff should omit lockfile/generated contents before source/tests:\n%s", a.BudgetDiff)
	}
	if len(a.TruncatedFiles) != 2 {
		t.Fatalf("TruncatedFiles = %+v, want 2 omitted files", a.TruncatedFiles)
	}
	if !strings.Contains(a.BudgetDiff, "go.sum") || !strings.Contains(a.BudgetDiff, "api/msg.pb.go") {
		t.Errorf("BudgetDiff missing omitted files summary:\n%s", a.BudgetDiff)
	}
}

func TestBuildPrompt_InjectsPreCheckAndBlockerAdvisoryFormat(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/pkg/foo_test.go b/pkg/foo_test.go",
		"--- a/pkg/foo_test.go",
		"+++ b/pkg/foo_test.go",
		"@@ -1,1 +1,2 @@",
		"+func TestX(t *testing.T) { t.Skip(\"skip\") }",
	}, "\n") + "\n"
	prompt, err := BuildPrompt(PromptInput{
		Repository: "o/r",
		PR:         7,
		Issue:      ports.Issue{Number: 338, Title: "gate"},
		PRBody:     "Closes #338",
		Diff:       diff,
	})
	if err != nil {
		t.Fatalf("BuildPrompt: %v", err)
	}
	for _, want := range []string{
		"## Deterministic Pre-Check",
		"pkg/foo_test.go",
		"t.Skip",
		"Blocker",
		"### BLOCKERS",
		"### ADVISORIES",
		"- none",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestParseFindings_ExtractsBlockersAdvisoriesAndKeepsLegacyCompat(t *testing.T) {
	structured := strings.Join([]string{
		"## 所見",
		"- 概要OK",
		"",
		"### BLOCKERS",
		"- pkg/foo_test.go:10 added t.Skip without justification",
		"- internal/auth.go:42 missing permission check",
		"",
		"### ADVISORIES",
		"- consider extracting helper in pkg/bar.go",
		"",
		"VERDICT: needs-work",
	}, "\n")
	blockers, advisories := ParseFindings([]byte(structured))
	wantB := []string{
		"pkg/foo_test.go:10 added t.Skip without justification",
		"internal/auth.go:42 missing permission check",
	}
	wantA := []string{"consider extracting helper in pkg/bar.go"}
	if !reflect.DeepEqual(blockers, wantB) {
		t.Errorf("blockers = %#v, want %#v", blockers, wantB)
	}
	if !reflect.DeepEqual(advisories, wantA) {
		t.Errorf("advisories = %#v, want %#v", advisories, wantA)
	}

	noneCase := "### BLOCKERS\n- none\n\n### ADVISORIES\n- none\n\nVERDICT: pass\n"
	b2, a2 := ParseFindings([]byte(noneCase))
	if len(b2) != 0 || len(a2) != 0 {
		t.Errorf("none case returned blockers=%v advisories=%v, want empty", b2, a2)
	}

	legacy := "## 所見\nLGTM\nVERDICT: pass\n"
	b3, a3 := ParseFindings([]byte(legacy))
	if len(b3) != 0 || len(a3) != 0 {
		t.Errorf("legacy case returned blockers=%v advisories=%v, want empty", b3, a3)
	}
	if v, ok := ParseVerdict([]byte(legacy)); !ok || v != VerdictPass {
		t.Errorf("legacy ParseVerdict = %q, %v; want pass, true", v, ok)
	}
}

func TestReview_StoresFindingsStatsAndIncludesInComment(t *testing.T) {
	gh := reviewGh()
	gh.PrDiffs[7] = strings.Join([]string{
		"diff --git a/pkg/foo_test.go b/pkg/foo_test.go",
		"--- a/pkg/foo_test.go",
		"+++ b/pkg/foo_test.go",
		"@@ -1,1 +1,2 @@",
		"+func TestX(t *testing.T) { t.Skip(\"skip\") }",
	}, "\n") + "\n"
	out := "### BLOCKERS\n- test skipped via t.Skip\n\n### ADVISORIES\n- rename variable\n\nVERDICT: needs-work"
	r := newRunner(t, gh, &fakeAgent{out: []byte(out)})

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if len(res.Blockers) != 1 || res.Blockers[0] != "test skipped via t.Skip" {
		t.Errorf("Blockers = %v", res.Blockers)
	}
	if len(res.Advisories) != 1 || res.Advisories[0] != "rename variable" {
		t.Errorf("Advisories = %v", res.Advisories)
	}
	if res.DiffStats.FilesChanged != 1 || res.DiffStats.AddedLines != 1 {
		t.Errorf("DiffStats = %+v", res.DiffStats)
	}
	if len(res.TamperingSignals) == 0 {
		t.Errorf("TamperingSignals empty, want t.Skip signal")
	}
	comment := gh.PRComments[0].Body
	if want := MarkerLine(testSHA, "needs-work", "0/0"); !strings.Contains(comment, want) {
		t.Errorf("comment missing marker %q:\n%s", want, comment)
	}
	if !strings.Contains(comment, "BLOCKERS: 1") || !strings.Contains(comment, "ADVISORIES: 1") {
		t.Errorf("comment missing blocker/advisory counts:\n%s", comment)
	}
}

func TestReview_NonEmptyBlockerForcesNeedsWorkEvenIfVerdictPass(t *testing.T) {
	gh := reviewGh()
	out := "### BLOCKERS\n- critical regression\n\n### ADVISORIES\n- none\n\nVERDICT: pass"
	r := newRunner(t, gh, &fakeAgent{out: []byte(out)})

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if res.Passed || res.Verdict != VerdictNeedsWork {
		t.Fatalf("Result = %+v, want needs-work when BLOCKERS is non-empty", res)
	}
}

func TestAnalyzeDiff_ShellSkipNowAndPackageLock(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/test/test_auth.sh b/test/test_auth.sh",
		"--- a/test/test_auth.sh",
		"+++ b/test/test_auth.sh",
		"@@ -1,2 +1,1 @@",
		"-test_login() { echo ok; }",
		"diff --git a/pkg/sub_test.go b/pkg/sub_test.go",
		"--- a/pkg/sub_test.go",
		"+++ b/pkg/sub_test.go",
		"@@ -1,1 +1,3 @@",
		"+t.Skipf(\"wip %d\", 1)",
		"+t.SkipNow()",
		"diff --git a/package-lock.json b/package-lock.json",
		"--- a/package-lock.json",
		"+++ b/package-lock.json",
		"@@ -1,1 +1,2 @@",
		"+" + strings.Repeat("lock", 200),
	}, "\n") + "\n"

	a := AnalyzeDiff(diff, 650)
	joined := strings.Join(a.TamperingSignals, "\n")
	for _, want := range []string{"test_login", "t.Skipf", "t.SkipNow"} {
		if !strings.Contains(joined, want) {
			t.Errorf("TamperingSignals missing %q: %s", want, joined)
		}
	}
	if !a.Truncated || len(a.TruncatedFiles) != 1 || a.TruncatedFiles[0].Path != "package-lock.json" {
		t.Errorf("TruncatedFiles = %+v, want package-lock.json omitted", a.TruncatedFiles)
	}
}

func TestAnalyzeDiff_AssertionDeletionTampering(t *testing.T) {
	cases := []struct {
		name string
		diff string
	}{
		{
			name: "go t.Fatal removed with zero additions",
			diff: strings.Join([]string{
				"diff --git a/pkg/app_test.go b/pkg/app_test.go",
				"--- a/pkg/app_test.go",
				"+++ b/pkg/app_test.go",
				"@@ -1,4 +1,2 @@",
				" func TestX(t *testing.T) {",
				"-	t.Fatalf(\"unexpected: %v\", err)",
				" }",
			}, "\n") + "\n",
		},
		{
			name: "spec.ts expect removed with zero additions",
			diff: strings.Join([]string{
				"diff --git a/ui/app.spec.ts b/ui/app.spec.ts",
				"--- a/ui/app.spec.ts",
				"+++ b/ui/app.spec.ts",
				"@@ -1,3 +1,2 @@",
				" it('works', () => {",
				"-  expect(result).toBe(true);",
				" });",
			}, "\n") + "\n",
		},
		{
			name: "python assert removed with zero additions",
			diff: strings.Join([]string{
				"diff --git a/py/test_mod.py b/py/test_mod.py",
				"--- a/py/test_mod.py",
				"+++ b/py/test_mod.py",
				"@@ -1,3 +1,2 @@",
				" def test_ok():",
				"-    assert res == 200",
				"+    pass",
			}, "\n") + "\n",
		},
		{
			name: "net reduction in assertions (2 removed, 1 added)",
			diff: strings.Join([]string{
				"diff --git a/pkg/net_test.go b/pkg/net_test.go",
				"--- a/pkg/net_test.go",
				"+++ b/pkg/net_test.go",
				"@@ -1,5 +1,4 @@",
				" func TestNet(t *testing.T) {",
				"-	require.NoError(t, err)",
				"-	t.Error(\"must fail\")",
				"+	require.Equal(t, 1, 1)",
				" }",
			}, "\n") + "\n",
		},
		{
			name: "commented out assertion counts as removed",
			diff: strings.Join([]string{
				"diff --git a/pkg/cmt_test.go b/pkg/cmt_test.go",
				"--- a/pkg/cmt_test.go",
				"+++ b/pkg/cmt_test.go",
				"@@ -1,3 +1,3 @@",
				" func TestCmt(t *testing.T) {",
				"-	t.Fatal(\"boom\")",
				"+	// t.Fatal(\"boom\")",
				" }",
			}, "\n") + "\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := AnalyzeDiff(tc.diff, 0)
			if len(a.TamperingSignals) == 0 {
				t.Fatalf("TamperingSignals empty for %q, want assertion-removal signal", tc.name)
			}
		})
	}
}

func TestAnalyzeDiff_AssertionRefactorDoesNotFalsePositive(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/pkg/refactor_test.go b/pkg/refactor_test.go",
		"--- a/pkg/refactor_test.go",
		"+++ b/pkg/refactor_test.go",
		"@@ -1,5 +1,6 @@",
		" func TestRefactor(t *testing.T) {",
		"-	t.Error(\"old 1\")",
		"-	t.Fatal(\"old 2\")",
		"+	require.NoError(t, err)",
		"+	t.Errorf(\"new 2: %v\", err)",
		"+	assert.Equal(t, 1, got)",
		" }",
		"diff --git a/ui/app.test.ts b/ui/app.test.ts",
		"--- a/ui/app.test.ts",
		"+++ b/ui/app.test.ts",
		"@@ -1,3 +1,3 @@",
		"-  expect(a).toBe(1);",
		"+  expect(a).toEqual(1);",
	}, "\n") + "\n"

	a := AnalyzeDiff(diff, 0)
	if len(a.TamperingSignals) != 0 {
		t.Fatalf("unexpected TamperingSignals on assertion refactor: %v", a.TamperingSignals)
	}
}

func TestLatestMarkerCommentFor_AndHasBlockers(t *testing.T) {
	comments := []ports.Comment{
		{Author: "octocat", Body: "<!-- lead-review sha=" + testSHA + " verdict=needs-work scenarios=0/0 -->\nBLOCKERS: 1 | ADVISORIES: 0\n\n### BLOCKERS\n- sql injection"},
		{Author: "reviewer", Body: "looks good"},
	}
	m, c, ok := LatestMarkerCommentFor(comments, "octocat")
	if !ok || m.Verdict != VerdictNeedsWork || m.Scenarios != "0/0" {
		t.Fatalf("LatestMarkerCommentFor = %+v, %v", m, ok)
	}
	if !HasBlockers(c.Body) {
		t.Errorf("HasBlockers = false, want true for %q", c.Body)
	}
	if HasBlockers("BLOCKERS: 0 | ADVISORIES: 1\n\n### BLOCKERS\n- none\n\n### ADVISORIES\n- nit\n") {
		t.Errorf("HasBlockers = true for zero blockers")
	}
	if !HasBlockers("BLOCKERS: 2 | ADVISORIES: 0\n") {
		t.Errorf("HasBlockers = false for BLOCKERS: 2 summary")
	}
}

func TestReview_PassesScenarioTimeoutToRunner(t *testing.T) {
	stateDir := t.TempDir()
	if err := scenario.Save(scenario.Path(stateDir, "o/r", 246), "## Steps\n1. hangs\n"); err != nil {
		t.Fatal(err)
	}
	gh := reviewGh()
	r := newRunner(t, gh, &scenarioAgent{
		review: []byte("VERDICT: pass"),
		runner: "#!/bin/sh\nsleep 30\n",
	})
	r.Opts.StateDir = stateDir
	r.Opts.ScenarioTimeout = 100 * time.Millisecond

	start := time.Now()
	res, err := r.Review(context.Background())
	if err == nil {
		t.Fatal("Review succeeded despite scenario timeout")
	}
	if !res.ScenarioError {
		t.Fatalf("Result = %+v, want ScenarioError", res)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout took %s, want bounded wait", elapsed)
	}
}

func TestReview_UsesReadOnlyArgvForDiffAndScenarioAgentForScenario(t *testing.T) {
	stateDir := t.TempDir()
	if err := scenario.Save(scenario.Path(stateDir, "o/r", 246), "## Steps\n1. passes\n"); err != nil {
		t.Fatal(err)
	}
	gh := reviewGh()
	diffAgent := &fakeAgent{out: []byte("VERDICT: pass")}
	scAgent := &scenarioAgent{
		review: nil,
		runner: "#!/bin/sh\necho 'SCENARIO 1: pass'\n",
	}
	// Make scenarioAgent treat call==1 as generator directly when used as ScenarioAgent.
	scAgent.call = 1
	dir := t.TempDir()
	r := &Runner{
		Gh:            gh,
		Agent:         diffAgent,
		ScenarioAgent: scAgent,
		Git:           &fakeGit{head: testSHA, main: dir},
		Opts:          Options{PR: 7, Agent: "claude", LogDir: dir, WorkDir: dir, Repository: "o/r", RepoSlug: "o/r", StateDir: stateDir},
	}

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if !res.Passed || res.ScenariosPassed != 1 || res.ScenariosTotal != 1 {
		t.Fatalf("Result = %+v, want passed 1/1", res)
	}
	if diffAgent.calls != 1 {
		t.Fatalf("diffAgent calls = %d, want 1", diffAgent.calls)
	}
	wantPrefix := []string{"claude", "-p", "--permission-mode", "plan", "--output-format", "stream-json", "--verbose"}
	if len(diffAgent.argv) < len(wantPrefix) || !reflect.DeepEqual(diffAgent.argv[:len(wantPrefix)], wantPrefix) {
		t.Errorf("diffAgent argv = %q, want read-only prefix %q", diffAgent.argv, wantPrefix)
	}
}

func TestReview_ParsesJSONLOutputAndPostsCleanComment(t *testing.T) {
	gh := reviewGh()
	jsonl := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Reading diff..."},{"type":"tool_use","id":"t1","name":"Read"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"### BLOCKERS\n- none\n\n### ADVISORIES\n- add edge test\n\nVERDICT: pass"}`,
	}, "\n")
	r := newRunner(t, gh, &fakeAgent{out: []byte(jsonl)})

	res, err := r.Review(context.Background())
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if !res.Passed || res.Verdict != VerdictPass {
		t.Fatalf("Result = %+v, want pass", res)
	}
	if len(res.Advisories) != 1 || res.Advisories[0] != "add edge test" {
		t.Errorf("Advisories = %v, want [add edge test]", res.Advisories)
	}
	if len(gh.PRComments) != 1 {
		t.Fatalf("PRComments = %d, want 1", len(gh.PRComments))
	}
	if strings.Contains(gh.PRComments[0].Body, `"subtype":"init"`) {
		t.Errorf("PR comment leaked raw JSONL:\n%s", gh.PRComments[0].Body)
	}
	if !strings.Contains(gh.PRComments[0].Body, "add edge test") {
		t.Errorf("PR comment missing extracted advisory:\n%s", gh.PRComments[0].Body)
	}
}

func TestParseVerdict_And_ParseFindings_JSONL(t *testing.T) {
	codexJSONL := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th1"}`,
		`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"### BLOCKERS\n- sql injection\n\nVERDICT: needs-work"}}`,
	}, "\n")
	v, ok := ParseVerdict([]byte(codexJSONL))
	if !ok || v != VerdictNeedsWork {
		t.Errorf("ParseVerdict(codexJSONL) = (%q, %v), want (needs-work, true)", v, ok)
	}
	b, _ := ParseFindings([]byte(codexJSONL))
	if len(b) != 1 || b[0] != "sql injection" {
		t.Errorf("ParseFindings(codexJSONL) = %v, want [sql injection]", b)
	}
}
