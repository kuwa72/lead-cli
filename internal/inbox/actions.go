package inbox

import (
	"fmt"
	"sort"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

type actionGroup string

const (
	groupMove   actionGroup = "Move"
	groupIssue  actionGroup = "Issue actions"
	groupGlobal actionGroup = "Global"
	groupLog    actionGroup = "Log Follow"
	groupDetail actionGroup = "Detail & Help"
	groupModal  actionGroup = "Modals & Input"
)

var actionGroupOrder = []actionGroup{
	groupMove,
	groupIssue,
	groupGlobal,
	groupLog,
	groupDetail,
	groupModal,
}

type actionContext string

const (
	ctxAny            actionContext = "any"
	ctxList           actionContext = "list"
	ctxListEmpty      actionContext = "list_empty"
	ctxListHeader     actionContext = "list_header"
	ctxListHeaderFull actionContext = "list_header_full"
	ctxInspectorFocus actionContext = "inspector_focus"
	ctxNeedsReview    actionContext = "needs_review"
	ctxBacklog        actionContext = "backlog"
	ctxBlocked        actionContext = "blocked"
	ctxReady          actionContext = "ready"
	ctxMerged         actionContext = "merged"
	ctxRunning        actionContext = "running"
	ctxDetail         actionContext = "detail"
	ctxLog            actionContext = "log"
	ctxHelp           actionContext = "help"
	ctxFilter         actionContext = "filter"
	ctxPalette        actionContext = "palette"
	ctxInputSend      actionContext = "input_send"
	ctxInputReject    actionContext = "input_reject"
	ctxConfirm        actionContext = "confirm"
)

type actionDef struct {
	ID             string
	Key            string
	FooterLabel    string
	Label          string
	Group          actionGroup
	Contexts       []actionContext
	Tier           int // 0=none, 1=Reversible, 2=Moderate, 3=Severe
	Help           string
	FooterGlobal   bool
	FooterPriority int
	DynamicLabel   func(m Model) string
	CanRun         func(m Model) bool
	Run            func(m *Model) tea.Cmd
}

func (a actionDef) matchesContext(ctx actionContext) bool {
	for _, c := range a.Contexts {
		if c == ctxAny || c == ctx {
			return true
		}
	}
	return false
}

func (a actionDef) footerText(m Model) string {
	label := a.FooterLabel
	if a.DynamicLabel != nil {
		label = a.DynamicLabel(m)
	}
	return fmt.Sprintf("[%s] %s", a.Key, label)
}

type footerToken struct {
	text   string
	global bool
}

var actionRegistry = []actionDef{
	// --- Move ---
	{
		ID:             "nav.move",
		Key:            "j/k",
		FooterLabel:    "Scroll",
		Label:          "Move cursor / scroll",
		Group:          groupMove,
		Contexts:       []actionContext{ctxInspectorFocus, ctxHelp},
		FooterPriority: 30,
		Help:           "Move up/down (or scroll active pane: inspector, detail, log, help)",
	},
	{
		ID:             "nav.scroll_arrows",
		Key:            "↑/↓",
		FooterLabel:    "Scroll",
		Label:          "Scroll up/down",
		Group:          groupMove,
		Contexts:       []actionContext{ctxDetail, ctxLog},
		FooterPriority: 10,
		Help:           "Move selection or scroll up/down",
	},
	{
		ID:             "nav.page",
		Key:            "PgUp/PgDn",
		FooterLabel:    "Page",
		Label:          "Page scroll",
		Group:          groupMove,
		Contexts:       []actionContext{ctxDetail, ctxHelp},
		FooterPriority: 20,
		Help:           "Scroll one page (Ctrl+u/Ctrl+d for half-page)",
	},
	{
		ID:             "nav.top_end",
		Key:            "g/G",
		Label:          "Jump to top / bottom",
		Group:          groupMove,
		Contexts:       []actionContext{ctxHelp},
		FooterLabel:    "Top/End",
		FooterPriority: 35,
		Help:           "Jump to top or bottom in help, inspector, and log views",
	},
	{
		ID:             "nav.inspector_focus",
		Key:            "Tab",
		Label:          "Toggle inspector focus",
		Group:          groupMove,
		Contexts:       []actionContext{ctxList},
		Help:           "Focus inspector pane in split view only",
		CanRun:         func(m Model) bool { return m.isSplit() && m.currentItem() != nil },
		Run: func(m *Model) tea.Cmd {
			if m.isSplit() && m.currentItem() != nil {
				m.inspectorFocus = !m.inspectorFocus
			}
			return nil
		},
	},
	{
		ID:             "nav.toggle_all",
		Key:            "z",
		FooterLabel:    "Toggle all",
		Label:          "Toggle all sections",
		Group:          groupMove,
		Contexts:       []actionContext{ctxListHeaderFull},
		FooterPriority: 20,
		Help:           "Toggle all sections expanded/collapsed",
		CanRun:         func(m Model) bool { return m.mode == modeList },
		Run: func(m *Model) tea.Cmd {
			m.inspectorFocus = false
			m.previewOffset = 0
			m.expanded = !m.expanded
			m.clampCursor()
			m.scrollToCursor()
			return m.loadPreviewForCurrent()
		},
	},
	{
		ID:             "nav.tabs",
		Key:            "1/2/3",
		FooterLabel:    "Tab",
		Label:          "Switch inspector tab",
		Group:          groupMove,
		Contexts:       []actionContext{ctxInspectorFocus},
		FooterPriority: 20,
		Help:           "Switch inspector tab (1:Overview, 2:Diff, 3:Log; or [/])",
	},
	{
		ID:       "nav.tab_overview",
		Key:      "1",
		Label:    "Inspector tab: Overview",
		Group:    groupMove,
		Contexts: []actionContext{ctxList},
		Help:     "Switch right pane to 1:Overview",
		CanRun:   func(m Model) bool { return m.isSplit() },
		Run: func(m *Model) tea.Cmd {
			m.inspectorTab = inspectorTabOverview
			m.previewOffset = 0
			return nil
		},
	},
	{
		ID:       "nav.tab_diff",
		Key:      "2",
		Label:    "Inspector tab: Diff",
		Group:    groupMove,
		Contexts: []actionContext{ctxList},
		Help:     "Switch right pane to 2:Diff",
		CanRun:   func(m Model) bool { return m.isSplit() },
		Run: func(m *Model) tea.Cmd {
			m.inspectorTab = inspectorTabDiff
			m.previewOffset = 0
			return nil
		},
	},
	{
		ID:       "nav.tab_log",
		Key:      "3",
		Label:    "Inspector tab: Log",
		Group:    groupMove,
		Contexts: []actionContext{ctxList},
		Help:     "Switch right pane to 3:Log (Follow enabled)",
		CanRun:   func(m Model) bool { return m.isSplit() },
		Run: func(m *Model) tea.Cmd {
			m.switchToLogTab()
			return nil
		},
	},
	{
		ID:       "nav.split_resize",
		Key:      "</>",
		Label:    "Resize split panes",
		Group:    groupMove,
		Contexts: []actionContext{ctxList},
		Help:     "Resize split panes (also -/+)",
	},
	{
		ID:       "nav.split_reset",
		Key:      "=",
		Label:    "Reset split panes",
		Group:    groupMove,
		Contexts: []actionContext{ctxList},
		Help:     "Reset split panes to default ratio",
		CanRun:   func(m Model) bool { return m.isSplit() && m.splitOffset != 0 },
		Run: func(m *Model) tea.Cmd {
			m.splitOffset = 0
			return nil
		},
	},
	{
		ID:       "nav.scroll_preview",
		Key:      "J/K",
		Label:    "Scroll preview pane",
		Group:    groupMove,
		Contexts: []actionContext{ctxList},
		Help:     "Scroll preview pane down/up without moving selection",
	},
	{
		ID:             "nav.toggle_section",
		Key:            "Enter",
		FooterLabel:    "Toggle",
		Label:          "Toggle section",
		Group:          groupMove,
		Contexts:       []actionContext{ctxListHeaderFull},
		FooterPriority: 10,
		Help:           "Toggle section expanded/collapsed (also Space/→/l)",
	},
	{
		ID:             "nav.expand_detail",
		Key:            "Enter",
		FooterLabel:    "Expand",
		Label:          "Expand full detail",
		Group:          groupDetail,
		Contexts:       []actionContext{ctxInspectorFocus},
		FooterPriority: 40,
		Help:           "Open full-screen detail view for selected issue",
		CanRun:         func(m Model) bool { return m.currentItem() != nil },
		Run: func(m *Model) tea.Cmd {
			if it := m.currentItem(); it != nil {
				m.detailReturnFocus = m.inspectorFocus
				return m.openDetailCmd(*it)
			}
			return nil
		},
	},
	{
		ID:             "nav.back_to_list",
		Key:            "Esc",
		FooterLabel:    "Back to list",
		Label:          "Return to list focus",
		Group:          groupModal,
		Contexts:       []actionContext{ctxInspectorFocus},
		FooterPriority: 5,
		Help:           "Return from inspector focus to the list pane",
	},
	{
		ID:             "nav.filter_apply",
		Key:            "Enter",
		FooterLabel:    "Apply",
		Label:          "Apply filter",
		Group:          groupModal,
		Contexts:       []actionContext{ctxFilter},
		FooterPriority: 10,
		Help:           "Confirm active filter and return to list navigation",
	},
	{
		ID:             "nav.filter_clear_input",
		Key:            "Ctrl+U",
		FooterLabel:    "Clear",
		Label:          "Clear input text",
		Group:          groupModal,
		Contexts:       []actionContext{ctxFilter},
		FooterPriority: 20,
		Help:           "Clear filter or palette query text",
	},
	{
		ID:             "nav.filter_select",
		Key:            "↑/↓",
		FooterLabel:    "Select",
		Label:          "Move selection",
		Group:          groupModal,
		Contexts:       []actionContext{ctxFilter, ctxPalette},
		FooterPriority: 30,
		Help:           "Move selection in filtered list or command palette",
	},
	{
		ID:             "nav.filter_exit",
		Key:            "Esc",
		FooterLabel:    "Clear & Exit",
		Label:          "Clear filter and exit",
		Group:          groupModal,
		Contexts:       []actionContext{ctxFilter},
		FooterPriority: 40,
		Help:           "Clear filter query and restore full list",
	},
	{
		ID:             "nav.palette_run",
		Key:            "Enter",
		FooterLabel:    "Run",
		Label:          "Run selected command",
		Group:          groupModal,
		Contexts:       []actionContext{ctxPalette},
		FooterPriority: 20,
		Help:           "Execute the selected command in the palette",
	},
	{
		ID:             "nav.palette_close",
		Key:            "Esc",
		FooterLabel:    "Close",
		Label:          "Close palette",
		Group:          groupModal,
		Contexts:       []actionContext{ctxPalette},
		FooterPriority: 30,
		Help:           "Close command palette and restore previous mode",
	},
	{
		ID:             "nav.input_send",
		Key:            "Enter",
		FooterLabel:    "Send",
		Label:          "Submit input",
		Group:          groupModal,
		Contexts:       []actionContext{ctxInputSend},
		FooterPriority: 10,
		Help:           "Submit reply or new issue",
	},
	{
		ID:             "nav.input_reject",
		Key:            "Enter",
		FooterLabel:    "Reject",
		Label:          "Proceed to reject confirmation",
		Group:          groupModal,
		Contexts:       []actionContext{ctxInputReject},
		FooterPriority: 10,
		Help:           "Continue to reject confirmation modal",
	},
	{
		ID:             "nav.input_cancel",
		Key:            "Esc",
		FooterLabel:    "Cancel",
		Label:          "Cancel input",
		Group:          groupModal,
		Contexts:       []actionContext{ctxInputSend, ctxInputReject},
		FooterPriority: 20,
		Help:           "Cancel active input",
	},
	{
		ID:             "nav.confirm_yes",
		Key:            "y",
		FooterLabel:    "Confirm",
		Label:          "Confirm action",
		Group:          groupModal,
		Contexts:       []actionContext{ctxConfirm},
		FooterPriority: 10,
		Help:           "Confirm the pending action",
	},
	{
		ID:             "nav.confirm_no",
		Key:            "N/Esc",
		FooterLabel:    "Cancel",
		Label:          "Cancel action",
		Group:          groupModal,
		Contexts:       []actionContext{ctxConfirm},
		FooterPriority: 20,
		Help:           "Cancel (default) and return to list",
	},

	// --- Issue actions ---
	{
		ID:             "issue.open",
		Key:            "Enter",
		FooterLabel:    "Open",
		Label:          "Open issue detail",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady, ctxMerged, ctxRunning},
		FooterPriority: 10,
		Help:           "Open selected issue in full-screen detail view",
		CanRun:         func(m Model) bool { return m.currentItem() != nil },
		Run: func(m *Model) tea.Cmd {
			if it := m.currentItem(); it != nil {
				m.detailReturnFocus = m.inspectorFocus
				return m.openDetailCmd(*it)
			}
			return nil
		},
	},
	{
		ID:             "issue.approve",
		Key:            "a",
		FooterLabel:    "Approve",
		Label:          "Approve issue (ready)",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxNeedsReview, ctxBacklog},
		Tier:           1,
		FooterPriority: 20,
		Help:           "Approve needs-review/backlog (ready + wake dispatcher)",
		CanRun: func(m Model) bool {
			it := m.currentItem()
			return it != nil && (it.Kind == KindNeedsReview || it.Kind == KindBacklog)
		},
		Run: func(m *Model) tea.Cmd {
			it := m.currentItem()
			if it == nil {
				return nil
			}
			_, cmd := m.approveOrOverride(*it)
			return cmd
		},
	},
	{
		ID:             "issue.override",
		Key:            "a",
		FooterLabel:    "Override",
		Label:          "Override blocked issue / merge",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxBlocked},
		Tier:           3,
		FooterPriority: 20,
		Help:           "Override & merge blocked issue (Tier 3 confirm if guardrail)",
		CanRun: func(m Model) bool {
			it := m.currentItem()
			return it != nil && it.Kind == KindBlocked && m.opts.OverrideBlocked != nil
		},
		Run: func(m *Model) tea.Cmd {
			it := m.currentItem()
			if it == nil {
				return nil
			}
			_, cmd := m.approveOrOverride(*it)
			return cmd
		},
	},
	{
		ID:       "issue.edit_approve",
		Key:      "e",
		Label:    "Edit then approve",
		Group:    groupIssue,
		Contexts: []actionContext{ctxNeedsReview},
		Tier:     1,
		Help:     "Edit needs-review issue body in $EDITOR then approve",
		CanRun: func(m Model) bool {
			it := m.currentItem()
			return it != nil && it.Kind == KindNeedsReview && strings.TrimSpace(m.opts.Editor) != ""
		},
		Run: func(m *Model) tea.Cmd {
			it := m.currentItem()
			if it == nil {
				return nil
			}
			gh := m.opts.Gh
			return func() tea.Msg {
				iss, err := gh.View(bgCtx(), it.Number)
				return editBodyMsg{issue: iss, err: err}
			}
		},
	},
	{
		ID:             "issue.reply",
		Key:            "t",
		FooterLabel:    "Reply",
		Label:          "Reply / comment on issue",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady},
		Tier:           1,
		FooterPriority: 30,
		Help:           "Reply/comment on any issue (redraft/re-ready)",
		CanRun:         func(m Model) bool { return m.currentItem() != nil },
		Run: func(m *Model) tea.Cmd {
			it := m.currentItem()
			if it == nil {
				return nil
			}
			return m.startReplyInput(*it)
		},
	},
	{
		ID:             "issue.reject",
		Key:            "x",
		FooterLabel:    "Reject",
		Label:          "Reject / close issue",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxReady},
		Tier:           2,
		FooterPriority: 20,
		Help:           "Reject / close any label-driven issue (reason + [y/N] confirm)",
		CanRun: func(m Model) bool {
			it := m.currentItem()
			return it != nil && it.Kind.IsIssueQueue()
		},
		Run: func(m *Model) tea.Cmd {
			it := m.currentItem()
			if it == nil {
				return nil
			}
			return m.startRejectInput(*it)
		},
	},
	{
		ID:             "issue.peek",
		Key:            "p",
		FooterLabel:    "Peek",
		Label:          "Peek agent log in pager",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxBlocked, ctxRunning},
		FooterPriority: 40,
		Help:           "Open agent log in $PAGER (running or blocked agents only)",
		CanRun: func(m Model) bool {
			it := m.currentItem()
			return it != nil && (it.Kind == KindRunning || it.Kind == KindBlocked) && it.LogPath != ""
		},
		Run: func(m *Model) tea.Cmd {
			it := m.currentItem()
			if it == nil {
				return nil
			}
			_, cmd := m.peekItem(*it)
			return cmd
		},
	},
	{
		ID:             "issue.stop",
		Key:            "d",
		FooterLabel:    "Stop",
		Label:          "Stop running agent",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxRunning},
		Tier:           2,
		FooterPriority: 20,
		Help:           "Stop running agent process ([y/N] confirm)",
		CanRun: func(m Model) bool {
			it := m.currentItem()
			return it != nil && it.Kind == KindRunning && m.opts.Stop != nil
		},
		Run: func(m *Model) tea.Cmd {
			it := m.currentItem()
			if it == nil {
				return nil
			}
			_, cmd := m.confirmStopAgent(*it)
			return cmd
		},
	},
	{
		ID:             "issue.browse",
		Key:            "o",
		FooterLabel:    "Browser",
		Label:          "Open issue in browser",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxReady, ctxRunning, ctxDetail},
		FooterPriority: 45,
		Help:           "Open selected issue in default web browser",
		CanRun:         func(m Model) bool { return m.currentItem() != nil },
		Run: func(m *Model) tea.Cmd {
			if it := m.currentItem(); it != nil {
				return m.openBrowserCmd(*it)
			}
			return nil
		},
	},
	{
		ID:             "issue.mark_seen",
		Key:            "c",
		FooterLabel:    "Mark seen",
		Label:          "Mark merged issue as seen",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxMerged},
		Tier:           1,
		FooterPriority: 30,
		Help:           "Mark merged issue as seen (5s :undo toast)",
		CanRun: func(m Model) bool {
			it := m.currentItem()
			return it != nil && it.Kind == KindMerged && m.opts.Seen != nil
		},
		Run: func(m *Model) tea.Cmd {
			if it := m.currentItem(); it != nil {
				return m.markItemSeen(*it)
			}
			return nil
		},
	},
	{
		ID:             "issue.mark_all_seen",
		Key:            "C",
		FooterLabel:    "Mark all seen",
		Label:          "Mark all Merged as read",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxMerged},
		Tier:           2,
		FooterPriority: 32,
		Help:           "Mark all visible unread Merged issues as read ([y/N] confirm, 5s :undo)",
		CanRun: func(m Model) bool {
			return !m.inspectorFocus && m.opts.Seen != nil && len(m.visibleUnreadMergedNumbers()) > 0
		},
		Run: func(m *Model) tea.Cmd {
			_, cmd := m.confirmMarkAllMergedSeen()
			return cmd
		},
	},
	{
		ID:       "issue.undo_seen",
		Key:      ":undo",
		Label:    "Undo mark as read",
		Group:    groupIssue,
		Contexts: []actionContext{ctxMerged},
		Tier:     1,
		Help:     "Restore the last read/bulk-read merged issue(s) to unread (5s window)",
		CanRun: func(m Model) bool {
			return m.canUndoSeen()
		},
		Run: func(m *Model) tea.Cmd {
			return m.undoMarkSeen()
		},
	},
	{
		ID:             "issue.report_bug",
		Key:            "n",
		FooterLabel:    "Report bug",
		Label:          "Report follow-up bug",
		Group:          groupIssue,
		Contexts:       []actionContext{ctxMerged},
		Tier:           1,
		FooterPriority: 20,
		Help:           "File follow-up bug via spec AI (merged marked seen)",
		CanRun: func(m Model) bool {
			return m.currentItem() != nil && m.opts.Say != nil
		},
		Run: func(m *Model) tea.Cmd {
			if it := m.currentItem(); it != nil {
				return m.startReportBugInput(*it)
			}
			return nil
		},
	},

	// --- Global ---
	{
		ID:             "issue.new",
		Key:            "s",
		FooterLabel:    "New",
		Label:          "New issue",
		Group:          groupGlobal,
		Contexts:       []actionContext{ctxListEmpty, ctxListHeader, ctxListHeaderFull},
		Tier:           1,
		FooterPriority: 30,
		Help:           "New issue (creation setting; !prefix toggles direct/AI)",
		CanRun:         func(m Model) bool { return m.mode == modeList },
		Run: func(m *Model) tea.Cmd {
			return m.startNewIssueInput()
		},
	},
	{
		ID:             "filter.open",
		Key:            "/",
		FooterLabel:    "Filter",
		Label:          "Live filter issues",
		Group:          groupGlobal,
		Contexts:       []actionContext{ctxListEmpty, ctxListHeader, ctxListHeaderFull, ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady, ctxMerged, ctxRunning},
		FooterGlobal:   true,
		FooterPriority: 50,
		Help:           "Live filter by #, title, section, agent, or PR number",
		CanRun:         func(m Model) bool { return m.mode == modeList },
		Run: func(m *Model) tea.Cmd {
			return m.openFilter()
		},
	},
	{
		ID:       "filter.clear",
		Key:      "Esc",
		Label:    "Clear active filter",
		Group:    groupGlobal,
		Contexts: []actionContext{ctxList},
		Help:     "Clear active filter and restore all issues",
		CanRun:   func(m Model) bool { return m.hasFilterQuery() },
		Run: func(m *Model) tea.Cmd {
			m.clearFilter()
			return m.setStatus("Filter cleared")
		},
	},
	{
		ID:             "palette.open",
		Key:            ":",
		FooterLabel:    "Palette",
		Label:          "Open command palette",
		Group:          groupGlobal,
		Contexts:       []actionContext{ctxListEmpty, ctxListHeader, ctxListHeaderFull, ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady, ctxMerged, ctxRunning, ctxDetail},
		FooterGlobal:   true,
		FooterPriority: 55,
		Help:           "Open command palette (fuzzy search; also Ctrl+P)",
		CanRun:         func(m Model) bool { return false }, // already inside palette
	},
	{
		ID:       "log.open",
		Key:      "L",
		Label:    "Open event log history",
		Group:    groupGlobal,
		Contexts: []actionContext{ctxList},
		Help:     "Event log history overlay (latest shown in bottom ticker)",
		CanRun:   func(m Model) bool { return true },
		Run: func(m *Model) tea.Cmd {
			m.openLogView()
			return nil
		},
	},
	{
		ID:             "settings.open",
		Key:            ",",
		FooterLabel:    "Settings",
		Label:          "Settings",
		Group:          groupGlobal,
		Contexts:       []actionContext{ctxListEmpty, ctxListHeader, ctxListHeaderFull, ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady, ctxMerged, ctxRunning},
		FooterGlobal:   true,
		FooterPriority: 80,
		Help:           "Open settings modal (configure agent, mode, issue creation)",
		CanRun:         func(m Model) bool { return true },
		Run: func(m *Model) tea.Cmd {
			m.mode = modeSettings
			return nil
		},
	},
	{
		ID:             "config.cycle_mode",
		Key:            "m",
		FooterLabel:    "Mode",
		Label:          "Toggle agent mode",
		Group:          groupGlobal,
		Contexts:       []actionContext{ctxListEmpty, ctxListHeader, ctxListHeaderFull, ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady, ctxMerged, ctxRunning},
		Tier:           2,
		FooterGlobal:   true,
		FooterPriority: 60,
		DynamicLabel:   func(m Model) string { return "Mode: " + m.AgentMode() },
		Help:           "Cycle mode (batch/dangerous/interactive; dangerous confirms)",
		CanRun:         func(m Model) bool { return true },
		Run: func(m *Model) tea.Cmd {
			_, cmd := m.cycleAgentMode()
			return cmd
		},
	},
	{
		ID:             "config.cycle_agent",
		Key:            "g",
		FooterLabel:    "Agent",
		Label:          "Toggle active agent",
		Group:          groupGlobal,
		Contexts:       []actionContext{ctxListEmpty, ctxListHeader, ctxListHeaderFull, ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady, ctxMerged, ctxRunning},
		Tier:           1,
		FooterGlobal:   true,
		FooterPriority: 70,
		DynamicLabel:   func(m Model) string { return "Agent: " + m.Agent() },
		Help:           "Cycle active agent (agy/claude/codex/devin/opencode/gemini)",
		CanRun:         func(m Model) bool { return true },
		Run: func(m *Model) tea.Cmd {
			m.agent = nextAgent(m.Agent())
			m.notifyConfigChange()
			return m.setStatus(fmt.Sprintf("Agent: %s", m.agent))
		},
	},
	{
		ID:       "config.agents_md",
		Key:      "r",
		Label:    "Open AGENTS.md in $EDITOR",
		Group:    groupGlobal,
		Contexts: []actionContext{ctxList},
		Help:     "Open repository AGENTS.md in $EDITOR",
		CanRun: func(m Model) bool {
			return strings.TrimSpace(m.opts.Editor) != "" && m.opts.AgentsPath != ""
		},
		Run: func(m *Model) tea.Cmd {
			_, cmd := m.openAgentsMd()
			return cmd
		},
	},
	{
		ID:       "list.reload",
		Key:      "R",
		Label:    "Reload inbox",
		Group:    groupGlobal,
		Contexts: []actionContext{ctxList},
		Help:     "Reload issues and clear conflict/error state",
		CanRun:   func(m Model) bool { return true },
		Run: func(m *Model) tea.Cmd {
			m.previewOffset = 0
			m.conflictIssue = 0
			m.loading = true
			m.status = ""
			return m.loadCmd()
		},
	},
	{
		ID:             "help.open",
		Key:            "?",
		FooterLabel:    "Help",
		Label:          "Help (scrollable)",
		Group:          groupGlobal,
		Contexts:       []actionContext{ctxListEmpty, ctxListHeader, ctxListHeaderFull, ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady, ctxMerged, ctxRunning, ctxInspectorFocus, ctxDetail, ctxLog},
		FooterGlobal:   true,
		FooterPriority: 90,
		Help:           "Open scrollable help (Esc, q, or ? to close)",
		CanRun:         func(m Model) bool { return true },
		Run: func(m *Model) tea.Cmd {
			m.openHelp(m.mode)
			return nil
		},
	},
	{
		ID:       "app.back",
		Key:      "Esc",
		Label:    "Step back",
		Group:    groupGlobal,
		Contexts: []actionContext{ctxAny},
		Help:     "Step back (close modal/filter/focus; never quits root)",
	},
	{
		ID:             "app.quit",
		Key:            "q",
		FooterLabel:    "Quit",
		Label:          "Quit inbox",
		Group:          groupGlobal,
		Contexts:       []actionContext{ctxListEmpty, ctxListHeader, ctxListHeaderFull, ctxNeedsReview, ctxBacklog, ctxBlocked, ctxReady, ctxMerged, ctxRunning},
		FooterGlobal:   true,
		FooterPriority: 100,
		Help:           "Close overlay/focus, or quit root (confirm if pending ops)",
		CanRun:         func(m Model) bool { return true },
		Run: func(m *Model) tea.Cmd {
			_, cmd := m.requestQuit()
			return cmd
		},
	},
	{
		ID:       "app.force_quit",
		Key:      "Ctrl+C",
		Label:    "Quit immediately",
		Group:    groupGlobal,
		Contexts: []actionContext{ctxAny},
		Help:     "Quit immediately from any mode",
	},

	// --- Log Follow ---
	{
		ID:             "log.follow_resume",
		Key:            "f/G",
		FooterLabel:    "Follow",
		Label:          "Resume log follow (jump to latest)",
		Group:          groupLog,
		Contexts:       []actionContext{ctxLog},
		FooterPriority: 20,
		Help:           "Resume FOLLOW mode and jump to latest in 3:Log / Event Log",
		CanRun: func(m Model) bool {
			return m.mode == modeLog || m.inspectorTab == inspectorTabLog
		},
		Run: func(m *Model) tea.Cmd {
			m.resumeLogFollow()
			return nil
		},
	},
	{
		ID:       "log.follow_pause",
		Key:      "k/↑/PgUp",
		Label:    "Pause log follow",
		Group:    groupLog,
		Contexts: []actionContext{ctxLog},
		Help:     "Scroll up (auto-pauses FOLLOW and counts +N new lines)",
	},
	{
		ID:             "log.close",
		Key:            "Esc/q/L",
		FooterLabel:    "Back",
		Label:          "Close event log",
		Group:          groupLog,
		Contexts:       []actionContext{ctxLog},
		FooterPriority: 100,
		Help:           "Close Event Log overlay and return to list",
	},

	// --- Detail / Help close ---
	{
		ID:             "detail.close",
		Key:            "Esc",
		FooterLabel:    "Back",
		Label:          "Back from detail",
		Group:          groupDetail,
		Contexts:       []actionContext{ctxDetail},
		FooterPriority: 100,
		Help:           "Return to list (also q / Enter; restores previous focus)",
	},
	{
		ID:             "help.close",
		Key:            "Esc/q/?",
		FooterLabel:    "Close",
		Label:          "Close help",
		Group:          groupDetail,
		Contexts:       []actionContext{ctxHelp},
		FooterPriority: 100,
		Help:           "Close help and restore previous mode",
	},
}

