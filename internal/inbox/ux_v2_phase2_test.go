package inbox

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"

	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/state"
)

func TestPhase2_Overview_BlockedReasonSingleOccurrenceAndNoDupFromBody(t *testing.T) {
	gh, _, m := newFixture(t)
	m.width = 140
	m.height = 40

	reasonText := "CI passed for PR #11, but it touches protected files (AGENTS.md). Human override required."
	gh.Issues[9] = ports.Issue{
		Number:        9,
		Title:         "blocked guardrail issue",
		State:         "OPEN",
		Labels:        []string{"blocked"},
		BlockedReason: reasonText,
		Body:          "## Summary\nFix token race.\n\n## Blocked reason\n" + reasonText + "\n\n## Details\nKeep mutex locked.",
	}
	if err := m.opts.Store.Upsert(state.Workflow{
		Issue:        9,
		Status:       state.StatusBlocked,
		Agent:        "claude",
		Attempts:     2,
		LastError:    reasonText,
		PullRequests: []state.PRRef{{Number: 11, Status: "open"}},
	}); err != nil {
		t.Fatal(err)
	}

	m, _ = Drain(m, m.loadCmd())
	// Blocked should be first section so focus lands on #9 automatically.
	row, ok := m.current()
	if !ok || row.IsHeader() || row.Item.Number != 9 {
		t.Fatalf("expected initial cursor on blocked #9, got %+v", row)
	}

	lines, _ := m.previewContent(100)
	overview := strings.Join(lines, "\n")

	if got := strings.Count(overview, "Blocked reason"); got > 1 {
		t.Errorf("Overview contains 'Blocked reason' %d times, want <= 1:\n%s", got, overview)
	}
	if got := strings.Count(overview, reasonText); got != 1 {
		t.Errorf("Overview contains blocked reason text %d times, want exactly 1:\n%s", got, overview)
	}
	if !strings.Contains(overview, "Fix token race.") || !strings.Contains(overview, "Keep mutex locked.") {
		t.Errorf("Overview should preserve non-blocked body sections:\n%s", overview)
	}
}

func TestPhase2_Overview_SeparatesDiffAndLiveOutputToTabs(t *testing.T) {
	gh, _, m := newFixture(t)
	m.width = 140
	m.height = 40

	diffContent := "diff --git a/pkg/foo.go b/pkg/foo.go\n" +
		"--- a/pkg/foo.go\n" +
		"+++ b/pkg/foo.go\n" +
		"@@ -1,2 +1,3 @@\n" +
		" line1\n" +
		"+DIFF_UNIQUE_ADDED_LINE\n"
	gh.PrDiffs = map[int]string{77: diffContent}
	if err := m.opts.Store.Upsert(state.Workflow{
		Issue:        7,
		Status:       state.StatusAwaitingReview,
		Agent:        "agy",
		PullRequests: []state.PRRef{{Number: 77, Status: "open"}},
	}); err != nil {
		t.Fatal(err)
	}

	logPath := t.TempDir() + "/issue-70.log"
	if err := os.WriteFile(logPath, []byte("[agy] LIVE_LOG_UNIQUE_LINE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.opts.Store.Upsert(state.Workflow{
		Issue:   70,
		Status:  state.StatusInProgress,
		Agent:   "agy",
		LogPath: logPath,
		Branch:  "issue/70-run",
	}); err != nil {
		t.Fatal(err)
	}
	gh.Issues[70] = ports.Issue{Number: 70, Title: "running task", Body: "run body", State: "OPEN"}

	m, _ = Drain(m, m.loadCmd())

	// Select needs-review #7: Overview must NOT dump raw diff, 2:Diff MUST show it.
	idx7 := m.rowIndex(KindNeedsReview, 7)
	m.cursor = idx7
	m, _ = Drain(m, m.loadPreviewForCurrent())

	ovLines, _ := m.previewContent(100)
	ov := strings.Join(ovLines, "\n")
	if strings.Contains(ov, "diff --git") || strings.Contains(ov, "DIFF_UNIQUE_ADDED_LINE") {
		t.Errorf("1:Overview must not dump raw PR diff:\n%s", ov)
	}
	if !strings.Contains(ov, "pkg/foo.go") && !strings.Contains(ov, "1 file") && !strings.Contains(ov, "Changed files") {
		t.Errorf("1:Overview should summarize diff scale:\n%s", ov)
	}
	if !strings.Contains(ov, "2:Diff") && !strings.Contains(ov, "[2] Diff") {
		t.Errorf("1:Overview should hint switching to Diff tab:\n%s", ov)
	}

	m = press(t, m, "2")
	diffLines, _ := m.previewContent(100)
	diffText := strings.Join(diffLines, "\n")
	if !strings.Contains(diffText, "diff --git") || !strings.Contains(diffText, "DIFF_UNIQUE_ADDED_LINE") {
		t.Errorf("2:Diff must show raw PR diff:\n%s", diffText)
	}

	// Select running #70: Overview must NOT dump Agent Live Output, 3:Log MUST show it.
	m = press(t, m, "1")
	idx70 := m.rowIndex(KindRunning, 70)
	m.cursor = idx70
	m, _ = Drain(m, m.loadPreviewForCurrent())

	runOvLines, _ := m.previewContent(100)
	runOv := strings.Join(runOvLines, "\n")
	if strings.Contains(runOv, "Agent Live Output") || strings.Contains(runOv, "LIVE_LOG_UNIQUE_LINE") {
		t.Errorf("1:Overview must not dump raw Agent Live Output:\n%s", runOv)
	}
	if !strings.Contains(runOv, "3:Log") && !strings.Contains(runOv, "[3] Log") {
		t.Errorf("1:Overview should hint switching to Log tab:\n%s", runOv)
	}

	m = press(t, m, "3")
	logLines, _ := m.previewContent(100)
	logText := strings.Join(logLines, "\n")
	if !strings.Contains(logText, "Agent Live Output") || !strings.Contains(logText, "LIVE_LOG_UNIQUE_LINE") {
		t.Errorf("3:Log must show Agent Live Output and live lines:\n%s", logText)
	}
}

