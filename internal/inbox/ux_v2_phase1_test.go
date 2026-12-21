package inbox

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/muesli/termenv"
)

func TestPhase1_Standard80x24_NoOverflow(t *testing.T) {
	modes := []struct {
		name string
		mode Mode
		prof termenv.Profile
	}{
		{"plain", ModePlain, termenv.Ascii},
		{"monochrome", ModeMonochrome, termenv.ANSI},
		{"terminal", ModeTerminal, termenv.ANSI},
		{"dark_truecolor", ModeDark, termenv.TrueColor},
		{"light_truecolor", ModeLight, termenv.TrueColor},
	}

	for _, needsEnable := range []bool{false, true} {
		for _, tc := range modes {
			name := fmt.Sprintf("%s_needsEnable=%v", tc.name, needsEnable)
			t.Run(name, func(t *testing.T) {
				_, _, m := newFixture(t)
				m.width = 80
				m.height = 24
				m.needsEnable = needsEnable
				m.theme = NewTheme(tc.mode, tc.prof, nil)
				m.opts.Repo = "kuwa72/lead-cli"
				m.refreshedAt = m.now()
				// Populate enough items to fill the whole 24-row viewport, including CJK and ellipsis candidates.
				var items []Item
				for i := 1; i <= 25; i++ {
					items = append(items, Item{
						Number:    100 + i,
						Title:     fmt.Sprintf("日本語タイトルのテスト項目 #%d 長めの説明文で切り詰めを確認する", i),
						Kind:      KindNeedsReview,
						Agent:     "claude",
						Attempts:  2,
						PRNumber:  400 + i,
						UpdatedAt: m.now().Add(-time.Duration(i) * time.Minute),
					})
				}
				m.sections = []Section{{Kind: KindNeedsReview, Items: items}}
				m.addLog("イベントログの最新メッセージ: 日本語を含む長いログエントリのオーバーフロー検証テスト1234567890")
				m.cursor = 1
				m.scrollToCursor()

				v := m.View()
				lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
				if len(lines) > 24 {
					t.Fatalf("view has %d lines, want <= 24:\n%s", len(lines), v)
				}
				for i, line := range lines {
					if w := cellWidth(line); w > 80 {
						t.Errorf("line %d width %d exceeds 80: %q", i+1, w, line)
					}
					if tc.mode == ModePlain && strings.Contains(line, "\x1b") {
						t.Errorf("plain mode line %d contains ANSI escape: %q", i+1, line)
					}
				}
				// Verify chrome count: 4 lines when needsEnable=false (20 body rows), 5 when true (19 body rows).
				wantBody := 20
				if needsEnable {
					wantBody = 19
				}
				if got := m.bodyHeightFor(1); got != wantBody {
					t.Errorf("bodyHeightFor(1) with needsEnable=%v = %d, want %d", needsEnable, got, wantBody)
				}
				// Verify 1-line ticker includes [L] Log hint.
				if !strings.Contains(v, "[L] Log") {
					t.Errorf("expected 1-line ticker to include [L] Log hint, got:\n%s", v)
				}
				// Verify viewLog overlay fits 80x24 too.
				m.mode = modeLog
				lv := m.View()
				logLines := strings.Split(strings.TrimSuffix(lv, "\n"), "\n")
				if len(logLines) > 24 {
					t.Errorf("viewLog has %d lines, want <= 24:\n%s", len(logLines), lv)
				}
				for i, line := range logLines {
					if w := cellWidth(line); w > 80 {
						t.Errorf("viewLog line %d width %d exceeds 80: %q", i+1, w, line)
					}
				}
			})
		}
	}
}

