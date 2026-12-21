package inbox

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

func newSizedFixture(t *testing.T, w, h int) Model {
	t.Helper()
	_, _, m := newFixture(t)
	m.width = w
	m.height = h
	return m
}

func resizeWindow(t *testing.T, m Model, w, h int) Model {
	t.Helper()
	next, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return next.(Model)
}

func TestLayout_TooSmallNoticeAndKeyBlock(t *testing.T) {
	m := newSizedFixture(t, 59, 18)
	v := m.View()
	if !strings.Contains(v, "Terminal too small") || !strings.Contains(v, "60x18") || !strings.Contains(v, "[q] Quit") {
		t.Fatalf("expected size notice, got:\n%s", v)
	}
	if strings.Contains(v, "#7") {
		t.Errorf("too-small view should not render the inbox list, got:\n%s", v)
	}
	gh := m.opts.Gh.(*testutil.FakeGhClient)
	m = press(t, m, "a")
	if len(gh.AddedLabels) != 0 {
		t.Errorf("a should be blocked while too small")
	}
}

func TestLayout_HeightTooSmall(t *testing.T) {
	m := newSizedFixture(t, 120, 17)
	if !strings.Contains(m.View(), "Terminal too small") {
		t.Errorf("height 17 should show size notice")
	}
}

func TestLayout_WidthModes(t *testing.T) {
	tests := []struct {
		w     int
		split bool
	}{
		{80, false},
		{85, false},
		{86, true},
		{100, true},
		{119, true},
		{120, true},
		{200, true},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("w%d", tc.w), func(t *testing.T) {
			m := newSizedFixture(t, tc.w, 30)
			v := m.View()
			if tc.split && !strings.Contains(v, "│") {
				t.Errorf("width %d should split (want divider), got:\n%s", tc.w, v)
			}
			if !tc.split && strings.Contains(v, "│") {
				t.Errorf("width %d should be full-width list (no divider), got:\n%s", tc.w, v)
			}
			if !strings.Contains(v, "#7") || !strings.Contains(v, "#8") {
				t.Errorf("width %d should still list issues, got:\n%s", tc.w, v)
			}
		})
	}
}

func TestLayout_ResizePreservesSelection(t *testing.T) {
	gh, _, m := newFixture(t)
	gh.Issues[8] = ports.Issue{Number: 8, Title: "spec: second", Body: "second body", State: "OPEN"}
	m.width = 120
	m.height = 30
	m.cursor = m.rowIndex(KindNeedsReview, 8)
	m, _ = Drain(m, m.loadPreviewForCurrent())
	wantCursor := m.cursor
	// shrink to too-small then restore
	m = resizeWindow(t, m, 59, 17)
	m = resizeWindow(t, m, 120, 30)
	if m.cursor != wantCursor {
		t.Fatalf("cursor should be restored to #8 (%d), got %d", wantCursor, m.cursor)
	}
	found := false
	for _, line := range strings.Split(m.View(), "\n") {
		if strings.HasPrefix(line, "> ") && strings.Contains(line, "#8") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("selection marker should be on #8 after resize:\n%s", m.View())
	}
}

func TestLayout_SummaryLine(t *testing.T) {
	m := newSizedFixture(t, 120, 30)
	v := m.View()
	for _, want := range []string{"Needs review 2", "Blocked 1", "Merged 0", "Running 0"} {
		if !strings.Contains(v, want) {
			t.Errorf("summary missing %q:\n%s", want, v)
		}
	}
}

func TestLayout_ColumnHeaderAndBody(t *testing.T) {
	m := newSizedFixture(t, 200, 40)
	v := m.View()
	for _, want := range []string{"Issue", "Title", "Updated", "Agent", "Tries", "PR"} {
		if !strings.Contains(v, want) {
			t.Errorf("column header missing %q:\n%s", want, v)
		}
	}
	if !strings.Contains(v, "#7") || !strings.Contains(v, "#8") || !strings.Contains(v, "#9") {
		t.Errorf("issues should be rendered:\n%s", v)
	}
	if !strings.Contains(v, "claude") {
		t.Errorf("agent column should render claude for blocked issue:\n%s", v)
	}
}

