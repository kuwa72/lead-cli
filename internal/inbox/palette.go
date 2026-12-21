package inbox

import (
	"fmt"
	"sort"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"
)

func (m *Model) openPalette(returnMode mode) {
	m.paletteReturnMode = returnMode
	m.paletteQuery = nil
	m.paletteCursor = 0
	m.paletteOffset = 0
	m.mode = modePalette
}

// paletteMatchScore returns (rank, ok). Lower rank is better match.
func paletteMatchScore(a actionDef, query string) (int, bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return 0, true
	}
	label := strings.ToLower(a.Label)
	key := strings.ToLower(a.Key)
	id := strings.ToLower(a.ID)
	help := strings.ToLower(a.Help)
	group := strings.ToLower(string(a.Group))

	switch {
	case strings.HasPrefix(label, q):
		return 0, true
	case strings.Contains(label, q):
		return 1, true
	case key == q || strings.Contains(key, q):
		return 2, true
	case strings.Contains(id, q) || strings.Contains(group, q) || strings.Contains(help, q):
		return 3, true
	case fuzzySubsequence(q, label+" "+key+" "+help):
		return 4, true
	default:
		return 0, false
	}
}

func fuzzySubsequence(needle, haystack string) bool {
	nr := []rune(needle)
	if len(nr) == 0 {
		return true
	}
	ni := 0
	for _, hr := range haystack {
		if hr == nr[ni] {
			ni++
			if ni == len(nr) {
				return true
			}
		}
	}
	return false
}

// paletteActions returns runnable actions from actionRegistry matching query.
func (m Model) paletteActions(query string) []actionDef {
	type ranked struct {
		def  actionDef
		rank int
		idx  int
	}
	var list []ranked
	for i, a := range actionRegistry {
		if a.Run == nil {
			continue
		}
		if a.CanRun != nil && !a.CanRun(m) {
			continue
		}
		rank, ok := paletteMatchScore(a, query)
		if !ok {
			continue
		}
		list = append(list, ranked{def: a, rank: rank, idx: i})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].rank != list[j].rank {
			return list[i].rank < list[j].rank
		}
		return list[i].idx < list[j].idx
	})
	out := make([]actionDef, len(list))
	for i, r := range list {
		out[i] = r.def
	}
	return out
}

func (m *Model) paletteMaxRows() int {
	h := m.height
	if h <= 0 {
		h = 24
	}
	// Modal border(2) + padding(2) + title(1) + input(1) + sep(1) + sep(1) + hint(1) = 9
	return max(3, min(10, h-10))
}

func (m *Model) clampPaletteCursor(n int) {
	if n <= 0 {
		m.paletteCursor = 0
		m.paletteOffset = 0
		return
	}
	if m.paletteCursor >= n {
		m.paletteCursor = n - 1
	}
	if m.paletteCursor < 0 {
		m.paletteCursor = 0
	}
	maxRows := m.paletteMaxRows()
	if m.paletteCursor < m.paletteOffset {
		m.paletteOffset = m.paletteCursor
	}
	if m.paletteCursor >= m.paletteOffset+maxRows {
		m.paletteOffset = m.paletteCursor - maxRows + 1
	}
	if m.paletteOffset < 0 {
		m.paletteOffset = 0
	}
}

func (m Model) updatePalette(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyCtrlC:
		return m, tea.Quit
	case tea.KeyEsc:
		m.mode = m.paletteReturnMode
		m.paletteQuery = nil
		m.paletteCursor = 0
		m.paletteOffset = 0
		return m, nil
	case tea.KeyUp, tea.KeyCtrlP:
		items := m.paletteActions(string(m.paletteQuery))
		m.paletteCursor--
		m.clampPaletteCursor(len(items))
		return m, nil
	case tea.KeyDown, tea.KeyCtrlN:
		items := m.paletteActions(string(m.paletteQuery))
		m.paletteCursor++
		m.clampPaletteCursor(len(items))
		return m, nil
	case tea.KeyEnter:
		items := m.paletteActions(string(m.paletteQuery))
		if len(items) == 0 {
			m.mode = m.paletteReturnMode
			return m, m.setStatus("No matching commands")
		}
		idx := m.paletteCursor
		if idx < 0 || idx >= len(items) {
			idx = 0
		}
		chosen := items[idx]
		m.mode = m.paletteReturnMode
		m.paletteQuery = nil
		m.paletteCursor = 0
		m.paletteOffset = 0
		if chosen.Run != nil {
			cmd := chosen.Run(&m)
			return m, cmd
		}
		return m, nil
	case tea.KeyCtrlU:
		m.paletteQuery = nil
		m.paletteCursor = 0
		m.paletteOffset = 0
		return m, nil
	case tea.KeyBackspace, tea.KeyCtrlH:
		if len(m.paletteQuery) > 0 {
			m.paletteQuery = m.paletteQuery[:len(m.paletteQuery)-1]
			m.paletteCursor = 0
			m.paletteOffset = 0
		}
		return m, nil
	case tea.KeyRunes, tea.KeySpace:
		var runes []rune
		if msg.Type == tea.KeySpace {
			runes = []rune{' '}
		} else {
			runes = msg.Runes
		}
		if len(runes) > 0 {
			m.paletteQuery = append(m.paletteQuery, runes...)
			m.paletteCursor = 0
			m.paletteOffset = 0
		}
		return m, nil
	}
	return m, nil
}

