package dispatch

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kuwa72/lead-cli/internal/adapters/git"
	"github.com/kuwa72/lead-cli/internal/landing"
	"github.com/kuwa72/lead-cli/internal/ledger"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/testutil"
	"github.com/kuwa72/lead-cli/internal/watchdog"
)

// fakeGit records worktree operations and materializes worktree dirs so the
// launcher has a real cwd to point at.
type fakeGit struct {
	mu       sync.Mutex
	root     string
	origin   string
	diffStat string
	Added    []string
	Removed  []string
}

func (g *fakeGit) RepoRoot(dir string) (string, error) { return g.root, nil }
func (g *fakeGit) CreateBranch(repoDir, branch string) error {
	return errors.New("dispatch must use worktrees, not in-place branches")
}
func (g *fakeGit) WorktreeAdd(repoDir, path, branch string) error {
	g.mu.Lock()
	g.Added = append(g.Added, path)
	g.mu.Unlock()
	return os.MkdirAll(path, 0o755)
}
func (g *fakeGit) WorktreeAddDetached(repoDir, path, commit string) error {
	g.mu.Lock()
	g.Added = append(g.Added, path)
	g.mu.Unlock()
	return os.MkdirAll(path, 0o755)
}
func (g *fakeGit) HeadSHA(dir string) (string, error)      { return "", nil }
func (g *fakeGit) MainWorktree(dir string) (string, error) { return g.root, nil }
func (g *fakeGit) EnsureCommit(repoDir, sha string) error  { return nil }
func (g *fakeGit) Revert(dir, sha string) error            { return nil }
func (g *fakeGit) Push(dir, remote, refspec string) error  { return nil }
func (g *fakeGit) WorktreeRemove(repoDir, path string, force bool) error {
	g.mu.Lock()
	g.Removed = append(g.Removed, path)
	g.mu.Unlock()
	return os.RemoveAll(path)
}
func (g *fakeGit) OriginURL(repoDir string) string                   { return g.origin }
func (g *fakeGit) BranchExists(repoDir, branch string) (bool, error) { return true, nil }
func (g *fakeGit) WorktreeList(repoDir string) ([]git.WorktreeInfo, error) {
	return nil, nil
}
func (g *fakeGit) ListBranches(repoDir string) ([]string, error) {
	return nil, nil
}
func (g *fakeGit) CheckoutBranch(repoDir, branch string) error { return nil }
func (g *fakeGit) DiffStat(dir, base string) (string, error)  { return g.diffStat, nil }

type launchCall struct {
	Dir     string
	Argv    []string
	LogPath string
}

// fakeLauncher records launches; OnWait runs when the process is waited on
// (tests use it to flip the issue to closed, or to fail).
type fakeLauncher struct {
	mu     sync.Mutex
	Calls  []launchCall
	OnWait func(call launchCall) error
}

type fakeProc struct {
	l    *fakeLauncher
	call launchCall
}

func (p *fakeProc) Pid() int { return 4242 }
func (p *fakeProc) Wait() error {
	if p.l.OnWait != nil {
		return p.l.OnWait(p.call)
	}
	return nil
}

func (l *fakeLauncher) Start(ctx context.Context, dir string, argv []string, logPath string) (Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := launchCall{Dir: dir, Argv: argv, LogPath: logPath}
	l.Calls = append(l.Calls, c)
	return &fakeProc{l: l, call: c}, nil
}

func newFixture(t *testing.T, ready ...int) (*Dispatcher, *testutil.FakeGhClient, *fakeGit, *fakeLauncher) {
	t.Helper()
	root := t.TempDir()
	gh := &testutil.FakeGhClient{Issues: map[int]ports.Issue{}, Labeled: map[string][]ports.IssueSummary{}}
	for _, n := range ready {
		gh.Issues[n] = ports.Issue{Number: n, Title: "dispatch me", Body: "body", State: "OPEN"}
		gh.Labeled["ready"] = append(gh.Labeled["ready"], ports.IssueSummary{Number: n, Title: "dispatch me"})
	}
	git := &fakeGit{root: root, origin: "github.com/o/r"}
	l := &fakeLauncher{}
	d := &Dispatcher{
		Gh: gh, Git: git, Launcher: l,
		Store: &state.Store{Path: filepath.Join(t.TempDir(), "workflows.json")},
		Opts:  Options{Parallel: 2, Agent: "claude", LogDir: filepath.Join(t.TempDir(), "logs"), WorkDir: root},
	}
	return d, gh, git, l
}

func TestOnce_CompletedIssueCleansUp(t *testing.T) {
	d, gh, git, l := newFixture(t, 7)
	l.OnWait = func(c launchCall) error {
		iss := gh.Issues[7]
		iss.State = "CLOSED"
		gh.Issues[7] = iss
		return nil
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(l.Calls) != 1 {
		t.Fatalf("launch calls = %d, want 1", len(l.Calls))
	}
	c := l.Calls[0]
	wantDir := filepath.Join(git.root, ".worktrees", "issue-7")
	if c.Dir != wantDir {
		t.Errorf("launch dir = %q, want %q", c.Dir, wantDir)
	}
	wantHead := []string{"claude", "-p", "--dangerously-skip-permissions", "--output-format", "stream-json", "--verbose"}
	if len(c.Argv) != len(wantHead)+1 || !reflect.DeepEqual(c.Argv[:len(wantHead)], wantHead) {
		t.Errorf("argv head = %q, want %q", c.Argv, wantHead)
	}
	prompt := c.Argv[len(c.Argv)-1]
	for _, want := range []string{"Issue #7: dispatch me", "body", "gh pr create", "終了する"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if !strings.HasPrefix(c.LogPath, d.Opts.LogDir) {
		t.Errorf("log path %q not under %q", c.LogPath, d.Opts.LogDir)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("results = %+v, want one completed", rep.Results)
	}
	if !reflect.DeepEqual(git.Removed, []string{wantDir}) {
		t.Errorf("worktree removed = %q, want %q", git.Removed, []string{wantDir})
	}
	if _, ok, _ := d.Store.Get(7, ""); ok {
		t.Errorf("state record for #7 still present after completion")
	}
}

// issue #298: the dispatcher reviews and merges after the agent stops at
// the PR, instead of letting the implementer do it.
func TestOnce_LandsAfterAgentStopsAtPR(t *testing.T) {
	d, gh, git, l := newFixture(t, 7)
	var landed []int
	d.Land = func(ctx context.Context, issue, pr int) error {
		landed = append(landed, issue, pr)
		iss := gh.Issues[7]
		iss.State = "CLOSED"
		gh.Issues[7] = iss
		return nil
	}
	l.OnWait = func(c launchCall) error {
		w, ok, err := d.Store.Get(7, "")
		if err != nil || !ok {
			t.Fatalf("state before land = %+v, %v, %v", w, ok, err)
		}
		gh.PRByBranch = map[string]int{w.Branch: 70}
		return nil
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if !reflect.DeepEqual(landed, []int{7, 70}) {
		t.Errorf("land calls = %v, want [7 70]", landed)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("results = %+v, want one completed", rep.Results)
	}
	wantDir := filepath.Join(git.root, ".worktrees", "issue-7")
	if !reflect.DeepEqual(git.Removed, []string{wantDir}) {
		t.Errorf("worktree removed = %q, want %q", git.Removed, []string{wantDir})
	}
	if _, ok, _ := d.Store.Get(7, ""); ok {
		t.Error("state record for #7 still present after landing")
	}
}

// issue #245's awaiting-human path was removed by #278.
func TestOnce_FailuresRetryThenBlockAtMax(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	l.OnWait = func(c launchCall) error { return errors.New("exit status 1") }
	d.Opts.MaxAttempts = 3

	for i := 1; i <= 2; i++ {
		rep, err := d.Once(context.Background())
		if err != nil {
			t.Fatalf("Once #%d: %v", i, err)
		}
		if rep.Results[0].Outcome != OutcomeRetry {
			t.Fatalf("Once #%d outcome = %s, want retry", i, rep.Results[0].Outcome)
		}
		w, ok, _ := d.Store.Get(7, "")
		if !ok || w.Attempts != i || w.Status != state.StatusInProgress {
			t.Fatalf("Once #%d: state = %+v, want attempts=%d in_progress", i, w, i)
		}
	}
	if len(gh.AddedLabels)+len(gh.RemovedLabels)+len(gh.Comments) != 0 {
		t.Fatalf("labels/comments touched before max attempts: %+v %+v %+v", gh.AddedLabels, gh.RemovedLabels, gh.Comments)
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #3: %v", err)
	}
	if rep.Results[0].Outcome != OutcomeBlocked {
		t.Fatalf("Once #3 outcome = %s, want blocked", rep.Results[0].Outcome)
	}
	if !reflect.DeepEqual(gh.RemovedLabels, []testutil.LabelCall{{Number: 7, Label: "ready"}}) {
		t.Errorf("removed labels = %+v", gh.RemovedLabels)
	}
	if !reflect.DeepEqual(gh.AddedLabels, []testutil.LabelCall{{Number: 7, Label: "blocked"}}) {
		t.Errorf("added labels = %+v", gh.AddedLabels)
	}
	if len(gh.Comments) != 1 || gh.Comments[0].Number != 7 ||
		!strings.Contains(gh.Comments[0].Body, "3") || !strings.Contains(gh.Comments[0].Body, "exit status 1") {
		t.Errorf("comments = %+v, want one blocked report on #7 with attempts and cause", gh.Comments)
	}
	w, _, _ := d.Store.Get(7, "")
	if w.Status != state.StatusBlocked {
		t.Errorf("state status = %s, want blocked", w.Status)
	}

	// The fake gh still lists #7 as ready; local blocked state must win.
	before := len(l.Calls)
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once #4: %v", err)
	}
	if len(l.Calls) != before {
		t.Errorf("blocked issue was re-dispatched (%d → %d launches)", before, len(l.Calls))
	}
}

func (l *fakeLauncher) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.Calls)
}

// waitFor polls cond for up to 5s (worker-pool tests are asynchronous).
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// issueOf recovers the issue number from a launch's worktree dir.
func issueOf(c launchCall) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(c.Dir), "issue-"))
	return n
}

// Refill (Part B): 3 ready, parallel 2 → the third starts as soon as one of
// the first two finishes, while the other is still running; Once returns
// after all three are settled.
func TestOnce_RefillsSlotAsSoonAsOneFinishes(t *testing.T) {
	d, gh, _, l := newFixture(t, 1, 2, 3)
	d.Opts.Parallel = 2
	release := map[int]chan struct{}{1: make(chan struct{}), 2: make(chan struct{}), 3: make(chan struct{})}
	l.OnWait = func(c launchCall) error {
		n := issueOf(c)
		<-release[n]
		gh.WithLock(func() {
			iss := gh.Issues[n]
			iss.State = "CLOSED"
			gh.Issues[n] = iss
		})
		return nil
	}

	done := make(chan Report, 1)
	go func() {
		rep, err := d.Once(context.Background())
		if err != nil {
			t.Errorf("Once: %v", err)
		}
		done <- rep
	}()

	waitFor(t, "first two launches", func() bool { return l.count() == 2 })
	time.Sleep(20 * time.Millisecond)
	if got := l.count(); got != 2 {
		t.Fatalf("launches while both slots busy = %d, want 2", got)
	}
	close(release[1]) // one slot frees; #2 is still running
	waitFor(t, "third launch after one slot freed", func() bool { return l.count() == 3 })
	select {
	case <-done:
		t.Fatal("Once returned before #2/#3 finished")
	default:
	}
	close(release[2])
	close(release[3])
	rep := <-done
	if len(rep.Results) != 3 {
		t.Fatalf("results = %+v, want 3", rep.Results)
	}
	for _, r := range rep.Results {
		if r.Outcome != OutcomeCompleted {
			t.Errorf("#%d outcome = %s, want completed", r.Issue, r.Outcome)
		}
	}
}