func TestPhase2_SectionOrder_BlockedFirstAndActionableLanding(t *testing.T) {
	review := []ports.IssueSummary{{Number: 1, Title: "rev"}}
	blocked := []ports.IssueSummary{{Number: 2, Title: "blk"}}
	ready := []ports.IssueSummary{{Number: 3, Title: "rdy"}}
	merged := []ports.MergedIssue{{Number: 4, Title: "mrg", MergedAt: time.Now()}}
	wfs := []state.Workflow{{Issue: 5, Status: state.StatusInProgress, Branch: "issue/5-run"}}
	open := []ports.IssueSummary{{Number: 6, Title: "bg"}}

	secs := Build(review, blocked, merged, nil, wfs, BuildOptions{Ready: ready, OpenIssues: open})
	var got []Kind
	for _, s := range secs {
		got = append(got, s.Kind)
	}
	want := []Kind{KindBlocked, KindNeedsReview, KindRunning, KindReady, KindMerged, KindBacklog}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("section order = %v, want %v", got, want)
		}
	}

	// Verify restoreSelection when old item and its section become empty lands on first real item in WIP priority order (Blocked #2).
	secsEmptyReady := Build(review, blocked, merged, nil, wfs, BuildOptions{OpenIssues: open})
	m := Model{sections: secsEmptyReady}
	old := Row{Section: &Section{Kind: KindReady}, Item: &Item{Number: 999, Kind: KindReady}}
	m.restoreSelection(old)
	row, ok := m.current()
	if !ok || row.IsHeader() || row.Item.Number != 2 || row.Section.Kind != KindBlocked {
		t.Fatalf("expected fallback to blocked #2, got %+v", row)
	}
}

func TestPhase2_EmptySectionsCompressedAt80x24Only(t *testing.T) {
	m := Model{
		width:  80,
		height: 24,
		theme:  NewTheme(ModeDark, termenv.TrueColor, nil),
		sections: []Section{
			{Kind: KindBlocked, Items: []Item{{Number: 2, Title: "stuck", Kind: KindBlocked}}},
			{Kind: KindNeedsReview},
			{Kind: KindRunning},
			{Kind: KindReady},
			{Kind: KindMerged, Collapsed: true},
			{Kind: KindBacklog, Collapsed: true},
		},
	}
	v80 := m.View()
	if !strings.Contains(v80, "Empty:") {
		t.Errorf("80x24 view should compress empty sections into 'Empty: ...' line:\n%s", v80)
	}
	if !strings.Contains(v80, "Ready(0)") || !strings.Contains(v80, "Backlog(0)") {
		t.Errorf("80x24 Empty line missing zero-count sections:\n%s", v80)
	}

	m.width = 120
	m.height = 40
	v120 := m.View()
	if strings.Contains(v120, "Empty:") {
		t.Errorf("120x40 view should keep 1-line collapsed empty sections, not 'Empty:':\n%s", v120)
	}
	if !strings.Contains(v120, "Ready (0)") || !strings.Contains(v120, "Backlog (0)") {
		t.Errorf("120x40 view should render empty sections normally:\n%s", v120)
	}
}

