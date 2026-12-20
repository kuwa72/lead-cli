package finish

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kuwa72/lead-cli/internal/ledger"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

func errCloseBoom() error { return errors.New("close boom") }

func seedRecord(t *testing.T, path string, w state.Workflow) {
	t.Helper()
	if w.Issue == 0 {
		w.Issue = 36
	}
	if w.Mode == "" {
		w.Mode = state.ModeImplement
	}
	if w.Branch == "" {
		w.Branch = "issue/36-x"
	}
	if w.Status == "" {
		w.Status = state.StatusInProgress
	}
	if w.Repository == "" {
		w.Repository = "o/r"
	}
	if err := (&state.Store{Path: path}).Upsert(w); err != nil {
		t.Fatal(err)
	}
}

// seedWithPR seeds a record attached to PR 7 (the standard PR-path fixture).
func seedWithPR(t *testing.T, path string, w state.Workflow) {
	t.Helper()
	if len(w.PullRequests) == 0 {
		w.PullRequests = []state.PRRef{{Number: 7, Status: "open"}}
	}
	seedRecord(t, path, w)
}

// testSHA is the PR head the base fixtures' review comment passed.
const testSHA = "0123456789abcdef0123456789abcdef01234567"

func baseFake() *testutil.FakeGhClient {
	return &testutil.FakeGhClient{
		Checks:           []ports.PRCheck{{Name: "test", Bucket: "pass", State: "SUCCESS"}},
		PR:               ports.PRInfo{Number: 7, State: "OPEN", Mergeable: "MERGEABLE"},
		AutoMergeAllowed: true,
		// review markers carry the scenario score; the labels are informational
		// since #278.
		Issues:    map[int]ports.Issue{36: {Number: 36, Title: "x", Labels: []string{"risk:a"}}},
		PRLabels:  []string{state.ReviewPassLabel},
		PRHeadSHA: testSHA,
		PRThread:  []ports.Comment{{Body: "<!-- lead-review sha=" + testSHA + " verdict=pass -->"}},
	}
}

func noSleep(d time.Duration) {}

func loadOne(t *testing.T, path string) state.Workflow {
	t.Helper()
	all, err := (&state.Store{Path: path}).List()
	if err != nil || len(all) != 1 {
		t.Fatalf("state = %+v, %v; want one record", all, err)
	}
	return all[0]
}

func TestRun_FullChainWaitMergeClose(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Comment: "done", Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Merged || !res.Closed || !res.ChecksPassed {
		t.Errorf("Result = %+v, want merged+closed+checks", res)
	}
	if len(fake.MergeCalls) != 1 || fake.MergeCalls[0] != 7 {
		t.Errorf("merges = %v, want one merge of PR 7", fake.MergeCalls)
	}
	// issue #250: the merge is pinned to the reviewed head.
	if want := []string{testSHA}; !reflect.DeepEqual(fake.MergeHeads, want) {
		t.Errorf("merge heads = %v, want %v", fake.MergeHeads, want)
	}
	if len(fake.Closed) != 1 || fake.Closed[0] != 36 {
		t.Errorf("closed = %v, want issue 36", fake.Closed)
	}
	if len(fake.Comments) != 1 || fake.Comments[0].Body != "done" {
		t.Errorf("comments = %+v, want completion comment", fake.Comments)
	}
	got := loadOne(t, path)
	if got.Status != state.StatusClosed {
		t.Errorf("recorded status = %q, want closed", got.Status)
	}
	if len(got.PullRequests) != 1 || got.PullRequests[0].Status != "merged" {
		t.Errorf("recorded PRs = %+v, want merged", got.PullRequests)
	}
}

func TestRun_WaitsForPendingChecks(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Checks = nil
	fake.ChecksSeq = [][]ports.PRCheck{
		{},
		{{Name: "test", Bucket: "pending"}},
		{{Name: "test", Bucket: "pass"}},
	}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Merged || fake.ChecksCalls < 3 {
		t.Errorf("Result = %+v, checks calls = %d; want wait-through-pending then merge", res, fake.ChecksCalls)
	}
}

func TestRun_FailingChecksStopWithoutMerge(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Checks = []ports.PRCheck{{Name: "test", Bucket: "fail", State: "FAILURE"}}

	_, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err == nil {
		t.Fatal("Run with failing checks = nil, want stop")
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merges = %v, want none on failing CI", fake.MergeCalls)
	}
	if len(fake.Closed) != 0 {
		t.Errorf("closed = %v, want none on failing CI", fake.Closed)
	}
	if got := loadOne(t, path); got.Status != state.StatusInProgress {
		t.Errorf("recorded status = %q, want untouched in_progress", got.Status)
	}
}

func TestRun_ConflictingPRStopsWithoutMerge(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PR = ports.PRInfo{Number: 7, State: "OPEN", Mergeable: "CONFLICTING"}

	_, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Errorf("Run on conflicting PR = %v, want conflict stop", err)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merges = %v, want none on conflict", fake.MergeCalls)
	}
}

func TestRun_ConfirmWithoutMergeStopsAfterChecks(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{MergePolicy: "confirm"})
	fake := baseFake()

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("confirm stop = %v, want clean pause (not failure)", err)
	}
	if res.Merged || !res.ChecksPassed {
		t.Errorf("Result = %+v, want checks-passed pause without merge", res)
	}
	if !strings.Contains(res.Message, "--merge") {
		t.Errorf("message = %q, want --merge guidance", res.Message)
	}
}

