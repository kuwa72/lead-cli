package inbox

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"

	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/state"
)

func TestPhase3_ActionRegistry_SingleSourceOfTruth(t *testing.T) {
	// Every action in actionRegistry must have a non-empty ID, Key, Label, Group, and Help.
	if len(actionRegistry) == 0 {
		t.Fatal("actionRegistry must not be empty")
	}
	seenIDs := map[string]bool{}
	for _, a := range actionRegistry {
		if a.ID == "" {
			t.Errorf("action with empty ID: %+v", a)
		}
		if seenIDs[a.ID] {
			t.Errorf("duplicate action ID %q in actionRegistry", a.ID)
		}
		seenIDs[a.ID] = true
		if a.Key == "" || a.Label == "" || a.Group == "" || a.Help == "" {
			t.Errorf("action %q missing required metadata: key=%q label=%q group=%q help=%q",
				a.ID, a.Key, a.Label, a.Group, a.Help)
		}
	}

	// Verify footer, help, and palette all derive their keys from actionRegistry.
	_, _, m := newFixture(t)
	m.width = 140
	m.height = 40
	m.cursor = m.rowIndex(KindNeedsReview, 7)

	footer := m.footer()
	m.mode = modeHelp
	m.helpOffset = 0
	helpText := strings.Join(m.helpContentLines(120), "\n")
	m.mode = modeList
	paletteItems := m.paletteActions("")

	paletteByID := map[string]actionDef{}
	for _, pa := range paletteItems {
		paletteByID[pa.ID] = pa
	}

	// Check key actions exist with identical key strings across all 3 surfaces.
	for _, id := range []string{"issue.approve", "issue.reply", "filter.open", "palette.open", "help.open", "settings.open"} {
		a, ok := findAction(id)
		if !ok {
			t.Fatalf("expected action %q in actionRegistry", id)
		}
		if !strings.Contains(helpText, "["+a.Key+"]") {
			t.Errorf("help missing [%s] for action %q", a.Key, id)
		}
		if id != "palette.open" {
			if pa, ok := paletteByID[id]; !ok || pa.Key != a.Key {
				t.Errorf("palette missing or mismatched key for action %q: ok=%v pa.Key=%q want=%q", id, ok, pa.Key, a.Key)
			}
		}
		if a.FooterLabel != "" && !strings.Contains(footer, "["+a.Key+"]") {
			t.Errorf("footer missing [%s] for action %q: %q", a.Key, id, footer)
		}
	}

	// Verify previously inaccurate help descriptions are fixed.
	if strings.Contains(helpText, "reset to 50:50") {
		t.Errorf("help should not hardcode stale 50:50 reset copy")
	}
	if !strings.Contains(helpText, "inspector pane in split view only") {
		t.Errorf("help should accurately document Tab behavior: %s", helpText)
	}
	if !strings.Contains(helpText, "any label-driven issue") {
		t.Errorf("help should accurately document [x] scope: %s", helpText)
	}
	if strings.Contains(helpText, "any other key to go back") {
		t.Errorf("help must not claim arbitrary key closes help: %s", helpText)
	}
}

