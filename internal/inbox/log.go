package inbox

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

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
}

func (m Model) updateLog(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		m.mode = modeList
		return m, nil
	case tea.KeyUp:
		if m.logOffset > 0 {
			m.logOffset--
		}
		return m, nil
	case tea.KeyDown:
		if m.logOffset < len(m.logs)-1 {
			m.logOffset++
		}
		return m, nil
	case tea.KeyRunes:
		switch string(msg.Runes) {
		case "q", "L":
			m.mode = modeList
			return m, nil
		case "k":
			if m.logOffset > 0 {
				m.logOffset--
			}
			return m, nil
		case "j":
			if m.logOffset < len(m.logs)-1 {
				m.logOffset++
			}
			return m, nil
		case "?":
			m.helpReturnMode = modeLog
			m.mode = modeHelp
			return m, nil
		}
	}
	return m, nil
}

func (m Model) viewLog() string {
	var b strings.Builder
	w := m.screenWidth()
	b.WriteString(m.headerLine(w) + "\n")
	title := m.fillLine("Event Log & Status History", w, TokenBgCanvas)
	if m.theme != nil {
		title = m.fillLine(m.theme.Render("Event Log & Status History", TokenFgPrimary, TokenBgCanvas, true, false, false), w, TokenBgCanvas)
	}
	b.WriteString(title + "\n")
	b.WriteString(m.ruleW(w) + "\n")

	footerStr := m.footer()
	footerLines := strings.Count(footerStr, "\n") + 1
	// Fixed rows: header(1) + title(1) + top rule(1) + bottom rule(1) + footer.
	bodyH := 10
	if m.height > 0 {
		bodyH = max(1, m.height-4-footerLines)
	}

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
		start := m.logOffset
		if start > len(m.logs)-bodyH {
			start = max(0, len(m.logs)-bodyH)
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
