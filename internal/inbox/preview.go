package inbox

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/kuwa72/lead-cli/internal/ledger"
	"github.com/kuwa72/lead-cli/internal/logtail"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/review"
	"github.com/kuwa72/lead-cli/internal/state"
)

// previewSnapshot is the complete data shown in a preview or detail pane.
type previewSnapshot struct {
	issue         ports.Issue
	prNumber      int
	prBody        string
	prErr         bool
	comments      []ports.Comment
	commentsErr   bool
	prComments    []ports.Comment
	agentLog      string
	logSummary    logtail.Summary
	hasLogSummary bool
	prDiff        string
	prDiffErr     bool
	// fetchedAt bounds how long the in-session snapshot is reused (issue #263).
	fetchedAt time.Time
}

// applySnapshot updates the model's current detail fields from a snapshot.
func (m *Model) applySnapshot(s previewSnapshot) {
	newLines := countLogLines(s.agentLog)
	if m.detail.Number != 0 && m.detail.Number == s.issue.Number && m.inspectorTab == inspectorTabLog && !m.logFollow {
		if newLines > m.previewLogLines {
			m.logNewSincePause += newLines - m.previewLogLines
		}
	}
	m.previewLogLines = newLines
	m.detail = s.issue
	m.detailPrNum = s.prNumber
	m.detailPrBody = s.prBody
	m.detailPrErr = s.prErr
	m.detailComments = s.comments
	m.detailCommentsErr = s.commentsErr
	m.detailPrComments = s.prComments
	m.detailAgentLog = s.agentLog
	m.detailLogSummary = s.logSummary
	m.detailHasLogSummary = s.hasLogSummary
	m.detailPrDiff = s.prDiff
	m.detailPrDiffErr = s.prDiffErr
	m.bumpDataRev()
}

// cacheSnapshot stores a snapshot so returning to the same issue is instant.
func (m *Model) cacheSnapshot(number int, s previewSnapshot) {
	if m.previewCache == nil {
		m.previewCache = make(map[int]previewSnapshot)
	}
	if s.fetchedAt.IsZero() {
		s.fetchedAt = m.now()
	}
	m.previewCache[number] = s
}

// cachedSnapshot returns the cached snapshot and true if it exists and is
// still within the preview TTL.
func (m *Model) cachedSnapshot(number int) (previewSnapshot, bool) {
	if m.previewCache == nil {
		return previewSnapshot{}, false
	}
	s, ok := m.previewCache[number]
	if !ok {
		return previewSnapshot{}, false
	}
	if !s.fetchedAt.IsZero() && m.now().Sub(s.fetchedAt) > m.previewTTL() {
		return previewSnapshot{}, false
	}
	return s, true
}

// previewTTL is the preview cache lifetime, shared by memory and disk entries.
func (m Model) previewTTL() time.Duration {
	if m.opts.PreviewCache != nil && m.opts.PreviewCache.TTL > 0 {
		return m.opts.PreviewCache.TTL
	}
	return DefaultPreviewTTL
}

// diskSnapshot returns the fresh disk-cached detail for an issue (issue #263).
func (m Model) diskSnapshot(number int) (PreviewCacheEntry, bool) {
	if m.opts.PreviewCache == nil {
		return PreviewCacheEntry{}, false
	}
	return m.opts.PreviewCache.Load(number)
}

// issueChanged reports whether a freshly fetched issue differs from the loaded preview.
func (m Model) issueChanged(fresh ports.Issue) bool {
	if m.detail.Number == 0 || m.detail.Number != fresh.Number || m.previewLoading || m.previewErr != nil {
		return false
	}
	if !m.detail.UpdatedAt.IsZero() && !fresh.UpdatedAt.IsZero() && !m.detail.UpdatedAt.Equal(fresh.UpdatedAt) {
		return true
	}
	if strings.TrimSpace(m.detail.State) != strings.TrimSpace(fresh.State) {
		return true
	}
	if strings.TrimSpace(m.detail.Body) != strings.TrimSpace(fresh.Body) {
		return true
	}
	return false
}

// mergeIssue updates the loaded detail with the freshly fetched issue fields
// while keeping cached comments/PR data intact.
func mergeIssue(old, fresh ports.Issue) ports.Issue {
	old.Number = fresh.Number
	old.Title = fresh.Title
	old.Body = fresh.Body
	old.State = fresh.State
	old.UpdatedAt = fresh.UpdatedAt
	if fresh.BlockedReason != "" {
		old.BlockedReason = fresh.BlockedReason
	}
	return old
}

// previewDelayCmd schedules a preview fetch after the configured debounce.
func (m Model) previewDelayCmd(it Item, req int) tea.Cmd {
	d := m.opts.PreviewDelay
	if d <= 0 {
		return func() tea.Msg { return previewDelayMsg{req: req, item: it} }
	}
	return tea.Tick(d, func(t time.Time) tea.Msg { return previewDelayMsg{req: req, item: it} })
}