// seedRunning stores a record the way a previous `lead dispatch` process
// would have left it: in progress, PID recorded, worktree on disk.
func seedRunning(t *testing.T, d *Dispatcher, git *fakeGit, issue, pid int) string {
	t.Helper()
	wt := filepath.Join(git.root, ".worktrees", "issue-"+strconv.Itoa(issue))
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	err := d.Store.Upsert(state.Workflow{
		Repository: "https://github.com/o/r.git", // same repo as fakeGit, other URL form
		Issue:      issue, Mode: state.ModeImplement, Branch: "issue/" + strconv.Itoa(issue) + "-x",
		Worktree: wt, Status: state.StatusInProgress, Agent: "claude", PID: pid, Attempts: 1,
		LogPath: filepath.Join(d.Opts.LogDir, "issue-"+strconv.Itoa(issue)+".log"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

func TestOnce_ReconnectsAliveAgentAndKeepsItsSlot(t *testing.T) {
	d, _, git, l := newFixture(t, 5, 6, 7)
	d.Opts.Parallel = 2
	seedRunning(t, d, git, 5, 999)
	var asked []int
	d.ProcessAlive = func(pid int) bool { asked = append(asked, pid); return true }

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if !reflect.DeepEqual(asked, []int{999}) {
		t.Errorf("liveness asked for %v, want [999]", asked)
	}
	if !reflect.DeepEqual(rep.Running, []Running{{Issue: 5, PID: 999}}) {
		t.Errorf("running = %+v, want #5 pid 999", rep.Running)
	}
	for _, c := range l.Calls {
		if issueOf(c) == 5 {
			t.Errorf("#5 re-dispatched while its agent is alive")
		}
	}
	// One slot is held by the reconnected agent: only one new launch at a time,
	// but the pool still drains both remaining issues.
	if l.count() != 2 {
		t.Errorf("new launches = %d, want 2 (#6, #7 through the single free slot)", l.count())
	}
	if w, ok, _ := d.Store.Get(5, ""); !ok || w.PID != 999 {
		t.Errorf("#5 record = %+v, %v; want untouched with PID 999", w, ok)
	}
}

func TestOnce_GoneAgentWithClosedIssueCleansUp(t *testing.T) {
	d, gh, git, l := newFixture(t, 5)
	wt := seedRunning(t, d, git, 5, 999)
	iss := gh.Issues[5]
	iss.State = "CLOSED"
	gh.Issues[5] = iss
	d.ProcessAlive = func(int) bool { return false }

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Issue != 5 || rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("results = %+v, want #5 completed", rep.Results)
	}
	if !reflect.DeepEqual(git.Removed, []string{wt}) {
		t.Errorf("worktree removed = %q, want %q", git.Removed, wt)
	}
	if _, ok, _ := d.Store.Get(5, ""); ok {
		t.Errorf("record for #5 still present")
	}
	if l.count() != 0 {
		t.Errorf("closed issue was launched again (%d launches)", l.count())
	}
}

func TestOnce_GoneAgentWithOpenIssueCountsAttemptAndClearsPID(t *testing.T) {
	d, gh, git, l := newFixture(t, 5)
	seedRunning(t, d, git, 5, 999)
	d.ProcessAlive = func(int) bool { return false }
	d.Opts.MaxAttempts = 3

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeRetry || rep.Results[0].Attempts != 2 {
		t.Fatalf("results = %+v, want #5 retry at attempt 2", rep.Results)
	}
	if !strings.Contains(rep.Results[0].Err.Error(), "999") {
		t.Errorf("cause %q should name the vanished pid", rep.Results[0].Err)
	}
	w, ok, _ := d.Store.Get(5, "")
	if !ok || w.PID != 0 || w.Attempts != 2 || w.Status != state.StatusInProgress {
		t.Errorf("record = %+v, want pid cleared, attempts 2, in_progress", w)
	}
	if l.count() != 0 {
		t.Errorf("settled issue was re-dispatched in the same pass (%d launches); it must wait for the next pass", l.count())
	}
	if len(gh.AddedLabels) != 0 {
		t.Errorf("labels touched before max attempts: %+v", gh.AddedLabels)
	}

	// Next pass: the pid is gone from the record, so the normal path launches it.
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l.count() != 1 {
		t.Errorf("launches on next pass = %d, want 1", l.count())
	}
}

func TestOnce_IgnoresRunningRecordsOfOtherRepositories(t *testing.T) {
	d, _, git, l := newFixture(t, 5)
	seedRunning(t, d, git, 5, 999)
	w, _, _ := d.Store.Get(5, "")
	w.Repository = "https://github.com/someone/else.git"
	if err := d.Store.Upsert(w); err != nil {
		t.Fatal(err)
	}
	d.ProcessAlive = func(int) bool { t.Error("liveness checked for a foreign repo record"); return true }

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Running) != 0 || l.count() != 1 {
		t.Errorf("running=%+v launches=%d; foreign record must neither hold a slot nor block #5", rep.Running, l.count())
	}
}

func protectedFake(gh *testutil.FakeGhClient) {
	gh.Protection = ports.BranchProtection{Protected: true, RequiredChecks: []string{"test"}, RequiresPR: true}
	gh.AutoMergeAllowed = true
}

func TestPreflight_UnprotectedRepoWarnsAndProceeds(t *testing.T) {
	// Issue #200: missing protection is a warning, not a refusal, so
	// repositories without admin setup can still dispatch.
	d, gh, _, _ := newFixture(t)
	gh.Protection = ports.BranchProtection{} // classic 404 and no rulesets
	var out strings.Builder
	d.Out = &out

	if err := d.Preflight(context.Background()); err != nil {
		t.Fatalf("Preflight on unprotected repo = %v, want nil", err)
	}
	for _, want := range []string{"main", "not protected", "required status checks", "WARNING", "lead doctor"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("warning %q lacks %q", out.String(), want)
		}
	}
	if !reflect.DeepEqual(gh.ProtectionCalls, []string{"o/r@main"}) {
		t.Errorf("protection asked for %v, want o/r@main (slug from origin, default branch from gh)", gh.ProtectionCalls)
	}
}

func TestPreflight_MissingRequiredChecksAloneWarns(t *testing.T) {
	d, gh, _, _ := newFixture(t)
	gh.Protection = ports.BranchProtection{Protected: true, RequiresPR: true}
	var out strings.Builder
	d.Out = &out
	if err := d.Preflight(context.Background()); err != nil {
		t.Fatalf("Preflight = %v, want nil", err)
	}
	if got := out.String(); !strings.Contains(got, "required status checks") || strings.Contains(got, "not protected") {
		t.Errorf("warning = %q, want only the missing required checks named", got)
	}
}

func TestPreflight_ProtectedRepoPasses(t *testing.T) {
	d, gh, _, _ := newFixture(t)
	protectedFake(gh)
	var out strings.Builder
	d.Out = &out
	if err := d.Preflight(context.Background()); err != nil {
		t.Fatalf("Preflight = %v, want nil", err)
	}
	if out.Len() != 0 {
		t.Errorf("protected repo printed %q, want silence", out.String())
	}
}

func TestPreflight_NoOriginRefuses(t *testing.T) {
	d, gh, git, _ := newFixture(t)
	protectedFake(gh)
	git.origin = "" // no remote at all
	err := d.Preflight(context.Background())
	if err == nil || !strings.Contains(err.Error(), "origin") {
		t.Errorf("err = %v, want refusal about missing origin", err)
	}
	if len(gh.ProtectionCalls) != 0 {
		t.Errorf("gh asked %v without a repo slug", gh.ProtectionCalls)
	}
}

func TestOnce_NoReadyIssuesIsNoop(t *testing.T) {
	d, _, _, l := newFixture(t)
	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 0 || len(l.Calls) != 0 {
		t.Errorf("expected no-op, got results=%+v launches=%d", rep.Results, len(l.Calls))
	}
}

func TestBuildPrompt_Golden(t *testing.T) {
	got := BuildPrompt(ports.Issue{Number: 42, Title: "feat: thing", Body: "## 受入条件\n- a\n- b"})
	testutil.AssertGoldenString(t, "testdata/prompt.golden", got)
}

// issue #298: the implementer stops at the PR; the orchestrator owns
// review and merge, so the prompt must not teach either step.
func TestBuildPrompt_StopsAtPullRequest(t *testing.T) {
	got := BuildPrompt(ports.Issue{Number: 42, Title: "feat: thing", Body: "b"})
	for _, want := range []string{"gh pr create", "終了する", "オーケストレーター"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{"lead review", "lead finish", "gh pr merge", "SCENARIOS", "--approve", "--no-review", "awaiting-human"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("prompt must not mention %q:\n%s", forbidden, got)
		}
	}
}

func TestExecLauncher_RunsInDirAndLogs(t *testing.T) {
	argLog := testutil.InstallDummy(t, "claude", `pwd; echo "err-line" >&2`)
	dir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "logs", "issue-7.log")

	proc, err := (&ExecLauncher{}).Start(context.Background(), dir, []string{"claude", "-p", "hello world"}, logPath)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if proc.Pid() <= 0 {
		t.Errorf("pid = %d", proc.Pid())
	}
	if err := proc.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got := testutil.LogLines(t, argLog); !reflect.DeepEqual(got, []string{"<-p>", "<hello world>"}) {
		t.Errorf("dummy argv = %q", got)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(raw), dir) || !strings.Contains(string(raw), "err-line") {
		t.Errorf("log missing cwd or stderr:\n%s", raw)
	}
}

func TestExecLauncher_MissingBinary(t *testing.T) {
	testutil.EmptyBin(t)
	_, err := (&ExecLauncher{}).Start(context.Background(), t.TempDir(), []string{"claude", "-p", "x"}, filepath.Join(t.TempDir(), "l.log"))
	if !ports.IsBinaryNotFound(err) {
		t.Errorf("err = %v, want BinaryNotFoundError", err)
	}
}

func TestLoop_CancelDoesNotKillAgent(t *testing.T) {
	root := t.TempDir()
	argLog := testutil.InstallDummy(t, "claude", "exec sleep 10")

	gh := &testutil.FakeGhClient{
		Issues:  map[int]ports.Issue{7: {Number: 7, Title: "dispatch me", Body: "do the thing", State: "OPEN"}},
		Labeled: map[string][]ports.IssueSummary{"ready": {{Number: 7, Title: "dispatch me"}}},
	}
	store := &state.Store{Path: filepath.Join(t.TempDir(), "workflows.json")}
	logDir := filepath.Join(t.TempDir(), "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git := &fakeGit{root: root, origin: "github.com/o/r"}
	ledgerPath := filepath.Join(t.TempDir(), "runs.jsonl")
	d := &Dispatcher{
		Gh:       gh,
		Git:      git,
		Store:    store,
		Launcher: &ExecLauncher{},
		Opts:     Options{Parallel: 1, Agent: "claude", LogDir: logDir, WorkDir: root, LedgerPath: ledgerPath},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- d.Loop(ctx, 100*time.Millisecond) }()

	var pid int
	waitFor(t, "agent start", func() bool {
		w, ok, err := store.Get(7, "")
		if err != nil {
			t.Fatalf("store Get: %v", err)
		}
		if ok && w.PID > 0 && strings.Contains(testutil.LogText(t, argLog), "do the thing") {
			pid = w.PID
			return true
		}
		return false
	})

	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("FindProcess: %v", err)
	}
	if err := p.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("agent process %d not running before cancel: %v", pid, err)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Loop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Loop did not return after cancel")
	}

	// The process must still be alive: cancel does not kill the agent.
	if err := p.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("agent process %d was killed by cancel: %v", pid, err)
	}

	// Kill it explicitly so the runOne goroutine can finish and the test can exit.
	if err := p.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	waitFor(t, "agent exit", func() bool {
		return p.Signal(syscall.Signal(0)) != nil
	})
	// Cancellation leaves the PID in state so reconnect owns the settle;
	// runOne must not append a second record for the same run.
	time.Sleep(200 * time.Millisecond)
	recs, err := ledger.Read(ledgerPath)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("canceled run wrote %d ledger records, want 0: %+v", len(recs), recs)
	}

	logText := testutil.LogText(t, argLog)
	for _, want := range []string{"<-p>", "<--dangerously-skip-permissions>", "Issue #7: dispatch me", "do the thing"} {
		if !strings.Contains(logText, want) {
			t.Errorf("agent argv missing %q:\n%s", want, logText)
		}
	}
}