func TestPhase1_HeaderShowsSyncStateBadge(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 80
	m.height = 24
	m.opts.Repo = "kuwa72/lead-cli"

	// Syncing
	m.loading = true
	if hdr := m.headerLine(80); !strings.Contains(hdr, "syncing") {
		t.Errorf("header while loading should show syncing, got %q", hdr)
	}

	// Stale / error (when cached items exist)
	m.loading = false
	m.loadErr = fmt.Errorf("rate limit")
	if hdr := m.headerLine(80); !strings.Contains(hdr, "stale") {
		t.Errorf("header on loadErr with cached items should show stale, got %q", hdr)
	}

	// Live
	m.loadErr = nil
	m.refreshedAt = time.Date(2026, 12, 22, 12, 4, 0, 0, time.UTC)
	if hdr := m.headerLine(80); !strings.Contains(hdr, "live") {
		t.Errorf("header after refresh should show live, got %q", hdr)
	}
}

func TestPhase1_SettingsUsesThemeTokensNoHardcodedHex(t *testing.T) {
	forbiddenRGB := []string{
		"38;2;88;166;255",  // #58A6FF
		"48;2;31;111;235",  // #1F6FEB
		"38;2;48;54;61",    // #30363D
		"38;2;139;148;158", // #8B949E
		"48;2;33;38;45",    // #21262D (old badge inactive bg)
	}

	// ModeDark TrueColor must use Theme tokens, never hardcoded hex colors.
	_, _, mDark := newFixture(t)
	mDark.width = 80
	mDark.height = 24
	mDark.mode = modeSettings
	mDark.theme = NewTheme(ModeDark, termenv.TrueColor, nil)
	vDark := mDark.View()
	for _, seq := range forbiddenRGB {
		if strings.Contains(vDark, seq) {
			t.Errorf("viewSettings (ModeDark) contains hardcoded hex RGB %q:\n%s", seq, vDark)
		}
	}
	if lines := strings.Split(strings.TrimSuffix(vDark, "\n"), "\n"); len(lines) > 24 {
		t.Errorf("viewSettings has %d lines, want <= 24:\n%s", len(lines), vDark)
	}

	// ModeMonochrome must emit NO color SGR sequences at all.
	_, _, mMono := newFixture(t)
	mMono.width = 80
	mMono.height = 24
	mMono.mode = modeSettings
	mMono.theme = NewTheme(ModeMonochrome, termenv.ANSI, nil)
	vMono := mMono.View()
	for _, bad := range []string{"\x1b[38;2;", "\x1b[48;2;", "\x1b[38;5;", "\x1b[48;5;", "\x1b[31m", "\x1b[34m", "\x1b[36m"} {
		if strings.Contains(vMono, bad) {
			t.Errorf("viewSettings (ModeMonochrome) leaked color SGR %q:\n%s", bad, vMono)
		}
	}

	// ModePlain must emit NO ANSI escapes at all.
	_, _, mPlain := newFixture(t)
	mPlain.width = 80
	mPlain.height = 24
	mPlain.mode = modeSettings
	mPlain.theme = NewTheme(ModePlain, termenv.Ascii, nil)
	vPlain := mPlain.View()
	if strings.Contains(vPlain, "\x1b") {
		t.Errorf("viewSettings (ModePlain) contains ANSI escape:\n%s", vPlain)
	}
}