func TestRun_NeverPolicyStopsAfterChecks(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{Mode: state.ModeDocs, MergePolicy: "never"})
	fake := baseFake()

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("never stop = %v, want clean stop", err)
	}
	if res.Merged || len(fake.MergeCalls) != 0 {
		t.Errorf("Result = %+v, merges = %v; never policy must not merge", res, fake.MergeCalls)
	}
}

func TestRun_AutoMergeDisabledFallsBack(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.AutoMergeAllowed = false // repo setting disallows auto-merge

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("auto-disabled fallback = %v, want clean pause", err)
	}
	if res.Merged || len(fake.MergeCalls) != 0 {
		t.Errorf("Result = %+v; must not auto-merge when repo disallows it", res)
	}
	if !strings.Contains(res.Message, "auto-merge") {
		t.Errorf("message = %q, want auto-merge-disabled fallback display", res.Message)
	}
}

func TestRun_NoCloseSkipsClose(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, NoClose: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || !res.Merged || res.Closed {
		t.Errorf("Result = %+v, %v; want merged without close", res, err)
	}
	if len(fake.Closed) != 0 {
		t.Errorf("closed = %v, want none with --no-close", fake.Closed)
	}
	if got := loadOne(t, path); got.Status != state.StatusCompleted {
		t.Errorf("recorded status = %q, want completed (not closed)", got.Status)
	}
}

func TestRun_SplitParentIsNotAutoClosed(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{Mode: state.ModeSplit, Part: ""})
	fake := baseFake()

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("split parent: %v", err)
	}
	if !res.Merged || res.Closed {
		t.Errorf("Result = %+v; split parent merges but never auto-closes", res)
	}
	if len(fake.Closed) != 0 {
		t.Errorf("closed = %v, want none for split parent", fake.Closed)
	}
}

func TestRun_AlreadyMergedSkipsToClose(t *testing.T) {
	// Retry path: `lead finish --close` after a merge must not re-merge.
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PR = ports.PRInfo{Number: 7, State: "MERGED", Mergeable: "MERGEABLE"}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || res.Merged || !res.Closed {
		t.Errorf("Result = %+v, %v; want close-only retry", res, err)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merges = %v, want none on already-merged PR", fake.MergeCalls)
	}
}

func TestRun_CloseFailureKeepsMerge(t *testing.T) {
	// RFC §7.2: a failed auto-close must not roll back the merge.
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.CloseErr = errCloseBoom()

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err == nil {
		t.Fatal("Run with failing close = nil, want error")
	}
	if !res.Merged {
		t.Errorf("Result = %+v, want merged kept despite close failure", res)
	}
	if got := loadOne(t, path); got.Status != state.StatusCompleted {
		t.Errorf("recorded status = %q, want completed (merge kept)", got.Status)
	}
}

func TestRun_NoRecordFails(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	fake := baseFake()

	if _, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	}); err == nil {
		t.Error("Run without record = nil, want guidance to `lead run` first")
	}
}

func TestRun_TimeoutStopsWait(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Checks = []ports.PRCheck{{Name: "test", Bucket: "pending"}}

	_, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: 50 * time.Millisecond, Sleep: noSleep,
	})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("Run on stuck checks = %v, want timeout", err)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merges = %v, want none on timeout", fake.MergeCalls)
	}
}

func TestRun_ResearchWithoutPRNeedsOutcome(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedRecord(t, path, state.Workflow{Mode: state.ModeResearch, PullRequests: nil})
	fake := baseFake()

	if _, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Timeout: time.Minute, Sleep: noSleep,
	}); err == nil {
		t.Error("research finish without outcome = nil, want artifact requirement")
	}
	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Outcome: "researched", Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || !res.Closed {
		t.Errorf("research with outcome = %+v, %v; want recorded + closed", res, err)
	}
}

// Guardrail (RFC inbox §7, issue #93 Part B): a PR that touches protected
// convention files must not auto-merge even under policy auto.
func TestRun_GuardrailStopsAutoMerge(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Files = []string{"internal/x.go", "AGENTS.md", ".github/workflows/ci.yml"}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("guardrail pause = %v, want clean pause", err)
	}
	if res.Merged || len(fake.MergeCalls) != 0 || !res.ChecksPassed {
		t.Errorf("Result = %+v merges=%v; guarded PR must pause after checks without merging", res, fake.MergeCalls)
	}
	if !reflect.DeepEqual(fake.FilesCalls, []int{7}) {
		t.Errorf("PrFiles asked for %v, want [7]", fake.FilesCalls)
	}
	if !reflect.DeepEqual(res.Guarded, []string{"AGENTS.md", ".github/workflows/ci.yml"}) {
		t.Errorf("Guarded = %q", res.Guarded)
	}
	for _, want := range []string{"AGENTS.md", ".github/workflows/ci.yml", "protected files", "--override-guardrail"} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message %q lacks %q", res.Message, want)
		}
	}
	got := loadOne(t, path)
	if got.Status != state.StatusInProgress {
		t.Errorf("status = %q, want still in_progress", got.Status)
	}
}

// issue #230: the headless completion definition merges through
// `lead finish --merge`, so --merge alone must NOT count as the human
// confirmation that lifts the guardrail. Only --override-guardrail does.
func TestRun_GuardrailMergeFlagDoesNotOverride(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Files = []string{".claude/settings.json"}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Merged || len(fake.MergeCalls) != 0 || len(fake.Closed) != 0 {
		t.Errorf("Result = %+v merges=%v closed=%v; --merge alone must not merge a guarded PR", res, fake.MergeCalls, fake.Closed)
	}
	if !strings.Contains(res.Message, "--override-guardrail") {
		t.Errorf("message %q lacks the human override hint", res.Message)
	}
}