func spawnSleepAgent(t *testing.T) *exec.Cmd {
	t.Helper()
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("sleep unavailable")
	}
	var cmd *exec.Cmd
	if _, err := exec.LookPath("setsid"); err == nil {
		cmd = exec.Command("setsid", "sleep", "60")
	} else {
		cmd = exec.Command("sleep", "60")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

func stopFixture(t *testing.T, pid int, worktree string) (*Dispatcher, *testutil.FakeGhClient, *fakeGit) {
	t.Helper()
	d, gh, git, _ := newFixture(t)
	gh.Issues[7] = ports.Issue{Number: 7, Title: "work", Body: "body", State: "OPEN"}
	rec := state.Workflow{Issue: 7, Repository: "o/r", Branch: "issue/7-t", Worktree: worktree, Status: state.StatusInProgress, Agent: "claude", PID: pid}
	if err := d.Store.Upsert(rec); err != nil {
		t.Fatal(err)
	}
	return d, gh, git
}

func TestStop_KillsProcessCleansUpAndComments(t *testing.T) {
	sleeper := spawnSleepAgent(t)
	pid := sleeper.Process.Pid
	worktree := filepath.Join(t.TempDir(), "issue-7")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	d, gh, _ := stopFixture(t, pid, worktree)
	if err := d.Stop(context.Background(), 7); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	sleeper.Wait()
	if d.alive(pid) {
		t.Errorf("pid %d still alive after Stop", pid)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Errorf("worktree not removed: %v", err)
	}
	found := false
	for _, c := range gh.Comments {
		if c.Number == 7 && strings.Contains(c.Body, "Interrupted") {
			found = true
		}
	}
	if !found {
		t.Errorf("no interruption comment on #7: %+v", gh.Comments)
	}
	if _, ok, _ := d.Store.Get(7, ""); ok {
		t.Error("state record not deleted after Stop")
	}
	for _, l := range gh.RemovedLabels {
		if l.Number == 7 && l.Label == "ready" {
			t.Error("ready label removed by Stop; the issue must stay queued")
		}
	}
}

func TestStop_WithoutRecordFails(t *testing.T) {
	d, _, _, _ := newFixture(t)
	if err := d.Stop(context.Background(), 9); err == nil {
		t.Fatal("Stop without a record = nil, want error")
	}
}

func TestStop_ProcessAlreadyGoneStillCleansUp(t *testing.T) {
	sleeper := spawnSleepAgent(t)
	pid := sleeper.Process.Pid
	sleeper.Process.Kill()
	sleeper.Wait()
	d, gh, _ := stopFixture(t, pid, "")
	if err := d.Stop(context.Background(), 7); err != nil {
		t.Fatalf("Stop with dead pid: %v", err)
	}
	if _, ok, _ := d.Store.Get(7, ""); ok {
		t.Error("state record not deleted after Stop")
	}
	if len(gh.Comments) != 1 {
		t.Errorf("comments = %+v, want one interruption comment", gh.Comments)
	}
}

func stuckFixture(t *testing.T, attempts int, logAge time.Duration, startedAgo time.Duration) (*Dispatcher, *testutil.FakeGhClient, *os.Process) {
	t.Helper()
	d, gh, _, _ := newFixture(t)
	d.Opts.StuckAfter = time.Minute * 30
	d.Opts.MaxRuntime = time.Hour * 3
	gh.Issues[7] = ports.Issue{Number: 7, Title: "work", Body: "body", State: "OPEN"}
	sleeper := spawnSleepAgent(t)
	logPath := filepath.Join(t.TempDir(), "issue-7.log")
	if err := os.WriteFile(logPath, []byte("out\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-logAge)
	if err := os.Chtimes(logPath, old, old); err != nil {
		t.Fatal(err)
	}
	rec := state.Workflow{Issue: 7, Repository: "o/r", Branch: "issue/7", Status: state.StatusInProgress, Agent: "claude", PID: sleeper.Process.Pid, LogPath: logPath, Attempts: attempts, StartedAt: time.Now().Add(-startedAgo)}
	if err := d.Store.Upsert(rec); err != nil {
		t.Fatal(err)
	}
	return d, gh, sleeper.Process
}

func TestOnce_StuckAgentFailsAndCountsAttempt(t *testing.T) {
	d, _, proc := stuckFixture(t, 0, time.Hour, time.Hour)
	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Running) != 0 {
		t.Errorf("Running = %+v, want stuck agent settled", rep.Running)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeRetry {
		t.Errorf("Results = %+v, want one retry", rep.Results)
	}
	w, _, _ := d.Store.Get(7, "")
	if w.Attempts != 1 {
		t.Errorf("Attempts = %d, want 1", w.Attempts)
	}
	waitGone(t, proc.Pid)
}

func TestOnce_StuckAgentBlockedAtMaxAttempts(t *testing.T) {
	d, gh, proc := stuckFixture(t, 2, time.Hour, time.Hour)
	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeBlocked {
		t.Fatalf("Results = %+v, want one blocked", rep.Results)
	}
	blocked := false
	for _, l := range gh.AddedLabels {
		if l.Number == 7 && l.Label == "blocked" {
			blocked = true
		}
	}
	if !blocked {
		t.Errorf("blocked label not added: %+v", gh.AddedLabels)
	}
	_ = proc
}

// waitGone polls until pid is dead or reaped. Asserting death instantly
// after SIGKILL flakes on loaded machines (kill returns before the target
// is scheduled to die), so poll with a deadline instead.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var ws syscall.WaitStatus
	for {
		wpid, werr := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if !(wpid == 0 && werr == nil) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still alive 10s after kill", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestOnce_BlockedCommentContainsLogTail(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	d.Opts.MaxAttempts = 1
	l.OnWait = func(c launchCall) error {
		// Production ExecLauncher creates the log dir; the fake mirrors it.
		if err := os.MkdirAll(filepath.Dir(c.LogPath), 0o755); err != nil {
			return err
		}
		var b strings.Builder
		for i := 1; i <= 100; i++ {
			b.WriteString("log line " + strconv.Itoa(i) + "\n")
		}
		if err := os.WriteFile(c.LogPath, []byte(b.String()), 0o644); err != nil {
			return err
		}
		return errors.New("exit status 1")
	}
	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if rep.Results[0].Outcome != OutcomeBlocked {
		t.Fatalf("outcome = %s, want blocked", rep.Results[0].Outcome)
	}
	if len(gh.Comments) != 1 {
		t.Fatalf("comments = %+v, want one blocked report", gh.Comments)
	}
	body := gh.Comments[0].Body
	for _, want := range []string{"exit status 1", "log line 100\n", "1"} {
		if !strings.Contains(body, want) {
			t.Errorf("blocked comment missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "\nlog line 1\n") {
		t.Errorf("blocked comment exceeds the tail cap (head lines present):\n%s", body)
	}
}

type fakeNotifier struct {
	mu    sync.Mutex
	calls []notifyCall
}

type notifyCall struct {
	title   string
	message string
}

func (f *fakeNotifier) Notify(title, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, notifyCall{title: title, message: message})
	return nil
}

func (f *fakeNotifier) titles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.title)
	}
	return out
}

func TestOnce_BlockedNotifies(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	d.Opts.MaxAttempts = 1
	n := &fakeNotifier{}
	d.Notify = n
	l.OnWait = func(c launchCall) error { return errors.New("exit status 1") }
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	found := false
	for _, title := range n.titles() {
		if strings.Contains(title, "#7") && strings.Contains(strings.ToLower(title), "blocked") {
			found = true
		}
	}
	if !found {
		t.Errorf("no blocked notification for #7: %v", n.titles())
	}
	_ = gh
}

func TestOnce_AllDoneNotifies(t *testing.T) {
	d, _, _, l := newFixture(t, 7)
	n := &fakeNotifier{}
	d.Notify = n
	l.OnWait = func(c launchCall) error { return errors.New("exit status 1") }
	d.Opts.MaxAttempts = 1
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	found := false
	for _, title := range n.titles() {
		if strings.Contains(strings.ToLower(title), "all done") {
			found = true
		}
	}
	if !found {
		t.Errorf("no all-done notification: %v", n.titles())
	}
}

func TestOnce_IdlePassStaysSilent(t *testing.T) {
	d, _, _, _ := newFixture(t)
	n := &fakeNotifier{}
	d.Notify = n
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(n.titles()) != 0 {
		t.Errorf("idle pass notified: %v", n.titles())
	}
}

func TestOnce_RetryDoesNotNotifyAllDone(t *testing.T) {
	d, _, _, l := newFixture(t, 7)
	n := &fakeNotifier{}
	d.Notify = n
	l.OnWait = func(c launchCall) error { return errors.New("exit status 1") }
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	for _, title := range n.titles() {
		if strings.Contains(strings.ToLower(title), "all done") {
			t.Errorf("retry pass must not report all done: %v", n.titles())
		}
	}
}

// queueFixture builds a dispatcher whose ready list is given verbatim so
// tests control Parent/BlockedBy/UpdatedAt. Parallel=1 keeps launch order
// deterministic; OnWait closes every issue so passes settle.
func queueFixture(t *testing.T, ready ...ports.IssueSummary) (*Dispatcher, *testutil.FakeGhClient, *fakeLauncher) {
	t.Helper()
	root := t.TempDir()
	gh := &testutil.FakeGhClient{Issues: map[int]ports.Issue{}, Labeled: map[string][]ports.IssueSummary{"ready": ready}}
	for _, s := range ready {
		gh.Issues[s.Number] = ports.Issue{Number: s.Number, Title: "dispatch me", Body: "body", State: "OPEN"}
	}
	l := &fakeLauncher{}
	l.OnWait = func(c launchCall) error {
		n := issueOf(c)
		iss := gh.Issues[n]
		iss.State = "CLOSED"
		gh.Issues[n] = iss
		return nil
	}
	d := &Dispatcher{
		Gh: gh, Git: &fakeGit{root: root, origin: "github.com/o/r"}, Launcher: l,
		Store: &state.Store{Path: filepath.Join(t.TempDir(), "workflows.json")},
		Opts:  Options{Parallel: 1, Agent: "claude", LogDir: filepath.Join(t.TempDir(), "logs"), WorkDir: root},
	}
	return d, gh, l
}

func launchedOrder(l *fakeLauncher) []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []int
	for _, c := range l.Calls {
		out = append(out, issueOf(c))
	}
	return out
}