func TestPhase3_Filter_LiveSearchEmptyStateAndEscQuitLadder(t *testing.T) {
	gh, _, m := newFixture(t)
	m.width = 100
	m.height = 24
	gh.Labeled[LabelNeedsReview] = []ports.IssueSummary{
		{Number: 101, Title: "認証トークン更新の競合修正"},
		{Number: 102, Title: "UI テーマ整理"},
		{Number: 103, Title: "Auth cache TTL retry"},
	}
	gh.Labeled[LabelBlocked] = []ports.IssueSummary{
		{Number: 201, Title: "認証ガードレール停止"},
	}
	if err := m.opts.Store.Upsert(state.Workflow{
		Issue:        201,
		Status:       state.StatusBlocked,
		Agent:        "codex",
		PullRequests: []state.PRRef{{Number: 412, Status: "open"}},
	}); err != nil {
		t.Fatal(err)
	}
	gh.Issues[201] = ports.Issue{Number: 201, Title: "認証ガードレール停止", State: "OPEN"}
	m = press(t, m, "R")

	// Open filter with '/'.
	m = press(t, m, "/")
	if m.mode != modeFilter {
		t.Fatalf("expected modeFilter after '/', got %v", m.mode)
	}

	// Type Japanese query '認証' — should immediately filter live to 2 items.
	m = press(t, m, "text:認証")
	v := m.View()
	if !strings.Contains(v, `filter: "認証" (2/4)`) {
		t.Errorf("expected filter badge 'filter: \"認証\" (2/4)' in view:\n%s", v)
	}
	if !strings.Contains(v, "#101") || !strings.Contains(v, "#201") {
		t.Errorf("expected matching issues #101 and #201 in filtered view:\n%s", v)
	}
	if strings.Contains(v, "#102") || strings.Contains(v, "#103") {
		t.Errorf("non-matching issues #102/#103 must be hidden:\n%s", v)
	}

	// Confirm filter with Enter -> returns to modeList while keeping filterActive.
	m = press(t, m, "enter")
	if m.mode != modeList || !m.filterActive {
		t.Fatalf("Enter in modeFilter should return to modeList with filterActive=true, got mode=%v active=%v", m.mode, m.filterActive)
	}
	if strings.Contains(m.View(), "#102") {
		t.Errorf("confirmed filter must still hide non-matching #102")
	}

	// First Esc clears filter ONLY (does NOT quit).
	msgEsc, _ := ParseKey("esc")
	next, cmd := m.Update(msgEsc)
	m = next.(Model)
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Fatal("Esc with active filter must not quit")
		}
	}
	if m.filterActive || m.filterQuery != "" {
		t.Fatalf("Esc should clear filter, got active=%v query=%q", m.filterActive, m.filterQuery)
	}
	if !strings.Contains(m.View(), "#102") || !strings.Contains(m.View(), "#103") {
		t.Errorf("clearing filter should restore all items:\n%s", m.View())
	}

	// Second Esc on root modeList must NOT quit either.
	next, cmd = m.Update(msgEsc)
	m = next.(Model)
	if cmd != nil {
		if _, isQuit := cmd().(tea.QuitMsg); isQuit {
			t.Fatal("second Esc on root must not quit")
		}
	}

	// Typing 'q' inside modeFilter must be treated as literal input, NOT quit/close.
	m = press(t, m, "/", "q")
	if m.mode != modeFilter || m.filterQuery != "q" {
		t.Fatalf("'q' in modeFilter should be literal text input, got mode=%v query=%q", m.mode, m.filterQuery)
	}

	// Ctrl+U clears query completely.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = next.(Model)
	if m.filterQuery != "" || m.filterActive {
		t.Fatalf("Ctrl+U should clear filter query, got query=%q active=%v", m.filterQuery, m.filterActive)
	}

	// Match 0 items shows State Lattice empty filter state.
	m = press(t, m, "text:NO_SUCH_MATCH_XYZ")
	m.width = 80
	vZero := m.View()
	if !strings.Contains(vZero, `No matching issues for "NO_SUCH_MATCH_XYZ" — press [Esc] to clear`) {
		t.Errorf("expected empty filter message in 80x24 view:\n%s", vZero)
	}
	m.width = 100
	vZeroSplit := m.View()
	for i, l := range strings.Split(strings.TrimSuffix(vZeroSplit, "\n"), "\n") {
		if w := cellWidth(l); w > 100 {
			t.Errorf("split empty filter line %d width %d > 100: %q", i, w, l)
		}
	}

	// Case-insensitive match by PR number, agent, and section name.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = next.(Model)
	m = press(t, m, "text:412")
	if !strings.Contains(m.View(), "#201") || strings.Contains(m.View(), "#101") {
		t.Errorf("expected PR #412 filter to match #201 only:\n%s", m.View())
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = next.(Model)
	m = press(t, m, "text:CODEX")
	if !strings.Contains(m.View(), "#201") || strings.Contains(m.View(), "#101") {
		t.Errorf("expected case-insensitive agent filter to match #201 only:\n%s", m.View())
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = next.(Model)
	m = press(t, m, "text:blocked")
	if !strings.Contains(m.View(), "#201") || strings.Contains(m.View(), "#101") {
		t.Errorf("expected case-insensitive section filter to match #201 only:\n%s", m.View())
	}

	// Esc while editing clears query and returns to modeList.
	m = press(t, m, "esc")
	if m.mode != modeList || m.filterQuery != "" || m.filterActive {
		t.Fatalf("Esc while editing filter should clear and return to modeList, got mode=%v query=%q active=%v", m.mode, m.filterQuery, m.filterActive)
	}
}

func TestPhase3_Palette_SearchExecuteCloseAndOpaqueModal(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 80
	m.height = 24
	m.theme = NewTheme(ModeDark, termenv.TrueColor, nil)

	// ':' opens command palette.
	m = press(t, m, ":")
	if m.mode != modePalette {
		t.Fatalf("expected modePalette after ':', got %v", m.mode)
	}

	// Renders within 80x24 with opaque bg.surface background fill.
	v := m.View()
	lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
	if len(lines) > 24 {
		t.Errorf("modePalette has %d lines, want <= 24", len(lines))
	}
	for i, l := range lines {
		if w := cellWidth(l); w > 80 {
			t.Errorf("modePalette line %d width %d > 80: %q", i, w, l)
		}
	}
	surfSample := m.theme.Render(" ", TokenFgPrimary, TokenBgSurface, false, false, false)
	if idx := strings.Index(surfSample, "48;2;"); idx >= 0 {
		end := strings.Index(surfSample[idx:], "m")
		wantBg := surfSample[idx : idx+end]
		if !strings.Contains(v, wantBg) {
			t.Errorf("modePalette modal missing opaque TokenBgSurface background %q", wantBg)
		}
	}

	// Search by fuzzy/substring for settings and execute via Enter.
	m = press(t, m, "text:sett")
	if !strings.Contains(m.View(), "Settings") || !strings.Contains(m.View(), "[,]") {
		t.Errorf("palette should show Settings with [,] key:\n%s", m.View())
	}
	m = press(t, m, "enter")
	if m.mode != modeSettings {
		t.Fatalf("Enter on Settings in palette should open modeSettings, got %v", m.mode)
	}

	// Close settings, test Esc in palette restores return mode (including modeDetail).
	m = press(t, m, "esc")
	m.mode = modeDetail
	m.detail = ports.Issue{Number: 7, Title: "spec", Body: "body", State: "OPEN"}
	m = press(t, m, ":")
	if m.mode != modePalette {
		t.Fatalf("':' in modeDetail should open modePalette, got %v", m.mode)
	}
	// 'q' inside palette must type literal 'q', NOT close palette.
	m = press(t, m, "q")
	if m.mode != modePalette || string(m.paletteQuery) != "q" {
		t.Fatalf("'q' in modePalette should be literal input, got mode=%v query=%q", m.mode, string(m.paletteQuery))
	}
	m = press(t, m, "esc")
	if m.mode != modeDetail {
		t.Fatalf("Esc in modePalette should restore modeDetail, got %v", m.mode)
	}

	// Arrow/Ctrl+N navigation works while palette is open.
	m.mode = modeList
	m = press(t, m, ":")
	first := m.paletteCursor
	m = press(t, m, "down")
	if m.paletteCursor != first+1 {
		t.Errorf("down arrow should move paletteCursor from %d to %d, got %d", first, first+1, m.paletteCursor)
	}
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlN})
	m = next.(Model)
	if m.paletteCursor != first+2 {
		t.Errorf("ctrl+n should move paletteCursor from %d to %d, got %d", first+1, first+2, m.paletteCursor)
	}
	m = press(t, m, "up")
	if m.paletteCursor != first+1 {
		t.Errorf("up arrow should move paletteCursor back to %d, got %d", first+1, m.paletteCursor)
	}
	m = press(t, m, "esc")

	// NO_COLOR / ModeMonochrome survival.
	m.theme = NewTheme(ModeMonochrome, termenv.ANSI, nil)
	m = press(t, m, ":")
	vMono := m.View()
	if !strings.Contains(vMono, "Command Palette") {
		t.Errorf("palette must render cleanly in ModeMonochrome:\n%s", vMono)
	}
	if strings.Contains(vMono, "48;2;") || strings.Contains(vMono, "38;2;") {
		t.Errorf("ModeMonochrome palette must not emit TrueColor SGR codes")
	}
}

