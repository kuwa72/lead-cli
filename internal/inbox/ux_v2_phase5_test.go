package inbox

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

func newPhase5MergedFixture(t *testing.T, merged []ports.MergedIssue, nowFn func() time.Time) (*testutil.FakeGhClient, *SeenStore, Model) {
	t.Helper()
	gh := &testutil.FakeGhClient{
		Labeled: map[string][]ports.IssueSummary{
			LabelNeedsReview: {{Number: 7, Title: "spec: review item"}},
			LabelBlocked:     {},
		},
		Merged: merged,
	}
	store := &state.Store{Path: filepath.Join(t.TempDir(), "workflows.json")}
	seen := &SeenStore{Path: filepath.Join(t.TempDir(), "inbox-seen.json")}
	if err := seen.MarkHelpShown(); err != nil {
		t.Fatal(err)
	}
	m := New(Options{
		Gh:           gh,
		Store:        store,
		Seen:         seen,
		Shell:        &fakeShell{},
		Editor:       "fake-editor",
		AgentsPath:   filepath.Join(t.TempDir(), "AGENTS.md"),
		Repo:         "kuwa72/lead-cli",
		Now:          nowFn,
		PreviewDelay: 0,
		Headless:     true,
	})
	m.width = 100
	m.height = 30
	m = drive(t, m, nil, m.Init())
	return gh, seen, m
}

func runPaletteCommand(t *testing.T, m Model, query, wantID string) (Model, bool) {
	t.Helper()
	m = press(t, m, ":")
	if m.mode != modePalette {
		t.Fatalf("expected modePalette after ':', got %v", m.mode)
	}
	if query != "" {
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(query)})
		m = next.(Model)
	}
	items := m.paletteActions(string(m.paletteQuery))
	foundIdx := -1
	for i, it := range items {
		if it.ID == wantID {
			foundIdx = i
			break
		}
	}
	if foundIdx < 0 {
		m = press(t, m, "esc")
		return m, false
	}
	for i := 0; i < foundIdx; i++ {
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
		m = next.(Model)
	}
	m = press(t, m, "enter")
	return m, true
}

func TestPhase5_MarkSeen_UndoToastAndRestore(t *testing.T) {
	cur := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	merged := []ports.MergedIssue{
		{Number: 42, Title: "feat: phase 5 alpha", MergedAt: cur.Add(-5 * time.Minute)},
	}
	_, seen, m := newPhase5MergedFixture(t, merged, func() time.Time { return cur })

	// Before any mark-as-read, :undo must not be runnable.
	if _, ok := runPaletteCommand(t, m, "undo", "issue.undo_seen"); ok {
		t.Fatalf(":undo must not be available before any mark-as-read")
	}

	m.expanded = true
	m.cursor = m.rowIndex(KindMerged, 42)
	m = press(t, m, "c")

	st, err := seen.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !st.IsConfirmed(42) {
		t.Fatalf("expected #42 confirmed in seen.json, got %v", st.Confirmed)
	}
	v := m.View()
	if !strings.Contains(v, "Confirmed #42 as read") || !strings.Contains(v, ":undo") {
		t.Errorf("expected Undo toast with :undo hint after 'c', got:\n%s", v)
	}
	if !strings.Contains(v, "Merged (0)") {
		t.Errorf("expected Merged (0) after 'c', got:\n%s", v)
	}

	// Undo within 5 seconds restores #42.
	cur = cur.Add(4 * time.Second)
	var ran bool
	m, ran = runPaletteCommand(t, m, "undo", "issue.undo_seen")
	if !ran {
		t.Fatalf("expected :undo command to be runnable within 5s window")
	}
	st, err = seen.Load()
	if err != nil {
		t.Fatalf("Load after undo: %v", err)
	}
	if st.IsConfirmed(42) {
		t.Errorf("expected #42 unconfirmed after :undo, got %v", st.Confirmed)
	}
	v = m.View()
	if !strings.Contains(v, "Merged (1)") {
		t.Errorf("expected Merged (1) after :undo, got:\n%s", v)
	}

	// After undo is consumed, :undo is no longer available.
	if _, ok := runPaletteCommand(t, m, "undo", "issue.undo_seen"); ok {
		t.Errorf(":undo should not remain runnable after already undoing")
	}

	// Expiry check: mark again, advance clock beyond 5s -> :undo unavailable.
	m.expanded = true
	m.cursor = m.rowIndex(KindMerged, 42)
	m = press(t, m, "c")
	cur = cur.Add(6 * time.Second)
	if _, ok := runPaletteCommand(t, m, "undo", "issue.undo_seen"); ok {
		t.Errorf(":undo must expire after 5 seconds")
	}
	st, _ = seen.Load()
	if !st.IsConfirmed(42) {
		t.Errorf("expired :undo must not restore #42, got %v", st.Confirmed)
	}
}