func TestPhase2_InspectorFocus_WhitelistIsolationAndQReturnsToList(t *testing.T) {
	gh, _, m := newFixture(t)
	m.width = 120
	m.height = 30
	m.opts.Stop = func(context.Context, int) (string, error) {
		t.Fatal("Stop must never be called from inspectorFocus")
		return "", nil
	}
	m.opts.OverrideBlocked = func(context.Context, int, int, bool) (string, error) {
		t.Fatal("OverrideBlocked must never be called from inspectorFocus")
		return "", nil
	}
	m.detail = ports.Issue{Number: 9, Title: "blocked", Body: strings.Repeat("line\n", 40), State: "OPEN"}
	m = press(t, m, "tab")
	if !m.inspectorFocus {
		t.Fatalf("expected inspectorFocus=true after Tab in split mode")
	}

	// q in inspectorFocus must NOT quit; it must return to left pane.
	msgQ, _ := ParseKey("q")
	next, cmd := m.Update(msgQ)
	m = next.(Model)
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Fatal("q in inspectorFocus must not return tea.Quit")
		}
	}
	if m.inspectorFocus {
		t.Fatalf("q in inspectorFocus should set inspectorFocus=false")
	}

	// Re-enter inspectorFocus and test destructive/mutating keys are blocked.
	m = press(t, m, "tab")
	startAgent := m.Agent()
	startMode := m.AgentMode()
	for _, k := range []string{"a", "e", "t", "x", "d", "n", "c", "m", "s"} {
		m = press(t, m, k)
		if !m.inspectorFocus {
			t.Errorf("key %q must keep inspectorFocus=true", k)
		}
		if m.mode != modeList {
			t.Errorf("key %q in inspectorFocus changed mode to %v, want modeList", k, m.mode)
		}
	}
	// g in inspectorFocus jumps to top of preview, must NOT switch agent.
	m.previewOffset = 5
	m = press(t, m, "g")
	if m.Agent() != startAgent {
		t.Errorf("g in inspectorFocus must not change agent: got %q, want %q", m.Agent(), startAgent)
	}
	if m.previewOffset != 0 {
		t.Errorf("g in inspectorFocus should scroll preview to top (0), got %d", m.previewOffset)
	}
	if m.AgentMode() != startMode {
		t.Errorf("m in inspectorFocus must not change agent mode")
	}
	if len(gh.AddedLabels)+len(gh.RemovedLabels)+len(gh.Comments)+len(gh.Closed) != 0 {
		t.Errorf("inspectorFocus keys must not mutate GitHub state")
	}
}

func TestPhase2_TabDoesNotCollapseInNonSplit(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 80
	m.height = 24
	if m.isSplit() {
		t.Fatalf("expected non-split at 80x24")
	}
	m.expanded = false
	m = press(t, m, "tab")
	if m.expanded {
		t.Errorf("Tab in non-split mode must not toggle-all sections (use z)")
	}
	if m.inspectorFocus {
		t.Errorf("Tab in non-split mode must not set inspectorFocus")
	}
}

func TestPhase2_EscQuitLadder_RootNeverQuits(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 120
	m.height = 30

	// Root left focus: Esc must NOT quit and must show quit hint toast.
	msgEsc, _ := ParseKey("esc")
	next, cmd := m.Update(msgEsc)
	m = next.(Model)
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Fatal("Esc on root modeList must NEVER quit")
		}
	}
	if !strings.Contains(m.status, "Quit with q or Ctrl+C") {
		t.Errorf("Esc on root should show quit hint toast, got %q", m.status)
	}

	// From inspectorFocus -> Enter (modeDetail) -> Esc restores inspectorFocus -> Esc leaves inspectorFocus -> Esc stays at root.
	m = press(t, m, "tab")
	if !m.inspectorFocus {
		t.Fatal("expected inspectorFocus=true")
	}
	m = press(t, m, "enter")
	if m.mode != modeDetail {
		t.Fatalf("expected modeDetail, got %v", m.mode)
	}
	m = press(t, m, "esc")
	if m.mode != modeList || !m.inspectorFocus {
		t.Fatalf("Esc from modeDetail should restore modeList with inspectorFocus=true, got mode=%v focus=%v", m.mode, m.inspectorFocus)
	}
	m = press(t, m, "esc")
	if m.inspectorFocus {
		t.Fatalf("Esc from inspectorFocus should return to left pane")
	}
	next, cmd = m.Update(msgEsc)
	m = next.(Model)
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Fatal("repeated Esc must never quit root modeList")
		}
	}
}