func TestPhase1_ViewDetailPreservesDiffLineColors(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 100
	m.height = 24
	m.cursor = m.rowIndex(KindNeedsReview, 7)
	m.mode = modeDetail
	m.theme = NewTheme(ModeDark, termenv.TrueColor, nil)
	m.detail = ports.Issue{
		Number: 7,
		Title:  "fix diff highlight",
		State:  "OPEN",
		Body:   "Ensure per-line diff styling is preserved.",
	}
	m.detailPrNum = 42
	m.detailPrDiff = strings.Join([]string{
		"diff --git a/foo.go b/foo.go",
		"--- a/foo.go",
		"+++ b/foo.go",
		"@@ -1,3 +1,3 @@",
		" context",
		"-oldRemovedLine",
		"+newAddedLine",
		"-   indentedRemoved",
		"+   indentedAdded",
	}, "\n")

	v := m.View()
	var addLine, delLine, hunkLine, indDelLine, indAddLine string
	for _, line := range strings.Split(v, "\n") {
		switch {
		case strings.Contains(line, "+newAddedLine"):
			addLine = line
		case strings.Contains(line, "-oldRemovedLine"):
			delLine = line
		case strings.Contains(line, "@@ -1,3 +1,3 @@"):
			hunkLine = line
		case strings.Contains(line, "-   indentedRemoved"):
			indDelLine = line
		case strings.Contains(line, "+   indentedAdded"):
			indAddLine = line
		}
	}
	if addLine == "" || delLine == "" || hunkLine == "" {
		t.Fatalf("expected diff lines in viewDetail, got:\n%s", v)
	}
	// TokenStatusSuccess dark RGB = #88C99A (136;201;154)
	// TokenStatusError dark RGB = #F28B82 (242;139;130)
	// TokenAccentPrimary dark RGB = #76CEDB (118;206;219)
	if !strings.Contains(addLine, "38;2;136;201;154") {
		t.Errorf("added line missing TokenStatusSuccess color: %q", addLine)
	}
	if !strings.Contains(delLine, "38;2;242;139;130") {
		t.Errorf("removed line missing TokenStatusError color: %q", delLine)
	}
	if !strings.Contains(hunkLine, "38;2;118;206;219") {
		t.Errorf("hunk line missing TokenAccentPrimary color: %q", hunkLine)
	}
	if !strings.Contains(indDelLine, "38;2;242;139;130") {
		t.Errorf("indented removed diff line missing TokenStatusError color: %q", indDelLine)
	}
	if !strings.Contains(indAddLine, "38;2;136;201;154") {
		t.Errorf("indented added diff line missing TokenStatusSuccess color: %q", indAddLine)
	}
}

func TestPhase1_DarkThemeNoBackgroundLeak(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 120
	m.height = 24
	m.theme = NewTheme(ModeDark, termenv.TrueColor, nil)
	m.detail = ports.Issue{Number: 7, Title: "short", Body: "body", State: "OPEN"}
	m.cursor = m.rowIndex(KindNeedsReview, 7) // select #7

	v := m.View()
	lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
	// Derive exact TrueColor SGR sequences emitted by lipgloss/termenv for this Theme.
	extractBg := func(tok Token) string {
		s := m.theme.Render(" ", TokenFgPrimary, tok, false, false, false)
		if i := strings.Index(s, "48;2;"); i >= 0 {
			rest := s[i:]
			if j := strings.IndexAny(rest, "m"); j >= 0 {
				return rest[:j]
			}
		}
		t.Fatalf("could not extract TrueColor bg SGR for %s from %q", tok, s)
		return ""
	}
	bgCanvas := extractBg(TokenBgCanvas)
	bgSurface := extractBg(TokenBgSurface)
	bgSelection := extractBg(TokenBgSelection)

	// Selected row prefix "> " must carry selection background.
	foundSel := false
	for _, line := range lines {
		if strings.Contains(line, "> ") && strings.Contains(line, "#7") {
			foundSel = true
			idx := strings.Index(line, "> ")
			prefix := line[:idx+2]
			if !strings.Contains(prefix, bgSelection) {
				t.Errorf("selected row '> ' prefix missing selection bg (%s): %q", bgSelection, prefix)
			}
			// Divider cell in split mode must carry a background SGR.
			if divIdx := strings.Index(line, "│"); divIdx >= 0 {
				beforeDiv := line[:divIdx]
				if lastReset := strings.LastIndex(beforeDiv, "\x1b[0m"); lastReset >= 0 && lastReset+4 < len(beforeDiv) {
					gap := beforeDiv[lastReset+4:]
					if strings.TrimSpace(gap) == "" && gap != "" {
						t.Errorf("unstyled gap before divider in selected row: %q", line)
					}
				}
				afterDiv := line[divIdx+len("│"):]
				if strings.HasPrefix(afterDiv, " ") {
					t.Errorf("unstyled space right after divider in split row: %q", afterDiv[:min(20, len(afterDiv))])
				}
			}
		}
	}
	if !foundSel {
		t.Fatalf("did not find selected row for #7:\n%s", v)
	}

	// Footer line must be padded to full width with canvas bg.
	footerLine := lines[len(lines)-1]
	if cellWidth(footerLine) != 120 {
		t.Errorf("footer display width = %d, want 120: %q", cellWidth(footerLine), footerLine)
	}
	if !strings.HasSuffix(strings.TrimSuffix(footerLine, "\x1b[0m"), " ") || !strings.Contains(footerLine, bgCanvas) {
		t.Errorf("footer line trailing padding missing canvas bg: %q", footerLine)
	}

	// Blank rows in non-split 80x24 must carry canvas bg.
	m.width = 80
	v80 := m.View()
	lines80 := strings.Split(strings.TrimSuffix(v80, "\n"), "\n")
	if len(lines80) != 24 {
		t.Fatalf("80x24 view has %d lines, want 24", len(lines80))
	}
	for i := 2; i < 22; i++ {
		if !strings.Contains(lines80[i], bgCanvas) && !strings.Contains(lines80[i], bgSelection) {
			t.Errorf("body line %d missing background SGR: %q", i+1, lines80[i])
		}
	}
	// Ensure surface bg is present in split right pane.
	if !strings.Contains(v, bgSurface) {
		t.Errorf("split right pane missing surface bg (%s)", bgSurface)
	}
}