func TestPhase5_BulkMarkMergedSeen_Tier2ConfirmAndUndo(t *testing.T) {
	cur := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	merged := []ports.MergedIssue{
		{Number: 42, Title: "feat: merged alpha", MergedAt: cur.Add(-5 * time.Minute)},
		{Number: 43, Title: "feat: merged beta", MergedAt: cur.Add(-3 * time.Minute)},
	}
	_, seen, m := newPhase5MergedFixture(t, merged, func() time.Time { return cur })

	// Pressing C opens Tier 2 confirmation modal with count and default N.
	m = press(t, m, "C")
	if m.mode != modeConfirm {
		t.Fatalf("expected modeConfirm after 'C', got %v", m.mode)
	}
	if m.confirm.tier != confirmTierModerate {
		t.Errorf("expected Tier 2 confirmTierModerate, got %v", m.confirm.tier)
	}
	confirmView := m.View()
	if !strings.Contains(confirmView, "2") || !strings.Contains(confirmView, "[N]") {
		t.Errorf("confirm modal must show count (2) and default [N], got:\n%s", confirmView)
	}

	// Enter (default N), n, and esc must all cancel without modifying seen.json.
	for _, cancelKey := range []string{"enter", "n", "esc"} {
		m = press(t, m, cancelKey)
		if m.mode != modeList {
			t.Fatalf("%q should close modeConfirm, got %v", cancelKey, m.mode)
		}
		st, _ := seen.Load()
		if len(st.Confirmed) != 0 {
			t.Fatalf("%q must not confirm any merged issues, got %v", cancelKey, st.Confirmed)
		}
		m = press(t, m, "C")
	}

	// Confirming with 'y' marks all visible unread merged issues as read.
	m = press(t, m, "y")
	st, err := seen.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !st.IsConfirmed(42) || !st.IsConfirmed(43) {
		t.Fatalf("expected #42 and #43 confirmed after 'C' + 'y', got %v", st.Confirmed)
	}
	v := m.View()
	if !strings.Contains(v, "Merged (0)") {
		t.Errorf("expected Merged (0) after bulk mark, got:\n%s", v)
	}
	if !strings.Contains(v, ":undo") {
		t.Errorf("expected Undo toast with :undo after bulk mark, got:\n%s", v)
	}

	// :undo restores both #42 and #43.
	var ran bool
	m, ran = runPaletteCommand(t, m, "undo", "issue.undo_seen")
	if !ran {
		t.Fatalf("expected :undo runnable after bulk mark")
	}
	st, _ = seen.Load()
	if st.IsConfirmed(42) || st.IsConfirmed(43) {
		t.Errorf("expected #42 and #43 restored after :undo, got %v", st.Confirmed)
	}
	if !strings.Contains(m.View(), "Merged (2)") {
		t.Errorf("expected Merged (2) after :undo, got:\n%s", m.View())
	}

	// With filter matching only "alpha" (#42), C only confirms #42.
	m = press(t, m, "/")
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("alpha")})
	m = next.(Model)
	m = press(t, m, "enter")
	m = press(t, m, "C")
	if m.mode != modeConfirm {
		t.Fatalf("expected modeConfirm with filtered merged item, got %v", m.mode)
	}
	if !strings.Contains(m.View(), "1") {
		t.Errorf("expected confirm modal count 1 under filter, got:\n%s", m.View())
	}
	m = press(t, m, "y")
	st, _ = seen.Load()
	if !st.IsConfirmed(42) || st.IsConfirmed(43) {
		t.Errorf("expected only #42 confirmed under filter, got %v", st.Confirmed)
	}

	// Clear filter, mark remaining #43; now 0 unread merged -> C must NOT open modal.
	m = press(t, m, "esc")
	m = press(t, m, "C", "y")
	m = press(t, m, "C")
	if m.mode == modeConfirm {
		t.Fatalf("C with 0 unread merged issues must not open modeConfirm")
	}
	if !strings.Contains(strings.ToLower(m.status), "no unread") {
		t.Errorf("expected toast notifying no unread merged issues, got %q", m.status)
	}
}