func TestPhase2_ConfirmModal_BlockedOverrideTier3AndProtectedFiles(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 100
	m.height = 28
	if err := m.opts.Store.Upsert(state.Workflow{
		Issue:        9,
		Status:       state.StatusBlocked,
		Agent:        "claude",
		Attempts:     3,
		PullRequests: []state.PRRef{{Number: 11, Status: "open"}},
		LastError:    "CI passed for PR #11, but it touches protected files (AGENTS.md, .agents/rules/testing.md). Run --override-guardrail.",
	}); err != nil {
		t.Fatal(err)
	}
	called := 0
	gotOverride := false
	m.opts.OverrideBlocked = func(_ context.Context, _ int, _ int, overrideGuardrail bool) (string, error) {
		called++
		gotOverride = overrideGuardrail
		return "Merged #9 (guardrail overridden)", nil
	}
	m = press(t, m, "R")

	// Pressing 'a' opens Tier 3 confirm modal without calling OverrideBlocked yet.
	m = press(t, m, "a")
	if m.mode != modeConfirm {
		t.Fatalf("expected modeConfirm after pressing 'a' on blocked issue, got %v", m.mode)
	}
	if called != 0 {
		t.Fatalf("OverrideBlocked must not execute before confirmation")
	}
	if m.confirm.tier != confirmTierSevere {
		t.Fatalf("expected Tier 3 (Severe) modal for guardrail-blocked issue, got tier %d", m.confirm.tier)
	}
	v := m.View()
	if !strings.Contains(v, "AGENTS.md") {
		t.Errorf("Tier 3 modal must display protected file AGENTS.md:\n%s", v)
	}
	if !strings.Contains(v, "Tier 3") {
		t.Errorf("Tier 3 modal must label Tier 3:\n%s", v)
	}

	// Default is N: Enter, Esc, n, q must all cancel without executing.
	for _, cancelKey := range []string{"enter", "esc", "n", "q"} {
		m = press(t, m, cancelKey)
		if m.mode != modeList || called != 0 {
			t.Fatalf("cancel key %q must close modal without executing (mode=%v called=%d)", cancelKey, m.mode, called)
		}
		m = press(t, m, "a")
		if m.mode != modeConfirm {
			t.Fatalf("expected modeConfirm again on 'a'")
		}
	}

	// Only 'y' executes.
	m = press(t, m, "y")
	if m.mode != modeList || called != 1 || !gotOverride {
		t.Fatalf("pressing 'y' should execute OverrideBlocked once with override=true (mode=%v called=%d override=%v)", m.mode, called, gotOverride)
	}
}

