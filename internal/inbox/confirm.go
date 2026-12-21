package inbox

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"
)

type confirmTier int

const (
	confirmTierModerate confirmTier = 2 // Tier 2: [y/N]
	confirmTierSevere   confirmTier = 3 // Tier 3: Severe (guardrail override + protected files + audit warning)
)

type confirmState struct {
	tier      confirmTier
	title     string
	details   []string
	files     []string
	onConfirm func(m *Model) tea.Cmd
}

func (m *Model) openConfirm(cs confirmState) {
	m.confirm = cs
	m.mode = modeConfirm
}

func (m Model) updateConfirm(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch keyString(msg) {
	case "ctrl+c":
		return m, tea.Quit
	case "y", "Y":
		onConfirm := m.confirm.onConfirm
		m.confirm = confirmState{}
		m.mode = modeList
		if onConfirm != nil {
			cmd := onConfirm(&m)
			return m, cmd
		}
		return m, nil
	case "n", "N", "enter", "esc", "q":
		m.confirm = confirmState{}
		m.mode = modeList
		return m, m.setStatus("Canceled")
	}
	return m, nil
}

// modalBox renders a centered, theme-compliant single-border modal dialog using
// Lipgloss v1 inner-width calculation (Width includes Padding, excludes Border).
func modalBox(th *Theme, width, height, boxWidth int, borderToken Token, renderBody func(innerW int) string) string {
	if th == nil {
		th = NewTheme(ModeTerminal, termenv.ANSI, nil)
	}
	plain := th.Mode() == ModePlain || th.Profile() == termenv.Ascii
	borderGlyphW := runewidth.StringWidth("│")
	if plain {
		borderGlyphW = 1
	}
	if width < boxWidth+4 {
		boxWidth = max(40, width-4)
	}
	if width > 0 && boxWidth > width {
		boxWidth = width
	}
	innerW := max(20, boxWidth-4-2*borderGlyphW)
	content := renderBody(innerW)

	border := lipgloss.RoundedBorder()
	if plain {
		border = lipgloss.Border{
			Top: "-", Bottom: "-", Left: "|", Right: "|",
			TopLeft: "+", TopRight: "+", BottomLeft: "+", BottomRight: "+",
		}
	}
	boxStyle := th.renderer.NewStyle().BorderStyle(border).Padding(1, 2).Width(innerW + 4)
	if col := th.tokenColor(borderToken); col != nil {
		boxStyle = boxStyle.BorderForeground(col)
	}
	if col := th.tokenColor(TokenBgSurface); col != nil {
		boxStyle = boxStyle.Background(col).BorderBackground(col)
	}
	box := boxStyle.Render(content)
	if plain {
		box = asciiReplace(Sanitize(box))
	}

	var placeOpts []lipgloss.WhitespaceOption
	if col := th.tokenColor(TokenBgCanvas); col != nil {
		placeOpts = append(placeOpts, lipgloss.WithWhitespaceBackground(col))
	}
	if height <= 0 {
		return box
	}
	out := lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, box, placeOpts...)
	if plain {
		out = asciiReplace(Sanitize(out))
	}
	lines := strings.Split(out, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	return strings.Join(lines, "\n")
}

func (m Model) viewConfirm() string {
	th := m.theme
	if th == nil {
		th = NewTheme(ModeTerminal, termenv.ANSI, nil)
	}
	tier := m.confirm.tier
	if tier == 0 {
		tier = confirmTierModerate
	}
	borderTok := TokenStatusWarning
	tierLabel := "Tier 2: Moderate"
	titlePrefix := "? "
	confirmLabel := "[y] Confirm"
	if tier == confirmTierSevere {
		borderTok = TokenStatusError
		tierLabel = "Tier 3: Severe"
		titlePrefix = "! "
		confirmLabel = "[y] Override and execute"
	}

	return modalBox(th, m.screenWidth(), m.height, 74, borderTok, func(innerW int) string {
		var b strings.Builder
		heading := fmt.Sprintf("%s%s (%s)", titlePrefix, Sanitize(m.confirm.title), tierLabel)
		for _, line := range wrapCells(heading, innerW) {
			b.WriteString(th.Render(line, borderTok, TokenBgSurface, true, false, false))
			b.WriteString("\n")
		}
		if len(m.confirm.details) > 0 {
			b.WriteString("\n")
			for _, d := range m.confirm.details {
				for _, line := range wrapCells(Sanitize(d), innerW) {
					b.WriteString(th.Render(line, TokenFgPrimary, TokenBgSurface, false, false, false))
					b.WriteString("\n")
				}
			}
		}
		if len(m.confirm.files) > 0 {
			b.WriteString("\n")
			fileTok := TokenFgPrimary
			prefix := "  • "
			if tier == confirmTierSevere {
				fileTok = TokenStatusError
				prefix = "  ! "
			}
			for _, f := range m.confirm.files {
				for _, line := range wrapCells(prefix+Sanitize(f), innerW) {
					b.WriteString(th.Render(line, fileTok, TokenBgSurface, tier == confirmTierSevere, false, false))
					b.WriteString("\n")
				}
			}
		}
		if tier == confirmTierSevere {
			b.WriteString("\n")
			warn := "This overrides automatic protection and is recorded in the audit log."
			for _, line := range wrapCells(warn, innerW) {
				b.WriteString(th.Render(line, TokenStatusWarning, TokenBgSurface, false, false, false))
				b.WriteString("\n")
			}
		}
		b.WriteString("\n")
		choices := fmt.Sprintf("%s    [N] Cancel (default)", confirmLabel)
		for _, line := range wrapCells(choices, innerW) {
			b.WriteString(th.Render(line, TokenFgEmphasis, TokenBgSurface, true, false, false))
			b.WriteString("\n")
		}
		return strings.TrimRight(b.String(), "\n")
	})
}

var (
	protectedParensRe = regexp.MustCompile(`(?i)protected files?\s*\(([^)]+)\)`)
	protectedFilePathRe = regexp.MustCompile(`(?:\bAGENTS\.md\b|\.(?:agents|claude|devin|serena)/[^\s,)'"` + "`" + `]+)`)
)

func extractProtectedFiles(texts ...string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(strings.Trim(s, "`'\".,;:"))
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, t := range texts {
		if t == "" {
			continue
		}
		for _, m := range protectedParensRe.FindAllStringSubmatch(t, -1) {
			for _, part := range strings.Split(m[1], ",") {
				add(part)
			}
		}
		for _, m := range protectedFilePathRe.FindAllString(t, -1) {
			add(m)
		}
	}
	sort.Strings(out)
	return out
}

func isProtectedPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "AGENTS.md" || strings.HasSuffix(p, "/AGENTS.md") {
		return true
	}
	for _, prefix := range []string{".agents/", ".claude/", ".devin/", ".serena/"} {
		if strings.HasPrefix(p, prefix) || strings.Contains(p, "/"+prefix) {
			return true
		}
	}
	return false
}
