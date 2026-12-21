package inbox

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"
)

func countLogLines(s string) int {
	if s == "" {
		return 0
	}
	s = strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// Logs returns a copy of the event log entries.
func (m Model) Logs() []string {
	cp := make([]string, len(m.logs))
	copy(cp, m.logs)
	return cp
}

func (m *Model) addLog(entry string) {
	ts := m.now().Format("15:04:05")
	m.logs = append(m.logs, fmt.Sprintf("[%s] %s", ts, entry))
	if len(m.logs) > 200 {
		m.logs = m.logs[len(m.logs)-200:]
	}
	if !m.logFollow {
		m.logNewSincePause++
	}
}

func (m *Model) openLogView() {
	m.mode = modeLog
	m.logFollow = true
	m.logNewSincePause = 0
	m.logOffset = max(0, len(m.logs)-m.logBodyHeight())
}

func (m *Model) resumeLogFollow() {
	m.logFollow = true
	m.logNewSincePause = 0
	m.bumpDataRev()
	if m.mode == modeLog {
		m.logOffset = max(0, len(m.logs)-m.logBodyHeight())
	} else {
		m.previewOffset = 0
	}
}

func (m *Model) switchToLogTab() {
	m.inspectorTab = inspectorTabLog
	m.previewOffset = 0
	m.logFollow = true
	m.logNewSincePause = 0
	m.previewLogLines = countLogLines(m.detailAgentLog)
	m.bumpDataRev()
}

func (m Model) followBadge() (string, Token) {
	if m.logFollow {
		return "[FOLLOW]", TokenStatusSuccess
	}
	return fmt.Sprintf("[PAUSED +%d]", m.logNewSincePause), TokenStatusWarning
}

func (m Model) pausedBannerText() string {
	return fmt.Sprintf("PAUSED · +%d new lines — press [f] or [G] to resume follow", m.logNewSincePause)
}

func (m Model) logBodyHeight() int {
	footerLines := 1
	// Fixed rows: header(1) + title(1) + top rule(1) + bottom rule(1) + footer(1),
	// plus 1 line when paused banner is shown.
	fixed := 4 + footerLines
	if !m.logFollow {
		fixed++
	}
	if m.height <= 0 {
		return 10
	}
	return max(1, m.height-fixed)
}

func (m *Model) scrollLogUp(delta int) {
	maxOff := max(0, len(m.logs)-m.logBodyHeight())
	if m.logFollow {
		m.logOffset = maxOff
		m.logFollow = false
	}
	m.logOffset -= delta
	if m.logOffset < 0 {
		m.logOffset = 0
	}
}

func (m *Model) scrollLogDown(delta int) {
	maxOff := max(0, len(m.logs)-m.logBodyHeight())
	m.logOffset += delta
	if m.logOffset > maxOff {
		m.logOffset = maxOff
	}
}

func (m Model) updateLog(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := keyString(msg)
	switch key {
	case "ctrl+c":
		return m, tea.Quit
	case "esc", "q", "L":
		m.mode = modeList
		return m, nil
	case "?":
		m.openHelp(modeLog)
		return m, nil
	case "f", "G":
		m.resumeLogFollow()
		return m, nil
	case "g":
		m.logFollow = false
		m.logOffset = 0
		return m, nil
	case "k", "up":
		m.scrollLogUp(1)
		return m, nil
	case "pgup":
		m.scrollLogUp(m.logBodyHeight())
		return m, nil
	case "ctrl+u":
		m.scrollLogUp(max(1, m.logBodyHeight()/2))
		return m, nil
	case "j", "down":
		m.scrollLogDown(1)
		return m, nil
	case "pgdown":
		m.scrollLogDown(m.logBodyHeight())
		return m, nil
	case "ctrl+d":
		m.scrollLogDown(max(1, m.logBodyHeight()/2))
		return m, nil
	}
	return m, nil
}

func (m Model) viewLog() string {
	var b strings.Builder
	w := m.screenWidth()
	b.WriteString(m.headerLine(w) + "\n")

	badge, badgeTok := m.followBadge()
	titleText := "Event Log & Status History"
	gapW := max(1, w-cellWidth(titleText)-cellWidth(badge))
	if cellWidth(titleText)+1+cellWidth(badge) > w {
		titleText = truncTail(titleText, max(0, w-cellWidth(badge)-1))
		gapW = max(0, w-cellWidth(titleText)-cellWidth(badge))
	}
	if m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
		title := m.theme.Render(titleText, TokenFgPrimary, TokenBgCanvas, true, false, false) +
			m.theme.bgPad(strings.Repeat(" ", gapW), TokenBgCanvas) +
			m.theme.Render(badge, badgeTok, TokenBgCanvas, true, false, false)
		b.WriteString(m.fillLine(title, w, TokenBgCanvas) + "\n")
	} else {
		plain := padRight(titleText+strings.Repeat(" ", gapW)+badge, w)
		if m.theme != nil {
			plain = m.theme.Render(plain, TokenFgPrimary, TokenBgCanvas, false, false, false)
		}
		b.WriteString(m.fillLine(plain, w, TokenBgCanvas) + "\n")
	}

	if !m.logFollow {
		banner := truncTail(m.pausedBannerText(), w)
		if m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
			banner = m.theme.Render(banner, TokenStatusWarning, TokenBgCanvas, true, false, false)
		} else if m.theme != nil {
			banner = m.theme.Render(banner, TokenStatusWarning, TokenBgCanvas, false, false, false)
		}
		b.WriteString(m.fillLine(banner, w, TokenBgCanvas) + "\n")
	}

	b.WriteString(m.ruleW(w) + "\n")

	footerStr := m.footer()
	bodyH := m.logBodyHeight()

	if len(m.logs) == 0 {
		empty := "No log entries yet."
		if m.theme != nil {
			empty = m.theme.Render(empty, TokenFgSecondary, TokenBgCanvas, false, false, false)
		}
		b.WriteString(m.fillLine(empty, w, TokenBgCanvas) + "\n")
		for i := 1; i < bodyH; i++ {
			b.WriteString(m.fillLine("", w, TokenBgCanvas) + "\n")
		}
	} else {
		maxOff := max(0, len(m.logs)-bodyH)
		start := m.logOffset
		if m.logFollow || start > maxOff {
			start = maxOff
		}
		if start < 0 {
			start = 0
		}
		rendered := 0
		for i := start; i < len(m.logs) && rendered < bodyH; i++ {
			line := truncTail(Sanitize(m.logs[i]), w)
			if m.theme != nil {
				line = m.theme.Render(line, TokenFgPrimary, TokenBgCanvas, false, false, false)
			}
			b.WriteString(m.fillLine(line, w, TokenBgCanvas) + "\n")
			rendered++
		}
		for rendered < bodyH {
			b.WriteString(m.fillLine("", w, TokenBgCanvas) + "\n")
			rendered++
		}
	}

	b.WriteString(m.ruleW(w) + "\n")
	b.WriteString(footerStr + "\n")
	return b.String()
}
