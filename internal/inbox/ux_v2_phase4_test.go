package inbox

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"

	"github.com/kuwa72/lead-cli/internal/ports"
)

var updateGolden = flag.Bool("update", false, "update golden files")

func newPhase4Fixture(t *testing.T, w, h int, mode Mode, prof termenv.Profile) Model {
	t.Helper()
	now := time.Date(2026, 12, 22, 12, 4, 0, 0, time.UTC)
	gh, _, m := newFixture(t)
	gh.Issues[318] = ports.Issue{
		Number:        318,
		Title:         "認証トークン更新時のレースコンディション修正",
		Body:          "並列リフレッシュ時に旧トークンが上書きされる競合を mutex と generation カウンタで解消する。",
		BlockedReason: "保護ファイル (AGENTS.md) への変更が検出されたため、自動マージを停止しました。",
		State:         "OPEN",
	}
	m.opts.Now = func() time.Time { return now }
	m.opts.Repo = "lead-cli"
	m.opts.Parallel = 3
	m.width = w
	m.height = h
	m.loading = false
	m.refreshedAt = now
	m.theme = NewTheme(mode, prof, nil)
	m.sections = []Section{
		{
			Kind: KindBlocked,
			Items: []Item{
				{
					Number:    318,
					Title:     "認証トークン更新時のレースコンディション修正",
					Kind:      KindBlocked,
					Agent:     "claude",
					Attempts:  2,
					PRNumber:  412,
					UpdatedAt: now.Add(-12 * time.Minute),
				},
				{
					Number:    304,
					Title:     "ガードレール保護ファイル変更の確認待ち",
					Kind:      KindBlocked,
					Agent:     "codex",
					Attempts:  1,
					PRNumber:  398,
					UpdatedAt: now.Add(-1 * time.Hour),
				},
			},
		},
		{
			Kind: KindNeedsReview,
			Items: []Item{
				{
					Number:    325,
					Title:     "Inbox の 80x24 クローム削減と Log 畳み込み",
					Kind:      KindNeedsReview,
					Agent:     "agy",
					Attempts:  1,
					PRNumber:  420,
					UpdatedAt: now.Add(-4 * time.Minute),
				},
				{
					Number:    321,
					Title:     "設定画面を Theme トークン経由に統一",
					Kind:      KindNeedsReview,
					Agent:     "claude",
					Attempts:  1,
					PRNumber:  415,
					UpdatedAt: now.Add(-2 * time.Hour),
				},
			},
		},
		{
			Kind: KindRunning,
			Items: []Item{
				{
					Number:    329,
					Title:     "viewDetail の diff 色消失を修正",
					Kind:      KindRunning,
					Agent:     "claude",
					Attempts:  1,
					PRNumber:  422,
					Stage:     "ci",
					StartedAt: now.Add(-1 * time.Minute),
					UpdatedAt: now.Add(-1 * time.Minute),
				},
			},
		},
		{
			Kind: KindReady,
			Items: []Item{
				{
					Number:    330,
					Title:     "ヘルプ画面のスクロール対応とキー自動生成",
					Kind:      KindReady,
					UpdatedAt: now.Add(-5 * time.Minute),
				},
			},
		},
		{
			Kind:      KindMerged,
			Collapsed: true,
			Items: []Item{
				{
					Number:    310,
					Title:     "テーマトークン統一 Phase 1",
					Kind:      KindMerged,
					PRNumber:  401,
					UpdatedAt: now.Add(-3 * time.Hour),
				},
			},
		},
		{
			Kind:      KindBacklog,
			Collapsed: true,
		},
	}
	m.cursor = m.rowIndex(KindBlocked, 318)
	m.scrollToCursor()
	m.logs = []string{"[12:04:00] Synced 6 active (12 open in repo)"}
	m.detail = ports.Issue{
		Number:        318,
		Title:         "認証トークン更新時のレースコンディション修正",
		Body:          "並列リフレッシュ時に旧トークンが上書きされる競合を mutex と generation カウンタで解消する。\n\n単体テストとレース検出を実施済み。保護ファイル (AGENTS.md) への変更が含まれるため人間による確認が必要。",
		BlockedReason: "保護ファイル (AGENTS.md) への変更が検出されたため、自動マージを停止しました。",
		State:         "OPEN",
	}
	m.detailPrNum = 412
	m.detailPrDiff = "diff --git a/auth.go b/auth.go\n--- a/auth.go\n+++ b/auth.go\n@@ -10,3 +10,5 @@\n-old\n+new\n+guard\n"
	m.detailAgentLog = strings.Join([]string{
		"[12:03:54] go test ./internal/inbox/...",
		"[12:03:56] ok github.com/kuwa72/lead-cli/internal/inbox",
		"[12:03:59] pushing branch issue/318-auth-race",
		"[12:04:05] ci / unit-test pass",
	}, "\n")
	m.bumpDataRev()
	return m
}