func TestRun_GuardrailOverrideMerges(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Files = []string{".claude/settings.json"}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, OverrideGuardrail: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Merged || len(fake.MergeCalls) != 1 {
		t.Errorf("Result = %+v merges=%v; explicit --override-guardrail is the human confirmation", res, fake.MergeCalls)
	}
}

// issue #230: dispatch's state record has no PR number, so the headless
// `lead finish <issue> --merge` looks it up from the recorded branch.
func TestRun_NoRecordedPRDiscoversByBranch(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedRecord(t, path, state.Workflow{Branch: "issue/36-x"})
	fake := baseFake()
	fake.PRByBranch = map[string]int{"issue/36-x": 7}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Merged {
		t.Errorf("Result = %+v, want merge after discovering PR 7", res)
	}
	if !reflect.DeepEqual(fake.PRByBranchCalls, []string{"issue/36-x"}) {
		t.Errorf("branch lookups = %v, want the recorded branch", fake.PRByBranchCalls)
	}
	if !reflect.DeepEqual(fake.MergeCalls, []int{7}) {
		t.Errorf("merges = %v, want PR 7", fake.MergeCalls)
	}
}

func TestRun_GuardrailLeavesUnrelatedPRsOnAuto(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Files = []string{"internal/x.go", "docs/rfc.md"}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || !res.Merged || len(res.Guarded) != 0 {
		t.Errorf("Result = %+v, %v; want normal auto merge", res, err)
	}
	if got := loadOne(t, path); got.MergePolicy != "" || got.PolicyReason != "" {
		t.Errorf("record policy = %q/%q, want untouched", got.MergePolicy, got.PolicyReason)
	}
}

func TestRun_GuardrailFileListFailureStops(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.FilesErr = errors.New("gh boom")

	_, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err == nil || !strings.Contains(err.Error(), "gh boom") {
		t.Fatalf("err = %v, want file-list failure surfaced (fail closed)", err)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merged despite unknown file list")
	}
}

func TestRun_RepoURLIsReducedToSlugForAPI(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{Repository: "https://github.com/o/r.git"})
	fake := baseFake()
	fake.AutoMergeAllowed = false

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || res.Merged {
		t.Fatalf("Result = %+v, %v; want auto-merge fallback pause", res, err)
	}
	if !reflect.DeepEqual(fake.AutoMergeRepos, []string{"o/r"}) {
		t.Errorf("repo passed to gh api = %v, want [o/r]", fake.AutoMergeRepos)
	}
}

// CI alone is enough: review:pass is advisory since #278.
func TestRun_CIOnlyMerges(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || !res.Merged {
		t.Fatalf("Result = %+v, %v; want risk:a merge", res, err)
	}
	if !reflect.DeepEqual(fake.MergeCalls, []int{7}) || !reflect.DeepEqual(fake.Closed, []int{36}) {
		t.Errorf("merges = %v closed = %v; want PR 7 merged and issue 36 closed", fake.MergeCalls, fake.Closed)
	}
}

// issue #246/#249/#250/#278: review markers still provide the scenario
// score; a failed comment or head lookup fails closed.
// A failed PR-comment lookup cannot prove a review pass, so finish must
// stop (fail closed).
func TestRun_ReviewCommentLookupFailureStops(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PRThreadErr = errors.New("comments boom")

	_, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err == nil || !strings.Contains(err.Error(), "comments boom") {
		t.Fatalf("err = %v, want the comment lookup failure surfaced", err)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merged despite an unknown review verdict")
	}
}

// A failed head-SHA lookup cannot prove the review is current either.
func TestRun_HeadSHALookupFailureStops(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PRHeadSHAErr = errors.New("head boom")

	_, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err == nil || !strings.Contains(err.Error(), "head boom") {
		t.Fatalf("err = %v, want the head lookup failure surfaced", err)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merged despite an unknown head SHA")
	}
}

// issue #273: a skipped check is not a pass. GitHub reports skipped/neutral
// checks as mergeable, so a path-filtered job could let an untested PR merge.
func TestWaitChecks_SkippingIsNotPass(t *testing.T) {
	fake := &testutil.FakeGhClient{
		Checks: []ports.PRCheck{{Name: "test", Bucket: "skipping", State: "SKIPPED"}},
	}
	err := WaitChecks(context.Background(), fake, 7, time.Minute, time.Millisecond, noSleep)
	if err == nil || !strings.Contains(err.Error(), "skipped") {
		t.Fatalf("err = %v, want skipped-check failure", err)
	}
}

func TestWaitChecks_PassStillSucceeds(t *testing.T) {
	fake := &testutil.FakeGhClient{
		Checks: []ports.PRCheck{{Name: "test", Bucket: "pass", State: "SUCCESS"}},
	}
	if err := WaitChecks(context.Background(), fake, 7, time.Minute, time.Millisecond, noSleep); err != nil {
		t.Fatalf("err = %v, want pass", err)
	}
}

// issue #274: finish appends a merge record; it must not count as another run.
func TestRun_RecordsMergeInLedger(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	ledgerPath := t.TempDir() + "/runs.jsonl"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()

	if _, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep, LedgerPath: ledgerPath,
	}); err != nil {
		t.Fatal(err)
	}
	recs, err := ledger.Read(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	if recs[0].Phase != ledger.PhaseMerge || recs[0].Outcome != ledger.OutcomeCompleted {
		t.Fatalf("record = %+v", recs[0])
	}
}