// Issue #207: dispatch order follows the parent (tracking) issue's
// sub-issue order, not `gh issue list` order.
func TestOnce_SubIssueOrderControlsLaunchOrder(t *testing.T) {
	base := time.Now()
	d, gh, l := queueFixture(t,
		ports.IssueSummary{Number: 3, Parent: 50, UpdatedAt: base},
		ports.IssueSummary{Number: 1, Parent: 50, UpdatedAt: base.Add(time.Hour)},
		ports.IssueSummary{Number: 2, Parent: 50, UpdatedAt: base.Add(2 * time.Hour)},
	)
	gh.SubIssueLists = map[int]ports.SubIssueList{
		50: {State: "OPEN", Numbers: []int{1, 2, 3}},
	}

	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if got, want := launchedOrder(l), []int{1, 2, 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("launch order = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(gh.SubIssuesCalls, []int{50}) {
		t.Errorf("SubIssues calls = %v, want [50]", gh.SubIssuesCalls)
	}
}

// An open blocker defers a ready issue without labelling it; it dispatches
// once the blocker is closed.
func TestOnce_OpenBlockerDefersIssue(t *testing.T) {
	d, gh, l := queueFixture(t,
		ports.IssueSummary{Number: 8, BlockedBy: []ports.IssueDependency{{Number: 35, State: "OPEN"}}},
		ports.IssueSummary{Number: 9},
	)

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if got, want := launchedOrder(l), []int{9}; !reflect.DeepEqual(got, want) {
		t.Errorf("launch order = %v, want %v (#8 must be deferred)", got, want)
	}
	if !reflect.DeepEqual(rep.Deferred, []int{8}) {
		t.Errorf("deferred = %v, want [8]", rep.Deferred)
	}

	// #9 closed in pass 1, so a real `--state open` listing drops it.
	gh.Labeled["ready"] = []ports.IssueSummary{
		{Number: 8, BlockedBy: []ports.IssueDependency{{Number: 35, State: "CLOSED"}}},
	}
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if got, want := launchedOrder(l), []int{9, 8}; !reflect.DeepEqual(got, want) {
		t.Errorf("launch order after unblock = %v, want %v", got, want)
	}
}

// Untracked ready issues run after every tracked group.
func TestOnce_UntrackedIssueRunsAfterTracked(t *testing.T) {
	base := time.Now()
	d, gh, l := queueFixture(t,
		ports.IssueSummary{Number: 9, UpdatedAt: base}, // no parent
		ports.IssueSummary{Number: 2, Parent: 50, UpdatedAt: base.Add(2 * time.Hour)},
		ports.IssueSummary{Number: 1, Parent: 50, UpdatedAt: base.Add(time.Hour)},
	)
	gh.SubIssueLists = map[int]ports.SubIssueList{
		50: {State: "OPEN", Numbers: []int{1, 2}},
	}

	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if got, want := launchedOrder(l), []int{1, 2, 9}; !reflect.DeepEqual(got, want) {
		t.Errorf("launch order = %v, want %v", got, want)
	}
}

// A closed tracking issue no longer orders its sub-issues; they fall back
// to updatedAt order among the untracked.
func TestOnce_ClosedParentDoesNotOrder(t *testing.T) {
	base := time.Now()
	d, gh, l := queueFixture(t,
		ports.IssueSummary{Number: 2, Parent: 50, UpdatedAt: base.Add(2 * time.Hour)},
		ports.IssueSummary{Number: 1, Parent: 50, UpdatedAt: base.Add(time.Hour)},
	)
	gh.SubIssueLists = map[int]ports.SubIssueList{
		50: {State: "CLOSED", Numbers: []int{2, 1}},
	}

	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if got, want := launchedOrder(l), []int{1, 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("launch order = %v, want %v (updatedAt order)", got, want)
	}
}

// Mixed parents are dispatched as whole groups in parent-number order.
func TestOnce_MultipleParentsGroupByParentNumber(t *testing.T) {
	d, gh, l := queueFixture(t,
		ports.IssueSummary{Number: 6, Parent: 60},
		ports.IssueSummary{Number: 1, Parent: 50},
		ports.IssueSummary{Number: 5, Parent: 60},
		ports.IssueSummary{Number: 2, Parent: 50},
	)
	gh.SubIssueLists = map[int]ports.SubIssueList{
		50: {State: "OPEN", Numbers: []int{1, 2}},
		60: {State: "OPEN", Numbers: []int{5, 6}},
	}

	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if got, want := launchedOrder(l), []int{1, 2, 5, 6}; !reflect.DeepEqual(got, want) {
		t.Errorf("launch order = %v, want %v", got, want)
	}
}

// A SubIssues lookup failure must not stall the pass: the affected group
// falls back to untracked ordering.
func TestOnce_SubIssuesErrorFallsBack(t *testing.T) {
	base := time.Now()
	d, gh, l := queueFixture(t,
		ports.IssueSummary{Number: 2, Parent: 50, UpdatedAt: base.Add(2 * time.Hour)},
		ports.IssueSummary{Number: 1, Parent: 50, UpdatedAt: base.Add(time.Hour)},
	)
	gh.SubIssuesErr = errors.New("gh api down")

	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if got, want := launchedOrder(l), []int{1, 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("launch order = %v, want %v (updatedAt order)", got, want)
	}
}

// OrderReady is the queue ordering shared with the inbox Ready section
// (issue #212): sub-issue rank first (parent groups in parent-number
// order), untracked issues last in updatedAt order.
func TestOrderReady_SharedOrdering(t *testing.T) {
	base := time.Now()
	ready := []ports.IssueSummary{
		{Number: 3, Parent: 50, UpdatedAt: base},
		{Number: 9, UpdatedAt: base.Add(-time.Hour)}, // untracked
		{Number: 1, Parent: 50, UpdatedAt: base.Add(time.Hour)},
		{Number: 6, Parent: 60, UpdatedAt: base.Add(-time.Hour)},
		{Number: 2, Parent: 50, UpdatedAt: base.Add(2 * time.Hour)},
	}
	gh := &testutil.FakeGhClient{SubIssueLists: map[int]ports.SubIssueList{
		50: {State: "OPEN", Numbers: []int{1, 2, 3}},
		60: {State: "OPEN", Numbers: []int{6}},
	}}
	ordered := OrderReady(ready, func(p int) (ports.SubIssueList, error) {
		return gh.SubIssues(context.Background(), p)
	})
	var got []int
	for _, s := range ordered {
		got = append(got, s.Number)
	}
	if want := []int{1, 2, 3, 6, 9}; !reflect.DeepEqual(got, want) {
		t.Errorf("OrderReady = %v, want %v", got, want)
	}
	// The input slice must not be reordered in place: callers keep the raw
	// listing for other section bookkeeping.
	if ready[0].Number != 3 {
		t.Errorf("OrderReady mutated its input: %v", ready)
	}
}

func TestOpenBlocker(t *testing.T) {
	s := ports.IssueSummary{BlockedBy: []ports.IssueDependency{
		{Number: 34, State: "CLOSED"},
		{Number: 35, State: "OPEN"},
	}}
	if n, ok := OpenBlocker(s); !ok || n != 35 {
		t.Errorf("OpenBlocker = %d,%v, want 35,true", n, ok)
	}
	if _, ok := OpenBlocker(ports.IssueSummary{}); ok {
		t.Error("OpenBlocker on no deps = true, want false")
	}
	if _, ok := OpenBlocker(ports.IssueSummary{BlockedBy: []ports.IssueDependency{{Number: 34, State: "CLOSED"}}}); ok {
		t.Error("OpenBlocker on closed dep = true, want false")
	}
}

// Issue #213: a transitive blocked-by cycle (A→B→C→A) leaves every member
// deferred forever — a silent deadlock. The pass must report the cycle path
// on each member issue, once per unique cycle, and never re-report it while
// the report comment is still on GitHub.
func TestOnce_DependencyCycleCommentedOnce(t *testing.T) {
	d, gh, l := queueFixture(t,
		ports.IssueSummary{Number: 1, BlockedBy: []ports.IssueDependency{{Number: 2, State: "OPEN"}}},
		ports.IssueSummary{Number: 2, BlockedBy: []ports.IssueDependency{{Number: 3, State: "OPEN"}}},
		ports.IssueSummary{Number: 3, BlockedBy: []ports.IssueDependency{{Number: 1, State: "OPEN"}}},
		ports.IssueSummary{Number: 9},
	)

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if !reflect.DeepEqual(rep.Deferred, []int{1, 2, 3}) {
		t.Errorf("deferred = %v, want [1 2 3]", rep.Deferred)
	}
	if got, want := launchedOrder(l), []int{9}; !reflect.DeepEqual(got, want) {
		t.Errorf("launch order = %v, want %v (cycle members stay deferred, no forced dispatch)", got, want)
	}
	for n := 1; n <= 3; n++ {
		var bodies []string
		for _, c := range gh.Comments {
			if c.Number == n {
				bodies = append(bodies, c.Body)
			}
		}
		if len(bodies) != 1 {
			t.Fatalf("cycle comments on #%d = %d, want 1: %+v", n, len(bodies), gh.Comments)
		}
		if !strings.Contains(bodies[0], "#1 → #2 → #3 → #1") {
			t.Errorf("comment on #%d lacks the cycle path:\n%s", n, bodies[0])
		}
	}
	for _, c := range gh.Comments {
		if c.Number == 9 {
			t.Errorf("non-cycle issue #9 got a cycle comment: %+v", c)
		}
	}

	// Mirror GitHub: posted comments become existing comments. Pass 2 must
	// re-check them and post nothing for the same cycle.
	gh.CommentsByNo = map[int][]ports.Comment{}
	for _, c := range gh.Comments {
		gh.CommentsByNo[c.Number] = append(gh.CommentsByNo[c.Number], ports.Comment{Body: c.Body})
	}
	gh.Labeled["ready"] = gh.Labeled["ready"][:3] // #9 closed in pass 1
	before := len(gh.Comments)
	rep, err = d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if len(gh.Comments) != before {
		t.Errorf("cycle re-reported on pass 2: %+v", gh.Comments[before:])
	}
	if len(gh.CommentsCalls) == 0 {
		t.Error("pass 2 never consulted existing comments; dedupe cannot work")
	}
	if !reflect.DeepEqual(rep.Deferred, []int{1, 2, 3}) {
		t.Errorf("pass 2 deferred = %v, want [1 2 3]", rep.Deferred)
	}
}

// Without a cycle, comment-related API calls must not run even when the
// pass has a deferred issue (blocked by a non-ready issue).
func TestOnce_NoCycleMakesNoCommentCalls(t *testing.T) {
	d, gh, _ := queueFixture(t,
		ports.IssueSummary{Number: 8, BlockedBy: []ports.IssueDependency{{Number: 35, State: "OPEN"}}},
		ports.IssueSummary{Number: 9},
	)
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(gh.CommentsCalls) != 0 || len(gh.Comments) != 0 {
		t.Errorf("comment API used without a cycle: calls=%v comments=%+v", gh.CommentsCalls, gh.Comments)
	}
}

// With no deferred issues the pass must not touch the comment API either.
func TestOnce_NoDeferredMakesNoCommentCalls(t *testing.T) {
	d, gh, _ := queueFixture(t,
		ports.IssueSummary{Number: 1},
		ports.IssueSummary{Number: 9},
	)
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(gh.CommentsCalls) != 0 || len(gh.Comments) != 0 {
		t.Errorf("comment API used with nothing deferred: calls=%v comments=%+v", gh.CommentsCalls, gh.Comments)
	}
}

// Deferred issues are still pending work, so they suppress the all-done
// notification even when everything dispatched completed.
func TestOnce_DeferredDoesNotNotifyAllDone(t *testing.T) {
	d, gh, _ := queueFixture(t,
		ports.IssueSummary{Number: 8, BlockedBy: []ports.IssueDependency{{Number: 35, State: "OPEN"}}},
		ports.IssueSummary{Number: 9},
	)
	n := &fakeNotifier{}
	d.Notify = n
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	for _, title := range n.titles() {
		if strings.Contains(strings.ToLower(title), "all done") {
			t.Errorf("deferred pass must not report all done: %v", n.titles())
		}
	}
	_ = gh
}

// issue #274 review: a run settled by reconnect (watchdog kill or a
// restarted lead) must also leave one ledger line, attributed to the agent
// that actually ran.
func TestOnce_RecordsReconnectedSettleInLedger(t *testing.T) {
	d, gh, git, _ := newFixture(t, 5)
	ledgerPath := filepath.Join(t.TempDir(), "runs.jsonl")
	d.Opts.LedgerPath = ledgerPath
	seedRunning(t, d, git, 5, 999)
	iss := gh.Issues[5]
	iss.State = "OPEN"
	gh.Issues[5] = iss
	d.ProcessAlive = func(int) bool { return false }

	opts := d.Opts.withDefaults()
	if _, settled, err := d.reconnect(context.Background(), opts); err != nil {
		t.Fatalf("reconnect: %v", err)
	} else if len(settled) != 1 {
		t.Fatalf("settled = %d, want 1", len(settled))
	}
	recs, err := ledger.Read(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if recs[0].Issue != 5 || recs[0].Phase != ledger.PhaseRun {
		t.Fatalf("record = %+v", recs[0])
	}
	if recs[0].Agent != "claude" {
		t.Fatalf("agent = %q, want the recorded agent (claude)", recs[0].Agent)
	}
	if recs[0].Repo != "o/r" {
		t.Fatalf("repo = %q, want o/r", recs[0].Repo)
	}
	if recs[0].Outcome != string(OutcomeRetry) {
		t.Fatalf("outcome = %q, want retry (attempts 1 < max)", recs[0].Outcome)
	}

	// The PID is cleared by the first settle; a second reconnect must not
	// append the same run again.
	if _, settled, err := d.reconnect(context.Background(), opts); err != nil {
		t.Fatalf("second reconnect: %v", err)
	} else if len(settled) != 0 {
		t.Fatalf("second reconnect settled %d, want 0", len(settled))
	}
	recs, err = ledger.Read(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("records after second reconnect = %d, want 1", len(recs))
	}
}

// issue #295: dispatch freezes the issue body's scenario before the agent
// starts, so the implementation cannot influence it.
func TestOnce_FreezesBodyScenarioBeforeLaunch(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	iss := gh.Issues[7]
	iss.Body = "# x\n\n## シナリオ\n\n1. `go test ./...` が通る\n"
	gh.Issues[7] = iss
	l.OnWait = func(c launchCall) error {
		path := scenario.Path(filepath.Dir(d.Store.Path), "o/r", 7)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("scenario not frozen before launch: %v", err)
		} else if !strings.Contains(string(raw), "## Steps") {
			t.Errorf("frozen scenario = %q, want ## Steps", raw)
		}
		iss := gh.Issues[7]
		iss.State = "CLOSED"
		gh.Issues[7] = iss
		return nil
	}

	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(l.Calls) != 1 {
		t.Fatalf("launch calls = %d, want 1", len(l.Calls))
	}
}

// issue #308: Wake() interrupts Loop's interval sleep so newly readied issues
// dispatch immediately instead of waiting 30s.
func TestLoop_WakeTriggersImmediatePass(t *testing.T) {
	d, gh, _, l := newFixture(t) // starts with 0 ready issues
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	launched := make(chan struct{}, 1)
	l.OnWait = func(c launchCall) error {
		gh.WithLock(func() {
			iss := gh.Issues[7]
			iss.State = "CLOSED"
			gh.Issues[7] = iss
		})
		select {
		case launched <- struct{}{}:
		default:
		}
		return nil
	}

	done := make(chan error, 1)
	go func() {
		done <- d.Loop(ctx, 10*time.Second)
	}()

	time.Sleep(30 * time.Millisecond)
	gh.WithLock(func() {
		gh.Issues[7] = ports.Issue{Number: 7, Title: "wake test", Body: "body", State: "OPEN"}
		gh.Labeled["ready"] = []ports.IssueSummary{{Number: 7, Title: "wake test"}}
	})
	d.Wake()

	select {
	case <-launched:
	case <-time.After(1 * time.Second):
		t.Fatal("Wake() did not trigger immediate dispatch pass within 1s")
	}
	// Wait for runOne (evaluate + defer recordRun) to finish touching Store/TempDir
	// before cancelling Loop and returning from the test.
	waitFor(t, "dispatched run settled", func() bool {
		recs, err := ledger.Read(ledger.Path(d.Store.Path))
		return err == nil && len(recs) == 1
	})
	cancel()
	<-done
}

// issue #309: on retry, BuildPrompt includes the previous attempt's failure
// cause (LastError) and any issue comments added since the issue was filed.
func TestOnce_RetryInjectsLastErrorAndCommentsIntoPrompt(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}
	attempt := 0
	d.Land = func(_ context.Context, issue, pr int) error {
		attempt++
		if attempt == 1 {
			return errors.New("CI check unit-test failed: expected 200 got 500")
		}
		iss := gh.Issues[issue]
		iss.State = "CLOSED"
		gh.Issues[issue] = iss
		return nil
	}

	// Pass 1 fails during Land -> OutcomeRetry, storing LastError.
	rep1, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #1: %v", err)
	}
	if len(rep1.Results) != 1 || rep1.Results[0].Outcome != OutcomeRetry {
		t.Fatalf("Once #1 results = %+v, want OutcomeRetry", rep1.Results)
	}
	w, ok, err := d.Store.Get(7, "")
	if err != nil || !ok {
		t.Fatalf("Store.Get(7) = %v, %v", ok, err)
	}
	if !strings.Contains(w.LastError, "expected 200 got 500") {
		t.Errorf("w.LastError = %q, want CI failure message", w.LastError)
	}

	// Human/reviewer adds a comment before Pass 2.
	gh.CommentsByNo = map[int][]ports.Comment{
		7: {{Author: "alice", Body: "Check nil pointer in handler.go"}},
	}

	rep2, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if len(rep2.Results) != 1 || rep2.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("Once #2 results = %+v, want OutcomeCompleted", rep2.Results)
	}
	if len(l.Calls) != 2 {
		t.Fatalf("launch calls = %d, want 2", len(l.Calls))
	}
	secondArgv := strings.Join(l.Calls[1].Argv, " ")
	for _, want := range []string{"expected 200 got 500", "Check nil pointer in handler.go", "再発防止原則", "3レイヤー"} {
		if !strings.Contains(secondArgv, want) {
			t.Errorf("second attempt prompt missing %q:\n%s", want, secondArgv)
		}
	}
}