func TestLayout_UpdatedColumn(t *testing.T) {
	m := newSizedFixture(t, 120, 30)
	now := m.opts.Now()
	m.sections[0].Items[0].UpdatedAt = now.Add(-3 * time.Minute)
	v := m.View()
	if !strings.Contains(v, "3m") {
		t.Errorf("Updated column should show 3m, got:\n%s", v)
	}
}

func TestLayout_BodyHeightRespectsTerminal(t *testing.T) {
	m := newSizedFixture(t, 120, 24)
	v := m.View()
	lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
	if len(lines) > 24 {
		t.Errorf("view has %d lines, want at most 24 for 24-high terminal:\n%s", len(lines), v)
	}
}

func TestLayout_MergedTruncationShowsPlus(t *testing.T) {
	var merged []ports.MergedIssue
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= MaxMergedItems+5; i++ {
		merged = append(merged, ports.MergedIssue{Number: i, Title: "done", MergedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	m := newSizedFixture(t, 120, 40)
	m.sections = Build(nil, nil, merged, &SeenState{LastSeenAt: now.Add(-100 * time.Hour)}, nil)
	m.cursor = 0
	m.scrollToCursor()
	v := m.View()
	if !strings.Contains(v, "20+") && !strings.Contains(v, "(20+)") {
		t.Errorf("truncated merged section should show 20+, got:\n%s", v)
	}
}

func TestLayout_StickySectionHeader(t *testing.T) {
	m := newSizedFixture(t, 120, 24)
	now := m.opts.Now()
	// fill review section past body height
	for i := range m.sections {
		if m.sections[i].Kind == KindNeedsReview {
			for n := 100; n < 120; n++ {
				m.sections[i].Items = append(m.sections[i].Items, Item{Number: n, Title: fmt.Sprintf("issue %d", n), Kind: KindNeedsReview, UpdatedAt: now.Add(-time.Duration(n) * time.Minute)})
			}
			break
		}
	}
	m.cursor = m.rowIndex(KindNeedsReview, 119)
	m.scrollToCursor()
	v := m.View()
	// The first body line should be a sticky copy of the review header.
	if !strings.Contains(v, "Needs review (22)") {
		t.Errorf("sticky section header should stay visible, got:\n%s", v)
	}
}

func TestLayout_SplitPreview(t *testing.T) {
	m := newSizedFixture(t, 120, 30)
	m.detail = ports.Issue{Number: 7, Title: "spec: add warning", Body: "warns on zero", State: "OPEN"}
	v := m.View()
	if !strings.Contains(v, "warns on zero") {
		t.Errorf("split preview should show selected issue body:\n%s", v)
	}
}

func TestLayout_NarrowSplitPreview(t *testing.T) {
	m := newSizedFixture(t, 100, 30)
	m.detail = ports.Issue{Number: 7, Title: "spec: add warning", Body: "warns on zero", State: "OPEN"}
	v := m.View()
	if !strings.Contains(v, "warns on zero") {
		t.Errorf("width 100 should render the preview pane:\n%s", v)
	}
}

func TestLayout_SplitPaneWidths(t *testing.T) {
	tests := []struct{ w, leftW, rightW int }{
		{86, 48, 37},
		{100, 54, 45},
		{120, 65, 54},
		{200, 103, 96},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("w%d", tc.w), func(t *testing.T) {
			leftW, rightW := splitPaneWidths(tc.w)
			if leftW != tc.leftW || rightW != tc.rightW {
				t.Errorf("splitPaneWidths(%d) = (%d, %d), want (%d, %d)", tc.w, leftW, rightW, tc.leftW, tc.rightW)
			}
		})
	}
}

func TestLayout_SplitPaneMinimums(t *testing.T) {
	for w := splitMinW; w <= 240; w++ {
		leftW, rightW := splitPaneWidths(w)
		if leftW < minListW {
			t.Fatalf("w=%d: list width %d below minimum %d", w, leftW, minListW)
		}
		if rightW-1 < minPreviewW {
			t.Fatalf("w=%d: preview content width %d below minimum %d", w, rightW-1, minPreviewW)
		}
		if leftW+1+rightW != w {
			t.Fatalf("w=%d: panes %d + border + %d do not fill the row", w, leftW, rightW)
		}
	}
}

func TestLayout_PreviewHeaderAndEmptyStateNeverOverflowRightPane(t *testing.T) {
	// 1. Check narrow split with scrolled preview header
	m := newSizedFixture(t, 86, 24)
	m.detail = ports.Issue{Number: 315, Title: "title", Body: strings.Repeat("line\n", 50), State: "OPEN"}
	m.inspectorFocus = true
	m.previewOffset = 12
	for _, line := range strings.Split(strings.TrimSuffix(m.View(), "\n"), "\n") {
		if cellWidth(line) > m.width {
			t.Errorf("rendered row exceeds terminal width %d (%d cells): %q", m.width, cellWidth(line), line)
		}
	}

	// 2. Check empty inbox guidance in narrow split
	m.sections = []Section{
		{Kind: KindNeedsReview, Items: nil},
		{Kind: KindBlocked, Items: nil},
	}
	m.detail = ports.Issue{}
	m.repoOpenCount = 5
	for _, line := range strings.Split(strings.TrimSuffix(m.View(), "\n"), "\n") {
		if cellWidth(line) > m.width {
			t.Errorf("empty-state rendered row exceeds terminal width %d (%d cells): %q", m.width, cellWidth(line), line)
		}
	}
}

func TestLayout_SplitPaneResizeWithKeysAndMouse(t *testing.T) {
	m := newSizedFixture(t, 120, 30)
	baseLeft, baseRight := m.splitWidths(120)
	if baseLeft != 65 || baseRight != 54 {
		t.Fatalf("expected default splitWidths(120) = (65, 54), got (%d, %d)", baseLeft, baseRight)
	}

	// Press '<' twice to narrow the left pane and widen the right Inspector pane
	m = press(t, m, "<", "<")
	leftW, rightW := m.splitWidths(120)
	if leftW >= baseLeft || rightW <= baseRight {
		t.Errorf("pressing '<' should shrink leftW and grow rightW, got (%d, %d) vs base (%d, %d)", leftW, rightW, baseLeft, baseRight)
	}

	// Press '>' once to widen the left pane
	m = press(t, m, ">")
	leftAfterGrow, _ := m.splitWidths(120)
	if leftAfterGrow <= leftW {
		t.Errorf("pressing '>' should grow leftW, got %d vs %d", leftAfterGrow, leftW)
	}

	// Press '=' to reset to default 55:45
	m = press(t, m, "=")
	resetLeft, resetRight := m.splitWidths(120)
	if resetLeft != baseLeft || resetRight != baseRight {
		t.Errorf("pressing '=' should reset splitWidths to (%d, %d), got (%d, %d)", baseLeft, baseRight, resetLeft, resetRight)
	}

	// Dragging the splitter border with the mouse resizes splitWidths
	next, _ := m.Update(tea.MouseMsg{X: baseLeft, Y: 6, Type: tea.MouseLeft})
	m = next.(Model)
	next, _ = m.Update(tea.MouseMsg{X: 44, Y: 6, Type: tea.MouseMotion})
	m = next.(Model)
	next, _ = m.Update(tea.MouseMsg{X: 44, Y: 6, Type: tea.MouseRelease})
	m = next.(Model)

	dragLeft, _ := m.splitWidths(120)
	if dragLeft != 44 {
		t.Errorf("expected mouse drag on splitter to set leftW=44, got %d", dragLeft)
	}
}