// issue #274 review: --outcome blocked is not a success.
func TestMergeOutcome_BlockedIsNotCompleted(t *testing.T) {
	if got := mergeOutcome(Result{}, nil, Options{Outcome: "blocked"}); got != ledger.OutcomeBlocked {
		t.Fatalf("outcome = %q, want %q", got, ledger.OutcomeBlocked)
	}
	if got := mergeOutcome(Result{}, errors.New("boom"), Options{}); got != ledger.OutcomeError {
		t.Fatalf("outcome = %q, want error", got)
	}
}

func TestRun_RecordsGuardrailAndScenarioFailureReasons(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	ledgerPath := t.TempDir() + "/runs.jsonl"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Files = []string{"AGENTS.md"}

	if _, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep, LedgerPath: ledgerPath,
	}); err != nil {
		t.Fatal(err)
	}

	fake2 := baseFake()
	fake2.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=" + testSHA + " verdict=pass scenarios=1/2 -->"}}
	if _, err := Run(context.Background(), fake2, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep, LedgerPath: ledgerPath,
	}); err != nil {
		t.Fatal(err)
	}

	recs, err := ledger.Read(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	if recs[0].FailureReason != ledger.FailureGuardrail {
		t.Errorf("rec[0].FailureReason = %q, want %q", recs[0].FailureReason, ledger.FailureGuardrail)
	}
	if recs[1].FailureReason != ledger.FailureScenarioFail {
		t.Errorf("rec[1].FailureReason = %q, want %q", recs[1].FailureReason, ledger.FailureScenarioFail)
	}
}

// issue #278: a scenario score recorded by `lead review` gates the merge
// even when the diff review passed.
func TestRun_ScenarioFailureStops(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=" + testSHA + " verdict=pass scenarios=1/2 -->"}}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("scenario pause = %v, want a clean pause", err)
	}
	if res.Merged || len(fake.MergeCalls) != 0 {
		t.Fatalf("Result = %+v merges=%v; want no merge at 1/2", res, fake.MergeCalls)
	}
	if !strings.Contains(res.Message, "1/2") {
		t.Errorf("message = %q, want the scenario score", res.Message)
	}
	if len(fake.Comments) != 1 {
		t.Errorf("comments = %+v, want the pause reason on the issue", fake.Comments)
	}
}

func TestRun_ScenarioStaleHeadStops(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa verdict=pass scenarios=1/1 -->"}}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || res.Merged {
		t.Fatalf("Result = %+v, %v; want a stale-scenario pause", res, err)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("merged with a scenario recorded for another head")
	}
}

func TestRun_ScenarioPassMerges(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=" + testSHA + " verdict=needs-work scenarios=2/2 -->"}}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || !res.Merged {
		t.Fatalf("Result = %+v, %v; want a merge: the diff review is advisory", res, err)
	}
}

// A scenario harness failure is not "no scenario": finish must fail closed.
func TestRun_ScenarioHarnessErrorStops(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=" + testSHA + " verdict=needs-work scenarios=error -->"}}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || res.Merged {
		t.Fatalf("Result = %+v, %v; want a harness-error pause", res, err)
	}
	if !strings.Contains(res.Message, "harness") {
		t.Errorf("message = %q, want the harness failure", res.Message)
	}
}

// A scenario file without a review result must not merge (forgotten review).
func TestRun_ScenarioFileWithoutReviewStops(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	scenarioPath := scenario.Path(filepath.Dir(path), "o/r", 36)
	if err := scenario.Save(scenarioPath, "## Steps\n1. `lead x` → exit 0\n"); err != nil {
		t.Fatal(err)
	}
	fake := baseFake()
	fake.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=" + testSHA + " verdict=pass scenarios=0/0 -->"}}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || res.Merged {
		t.Fatalf("Result = %+v, %v; want a missing-review pause", res, err)
	}
	if !strings.Contains(res.Message, "lead review") {
		t.Errorf("message = %q, want the review step", res.Message)
	}
}

// A 0/0 marker is advisory: a later head does not block the merge.
func TestRun_ZeroScenarioIgnoresHead(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa verdict=pass scenarios=0/0 -->"}}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || !res.Merged {
		t.Fatalf("Result = %+v, %v; want a merge with a 0/0 marker", res, err)
	}
}

// issue #295: an issue body that carries ## シナリオ must not merge with no
// stored scenario/review result (the old 0/0 path).
func TestRun_ScenarioInBodyWithoutStoredScenarioPauses(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	iss := fake.Issues[36]
	iss.Body = "# x\n\n## シナリオ\n\n1. `go test ./...` が通る\n"
	fake.Issues[36] = iss

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Merged || len(fake.MergeCalls) != 0 {
		t.Errorf("merged with no stored scenario: res=%+v merges=%v", res, fake.MergeCalls)
	}
	if !strings.Contains(res.Message, "scenario") {
		t.Errorf("message does not explain the missing scenario: %q", res.Message)
	}
	if len(fake.Comments) != 1 || !strings.Contains(fake.Comments[0].Body, "scenario") {
		t.Errorf("pause comment = %+v, want a scenario explanation", fake.Comments)
	}
}