// issue #309: when Land stops on a protected-file guardrail (--override-guardrail),
// dispatch blocks the issue immediately for human approval instead of wasting
// remaining agent attempts.
func TestOnce_GuardrailPauseBlocksImmediatelyWithoutRetrying(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}
	d.Land = func(_ context.Context, issue, pr int) error {
		return errors.New("CI passed for PR #9, but it touches protected files (AGENTS.md). A human must run with --override-guardrail to merge.")
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeBlocked {
		t.Fatalf("results = %+v, want immediate OutcomeBlocked on guardrail stop", rep.Results)
	}
	if len(l.Calls) != 1 {
		t.Errorf("launch calls = %d, want 1", len(l.Calls))
	}
}

// issue #310: when the primary agent fails due to a rate limit / quota error
// (429, quota exceeded, etc.), dispatch automatically fails over to the next
// configured FallbackAgents entry without burning an issue retry attempt.
func TestOnce_QuotaErrorFailsOverToFallbackAgentWithoutBurningAttempts(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	d.Opts.Agent = "claude"
	d.Opts.FallbackAgents = []string{"codex"}
	d.Opts.MaxAttempts = 1 // even with MaxAttempts=1, quota failover must not block #7

	l.OnWait = func(c launchCall) error {
		if c.Argv[0] == "claude" {
			_ = os.WriteFile(c.LogPath, []byte("Error: 429 Too Many Requests - rate limit exceeded\n"), 0o644)
			return errors.New("exit status 1")
		}
		iss := gh.Issues[7]
		iss.State = "CLOSED"
		gh.Issues[7] = iss
		return nil
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("results = %+v, want OutcomeCompleted after failover to codex", rep.Results)
	}
	if rep.Results[0].Attempts != 0 {
		t.Errorf("Attempts = %d, want 0 (quota error must not consume attempts)", rep.Results[0].Attempts)
	}
	if len(l.Calls) != 2 {
		t.Fatalf("launch calls = %d, want 2 (claude then codex)", len(l.Calls))
	}
	if l.Calls[0].Argv[0] != "claude" || l.Calls[1].Argv[0] != "codex" {
		t.Errorf("launched binaries = [%s, %s], want [claude, codex]", l.Calls[0].Argv[0], l.Calls[1].Argv[0])
	}
}

func TestOnce_LandConflictSpawnsConflictResolutionWithoutBurningAttempts(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	d.Opts.MaxAttempts = 1
	d.Opts.MaxConflictAttempts = 2
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}

	// Simulate an issue that had already reached attempt 0/1: on land conflict it
	// must NOT burn MaxAttempts and instead schedule a dedicated rebase turn.
	landCalls := 0
	d.Land = func(_ context.Context, issue, pr int) error {
		landCalls++
		if landCalls == 1 {
			return errors.New("PR #9: merge conflict; resolve it first (checks will not run)")
		}
		iss := gh.Issues[issue]
		iss.State = "CLOSED"
		gh.Issues[issue] = iss
		return nil
	}

	rep1, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #1: %v", err)
	}
	if len(rep1.Results) != 1 || rep1.Results[0].Outcome != OutcomeRetry {
		t.Fatalf("Once #1 results = %+v, want OutcomeRetry on conflict", rep1.Results)
	}
	w, ok, err := d.Store.Get(7, "")
	if err != nil || !ok {
		t.Fatalf("Store.Get(7): %v, %v", ok, err)
	}
	if w.Attempts != 0 {
		t.Errorf("Attempts = %d, want 0 (conflict recovery uses separate budget)", w.Attempts)
	}
	if w.ConflictAttempts != 1 || !w.ConflictPending {
		t.Errorf("ConflictAttempts=%d ConflictPending=%v, want 1 / true", w.ConflictAttempts, w.ConflictPending)
	}

	rep2, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if len(rep2.Results) != 1 || rep2.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("Once #2 results = %+v, want OutcomeCompleted after conflict resolution", rep2.Results)
	}
	if len(l.Calls) != 2 {
		t.Fatalf("launch calls = %d, want 2", len(l.Calls))
	}
	conflictPrompt := strings.Join(l.Calls[1].Argv, " ")
	for _, want := range []string{"git fetch", "git rebase", "force-with-lease", "PR #9"} {
		if !strings.Contains(conflictPrompt, want) {
			t.Errorf("conflict resolution prompt missing %q:\n%s", want, conflictPrompt)
		}
	}
	wAfter, _, _ := d.Store.Get(7, "")
	if wAfter.ConflictPending {
		t.Errorf("ConflictPending remained true after recovery")
	}
}

func TestOnce_LandConflictBlocksWhenConflictAttemptsExhausted(t *testing.T) {
	d, gh, _, _ := newFixture(t, 7)
	d.Opts.MaxConflictAttempts = 2
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}
	d.Land = func(_ context.Context, issue, pr int) error {
		return errors.New("PR #9: merge conflict; resolve it first (checks will not run)")
	}

	for i := 1; i <= 2; i++ {
		rep, err := d.Once(context.Background())
		if err != nil {
			t.Fatalf("Once #%d: %v", i, err)
		}
		if rep.Results[0].Outcome != OutcomeRetry {
			t.Fatalf("Once #%d outcome = %v, want OutcomeRetry", i, rep.Results[0].Outcome)
		}
	}
	rep3, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #3: %v", err)
	}
	if rep3.Results[0].Outcome != OutcomeBlocked {
		t.Fatalf("Once #3 outcome = %v, want OutcomeBlocked after conflict attempts exhausted", rep3.Results[0].Outcome)
	}
}

func TestOnce_ReReadiedBlockedIssueResetsAndDispatches(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	// Seed a previously blocked workflow (like smap #3 after max attempts).
	if err := d.Store.Upsert(state.Workflow{
		Issue:            7,
		Repository:       "github.com/o/r",
		Branch:           "issue/7-dispatch-me",
		Status:           state.StatusBlocked,
		Attempts:         3,
		ConflictAttempts: 2,
		ConflictPending:  true,
		LastError:        "land failed",
	}); err != nil {
		t.Fatal(err)
	}
	// Human removed `blocked` and re-added `ready` on GitHub.
	iss := gh.Issues[7]
	iss.Labels = []string{"ready", "risk:b"}
	gh.Issues[7] = iss

	l.OnWait = func(c launchCall) error {
		closed := gh.Issues[7]
		closed.State = "CLOSED"
		gh.Issues[7] = closed
		return nil
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("results = %+v, want OutcomeCompleted when human re-readied blocked issue", rep.Results)
	}
	if len(l.Calls) != 1 {
		t.Errorf("launch calls = %d, want 1", len(l.Calls))
	}
}

func TestExecLauncher_WatchdogKillsSilentHang(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("HANG_PID_FILE", pidFile)
	testutil.InstallDummy(t, "claude", "echo $$ > \"$HANG_PID_FILE\"\nsleep 60")

	l := &ExecLauncher{
		StuckAfter:   150 * time.Millisecond,
		PollInterval: 20 * time.Millisecond,
	}
	logPath := filepath.Join(t.TempDir(), "logs", "hang.log")
	proc, err := l.Start(context.Background(), t.TempDir(), []string{"claude", "-p", "hang"}, logPath)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	start := time.Now()
	waitErr := proc.Wait()
	if waitErr == nil {
		t.Fatal("silent hanging agent Wait() = nil, want StalledError")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("watchdog took too long: %s", time.Since(start))
	}
	var se *watchdog.StalledError
	if !errors.As(waitErr, &se) {
		t.Fatalf("Wait() = %v (%T), want *watchdog.StalledError", waitErr, waitErr)
	}
	var hi *watchdog.HealthIssue
	if !errors.As(waitErr, &hi) || hi.Kind != watchdog.KindStall {
		t.Errorf("Wait() health issue = %+v, want KindStall", hi)
	}
	pidB, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(pidB)))
	if pid > 0 && syscall.Kill(pid, 0) == nil {
		t.Errorf("agent pid %d still alive after stall kill", pid)
	}
}

