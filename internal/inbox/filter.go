package inbox

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

func (m Model) hasFilterQuery() bool {
	return strings.TrimSpace(m.filterQuery) != ""
}

func (m Model) itemMatchesFilter(s Section, it Item) bool {
	q := strings.ToLower(strings.TrimSpace(m.filterQuery))
	if q == "" {
		return true
	}
	if strings.Contains(fmt.Sprintf("#%d", it.Number), q) || strings.Contains(fmt.Sprintf("%d", it.Number), q) {
		return true
	}
	if strings.Contains(strings.ToLower(it.Title), q) {
		return true
	}
	if strings.Contains(strings.ToLower(s.Kind.Title()), q) {
		return true
	}
	if it.Agent != "" && strings.Contains(strings.ToLower(it.Agent), q) {
		return true
	}
	if it.PRNumber > 0 {
		if strings.Contains(fmt.Sprintf("#%d", it.PRNumber), q) || strings.Contains(fmt.Sprintf("%d", it.PRNumber), q) {
			return true
		}
	}
	return false
}

func (m Model) filterCounts() (matched, total int) {
	hasQ := m.hasFilterQuery()
	for _, s := range m.sections {
		total += len(s.Items)
		for _, it := range s.Items {
			if !hasQ || m.itemMatchesFilter(s, it) {
				matched++
			}
		}
	}
	return matched, total
}

func (m Model) sectionMatchCount(s *Section) int {
	if s == nil {
		return 0
	}
	if !m.hasFilterQuery() {
		return len(s.Items)
	}
	n := 0
	for _, it := range s.Items {
		if m.itemMatchesFilter(*s, it) {
			n++
		}
	}
	return n
}

func (m Model) filterBadgeText() string {
	if !m.hasFilterQuery() {
		return ""
	}
	matched, total := m.filterCounts()
	return fmt.Sprintf(`filter: "%s" (%d/%d)`, Sanitize(strings.TrimSpace(m.filterQuery)), matched, total)
}

func (m *Model) openFilter() tea.Cmd {
	m.mode = modeFilter
	m.filterInput = []rune(m.filterQuery)
	m.filterCursor = len(m.filterInput)
	return tea.ShowCursor
}

func (m *Model) clearFilter() {
	m.filterQuery = ""
	m.filterInput = nil
	m.filterCursor = 0
	m.filterActive = false
	m.previewOffset = 0
	m.bumpDataRev()
	m.clampCursor()
	m.scrollToCursor()
}

func (m *Model) syncFilterQuery() {
	m.filterQuery = string(m.filterInput)
	m.filterActive = strings.TrimSpace(m.filterQuery) != ""
	m.previewOffset = 0
	m.bumpDataRev()
	m.clampCursor()
	m.scrollToCursor()
}