// issue #298 review: callers such as `lead land` pass nil for the sleep
// function; pending checks must not panic.
func TestWaitChecks_NilSleepDefaultsToTimeSleep(t *testing.T) {
	fake := &testutil.FakeGhClient{ChecksSeq: [][]ports.PRCheck{
		{{Name: "test", Bucket: "pending"}},
		{{Name: "test", Bucket: "pass"}},
	}}
	if err := WaitChecks(context.Background(), fake, 7, time.Second, time.Millisecond, nil); err != nil {
		t.Fatalf("WaitChecks(nil sleep) = %v, want nil", err)
	}
	if fake.ChecksCalls != 2 {
		t.Errorf("check polls = %d, want 2 (pending then pass)", fake.ChecksCalls)
	}
}

type fakeRebaseGit struct {
	fakePostMergeGit
	fetched     []string
	rebased     []string
	aborted     []string
	forcePushed []string
	rebaseErr   error
}

func (f *fakeRebaseGit) Fetch(dir, remote, ref string) error {
	f.fetched = append(f.fetched, dir+":"+remote+"/"+ref)
	return nil
}

func (f *fakeRebaseGit) Rebase(dir, onto string) error {
	f.rebased = append(f.rebased, dir+":"+onto)
	return f.rebaseErr
}

func (f *fakeRebaseGit) RebaseAbort(dir string) error {
	f.aborted = append(f.aborted, dir)
	return nil
}

func (f *fakeRebaseGit) PushForceWithLease(dir, remote, refspec string) error {
	f.forcePushed = append(f.forcePushed, dir+":"+remote+" "+refspec)
	return nil
}

// issue #310: when a PR is CONFLICTING because an earlier parallel PR landed
// on main, finish attempts to fetch origin/main, rebase the issue's worktree,
// and force-push with lease before waiting for checks and merging.
func TestRun_AutoRebasesConflictingPRWhenWorktreeCleanlyRebases(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	wt := t.TempDir()
	seedWithPR(t, path, state.Workflow{
		Branch:   "issue/36-x",
		Worktree: wt,
	})
	fake := baseFake()
	fake.PR = ports.PRInfo{Number: 7, State: "OPEN", Mergeable: "CONFLICTING"}
	rg := &fakeRebaseGit{}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep, Git: rg,
	})
	if err != nil {
		t.Fatalf("Run: %v, want auto-rebase to recover and merge", err)
	}
	if !res.Merged || !res.Closed {
		t.Errorf("Result = %+v, want Merged and Closed", res)
	}
	if len(rg.fetched) != 1 || rg.fetched[0] != wt+":origin/main" {
		t.Errorf("fetched = %v, want [%s:origin/main]", rg.fetched, wt)
	}
	if len(rg.rebased) != 1 || rg.rebased[0] != wt+":origin/main" {
		t.Errorf("rebased = %v, want [%s:origin/main]", rg.rebased, wt)
	}
	if len(rg.forcePushed) != 1 || rg.forcePushed[0] != wt+":origin HEAD:refs/heads/issue/36-x" {
		t.Errorf("forcePushed = %v, want [%s:origin HEAD:refs/heads/issue/36-x]", rg.forcePushed, wt)
	}
	if len(rg.aborted) != 0 {
		t.Errorf("aborted = %v, want none on clean rebase", rg.aborted)
	}
}

// issue #310: when auto-rebase fails on a real conflict, finish aborts the
// rebase and stops with a conflict error without force-pushing or merging.
func TestRun_ConflictingPRAutoRebaseFailureAbortsAndStops(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	wt := t.TempDir()
	seedWithPR(t, path, state.Workflow{
		Branch:   "issue/36-x",
		Worktree: wt,
	})
	fake := baseFake()
	fake.PR = ports.PRInfo{Number: 7, State: "OPEN", Mergeable: "CONFLICTING"}
	rg := &fakeRebaseGit{rebaseErr: errors.New("CONFLICT (content): Merge conflict in foo.go")}

	_, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep, Git: rg,
	})
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("Run = %v, want conflict error when auto-rebase fails", err)
	}
	if len(rg.aborted) != 1 || rg.aborted[0] != wt {
		t.Errorf("aborted = %v, want [%s]", rg.aborted, wt)
	}
	if len(rg.forcePushed) != 0 {
		t.Errorf("forcePushed = %v, want none after rebase failure", rg.forcePushed)
	}
	if len(fake.MergeCalls) != 0 {
		t.Errorf("MergeCalls = %v, want none", fake.MergeCalls)
	}
}

// conflictRecoverGh wraps FakeGhClient locally for multi-call PrInfo / PrMerge sequences.
type conflictRecoverGh struct {
	*testutil.FakeGhClient
	prSeq       []ports.PRInfo
	prIdx       int
	mergeErrSeq []error
	mergeIdx    int
	headSeq     []string
}

func (g *conflictRecoverGh) PrInfo(ctx context.Context, pr int) (ports.PRInfo, error) {
	g.PRCalls = append(g.PRCalls, pr)
	if len(g.prSeq) > 0 {
		idx := g.prIdx
		if idx >= len(g.prSeq) {
			idx = len(g.prSeq) - 1
		}
		g.prIdx++
		return g.prSeq[idx], nil
	}
	return g.FakeGhClient.PrInfo(ctx, pr)
}

func (g *conflictRecoverGh) PrMerge(ctx context.Context, pr int, headSHA string) error {
	g.MergeCalls = append(g.MergeCalls, pr)
	g.MergeHeads = append(g.MergeHeads, headSHA)
	if g.mergeIdx < len(g.mergeErrSeq) {
		err := g.mergeErrSeq[g.mergeIdx]
		g.mergeIdx++
		return err
	}
	return g.FakeGhClient.MergeErr
}