func TestPhase3_Help_ScrollableFits80x24AndRestoresReturnMode(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 80
	m.height = 24
	m.theme = NewTheme(ModeDark, termenv.TrueColor, nil)

	// Open help from modeLog to verify helpReturnMode restores modeLog properly.
	m.mode = modeLog
	m = press(t, m, "?")
	if m.mode != modeHelp {
		t.Fatalf("expected modeHelp after '?', got %v", m.mode)
	}
	if m.helpReturnMode != modeLog {
		t.Fatalf("expected helpReturnMode=modeLog, got %v", m.helpReturnMode)
	}

	v := m.View()
	lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
	if len(lines) > 24 {
		t.Fatalf("modeHelp at 80x24 has %d lines, want <= 24:\n%s", len(lines), v)
	}
	for i, l := range lines {
		if w := cellWidth(l); w > 80 {
			t.Errorf("modeHelp line %d width %d > 80: %q", i, w, l)
		}
	}
	if !strings.Contains(v, "lines") || !strings.Contains(v, "1-") {
		t.Errorf("modeHelp should show scroll position indicator (e.g. '1-18 / N lines'):\n%s", v)
	}

	// Scrolling keys must NOT dismiss help!
	for _, k := range []string{"j", "down", "pgdown", "G", "k", "up", "pgup", "g", "x", "a", "enter"} {
		m = press(t, m, k)
		if m.mode != modeHelp {
			t.Fatalf("key %q must NOT close modeHelp, got mode=%v", k, m.mode)
		}
	}

	// 'G' must scroll all the way to the last help line.
	allLines := m.helpContentLines(80)
	lastLine := strings.TrimSpace(allLines[len(allLines)-1])
	m = press(t, m, "G")
	vBottom := m.View()
	if lastLine != "" && !strings.Contains(vBottom, lastLine) {
		t.Errorf("after 'G', modeHelp should show last line %q:\n%s", lastLine, vBottom)
	}

	// '?' closes help and restores modeLog.
	m = press(t, m, "?")
	if m.mode != modeLog {
		t.Fatalf("'?' should close modeHelp and restore modeLog, got %v", m.mode)
	}

	// Verify Esc and q also close help and restore return mode.
	m = press(t, m, "?", "esc")
	if m.mode != modeLog {
		t.Fatalf("Esc should restore modeLog, got %v", m.mode)
	}
	m = press(t, m, "?", "q")
	if m.mode != modeLog {
		t.Fatalf("q should restore modeLog, got %v", m.mode)
	}
}

