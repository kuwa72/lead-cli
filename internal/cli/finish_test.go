package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

const testHeadSHA = "0123456789abcdef0123456789abcdef01234567"

// seedFinishRecord stores an in-progress workflow attached to PR 7.
func seedFinishRecord(t *testing.T, stateFile string, mutate func(*state.Workflow)) *testutil.FakeGhClient {
	t.Helper()
	// The fake git runner cannot build a real worktree; keep the smoke
	// deterministic for the CLI wiring tests. The smoke itself is covered
	// in internal/finish.
	t.Setenv("LEAD_TEST_POSTMERGE_SMOKE", "true")
	t.Setenv("LEAD_TEST_SKIP_POSTMERGE", "1")
	w := state.Workflow{
		Repository:   "o/r",
		Issue:        36,
		Mode:         state.ModeImplement,
		Branch:       "issue/36-x",
		Status:       state.StatusInProgress,
		PullRequests: []state.PRRef{{Number: 7, Status: "open"}},
	}
	if mutate != nil {
		mutate(&w)
	}
	if err := (&state.Store{Path: stateFile}).Upsert(w); err != nil {
		t.Fatal(err)
	}
	return &testutil.FakeGhClient{
		Checks:           []ports.PRCheck{{Name: "test", Bucket: "pass", State: "SUCCESS"}},
		PR:               ports.PRInfo{Number: 7, State: "OPEN", Mergeable: "MERGEABLE"},
		AutoMergeAllowed: true,
		PRMergeCommit:    testHeadSHA,
		Issues:           map[int]ports.Issue{36: {Number: 36, Title: "x", Labels: []string{"risk:a"}}},
		PRLabels:         []string{state.ReviewPassLabel},
		PRHeadSHA:        testHeadSHA,
		PRThread:         []ports.Comment{{Body: "<!-- lead-review sha=" + testHeadSHA + " verdict=pass -->"}},
	}
}

func TestFinish_FullChainViaCLI(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := seedFinishRecord(t, stateFile, nil)

	out, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile}, "finish", "36", "--merge", "--close")
	if err != nil {
		t.Fatalf("finish: %v\n%s", err, out)
	}
	if !strings.Contains(out, "merged") || !strings.Contains(out, "closed") {
		t.Errorf("finish output = %q, want merge+close report", out)
	}
	if len(fake.MergeCalls) != 1 || len(fake.Closed) != 1 {
		t.Errorf("merges = %v, closed = %v; want one merge and one close", fake.MergeCalls, fake.Closed)
	}
	all, err := (&state.Store{Path: stateFile}).List()
	if err != nil || len(all) != 1 || all[0].Status != state.StatusClosed {
		t.Errorf("state = %+v, %v; want closed record", all, err)
	}
}

func TestFinish_FailingChecksStopViaCLI(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := seedFinishRecord(t, stateFile, nil)
	fake.Checks = []ports.PRCheck{{Name: "test", Bucket: "fail", State: "FAILURE"}}

	_, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile}, "finish", "36", "--merge", "--close")
	if err == nil {
		t.Fatal("finish on failing checks = nil, want stop")
	}
	if len(fake.MergeCalls) != 0 || len(fake.Closed) != 0 {
		t.Errorf("merges = %v, closed = %v; want none", fake.MergeCalls, fake.Closed)
	}
}

func TestFinish_ConfirmPauseViaCLI(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := seedFinishRecord(t, stateFile, func(w *state.Workflow) { w.MergePolicy = "confirm" })

	out, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile}, "finish", "36")
	if err != nil {
		t.Fatalf("confirm pause = %v, want clean pause", err)
	}
	if !strings.Contains(out, "--merge") {
		t.Errorf("pause output = %q, want --merge guidance", out)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merges = %v, want none on pause", fake.MergeCalls)
	}
}

func TestFinish_NoRecordViaCLI(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := &testutil.FakeGhClient{}

	_, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile}, "finish", "36", "--merge")
	if err == nil {
		t.Error("finish without record = nil, want failure")
	}
}

// issue #230: the headless path merges with --merge, so the guardrail must
// only be lifted by the explicit human flag --override-guardrail.
func TestFinish_GuardrailNeedsExplicitOverrideViaCLI(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := seedFinishRecord(t, stateFile, nil)
	fake.Files = []string{"AGENTS.md"}

	out, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile}, "finish", "36", "--merge")
	if err != nil {
		t.Fatalf("guardrail pause = %v, want clean pause\n%s", err, out)
	}
	if len(fake.MergeCalls) != 0 || !strings.Contains(out, "--override-guardrail") {
		t.Errorf("merges = %v out = %q; want a pause with the override hint", fake.MergeCalls, out)
	}

	out, err = executeWith(t, Deps{Gh: fake, StateFile: stateFile}, "finish", "36", "--merge", "--override-guardrail")
	if err != nil {
		t.Fatalf("override merge: %v\n%s", err, out)
	}
	if len(fake.MergeCalls) != 1 {
		t.Errorf("merges = %v, want the override to merge", fake.MergeCalls)
	}
}

