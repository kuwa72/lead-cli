package inbox

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/muesli/termenv"
)

func (m *Model) openHelp(returnMode mode) {
	m.helpReturnMode = returnMode
	m.helpOffset = 0
	m.mode = modeHelp
}

func (m Model) helpBodyHeight() int {
	h := m.height
	if h <= 0 {
		h = 24
	}
	// header(1) + top rule(1) + bottom rule(1) + footer(1) = 4 fixed rows.
	return max(1, h-4)
}

func (m Model) helpContentLines(w int) []string {
	if w <= 0 {
		w = 78
	}
	var raw []string
	keyColW := 9
	for _, a := range actionRegistry {
		if kw := cellWidth("[" + a.Key + "]"); kw > keyColW {
			keyColW = kw
		}
	}
	for gi, grp := range actionGroupOrder {
		var groupActions []actionDef
		for _, a := range actionRegistry {
			if a.Group == grp {
				groupActions = append(groupActions, a)
			}
		}
		if len(groupActions) == 0 {
			continue
		}
		if gi > 0 {
			raw = append(raw, "")
		}
		raw = append(raw, string(grp))
		for _, a := range groupActions {
			keyToken := fitLeft("["+a.Key+"]", keyColW)
			desc := a.Help
			if a.Tier >= 2 && !strings.Contains(desc, "confirm") && !strings.Contains(desc, "Confirm") {
				desc += fmt.Sprintf(" (Tier %d confirm)", a.Tier)
			}
			line := fmt.Sprintf("  %s  %s", keyToken, desc)
			raw = append(raw, line)
		}
	}
	var wrapped []string
	for _, l := range raw {
		for _, wl := range wrapCells(Sanitize(l), w) {
			wrapped = append(wrapped, wl)
		}
	}
	return wrapped
}

func (m Model) maxHelpOffset(w int) int {
	total := len(m.helpContentLines(w))
	bodyH := m.helpBodyHeight()
	if total <= bodyH {
		return 0
	}
	return total - bodyH
}

func (m *Model) scrollHelpBy(delta int) {
	w := m.screenWidth()
	maxOff := m.maxHelpOffset(w)
	m.helpOffset += delta
	if m.helpOffset < 0 {
		m.helpOffset = 0
	}
	if m.helpOffset > maxOff {
		m.helpOffset = maxOff
	}
}

func (m Model) updateHelp(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch keyString(msg) {
	case "ctrl+c":
		return m, tea.Quit
	case "esc", "q", "?":
		ret := m.helpReturnMode
		if ret != modeDetail && ret != modeLog {
			ret = modeList
		}
		m.mode = ret
		m.helpReturnMode = modeList
		m.helpOffset = 0
		if m.opts.Seen != nil {
			if err := m.opts.Seen.MarkHelpShown(); err != nil {
				m.setStatus("Error: Could not save help state. " + err.Error())
			}
		}
		return m, nil
	case "j", "down":
		m.scrollHelpBy(1)
	case "k", "up":
		m.scrollHelpBy(-1)
	case "pgdown":
		m.scrollHelpBy(m.helpBodyHeight())
	case "pgup":
		m.scrollHelpBy(-m.helpBodyHeight())
	case "ctrl+d":
		m.scrollHelpBy(max(1, m.helpBodyHeight()/2))
	case "ctrl+u":
		m.scrollHelpBy(-max(1, m.helpBodyHeight()/2))
	case "g":
		m.helpOffset = 0
	case "G":
		m.helpOffset = m.maxHelpOffset(m.screenWidth())
	}
	return m, nil
}

func (m Model) viewHelp() string {
	w := m.screenWidth()
	bodyH := m.helpBodyHeight()
	lines := m.helpContentLines(w)
	total := len(lines)

	start := m.helpOffset
	maxOff := max(0, total-bodyH)
	if start > maxOff {
		start = maxOff
	}
	if start < 0 {
		start = 0
	}
	end := min(total, start+bodyH)

	pos := fmt.Sprintf("%d-%d / %d lines", start+1, end, total)
	if total == 0 {
		pos = "0 / 0 lines"
	}
	titleText := "Inbox actions"
	gapW := max(1, w-cellWidth(titleText)-cellWidth(pos))
	if cellWidth(titleText)+1+cellWidth(pos) > w {
		titleText = truncTail(titleText, max(0, w-cellWidth(pos)-1))
		gapW = max(0, w-cellWidth(titleText)-cellWidth(pos))
	}

	var b strings.Builder
	if m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
		hdr := m.theme.Render(titleText, TokenFgEmphasis, TokenBgCanvas, true, false, false) +
			m.theme.bgPad(strings.Repeat(" ", gapW), TokenBgCanvas) +
			m.theme.Render(pos, TokenAccentPrimary, TokenBgCanvas, false, false, false)
		b.WriteString(m.fillLine(hdr, w, TokenBgCanvas) + "\n")
	} else {
		hdr := padRight(titleText+strings.Repeat(" ", gapW)+pos, w)
		b.WriteString(m.fillLine(hdr, w, TokenBgCanvas) + "\n")
	}
	b.WriteString(m.ruleW(w) + "\n")

	for i := start; i < end; i++ {
		line := lines[i]
		isHeading := false
		for _, grp := range actionGroupOrder {
			if line == string(grp) {
				isHeading = true
				break
			}
		}
		if m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
			if isHeading {
				line = m.theme.Render(line, TokenAccentPrimary, TokenBgCanvas, true, false, false)
			} else {
				line = m.theme.Render(line, TokenFgPrimary, TokenBgCanvas, false, false, false)
			}
		} else if m.theme != nil {
			line = m.theme.Render(line, TokenFgPrimary, TokenBgCanvas, false, false, false)
		}
		b.WriteString(m.fillLine(line, w, TokenBgCanvas) + "\n")
	}
	for i := end - start; i < bodyH; i++ {
		b.WriteString(m.fillLine("", w, TokenBgCanvas) + "\n")
	}

	b.WriteString(m.ruleW(w) + "\n")
	b.WriteString(m.footer() + "\n")
	return b.String()
}