func assertFitsViewport(t *testing.T, v string, w, h int) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
	if len(lines) > h {
		t.Errorf("view has %d lines, want <= %d:\n%s", len(lines), h, v)
	}
	for i, line := range lines {
		if lw := cellWidth(line); lw > w {
			t.Errorf("line %d width %d exceeds viewport width %d: %q", i+1, lw, w, line)
		}
	}
}

func TestPhase4_Breakpoints_TooSmall(t *testing.T) {
	sizes := []struct{ w, h int }{
		{59, 18},
		{60, 17},
		{59, 17},
		{48, 14},
	}
	for _, sz := range sizes {
		t.Run(fmt.Sprintf("%dx%d", sz.w, sz.h), func(t *testing.T) {
			m := newPhase4Fixture(t, sz.w, sz.h, ModeDark, termenv.TrueColor)
			v := m.View()
			assertFitsViewport(t, v, sz.w, sz.h)
			wantSize := fmt.Sprintf("%dx%d", sz.w, sz.h)
			for _, want := range []string{wantSize, "60x18", "60x24", "80x24", "120x40", "[q]"} {
				if !strings.Contains(v, want) {
					t.Errorf("tooSmall view at %s missing %q:\n%s", wantSize, want, v)
				}
			}
			if strings.Contains(v, "#318") {
				t.Errorf("tooSmall view must not render issue list:\n%s", v)
			}
			// Non-quit keys must be blocked.
			next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
			if cmd != nil {
				t.Errorf("expected non-quit key to be ignored in tooSmall")
			}
			m2 := next.(Model)
			if m2.mode != modeList {
				t.Errorf("unexpected mode transition %v in tooSmall", m2.mode)
			}
			// Only q (and ctrl+c) exits.
			_, qCmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
			if qCmd == nil {
				t.Errorf("expected q to quit in tooSmall")
			}
		})
	}
}

func TestPhase4_Breakpoints_Narrow60x24(t *testing.T) {
	modes := []struct {
		name string
		mode Mode
		prof termenv.Profile
	}{
		{"plain", ModePlain, termenv.Ascii},
		{"mono", ModeMonochrome, termenv.ANSI},
		{"term", ModeTerminal, termenv.ANSI},
		{"dark", ModeDark, termenv.TrueColor},
	}
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			m := newPhase4Fixture(t, 60, 24, tc.mode, tc.prof)
			if m.isSplit() {
				t.Fatalf("60x24 must be 1-pane narrow, not split")
			}
			cols := m.listColumns(60)
			if cols.titleW < 40 {
				t.Errorf("60x24 narrow titleW = %d, want >= 40 cells", cols.titleW)
			}
			if cols.showAgent || cols.showTries || cols.showPR || !cols.showUpd || !cols.showStatus {
				t.Errorf("60x24 narrow columns unexpected: %+v (want #Num+Title+Age+S only)", cols)
			}
			v := m.View()
			assertFitsViewport(t, v, 60, 24)
			if strings.Contains(v, "│") {
				t.Errorf("60x24 narrow view must not render split divider:\n%s", v)
			}
			if strings.Contains(v, "Agent") || strings.Contains(v, "Tries") {
				t.Errorf("60x24 narrow header should omit Agent/Tries:\n%s", v)
			}
			// Tab and split resize must be disabled in narrow mode.
			m = press(t, m, "tab", "<", ">", "=")
			if m.inspectorFocus || m.splitOffset != 0 {
				t.Errorf("Tab/resize must be disabled in 60x24 narrow: focus=%v offset=%d", m.inspectorFocus, m.splitOffset)
			}
		})
	}

	// Enter drills into modeDetail; Esc/q returns to list.
	m := newPhase4Fixture(t, 60, 24, ModePlain, termenv.Ascii)
	m = press(t, m, "enter")
	if m.mode != modeDetail {
		t.Fatalf("Enter in 60x24 should open modeDetail, got %v", m.mode)
	}
	m = press(t, m, "esc")
	if m.mode != modeList {
		t.Fatalf("Esc from modeDetail should return to modeList, got %v", m.mode)
	}
}

