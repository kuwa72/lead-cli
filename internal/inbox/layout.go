package inbox

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"

	"github.com/kuwa72/lead-cli/internal/state"
)

// minWidth/minHeight gate the dashboard layout (docs/rfc-inbox-ux-v2.md §4).
// minListW/minPreviewW are the smallest usable widths for the list pane
// and the preview content column in split mode.
const (
	minWidth              = 60
	minHeight             = 18
	compactEmptyMaxHeight = 24
	narrowMaxWidth        = 79
	ultraWideMinWidth     = 160
	maxUltraWideTitleW    = 68
	maxReadableBodyW      = 84
	minListW              = 48
	minPreviewW           = 36
	splitResizeStep       = 4
	minResizeListW        = 30
	minResizePreviewW     = 28
)

// splitMinW is the smallest terminal width that fits both panes:
// list minimum + pane border + preview padding + preview minimum.
const splitMinW = minListW + 1 + 1 + minPreviewW

// screenWidth is the effective terminal width; 0 means "not yet known"
// (headless / unit tests) and falls back to a plain list width.
func (m Model) screenWidth() int {
	if m.width <= 0 {
		return 78
	}
	return m.width
}

// tooSmall reports whether a known terminal size is below the minimum.
// Unknown dimensions (0) never trigger the notice so headless output works.
func (m Model) tooSmall() bool {
	return (m.width > 0 && m.width < minWidth) || (m.height > 0 && m.height < minHeight)
}

// isSplit reports whether the terminal is wide enough for the split layout.
func (m Model) isSplit() bool {
	return m.width >= splitMinW && (m.height <= 0 || m.height >= minHeight)
}

// splitPaneWidths apportions a terminal of width w between the list pane
// (leftW) and the preview pane (rightW, including its 1-cell left
// padding); the pane border takes the remaining cell. The default split is
// 55:45 (52:48 at ultra-wide >= 160), clamped so neither pane shrinks below its minimum.
func splitPaneWidths(w int) (leftW, rightW int) {
	avail := w - 1 // pane border
	pct := 55
	if w >= ultraWideMinWidth {
		pct = 52
	}
	leftW = avail * pct / 100
	if leftW < minListW {
		leftW = minListW
	}
	if maxLeft := avail - (minPreviewW + 1); leftW > maxLeft {
		leftW = maxLeft
	}
	return leftW, avail - leftW
}

// splitWidths returns the active (leftW, rightW) taking user resize offset into account.
func (m Model) splitWidths(w int) (leftW, rightW int) {
	leftW, rightW = splitPaneWidths(w)
	if m.splitOffset == 0 {
		return leftW, rightW
	}
	avail := w - 1
	leftW += m.splitOffset
	minL := minResizeListW
	maxL := avail - (minResizePreviewW + 1)
	if maxL < minL {
		return splitPaneWidths(w)
	}
	if leftW < minL {
		leftW = minL
	}
	if leftW > maxL {
		leftW = maxL
	}
	return leftW, avail - leftW
}

// bodyHeight is the number of rows reserved for the list/preview body,
// assuming a one-line footer (the common case).
func (m Model) bodyHeight() int { return m.bodyHeightFor(1) }

func (m Model) fillLine(styled string, w int, bg Token) string {
	if m.theme == nil {
		return padRight(styled, w)
	}
	return m.theme.FillLine(styled, w, bg)
}

func (m Model) previewContentW(rightW int) int {
	divW := cellWidth(m.borderChar(true))
	if w := rightW - divW; w > 0 {
		return w
	}
	return 0
}

func (m Model) ruleW(w int) string {
	if w <= 0 {
		w = 78
	}
	char := "─"
	if m.theme != nil && m.theme.Mode() == ModePlain {
		char = "-"
	}
	cw := runewidth.StringWidth(char)
	if cw <= 0 {
		cw = 1
	}
	line := strings.Repeat(char, w/cw)
	if rem := w % cw; rem > 0 {
		line += strings.Repeat(" ", rem)
	}
	if m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
		return m.theme.Render(line, TokenBorderMuted, TokenBgCanvas, false, false, false)
	}
	return line
}

func cellWidth(s string) int { return lipgloss.Width(s) }

// truncTail truncates s to at most w display cells, ending with "…" when cut.
func truncTail(s string, w int) string {
	return truncTailWithEll(s, w, "…")
}