type landRebaseGit struct {
	*fakeGitRunner
	rebased     []string
	forcePushed []string
	aborted     []string
	rebaseErr   error
}

func (g *landRebaseGit) Fetch(dir, remote, ref string) error { return nil }
func (g *landRebaseGit) Rebase(dir, onto string) error {
	g.rebased = append(g.rebased, onto)
	return g.rebaseErr
}
func (g *landRebaseGit) RebaseAbort(dir string) error {
	g.aborted = append(g.aborted, dir)
	return nil
}
func (g *landRebaseGit) PushForceWithLease(dir, remote, refspec string) error {
	g.forcePushed = append(g.forcePushed, refspec)
	return nil
}

func TestLand_ConflictingPRAutoRebasesBeforeWaitChecksAndReview(t *testing.T) {
	wt := t.TempDir()
	root := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	t.Setenv("LEAD_TEST_SKIP_LAND_CI", "")

	fake := seedFinishRecord(t, stateFile, func(w *state.Workflow) {
		w.Worktree = wt
		w.PullRequests = []state.PRRef{{Number: 7, Status: "open"}}
	})
	fake.PR = ports.PRInfo{Number: 7, State: "OPEN", Mergeable: "CONFLICTING"}
	iss := fake.Issues[36]
	iss.State = "CLOSED"
	fake.Issues[36] = iss

	logPath := filepath.Join(t.TempDir(), "land.log")
	binDir := t.TempDir()
	fakeLead := filepath.Join(binDir, "fake-lead")
	if err := os.WriteFile(fakeLead, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+logPath+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEAD_LAND_BIN", fakeLead)

	rg := &landRebaseGit{fakeGitRunner: &fakeGitRunner{root: root, origin: "https://github.com/o/r.git"}}
	out, err := executeWith(t, Deps{Gh: fake, Git: rg, StateFile: stateFile, WorkDir: root}, "land", "36", "--pr", "7")
	if err != nil {
		t.Fatalf("land failed: %v\n%s", err, out)
	}
	if len(rg.rebased) != 1 || len(rg.forcePushed) != 1 {
		t.Errorf("expected pre-CI auto-rebase + force-push, got rebased=%v pushed=%v", rg.rebased, rg.forcePushed)
	}
	if fake.ChecksCalls == 0 {
		t.Errorf("expected WaitChecks to run after clean rebase")
	}
}

func TestLand_RealConflictStopsBeforeWaitChecks(t *testing.T) {
	wt := t.TempDir()
	root := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	t.Setenv("LEAD_TEST_SKIP_LAND_CI", "")

	fake := seedFinishRecord(t, stateFile, func(w *state.Workflow) {
		w.Worktree = wt
		w.PullRequests = []state.PRRef{{Number: 7, Status: "open"}}
	})
	fake.PR = ports.PRInfo{Number: 7, State: "OPEN", Mergeable: "CONFLICTING"}
	// Ensure WaitChecks WOULD fail/hang on checks error if erroneously called before rebase.
	fake.ChecksErr = errors.New("should not wait checks on conflicting PR")

	rg := &landRebaseGit{
		fakeGitRunner: &fakeGitRunner{root: root, origin: "https://github.com/o/r.git"},
		rebaseErr:     errors.New("CONFLICT (content): Merge conflict in foo.go"),
	}
	_, err := executeWith(t, Deps{Gh: fake, Git: rg, StateFile: stateFile, WorkDir: root}, "land", "36", "--pr", "7")
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("land on real conflict = %v, want conflict error", err)
	}
	if fake.ChecksCalls != 0 {
		t.Errorf("ChecksCalls = %d, want 0 when PR is conflicting and rebase fails", fake.ChecksCalls)
	}
}

func TestLandRunner_SurfacesConflictTailFromLog(t *testing.T) {
	binDir := t.TempDir()
	fakeLead := filepath.Join(binDir, "fake-lead")
	script := "#!/bin/sh\necho 'Error: land: prepare: PR #11: merge conflict; resolve it first (checks will not run)' >&2\nexit 1\n"
	if err := os.WriteFile(fakeLead, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEAD_LAND_BIN", fakeLead)

	runner := landRunner(t.TempDir(), filepath.Join(t.TempDir(), "logs"))
	err := runner(context.Background(), 3, 11)
	if !ports.IsMergeConflictError(err) {
		t.Fatalf("landRunner error = %v, want ports.IsMergeConflictError == true", err)
	}
}