func TestPhase4_Breakpoints_Standard80x24(t *testing.T) {
	m := newPhase4Fixture(t, 80, 24, ModeDark, termenv.TrueColor)
	if m.isSplit() {
		t.Fatalf("80x24 must be non-split standard mode")
	}
	if got := m.bodyHeightFor(1); got != 20 {
		t.Errorf("80x24 bodyHeightFor(1) = %d, want 20 (4 chrome rows)", got)
	}
	assertFitsViewport(t, m.View(), 80, 24)
}

func TestPhase4_Breakpoints_WideSplit120x40(t *testing.T) {
	leftW, rightW := splitPaneWidths(120)
	if leftW != 65 || rightW != 54 {
		t.Fatalf("splitPaneWidths(120) = (%d, %d), want (65, 54) (55:45)", leftW, rightW)
	}
	m := newPhase4Fixture(t, 120, 40, ModeDark, termenv.TrueColor)
	cols := m.listColumns(leftW)
	if cols.titleW < 38 || cols.titleW > 46 {
		t.Errorf("120x40 left pane titleW = %d, want in [38, 46] cells", cols.titleW)
	}
	if !cols.showUpd || !cols.showPR || !cols.showStatus || cols.showAgent || cols.showTries {
		t.Errorf("120x40 default columns = %+v, want #Num+Title+Age+PR+S", cols)
	}
	assertFitsViewport(t, m.View(), 120, 40)

	// '=' resets split ratio back to 55:45.
	m = press(t, m, "<", "<")
	resizedLeft, _ := m.splitWidths(120)
	if resizedLeft == leftW {
		t.Fatalf("expected '<' to change leftW from %d", leftW)
	}
	m = press(t, m, "=")
	resetLeft, resetRight := m.splitWidths(120)
	if resetLeft != 65 || resetRight != 54 {
		t.Errorf("'=' reset = (%d, %d), want (65, 54)", resetLeft, resetRight)
	}
}

func TestPhase4_Breakpoints_UltraWide200x60(t *testing.T) {
	leftW, rightW := splitPaneWidths(200)
	if leftW != 103 || rightW != 96 {
		t.Fatalf("splitPaneWidths(200) = (%d, %d), want (103, 96) (52:48)", leftW, rightW)
	}
	m := newPhase4Fixture(t, 200, 60, ModeDark, termenv.TrueColor)
	m.detail.Body = strings.Repeat("非常に長い日本語の本文行で右ペインの可読幅上限クランプが効いていることを確認するためのテストテキストです。", 6)
	m.bumpDataRev()

	cols200 := m.listColumns(leftW)
	if !cols200.showUpd || !cols200.showAgent || !cols200.showTries || !cols200.showPR || !cols200.showStatus {
		t.Errorf("200x60 ultra-wide should expand all auxiliary columns: %+v", cols200)
	}
	if cols200.titleW > maxUltraWideTitleW {
		t.Errorf("200x60 titleW = %d, want <= %d", cols200.titleW, maxUltraWideTitleW)
	}
	cols240 := m.listColumns(130)
	if cols240.titleW != maxUltraWideTitleW {
		t.Errorf("ultra-wide leftW=130 titleW = %d, want clamped to %d", cols240.titleW, maxUltraWideTitleW)
	}

	v := m.View()
	assertFitsViewport(t, v, 200, 60)

	// Right pane body wrapped lines must stay within maxReadableBodyW (84 cells).
	rightContentW := m.previewContentW(rightW)
	bodyH := m.previewPaneHeight()
	for i, line := range m.previewLines(rightContentW, bodyH) {
		trimmed := strings.TrimRight(line, " ")
		if cw := cellWidth(trimmed); cw > maxReadableBodyW {
			t.Errorf("ultra-wide right pane line %d width %d exceeds readable max %d: %q", i+1, cw, maxReadableBodyW, trimmed)
		}
	}
}