// previewLoadCmd fetches the issue body, comments, and linked PR body.
// A fresh disk-cached detail is rendered without calling gh issue view
// (issue #263); PR body/diff are always fetched.
func (m Model) previewLoadCmd(it Item, req int) tea.Cmd {
	gh := m.opts.Gh
	store := m.opts.PreviewCache
	repo := m.opts.Repo
	return func() tea.Msg {
		ctx := context.Background()
		var (
			iss         ports.Issue
			comments    []ports.Comment
			commentsErr bool
			cached      bool
			warn        string
		)
		if store != nil {
			if entry, ok := store.Load(it.Number); ok {
				iss, comments, cached = entry.Issue, entry.Comments, true
			}
		}
		if !cached {
			fresh, err := gh.View(ctx, it.Number)
			switch {
			case err == nil:
				iss = fresh
			case it.Kind == KindRunning:
				iss = ports.Issue{Number: it.Number, Title: it.Title, State: "OPEN"}
			default:
				entry, ok := PreviewCacheEntry{}, false
				if store != nil {
					entry, ok = store.LoadStale(it.Number)
				}
				if !ok {
					return previewMsg{req: req, item: it, err: err}
				}
				iss, comments, cached = entry.Issue, entry.Comments, true
				warn = fmt.Sprintf("Unable to refresh #%d: %v", it.Number, err)
			}
			if !cached {
				got, cerr := gh.IssueComments(ctx, it.Number)
				if cerr != nil {
					commentsErr = true
				} else {
					comments = got
				}
				if err == nil && !commentsErr && store != nil {
					if iss.BlockedReason == "" {
						iss.BlockedReason = extractBlockedReason(iss.Body)
					}
					if serr := store.Save(PreviewCacheEntry{
						Repo:     repo,
						Number:   it.Number,
						Issue:    iss,
						Comments: comments,
					}); serr != nil {
						warn = serr.Error()
					}
				}
			}
		}
		if iss.BlockedReason == "" {
			iss.BlockedReason = extractBlockedReason(iss.Body)
		}
		snap := previewSnapshot{issue: iss, prNumber: it.PRNumber, comments: comments, commentsErr: commentsErr}
		if it.LogPath != "" {
			snap.agentLog = readLogTail(it.LogPath, 100)
			if sum, err := logtail.Summarize(it.LogPath); err == nil {
				snap.logSummary = sum
				snap.hasLogSummary = true
			}
		}
		if it.PRNumber > 0 {
			body, err := gh.PrBody(ctx, it.PRNumber)
			if err != nil {
				snap.prErr = true
			} else {
				snap.prBody = body
			}
			diff, err := gh.PrDiff(ctx, it.PRNumber)
			if err != nil {
				snap.prDiffErr = true
			} else {
				snap.prDiff = diff
			}
			if prComments, err := gh.PrComments(ctx, it.PRNumber); err == nil {
				snap.prComments = prComments
			}
		}
		return previewMsg{req: req, item: it, snapshot: snap, warn: warn}
	}
}