func TestExecLauncher_WatchdogKillsThrashingLoop(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("THRASH_PID_FILE", pidFile)
	testutil.InstallDummy(t, "claude", `echo $$ > "$THRASH_PID_FILE"
for i in 1 2 3 4 5 6; do
  echo "Error: tool failed: permission denied"
  sleep 0.02
done
sleep 60`)

	l := &ExecLauncher{
		StuckAfter:      30 * time.Minute,
		PollInterval:    20 * time.Millisecond,
		ThrashThreshold: 5,
	}
	logPath := filepath.Join(t.TempDir(), "logs", "thrash.log")
	proc, err := l.Start(context.Background(), t.TempDir(), []string{"claude", "-p", "thrash"}, logPath)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitErr := proc.Wait()
	if waitErr == nil {
		t.Fatal("thrashing agent Wait() = nil, want StalledError")
	}
	var se *watchdog.StalledError
	if !errors.As(waitErr, &se) {
		t.Fatalf("Wait() = %v (%T), want *watchdog.StalledError", waitErr, waitErr)
	}
	var hi *watchdog.HealthIssue
	if !errors.As(waitErr, &hi) || hi.Kind != watchdog.KindThrashing {
		t.Errorf("Wait() health issue = %+v, want KindThrashing", hi)
	}
	if !strings.Contains(waitErr.Error(), "thrashing") {
		t.Errorf("Wait() = %q, want thrashing mention", waitErr.Error())
	}
	pidB, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(pidB)))
	if pid > 0 && syscall.Kill(pid, 0) == nil {
		t.Errorf("agent pid %d still alive after thrashing kill", pid)
	}
}

func TestOnce_LiveWatchdogStopsStalledAgent(t *testing.T) {
	testutil.InstallDummy(t, "claude", "sleep 60")
	root := t.TempDir()
	gh := &testutil.FakeGhClient{
		Issues:  map[int]ports.Issue{7: {Number: 7, Title: "hang", Body: "body", State: "OPEN"}},
		Labeled: map[string][]ports.IssueSummary{"ready": {{Number: 7, Title: "hang"}}},
	}
	d := &Dispatcher{
		Gh:       gh,
		Git:      &fakeGit{root: root, origin: "github.com/o/r"},
		Store:    &state.Store{Path: filepath.Join(t.TempDir(), "workflows.json")},
		Launcher: &ExecLauncher{PollInterval: 20 * time.Millisecond},
		Opts: Options{
			Parallel:    1,
			Agent:       "claude",
			MaxAttempts: 2,
			StuckAfter:  150 * time.Millisecond,
			LogDir:      filepath.Join(t.TempDir(), "logs"),
			WorkDir:     root,
		},
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeRetry {
		t.Fatalf("results = %+v, want OutcomeRetry", rep.Results)
	}
	if rep.Results[0].Err == nil || !strings.Contains(rep.Results[0].Err.Error(), "stalled") {
		t.Errorf("err = %v, want stalled error", rep.Results[0].Err)
	}
}

func TestOnce_RetryInjectsStructuredHandoffWithPRCommentsAndDiffStat(t *testing.T) {
	d, gh, fgit, l := newFixture(t, 7)
	fgit.diffStat = " internal/handler.go | 12 +++++++-----\n 1 file changed, 7 insertions(+), 5 deletions(-)"
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}
	attempt := 0
	l.OnWait = func(c launchCall) error {
		attempt++
		if attempt == 1 {
			_ = os.MkdirAll(filepath.Dir(c.LogPath), 0o755)
			_ = os.WriteFile(c.LogPath, []byte("building...\nError: panic in handler.go line 42\n"), 0o644)
			return errors.New("exit status 1")
		}
		iss := gh.Issues[7]
		iss.State = "CLOSED"
		gh.Issues[7] = iss
		return nil
	}

	rep1, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #1: %v", err)
	}
	if rep1.Results[0].Outcome != OutcomeRetry {
		t.Fatalf("Once #1 outcome = %v, want OutcomeRetry", rep1.Results[0].Outcome)
	}

	gh.PRThread = []ports.Comment{
		{Author: "reviewer", Body: "lead review: NEEDS_WORK - add nil check in handler.go"},
	}

	rep2, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if rep2.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("Once #2 outcome = %v, want OutcomeCompleted", rep2.Results[0].Outcome)
	}
	if len(l.Calls) != 2 {
		t.Fatalf("launch calls = %d, want 2", len(l.Calls))
	}
	secondPrompt := strings.Join(l.Calls[1].Argv, " ")
	for _, want := range []string{
		"前回試行からの構造化引継ぎ",
		"exit status 1",
		"panic in handler.go line 42",
		"NEEDS_WORK - add nil check in handler.go",
		"internal/handler.go | 12 +++++++-----",
	} {
		if !strings.Contains(secondPrompt, want) {
			t.Errorf("second attempt prompt missing %q:\n%s", want, secondPrompt)
		}
	}
	if len(gh.PRThreadCalls) == 0 || gh.PRThreadCalls[0] != 9 {
		t.Errorf("PRThreadCalls = %v, want [9]", gh.PRThreadCalls)
	}
}

func TestOnce_ExistingOpenPRInjectsReviewCommentsOnInitialRun(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 12}
	gh.PRThread = []ports.Comment{
		{Author: "lead-bot", Body: "Review verdict: fix boundary test"},
	}
	l.OnWait = func(c launchCall) error {
		iss := gh.Issues[7]
		iss.State = "CLOSED"
		gh.Issues[7] = iss
		return nil
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("outcome = %v, want OutcomeCompleted", rep.Results[0].Outcome)
	}
	prompt := strings.Join(l.Calls[0].Argv, " ")
	if !strings.Contains(prompt, "fix boundary test") || !strings.Contains(prompt, "PR #12") {
		t.Errorf("initial run with existing open PR missing PR review comment:\n%s", prompt)
	}
}

func TestOnce_RecordsUsageMetricsAndFailureReasonsToLedger(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	ledgerPath := filepath.Join(t.TempDir(), "runs.jsonl")
	d.Opts.LedgerPath = ledgerPath
	d.Opts.MaxAttempts = 2
	d.Opts.MaxConflictAttempts = 2
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}

	landCalls := 0
	d.Land = func(_ context.Context, issue, pr int) error {
		landCalls++
		if landCalls == 1 {
			return errors.New("PR #9: merge conflict; resolve it first")
		}
		iss := gh.Issues[issue]
		iss.State = "CLOSED"
		gh.Issues[issue] = iss
		return nil
	}

	l.OnWait = func(c launchCall) error {
		logBody := strings.Join([]string{
			`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read"},{"type":"tool_use","name":"Edit"}]}}`,
			`{"type":"result","is_error":false,"result":"done","total_cost_usd":0.032,"usage":{"input_tokens":900,"output_tokens":180}}`,
		}, "\n") + "\n"
		return os.WriteFile(c.LogPath, []byte(logBody), 0o644)
	}

	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once #1: %v", err)
	}
	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once #2: %v", err)
	}

	recs, err := ledger.Read(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	if recs[0].FailureReason != ledger.FailureMergeConflict {
		t.Errorf("rec[0].FailureReason = %q, want %q", recs[0].FailureReason, ledger.FailureMergeConflict)
	}
	if recs[0].ToolCalls != 2 || recs[0].InputTokens != 900 || recs[0].OutputTokens != 180 || recs[0].CostUSD < 0.031 {
		t.Errorf("rec[0] usage = %+v", recs[0])
	}
	if recs[1].Outcome != ledger.OutcomeCompleted || recs[1].FailureReason != "" {
		t.Errorf("rec[1] outcome/reason = %+v", recs[1])
	}
	if recs[1].ConflictRecoveries != 1 {
		t.Errorf("rec[1].ConflictRecoveries = %d, want 1", recs[1].ConflictRecoveries)
	}
}