func (g *conflictRecoverGh) PrHeadSHA(ctx context.Context, pr int) (string, error) {
	if g.mergeIdx > 0 && len(g.headSeq) > 0 {
		idx := g.mergeIdx - 1
		if idx >= len(g.headSeq) {
			idx = len(g.headSeq) - 1
		}
		return g.headSeq[idx], nil
	}
	return g.FakeGhClient.PrHeadSHA(ctx, pr)
}

func TestPrepareLandingPR_AutoRebasesConflictingAfterUnknownPoll(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	wt := t.TempDir()
	seedWithPR(t, path, state.Workflow{Issue: 3, Branch: "issue/3-x", Worktree: wt})
	gh := &conflictRecoverGh{
		FakeGhClient: baseFake(),
		prSeq: []ports.PRInfo{
			{Number: 11, State: "OPEN", Mergeable: "UNKNOWN"},
			{Number: 11, State: "OPEN", Mergeable: "CONFLICTING"},
		},
	}
	rg := &fakeRebaseGit{}

	rebased, err := PrepareLandingPR(context.Background(), gh, &state.Store{Path: path}, 3, 11, Options{
		Git: rg, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("PrepareLandingPR: %v", err)
	}
	if !rebased {
		t.Errorf("rebased = false, want true")
	}
	if len(rg.rebased) != 1 || len(rg.forcePushed) != 1 {
		t.Errorf("expected rebase + force-push, got rebased=%v pushed=%v", rg.rebased, rg.forcePushed)
	}
}

func TestPrepareLandingPR_RealConflictReturnsErrMergeConflict(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	wt := t.TempDir()
	seedWithPR(t, path, state.Workflow{Issue: 3, Branch: "issue/3-x", Worktree: wt})
	gh := baseFake()
	gh.PR = ports.PRInfo{Number: 11, State: "OPEN", Mergeable: "CONFLICTING"}
	rg := &fakeRebaseGit{rebaseErr: errors.New("CONFLICT (content): Merge conflict in lib/app.ex")}

	rebased, err := PrepareLandingPR(context.Background(), gh, &state.Store{Path: path}, 3, 11, Options{
		Git: rg, Sleep: noSleep,
	})
	if rebased {
		t.Error("rebased = true on failed rebase, want false")
	}
	if !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("PrepareLandingPR = %v, want ErrMergeConflict", err)
	}
	if len(rg.aborted) != 1 {
		t.Errorf("aborted = %v, want 1 abort", rg.aborted)
	}
}

func TestRun_PrMergeConflictTriggersAutoRebaseAndRetriesOnce(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	wt := t.TempDir()
	seedWithPR(t, path, state.Workflow{Branch: "issue/36-x", Worktree: wt})
	gh := &conflictRecoverGh{
		FakeGhClient: baseFake(),
		prSeq: []ports.PRInfo{
			{Number: 7, State: "OPEN", Mergeable: "MERGEABLE"},
			{Number: 7, State: "OPEN", Mergeable: "CONFLICTING"},
		},
		mergeErrSeq: []error{
			errors.New("gh pr merge 7: exit status 1: Pull request o/r#7 is not mergeable: the merge commit cannot be cleanly created"),
			nil,
		},
		headSeq: []string{"rebasedsha1234567890abcdef1234567890abcd"},
	}
	rg := &fakeRebaseGit{}

	res, err := Run(context.Background(), gh, &state.Store{Path: path}, 36, Options{
		PR: 7, Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep, Git: rg,
	})
	if err != nil {
		t.Fatalf("Run: %v, want mid-flight merge conflict recovery", err)
	}
	if !res.Merged || !res.Closed {
		t.Errorf("Result = %+v, want Merged and Closed after auto-rebase", res)
	}
	if len(rg.rebased) != 1 || len(rg.forcePushed) != 1 {
		t.Errorf("expected rebase+push recovery, got rebased=%v pushed=%v", rg.rebased, rg.forcePushed)
	}
	if len(gh.MergeCalls) != 2 {
		t.Errorf("MergeCalls = %v, want 2 attempts (initial conflict + post-rebase success)", gh.MergeCalls)
	}
}

// issue #338: when a PR with a scenario is auto-rebased inside standalone
// finish.Run, the old-SHA scenario pass must NOT be reused; finish must pause
// for re-review at the new HEAD instead of merging.
func TestRun_ScenarioPRAutoRebasedInFinishPausesForReReview(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	wt := t.TempDir()
	seedWithPR(t, path, state.Workflow{
		Branch:   "issue/36-x",
		Worktree: wt,
	})
	scenarioPath := scenario.Path(filepath.Dir(path), "o/r", 36)
	if err := scenario.Save(scenarioPath, "## Steps\n1. `lead x` → exit 0\n"); err != nil {
		t.Fatal(err)
	}
	newSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	gh := &conflictRecoverGh{
		FakeGhClient: baseFake(),
		prSeq: []ports.PRInfo{
			{Number: 7, State: "OPEN", Mergeable: "CONFLICTING"},
		},
	}
	// Old SHA had a passing scenario review, but PrHeadSHA returns the new rebased SHA.
	gh.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=" + testSHA + " verdict=pass scenarios=1/1 -->"}}
	gh.PRHeadSHA = newSHA
	rg := &fakeRebaseGit{}

	res, err := Run(context.Background(), gh, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep, Git: rg,
	})
	if err != nil {
		t.Fatalf("Run: %v, want clean pause for re-review", err)
	}
	if res.Merged || len(gh.MergeCalls) != 0 {
		t.Fatalf("merged after auto-rebase without re-review: res=%+v merges=%v", res, gh.MergeCalls)
	}
	if !strings.Contains(res.Message, "lead review") {
		t.Errorf("message = %q, want re-review guidance", res.Message)
	}
	if len(gh.Comments) != 1 || !strings.Contains(gh.Comments[0].Body, "lead review") {
		t.Errorf("pause comment = %+v, want re-review explanation on issue", gh.Comments)
	}
}