func TestPhase5_InputWrap_Japanese90Cells_BoundsAndCaret(t *testing.T) {
	// 45 full-width Japanese characters = 90 display cells.
	jp90 := strings.Repeat("あいうえお", 9)
	// 100 full-width Japanese characters = 200 display cells (> 3 lines on 60x24 & 80x24).
	jp200 := strings.Repeat("かきくけこさしすせそ", 10)

	cases := []struct {
		name  string
		w, h  int
		mode  Mode
		prof  termenv.Profile
		input string
	}{
		{"60x24 dark jp90", 60, 24, ModeDark, termenv.TrueColor, jp90},
		{"80x24 dark jp90", 80, 24, ModeDark, termenv.TrueColor, jp90},
		{"60x24 plain jp90", 60, 24, ModePlain, termenv.Ascii, jp90},
		{"80x24 plain jp90", 80, 24, ModePlain, termenv.Ascii, jp90},
		{"60x24 dark jp200", 60, 24, ModeDark, termenv.TrueColor, jp200},
		{"80x24 dark jp200", 80, 24, ModeDark, termenv.TrueColor, jp200},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, m := newPhase5MergedFixture(t, nil, time.Now)
			m.theme = NewTheme(tc.mode, tc.prof, nil)
			m.width = tc.w
			m.height = tc.h
			m = press(t, m, "s")
			next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tc.input)})
			m = next.(Model)

			lines, caretLine, _ := m.inputLayout(tc.w)
			if len(lines) < 2 || len(lines) > 3 {
				t.Fatalf("inputLayout returned %d lines, want between 2 and 3", len(lines))
			}
			if caretLine < 0 || caretLine >= len(lines) {
				t.Fatalf("caretLine=%d out of visible window [0,%d)", caretLine, len(lines))
			}

			view := m.View()
			renderedLines := strings.Split(strings.TrimSuffix(view, "\n"), "\n")
			if len(renderedLines) > tc.h {
				t.Errorf("vertical overflow: got %d lines, want <= %d\n%s", len(renderedLines), tc.h, view)
			}
			for i, l := range renderedLines {
				lw := lipgloss.Width(l)
				if lw > tc.w {
					t.Errorf("horizontal overflow at line %d: width %d > %d: %q", i, lw, tc.w, l)
				}
			}

			row, col, live := m.caret.pos()
			if !live {
				t.Fatal("caret must be live in modeInput")
			}
			if row < 1 || row > tc.h || col < 1 || col > tc.w {
				t.Errorf("caret out of bounds at end: (row=%d, col=%d), bounds=1..%d x 1..%d", row, col, tc.h, tc.w)
			}

			// Move caret to start (ctrl+a) and verify window slides and caret stays in bounds.
			next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
			m = next.(Model)
			_ = m.View()
			row, col, live = m.caret.pos()
			if !live || row < 1 || row > tc.h || col < 1 || col > tc.w {
				t.Errorf("caret out of bounds after ctrl+a: (row=%d, col=%d, live=%v)", row, col, live)
			}

			// Move caret to end (ctrl+e) and verify caret returns in bounds.
			next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlE})
			m = next.(Model)
			_ = m.View()
			row, col, live = m.caret.pos()
			if !live || row < 1 || row > tc.h || col < 1 || col > tc.w {
				t.Errorf("caret out of bounds after ctrl+e: (row=%d, col=%d, live=%v)", row, col, live)
			}
		})
	}
}