func TestPhase4_RenderCache_HitAndInvalidation(t *testing.T) {
	m := newPhase4Fixture(t, 120, 40, ModeDark, termenv.TrueColor)
	m.renderCache.resetStats()

	// 5 consecutive View() calls with identical state must build preview at most once.
	for i := 0; i < 5; i++ {
		_ = m.View()
	}
	stats := m.renderCache.stats()
	if stats.previewBuildCount != 1 {
		t.Errorf("after 5 identical View() calls, previewBuildCount = %d, want 1 (stats=%+v)", stats.previewBuildCount, stats)
	}
	if stats.hits < 5 {
		t.Errorf("expected multiple cache hits across repeated View() calls, got %+v", stats)
	}

	// Tab switch invalidates cache once.
	m = press(t, m, "2")
	_ = m.View()
	_ = m.View()
	if got := m.renderCache.stats().previewBuildCount; got != 2 {
		t.Errorf("after switching to tab 2 + 2 Views, previewBuildCount = %d, want 2", got)
	}

	// Width change invalidates cache once.
	m = resizeWindow(t, m, 132, 40)
	_ = m.View()
	_ = m.View()
	if got := m.renderCache.stats().previewBuildCount; got != 3 {
		t.Errorf("after resizing width + 2 Views, previewBuildCount = %d, want 3", got)
	}

	// dataRev change (via previewMsg / loadedMsg / conflictIssue) invalidates cache once.
	m.detailPrDiff = "diff --git a/b.go b/b.go\n+updated\n"
	m.bumpDataRev()
	_ = m.View()
	_ = m.View()
	if got := m.renderCache.stats().previewBuildCount; got != 4 {
		t.Errorf("after dataRev bump + 2 Views, previewBuildCount = %d, want 4", got)
	}

	// liveTail toggle on 3:Log invalidates cache once.
	m = press(t, m, "3")
	_ = m.View()
	_ = m.View()
	afterLogTab := m.renderCache.stats().previewBuildCount
	if afterLogTab != 5 {
		t.Errorf("after switching to tab 3 + 2 Views, previewBuildCount = %d, want 5", afterLogTab)
	}
	m.logFollow = false
	_ = m.View()
	_ = m.View()
	if got := m.renderCache.stats().previewBuildCount; got != 6 {
		t.Errorf("after liveTail toggle + 2 Views, previewBuildCount = %d, want 6", got)
	}

	// Nil renderCache on bare Model literal must not panic.
	bare := Model{
		width:    120,
		height:   30,
		sections: m.sections,
		detail:   m.detail,
		cursor:   1,
	}
	_ = bare.View()

	// Concurrent View() calls must be race-free under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				_ = m.View()
			}
		}()
	}
	wg.Wait()
}

func TestPhase4_GoldenSnapshots(t *testing.T) {
	cases := []struct {
		name string
		w, h int
	}{
		{"60x24", 60, 24},
		{"80x24", 80, 24},
		{"120x40", 120, 40},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newPhase4Fixture(t, tc.w, tc.h, ModePlain, termenv.Ascii)
			got := m.View()
			assertFitsViewport(t, got, tc.w, tc.h)

			goldenPath := filepath.Join("testdata", fmt.Sprintf("ux_v2_phase4_%s.golden", tc.name))
			if *updateGolden {
				if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
					t.Fatalf("mkdir testdata: %v", err)
				}
				if err := os.WriteFile(goldenPath, []byte(got), 0o644); err != nil {
					t.Fatalf("write golden %s: %v", goldenPath, err)
				}
				return
			}
			wantBytes, err := os.ReadFile(goldenPath)
			if err != nil {
				t.Fatalf("read golden %s (run with -update to generate): %v", goldenPath, err)
			}
			if got != string(wantBytes) {
				t.Errorf("golden mismatch for %s:\n--- got ---\n%s\n--- want ---\n%s", tc.name, got, string(wantBytes))
			}
		})
	}
}