// readLogTail reads up to maxLines recent lines from path safely.
func readLogTail(path string, maxLines int) string {
	if path == "" || maxLines <= 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil || stat.Size() == 0 {
		return ""
	}

	const maxBytes = 64 * 1024
	offset := int64(0)
	if stat.Size() > maxBytes {
		offset = stat.Size() - maxBytes
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return ""
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	text := string(data)
	if offset > 0 {
		if idx := strings.IndexByte(text, '\n'); idx != -1 {
			text = text[idx+1:]
		}
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

// loadPreviewForCurrent starts an async preview fetch for the selected item.
func (m *Model) loadPreviewForCurrent() tea.Cmd {
	row, ok := m.current()
	if !ok || row.IsHeader() {
		m.detail = ports.Issue{}
		m.detailPrNum, m.detailPrBody, m.detailOffset = 0, "", 0
		m.detailPrErr, m.detailComments, m.detailCommentsErr = false, nil, false
		m.detailPrComments = nil
		m.detailAgentLog = ""
		m.detailLogSummary = logtail.Summary{}
		m.detailHasLogSummary = false
		m.detailPrDiff = ""
		m.detailPrDiffErr = false
		m.previewOffset = 0
		m.previewLoading = false
		m.previewErr = nil
		m.selectedIssue = 0
		m.bumpDataRev()
		return nil
	}
	it := *row.Item
	if it.Number != m.selectedIssue {
		m.logFollow = true
		m.logNewSincePause = 0
		m.previewLogLines = 0
	}
	m.selectedIssue = it.Number
	m.previewReq++
	req := m.previewReq
	if snap, ok := m.cachedSnapshot(it.Number); ok {
		m.applySnapshot(snap)
		m.previewLoading = false
		m.previewErr = nil
	} else if entry, ok := m.diskSnapshot(it.Number); ok {
		// Render the saved detail immediately; the delayed load still runs to
		// pick up PR body/diff (issue #263).
		snap := previewSnapshot{issue: entry.Issue, prNumber: it.PRNumber, comments: entry.Comments}
		if it.LogPath != "" {
			snap.agentLog = readLogTail(it.LogPath, 100)
			if sum, err := logtail.Summarize(it.LogPath); err == nil {
				snap.logSummary = sum
				snap.hasLogSummary = true
			}
		}
		m.applySnapshot(snap)
		m.previewLoading = false
		m.previewErr = nil
	} else {
		m.detail = ports.Issue{Number: it.Number, Title: it.Title, State: "OPEN"}
		m.detailPrNum, m.detailPrBody, m.detailOffset = 0, "", 0
		m.detailPrErr, m.detailComments, m.detailCommentsErr = false, nil, false
		m.detailPrComments = nil
		m.detailAgentLog = ""
		m.detailLogSummary = logtail.Summary{}
		m.detailHasLogSummary = false
		m.detailPrDiff = ""
		m.detailPrDiffErr = false
		m.previewOffset = 0
		m.previewLoading = true
		m.previewErr = nil
		m.bumpDataRev()
	}
	return m.previewDelayCmd(it, req)
}

// restoreSelection keeps the cursor on the previously selected issue number after reload.
func (m *Model) restoreSelection(old Row) {
	rows := m.visible()
	if old.IsHeader() {
		// If the old section was empty this was the initial load; focus the first item.
		if len(old.Section.Items) == 0 {
			m.focusFirstItem()
			return
		}
		for i, r := range rows {
			if r.IsHeader() && r.Section.Kind == old.Section.Kind {
				m.cursor = i
				m.selectedIssue = 0
				return
			}
		}
		m.focusFirstItem()
		return
	}
	if old.Item == nil || old.Section == nil {
		m.focusFirstItem()
		return
	}
	n := old.Item.Number
	oldKind := old.Section.Kind

	// Try to find the exact issue by number across all sections, including
	// collapsed ones, so the cursor follows an issue that moved sections
	// on reload (e.g. approve moves needs-review -> backlog, issue #184).
	// The target section is expanded so the moved issue is visible.
	for i := range m.sections {
		for _, it := range m.sections[i].Items {
			if it.Number == n {
				m.expandForItem(m.sections[i].Kind)
				m.cursor = m.rowIndex(m.sections[i].Kind, n)
				m.selectedIssue = n
				return
			}
		}
	}

	// Not found: fall back to the next item in the same section, then previous.
	oldSectionIdx := -1
	for i, s := range m.sections {
		if s.Kind == oldKind {
			oldSectionIdx = i
			break
		}
	}
	if oldSectionIdx >= 0 && len(m.sections[oldSectionIdx].Items) > 0 {
		items := m.sections[oldSectionIdx].Items
		// Locate the old position; the next or previous surviving item is the fallback.
		oldPos := -1
		for i, it := range items {
			if it.Number == n {
				oldPos = i
				break
			}
		}
		if oldPos < 0 {
			oldPos = 0
		}
		if oldPos < len(items) {
			m.expandForItem(oldKind)
			m.cursor = m.rowIndex(oldKind, items[oldPos].Number)
			m.selectedIssue = items[oldPos].Number
			return
		}
		if oldPos > 0 {
			m.expandForItem(oldKind)
			m.cursor = m.rowIndex(oldKind, items[oldPos-1].Number)
			m.selectedIssue = items[oldPos-1].Number
			return
		}
	}

	// Fallback to the first real item in WIP priority order (Blocked -> Needs review -> Running -> Ready -> Merged -> Backlog).
	if m.hasAnyItems() {
		m.focusFirstItem()
		if cur, ok := m.current(); ok && cur.Item != nil {
			return
		}
	}
	// Fallback to the section header when no visible items remain.
	for i, r := range rows {
		if r.IsHeader() && r.Section.Kind == oldKind {
			m.cursor = i
			m.selectedIssue = 0
			return
		}
	}
	m.focusFirstItem()
}

// expandForItem ensures a section is visible when an item inside it is selected.
func (m *Model) expandForItem(kind Kind) {
	for i := range m.sections {
		if m.sections[i].Kind == kind {
			m.sections[i].Collapsed = false
			return
		}
	}
}

// rowIndex returns the visible row index for an issue number in a given section.
func (m Model) rowIndex(kind Kind, number int) int {
	for i, r := range m.visible() {
		if !r.IsHeader() && r.Section.Kind == kind && r.Item.Number == number {
			return i
		}
	}
	return 0
}

var blockedReasonHeading = regexp.MustCompile(`(?mi)^#{1,6}\s*(?:Blocked reason|blocked)\s*[:：-]?\s*(.*)$`)

// extractBlockedReason pulls a structured stop reason from the issue body.
func extractBlockedReason(body string) string {
	m := blockedReasonHeading.FindStringSubmatchIndex(body)
	if m == nil {
		return ""
	}
	start := m[2]
	if start < 0 {
		return ""
	}
	nextHeading := regexp.MustCompile(`(?m)^#{1,6}\s`).FindStringIndex(body[start:])
	end := len(body)
	if nextHeading != nil {
		end = start + nextHeading[0]
	}
	return strings.TrimSpace(body[start:end])
}

// stripBlockedReasonSection removes any Blocked reason heading and its body
// up to the next markdown heading so Overview renders it exactly once.
func stripBlockedReasonSection(body string) string {
	if body == "" {
		return ""
	}
	nextHeadingRe := regexp.MustCompile(`(?m)^#{1,6}\s`)
	for {
		loc := blockedReasonHeading.FindStringIndex(body)
		if loc == nil {
			break
		}
		afterStart := loc[1]
		end := len(body)
		if nh := nextHeadingRe.FindStringIndex(body[afterStart:]); nh != nil {
			end = afterStart + nh[0]
		}
		body = strings.TrimRight(body[:loc[0]], " \t\r\n") + "\n\n" + strings.TrimLeft(body[end:], "\r\n")
	}
	return strings.TrimSpace(body)
}

// previewContent returns the section-specific preview lines and whether more content exists.
func (m Model) previewContent(h int) ([]string, bool) {
	row, ok := m.current()
	if !ok || row.Item == nil || h <= 0 {
		return nil, false
	}
	out := []string{}
	if m.conflictIssue != 0 && m.conflictIssue == row.Item.Number {
		out = append(out, "! Conflict: Issue updated remotely — press [R] to reload")
		if len(out) >= h {
			return out[:h], true
		}
	}
	switch m.inspectorTab {
	case inspectorTabDiff:
		return m.diffTabPreview(out, row.Item, h)
	case inspectorTabLog:
		return m.logTabPreview(out, row.Item, h)
	}
	// Hero layer: single consolidated Blocked reason + next-action hint for blocked items.
	kind := row.Item.Kind
	if kind == KindBlocked && strings.TrimSpace(m.detail.BlockedReason) != "" {
		out = append(out, "! Blocked reason")
		reasonLines, more := appendSourceBody(out, m.detail.BlockedReason, "Issue", h-len(out))
		out = reasonLines
		if more || len(out) >= h {
			return out[:min(len(out), h)], true
		}
		nextAction := "Next: [a] Override/merge (confirm)  [t] Reply  [p] Log"
		if m.isGuardrailBlocked(*row.Item) {
			nextAction = "Next: [a] Override guardrail (Tier 3 confirm)  [t] Reply  [p] Log"
		}
		out = append(out, nextAction)
		if len(out) >= h {
			return out[:h], true
		}
	}
	// Support layer: evidence, scale, review, failure, activity.
	if ev := m.evidenceSummaryLines(row.Item); len(ev) > 0 {
		out = append(out, ev...)
		if len(out) >= h {
			return out[:h], true
		}
	}
	more := false
	switch kind {
	case KindNeedsReview:
		out, more = m.reviewPreview(out, row.Item, h)
	case KindBlocked:
		out, more = m.blockedPreview(out, row.Item, h)
	case KindMerged:
		out, more = m.mergedPreview(out, row.Item, h)
	case KindRunning:
		out, more = m.runningPreviewOverview(out, row.Item, h)
	default:
		out, more = appendSourceBody(out, stripBlockedReasonSection(m.detail.Body), "Issue", h-len(out))
	}
	return out, more
}

var (
	reviewVerdictPattern  = regexp.MustCompile(`(?m)^VERDICT:\s*(\S+)`)
	reviewScenarioPattern = regexp.MustCompile(`(?m)^SCENARIOS:\s*(\d+/\d+|error)`)
	reviewBlockersPattern = regexp.MustCompile(`(?m)^BLOCKERS:\s*(\d+)`)
	reviewPrecheckPattern = regexp.MustCompile(`(?m)^PRECHECK:\s*(.+)$`)
)

func (m Model) evidenceSummaryLines(it *Item) []string {
	if it == nil {
		return nil
	}
	var lines []string

	var risks []string
	for _, lbl := range m.detail.Labels {
		if strings.HasPrefix(strings.ToLower(lbl), "risk:") {
			risks = append(risks, Sanitize(lbl))
		}
	}

	var statusParts []string
	if len(risks) > 0 {
		statusParts = append(statusParts, strings.Join(risks, ","))
	}
	if it.Stage != "" {
		statusParts = append(statusParts, "Stage: "+Sanitize(it.Stage))
	}
	if it.Attempts > 0 {
		statusParts = append(statusParts, fmt.Sprintf("Attempts: %d", it.Attempts))
	}
	if it.ConflictAttempts > 0 {
		statusParts = append(statusParts, fmt.Sprintf("Conflicts: %d", it.ConflictAttempts))
	}
	if it.DeferredBy > 0 {
		statusParts = append(statusParts, fmt.Sprintf("Deferred: #%d", it.DeferredBy))
	}

	var prReviewLines []string
	if m.detailPrNum > 0 && len(m.detailPrComments) > 0 {
		prReviewLines = reviewEvidenceLines(m.detailPrNum, m.detailPrComments)
	}

	var logSummary logtail.Summary
	hasLog := false
	if m.detailHasLogSummary {
		logSummary = m.detailLogSummary
		hasLog = true
	} else if m.detailAgentLog != "" {
		logSummary = logtail.SummarizeText(m.detailAgentLog)
		hasLog = true
	}

	var failureLine string
	var activityLine string
	if it.Kind == KindRunning || it.Kind == KindBlocked {
		errText := strings.TrimSpace(it.LastError)
		if errText == "" && hasLog {
			errText = strings.TrimSpace(logSummary.LastError)
		}
		// Avoid duplicating the consolidated Blocked reason block rendered in Hero.
		blockedReason := strings.TrimSpace(m.detail.BlockedReason)
		if it.Kind == KindBlocked && blockedReason != "" && errText == blockedReason {
			errText = ""
		}
		if errText != "" {
			outcome := ledger.OutcomeRetry
			if it.Kind == KindBlocked {
				outcome = ledger.OutcomeBlocked
			}
			reason := ledger.ClassifyFailure(outcome, errText)
			failureLine = fmt.Sprintf("Failure [%s]: %s", reason, truncateSummaryLine(Sanitize(errText), 120))
		}
		if hasLog && (logSummary.ToolCalls > 0 || logSummary.LastTool != "" || logSummary.InputTokens > 0 || logSummary.OutputTokens > 0 || logSummary.CostUSD > 0) {
			var actParts []string
			if logSummary.ToolCalls > 0 {
				actParts = append(actParts, fmt.Sprintf("tools=%d", logSummary.ToolCalls))
			}
			if logSummary.LastTool != "" {
				actParts = append(actParts, "last="+Sanitize(logSummary.LastTool))
			}
			if logSummary.LastStep != "" {
				actParts = append(actParts, fmt.Sprintf("step=%q", truncateSummaryLine(Sanitize(logSummary.LastStep), 60)))
			}
			if logSummary.InputTokens > 0 || logSummary.OutputTokens > 0 {
				actParts = append(actParts, fmt.Sprintf("tokens=%din/%dout", logSummary.InputTokens, logSummary.OutputTokens))
			}
			if logSummary.CostUSD > 0 {
				actParts = append(actParts, fmt.Sprintf("cost=$%.4f", logSummary.CostUSD))
			}
			if len(actParts) > 0 {
				activityLine = "Activity: " + strings.Join(actParts, "  ")
			}
		}
	}

	hasExtra := len(statusParts) > 0 || len(prReviewLines) > 0 || failureLine != "" || activityLine != ""
	if !hasExtra {
		return nil
	}
	statusParts = append([]string{strings.ToLower(it.Kind.Title())}, statusParts...)
	lines = append(lines, "Evidence & Status: "+strings.Join(statusParts, "  "))
	lines = append(lines, prReviewLines...)
	if failureLine != "" {
		lines = append(lines, failureLine)
	}
	if activityLine != "" {
		lines = append(lines, activityLine)
	}
	return lines
}

func reviewEvidenceLines(prNum int, comments []ports.Comment) []string {
	marker, hasMarker := review.LatestMarker(comments)
	var body string
	for i := len(comments) - 1; i >= 0; i-- {
		c := comments[i]
		if _, ok := review.LatestMarker([]ports.Comment{c}); ok ||
			strings.Contains(c.Body, "## lead review:") ||
			reviewVerdictPattern.MatchString(c.Body) {
			body = c.Body
			break
		}
	}
	if !hasMarker && body == "" {
		return nil
	}

	verdict := marker.Verdict
	if verdict == "" {
		if m := reviewVerdictPattern.FindStringSubmatch(body); m != nil {
			verdict = m[1]
		}
	}
	scenarios := marker.Scenarios
	if scenarios == "" {
		if m := reviewScenarioPattern.FindStringSubmatch(body); m != nil {
			scenarios = m[1]
		}
	}
	blockers := ""
	if m := reviewBlockersPattern.FindStringSubmatch(body); m != nil {
		blockers = m[1]
	}
	precheck := ""
	if m := reviewPrecheckPattern.FindStringSubmatch(body); m != nil {
		precheck = strings.TrimSpace(m[1])
	}

	var parts []string
	if verdict != "" {
		parts = append(parts, "verdict="+Sanitize(verdict))
	}
	if scenarios != "" {
		parts = append(parts, "scenarios="+Sanitize(scenarios))
	}
	if blockers != "" {
		parts = append(parts, "blockers="+Sanitize(blockers))
	}
	var out []string
	if len(parts) > 0 {
		out = append(out, fmt.Sprintf("Review (PR #%d): %s", prNum, strings.Join(parts, "  ")))
	}
	if precheck != "" {
		out = append(out, "Precheck: "+truncateSummaryLine(Sanitize(precheck), 120))
	}
	return out
}

func truncateSummaryLine(s string, maxRunes int) string {
	joined := strings.Join(strings.Fields(s), " ")
	runes := []rune(joined)
	if len(runes) <= maxRunes {
		return joined
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func (m Model) diffTabPreview(out []string, it *Item, h int) ([]string, bool) {
	if m.detailPrNum <= 0 {
		out = append(out, "No linked PR")
		return out, false
	}
	if m.detailPrDiffErr {
		out = append(out, fmt.Sprintf("PR diff unavailable (#%d)", m.detailPrNum))
		return out, false
	}
	if m.detailPrDiff == "" {
		out = append(out, fmt.Sprintf("PR #%d (no diff)", m.detailPrNum))
		return out, false
	}
	stats, diffLines := parseDiffStats(m.detailPrDiff)
	if len(stats) > 0 {
		out = append(out, fmt.Sprintf("Changed files (%d):", len(stats)))
		for _, st := range stats {
			if len(out) >= h {
				return out, true
			}
			out = append(out, fmt.Sprintf("  • %s (+%d, -%d)", st.name, st.additions, st.deletions))
		}
	}
	if len(diffLines) > 0 {
		if len(out) < h {
			out = append(out, fmt.Sprintf("PR Diff (#%d):", m.detailPrNum))
		}
		for _, dl := range diffLines {
			if len(out) >= h {
				return out, true
			}
			out = append(out, dl)
		}
	}
	return out, false
}

func (m Model) logTabPreview(out []string, it *Item, h int) ([]string, bool) {
	if !m.logFollow {
		out = append(out, m.pausedBannerText())
		if len(out) >= h {
			return out[:h], true
		}
	}
	if m.detailAgentLog != "" || it.LogPath != "" || it.Kind == KindRunning {
		return m.runningPreview(out, it, h)
	}
	if len(m.detailComments) > 0 {
		out = append(out, "Comments · Issue")
		for _, c := range m.detailComments {
			if len(out) >= h {
				return out, true
			}
			prefix := "Comment"
			if c.Author != "" {
				prefix = "@" + Sanitize(c.Author)
			}
			out = append(out, prefix+": "+Sanitize(c.Body))
		}
		return out, false
	}
	out = append(out, "(no log file)")
	return out, false
}

type diffFileStat struct {
	name      string
	additions int
	deletions int
}

func parseDiffStats(diff string) ([]diffFileStat, []string) {
	if diff == "" {
		return nil, nil
	}
	lines := strings.Split(strings.ReplaceAll(diff, "\r\n", "\n"), "\n")
	var stats []diffFileStat
	var curFile *diffFileStat
	var cleanedLines []string

	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			parts := strings.Fields(line)
			name := ""
			if len(parts) >= 4 {
				name = strings.TrimPrefix(parts[3], "b/")
			}
			stats = append(stats, diffFileStat{name: name})
			curFile = &stats[len(stats)-1]
			cleanedLines = append(cleanedLines, line)
		} else if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") {
			cleanedLines = append(cleanedLines, line)
		} else if strings.HasPrefix(line, "@@") {
			cleanedLines = append(cleanedLines, line)
		} else if strings.HasPrefix(line, "+") {
			if curFile != nil {
				curFile.additions++
			}
			cleanedLines = append(cleanedLines, line)
		} else if strings.HasPrefix(line, "-") {
			if curFile != nil {
				curFile.deletions++
			}
			cleanedLines = append(cleanedLines, line)
		} else {
			if line != "" {
				cleanedLines = append(cleanedLines, line)
			}
		}
	}
	return stats, cleanedLines
}

func appendLatestComments(out []string, comments []ports.Comment, budget, limit int) ([]string, bool) {
	if budget <= 0 || len(comments) == 0 || limit <= 0 {
		return out, false
	}
	start := len(comments) - limit
	if start < 0 {
		start = 0
	}
	out = append(out, "Latest comments")
	budget--
	for i := len(comments) - 1; i >= start; i-- {
		if budget <= 0 {
			return out, true
		}
		c := comments[i]
		prefix := "Comment"
		if c.Author != "" {
			prefix = "@" + Sanitize(c.Author)
		}
		out = append(out, prefix+": "+truncateSummaryLine(Sanitize(c.Body), 100))
		budget--
	}
	return out, false
}

func (m Model) reviewPreview(out []string, it *Item, h int) ([]string, bool) {
	if m.detailPrNum > 0 && m.detailPrDiff != "" {
		stats, _ := parseDiffStats(m.detailPrDiff)
		if len(stats) > 0 {
			out = append(out, fmt.Sprintf("Changed files (%d):", len(stats)))
			for _, st := range stats {
				if len(out) >= h {
					return out, true
				}
				out = append(out, fmt.Sprintf("  • %s (+%d, -%d)", st.name, st.additions, st.deletions))
			}
		}
		if len(out) < h {
			out = append(out, fmt.Sprintf("PR #%d — [2] Diff to inspect full diff", m.detailPrNum))
		}
		if len(out) >= h {
			return out, true
		}
	} else if m.detailPrNum > 0 && m.detailPrDiffErr {
		out = append(out, fmt.Sprintf("PR diff unavailable (#%d)", m.detailPrNum))
		if len(out) >= h {
			return out, true
		}
	}
	var more bool
	if m.detail.Body != "" {
		out, more = appendSourceBody(out, stripBlockedReasonSection(m.detail.Body), "Issue", h-len(out))
		if more {
			return out, true
		}
	}
	return appendLatestComments(out, m.detailComments, h-len(out), 2)
}

func (m Model) blockedPreview(out []string, it *Item, h int) ([]string, bool) {
	if strings.TrimSpace(m.detail.BlockedReason) == "" {
		if len(m.detailComments) > 0 {
			out, more := appendLatestComments(out, m.detailComments, h-len(out), 2)
			if more {
				return out, true
			}
			if remaining := h - len(out); remaining > 0 {
				meta := runningMetaLine(it, m.detailPrNum, m.detailPrErr, m.now())
				if meta != "" {
					out = append(out, meta)
				}
			}
			if remaining := h - len(out); remaining > 0 {
				return appendSourceBody(out, stripBlockedReasonSection(m.detail.Body), "Issue", remaining)
			}
			return out, false
		} else if m.detailCommentsErr {
			out = append(out, "Comments unavailable")
		} else {
			out = append(out, "No comments")
		}
	}
	if remaining := h - len(out); remaining > 0 {
		meta := runningMetaLine(it, m.detailPrNum, m.detailPrErr, m.now())
		if meta != "" {
			out = append(out, meta)
		}
	}
	if remaining := h - len(out); remaining > 0 {
		var more bool
		out, more = appendSourceBody(out, stripBlockedReasonSection(m.detail.Body), "Issue", remaining)
		if more {
			return out, true
		}
	}
	if strings.TrimSpace(m.detail.BlockedReason) != "" && h-len(out) > 0 {
		return appendLatestComments(out, m.detailComments, h-len(out), 2)
	}
	return out, false
}

func (m Model) runningPreviewOverview(out []string, it *Item, h int) ([]string, bool) {
	meta := runningMetaLine(it, m.detailPrNum, m.detailPrErr, m.now())
	if meta != "" {
		out = append(out, meta)
		if len(out) >= h {
			return out, true
		}
	}
	out = append(out, "Next: [3] Log to inspect live output  [d] Stop (confirm)")
	if len(out) >= h {
		return out, true
	}
	if m.detail.Body != "" {
		var more bool
		out, more = appendSourceBody(out, stripBlockedReasonSection(m.detail.Body), "Issue", h-len(out))
		if more {
			return out, true
		}
	}
	return appendLatestComments(out, m.detailComments, h-len(out), 2)
}

func (m Model) mergedPreview(out []string, it *Item, h int) ([]string, bool) {
	remaining := h - len(out)
	if m.detailPrNum > 0 {
		if m.detailPrErr {
			out = append(out, fmt.Sprintf("PR details unavailable (#%d)", m.detailPrNum))
			remaining--
		} else if m.detailPrBody != "" {
			source := fmt.Sprintf("PR #%d", m.detailPrNum)
			lines, more := appendSourceBody(out, m.detailPrBody, source, remaining)
			out = lines
			if more {
				return out, true
			}
			remaining = h - len(out)
		} else {
			out = append(out, fmt.Sprintf("PR #%d (no body)", m.detailPrNum))
			remaining--
		}
	} else {
		out = append(out, "No linked PR")
		remaining--
	}
	if remaining > 0 {
		lines, more := appendSourceBody(out, m.detail.Body, "Issue", remaining)
		out = lines
		if more {
			return out, true
		}
	}
	return out, false
}

func (m Model) runningPreview(out []string, it *Item, h int) ([]string, bool) {
	out = append(out, "Agent Live Output")
	meta := runningMetaLine(it, m.detailPrNum, m.detailPrErr, m.now())
	if meta != "" {
		out = append(out, meta)
	}
	if it.LogPath != "" {
		out = append(out, fmt.Sprintf("Log: %s", Sanitize(it.LogPath)))
	}
	remaining := h - len(out)
	if remaining <= 0 {
		return out, true
	}
	if m.detailAgentLog != "" {
		logLines := strings.Split(Sanitize(strings.ReplaceAll(m.detailAgentLog, "\r\n", "\n")), "\n")
		if len(logLines) > remaining {
			logLines = logLines[len(logLines)-remaining:]
			out = append(out, logLines...)
			return out, true
		}
		out = append(out, logLines...)
		remaining = h - len(out)
	} else if it.LogPath != "" {
		if _, err := os.Stat(it.LogPath); os.IsNotExist(err) {
			out = append(out, "(log file not found)")
		} else {
			out = append(out, "(log is empty)")
		}
		remaining--
	} else {
		out = append(out, "(no log file)")
		remaining--
	}
	if remaining > 0 && m.detail.Body != "" {
		lines, more := appendSourceBody(out, m.detail.Body, "Issue", remaining)
		return lines, more
	}
	return out, false
}

func runningMetaLine(it *Item, prNum int, prErr bool, now time.Time) string {
	parts := []string{}
	if it.Agent != "" {
		parts = append(parts, fmt.Sprintf("Agent: %s", Sanitize(it.Agent)))
	}
	if it.Attempts > 0 {
		parts = append(parts, fmt.Sprintf("×%d", it.Attempts))
	}
	if age := relAge(it.StartedAt, now); age != "" {
		parts = append(parts, fmt.Sprintf("Elapsed: %s", age))
	}
	if last := state.LastActivity(it.LogPath, it.StartedAt); !last.IsZero() {
		if last.After(now) {
			last = now
		}
		parts = append(parts, fmt.Sprintf("Active: %s ago", relAge(last, now)))
	}
	if prNum > 0 {
		if prErr {
			parts = append(parts, fmt.Sprintf("PR details unavailable (#%d)", prNum))
		} else {
			parts = append(parts, fmt.Sprintf("Phase: PR #%d", prNum))
		}
	} else {
		parts = append(parts, "Phase: implementing")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "   ")
}

// appendSourceBody splits body into paragraphs, attributes headings to source,
// and returns up to budget lines. more is true when content was truncated.
func appendSourceBody(out []string, body, source string, budget int) ([]string, bool) {
	if budget <= 0 {
		return out, body != ""
	}
	body = Sanitize(strings.ReplaceAll(body, "\r\n", "\n"))
	var more bool
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			continue
		}
		if budget <= 0 {
			more = true
			break
		}
		if h := headingText(line); h != "" {
			out = append(out, fmt.Sprintf("%s · %s", h, source))
		} else {
			out = append(out, line)
		}
		budget--
	}
	return out, more
}