func findAction(id string) (actionDef, bool) {
	for _, a := range actionRegistry {
		if a.ID == id {
			return a, true
		}
	}
	return actionDef{}, false
}

func (m Model) currentFooterContext() actionContext {
	switch m.mode {
	case modeInput:
		if m.input.action == "reject" {
			return ctxInputReject
		}
		return ctxInputSend
	case modeFilter:
		return ctxFilter
	case modePalette:
		return ctxPalette
	case modeDetail:
		return ctxDetail
	case modeLog:
		return ctxLog
	case modeHelp:
		return ctxHelp
	case modeConfirm:
		return ctxConfirm
	case modeList:
		if m.inspectorFocus {
			return ctxInspectorFocus
		}
		row, ok := m.current()
		if !ok || row.IsEmptySummary() {
			return ctxListEmpty
		}
		if row.IsHeader() {
			if len(row.Section.Items) > 0 {
				return ctxListHeaderFull
			}
			return ctxListHeader
		}
		switch row.Item.Kind {
		case KindNeedsReview:
			return ctxNeedsReview
		case KindBacklog:
			return ctxBacklog
		case KindBlocked:
			return ctxBlocked
		case KindReady:
			return ctxReady
		case KindMerged:
			return ctxMerged
		case KindRunning:
			return ctxRunning
		}
	}
	return ctxListEmpty
}

func (m Model) footerEntries() []footerToken {
	ctx := m.currentFooterContext()
	var matched []actionDef
	for _, a := range actionRegistry {
		if a.FooterLabel == "" {
			continue
		}
		if a.matchesContext(ctx) {
			matched = append(matched, a)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		return matched[i].FooterPriority < matched[j].FooterPriority
	})
	tokens := make([]footerToken, 0, len(matched))
	for _, a := range matched {
		tokens = append(tokens, footerToken{
			text:   a.footerText(m),
			global: a.FooterGlobal,
		})
	}
	return tokens
}

func (m Model) footerTokens() []string {
	entries := m.footerEntries()
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.text
	}
	return out
}