func TestPhase1_FooterDisplayWidthWithWideRunes(t *testing.T) {
	m := Model{
		mode:    modeList,
		width:   40,
		agent:   "日本語エージェント",
		sections: []Section{{Kind: KindNeedsReview, Items: []Item{{Number: 1, Kind: KindNeedsReview}}}},
		expanded: true,
	}
	m.cursor = 1
	got := m.footer()
	if strings.Contains(got, "\n") {
		t.Fatalf("footer must be single-line fixed, got:\n%q", got)
	}
	if w := cellWidth(got); w > 40 {
		t.Errorf("footer display width %d exceeds 40: %q", w, got)
	}
	if !strings.Contains(got, "[?] Help") {
		t.Errorf("footer must keep [?] Help pinned, got: %q", got)
	}
}

func TestPhase1_FillLinePadsWithBg(t *testing.T) {
	th := NewTheme(ModeDark, termenv.TrueColor, nil)
	sample := th.Render(" ", TokenFgPrimary, TokenBgSurface, false, false, false)
	i := strings.Index(sample, "48;2;")
	if i < 0 {
		t.Fatalf("expected TrueColor bg SGR for TokenBgSurface, got %q", sample)
	}
	j := strings.Index(sample[i:], "m")
	wantBg := sample[i : i+j]

	styled := th.Render("abc", TokenFgPrimary, TokenBgCanvas, false, false, false)
	got := th.FillLine(styled, 10, TokenBgSurface)
	if w := cellWidth(got); w != 10 {
		t.Fatalf("FillLine width = %d, want 10: %q", w, got)
	}
	if !strings.Contains(got, wantBg) {
		t.Errorf("FillLine padding missing TokenBgSurface bg %q: %q", wantBg, got)
	}
}

func TestPhase1_KeyL_ModeLogOverlayFitsTerminal(t *testing.T) {
	_, _, m := newFixture(t)
	m.width = 80
	m.height = 24
	for i := 0; i < 40; i++ {
		m.addLog(fmt.Sprintf("event %d", i))
	}
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'L'}})
	m = next.(Model)
	if m.mode != modeLog {
		t.Fatalf("expected modeLog, got %v", m.mode)
	}
	v := m.View()
	lines := strings.Split(strings.TrimSuffix(v, "\n"), "\n")
	if len(lines) > 24 {
		t.Errorf("modeLog has %d lines, want <= 24", len(lines))
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'L'}})
	m = next.(Model)
	if m.mode != modeList {
		t.Errorf("expected modeList after second L, got %v", m.mode)
	}
}