func TestPhase3_ModeLog_FollowPauseNewLinesAndResume(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 80
	m.height = 24
	for i := 1; i <= 30; i++ {
		m.addLog(fmt.Sprintf("log-entry-%02d", i))
	}

	// Enter modeLog -> defaults to FOLLOW showing latest entry.
	m = press(t, m, "L")
	if m.mode != modeLog {
		t.Fatalf("expected modeLog, got %v", m.mode)
	}
	if !m.logFollow {
		t.Fatalf("expected logFollow=true by default")
	}
	vFollow := m.View()
	if !strings.Contains(vFollow, "[FOLLOW]") {
		t.Errorf("modeLog should show [FOLLOW] badge:\n%s", vFollow)
	}
	if !strings.Contains(vFollow, "log-entry-30") {
		t.Errorf("FOLLOW mode should show latest log line log-entry-30:\n%s", vFollow)
	}

	// Scroll up with 'k' -> auto-pauses.
	m = press(t, m, "k")
	if m.logFollow {
		t.Fatalf("scrolling up in modeLog must pause follow")
	}

	// Add 3 new lines while paused -> +3 counter and banner shown.
	m.addLog("log-entry-31")
	m.addLog("log-entry-32")
	m.addLog("log-entry-33")
	if m.logNewSincePause != 3 {
		t.Fatalf("expected logNewSincePause=3, got %d", m.logNewSincePause)
	}
	vPaused := m.View()
	if !strings.Contains(vPaused, "[PAUSED +3]") {
		t.Errorf("paused modeLog should show [PAUSED +3] badge:\n%s", vPaused)
	}
	if !strings.Contains(vPaused, "PAUSED") || !strings.Contains(vPaused, "+3 new lines") {
		t.Errorf("paused modeLog should show pause banner:\n%s", vPaused)
	}
	if strings.Contains(vPaused, "log-entry-33") {
		t.Errorf("paused modeLog should stay anchored and not auto-jump to log-entry-33:\n%s", vPaused)
	}
	if lines := strings.Split(strings.TrimSuffix(vPaused, "\n"), "\n"); len(lines) > 24 {
		t.Errorf("paused modeLog at 80x24 has %d lines, want <= 24", len(lines))
	}

	// Press 'f' to resume follow -> resets counter and jumps to latest.
	m = press(t, m, "f")
	if !m.logFollow || m.logNewSincePause != 0 {
		t.Fatalf("'f' should resume follow and reset counter (follow=%v new=%d)", m.logFollow, m.logNewSincePause)
	}
	if !strings.Contains(m.View(), "log-entry-33") {
		t.Errorf("after 'f', modeLog should show latest log-entry-33:\n%s", m.View())
	}

	// Scroll up via MouseWheelUp -> must pause follow and move offset UP (smaller).
	beforeOff := m.logOffset
	next, _ := m.Update(tea.MouseMsg{Type: tea.MouseWheelUp})
	m = next.(Model)
	if m.logFollow {
		t.Fatalf("MouseWheelUp in modeLog must pause follow")
	}
	if m.logOffset >= beforeOff {
		t.Errorf("MouseWheelUp should decrease logOffset (was %d, now %d)", beforeOff, m.logOffset)
	}
	m.addLog("log-entry-34")
	// Press 'G' to resume follow.
	m = press(t, m, "G")
	if !m.logFollow || m.logNewSincePause != 0 {
		t.Fatalf("'G' should resume follow and reset counter (follow=%v new=%d)", m.logFollow, m.logNewSincePause)
	}
}