func (m Model) viewPalette() string {
	th := m.theme
	if th == nil {
		th = NewTheme(ModeTerminal, termenv.ANSI, nil)
	}
	query := string(m.paletteQuery)
	items := m.paletteActions(query)
	maxRows := m.paletteMaxRows()
	m.clampPaletteCursor(len(items))

	plain := th.Mode() == ModePlain || th.Profile() == termenv.Ascii
	sepChar := "─"
	if plain {
		sepChar = "-"
	}

	return modalBox(th, m.screenWidth(), m.height, 68, TokenAccentPrimary, func(innerW int) string {
		var b strings.Builder
		b.WriteString(th.FillLine(th.Render("Command Palette", TokenAccentPrimary, TokenBgSurface, true, false, false), innerW, TokenBgSurface))
		b.WriteString("\n")

		cursorGlyph := th.Cursor(" ")
		if plain {
			cursorGlyph = "_"
		}
		inputText := "> " + Sanitize(query)
		if cellWidth(inputText)+1 > innerW {
			inputText = truncTail(inputText, max(1, innerW-1))
		}
		inputLine := th.Render(inputText, TokenFgEmphasis, TokenBgSurface, false, false, false) + cursorGlyph
		b.WriteString(th.FillLine(inputLine, innerW, TokenBgSurface))
		b.WriteString("\n")

		sepLine := strings.Repeat(sepChar, innerW)
		b.WriteString(th.Render(sepLine, TokenBorderMuted, TokenBgSurface, false, false, false))
		b.WriteString("\n")

		if len(items) == 0 {
			empty := truncTail("No matching commands", innerW)
			b.WriteString(th.FillLine(th.Render(empty, TokenFgSecondary, TokenBgSurface, false, false, false), innerW, TokenBgSurface))
			b.WriteString("\n")
		} else {
			start := m.paletteOffset
			if start > len(items)-1 {
				start = max(0, len(items)-1)
			}
			end := min(len(items), start+maxRows)
			for i := start; i < end; i++ {
				a := items[i]
				keyBadge := fmt.Sprintf("[%s]", a.Key)
				keyW := cellWidth(keyBadge)
				prefix := "  "
				if i == m.paletteCursor {
					prefix = "> "
				}
				labelW := max(8, innerW-cellWidth(prefix)-keyW-1)
				label := fitLeft(Sanitize(a.Label), labelW)
				rowPlain := prefix + label + " " + keyBadge
				if cellWidth(rowPlain) > innerW {
					rowPlain = truncTail(rowPlain, innerW)
				}
				if i == m.paletteCursor {
					if plain {
						b.WriteString(th.FillLine(th.Render(rowPlain, TokenFgSelection, TokenBgSelection, true, false, false), innerW, TokenBgSelection))
					} else {
						styled := th.Selected(padRight(rowPlain, innerW))
						b.WriteString(th.FillLine(styled, innerW, TokenBgSelection))
					}
				} else {
					leftStyled := th.Render(prefix+label+" ", TokenFgPrimary, TokenBgSurface, false, false, false)
					keyStyled := th.Render(keyBadge, TokenAccentPrimary, TokenBgSurface, false, false, false)
					b.WriteString(th.FillLine(leftStyled+keyStyled, innerW, TokenBgSurface))
				}
				b.WriteString("\n")
			}
		}

		b.WriteString(th.Render(sepLine, TokenBorderMuted, TokenBgSurface, false, false, false))
		b.WriteString("\n")

		hint := truncTail("↑/↓ select   Enter run   Esc close", innerW)
		b.WriteString(th.FillLine(th.Render(hint, TokenFgSecondary, TokenBgSurface, false, false, false), innerW, TokenBgSurface))
		return b.String()
	})
}