func TestRun_ScenarioPRAutoRebasedEvenWithStaleHeadReadPausesForReReview(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	wt := t.TempDir()
	seedWithPR(t, path, state.Workflow{
		Branch:   "issue/36-x",
		Worktree: wt,
	})
	scenarioPath := scenario.Path(filepath.Dir(path), "o/r", 36)
	if err := scenario.Save(scenarioPath, "## Steps\n1. `lead x` → exit 0\n"); err != nil {
		t.Fatal(err)
	}
	gh := baseFake()
	gh.PR = ports.PRInfo{Number: 7, State: "OPEN", Mergeable: "CONFLICTING"}
	gh.PRThread = []ports.Comment{{Body: "<!-- lead-review sha=" + testSHA + " verdict=pass scenarios=1/1 -->"}}
	rg := &fakeRebaseGit{}

	res, err := Run(context.Background(), gh, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep, Git: rg,
	})
	if err != nil {
		t.Fatalf("Run: %v, want clean pause for re-review", err)
	}
	if res.Merged || len(gh.MergeCalls) != 0 {
		t.Fatalf("merged after auto-rebase without re-review: res=%+v merges=%v", res, gh.MergeCalls)
	}
}

func TestRun_AutoMergePausesOnTamperingSignals(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Files = []string{"pkg/app_test.go"}
	fake.PrDiffs = map[int]string{
		7: strings.Join([]string{
			"diff --git a/pkg/app_test.go b/pkg/app_test.go",
			"--- a/pkg/app_test.go",
			"+++ b/pkg/app_test.go",
			"@@ -1,3 +1,2 @@",
			" func TestX(t *testing.T) {",
			"-	t.Fatal(\"boom\")",
			" }",
		}, "\n") + "\n",
	}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("Run: %v, want clean pause", err)
	}
	if res.Merged || len(fake.MergeCalls) != 0 || !res.ChecksPassed {
		t.Fatalf("Result = %+v merges=%v; want pause without merge", res, fake.MergeCalls)
	}
	if !strings.Contains(res.Message, "--override-guardrail") || !strings.Contains(res.Message, "pkg/app_test.go") {
		t.Errorf("message = %q, want tampering explanation and override hint", res.Message)
	}
	if len(fake.Comments) != 1 || !strings.Contains(fake.Comments[0].Body, "pkg/app_test.go") {
		t.Errorf("issue comments = %+v, want pause reason commented", fake.Comments)
	}
}

func TestRun_AutoMergePausesOnHighRiskPath(t *testing.T) {
	t.Run("default high risk path", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.Files = []string{"internal/auth/session.go"}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Merged || len(fake.MergeCalls) != 0 {
			t.Fatalf("merged high-risk PR: res=%+v merges=%v", res, fake.MergeCalls)
		}
		if !strings.Contains(res.Message, "internal/auth/session.go") || !strings.Contains(res.Message, "--override-guardrail") {
			t.Errorf("message = %q, want high-risk file and override hint", res.Message)
		}
		if len(fake.Comments) != 1 {
			t.Errorf("comments = %+v, want issue pause comment", fake.Comments)
		}
	})

	t.Run("custom extra high risk path", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.Files = []string{"billing/charge.go"}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep, HighRiskPaths: []string{"billing/*"},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Merged || len(fake.MergeCalls) != 0 {
			t.Fatalf("merged custom high-risk PR: res=%+v merges=%v", res, fake.MergeCalls)
		}
		if !strings.Contains(res.Message, "billing/charge.go") {
			t.Errorf("message = %q, want billing/charge.go", res.Message)
		}
	})
}

func TestRun_AutoMergePausesOnBlastRadius(t *testing.T) {
	t.Run("files exceed MaxAutoMergeFiles", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.Files = []string{"a.go", "b.go", "c.go"}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep, MaxAutoMergeFiles: 2,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Merged || len(fake.MergeCalls) != 0 {
			t.Fatalf("merged oversized file-count PR: res=%+v", res)
		}
		if !strings.Contains(res.Message, "--override-guardrail") {
			t.Errorf("message = %q, want override hint", res.Message)
		}
		if len(fake.Comments) != 1 {
			t.Errorf("comments = %+v, want issue pause comment", fake.Comments)
		}
	})

	t.Run("lines exceed MaxAutoMergeLines", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.Files = []string{"a.go"}
		fake.PrDiffs = map[int]string{
			7: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,6 @@\n+1\n+2\n+3\n+4\n+5\n+6\n",
		}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep, MaxAutoMergeLines: 5,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Merged || len(fake.MergeCalls) != 0 {
			t.Fatalf("merged oversized line-count PR: res=%+v", res)
		}
		if len(fake.Comments) != 1 {
			t.Errorf("comments = %+v, want issue pause comment", fake.Comments)
		}
	})

	t.Run("within limits merges cleanly", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.Files = []string{"a.go", "b.go"}
		fake.PrDiffs = map[int]string{
			7: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n+1\n+2\ndiff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1,1 +1,2 @@\n+3\n+4\n",
		}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep, MaxAutoMergeFiles: 2, MaxAutoMergeLines: 5,
		})
		if err != nil || !res.Merged {
			t.Fatalf("Run = %+v, %v; want merge within limits", res, err)
		}
	})
}