var headingPattern = regexp.MustCompile(`^(#{1,6})\s*(.+)$`)

func headingText(line string) string {
	m := headingPattern.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[2])
}

// detailContent builds the full-screen scrollable content for the selected issue.
// Full-screen content preserves raw headings for readability; source attribution
// is shown in the compact preview pane instead.
func (m Model) detailContent() string {
	if m.detail.Number == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s  [%s]\n\n", m.detail.Number, m.detail.Title, m.detail.State)
	if m.conflictIssue != 0 && m.conflictIssue == m.detail.Number {
		b.WriteString("! Conflict: Issue updated remotely — press [R] to reload\n\n")
	}
	if it := m.currentItem(); it != nil {
		if ev := m.evidenceSummaryLines(it); len(ev) > 0 {
			b.WriteString(strings.Join(ev, "\n"))
			b.WriteString("\n\n")
		}
	}
	if m.detail.BlockedReason != "" {
		b.WriteString("Blocked reason · Issue\n")
		b.WriteString(m.detail.BlockedReason)
		b.WriteString("\n\n")
	}
	if m.detail.Body != "" {
		b.WriteString(m.detail.Body)
		b.WriteString("\n\n")
	}
	if m.detailPrNum > 0 {
		if m.detailPrErr {
			fmt.Fprintf(&b, "## PR body · PR details unavailable (#%d)\n\n", m.detailPrNum)
		} else if m.detailPrBody != "" {
			fmt.Fprintf(&b, "## PR body · PR #%d\n", m.detailPrNum)
			b.WriteString(m.detailPrBody)
			b.WriteString("\n\n")
		} else {
			fmt.Fprintf(&b, "## PR body · PR #%d (no body)\n\n", m.detailPrNum)
		}
		if m.detailPrDiffErr {
			fmt.Fprintf(&b, "## PR diff · PR details unavailable (#%d)\n\n", m.detailPrNum)
		} else if m.detailPrDiff != "" {
			fmt.Fprintf(&b, "## PR diff · PR #%d\n\n", m.detailPrNum)
			stats, diffLines := parseDiffStats(m.detailPrDiff)
			if len(stats) > 0 {
				b.WriteString(fmt.Sprintf("Changed files (%d):\n", len(stats)))
				for _, st := range stats {
					b.WriteString(fmt.Sprintf("  • %s (+%d, -%d)\n", st.name, st.additions, st.deletions))
				}
				b.WriteString("\n")
			}
			for _, dl := range diffLines {
				b.WriteString(dl + "\n")
			}
			b.WriteString("\n")
		}
	} else {
		b.WriteString("No linked PR\n\n")
	}
	if len(m.detailComments) > 0 {
		b.WriteString("Comments\n")
		for _, c := range m.detailComments {
			prefix := "Comment"
			if c.Author != "" {
				prefix = fmt.Sprintf("Comment from @%s", c.Author)
			}
			if c.CreatedAt != "" {
				prefix += " · " + c.CreatedAt
			}
			b.WriteString(prefix + "\n")
			b.WriteString(c.Body)
			b.WriteString("\n\n")
		}
	} else if m.detailCommentsErr {
		b.WriteString("Comments unavailable\n\n")
	}
	if it := m.currentItem(); it != nil && (it.Kind == KindRunning || it.Kind == KindBlocked) {
		meta := runningMetaLine(it, m.detailPrNum, m.detailPrErr, m.now())
		if meta != "" {
			b.WriteString("Running info\n")
			b.WriteString(meta)
			b.WriteString("\n\n")
		}
		if it.Kind == KindRunning && m.detailAgentLog != "" {
			b.WriteString("Agent Live Output\n")
			b.WriteString(m.detailAgentLog)
			b.WriteString("\n\n")
		}
	}
	return Sanitize(strings.TrimRight(b.String(), "\n"))
}

func (m Model) currentItem() *Item {
	r, ok := m.current()
	if !ok || r.IsHeader() {
		return nil
	}
	return r.Item
}