func TestOnce_RecordsStallFailureReasonToLedger(t *testing.T) {
	d, _, _, _ := newFixture(t, 7)
	ledgerPath := filepath.Join(t.TempDir(), "runs.jsonl")
	d.Opts.LedgerPath = ledgerPath
	d.Opts.MaxAttempts = 1
	d.Opts.StuckAfter = time.Minute

	logPath := filepath.Join(t.TempDir(), "stuck.log")
	if err := os.WriteFile(logPath, []byte("waiting\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(logPath, old, old)
	_ = d.Store.Upsert(state.Workflow{
		Issue: 7, Repository: "github.com/o/r", Branch: "issue/7-dispatch-me",
		Status: state.StatusInProgress, Agent: "claude", PID: 12345, LogPath: logPath, StartedAt: old,
	})
	d.ProcessAlive = func(int) bool { return true }
	d.Kill = func(int) error { return nil }

	if _, err := d.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	recs, err := ledger.Read(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].FailureReason != ledger.FailureStallTimeout {
		t.Fatalf("records = %+v, want failure_reason=%q", recs, ledger.FailureStallTimeout)
	}
}

func TestLoop_ContinuousSlotRefillOnEarlyCompletionAndUnblock(t *testing.T) {
	d, gh, _, l := newFixture(t, 1, 2)
	d.Opts.Parallel = 2

	// #3 starts ready but blocked-by #2.
	gh.WithLock(func() {
		gh.Issues[3] = ports.Issue{Number: 3, Title: "unblocked third", Body: "body", State: "OPEN"}
		gh.Labeled["ready"] = append(gh.Labeled["ready"], ports.IssueSummary{
			Number:    3,
			Title:     "unblocked third",
			BlockedBy: []ports.IssueDependency{{Number: 2, State: "OPEN"}},
		})
	})

	release1 := make(chan struct{})
	started1 := make(chan struct{}, 1)
	done1 := make(chan struct{}, 1)
	done2 := make(chan struct{}, 1)
	done3 := make(chan struct{}, 1)
	done4 := make(chan struct{}, 1)

	l.OnWait = func(c launchCall) error {
		n := issueOf(c)
		switch n {
		case 1:
			select {
			case started1 <- struct{}{}:
			default:
			}
			<-release1
			gh.WithLock(func() {
				iss := gh.Issues[1]
				iss.State = "CLOSED"
				gh.Issues[1] = iss
				gh.Labeled["ready"] = filterSummary(gh.Labeled["ready"], 1)
			})
			select {
			case done1 <- struct{}{}:
			default:
			}
		case 2:
			gh.WithLock(func() {
				iss := gh.Issues[2]
				iss.State = "CLOSED"
				gh.Issues[2] = iss
				// Closing #2 unblocks #3.
				var next []ports.IssueSummary
				for _, s := range gh.Labeled["ready"] {
					if s.Number == 2 {
						continue
					}
					if s.Number == 3 {
						s.BlockedBy = []ports.IssueDependency{{Number: 2, State: "CLOSED"}}
					}
					next = append(next, s)
				}
				gh.Labeled["ready"] = next
			})
			select {
			case done2 <- struct{}{}:
			default:
			}
		case 3:
			gh.WithLock(func() {
				iss := gh.Issues[3]
				iss.State = "CLOSED"
				gh.Issues[3] = iss
				gh.Labeled["ready"] = filterSummary(gh.Labeled["ready"], 3)
			})
			select {
			case done3 <- struct{}{}:
			default:
			}
		case 4:
			gh.WithLock(func() {
				iss := gh.Issues[4]
				iss.State = "CLOSED"
				gh.Issues[4] = iss
				gh.Labeled["ready"] = filterSummary(gh.Labeled["ready"], 4)
			})
			select {
			case done4 <- struct{}{}:
			default:
			}
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loopErr := make(chan error, 1)
	go func() {
		loopErr <- d.Loop(ctx, 10*time.Second)
	}()

	select {
	case <-started1:
	case <-time.After(2 * time.Second):
		t.Fatal("#1 did not start")
	}
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("#2 did not finish")
	}

	// #3 (unblocked by #2) must start and finish while #1 is still blocked on release1.
	select {
	case <-done3:
	case <-time.After(2 * time.Second):
		t.Fatal("#3 did not refill the slot freed by #2 while #1 was still running")
	}

	// A newly added ready issue #4 must also run in the freed slot without waiting for #1.
	gh.WithLock(func() {
		gh.Issues[4] = ports.Issue{Number: 4, Title: "newly ready fourth", Body: "body", State: "OPEN"}
		gh.Labeled["ready"] = append(gh.Labeled["ready"], ports.IssueSummary{Number: 4, Title: "newly ready fourth"})
	})
	d.Wake()
	select {
	case <-done4:
	case <-time.After(2 * time.Second):
		t.Fatal("#4 did not run while #1 was still running")
	}

	select {
	case <-done1:
		t.Fatal("#1 finished before release1 was closed")
	default:
	}

	close(release1)
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("#1 did not finish after release1")
	}

	waitFor(t, "all 4 runs settled in ledger", func() bool {
		recs, err := ledger.Read(ledger.Path(d.Store.Path))
		if err != nil || len(recs) != 4 {
			return false
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.starting) == 0
	})

	cancel()
	select {
	case err := <-loopErr:
		if err != nil {
			t.Fatalf("Loop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Loop did not exit after cancel")
	}
}

func filterSummary(items []ports.IssueSummary, remove int) []ports.IssueSummary {
	var out []ports.IssueSummary
	for _, s := range items {
		if s.Number != remove {
			out = append(out, s)
		}
	}
	return out
}

type blockingStartGit struct {
	*fakeGit
	onWorktreeAddFrom func(path, branch string) error
}

func (g *blockingStartGit) Fetch(dir, remote, ref string) error { return nil }
func (g *blockingStartGit) ResolveDefaultBase(dir string) string  { return "main" }
func (g *blockingStartGit) CreateBranchFrom(dir, branch, startPoint string) error {
	return g.fakeGit.CreateBranch(dir, branch)
}
func (g *blockingStartGit) WorktreeAddFrom(repoDir, path, branch, startPoint string) error {
	if g.onWorktreeAddFrom != nil {
		if err := g.onWorktreeAddFrom(path, branch); err != nil {
			return err
		}
	}
	return g.fakeGit.WorktreeAdd(repoDir, path, branch)
}

func TestRunOne_WorkflowStartDoesNotHoldDispatcherLock(t *testing.T) {
	d, gh, fg, l := newFixture(t, 1, 2)
	d.Opts.Parallel = 2

	start1Entered := make(chan struct{}, 1)
	releaseStart1 := make(chan struct{})
	d.Git = &blockingStartGit{
		fakeGit: fg,
		onWorktreeAddFrom: func(path, branch string) error {
			if strings.Contains(path, "issue-1") {
				select {
				case start1Entered <- struct{}{}:
				default:
				}
				<-releaseStart1
			}
			return nil
		},
	}

	done2 := make(chan struct{}, 1)
	l.OnWait = func(c launchCall) error {
		n := issueOf(c)
		gh.WithLock(func() {
			iss := gh.Issues[n]
			iss.State = "CLOSED"
			gh.Issues[n] = iss
		})
		if n == 2 {
			select {
			case done2 <- struct{}{}:
			default:
			}
		}
		return nil
	}

	onceDone := make(chan Report, 1)
	go func() {
		rep, err := d.Once(context.Background())
		if err != nil {
			t.Errorf("Once: %v", err)
		}
		onceDone <- rep
	}()

	select {
	case <-start1Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("#1 did not enter workflow.Start")
	}

	// While #1 is blocked inside workflow.Start, d.mu must NOT be held:
	// RunningCount, Wake, and #2's workflow.Start + launch + completion must proceed immediately.
	rcDone := make(chan error, 1)
	go func() {
		_, err := d.RunningCount()
		rcDone <- err
	}()
	select {
	case err := <-rcDone:
		if err != nil {
			t.Fatalf("RunningCount: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("RunningCount blocked on d.mu while #1 was in workflow.Start")
	}

	wakeDone := make(chan struct{}, 1)
	go func() {
		d.Wake()
		close(wakeDone)
	}()
	select {
	case <-wakeDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Wake blocked on d.mu while #1 was in workflow.Start")
	}

	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("#2 blocked while #1 was in workflow.Start")
	}

	// Duplicate concurrent runOne for #1 must be rejected via reservation under d.mu.
	dupRes := d.runOne(context.Background(), d.Opts.withDefaults(), 1)
	if dupRes.Outcome != OutcomeError || dupRes.Err == nil {
		t.Fatalf("duplicate concurrent runOne(#1) = %+v, want OutcomeError", dupRes)
	}

	close(releaseStart1)
	select {
	case rep := <-onceDone:
		if len(rep.Results) != 2 {
			t.Fatalf("results = %+v, want 2", rep.Results)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Once did not finish after releasing #1")
	}
}

func TestLoop_CancelExitsCleanlyWithoutGoroutineLeak(t *testing.T) {
	d, _, _, l := newFixture(t, 1, 2, 3)
	d.Opts.Parallel = 2

	ctx, cancel := context.WithCancel(context.Background())
	var activeWorkers atomic.Int32
	twoActive := make(chan struct{}, 1)

	l.OnWait = func(c launchCall) error {
		cur := activeWorkers.Add(1)
		defer activeWorkers.Add(-1)
		if cur == 2 {
			select {
			case twoActive <- struct{}{}:
			default:
			}
		}
		<-ctx.Done()
		return ctx.Err()
	}

	loopErr := make(chan error, 1)
	go func() {
		loopErr <- d.Loop(ctx, 20*time.Millisecond)
	}()

	select {
	case <-twoActive:
	case <-time.After(2 * time.Second):
		t.Fatal("two workers did not become active")
	}

	cancel()
	select {
	case err := <-loopErr:
		if err != nil {
			t.Fatalf("Loop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Loop did not return on cancel")
	}

	waitFor(t, "all worker goroutines exit after cancel", func() bool {
		if activeWorkers.Load() != 0 {
			return false
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		return len(d.starting) == 0
	})
	if l.count() != 2 {
		t.Errorf("launch count = %d, want 2 (#3 must not start after cancel)", l.count())
	}
}

func TestOnce_OutcomeErrorIncrementsAttemptsAndBlocksAtMaxAttempts(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	d.Opts.MaxAttempts = 2
	// Simulate pre-launch launcher.Start error (e.g. missing binary / exec failure)
	errLauncher := &failingStartLauncher{err: errors.New("exec: claude: not found")}
	d.Launcher = errLauncher

	// Pass 1: OutcomeError, Attempts=1, stays ready
	rep1, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #1: %v", err)
	}
	if len(rep1.Results) != 1 || rep1.Results[0].Outcome != OutcomeError || rep1.Results[0].Attempts != 1 {
		t.Fatalf("Once #1 results = %+v, want OutcomeError Attempts=1", rep1.Results)
	}
	w1, ok, err := d.Store.Get(7, "")
	if err != nil || !ok || w1.Attempts != 1 {
		t.Fatalf("store after pass 1 = (%+v, ok=%v, err=%v), want Attempts=1", w1, ok, err)
	}
	if len(gh.AddedLabels) != 0 {
		t.Fatalf("unexpected blocked label on attempt 1: %+v", gh.AddedLabels)
	}

	// Pass 2: reaches MaxAttempts -> swaps ready->blocked, posts comment, OutcomeBlocked
	rep2, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if len(rep2.Results) != 1 || rep2.Results[0].Outcome != OutcomeBlocked || rep2.Results[0].Attempts != 2 {
		t.Fatalf("Once #2 results = %+v, want OutcomeBlocked Attempts=2", rep2.Results)
	}
	if len(gh.RemovedLabels) != 1 || gh.RemovedLabels[0].Label != "ready" {
		t.Errorf("RemovedLabels = %+v, want ready removed", gh.RemovedLabels)
	}
	if len(gh.AddedLabels) != 1 || gh.AddedLabels[0].Label != "blocked" {
		t.Errorf("AddedLabels = %+v, want blocked added", gh.AddedLabels)
	}
	if len(gh.Comments) != 1 {
		t.Errorf("Comments = %+v, want block reason comment", gh.Comments)
	}
	w2, _, _ := d.Store.Get(7, "")
	if w2.Status != state.StatusBlocked {
		t.Errorf("store Status = %s, want %s", w2.Status, state.StatusBlocked)
	}
	_ = l
}

func TestOnce_PreStartOutcomeErrorIncrementsAttemptsAndBlocks(t *testing.T) {
	d, gh, _, _ := newFixture(t, 7)
	d.Opts.MaxAttempts = 2
	// Simulate scenario.EnsureFromIssue failure before workflow.Start creates a record.
	iss := gh.Issues[7]
	iss.Body = "## シナリオ\n- invalid without numbered step\n"
	gh.Issues[7] = iss
	// Also test View error path when Gh.View fails on a separate issue or workflow.Start fails:
	// First check with View error (no store record yet) for MaxAttempts=2.
	d.Gh = &viewFailGhClient{FakeGhClient: gh, failIssue: 7, err: errors.New("gh view boom")}

	rep1, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #1: %v", err)
	}
	if len(rep1.Results) != 1 || rep1.Results[0].Outcome != OutcomeError || rep1.Results[0].Attempts != 1 {
		t.Fatalf("Once #1 = %+v, want OutcomeError Attempts=1", rep1.Results)
	}
	rep2, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if len(rep2.Results) != 1 || rep2.Results[0].Outcome != OutcomeBlocked || rep2.Results[0].Attempts != 2 {
		t.Fatalf("Once #2 = %+v, want OutcomeBlocked Attempts=2", rep2.Results)
	}
	if len(gh.AddedLabels) != 1 || gh.AddedLabels[0].Label != "blocked" {
		t.Errorf("AddedLabels = %+v, want blocked added", gh.AddedLabels)
	}
}

type failingStartLauncher struct {
	err error
}

func (f *failingStartLauncher) Start(ctx context.Context, dir string, argv []string, logPath string) (Process, error) {
	return nil, f.err
}

type viewFailGhClient struct {
	*testutil.FakeGhClient
	failIssue int
	err       error
}

func (v *viewFailGhClient) View(ctx context.Context, number int) (ports.Issue, error) {
	if number == v.failIssue {
		return ports.Issue{}, v.err
	}
	return v.FakeGhClient.View(ctx, number)
}

func TestOnce_StaleCompletedOpenReadyIssueReinitializesAndCompletes(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	if err := d.Store.Upsert(state.Workflow{
		Repository: "o/r",
		Issue:      7,
		Mode:       state.ModeImplement,
		Branch:     "issue/7-dispatch-me",
		Status:     state.StatusCompleted,
		LastError:  "old stale error",
	}); err != nil {
		t.Fatal(err)
	}
	l.OnWait = func(c launchCall) error {
		iss := gh.Issues[7]
		iss.State = "CLOSED"
		gh.Issues[7] = iss
		return nil
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("results = %+v, want OutcomeCompleted for open ready issue with stale completed state", rep.Results)
	}
	if len(l.Calls) != 1 {
		t.Errorf("launch calls = %d, want 1", len(l.Calls))
	}
}

func TestOnce_AuthErrorFailsOverToFallbackAgentWithoutBurningAttempts(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	d.Opts.Agent = "claude"
	d.Opts.FallbackAgents = []string{"codex"}
	d.Opts.MaxAttempts = 1

	l.OnWait = func(c launchCall) error {
		if c.Argv[0] == "claude" {
			_ = os.WriteFile(c.LogPath, []byte("401 Unauthorized: Invalid 'Authorization' header\n"), 0o644)
			return errors.New("exit status 1")
		}
		iss := gh.Issues[7]
		iss.State = "CLOSED"
		gh.Issues[7] = iss
		return nil
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("results = %+v, want OutcomeCompleted after auth failover to codex", rep.Results)
	}
	if rep.Results[0].Attempts != 0 {
		t.Errorf("Attempts = %d, want 0", rep.Results[0].Attempts)
	}
	if len(l.Calls) != 2 || l.Calls[0].Argv[0] != "claude" || l.Calls[1].Argv[0] != "codex" {
		t.Errorf("launch calls = %+v, want [claude, codex]", l.Calls)
	}
}

func TestOnce_AuthErrorRecordedInLedgerWhenNoFallback(t *testing.T) {
	d, _, _, l := newFixture(t, 7)
	d.Opts.Agent = "claude"
	d.Opts.MaxAttempts = 1
	d.Opts.LedgerPath = filepath.Join(t.TempDir(), "runs.jsonl")

	l.OnWait = func(c launchCall) error {
		_ = os.WriteFile(c.LogPath, []byte("OAuth session expired\n"), 0o644)
		return errors.New("exit status 1")
	}

	rep, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != OutcomeBlocked {
		t.Fatalf("results = %+v, want OutcomeBlocked", rep.Results)
	}
	recs, err := ledger.Read(d.Opts.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].FailureReason != ledger.FailureAuthError {
		t.Errorf("ledger records = %+v, want FailureReason=%q", recs, ledger.FailureAuthError)
	}
}

func TestStop_WithLandingAndZeroPIDClearsLanding(t *testing.T) {
	d, gh, _, _ := newFixture(t)
	gh.Issues[7] = ports.Issue{Number: 7, Title: "work", Body: "body", State: "OPEN"}
	if err := d.Store.Upsert(state.Workflow{
		Issue: 7, Repository: "o/r", Branch: "issue/7-t", Status: state.StatusInProgress, PID: 0,
	}); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Dir(d.Store.Path)
	if err := landing.Write(stateDir, landing.State{Issue: 7, PR: 12, Stage: landing.StageCI, PID: 999999}); err != nil {
		t.Fatal(err)
	}

	if err := d.Stop(context.Background(), 7); err != nil {
		t.Fatalf("Stop with landing and PID=0: %v", err)
	}
	if _, statErr := os.Stat(landing.Path(stateDir, 7)); !os.IsNotExist(statErr) {
		t.Errorf("landing/7.json still exists after Stop: %v", statErr)
	}
	if _, ok, _ := d.Store.Get(7, ""); ok {
		t.Error("workflow #7 still in store after Stop")
	}
	if len(gh.Comments) != 1 || gh.Comments[0].Number != 7 {
		t.Errorf("comments = %+v, want interruption comment on #7", gh.Comments)
	}
}

func TestOnce_VerifyCmdFailsThenRetriesAndLands(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	d.Opts.VerifyCmd = "go test ./..."
	d.Opts.LedgerPath = filepath.Join(t.TempDir(), "runs.jsonl")
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}

	verifyCalls := 0
	longPrefix := strings.Repeat("noise line before failure\n", 120)
	d.Opts.VerifyRunner = func(ctx context.Context, workDir, cmd string) (string, error) {
		verifyCalls++
		if cmd != "go test ./..." {
			t.Fatalf("verify cmd = %q, want 'go test ./...'", cmd)
		}
		if verifyCalls == 1 {
			return longPrefix + "FAIL: TAIL_ASSERTION_FAIL in pkg_test.go\n", errors.New("exit status 1")
		}
		return "ok\n", nil
	}

	landCalls := 0
	d.Land = func(_ context.Context, issue, pr int) error {
		landCalls++
		iss := gh.Issues[issue]
		iss.State = "CLOSED"
		gh.Issues[issue] = iss
		return nil
	}

	rep1, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #1: %v", err)
	}
	if len(rep1.Results) != 1 || rep1.Results[0].Outcome != OutcomeRetry {
		t.Fatalf("Once #1 results = %+v, want OutcomeRetry", rep1.Results)
	}
	if rep1.Results[0].FailureReason != ledger.FailureVerifyFail {
		t.Errorf("Once #1 FailureReason = %q, want %q", rep1.Results[0].FailureReason, ledger.FailureVerifyFail)
	}
	if landCalls != 0 {
		t.Fatalf("Land called %d times on verify failure, want 0", landCalls)
	}
	w, ok, err := d.Store.Get(7, "")
	if err != nil || !ok {
		t.Fatalf("Store.Get(7): ok=%v err=%v", ok, err)
	}
	if w.VerifyAttempts != 1 {
		t.Errorf("VerifyAttempts = %d, want 1", w.VerifyAttempts)
	}
	if !strings.Contains(w.LastError, "TAIL_ASSERTION_FAIL") {
		t.Errorf("LastError missing failure log tail: %q", w.LastError)
	}
	if len(w.LastError) > 1600 {
		t.Errorf("LastError length = %d, want capped around 1.5KiB", len(w.LastError))
	}

	rep2, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if len(rep2.Results) != 1 || rep2.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("Once #2 results = %+v, want OutcomeCompleted", rep2.Results)
	}
	if landCalls != 1 {
		t.Errorf("Land calls = %d, want 1 after verify pass", landCalls)
	}
	if len(l.Calls) != 2 {
		t.Fatalf("launch calls = %d, want 2", len(l.Calls))
	}
	retryPrompt := strings.Join(l.Calls[1].Argv, " ")
	if !strings.Contains(retryPrompt, "TAIL_ASSERTION_FAIL") {
		t.Errorf("retry prompt missing verify failure log tail:\n%s", retryPrompt)
	}

	recs, err := ledger.Read(d.Opts.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].FailureReason != ledger.FailureVerifyFail || recs[1].Outcome != ledger.OutcomeCompleted {
		t.Errorf("ledger records = %+v", recs)
	}
}

func TestOnce_VerifyCmdBlocksAfterTwoConsecutiveFailures(t *testing.T) {
	d, gh, _, _ := newFixture(t, 7)
	d.Opts.VerifyCmd = "make check"
	d.Opts.LedgerPath = filepath.Join(t.TempDir(), "runs.jsonl")
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}

	d.Opts.VerifyRunner = func(ctx context.Context, workDir, cmd string) (string, error) {
		return "lint error: unused var", errors.New("exit status 2")
	}
	landCalls := 0
	d.Land = func(_ context.Context, issue, pr int) error {
		landCalls++
		return nil
	}

	rep1, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #1: %v", err)
	}
	if rep1.Results[0].Outcome != OutcomeRetry {
		t.Fatalf("Once #1 outcome = %v, want OutcomeRetry", rep1.Results[0].Outcome)
	}

	rep2, err := d.Once(context.Background())
	if err != nil {
		t.Fatalf("Once #2: %v", err)
	}
	if rep2.Results[0].Outcome != OutcomeBlocked {
		t.Fatalf("Once #2 outcome = %v, want OutcomeBlocked after %d verify failures", rep2.Results[0].Outcome, DefaultMaxVerifyAttempts)
	}
	if rep2.Results[0].FailureReason != ledger.FailureVerifyFail {
		t.Errorf("Once #2 FailureReason = %q, want %q", rep2.Results[0].FailureReason, ledger.FailureVerifyFail)
	}
	if landCalls != 0 {
		t.Errorf("Land called %d times, want 0", landCalls)
	}
	if len(gh.Comments) == 0 || !strings.Contains(gh.Comments[len(gh.Comments)-1].Body, "make check") {
		t.Errorf("blocked comment missing verify failure detail: %+v", gh.Comments)
	}
	recs, err := ledger.Read(d.Opts.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[1].Outcome != ledger.OutcomeBlocked || recs[1].FailureReason != ledger.FailureVerifyFail {
		t.Errorf("ledger records = %+v, want blocked verify_fail", recs)
	}
}

func TestOnce_VerifyCmdDefaultRunnerExecutesInWorktree(t *testing.T) {
	d, gh, _, l := newFixture(t, 7)
	d.Opts.VerifyCmd = "test -f verified.ok"
	gh.PRByBranch = map[string]int{"issue/7-dispatch-me": 9}

	attempt := 0
	l.OnWait = func(c launchCall) error {
		attempt++
		if attempt == 2 {
			return os.WriteFile(filepath.Join(c.Dir, "verified.ok"), []byte("ok\n"), 0o644)
		}
		return nil
	}
	d.Land = func(_ context.Context, issue, pr int) error {
		iss := gh.Issues[issue]
		iss.State = "CLOSED"
		gh.Issues[issue] = iss
		return nil
	}

	rep1, err := d.Once(context.Background())
	if err != nil || rep1.Results[0].Outcome != OutcomeRetry {
		t.Fatalf("Once #1 = (%+v, %v), want OutcomeRetry", rep1, err)
	}
	rep2, err := d.Once(context.Background())
	if err != nil || rep2.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("Once #2 = (%+v, %v), want OutcomeCompleted", rep2, err)
	}
}