func TestPhase5_Mouse_WheelAndClickConsistency(t *testing.T) {
	// 1. modeLog: MouseWheelUp scrolls toward older entries (offset decreases, follow pauses),
	//    MouseWheelDown scrolls toward newer entries (offset increases).
	_, _, m := newPhase5MergedFixture(t, nil, time.Now)
	m.width = 100
	m.height = 24
	for i := 1; i <= 40; i++ {
		m.addLog(fmt.Sprintf("entry-%02d", i))
	}
	m = press(t, m, "L")
	if m.mode != modeLog {
		t.Fatalf("expected modeLog, got %v", m.mode)
	}
	startOff := m.logOffset
	next, _ := m.Update(tea.MouseMsg{Type: tea.MouseWheelUp})
	m = next.(Model)
	if m.logFollow {
		t.Fatalf("MouseWheelUp in modeLog must pause follow")
	}
	if m.logOffset >= startOff {
		t.Fatalf("MouseWheelUp must decrease logOffset (was %d, now %d)", startOff, m.logOffset)
	}
	afterUp := m.logOffset
	next, _ = m.Update(tea.MouseMsg{Type: tea.MouseWheelDown})
	m = next.(Model)
	if m.logOffset <= afterUp {
		t.Fatalf("MouseWheelDown must increase logOffset (was %d, now %d)", afterUp, m.logOffset)
	}

	// 2. modeHelp: MouseWheelDown increases helpOffset, MouseWheelUp decreases helpOffset.
	m = press(t, m, "esc", "?")
	if m.mode != modeHelp {
		t.Fatalf("expected modeHelp, got %v", m.mode)
	}
	next, _ = m.Update(tea.MouseMsg{Type: tea.MouseWheelDown})
	m = next.(Model)
	if m.helpOffset <= 0 {
		t.Fatalf("MouseWheelDown in modeHelp must increase helpOffset, got %d", m.helpOffset)
	}
	afterHelpDown := m.helpOffset
	next, _ = m.Update(tea.MouseMsg{Type: tea.MouseWheelUp})
	m = next.(Model)
	if m.helpOffset >= afterHelpDown {
		t.Fatalf("MouseWheelUp in modeHelp must decrease helpOffset (was %d, now %d)", afterHelpDown, m.helpOffset)
	}

	// 3. modeList (split 120x40): right click switches to inspectorFocus; left click selects row and returns focus.
	gh := &testutil.FakeGhClient{
		Labeled: map[string][]ports.IssueSummary{
			LabelNeedsReview: {
				{Number: 10, Title: "first review"},
				{Number: 11, Title: "second review"},
				{Number: 12, Title: "third review"},
			},
			LabelBlocked: {},
		},
	}
	store := &state.Store{Path: filepath.Join(t.TempDir(), "workflows.json")}
	lm := New(Options{Gh: gh, Store: store, Repo: "kuwa72/lead-cli", PreviewDelay: 0, Headless: true})
	lm.width = 120
	lm.height = 40
	lm = drive(t, lm, nil, lm.Init())
	if !lm.isSplit() {
		t.Fatalf("expected split layout at 120x40")
	}
	leftW, _ := lm.splitWidths(lm.screenWidth())

	// Click right pane -> inspectorFocus = true.
	next, _ = lm.Update(tea.MouseMsg{X: leftW + 5, Y: 5, Type: tea.MouseLeft})
	lm = next.(Model)
	if !lm.inspectorFocus {
		t.Fatalf("clicking right pane must set inspectorFocus=true")
	}

	// Click the row for #12 in the left pane -> inspectorFocus = false and cursor selects #12.
	wantRow := lm.rowIndex(KindNeedsReview, 12)
	bodyStartY := 2
	if lm.needsEnable {
		bodyStartY = 3
	}
	clickY := bodyStartY + (wantRow - lm.listTop)
	next, _ = lm.Update(tea.MouseMsg{X: 4, Y: clickY, Type: tea.MouseLeft})
	lm = next.(Model)
	if lm.inspectorFocus {
		t.Fatalf("clicking left pane must clear inspectorFocus")
	}
	if lm.cursor != wantRow {
		t.Fatalf("clicking left pane row %d selected cursor=%d, want %d", wantRow, lm.cursor, wantRow)
	}
}