func truncTailWithEll(s string, w int, ell string) string {
	if cellWidth(s) <= w {
		return s
	}
	if w <= 0 {
		return ""
	}
	ew := runewidth.StringWidth(ell)
	if ew > w {
		return "~"
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if used+rw > w-ew {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	return b.String() + ell
}

// truncTailFor truncates s using ASCII "~" in plain/ASCII mode so widths are
// identical under both RUNEWIDTH_EASTASIAN=0 and RUNEWIDTH_EASTASIAN=1.
func (m Model) truncTailFor(s string, w int) string {
	if m.isPlain() {
		return truncTailWithEll(asciiReplace(s), w, "~")
	}
	return truncTailWithEll(s, w, "…")
}

// wrapCells breaks s into lines of at most w display cells without dropping
// characters. Full-width runes count as two cells (go-runewidth), so CJK text
// wraps at the pane width instead of being cut off.
func wrapCells(s string, w int) []string {
	if w <= 0 || cellWidth(s) <= w {
		return []string{s}
	}
	var lines []string
	var b strings.Builder
	used := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if used > 0 && used+rw > w {
			lines = append(lines, b.String())
			b.Reset()
			used = 0
		}
		b.WriteRune(r)
		used += rw
	}
	if b.Len() > 0 {
		lines = append(lines, b.String())
	}
	if len(lines) == 0 {
		return []string{""}
	}
	return lines
}

func padRight(s string, w int) string {
	if d := w - cellWidth(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
}

func padLeft(s string, w int) string {
	if d := w - cellWidth(s); d > 0 {
		return strings.Repeat(" ", d) + s
	}
	return s
}

// fitLeft truncates (with "…") and left-aligns s into w cells.
func fitLeft(s string, w int) string { return padRight(truncTail(s, w), w) }

// fitRight truncates (leading "…" is not used) and right-aligns s into w cells.
func fitRight(s string, w int) string { return padLeft(truncTail(s, w), w) }

func digits(n int) int {
	if n <= 0 {
		return 1
	}
	d := 0
	for n > 0 {
		n /= 10
		d++
	}
	return d
}

// shortAge renders the compact Updated column value ("12s"/"3m"/"2h"/"1d").
func shortAge(t, now time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// rowAge is the Updated column value. Running agents show last activity
// instead of the issue update time (issue #187): liveness at a glance in
// narrow layouts without a preview pane. Last-activity is the watchdog's
// definition (issue #216): log mtime, else started_at.
func rowAge(r Row, now time.Time) string {
	if r.Item != nil && r.Section.Kind == KindRunning {
		if last := state.LastActivity(r.Item.LogPath, r.Item.StartedAt); !last.IsZero() {
			return shortAge(last, now)
		}
	}
	if r.Item == nil {
		return "-"
	}
	return shortAge(r.Item.UpdatedAt, now)
}

// statusGlyph returns a guaranteed 1-cell ASCII state symbol safe under
// RUNEWIDTH_EASTASIAN=1.
func statusGlyph(k Kind) string {
	switch k {
	case KindBlocked:
		return "!"
	case KindNeedsReview:
		return "?"
	case KindRunning:
		return "~"
	case KindReady:
		return "+"
	case KindMerged:
		return "v"
	default:
		return "-"
	}
}

func statusGlyphToken(k Kind) Token {
	switch k {
	case KindBlocked:
		return TokenStatusError
	case KindNeedsReview:
		return TokenStatusWarning
	case KindRunning:
		return TokenStatusInfo
	case KindReady, KindMerged:
		return TokenStatusSuccess
	default:
		return TokenFgSecondary
	}
}

// isNarrow reports whether the terminal is in the 60x24 1-pane degraded tier.
func (m Model) isNarrow() bool {
	return m.width > 0 && m.width <= narrowMaxWidth
}

// listColumns holds the resolved column widths for one render pass.
type listColumns struct {
	issueW, titleW, updW, agentW, triesW, prW, statusW int
	showUpd, showAgent, showTries, showPR, showStatus  bool
	compactHeaders                                     bool
}

// listColumns resolves widths against leftW according to the active breakpoint:
//   - Narrow (60 <= w < 80): #Num + Title + Age + S (maximizes title width >= 40)
//   - Wide Split (86 <= w < 160): #Num + Title + Age + PR + S (38-46 title cells at 120)
//   - Standard (80 <= w < 86) & Ultra-Wide (w >= 160): all auxiliary columns, title clamped <= 68
func (m Model) listColumns(leftW int) listColumns {
	maxNum, maxTries, maxPR := 0, 0, 0
	for _, s := range m.sections {
		for _, it := range s.Items {
			if it.Number > maxNum {
				maxNum = it.Number
			}
			if it.Attempts > maxTries {
				maxTries = it.Attempts
			}
			if it.PRNumber > maxPR {
				maxPR = it.PRNumber
			}
		}
	}

	var c listColumns
	switch {
	case m.isNarrow():
		c = listColumns{
			issueW: 5, updW: 4, statusW: 1,
			showUpd: true, showStatus: true,
			compactHeaders: true,
		}
		if d := digits(maxNum) + 1; d > c.issueW {
			c.issueW = d
		}
	case m.isSplit() && m.width < ultraWideMinWidth:
		c = listColumns{
			issueW: 5, updW: 4, prW: 5, statusW: 1,
			showUpd: true, showPR: true, showStatus: true,
			compactHeaders: true,
		}
		if d := digits(maxNum) + 1; d > c.issueW {
			c.issueW = d
		}
		if d := digits(maxPR) + 1; d > c.prW {
			c.prW = d
		}
	default:
		c = listColumns{
			issueW: 6, updW: 7, agentW: 7, triesW: 5, prW: 6, statusW: 1,
			showUpd: true, showAgent: true, showTries: true, showPR: true, showStatus: true,
		}
		if d := digits(maxNum); d > c.issueW {
			c.issueW = d
		}
		if d := digits(maxTries); d > c.triesW {
			c.triesW = d
		}
		if d := digits(maxPR) + 1; d > c.prW {
			c.prW = d
		}
	}

	for {
		meta := 0
		if c.showUpd {
			meta += c.updW + 1
		}
		if c.showAgent {
			meta += c.agentW + 1
		}
		if c.showTries {
			meta += c.triesW + 1
		}
		if c.showPR {
			meta += c.prW + 1
		}
		if c.showStatus {
			meta += c.statusW + 1
		}
		c.titleW = leftW - (2 + c.issueW + 1 + meta)
		if c.titleW >= 20 {
			break
		}
		switch {
		case c.showAgent && c.showUpd:
			c.showUpd = false
		case c.showAgent:
			c.showAgent = false
		case c.showTries:
			c.showTries = false
		case c.showPR:
			c.showPR = false
		case c.showUpd:
			c.showUpd = false
		case c.showStatus:
			c.showStatus = false
		default:
			if c.titleW < 0 {
				c.titleW = 0
			}
			return c
		}
	}
	if m.width >= ultraWideMinWidth && c.titleW > maxUltraWideTitleW {
		c.titleW = maxUltraWideTitleW
	}
	return c
}

func (m Model) columnHeaderLine(c listColumns, leftW int) string {
	var b strings.Builder
	b.WriteString("  ") // selection column
	issueHdr := "Issue"
	updHdr := "Updated"
	if c.compactHeaders {
		issueHdr = "#Num"
		updHdr = "Age"
	}
	b.WriteString(fitRight(issueHdr, c.issueW))
	b.WriteString(" ")
	b.WriteString(fitLeft("Title", c.titleW))
	if c.showUpd {
		b.WriteString(" " + fitRight(updHdr, c.updW))
	}
	if c.showAgent {
		b.WriteString(" " + fitLeft("Agent", c.agentW))
	}
	if c.showTries {
		b.WriteString(" " + fitRight("Tries", c.triesW))
	}
	if c.showPR {
		b.WriteString(" " + fitRight("PR", c.prW))
	}
	if c.showStatus {
		b.WriteString(" " + fitRight("S", c.statusW))
	}
	plain := padRight(b.String(), leftW)
	if m.theme == nil {
		return plain
	}
	return m.theme.Render(plain, TokenFgSecondary, TokenBgCanvas, true, false, false)
}

// compactEmptySections reports whether empty sections are compressed into one
// bottom summary row to save vertical space on 60x24 / 80x24 or shorter terminals.
func (m Model) compactEmptySections() bool {
	return m.height > 0 && m.height <= compactEmptyMaxHeight
}

// renderRow renders one visible row (header, empty summary, or item) into leftW cells.
func (m Model) renderRow(r Row, c listColumns, leftW int, selected bool, now time.Time) string {
	var b strings.Builder
	if selected {
		b.WriteString("> ")
	} else {
		b.WriteString("  ")
	}
	if r.IsEmptySummary() {
		parts := make([]string, 0, len(r.EmptyKinds))
		for _, k := range r.EmptyKinds {
			parts = append(parts, fmt.Sprintf("%s(0)", k.Title()))
		}
		line := truncTail("Empty: "+strings.Join(parts, " "), max(0, leftW-2))
		plain := padRight(b.String()+line, leftW)
		if m.theme == nil {
			return plain
		}
		if selected {
			return m.theme.AccentOnSelection(plain[:2], true) + m.theme.Selected(plain[2:])
		}
		return m.theme.Render(plain, TokenFgSecondary, TokenBgCanvas, false, false, false)
	}
	if r.IsHeader() {
		s := r.Section
		mark := "▾"
		if s.Collapsed && !m.expanded && !m.hasFilterQuery() {
			mark = "▸"
		}
		count := fmt.Sprintf("(%d)", len(s.Items))
		if m.hasFilterQuery() {
			count = fmt.Sprintf("(%d/%d)", m.sectionMatchCount(s), len(s.Items))
		} else if s.Truncated {
			count = fmt.Sprintf("(%d+)", len(s.Items))
		}
		b.WriteString(mark + " " + s.Kind.Title() + " " + count)
		plain := padRight(b.String(), leftW)
		if m.theme == nil {
			return plain
		}
		if selected {
			return m.theme.AccentOnSelection(plain[:2], true) + m.theme.Selected(plain[2:])
		}
		return m.theme.SectionHeader(r.Section.Kind, plain, len(r.Section.Items) > 0)
	}
	it := *r.Item
	rawTitle := Sanitize(it.Title)
	title := rawTitle
	var badge string
	var badgeToken Token
	if it.Kind == KindRunning && it.Stage != "" {
		badge = "[" + Sanitize(it.Stage) + "]"
		badgeToken = TokenAccentPrimary
		rawTitle = m.truncTailFor(rawTitle, c.titleW-cellWidth(badge)-2)
		title = rawTitle
		if title != "" {
			title += "  "
		}
		title += badge
	} else if it.DeferredBy > 0 {
		// Deferred rows carry the reason in the title column; the note is
		// kept whole while the title yields space for it (issue #212).
		badge = fmt.Sprintf("deferred: blocked by #%d", it.DeferredBy)
		badgeToken = TokenStatusWarning
		rawTitle = m.truncTailFor(rawTitle, c.titleW-cellWidth(badge)-2)
		title = rawTitle
		if title != "" {
			title += "  "
		}
		title += badge
	} else {
		rawTitle = m.truncTailFor(rawTitle, c.titleW)
		title = rawTitle
	}
	issueCell := fitRight(fmt.Sprintf("#%d", it.Number), c.issueW)
	titleCell := padRight(m.truncTailFor(title, c.titleW), c.titleW)
	b.WriteString(issueCell)
	b.WriteString(" ")
	b.WriteString(titleCell)
	var updCell, agentCell, triesCell, prCell, statusCell string
	if c.showUpd {
		updCell = fitRight(rowAge(r, now), c.updW)
		b.WriteString(" " + updCell)
	}
	if c.showAgent {
		agent := Sanitize(it.Agent)
		if agent == "" {
			agent = "-"
		}
		agentCell = fitLeft(agent, c.agentW)
		b.WriteString(" " + agentCell)
	}
	if c.showTries {
		tries := "-"
		if it.Attempts > 0 {
			tries = fmt.Sprintf("%d", it.Attempts)
		}
		triesCell = fitRight(tries, c.triesW)
		b.WriteString(" " + triesCell)
	}
	if c.showPR {
		pr := "-"
		if it.PRNumber > 0 {
			pr = fmt.Sprintf("#%d", it.PRNumber)
		}
		prCell = fitRight(pr, c.prW)
		b.WriteString(" " + prCell)
	}
	if c.showStatus {
		statusCell = fitRight(statusGlyph(it.Kind), c.statusW)
		b.WriteString(" " + statusCell)
	}
	plain := padRight(b.String(), leftW)
	if selected && m.theme != nil {
		return m.theme.AccentOnSelection(plain[:2], true) + m.theme.Selected(plain[2:])
	}
	if m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
		var sb strings.Builder
		if badge != "" && cellWidth(rawTitle)+cellWidth(badge) <= c.titleW {
			sep := ""
			if rawTitle != "" {
				sep = "  "
			}
			used := cellWidth(rawTitle) + cellWidth(sep) + cellWidth(badge)
			pad := ""
			if c.titleW > used {
				pad = strings.Repeat(" ", c.titleW-used)
			}
			sb.WriteString(m.theme.Render("  "+issueCell+" "+rawTitle+sep, TokenFgPrimary, TokenBgCanvas, false, false, false))
			sb.WriteString(m.theme.Render(badge, badgeToken, TokenBgCanvas, true, false, false))
			if pad != "" {
				sb.WriteString(m.theme.Render(pad, TokenFgPrimary, TokenBgCanvas, false, false, false))
			}
		} else {
			sb.WriteString(m.theme.Render("  "+issueCell+" "+titleCell, TokenFgPrimary, TokenBgCanvas, false, false, false))
		}
		if c.showUpd {
			sb.WriteString(m.theme.Render(" "+updCell, TokenFgSecondary, TokenBgCanvas, false, false, false))
		}
		if c.showAgent {
			sb.WriteString(m.theme.Render(" "+agentCell, TokenFgSecondary, TokenBgCanvas, false, false, false))
		}
		if c.showTries {
			sb.WriteString(m.theme.Render(" "+triesCell, TokenFgSecondary, TokenBgCanvas, false, false, false))
		}
		if c.showPR {
			prTok := TokenFgSecondary
			if it.PRNumber > 0 {
				prTok = TokenStatusInfo
			}
			sb.WriteString(m.theme.Render(" "+prCell, prTok, TokenBgCanvas, false, false, false))
		}
		if c.showStatus {
			sb.WriteString(m.theme.Render(" "+statusCell, statusGlyphToken(it.Kind), TokenBgCanvas, true, false, false))
		}
		return m.fillLine(sb.String(), leftW, TokenBgCanvas)
	}
	if m.theme != nil {
		return m.theme.ListRow(plain, false)
	}
	return plain
}

// headerRowIndex returns the index of the section-header row for the row at
// idx, or -1 when idx itself is a header.
func (m Model) headerRowIndex(rows []Row, idx int) int {
	if idx < 0 || idx >= len(rows) || rows[idx].Section == nil {
		return -1
	}
	for i := idx; i >= 0; i-- {
		if rows[i].IsHeader() {
			if rows[i].Section == rows[idx].Section {
				return i
			}
			return -1
		}
	}
	return -1
}

// bodyLines renders the scrolled window of list rows. When the section header
// of the first visible row scrolled off, it is pinned as a sticky first line.
func (m Model) bodyLines(rows []Row, top, bodyH, leftW int, c listColumns) []string {
	if top < 0 {
		top = 0
	}
	if top > len(rows) {
		top = len(rows)
	}
	end := top + bodyH
	if end > len(rows) {
		end = len(rows)
	}
	var lines []string
	// Sticky section header: top row is an item whose header scrolled off.
	if top < len(rows) && rows[top].Item != nil {
		if hi := m.headerRowIndex(rows, top); hi >= 0 && hi < top {
			lines = append(lines, m.renderRow(rows[hi], c, leftW, false, m.now()))
		}
	}
	for i := top; i < end && len(lines) < bodyH; i++ {
		lines = append(lines, m.renderRow(rows[i], c, leftW, i == m.cursor, m.now()))
	}
	return lines
}

func (m Model) hasAnyItems() bool {
	for _, s := range m.sections {
		if len(s.Items) > 0 {
			return true
		}
	}
	return false
}

const maxPreviewLogicalLines = 2000

// previewPaneHeight is the body height the preview pane gets in split mode.
func (m Model) previewPaneHeight() int {
	return m.bodyHeightFor(strings.Count(m.footer(), "\n") + 1)
}

// previewTitleLines wraps the selected issue's title to min(w, maxReadableBodyW)
// cells without ellipsis, bounded to at most half the pane height on very short terminals.
func (m Model) previewTitleLines(w, h int) []string {
	if w <= 0 || h <= 0 || m.detail.Number == 0 {
		return nil
	}
	return m.previewCacheEntry(w, h, m.isLiveTailActive()).titleLines
}

// previewWrappedBody returns the wrapped visual lines of the active inspector tab
// for width w and body height bodyH, and whether content overflows bodyH.
func (m Model) previewWrappedBody(w, bodyH int) ([]string, bool) {
	if w <= 0 || bodyH <= 0 {
		return nil, false
	}
	row, ok := m.current()
	if !ok || row.Item == nil || m.detail.Number == 0 {
		return nil, false
	}

	wrapW := min(w, maxReadableBodyW)
	isLiveLog := m.inspectorTab == inspectorTabLog && (m.detailAgentLog != "" || row.Item.LogPath != "" || row.Item.Kind == KindRunning)

	if isLiveLog && m.logFollow && m.previewOffset == 0 && m.detailAgentLog != "" {
		return m.liveLogWrappedBody(row.Item, wrapW, bodyH)
	}

	content, more := m.previewContent(maxPreviewLogicalLines)
	var allVisual []string
	for _, l := range content {
		allVisual = append(allVisual, wrapCells(Sanitize(l), wrapW)...)
	}
	overflows := more || len(allVisual) > bodyH
	return allVisual, overflows
}

// liveLogWrappedBody wraps the running agent header and log lines, ensuring that
// at previewOffset == 0 the most recent wrapped log lines remain visible inside
// bodyH even when earlier log lines wrap across multiple rows.
func (m Model) liveLogWrappedBody(it *Item, w, bodyH int) ([]string, bool) {
	var headerVisual []string
	headerVisual = append(headerVisual, wrapCells("Agent Live Output", w)...)
	if meta := runningMetaLine(it, m.detailPrNum, m.detailPrErr, m.now()); meta != "" {
		headerVisual = append(headerVisual, wrapCells(meta, w)...)
	}
	if it.LogPath != "" {
		headerVisual = append(headerVisual, wrapCells(fmt.Sprintf("Log: %s", Sanitize(it.LogPath)), w)...)
	}

	var logVisual []string
	rawLogs := strings.Split(Sanitize(strings.ReplaceAll(m.detailAgentLog, "\r\n", "\n")), "\n")
	for _, l := range rawLogs {
		logVisual = append(logVisual, wrapCells(l, w)...)
	}

	var issueVisual []string
	if m.detail.Body != "" {
		rawIssue, _ := appendSourceBody(nil, m.detail.Body, "Issue", maxPreviewLogicalLines)
		for _, l := range rawIssue {
			issueVisual = append(issueVisual, wrapCells(Sanitize(l), w)...)
		}
	}

	totalAll := len(headerVisual) + len(logVisual) + len(issueVisual)
	if totalAll <= bodyH {
		out := append(append(headerVisual, logVisual...), issueVisual...)
		return out, false
	}

	// Reserve 1 line for "Enter: Full details" when overflowing.
	visBudget := max(1, bodyH-1)
	availForLog := visBudget - len(headerVisual)
	if availForLog > 0 && len(logVisual) > availForLog {
		trimmedLog := logVisual[len(logVisual)-availForLog:]
		out := append(headerVisual, trimmedLog...)
		return out, true
	}
	out := append(append(headerVisual, logVisual...), issueVisual...)
	return out, true
}

// maxPreviewOffset is the maximum valid visual-line scroll offset for the right pane.
func (m Model) maxPreviewOffset() int {
	if !m.isSplit() {
		return 0
	}
	row, ok := m.current()
	if !ok || row.Item == nil || m.detail.Number == 0 {
		return 0
	}
	_, rightW := m.splitWidths(m.screenWidth())
	w := m.previewContentW(rightW)
	h := m.previewPaneHeight()
	if w <= 0 || h <= 0 {
		return 0
	}
	return m.previewCacheEntry(w, h, false).maxOffset
}

// previewOverflows reports whether the selected issue's preview is taller than
// the pane, so J/K can reveal more content. Pane height and wrapped visual lines
// are resolved via renderCache so the scroll hint and previewLines agree and
// never recompute twice per frame.
func (m Model) previewOverflows() bool {
	if !m.isSplit() {
		return false
	}
	row, ok := m.current()
	if !ok || row.Item == nil || m.detail.Number == 0 {
		return false
	}
	_, rightW := m.splitWidths(m.screenWidth())
	w := m.previewContentW(rightW)
	h := m.previewPaneHeight()
	if w <= 0 || h <= 0 {
		return false
	}
	return m.previewCacheEntry(w, h, m.isLiveTailActive()).overflows
}

// previewHeader is the column-header cell above the right preview pane.
func (m Model) previewHeader() string {
	row, ok := m.current()
	if !ok || row.Item == nil || m.detail.Number == 0 {
		if !m.hasAnyItems() {
			return "Inbox Status"
		}
		return ""
	}
	prefix := ""
	if m.inspectorFocus {
		prefix = "● "
	}
	header := prefix + Sanitize(fmt.Sprintf("#%d  %s", m.detail.Number, row.Section.Kind.Title()))
	if m.previewOffset > 0 {
		header += fmt.Sprintf("  ↑ %d", m.previewOffset)
	}
	tabs := [3]string{"1:Overview", "2:Diff", "3:Log"}
	idx := m.inspectorTab
	if idx < 0 || idx >= len(tabs) {
		idx = 0
	}
	tabs[idx] = "[" + tabs[idx] + "]"
	header += "  " + strings.Join(tabs[:], " ")
	if m.inspectorTab == inspectorTabLog {
		badge, _ := m.followBadge()
		header += "  " + badge
	}
	return header
}

// fitPreviewHeader formats the right-pane header to fit within w display cells
// without overflowing the terminal width when the right pane is narrow.
func (m Model) fitPreviewHeader(w int) string {
	if w <= 0 {
		return ""
	}
	row, ok := m.current()
	if !ok || row.Item == nil || m.detail.Number == 0 {
		return fitLeft(m.previewHeader(), w)
	}
	full := m.previewHeader()
	if cellWidth(full) <= w {
		return padRight(full, w)
	}
	tabs := [3]string{"1:Overview", "2:Diff", "3:Log"}
	idx := m.inspectorTab
	if idx < 0 || idx >= len(tabs) {
		idx = 0
	}
	tabs[idx] = "[" + tabs[idx] + "]"
	tabsStr := strings.Join(tabs[:], " ")
	if m.inspectorTab == inspectorTabLog {
		badge, _ := m.followBadge()
		if cellWidth(tabsStr)+1+cellWidth(badge) <= w {
			tabsStr += " " + badge
		}
	}

	prefix := ""
	if m.inspectorFocus {
		prefix = "● "
	}
	offsetStr := ""
	if m.previewOffset > 0 {
		offsetStr = fmt.Sprintf(" ↑%d", m.previewOffset)
	}
	shortLeft := prefix + fmt.Sprintf("#%d", m.detail.Number) + offsetStr
	if cellWidth(shortLeft)+1+cellWidth(tabsStr) <= w {
		return fitLeft(shortLeft+" "+tabsStr, w)
	}
	return fitLeft(full, w)
}

// previewLines renders the selected issue's detail into at most h lines of
// width w, wrapping titles, bodies, diffs, and logs across visual lines.
func (m Model) previewLines(w, h int) []string {
	if h <= 0 || w <= 0 {
		return nil
	}
	if m.previewLoading {
		return []string{truncTail(fmt.Sprintf("Loading #%d…", m.detail.Number), w)}
	}
	if m.previewErr != nil {
		return []string{truncTail(fmt.Sprintf("Unable to load #%d. [R] Retry", m.detail.Number), w)}
	}
	row, ok := m.current()
	if !ok || row.Item == nil || m.detail.Number == 0 {
		if !m.hasAnyItems() {
			var raw []string
			raw = append(raw, "No inbox items")
			raw = append(raw, "")
			if m.repoOpenCount > 0 {
				raw = append(raw, fmt.Sprintf("Repository has %d open issue(s) on GitHub,", m.repoOpenCount))
				raw = append(raw, "but none are labeled 'needs-review' or 'blocked'.")
			} else {
				raw = append(raw, "No open issues in repository.")
			}
			raw = append(raw, "")
			raw = append(raw, "Getting started:")
			raw = append(raw, "  • Press 's' to create a new issue (AI / manual)")
			raw = append(raw, "  • Run 'lead run' in terminal to pick any open issue")
			if m.repoOpenCount > 0 {
				raw = append(raw, "  • Label existing issue to show here:")
				raw = append(raw, "    gh issue edit <n> --add-label needs-review")
			}
			raw = append(raw, "  • Press 'L' to view event log history")
			var lines []string
			for _, r := range raw {
				for _, wrapped := range wrapCells(r, w) {
					if len(lines) >= h {
						break
					}
					lines = append(lines, wrapped)
				}
			}
			for len(lines) < h {
				lines = append(lines, "")
			}
			return lines[:h]
		}
		return nil
	}

	liveTail := m.isLiveTailActive()
	entry := m.previewCacheEntry(w, h, liveTail)
	lines := append([]string(nil), entry.titleLines...)
	bodyH := h - len(entry.titleLines)
	if bodyH <= 0 {
		return lines[:h]
	}

	allVisual := entry.bodyVisual
	overflows := entry.overflows
	if !overflows && m.previewOffset == 0 && !(m.inspectorTab == inspectorTabLog && !m.logFollow) {
		lines = append(lines, allVisual...)
		for len(lines) < h {
			lines = append(lines, "")
		}
		return lines[:h]
	}

	// When scrolling or paused on 3:Log, pull the full wrapped visual lines from renderCache.
	if m.previewOffset > 0 || (m.inspectorTab == inspectorTabLog && !m.logFollow) {
		allVisual = m.previewCacheEntry(w, h, false).bodyVisual
	}

	visBudget := max(1, bodyH-1)
	offset := m.previewOffset
	maxOff := max(0, len(allVisual)-visBudget)
	if offset > maxOff {
		offset = maxOff
	}
	if offset < len(allVisual) {
		end := min(len(allVisual), offset+visBudget)
		lines = append(lines, allVisual[offset:end]...)
	}
	if len(lines) < h {
		lines = append(lines, truncTail("Enter: Full details", min(w, maxReadableBodyW)))
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	return lines[:h]
}

// scrollToCursor keeps the cursor inside the [listTop, listTop+bodyHeight)
// window. Called from Update after cursor-affecting keys and resize.
func (m *Model) scrollToCursor() {
	h := m.bodyHeight()
	rows := len(m.visible())
	maxTop := rows - h
	if maxTop < 0 {
		maxTop = 0
	}
	if m.cursor < m.listTop {
		m.listTop = m.cursor
	}
	if m.cursor >= m.listTop+h {
		m.listTop = m.cursor - h + 1
	}
	if m.listTop > maxTop {
		m.listTop = maxTop
	}
	if m.listTop < 0 {
		m.listTop = 0
	}
}

// viewTooSmall renders the size notice for terminals below 60x18.
func (m Model) viewTooSmall() string {
	w := m.screenWidth()
	h := m.height
	raw := []string{
		"lead inbox",
		"",
		"! Terminal too small",
		fmt.Sprintf("  Current: %dx%d  Min: %dx%d", m.width, m.height, minWidth, minHeight),
		"",
		"Recommended sizes:",
		"  60x24   1-pane narrow (tmux split)",
		"  80x24   standard list",
		"  120x40  2-pane split (55:45)",
		"",
		"[q] Quit",
	}
	if h > 0 && h < len(raw) {
		raw = []string{
			"lead inbox",
			"! Terminal too small",
			fmt.Sprintf("Current: %dx%d  Min: %dx%d", m.width, m.height, minWidth, minHeight),
			"Recommended: 60x24 / 80x24 / 120x40",
			"[q] Quit",
		}
	}
	var out []string
	for _, line := range raw {
		if h > 0 && len(out) >= h {
			break
		}
		line = truncTail(line, w)
		if m.theme != nil {
			tok := TokenFgPrimary
			switch {
			case strings.HasPrefix(line, "!"):
				tok = TokenStatusWarning
			case strings.HasPrefix(line, "lead inbox"):
				tok = TokenFgEmphasis
			case strings.HasPrefix(line, "[q]"):
				tok = TokenAccentPrimary
			}
			line = m.theme.Render(line, tok, TokenBgCanvas, tok == TokenFgEmphasis || tok == TokenStatusWarning, false, false)
			line = m.fillLine(line, w, TokenBgCanvas)
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n") + "\n"
}