func TestBuildPromptForRun_InjectsKnownRepoPitfalls(t *testing.T) {
	ledgerPath := filepath.Join(t.TempDir(), "runs.jsonl")
	for _, r := range []ledger.Record{
		{Repo: "o/r", Issue: 1, Outcome: ledger.OutcomeRetry, FailureReason: ledger.FailureMergeConflict},
		{Repo: "o/r", Issue: 2, Outcome: ledger.OutcomeRetry, FailureReason: ledger.FailureMergeConflict},
		{Repo: "o/r", Issue: 3, Outcome: ledger.OutcomeRetry, FailureReason: ledger.FailureVerifyFail},
		{Repo: "o/r", Issue: 4, Outcome: ledger.OutcomeBlocked, FailureReason: ledger.FailureVerifyFail},
		{Repo: "o/r", Issue: 5, Outcome: ledger.OutcomeRetry, FailureReason: ledger.FailureCIFail}, // only 1x
		{Repo: "other/repo", Issue: 6, Outcome: ledger.OutcomeBlocked, FailureReason: ledger.FailureGuardrail},
		{Repo: "other/repo", Issue: 7, Outcome: ledger.OutcomeBlocked, FailureReason: ledger.FailureGuardrail},
	} {
		if err := ledger.Append(ledgerPath, r); err != nil {
			t.Fatal(err)
		}
	}

	d, _, _, l := newFixture(t, 7)
	d.Opts.LedgerPath = ledgerPath
	l.OnWait = func(c launchCall) error {
		iss := d.Gh.(*testutil.FakeGhClient).Issues[7]
		iss.State = "CLOSED"
		d.Gh.(*testutil.FakeGhClient).Issues[7] = iss
		return nil
	}

	rep, err := d.Once(context.Background())
	if err != nil || rep.Results[0].Outcome != OutcomeCompleted {
		t.Fatalf("Once = (%+v, %v)", rep, err)
	}
	prompt := strings.Join(l.Calls[0].Argv, " ")
	if !strings.Contains(prompt, "## Known Repo Pitfalls") {
		t.Fatalf("initial prompt missing ## Known Repo Pitfalls:\n%s", prompt)
	}
	if !strings.Contains(prompt, "merge_conflict (2x)") || !strings.Contains(prompt, "verify_fail (2x)") {
		t.Errorf("prompt missing expected repo pitfalls:\n%s", prompt)
	}
	if strings.Contains(prompt, "ci_fail") || strings.Contains(prompt, "guardrail") {
		t.Errorf("prompt should not include 1x or other-repo pitfalls:\n%s", prompt)
	}

	// Without LedgerPath, Known Repo Pitfalls must not appear.
	d2, _, _, l2 := newFixture(t, 8)
	l2.OnWait = func(c launchCall) error {
		iss := d2.Gh.(*testutil.FakeGhClient).Issues[8]
		iss.State = "CLOSED"
		d2.Gh.(*testutil.FakeGhClient).Issues[8] = iss
		return nil
	}
	if _, err := d2.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	prompt2 := strings.Join(l2.Calls[0].Argv, " ")
	if strings.Contains(prompt2, "## Known Repo Pitfalls") {
		t.Errorf("prompt without LedgerPath should not inject pitfalls:\n%s", prompt2)
	}
}