func TestPhase2_ConfirmModal_RunningStopAndDangerousModeAndRejectAndPendingQuit(t *testing.T) {
	gh, _, m := newFixture(t)
	m.width = 100
	m.height = 28

	// 1. Running 'd' requires Tier 2 confirmation.
	if err := m.opts.Store.Upsert(state.Workflow{Issue: 70, Status: state.StatusInProgress, Agent: "agy", Branch: "issue/70-x"}); err != nil {
		t.Fatal(err)
	}
	stopped := 0
	m.opts.Stop = func(_ context.Context, _ int) (string, error) {
		stopped++
		return "Stopped #70", nil
	}
	m = press(t, m, "R")
	m.cursor = m.rowIndex(KindRunning, 70)
	m = press(t, m, "d")
	if m.mode != modeConfirm || m.confirm.tier != confirmTierModerate || stopped != 0 {
		t.Fatalf("running 'd' must open Tier 2 confirm modal before Stop (mode=%v tier=%d stopped=%d)", m.mode, m.confirm.tier, stopped)
	}
	m = press(t, m, "enter")
	if m.mode != modeList || stopped != 0 {
		t.Fatalf("Enter on confirm modal must cancel (default N)")
	}
	m = press(t, m, "d", "y")
	if stopped != 1 {
		t.Fatalf("pressing 'y' must execute Stop, got %d", stopped)
	}

	// 2. 'm' into dangerous requires Tier 2 confirmation; other transitions are immediate.
	if m.AgentMode() != "batch" {
		t.Fatalf("expected initial batch mode, got %q", m.AgentMode())
	}
	m = press(t, m, "m")
	if m.mode != modeConfirm || m.AgentMode() != "batch" {
		t.Fatalf("batch -> dangerous must open confirm modal without switching yet (mode=%v agentMode=%q)", m.mode, m.AgentMode())
	}
	m = press(t, m, "n")
	if m.AgentMode() != "batch" {
		t.Fatalf("'n' must cancel dangerous mode switch, got %q", m.AgentMode())
	}
	m = press(t, m, "m", "y")
	if m.AgentMode() != "dangerous" {
		t.Fatalf("'y' must switch to dangerous mode, got %q", m.AgentMode())
	}
	// dangerous -> interactive is immediate (no modal)
	m = press(t, m, "m")
	if m.mode != modeList || m.AgentMode() != "interactive" {
		t.Fatalf("dangerous -> interactive must be immediate, got mode=%v agentMode=%q", m.mode, m.AgentMode())
	}
	// interactive -> batch is immediate (no modal)
	m = press(t, m, "m")
	if m.mode != modeList || m.AgentMode() != "batch" {
		t.Fatalf("interactive -> batch must be immediate, got mode=%v agentMode=%q", m.mode, m.AgentMode())
	}

	// 3. 'x' (reject/close) goes through confirm modal even with empty reason.
	m.cursor = m.rowIndex(KindNeedsReview, 7)
	m = press(t, m, "x", "enter")
	if m.mode != modeConfirm || len(gh.Closed) != 0 {
		t.Fatalf("'x' then Enter must open confirm modal before closing (mode=%v closed=%v)", m.mode, gh.Closed)
	}
	m = press(t, m, "esc")
	if len(gh.Closed) != 0 {
		t.Fatalf("Esc on reject confirm modal must not close issue")
	}
	m = press(t, m, "x", "text:won't fix", "enter", "y")
	if len(gh.Closed) != 1 || gh.Closed[0] != 7 {
		t.Fatalf("'y' on reject confirm modal must close #7, got %v", gh.Closed)
	}

	// 4. 'q' while pendingOps non-empty opens Tier 2 confirm modal.
	m.pendingOps[9] = true
	msgQ, _ := ParseKey("q")
	next, cmd := m.Update(msgQ)
	m = next.(Model)
	if m.mode != modeConfirm || cmd != nil {
		t.Fatalf("q with pendingOps must open confirm modal without quitting (mode=%v cmd=%v)", m.mode, cmd)
	}
	m = press(t, m, "n")
	if m.mode != modeList {
		t.Fatalf("n must cancel quit confirm")
	}
	next, _ = m.Update(msgQ)
	m = next.(Model)
	msgY, _ := ParseKey("y")
	_, cmd = m.Update(msgY)
	if cmd == nil {
		t.Fatal("y on quit confirm must return tea.Quit")
	}
	if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
		t.Fatalf("y on quit confirm returned %T, want tea.QuitMsg", cmd())
	}
}

func TestPhase2_ConflictBanner_OnRemoteUpdatedAtChange(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 130
	m.height = 30
	t1 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	m.detail = ports.Issue{Number: 7, Title: "spec", Body: "same body", State: "OPEN", UpdatedAt: t1}
	m.cursor = m.rowIndex(KindNeedsReview, 7)
	m.pendingOps[7] = true

	next, _ := m.Update(approvalCheckMsg{
		number: 7,
		issue:  ports.Issue{Number: 7, Title: "spec", Body: "same body", State: "OPEN", UpdatedAt: t2},
	})
	m = next.(Model)

	if m.pendingOps[7] {
		t.Errorf("pendingOps[7] should be cleared on conflict")
	}
	if m.conflictIssue != 7 {
		t.Fatalf("expected conflictIssue=7, got %d", m.conflictIssue)
	}
	lines, _ := m.previewContent(40)
	ov := strings.Join(lines, "\n")
	if !strings.Contains(ov, "Conflict:") || !strings.Contains(ov, "[R]") {
		t.Errorf("inspector Overview must show Conflict banner with [R] reload hint:\n%s", ov)
	}
	if !strings.Contains(m.View(), "Conflict:") {
		t.Errorf("rendered View must show Conflict banner:\n%s", m.View())
	}
}

func TestPhase2_FooterShowsOverrideForBlockedAndStopForRunning(t *testing.T) {
	mBlocked := Model{
		sections: []Section{{Kind: KindBlocked, Items: []Item{{Number: 9, Kind: KindBlocked}}}},
		width:    120,
		cursor:   1,
	}
	if got := mBlocked.footer(); !strings.Contains(got, "[a] Override") {
		t.Errorf("blocked footer missing [a] Override: %q", got)
	}

	mRunning := Model{
		sections: []Section{{Kind: KindRunning, Items: []Item{{Number: 70, Kind: KindRunning}}}},
		width:    120,
		cursor:   1,
	}
	if got := mRunning.footer(); !strings.Contains(got, "[d] Stop") {
		t.Errorf("running footer missing [d] Stop: %q", got)
	}
}