func (m Model) updateFilter(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyCtrlC:
		return m, tea.Quit
	case tea.KeyEsc:
		m.clearFilter()
		m.mode = modeList
		m.focusFirstItem()
		m.scrollToCursor()
		return m, tea.Batch(tea.HideCursor, m.setStatus("Filter cleared"), m.loadPreviewForCurrent())
	case tea.KeyEnter:
		m.filterQuery = string(m.filterInput)
		m.filterActive = strings.TrimSpace(m.filterQuery) != ""
		m.mode = modeList
		m.clampCursor()
		m.scrollToCursor()
		return m, tea.Batch(tea.HideCursor, m.loadPreviewForCurrent())
	case tea.KeyUp:
		m.previewOffset = 0
		m.cursor--
		m.clampCursor()
		m.scrollToCursor()
		return m, m.loadPreviewForCurrent()
	case tea.KeyDown:
		m.previewOffset = 0
		m.cursor++
		m.clampCursor()
		m.scrollToCursor()
		return m, m.loadPreviewForCurrent()
	case tea.KeyLeft:
		if m.filterCursor > 0 {
			m.filterCursor--
		}
		return m, nil
	case tea.KeyRight:
		if m.filterCursor < len(m.filterInput) {
			m.filterCursor++
		}
		return m, nil
	case tea.KeyHome, tea.KeyCtrlA:
		m.filterCursor = 0
		return m, nil
	case tea.KeyEnd, tea.KeyCtrlE:
		m.filterCursor = len(m.filterInput)
		return m, nil
	case tea.KeyCtrlU:
		m.filterInput = nil
		m.filterCursor = 0
		m.syncFilterQuery()
		return m, m.loadPreviewForCurrent()
	case tea.KeyBackspace, tea.KeyCtrlH:
		if m.filterCursor > len(m.filterInput) {
			m.filterCursor = len(m.filterInput)
		}
		if m.filterCursor > 0 {
			m.filterInput = append(m.filterInput[:m.filterCursor-1], m.filterInput[m.filterCursor:]...)
			m.filterCursor--
			m.syncFilterQuery()
			return m, m.loadPreviewForCurrent()
		}
		return m, nil
	case tea.KeyDelete, tea.KeyCtrlD:
		if m.filterCursor < 0 {
			m.filterCursor = 0
		}
		if m.filterCursor < len(m.filterInput) {
			m.filterInput = append(m.filterInput[:m.filterCursor], m.filterInput[m.filterCursor+1:]...)
			m.syncFilterQuery()
			return m, m.loadPreviewForCurrent()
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
			if m.filterCursor < 0 {
				m.filterCursor = 0
			}
			if m.filterCursor > len(m.filterInput) {
				m.filterCursor = len(m.filterInput)
			}
			next := make([]rune, 0, len(m.filterInput)+len(runes))
			next = append(next, m.filterInput[:m.filterCursor]...)
			next = append(next, runes...)
			next = append(next, m.filterInput[m.filterCursor:]...)
			m.filterInput = next
			m.filterCursor += len(runes)
			m.syncFilterQuery()
			m.focusFirstItem()
			m.scrollToCursor()
			return m, m.loadPreviewForCurrent()
		}
		return m, nil
	}
	return m, nil
}

func (m Model) renderFilterLine(w int) string {
	text := m.filterInput
	cursor := m.filterCursor
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(text) {
		cursor = len(text)
	}
	before := string(text[:cursor])
	var cur, after string
	if cursor < len(text) {
		ch := string(text[cursor])
		if m.theme != nil {
			cur = m.theme.Cursor(ch)
		} else {
			cur = "\x1b[7m" + ch + "\x1b[0m"
		}
		after = string(text[cursor+1:])
	} else {
		if m.theme != nil {
			cur = m.theme.Cursor(" ")
		} else {
			cur = "\x1b[7m \x1b[0m"
		}
	}
	prefix := "/ "
	matched, total := m.filterCounts()
	badge := fmt.Sprintf("  (%d/%d)", matched, total)
	if m.hasFilterQuery() {
		badge = "  " + m.filterBadgeText()
	}
	left := prefix + before + cur + after
	gapW := max(1, w-cellWidth(left)-cellWidth(badge))
	if cellWidth(left)+cellWidth(badge) > w {
		badge = ""
		gapW = 0
	}
	if m.theme == nil {
		return left + strings.Repeat(" ", gapW) + badge
	}
	badgeTok := TokenFgSecondary
	if m.hasFilterQuery() && matched == 0 {
		badgeTok = TokenStatusWarning
	} else if m.hasFilterQuery() {
		badgeTok = TokenAccentPrimary
	}
	line := left + m.theme.bgPad(strings.Repeat(" ", gapW), TokenBgCanvas)
	if badge != "" {
		line += m.theme.Render(badge, badgeTok, TokenBgCanvas, false, false, false)
	}
	return m.fillLine(line, w, TokenBgCanvas)
}

func (m Model) filterCaretPos(rendered string, footerLines int) (row, col int) {
	row = strings.Count(rendered, "\n") + 1
	if total := row + footerLines + 1; m.height > 0 && total > m.height {
		row -= total - m.height
	}
	cur := m.filterCursor
	if cur < 0 {
		cur = 0
	}
	if cur > len(m.filterInput) {
		cur = len(m.filterInput)
	}
	col = 1 + cellWidth("/ ") + cellWidth(string(m.filterInput[:cur]))
	if m.width > 0 && col > m.width {
		col = m.width
	}
	return row, col
}

func (m Model) emptyFilterMessage() string {
	return fmt.Sprintf(`No matching issues for "%s" — press [Esc] to clear`, Sanitize(strings.TrimSpace(m.filterQuery)))
}