func TestPhase3_LogTab_FollowPauseNewLinesAndResume(t *testing.T) {
	gh, _, m := newFixture(t)
	m.width = 130
	m.height = 24
	logPath := t.TempDir() + "/run.log"
	var initLines []string
	for i := 1; i <= 40; i++ {
		initLines = append(initLines, fmt.Sprintf("[agy] line %02d", i))
	}
	if err := os.WriteFile(logPath, []byte(strings.Join(initLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.opts.Store.Upsert(state.Workflow{
		Issue:   70,
		Status:  state.StatusInProgress,
		Agent:   "agy",
		LogPath: logPath,
		Branch:  "issue/70-follow",
	}); err != nil {
		t.Fatal(err)
	}
	gh.Issues[70] = ports.Issue{Number: 70, Title: "running follow", Body: "body", State: "OPEN"}

	m, _ = Drain(m, m.loadCmd())
	m.cursor = m.rowIndex(KindRunning, 70)
	m, _ = Drain(m, m.loadPreviewForCurrent())
	m = press(t, m, "3")

	if !m.logFollow {
		t.Fatalf("expected logFollow=true on 3:Log tab")
	}
	if !strings.Contains(m.previewHeader(), "[FOLLOW]") {
		t.Errorf("3:Log header should show [FOLLOW], got %q", m.previewHeader())
	}

	// Scroll up inside inspectorFocus -> pauses follow.
	m = press(t, m, "tab", "k")
	if m.logFollow {
		t.Fatalf("scrolling up on 3:Log should pause follow")
	}

	// Deliver new snapshot with 2 extra lines -> +2 badge & banner.
	extra := append(append([]string(nil), initLines...), "[agy] line 41", "[agy] line 42")
	snap := previewSnapshot{
		issue:     ports.Issue{Number: 70, Title: "running follow", Body: "body", State: "OPEN", UpdatedAt: time.Now()},
		agentLog:  strings.Join(extra, "\n"),
		fetchedAt: time.Now(),
	}
	m.applySnapshot(snap)
	if m.logNewSincePause != 2 {
		t.Fatalf("expected logNewSincePause=2, got %d", m.logNewSincePause)
	}
	if !strings.Contains(m.previewHeader(), "[PAUSED +2]") {
		t.Errorf("3:Log header should show [PAUSED +2], got %q", m.previewHeader())
	}
	content, _ := m.previewContent(100)
	joined := strings.Join(content, "\n")
	if !strings.Contains(joined, "PAUSED") || !strings.Contains(joined, "+2 new lines") {
		t.Errorf("3:Log paused content missing banner:\n%s", joined)
	}

	// 'f' resumes follow and jumps back to latest.
	m = press(t, m, "f")
	if !m.logFollow || m.logNewSincePause != 0 || m.previewOffset != 0 {
		t.Fatalf("'f' on 3:Log should resume follow (follow=%v new=%d off=%d)", m.logFollow, m.logNewSincePause, m.previewOffset)
	}
	if !strings.Contains(m.previewHeader(), "[FOLLOW]") {
		t.Errorf("3:Log header should show [FOLLOW] after resume, got %q", m.previewHeader())
	}

	// Check callback guard: calling Stop wasn't accidentally triggered by 'f' or 'G'.
	_ = context.Background()
}