func TestRun_ZeroScenarioNeedsWorkWithBlockersPauses(t *testing.T) {
	t.Run("0/0 needs-work with BLOCKERS section pauses", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.PRThread = []ports.Comment{{
			Body: "<!-- lead-review sha=" + testSHA + " verdict=needs-work scenarios=0/0 -->\nBLOCKERS: 1 | ADVISORIES: 0\n\n### BLOCKERS\n- sql injection\n",
		}}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Merged || len(fake.MergeCalls) != 0 {
			t.Fatalf("merged despite 0/0 needs-work with blocker: res=%+v", res)
		}
		if len(fake.Comments) != 1 {
			t.Errorf("comments = %+v, want pause comment", fake.Comments)
		}
	})

	t.Run("unset scenarios needs-work with BLOCKERS count pauses", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.PRThread = []ports.Comment{{
			Body: "<!-- lead-review sha=" + testSHA + " verdict=needs-work -->\nBLOCKERS: 2 | ADVISORIES: 1\n",
		}}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Merged || len(fake.MergeCalls) != 0 {
			t.Fatalf("merged despite unset-scenarios needs-work with blocker: res=%+v", res)
		}
	})

	t.Run("0/0 needs-work with zero blockers still merges", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.PRThread = []ports.Comment{{
			Body: "<!-- lead-review sha=" + testSHA + " verdict=needs-work scenarios=0/0 -->\nBLOCKERS: 0 | ADVISORIES: 1\n\n### BLOCKERS\n- none\n\n### ADVISORIES\n- nit\n",
		}}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep,
		})
		if err != nil || !res.Merged {
			t.Fatalf("Run = %+v, %v; want advisory needs-work without blockers to merge", res, err)
		}
	})
}

func TestRun_OverrideGuardrailBypassesRiskTieredGates(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Files = []string{"internal/auth/session.go", "pkg/app_test.go"}
	fake.PrDiffs = map[int]string{
		7: "diff --git a/pkg/app_test.go b/pkg/app_test.go\n--- a/pkg/app_test.go\n+++ b/pkg/app_test.go\n@@ -1,3 +1,2 @@\n-	t.Fatal(\"boom\")\n",
	}
	fake.PRThread = []ports.Comment{{
		Body: "<!-- lead-review sha=" + testSHA + " verdict=needs-work scenarios=0/0 -->\nBLOCKERS: 1 | ADVISORIES: 0\n\n### BLOCKERS\n- critical\n",
	}}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, OverrideGuardrail: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
		MaxAutoMergeFiles: 1, MaxAutoMergeLines: 1,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Merged || len(fake.MergeCalls) != 1 {
		t.Fatalf("Result = %+v merges=%v; --override-guardrail should bypass risk-tiered gates", res, fake.MergeCalls)
	}
}

func TestRun_LeadJSONModificationRequiresOverrideGuardrail(t *testing.T) {
	path := t.TempDir() + "/wf.json"
	seedWithPR(t, path, state.Workflow{})
	fake := baseFake()
	fake.Files = []string{".lead.json"}

	res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Merged || len(fake.MergeCalls) != 0 {
		t.Fatalf("merged .lead.json change without --override-guardrail: res=%+v", res)
	}
	if len(res.Guarded) != 1 || res.Guarded[0] != ".lead.json" {
		t.Errorf("Guarded = %v, want [.lead.json]", res.Guarded)
	}
	if len(fake.Comments) != 1 || !strings.Contains(fake.Comments[0].Body, ".lead.json") {
		t.Errorf("pause comments = %+v, want .lead.json explanation", fake.Comments)
	}

	res2, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
		Merge: true, OverrideGuardrail: true, Close: true, Timeout: time.Minute, Sleep: noSleep,
	})
	if err != nil || !res2.Merged {
		t.Fatalf("Run with OverrideGuardrail = %+v, %v; want merged", res2, err)
	}
}

func TestRun_ExtraProtectedAndHighRiskPaths(t *testing.T) {
	t.Run("extra ProtectedPaths guards PR", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.Files = []string{"infra/cluster.yaml"}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep,
			ProtectedPaths: []string{"infra/"},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Merged || len(fake.MergeCalls) != 0 {
			t.Fatalf("merged PR touching extra protected path: res=%+v", res)
		}
		if len(res.Guarded) != 1 || res.Guarded[0] != "infra/cluster.yaml" {
			t.Errorf("Guarded = %v, want [infra/cluster.yaml]", res.Guarded)
		}
	})

	t.Run("extra HighRiskPaths pauses auto-merge", func(t *testing.T) {
		path := t.TempDir() + "/wf.json"
		seedWithPR(t, path, state.Workflow{})
		fake := baseFake()
		fake.Files = []string{"billing/checkout.go"}

		res, err := Run(context.Background(), fake, &state.Store{Path: path}, 36, Options{
			Merge: true, Timeout: time.Minute, Sleep: noSleep,
			HighRiskPaths: []string{"billing/*"},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Merged || len(fake.MergeCalls) != 0 {
			t.Fatalf("auto-merged PR touching extra high-risk path: res=%+v", res)
		}
		if len(fake.Comments) != 1 || !strings.Contains(fake.Comments[0].Body, "billing/checkout.go") {
			t.Errorf("pause comments = %+v, want billing/checkout.go explanation", fake.Comments)
		}
	})
}

