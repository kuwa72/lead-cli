package inbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"

	"github.com/kuwa72/lead-cli/internal/dispatch"
	"github.com/kuwa72/lead-cli/internal/landing"
	"github.com/kuwa72/lead-cli/internal/ledger"
	"github.com/kuwa72/lead-cli/internal/logtail"
	"github.com/kuwa72/lead-cli/internal/notify"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/projinit"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/state"
)

// Options wires the inbox to its collaborators. Only Gh is required.
type Options struct {
	Gh    ports.GhClient
	Store *state.Store // nil = no local sections
	Seen  *SeenStore   // nil = no read-state tracking
	Shell Shell        // nil = TeaShell
	// Editor is $EDITOR (may carry flags: "code --wait"). Empty disables e/r.
	Editor string
	// AgentsPath is the repository's AGENTS.md for the r key.
	AgentsPath string
	// InRepo reports that the working directory is inside a git
	// repository. Together with AgentsPath it drives the "not enabled"
	// project notice (issue #182); false disables the notice.
	InRepo bool
	// Repo is "owner/name" for the header (cosmetic).
	Repo string
	// Refresh > 0 reloads the sections periodically (interactive mode only).
	Refresh time.Duration
	Now     func() time.Time
	// Say turns a one-liner into needs-review issues via the spec AI
	// (`lead say`, issue #94) and returns a human summary. followUp > 0
	// files a real-device-regression follow-up referencing that issue (inbox n key).
	// Nil disables s/n.
	Say func(ctx context.Context, oneLiner string, followUp int) (string, error)
	// Redraft re-runs the spec AI on an existing needs-review issue after a
	// human reply (t key, issue #307). Nil leaves t as a plain comment.
	Redraft func(ctx context.Context, instruction string, number int) (string, error)
	// OverrideBlocked merges a guardrail-stopped or blocked PR when the human
	// presses a on a Blocked item (issue #307, #346). overrideGuardrail is
	// true only when the issue was stopped by a protected-file guardrail.
	// Nil disables a on Blocked.
	OverrideBlocked func(ctx context.Context, number int, prNumber int, overrideGuardrail bool) (string, error)
	// Stop terminates the running agent for an issue and returns a human
	// summary (`lead stop`, issue #185). Nil disables d.
	Stop func(ctx context.Context, number int) (string, error)
	// Parallel is the dispatcher's parallel limit for the header.
	// 0 means dispatch.DefaultParallel.
	Parallel int
	// RunningCount returns the dispatcher's current running count.
	// Nil falls back to counting the running section.
	RunningCount func() (int, error)
	// Wake signals the background dispatcher to run a pass immediately
	// after an inbox action readies an issue (issue #308).
	Wake func()
	// PreviewDelay is the debounce before fetching a preview after the
	// cursor moves. Interactive runs set this to 150ms; headless tests
	// leave it at zero so previews load synchronously.
	PreviewDelay time.Duration
	// Headless is set by RunHeadless to avoid blocking timers in tests.
	Headless bool
	// Theme is the LEAD_THEME environment value (empty = terminal default).
	Theme string
	// Cache is the persistent issue cache store (issue #140).
	Cache *CacheStore
	// PreviewCache persists issue details (body, state, labels, comments)
	// per repository so reselecting an issue skips gh issue view (issue #263).
	PreviewCache *PreviewCacheStore
	// Agent is the active coding agent (agy/claude/codex/devin/opencode/gemini).
	Agent string
	// AgentMode is the active agent dispatch mode (batch/dangerous/interactive).
	AgentMode string
	// OnConfigChange is invoked when the user toggles Agent or AgentMode via keyboard.
	OnConfigChange func(agent, mode string)
	// IssueCreation controls the default behavior of 's' (direct vs ai).
	IssueCreation string
	// NotifyDisabled starts the inbox with notifications off (issue #189).
	NotifyDisabled bool
	// OnSettingsChange is invoked when user modifies any setting (issueCreation, agent, mode).
	OnSettingsChange func(cfg Config)
	// Notifier sends desktop/terminal notifications on milestone events (issue #145).
	Notifier notify.Notifier
	// StartupNotice is recorded to the event log at startup so warnings
	// that would otherwise only reach stderr (e.g. a dispatch Preflight
	// failure) stay visible in the always-on log pane (issue #196).
	// Multi-line text is split into one entry per line.
	StartupNotice string
}

type mode int

const (
	modeList mode = iota
	modeDetail
	modeInput
	modeConfirm
	modeHelp
	modeSettings
	modeLog
	modeFilter
	modePalette
)

const (
	inspectorTabOverview = 0
	inspectorTabDiff     = 1
	inspectorTabLog      = 2
	seenUndoTTL          = 5 * time.Second
	maxInputLines        = 3
)

type seenUndoState struct {
	numbers   []int
	expiresAt time.Time
}

type inputState struct {
	prompt       string
	text         []rune
	cursor       int
	submit       func(text string) tea.Cmd
	targetNumber int    // issue number being acted on, 0 for actions without a target (s)
	targetTitle  string // issue title for confirmation modals (reject)
	action       string // "send" or "reject"; drives the input footer
}

// Model is the bubbletea model. Construct with New.
type Model struct {
	opts Options
	// needsEnable is set once in New: the inbox runs inside a repository
	// whose AGENTS.md lacks the lead-flow managed block. It drives the
	// enable guidance line (issue #182).
	needsEnable       bool
	sections          []Section
	cursor            int
	expanded          bool
	mode              mode
	detail            ports.Issue
	detailOffset      int
	detailPrBody      string
	detailPrNum       int
	detailPrErr       bool
	detailComments      []ports.Comment
	detailCommentsErr   bool
	detailPrComments    []ports.Comment
	detailAgentLog      string
	detailLogSummary    logtail.Summary
	detailHasLogSummary bool
	detailPrDiff        string
	detailPrDiffErr     bool
	previewOffset     int
	inspectorFocus    bool
	detailReturnFocus bool
	inspectorTab      int
	splitOffset       int
	draggingSplit     bool
	previewSnapshot   previewSnapshot
	input             inputState
	confirm           confirmState
	conflictIssue     int
	status            string
	loadErr           error
	loading           bool
	refreshedAt       time.Time
	sessionSince      time.Time // loaded last_seen_at at session start; refresh uses this
	sessionStarted    bool      // true once the first load captured sessionSince
	width             int
	height            int
	listTop           int // first visible row in the scrolled list body
	listOffset        int // scroll offset for the item list
	selectedIssue     int // issue number under the cursor (0 when a header is selected)
	previewReq        int // monotonic id to discard stale preview responses
	previewLoading    bool
	previewErr        error
	previewCache      map[int]previewSnapshot
	pendingOps        map[int]bool // issue numbers with in-flight state-changing operations
	theme             *Theme       // nil-safe; set by Run/RunHeadless
	helpReturnMode    mode         // mode to restore when help is dismissed
	helpOffset        int          // scroll offset for scrollable help view
	filterQuery       string       // active filter query string
	filterInput       []rune       // editable buffer while in modeFilter
	filterCursor      int          // caret index inside filterInput
	filterActive      bool         // true when non-empty filter is applied
	paletteReturnMode mode         // mode to restore when palette closes
	paletteQuery      []rune       // search query inside command palette
	paletteCursor     int          // selected index in command palette
	paletteOffset     int          // scroll offset in command palette
	statusGen         int          // generation counter for status auto-clear
	agent             string       // active agent
	agentMode         string       // active agent mode
	issueCreation     string       // issue creation default ("direct" or "ai")
	notifyOff         bool         // notifications off (settings toggle)
	settingsCursor    int          // selected row in settings view
	knownNeedsReview  map[int]bool // tracked needs-review issues for completion notify
	knownBlocked      map[int]bool // tracked blocked issues for completion notify
	// subIssuesCache memoizes parent sub-issue lists for the session so
	// reloads do not repeat SubIssues calls (issue #212).
	subIssuesCache   map[int]ports.SubIssueList
	hasInitialLoad   bool       // suppresses notifications on initial load
	repoOpenCount    int        // total open issues in repository on GitHub
	logs             []string   // event log / status history entries
	logOffset        int        // scroll offset for log view
	logFollow        bool       // auto-follow latest lines in modeLog & 3:Log
	logNewSincePause int        // count of new lines arrived while logFollow is paused
	previewLogLines  int          // line count of last seen detailAgentLog for 3:Log delta tracking
	dataRev          int          // monotonic revision bumped on data/state changes for renderCache
	renderCache      *renderCache // memoizes previewContent + wrapCells across View() calls
	caret            *caretSync   // hardware-cursor target while modeInput/modeFilter renders (issue #160)
	seenUndo         seenUndoState
}

// Messages.
type (
	loadedMsg struct {
		sections      []Section
		err           error
		sessionSince  time.Time
		repoOpenCount int
	}
	doneMsg struct {
		status      string
		err         error
		refresh     bool
		number      int   // issue number the operation targeted, for pendingOps tracking
		undoNumbers []int // newly confirmed merged issue numbers eligible for 5s :undo
		clearUndo   bool  // clears any active seenUndo entry (after :undo runs)
	}
	detailMsg struct {
		issue       ports.Issue
		prNumber    int
		prBody      string
		prErr       bool
		prDiff      string
		prDiffErr   bool
		comments    []ports.Comment
		commentsErr bool
		err         error
	}
	previewMsg struct {
		req      int
		item     Item
		snapshot previewSnapshot
		err      error
		// warn reports a refresh failure while snapshot still holds the last
		// good detail (issue #263).
		warn string
	}
	previewDelayMsg struct {
		req  int
		item Item
	}
	approvalCheckMsg struct {
		number     int
		issue      ports.Issue
		editedBody string // non-empty for the edit-then-approve flow
	}
	editBodyMsg struct {
		issue ports.Issue
		err   error
	}
	editedMsg struct {
		number int
		body   string
		err    error
	}
	tickMsg        time.Time
	statusClearMsg struct {
		gen int
	}
)

// New builds the model; call Init (or Run/RunHeadless) to load data.
func New(opts Options) Model {
	if opts.Shell == nil {
		opts.Shell = TeaShell{}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Parallel <= 0 {
		opts.Parallel = dispatch.DefaultParallel
	}
	var initialSections []Section
	var initialStatus string
	if opts.Cache != nil {
		if cache, err := opts.Cache.Load(); err == nil && cache != nil {
			var wfs []state.Workflow
			if opts.Store != nil {
				wfs, _ = opts.Store.List()
			}
			openNums := make(map[int]bool, len(cache.OpenNumbers))
			for _, n := range cache.OpenNumbers {
				openNums[n] = true
			}
			initialSections = Build(cache.Review, cache.Blocked, cache.Merged, nil, wfs, BuildOptions{
				Repo:        opts.Repo,
				OpenNumbers: openNums,
				OpenIssues:  cache.OpenIssues,
				Ready:       cache.Ready,
			})
			initialStatus = "cached"
		}
	}
	if initialSections == nil {
		initialSections = Build(nil, nil, nil, nil, nil)
	}
	if opts.Notifier == nil {
		opts.Notifier = notify.New(notify.Options{})
	}
	m := Model{
		opts:             opts,
		sections:         initialSections,
		status:           initialStatus,
		loading:          true,
		needsEnable:      projectUnconfigured(opts),
		previewCache:     make(map[int]previewSnapshot),
		pendingOps:       make(map[int]bool),
		knownNeedsReview: make(map[int]bool),
		knownBlocked:     make(map[int]bool),
		subIssuesCache:   make(map[int]ports.SubIssueList),
		theme:            NewTheme(ModeTerminal, termenv.Ascii, nil),
		agent:            opts.Agent,
		agentMode:        opts.AgentMode,
		issueCreation:    opts.IssueCreation,
		notifyOff:        opts.NotifyDisabled,
		logFollow:        true,
		renderCache:      newRenderCache(),
		caret:            &caretSync{},
	}
	if m.agent == "" {
		m.agent = "agy"
	}
	if m.agentMode == "" {
		m.agentMode = "batch"
	}
	if m.issueCreation == "" {
		m.issueCreation = IssueCreationDirect
	}
	if opts.Seen != nil {
		shown, err := opts.Seen.HelpShown()
		if err == nil && !shown {
			m.mode = modeHelp
		}
	}
	if opts.Repo != "" {
		m.addLog(fmt.Sprintf("Started lead inbox for %s", opts.Repo))
	} else {
		m.addLog("Started lead inbox")
	}
	if opts.StartupNotice != "" {
		for _, line := range strings.Split(opts.StartupNotice, "\n") {
			if strings.TrimSpace(line) != "" {
				m.addLog(strings.TrimSpace(line))
			}
		}
	}
	m.focusFirstItem()
	return m
}

// Init implements tea.Model.
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.loadCmd()}
	if m.opts.Refresh > 0 {
		cmds = append(cmds, m.tickCmd())
	}
	return tea.Batch(cmds...)
}

func (m Model) tickCmd() tea.Cmd {
	return tea.Tick(m.opts.Refresh, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// Agent returns the currently selected coding agent.
func (m Model) Agent() string {
	if m.agent == "" {
		return "agy"
	}
	return m.agent
}

// AgentMode returns the currently selected agent dispatch mode.
func (m Model) AgentMode() string {
	if m.agentMode == "" {
		return "batch"
	}
	return m.agentMode
}

var availableAgentModes = []string{"batch", "dangerous", "interactive"}
var availableAgents = []string{"agy", "claude", "codex", "devin", "opencode", "gemini"}

func nextAgentMode(cur string) string {
	for i, mode := range availableAgentModes {
		if mode == cur {
			return availableAgentModes[(i+1)%len(availableAgentModes)]
		}
	}
	return availableAgentModes[0]
}

func nextAgent(cur string) string {
	for i, ag := range availableAgents {
		if ag == cur {
			return availableAgents[(i+1)%len(availableAgents)]
		}
	}
	return availableAgents[0]
}

func (m Model) loadCmd() tea.Cmd {
	opts := m.opts
	return func() tea.Msg {
		ctx := context.Background()

		var loadErr error
		var seen *SeenState
		if opts.Seen != nil {
			var err error
			seen, err = opts.Seen.Load()
			if err != nil {
				loadErr = err
				seen = &SeenState{}
			}
		}
		if seen == nil {
			seen = &SeenState{}
		}

		// sessionSince is the loaded last_seen_at for this session; refresh
		// reuses it so merged items stay visible until the next session.
		sessionSince := m.sessionSince
		if !m.sessionStarted && sessionSince.IsZero() {
			sessionSince = seen.LastSeenAt
			// Mark the session open so the next session starts from now.
			if opts.Seen != nil {
				seen.LastSeenAt = opts.Now()
				if err := opts.Seen.Save(seen); err != nil {
					loadErr = err
				}
			}
		}

		review, err := opts.Gh.ListByLabel(ctx, LabelNeedsReview)
		if err != nil {
			return loadedMsg{err: err}
		}
		blocked, err := opts.Gh.ListByLabel(ctx, LabelBlocked)
		if err != nil {
			return loadedMsg{err: err}
		}
		ready, err := opts.Gh.ListByLabel(ctx, LabelReady)
		if err != nil {
			return loadedMsg{err: err}
		}
		orderedReady := dispatch.OrderReady(ready, m.cachedSubIssues(ctx))
		var wfs []state.Workflow
		var landings map[int]landing.State
		if opts.Store != nil {
			if wfs, err = opts.Store.List(); err != nil {
				return loadedMsg{err: err}
			}
			if ls, lerr := landing.List(filepath.Dir(opts.Store.Path)); lerr == nil {
				landings = make(map[int]landing.State, len(ls))
				for _, l := range ls {
					landings[l.Issue] = l
				}
			}
		}

		// Build uses the sessionSince (not the updated last_seen_at) so the
		// current session keeps seeing merges that happened at or after the
		// time the inbox opened. Pass zero time to ListMergedSince so closed
		// issues from before sessionSince still sync zombie workflows, while
		// Build's FilterUnseenMerged filters the Merged section by sessionSince.
		buildSeen := &SeenState{LastSeenAt: sessionSince, Confirmed: seen.Confirmed}
		var merged []ports.MergedIssue
		if merged, err = opts.Gh.ListMergedSince(ctx, time.Time{}); err != nil {
			return loadedMsg{err: err}
		}

		var openCount int
		var openNumbers map[int]bool
		var openIssuesList []ports.IssueSummary
		mergedNumbers := make(map[int]bool, len(merged))
		for _, m := range merged {
			mergedNumbers[m.Number] = true
		}
		if openIssues, err := opts.Gh.ListOpen(ctx); err == nil {
			openCount = len(openIssues)
			openIssuesList = openIssues
			if len(openIssues) > 0 {
				openNumbers = make(map[int]bool, len(openIssues)+len(review)+len(blocked)+len(orderedReady))
				for _, iss := range openIssues {
					openNumbers[iss.Number] = true
				}
				for _, iss := range review {
					openNumbers[iss.Number] = true
				}
				for _, iss := range blocked {
					openNumbers[iss.Number] = true
				}
				for _, iss := range orderedReady {
					openNumbers[iss.Number] = true
				}
			}

			// Zombie workflow sync: if an in_progress workflow in this repo is
			// merged/closed on GitHub, mark it completed in the store.
			if opts.Store != nil {
				for i, w := range wfs {
					if w.Status != state.StatusInProgress {
						continue
					}
					if opts.Repo != "" && w.Repository != "" && w.Repository != "local" && RepoSlug(w.Repository) != opts.Repo {
						continue
					}
					isClosed := mergedNumbers[w.Issue] || (openNumbers != nil && !openNumbers[w.Issue])
					if isClosed {
						w.Status = state.StatusCompleted
						wfs[i] = w
						_ = opts.Store.Upsert(w)
					}
				}
			}
		}

		sections := Build(review, blocked, merged, buildSeen, wfs, BuildOptions{
			Repo:        opts.Repo,
			Landings:    landings,
			OpenNumbers: openNumbers,
			OpenIssues:  openIssuesList,
			Ready:       orderedReady,
		})
		if loadErr == nil && opts.Cache != nil {
			var openList []int
			for n := range openNumbers {
				openList = append(openList, n)
			}
			_ = opts.Cache.Save(&IssueCache{
				Repo:        opts.Repo,
				CachedAt:    opts.Now(),
				Review:      review,
				Blocked:     blocked,
				Merged:      merged,
				OpenNumbers: openList,
				OpenIssues:  openIssuesList,
				Ready:       orderedReady,
			})
		}
		return loadedMsg{sections: sections, sessionSince: sessionSince, err: loadErr, repoOpenCount: openCount}
	}
}

// cachedSubIssues wraps GhClient.SubIssues with the session cache so
// periodic reloads do not repeat the same parent lookups (issue #212).
// Errors are not cached: a transient failure retries on the next load.
func (m Model) cachedSubIssues(ctx context.Context) func(parent int) (ports.SubIssueList, error) {
	return func(parent int) (ports.SubIssueList, error) {
		if l, ok := m.subIssuesCache[parent]; ok {
			return l, nil
		}
		l, err := m.opts.Gh.SubIssues(ctx, parent)
		if err != nil {
			return ports.SubIssueList{}, err
		}
		if m.subIssuesCache != nil {
			m.subIssuesCache[parent] = l
		}
		return l, nil
	}
}

// Row is one selectable line in the inbox: a section header, an issue, or a
// compressed empty-sections summary row.
type Row struct {
	Section    *Section
	Item       *Item
	EmptyKinds []Kind
}

func (r Row) IsHeader() bool       { return r.Item == nil && len(r.EmptyKinds) == 0 }
func (r Row) IsEmptySummary() bool { return len(r.EmptyKinds) > 0 }

// visible flattens the rows the cursor can reach.
func (m Model) visible() []Row {
	var out []Row
	if m.hasFilterQuery() {
		for i := range m.sections {
			s := &m.sections[i]
			var matchedItems []*Item
			for j := range s.Items {
				if m.itemMatchesFilter(*s, s.Items[j]) {
					matchedItems = append(matchedItems, &s.Items[j])
				}
			}
			if len(matchedItems) == 0 {
				continue
			}
			out = append(out, Row{Section: s})
			for _, it := range matchedItems {
				out = append(out, Row{Section: s, Item: it})
			}
		}
		return out
	}
	var emptyKinds []Kind
	compact := m.compactEmptySections()
	for i := range m.sections {
		s := &m.sections[i]
		if compact && len(s.Items) == 0 {
			emptyKinds = append(emptyKinds, s.Kind)
			continue
		}
		out = append(out, Row{Section: s})
		if s.Collapsed && !m.expanded {
			continue
		}
		for j := range s.Items {
			out = append(out, Row{Section: s, Item: &s.Items[j]})
		}
	}
	if len(emptyKinds) > 0 {
		out = append(out, Row{EmptyKinds: emptyKinds})
	}
	return out
}

func (m Model) current() (Row, bool) {
	rows := m.visible()
	if len(rows) == 0 {
		return Row{}, false
	}
	if m.cursor >= len(rows) {
		m.cursor = len(rows) - 1
	}
	return rows[m.cursor], true
}

func (m *Model) clampCursor() {
	n := len(m.visible())
	if m.cursor >= n {
		m.cursor = n - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
}

func (m *Model) focusFirstItem() {
	rows := m.visible()
	for _, k := range []Kind{KindBlocked, KindNeedsReview, KindRunning, KindReady, KindMerged, KindBacklog} {
		for i, r := range rows {
			if r.Item != nil && r.Section != nil && r.Section.Kind == k {
				m.cursor = i
				m.selectedIssue = r.Item.Number
				return
			}
		}
	}
	m.cursor = 0
	m.selectedIssue = 0
}

func (m *Model) toggleSection(s *Section) {
	if m.expanded {
		m.expanded = false
		for i := range m.sections {
			m.sections[i].Collapsed = false
		}
		s.Collapsed = true
		return
	}
	s.Collapsed = !s.Collapsed
}

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampCursor()
		m.scrollToCursor()
		return m, nil
	case tickMsg:
		return m, tea.Batch(m.loadCmd(), m.tickCmd())
	case statusClearMsg:
		if msg.gen == m.statusGen {
			m.status = ""
			if !m.canUndoSeen() {
				m.seenUndo = seenUndoState{}
			}
		}
		return m, nil
	case loadedMsg:
		m.loading = false
		m.loadErr = msg.err
		m.conflictIssue = 0
		m.repoOpenCount = msg.repoOpenCount
		m.bumpDataRev()
		if msg.err != nil && len(m.sections) > 0 {
			m.addLog("Error: " + msg.err.Error())
			cmd := m.setStatus("offline: " + msg.err.Error())
			return m, cmd
		}
		oldRow, _ := m.current()
		m.detail = ports.Issue{}
		m.detailPrNum, m.detailPrBody, m.detailOffset = 0, "", 0
		m.detailPrErr, m.detailComments, m.detailCommentsErr = false, nil, false
		m.detailAgentLog = ""
		wasRefreshed := !m.refreshedAt.IsZero()
		if msg.sections != nil {
			oldSections := m.sections
			m.sections = msg.sections
			for i := range m.sections {
				for _, old := range oldSections {
					if old.Kind == m.sections[i].Kind {
						m.sections[i].Collapsed = old.Collapsed
						break
					}
				}
			}
			m.refreshedAt = m.opts.Now()
			m.checkNotifications(msg.sections)
			m.restoreSelection(oldRow)
			m.scrollToCursor()
		}
		if !m.sessionStarted {
			m.sessionSince = msg.sessionSince
			m.sessionStarted = true
		}
		var reviewCount, blockedCount, readyCount int
		for _, s := range msg.sections {
			switch s.Kind {
			case KindNeedsReview:
				reviewCount = len(s.Items)
			case KindBlocked:
				blockedCount = len(s.Items)
			case KindReady:
				readyCount = len(s.Items)
			}
		}
		totalActive := reviewCount + blockedCount + readyCount
		var logText string
		if totalActive == 0 {
			if msg.repoOpenCount > 0 {
				logText = fmt.Sprintf("Synced 0 inbox items (%d open issues in repo without lead labels)", msg.repoOpenCount)
			} else {
				logText = "Synced 0 open issues in repo"
			}
		} else {
			logText = fmt.Sprintf("Synced %d active (%d open in repo)", totalActive, msg.repoOpenCount)
		}
		m.addLog(logText)
		if m.status == "cached" {
			m.status = ""
		}
		var statusCmd tea.Cmd
		// In headless mode, load the preview only on reloads (not on the very
		// first load) so tests that start with a key sequence do not observe a
		// preview fetch; interactive mode loads the initial preview immediately.
		if wasRefreshed || !m.opts.Headless {
			if statusCmd != nil {
				return m, tea.Batch(statusCmd, m.loadPreviewForCurrent())
			}
			return m, m.loadPreviewForCurrent()
		}
		return m, statusCmd
	case doneMsg:
		if msg.number > 0 {
			delete(m.pendingOps, msg.number)
		}
		if msg.err != nil {
			return m, m.setStatus("Error: " + msg.err.Error())
		}
		if msg.clearUndo {
			m.seenUndo = seenUndoState{}
		} else if len(msg.undoNumbers) > 0 {
			m.seenUndo = seenUndoState{
				numbers:   append([]int(nil), msg.undoNumbers...),
				expiresAt: m.now().Add(seenUndoTTL),
			}
		}
		if msg.number > 0 && msg.number == m.conflictIssue {
			m.conflictIssue = 0
			m.bumpDataRev()
		}
		cmd := m.setStatus(msg.status)
		if msg.refresh {
			if m.opts.Wake != nil {
				m.opts.Wake()
			}
			m.loading = true
			return m, tea.Batch(m.loadCmd(), cmd)
		}
		return m, cmd
	case detailMsg:
		if msg.err != nil {
			return m, m.setStatus("Error: Could not load details. " + msg.err.Error())
		}
		m.detail = msg.issue
		m.detailOffset = 0
		m.detailPrNum = msg.prNumber
		m.detailPrBody = msg.prBody
		m.detailPrErr = msg.prErr
		m.detailComments = msg.comments
		m.detailCommentsErr = msg.commentsErr
		m.detailPrDiff = msg.prDiff
		m.detailPrDiffErr = msg.prDiffErr
		m.mode = modeDetail
		return m, nil
	case previewMsg:
		if msg.req != m.previewReq {
			return m, nil
		}
		m.previewLoading = false
		if msg.err != nil {
			m.previewErr = msg.err
			m.bumpDataRev()
			return m, nil
		}
		m.previewErr = nil
		m.applySnapshot(msg.snapshot)
		m.bumpDataRev()
		if msg.warn != "" {
			// Do not memoize a fallback snapshot: the next selection should
			// retry gh instead of pinning stale data for the whole TTL.
			return m, m.setStatus("Error: " + msg.warn)
		}
		m.cacheSnapshot(msg.item.Number, msg.snapshot)
		return m, nil
	case previewDelayMsg:
		if msg.req != m.previewReq {
			return m, nil
		}
		return m, m.previewLoadCmd(msg.item, msg.req)
	case approvalCheckMsg:
		if m.issueChanged(msg.issue) {
			if msg.number > 0 {
				delete(m.pendingOps, msg.number)
			}
			m.conflictIssue = msg.issue.Number
			m.detail = mergeIssue(m.detail, msg.issue)
			m.bumpDataRev()
			m.cacheSnapshot(msg.issue.Number, previewSnapshot{issue: m.detail})
			m.status = "Conflict: Issue updated remotely — press [R] to reload"
			return m, nil
		}
		if msg.editedBody != "" {
			return m, m.approveWithBodyCmd(msg.number, msg.editedBody)
		}
		return m, m.doApproveCmd(msg.number, msg.issue.Body)
	case editBodyMsg:
		if msg.err != nil {
			return m, m.setStatus("Error: Could not load issue. " + msg.err.Error())
		}
		// Remember the body we are about to edit so approveWithBodyCmd can detect
		// concurrent changes.
		m.detail = msg.issue
		m.cacheSnapshot(msg.issue.Number, previewSnapshot{issue: msg.issue})
		return m, m.openEditorForBody(msg.issue)
	case editedMsg:
		if msg.err != nil {
			return m, m.setStatus("Error: Editor failed. " + msg.err.Error())
		}
		m.pendingOps[msg.number] = true
		return m, m.approveWithBodyCmd(msg.number, msg.body)
	case tea.MouseMsg:
		return m.updateMouse(msg)
	case tea.KeyMsg:
		if keyString(msg) == "ctrl+c" {
			return m, tea.Quit
		}
		if m.tooSmall() {
			if keyString(msg) == "q" {
				return m, tea.Quit
			}
			return m, nil
		}
		switch m.mode {
		case modeConfirm:
			return m.updateConfirm(msg)
		case modeInput:
			return m.updateInput(msg)
		case modeFilter:
			return m.updateFilter(msg)
		case modePalette:
			return m.updatePalette(msg)
		case modeDetail:
			return m.updateDetail(msg)
		case modeSettings:
			return m.updateSettings(msg)
		case modeLog:
			return m.updateLog(msg)
		case modeHelp:
			return m.updateHelp(msg)
		}
		return m.updateList(msg)
	}
	return m, nil
}

func (m *Model) scrollPreviewBy(delta int) {
	if delta < 0 && m.inspectorTab == inspectorTabLog && m.logFollow {
		m.logFollow = false
		m.bumpDataRev()
		m.previewOffset = m.maxPreviewOffset()
	}
	m.previewOffset += delta
	if m.previewOffset < 0 {
		m.previewOffset = 0
		return
	}
	if maxOff := m.maxPreviewOffset(); maxOff > 0 && m.previewOffset > maxOff {
		m.previewOffset = maxOff
	}
}

func (m Model) updateMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.tooSmall() || m.mode == modeInput || m.mode == modeFilter || m.mode == modePalette {
		return m, nil
	}
	switch m.mode {
	case modeDetail:
		switch msg.Type {
		case tea.MouseWheelUp:
			m.detailOffset = max(0, m.detailOffset-3)
		case tea.MouseWheelDown:
			m.detailOffset += 3
		}
		return m, nil
	case modeHelp:
		switch msg.Type {
		case tea.MouseWheelUp:
			m.scrollHelpBy(-3)
		case tea.MouseWheelDown:
			m.scrollHelpBy(3)
		}
		return m, nil
	case modeLog:
		switch msg.Type {
		case tea.MouseWheelUp:
			m.scrollLogUp(3)
		case tea.MouseWheelDown:
			m.scrollLogDown(3)
		}
		return m, nil
	case modeList:
		w := m.screenWidth()
		split := m.isSplit()
		leftW, _ := m.splitWidths(w)
		switch msg.Type {
		case tea.MouseRelease:
			m.draggingSplit = false
			return m, nil
		case tea.MouseMotion:
			if m.draggingSplit && split {
				baseLeft, _ := splitPaneWidths(w)
				minL := minResizeListW
				maxL := (w - 1) - (minResizePreviewW + 1)
				if maxL >= minL {
					target := min(maxL, max(minL, msg.X))
					m.splitOffset = target - baseLeft
				}
			}
			return m, nil
		case tea.MouseWheelUp:
			if split && msg.X > leftW {
				m.scrollPreviewBy(-3)
				return m, nil
			}
			m.previewOffset = 0
			m.cursor--
			m.clampCursor()
			m.scrollToCursor()
			return m, m.loadPreviewForCurrent()
		case tea.MouseWheelDown:
			if split && msg.X > leftW {
				m.scrollPreviewBy(3)
				return m, nil
			}
			m.previewOffset = 0
			m.cursor++
			m.clampCursor()
			m.scrollToCursor()
			return m, m.loadPreviewForCurrent()
		case tea.MouseLeft:
			if split && (msg.X == leftW || msg.X == leftW+1) {
				m.draggingSplit = true
				return m, nil
			}
			if split && msg.X > leftW {
				m.inspectorFocus = true
				return m, nil
			}
			m.inspectorFocus = false
			bodyStartY := 2
			if m.needsEnable {
				bodyStartY = 3
			}
			bodyH := m.bodyHeight()
			if msg.Y >= bodyStartY && msg.Y < bodyStartY+bodyH {
				rows := m.visible()
				screenIdx := msg.Y - bodyStartY
				targetIdx := m.listTop + screenIdx
				if m.listTop < len(rows) && rows[m.listTop].Item != nil {
					if hi := m.headerRowIndex(rows, m.listTop); hi >= 0 && hi < m.listTop {
						if screenIdx == 0 {
							targetIdx = hi
						} else {
							targetIdx = m.listTop + screenIdx - 1
						}
					}
				}
				if targetIdx >= 0 && targetIdx < len(rows) && targetIdx != m.cursor {
					m.cursor = targetIdx
					m.previewOffset = 0
					m.clampCursor()
					m.scrollToCursor()
					return m, m.loadPreviewForCurrent()
				}
			}
			return m, nil
		}
	}
	return m, nil
}

func keyString(msg tea.KeyMsg) string {
	if msg.Type == tea.KeyRunes {
		if len(msg.Runes) != 1 {
			return ""
		}
		return string(msg.Runes)
	}
	return msg.String()
}

func (m Model) updateList(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := keyString(msg)
	if m.inspectorFocus {
		// Whitelist-only key handling while inspecting the right pane so
		// destructive/list-mutating keys can never leak through.
		switch key {
		case "ctrl+c":
			return m, tea.Quit
		case "tab", "esc", "q", "h":
			m.inspectorFocus = false
			return m, nil
		case "j", "down":
			m.scrollPreviewBy(1)
			return m, nil
		case "k", "up":
			m.scrollPreviewBy(-1)
			return m, nil
		case "pgdown":
			m.scrollPreviewBy(10)
			return m, nil
		case "pgup":
			m.scrollPreviewBy(-10)
			return m, nil
		case "ctrl+d":
			m.scrollPreviewBy(5)
			return m, nil
		case "ctrl+u":
			m.scrollPreviewBy(-5)
			return m, nil
		case "g":
			if m.inspectorTab == inspectorTabLog {
				m.logFollow = false
			}
			m.previewOffset = 0
			return m, nil
		case "G", "f":
			if m.inspectorTab == inspectorTabLog {
				m.resumeLogFollow()
				return m, nil
			}
			if key == "G" {
				m.previewOffset = m.maxPreviewOffset()
			}
			return m, nil
		case "1":
			m.inspectorTab = inspectorTabOverview
			m.previewOffset = 0
			return m, nil
		case "2":
			m.inspectorTab = inspectorTabDiff
			m.previewOffset = 0
			return m, nil
		case "3":
			m.switchToLogTab()
			return m, nil
		case "]":
			nextTab := (m.inspectorTab + 1) % 3
			if nextTab == inspectorTabLog {
				m.switchToLogTab()
			} else {
				m.inspectorTab = nextTab
				m.previewOffset = 0
			}
			return m, nil
		case "[":
			nextTab := (m.inspectorTab + 2) % 3
			if nextTab == inspectorTabLog {
				m.switchToLogTab()
			} else {
				m.inspectorTab = nextTab
				m.previewOffset = 0
			}
			return m, nil
		case "<", "-":
			if m.isSplit() {
				w := m.screenWidth()
				baseLeft, _ := splitPaneWidths(w)
				curLeft, _ := m.splitWidths(w)
				targetLeft := max(minResizeListW, curLeft-splitResizeStep)
				m.splitOffset = targetLeft - baseLeft
			}
			return m, nil
		case ">", "+":
			if m.isSplit() {
				w := m.screenWidth()
				baseLeft, _ := splitPaneWidths(w)
				curLeft, _ := m.splitWidths(w)
				maxLeft := (w - 1) - (minResizePreviewW + 1)
				if maxLeft >= minResizeListW {
					targetLeft := min(maxLeft, curLeft+splitResizeStep)
					m.splitOffset = targetLeft - baseLeft
				}
			}
			return m, nil
		case "=":
			if m.isSplit() {
				m.splitOffset = 0
			}
			return m, nil
		case "enter":
			if row, ok := m.current(); ok && row.Item != nil {
				m.detailReturnFocus = true
				return m, m.openDetailCmd(*row.Item)
			}
			return m, nil
		case "o":
			if row, ok := m.current(); ok && row.Item != nil {
				return m, m.openBrowserCmd(*row.Item)
			}
			return m, nil
		case "p":
			if row, ok := m.current(); ok && row.Item != nil {
				return m.peekItem(*row.Item)
			}
			return m, nil
		case ":", "ctrl+p":
			m.openPalette(modeList)
			return m, nil
		case "?":
			m.openHelp(modeList)
			return m, nil
		default:
			if key != "" {
				return m, m.setStatus("Disabled in inspector focus (press Esc to return to list)")
			}
			return m, nil
		}
	}
	switch key {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		// Strict Esc Quit Ladder: clear active filter first, never quit root.
		if m.filterActive || m.hasFilterQuery() {
			m.clearFilter()
			m.focusFirstItem()
			m.scrollToCursor()
			return m, tea.Batch(m.setStatus("Filter cleared"), m.loadPreviewForCurrent())
		}
		return m, m.setStatus("Quit with q or Ctrl+C")
	case "q":
		return m.requestQuit()
	case "/":
		return m, m.openFilter()
	case ":", "ctrl+p":
		m.openPalette(modeList)
		return m, nil
	case "<", "-":
		if m.isSplit() {
			w := m.screenWidth()
			baseLeft, _ := splitPaneWidths(w)
			curLeft, _ := m.splitWidths(w)
			targetLeft := max(minResizeListW, curLeft-splitResizeStep)
			m.splitOffset = targetLeft - baseLeft
		}
		return m, nil
	case ">", "+":
		if m.isSplit() {
			w := m.screenWidth()
			baseLeft, _ := splitPaneWidths(w)
			curLeft, _ := m.splitWidths(w)
			maxLeft := (w - 1) - (minResizePreviewW + 1)
			if maxLeft >= minResizeListW {
				targetLeft := min(maxLeft, curLeft+splitResizeStep)
				m.splitOffset = targetLeft - baseLeft
			}
		}
		return m, nil
	case "=":
		if m.isSplit() {
			m.splitOffset = 0
		}
		return m, nil
	case "1":
		m.inspectorTab = inspectorTabOverview
		m.previewOffset = 0
		return m, nil
	case "2":
		m.inspectorTab = inspectorTabDiff
		m.previewOffset = 0
		return m, nil
	case "3":
		m.switchToLogTab()
		return m, nil
	case "]":
		nextTab := (m.inspectorTab + 1) % 3
		if nextTab == inspectorTabLog {
			m.switchToLogTab()
		} else {
			m.inspectorTab = nextTab
			m.previewOffset = 0
		}
		return m, nil
	case "[":
		nextTab := (m.inspectorTab + 2) % 3
		if nextTab == inspectorTabLog {
			m.switchToLogTab()
		} else {
			m.inspectorTab = nextTab
			m.previewOffset = 0
		}
		return m, nil
	case "j", "down":
		m.previewOffset = 0
		m.cursor++
		m.clampCursor()
		m.scrollToCursor()
		return m, m.loadPreviewForCurrent()
	case "k", "up":
		m.previewOffset = 0
		m.cursor--
		m.clampCursor()
		m.scrollToCursor()
		return m, m.loadPreviewForCurrent()
	case "J":
		m.scrollPreviewBy(1)
		return m, nil
	case "K":
		m.scrollPreviewBy(-1)
		return m, nil
	case "ctrl+d":
		m.scrollPreviewBy(5)
		return m, nil
	case "ctrl+u":
		m.scrollPreviewBy(-5)
		return m, nil
	case "tab":
		if m.isSplit() {
			if row, ok := m.current(); ok && row.Item != nil {
				m.inspectorFocus = !m.inspectorFocus
				return m, nil
			}
		}
		return m, nil
	case "z":
		m.inspectorFocus = false
		m.previewOffset = 0
		m.expanded = !m.expanded
		m.clampCursor()
		m.scrollToCursor()
		return m, m.loadPreviewForCurrent()
	case "R":
		m.previewOffset = 0
		m.conflictIssue = 0
		m.loading = true
		m.status = ""
		m.bumpDataRev()
		return m, m.loadCmd()
	case "f", "G":
		if m.inspectorTab == inspectorTabLog {
			m.resumeLogFollow()
			return m, nil
		}
	case "?":
		m.openHelp(modeList)
		return m, nil
	case "r":
		return m.openAgentsMd()
	case ",", "S":
		m.mode = modeSettings
		return m, nil
	case "L":
		m.openLogView()
		return m, nil
	case "m":
		return m.cycleAgentMode()
	case "g":
		m.agent = nextAgent(m.Agent())
		m.notifyConfigChange()
		return m, m.setStatus(fmt.Sprintf("Agent: %s", m.agent))
	case "s":
		return m, m.startNewIssueInput()
	case "C":
		return m.confirmMarkAllMergedSeen()
	}

	row, ok := m.current()
	if !ok {
		if key != "" {
			return m, m.setStatus("No item selected")
		}
		return m, nil
	}
	if row.IsEmptySummary() {
		if key != "" {
			return m, m.setStatus("No item selected")
		}
		return m, nil
	}
	if row.IsHeader() {
		switch key {
		case "enter", " ", "space", "right", "l":
			m.toggleSection(row.Section)
			m.clampCursor()
			m.scrollToCursor()
			return m, nil
		}
		if key != "" {
			return m, m.setStatus("Section header selected")
		}
		return m, nil
	}
	it := *row.Item
	gh := m.opts.Gh
	switch key {
	case "enter":
		m.detailReturnFocus = false
		return m, m.openDetailCmd(it)
	case "a":
		return m.approveOrOverride(it)
	case "e":
		if it.Kind != KindNeedsReview {
			return m, m.setStatus(fmt.Sprintf("#%d cannot be edited (e is only for needs-review issues)", it.Number))
		}
		if strings.TrimSpace(m.opts.Editor) == "" {
			return m, m.setStatus("e requires $EDITOR")
		}
		return m, func() tea.Msg {
			iss, err := gh.View(context.Background(), it.Number)
			return editBodyMsg{issue: iss, err: err}
		}
	case "x":
		if !it.Kind.IsIssueQueue() {
			return m, m.setStatus(fmt.Sprintf("#%d cannot be rejected (x is only for label-driven issues)", it.Number))
		}
		return m, m.startRejectInput(it)
	case "t":
		return m, m.startReplyInput(it)
	case "o":
		return m, m.openBrowserCmd(it)
	case "c":
		return m, m.markItemSeen(it)
	case "p":
		return m.peekItem(it)
	case "d":
		return m.confirmStopAgent(it)
	case "n":
		return m, m.startReportBugInput(it)
	}
	return m, nil
}

func bgCtx() context.Context { return context.Background() }

func (m *Model) requestQuit() (tea.Model, tea.Cmd) {
	if len(m.pendingOps) > 0 {
		m.openConfirm(confirmState{
			tier:    confirmTierModerate,
			title:   "Quit while operations are in progress?",
			details: []string{fmt.Sprintf("%d pending operation(s) may not finish cleanly.", len(m.pendingOps))},
			onConfirm: func(*Model) tea.Cmd {
				return tea.Quit
			},
		})
		return *m, nil
	}
	return *m, tea.Quit
}

func (m *Model) cycleAgentMode() (tea.Model, tea.Cmd) {
	nextMode := nextAgentMode(m.AgentMode())
	if nextMode == "dangerous" {
		m.openConfirm(confirmState{
			tier:    confirmTierModerate,
			title:   "Switch agent mode to \"dangerous\"?",
			details: []string{"Agents will run autonomously without interactive confirmation."},
			onConfirm: func(m *Model) tea.Cmd {
				m.agentMode = "dangerous"
				m.notifyConfigChange()
				return m.setStatus("Agent mode: dangerous")
			},
		})
		return *m, nil
	}
	m.agentMode = nextMode
	m.notifyConfigChange()
	return *m, m.setStatus(fmt.Sprintf("Agent mode: %s", m.agentMode))
}

func (m *Model) startNewIssueInput() tea.Cmd {
	say := m.opts.Say
	gh := m.opts.Gh
	m.mode = modeInput
	isAI := m.IssueCreation() == IssueCreationAI
	prompt := "New issue — title (Enter to create, !prefix for AI spec, Esc cancel) > "
	if isAI {
		prompt = "New issue — AI spec (Enter to generate spec, !title for direct create, Esc cancel) > "
	}
	m.input = inputState{
		action: "send",
		prompt: prompt,
		cursor: 0,
		submit: func(text string) tea.Cmd {
			if text == "" {
				return func() tea.Msg { return doneMsg{status: "Empty title; nothing filed."} }
			}
			isAISubmit := (!isAI && strings.HasPrefix(text, "!")) || (isAI && !strings.HasPrefix(text, "!"))
			if isAISubmit {
				if say == nil {
					return func() tea.Msg { return doneMsg{status: "Spec AI is not configured."} }
				}
				oneLiner := strings.TrimSpace(strings.TrimPrefix(text, "!"))
				if oneLiner == "" {
					return func() tea.Msg { return doneMsg{status: "Empty one-liner; nothing filed."} }
				}
				return func() tea.Msg {
					summary, err := say(context.Background(), oneLiner, 0)
					if err != nil {
						return doneMsg{err: err}
					}
					return doneMsg{status: summary, refresh: true}
				}
			}
			directTitle := strings.TrimSpace(strings.TrimPrefix(text, "!"))
			return func() tea.Msg {
				ctx := context.Background()
				ref, err := gh.IssueCreate(ctx, directTitle, "Created from lead inbox.", []string{"needs-review"})
				if err != nil {
					return doneMsg{err: err}
				}
				return doneMsg{status: fmt.Sprintf("Created #%d %s", ref.Number, directTitle), refresh: true}
			}
		},
	}
	return tea.ShowCursor
}

func (m *Model) approveOrOverride(it Item) (tea.Model, tea.Cmd) {
	gh := m.opts.Gh
	if it.Kind == KindBlocked && m.opts.OverrideBlocked != nil {
		if m.pendingOps[it.Number] {
			return *m, m.setStatus(fmt.Sprintf("Already processing #%d", it.Number))
		}
		number, prNum := it.Number, it.PRNumber
		override := m.opts.OverrideBlocked
		overrideGuardrail := m.isGuardrailBlocked(it)
		texts := []string{it.LastError, it.PolicyReason}
		if m.detail.Number == number {
			texts = append(texts, m.detail.BlockedReason, m.detail.Body)
			for _, c := range m.detailComments {
				texts = append(texts, c.Body)
				if !overrideGuardrail && (strings.Contains(c.Body, "--override-guardrail") ||
					strings.Contains(strings.ToLower(c.Body), "touches protected files")) {
					overrideGuardrail = true
				}
			}
		}
		files := extractProtectedFiles(texts...)
		if m.detail.Number == number && m.detailPrDiff != "" {
			stats, _ := parseDiffStats(m.detailPrDiff)
			seenF := map[string]bool{}
			for _, f := range files {
				seenF[f] = true
			}
			for _, st := range stats {
				if isProtectedPath(st.name) && !seenF[st.name] {
					files = append(files, st.name)
					seenF[st.name] = true
				}
			}
		}
		tier := confirmTierModerate
		title := fmt.Sprintf("Override and merge blocked #%d?", number)
		details := []string{fmt.Sprintf("Issue #%d (%s)", number, Sanitize(it.Title))}
		if prNum > 0 {
			details = append(details, fmt.Sprintf("PR #%d will be merged and the issue closed.", prNum))
		}
		if overrideGuardrail {
			tier = confirmTierSevere
			title = fmt.Sprintf("Guardrail override for #%d?", number)
			if len(files) > 0 {
				details = append(details, "Protected files affected:")
			} else {
				details = append(details, "This PR was stopped by the protected-file guardrail.")
			}
		}
		m.openConfirm(confirmState{
			tier:    tier,
			title:   title,
			details: details,
			files:   files,
			onConfirm: func(m *Model) tea.Cmd {
				m.pendingOps[number] = true
				curOverride := overrideGuardrail
				return func() tea.Msg {
					ctx := context.Background()
					if !curOverride && gh != nil {
						if iss, err := gh.View(ctx, number); err == nil {
							if iss.BlockedReason == "" {
								iss.BlockedReason = extractBlockedReason(iss.Body)
							}
							if isGuardrailIssue(iss) {
								curOverride = true
							}
						}
						if !curOverride {
							if comments, err := gh.IssueComments(ctx, number); err == nil {
								for _, c := range comments {
									if strings.Contains(c.Body, "--override-guardrail") ||
										strings.Contains(strings.ToLower(c.Body), "touches protected files") {
										curOverride = true
										break
									}
								}
							}
						}
					}
					status, err := override(ctx, number, prNum, curOverride)
					return doneMsg{status: status, err: err, refresh: true, number: number}
				}
			},
		})
		return *m, nil
	}
	if it.Kind != KindNeedsReview && it.Kind != KindBacklog {
		return *m, m.setStatus(fmt.Sprintf("#%d is not actionable with approve (a only approves needs-review or backlog issues)", it.Number))
	}
	if m.pendingOps[it.Number] {
		return *m, m.setStatus(fmt.Sprintf("Already processing #%d", it.Number))
	}
	m.pendingOps[it.Number] = true
	return *m, m.startApproveCmd(it.Number)
}

func (m *Model) startRejectInput(it Item) tea.Cmd {
	m.mode = modeInput
	m.input = inputState{
		action:       "reject",
		targetNumber: it.Number,
		targetTitle:  it.Title,
		prompt:       fmt.Sprintf("Reject #%d — reason (empty closes without comment, Esc cancel) > ", it.Number),
		cursor:       0,
	}
	return tea.ShowCursor
}

func (m *Model) startReplyInput(it Item) tea.Cmd {
	gh := m.opts.Gh
	number := it.Number
	kind := it.Kind
	redraft := m.opts.Redraft
	store := m.opts.Store
	m.mode = modeInput
	m.input = inputState{
		action:       "send",
		targetNumber: number,
		prompt:       fmt.Sprintf("Reply #%d (Enter to send, Esc cancel) > ", number),
		cursor:       0,
		submit: func(text string) tea.Cmd {
			if text == "" {
				return func() tea.Msg { return doneMsg{status: "Empty comment; nothing sent."} }
			}
			return func() tea.Msg {
				ctx := context.Background()
				if err := gh.IssueComment(ctx, number, text); err != nil {
					return doneMsg{err: err, number: number}
				}
				if kind == KindNeedsReview && redraft != nil {
					summary, err := redraft(ctx, text, number)
					return doneMsg{status: summary, err: err, refresh: true, number: number}
				}
				if kind == KindBlocked {
					_ = gh.IssueRemoveLabel(ctx, number, LabelBlocked)
					if err := gh.IssueAddLabel(ctx, number, LabelReady); err != nil {
						return doneMsg{err: err, number: number}
					}
					if store != nil {
						if w, ok, err := store.Get(number, ""); err == nil && ok {
							w.Attempts = 0
							w.Status = state.StatusInProgress
							w.PostMergeFailed = false
							w.LastError = "human feedback: " + text
							_ = store.Upsert(w)
						}
					}
					return doneMsg{status: fmt.Sprintf("Commented on #%d (ready)", number), refresh: true, number: number}
				}
				return doneMsg{status: fmt.Sprintf("Commented on #%d", number), number: number}
			}
		},
	}
	return tea.ShowCursor
}

func (m Model) canUndoSeen() bool {
	return m.opts.Seen != nil && len(m.seenUndo.numbers) > 0 && m.now().Before(m.seenUndo.expiresAt)
}

func (m Model) visibleUnreadMergedNumbers() []int {
	var confirmed map[int]bool
	if m.opts.Seen != nil {
		if st, err := m.opts.Seen.Load(); err == nil && st != nil {
			confirmed = st.ConfirmedSet()
		}
	}
	var out []int
	seen := make(map[int]bool)
	for i := range m.sections {
		s := &m.sections[i]
		if s.Kind != KindMerged {
			continue
		}
		for _, it := range s.Items {
			if m.hasFilterQuery() && !m.itemMatchesFilter(*s, it) {
				continue
			}
			if confirmed[it.Number] || seen[it.Number] {
				continue
			}
			seen[it.Number] = true
			out = append(out, it.Number)
		}
	}
	return out
}

func (m *Model) confirmMarkAllMergedSeen() (tea.Model, tea.Cmd) {
	if m.opts.Seen == nil {
		return *m, m.setStatus("Read-state tracking is not available")
	}
	nums := m.visibleUnreadMergedNumbers()
	if len(nums) == 0 {
		return *m, m.setStatus("No unread merged issues to mark as read")
	}
	m.openConfirm(confirmState{
		tier:  confirmTierModerate,
		title: fmt.Sprintf("Mark %d merged issue(s) as read?", len(nums)),
		details: []string{
			fmt.Sprintf("%d unread Merged item(s) will be marked as read.", len(nums)),
			"You can undo this within 5 seconds using :undo.",
		},
		onConfirm: func(m *Model) tea.Cmd {
			return m.markNumbersSeen(nums)
		},
	})
	return *m, nil
}

func (m *Model) markNumbersSeen(nums []int) tea.Cmd {
	if m.opts.Seen == nil {
		return m.setStatus("Read-state tracking is not available")
	}
	if len(nums) == 0 {
		return m.setStatus("No unread merged issues to mark as read")
	}
	return func() tea.Msg {
		newly, err := m.opts.Seen.ConfirmBatch(nums)
		if err != nil {
			return doneMsg{err: err}
		}
		var status string
		if len(nums) == 1 {
			status = fmt.Sprintf("Confirmed #%d as read — run :undo to restore", nums[0])
		} else {
			status = fmt.Sprintf("Confirmed %d merged issues as read — run :undo to restore", len(nums))
		}
		return doneMsg{status: status, refresh: true, undoNumbers: newly}
	}
}

func (m *Model) undoMarkSeen() tea.Cmd {
	if !m.canUndoSeen() {
		return m.setStatus("Nothing to undo")
	}
	nums := append([]int(nil), m.seenUndo.numbers...)
	m.seenUndo = seenUndoState{}
	return func() tea.Msg {
		if err := m.opts.Seen.Unconfirm(nums...); err != nil {
			return doneMsg{err: err}
		}
		var status string
		if len(nums) == 1 {
			status = fmt.Sprintf("Restored #%d to unread", nums[0])
		} else {
			status = fmt.Sprintf("Restored %d merged issues to unread", len(nums))
		}
		return doneMsg{status: status, refresh: true, clearUndo: true}
	}
}

func (m *Model) markItemSeen(it Item) tea.Cmd {
	if it.Kind != KindMerged {
		return m.setStatus(fmt.Sprintf("#%d is not merged (c only marks merged issues as seen)", it.Number))
	}
	if m.opts.Seen == nil {
		return m.setStatus("Read-state tracking is not available")
	}
	number := it.Number
	if m.pendingOps[number] {
		return m.setStatus(fmt.Sprintf("Already processing #%d", number))
	}
	m.pendingOps[number] = true
	return func() tea.Msg {
		newly, err := m.opts.Seen.ConfirmBatch([]int{number})
		if err != nil {
			return doneMsg{err: err, number: number}
		}
		return doneMsg{
			status:      fmt.Sprintf("Confirmed #%d as read — run :undo to restore", number),
			refresh:     true,
			number:      number,
			undoNumbers: newly,
		}
	}
}

func (m *Model) confirmStopAgent(it Item) (tea.Model, tea.Cmd) {
	if it.Kind != KindRunning {
		return *m, m.setStatus(fmt.Sprintf("#%d is not running (d only stops running agents)", it.Number))
	}
	if m.opts.Stop == nil {
		return *m, m.setStatus("d is not configured (stopping agents is unavailable here)")
	}
	if m.pendingOps[it.Number] {
		return *m, m.setStatus(fmt.Sprintf("Already processing #%d", it.Number))
	}
	number := it.Number
	stop := m.opts.Stop
	m.openConfirm(confirmState{
		tier:    confirmTierModerate,
		title:   fmt.Sprintf("Stop running agent for #%d?", number),
		details: []string{fmt.Sprintf("#%d %s", number, Sanitize(it.Title)), "This terminates the active agent process."},
		onConfirm: func(m *Model) tea.Cmd {
			m.pendingOps[number] = true
			return func() tea.Msg {
				summary, err := stop(context.Background(), number)
				return doneMsg{status: summary, err: err, number: number, refresh: true}
			}
		},
	})
	return *m, nil
}

func (m *Model) startReportBugInput(it Item) tea.Cmd {
	if m.opts.Say == nil {
		return m.setStatus("n is not configured (no spec AI). Run `lead say --follow-up N \"one-liner\"` directly.")
	}
	say := m.opts.Say
	number := it.Number
	kind := it.Kind
	m.mode = modeInput
	m.input = inputState{
		action:       "send",
		targetNumber: number,
		prompt:       fmt.Sprintf("Bug report #%d — one-liner (Enter to file follow-up, Esc cancel) > ", number),
		cursor:       0,
		submit: func(text string) tea.Cmd {
			if text == "" {
				return func() tea.Msg { return doneMsg{status: "Empty one-liner; nothing filed."} }
			}
			return func() tea.Msg {
				ctx := context.Background()
				if kind == KindMerged && m.opts.Seen != nil {
					if err := m.opts.Seen.Confirm(number); err != nil {
						return doneMsg{err: err, number: number}
					}
				}
				summary, err := say(ctx, text, number)
				if err != nil {
					return doneMsg{err: err, number: number}
				}
				return doneMsg{status: summary, refresh: true, number: number}
			}
		},
	}
	return tea.ShowCursor
}

func (m Model) openDetailCmd(it Item) tea.Cmd {
	gh := m.opts.Gh
	return func() tea.Msg {
		ctx := context.Background()
		iss, err := gh.View(ctx, it.Number)
		if err != nil {
			return detailMsg{err: err}
		}
		if iss.BlockedReason == "" {
			iss.BlockedReason = extractBlockedReason(iss.Body)
		}
		msg := detailMsg{issue: iss, prNumber: it.PRNumber}
		if it.PRNumber > 0 {
			body, err := gh.PrBody(ctx, it.PRNumber)
			if err != nil {
				msg.prErr = true
			} else {
				msg.prBody = body
			}
			diff, err := gh.PrDiff(ctx, it.PRNumber)
			if err != nil {
				msg.prDiffErr = true
			} else {
				msg.prDiff = diff
			}
		}
		comments, err := gh.IssueComments(ctx, it.Number)
		if err != nil {
			msg.commentsErr = true
		} else {
			msg.comments = comments
		}
		return msg
	}
}

func (m Model) openBrowserCmd(it Item) tea.Cmd {
	gh := m.opts.Gh
	return func() tea.Msg {
		if err := gh.BrowseIssue(context.Background(), it.Number); err != nil {
			return doneMsg{err: err}
		}
		return doneMsg{status: fmt.Sprintf("Opened #%d in browser", it.Number)}
	}
}

func (m Model) startApproveCmd(number int) tea.Cmd {
	gh := m.opts.Gh
	return func() tea.Msg {
		ctx := context.Background()
		iss, err := gh.View(ctx, number)
		if err != nil {
			return approvalCheckMsg{number: number, issue: ports.Issue{Number: number}}
		}
		return approvalCheckMsg{number: number, issue: iss}
	}
}

func (m Model) doApproveCmd(number int, body string) tea.Cmd {
	return func() tea.Msg {
		status, err := m.doApprove(number, body)
		if err != nil {
			return doneMsg{err: err, number: number}
		}
		return doneMsg{status: status, refresh: true, number: number}
	}
}

// doApprove freezes any scenario from body, performs the label changes, and
// returns a human status.
func (m Model) doApprove(number int, body string) (string, error) {
	gh := m.opts.Gh
	ctx := context.Background()
	if m.opts.Store != nil && m.opts.Store.Path != "" && body != "" {
		if _, err := scenario.EnsureFromIssue(filepath.Dir(m.opts.Store.Path), m.opts.Repo, number, body); err != nil {
			return "", err
		}
	}
	_ = gh.IssueRemoveLabel(ctx, number, LabelNeedsReview)
	if err := gh.IssueAddLabel(ctx, number, LabelReady); err != nil {
		return "", err
	}
	return fmt.Sprintf("Approved #%d (ready)", number), nil
}

func (m Model) approveWithBodyCmd(number int, body string) tea.Cmd {
	gh := m.opts.Gh
	return func() tea.Msg {
		ctx := context.Background()
		iss, err := gh.View(ctx, number)
		if err != nil {
			return doneMsg{err: err, number: number}
		}
		if m.issueChanged(iss) {
			return approvalCheckMsg{number: number, issue: iss, editedBody: body}
		}
		if err := gh.IssueEditBody(ctx, number, body); err != nil {
			return doneMsg{err: err, number: number}
		}
		status, err := m.doApprove(number, body)
		if err != nil {
			return doneMsg{err: err, number: number}
		}
		return doneMsg{status: status, refresh: true, number: number}
	}
}

func editorArgv(editor string, path string) []string {
	return append(strings.Fields(editor), path)
}

// openEditorForBody writes the body to a temp file, hands the terminal to
// $EDITOR, then reads the result back.
func (m Model) openEditorForBody(iss ports.Issue) tea.Cmd {
	f, err := os.CreateTemp("", fmt.Sprintf("lead-issue-%d-*.md", iss.Number))
	if err != nil {
		return func() tea.Msg { return doneMsg{err: err} }
	}
	path := f.Name()
	if _, err := f.WriteString(iss.Body); err != nil {
		f.Close()
		os.Remove(path)
		return func() tea.Msg { return doneMsg{err: err} }
	}
	f.Close()
	argv := editorArgv(m.opts.Editor, path)
	c := exec.Command(argv[0], argv[1:]...)
	number := iss.Number
	return m.opts.Shell.Exec(c, func(err error) tea.Msg {
		defer os.Remove(path)
		if err != nil {
			return editedMsg{number: number, err: fmt.Errorf("editor: %w", err)}
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return editedMsg{number: number, err: rerr}
		}
		return editedMsg{number: number, body: string(raw)}
	})
}

func (m Model) openAgentsMd() (tea.Model, tea.Cmd) {
	if strings.TrimSpace(m.opts.Editor) == "" {
		return m, m.setStatus("r requires $EDITOR")
	}
	if m.opts.AgentsPath == "" {
		return m, m.setStatus("AGENTS.md path unknown (run inside a repository)")
	}
	argv := editorArgv(m.opts.Editor, m.opts.AgentsPath)
	c := exec.Command(argv[0], argv[1:]...)
	path := m.opts.AgentsPath
	return m, m.opts.Shell.Exec(c, func(err error) tea.Msg {
		if err != nil {
			return doneMsg{err: fmt.Errorf("editor: %w", err)}
		}
		return doneMsg{status: "Updated AGENTS.md: " + path}
	})
}

// peekItem opens the agent log in $PAGER (issue #225: the herdr tab path
// is removed; the built-in pager is the only log viewer).
func (m Model) peekItem(it Item) (tea.Model, tea.Cmd) {
	if it.Kind != KindRunning && it.Kind != KindBlocked {
		return m, m.setStatus(fmt.Sprintf("#%d is not a running or blocked agent (p only peeks running or blocked agents)", it.Number))
	}
	if it.LogPath == "" {
		return m, m.setStatus(fmt.Sprintf("#%d has no agent log", it.Number))
	}
	return m, m.peekPagerCmd(it.Number, it.LogPath)
}

func (m Model) peekPagerCmd(number int, logPath string) tea.Cmd {
	pager := os.Getenv("PAGER")
	if strings.TrimSpace(pager) == "" {
		pager = "less"
	}
	argv := append(strings.Fields(pager), logPath)
	c := exec.Command(argv[0], argv[1:]...)
	return m.opts.Shell.Exec(c, func(err error) tea.Msg {
		if err != nil {
			return doneMsg{err: fmt.Errorf("pager: %w", err)}
		}
		return doneMsg{status: fmt.Sprintf("Opened #%d agent log", number)}
	})
}

func (m Model) updateInput(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc, tea.KeyCtrlC:
		m.mode = modeList
		return m, tea.Batch(m.setStatus("Canceled"), tea.HideCursor)
	case tea.KeyEnter:
		m.mode = modeList
		text := strings.TrimSpace(string(m.input.text))
		submit := m.input.submit
		targetNumber := m.input.targetNumber
		targetTitle := m.input.targetTitle
		action := m.input.action
		m.input = inputState{}
		if action == "reject" && targetNumber > 0 {
			gh := m.opts.Gh
			reason := text
			reasonLine := "Reason: " + reason
			if reason == "" {
				reasonLine = "Reason: (none — will close without comment)"
			}
			m.openConfirm(confirmState{
				tier:    confirmTierModerate,
				title:   fmt.Sprintf("Reject and close #%d?", targetNumber),
				details: []string{fmt.Sprintf("#%d %s", targetNumber, Sanitize(targetTitle)), reasonLine},
				onConfirm: func(m *Model) tea.Cmd {
					m.pendingOps[targetNumber] = true
					m.loading = true
					m.status = fmt.Sprintf("Rejecting #%d...", targetNumber)
					return func() tea.Msg {
						ctx := context.Background()
						if reason != "" {
							if err := gh.IssueComment(ctx, targetNumber, reason); err != nil {
								return doneMsg{err: err, number: targetNumber}
							}
						}
						if err := gh.IssueClose(ctx, targetNumber); err != nil {
							return doneMsg{err: err, number: targetNumber}
						}
						return doneMsg{status: fmt.Sprintf("Rejected #%d", targetNumber), refresh: true, number: targetNumber}
					}
				},
			})
			return m, tea.HideCursor
		}
		if targetNumber > 0 {
			m.pendingOps[targetNumber] = true
			if action == "reject" {
				m.status = fmt.Sprintf("Rejecting #%d...", targetNumber)
			} else {
				m.status = fmt.Sprintf("Replying to #%d...", targetNumber)
			}
			m.loading = true
		} else if action == "send" && text != "" {
			isAI := m.IssueCreation() == IssueCreationAI
			isAISubmit := (!isAI && strings.HasPrefix(text, "!")) || (isAI && !strings.HasPrefix(text, "!"))
			if isAISubmit {
				m.status = "Generating issue with spec AI (this may take a minute)..."
			} else {
				displayText := strings.TrimSpace(strings.TrimPrefix(text, "!"))
				m.status = fmt.Sprintf("Creating issue %q...", displayText)
			}
			m.loading = true
		}
		return m, tea.Batch(submit(text), tea.HideCursor)
	case tea.KeyLeft:
		if m.input.cursor > 0 {
			m.input.cursor--
		}
		return m, nil
	case tea.KeyRight:
		if m.input.cursor < len(m.input.text) {
			m.input.cursor++
		}
		return m, nil
	case tea.KeyHome, tea.KeyCtrlA:
		m.input.cursor = 0
		return m, nil
	case tea.KeyEnd, tea.KeyCtrlE:
		m.input.cursor = len(m.input.text)
		return m, nil
	case tea.KeyBackspace, tea.KeyCtrlH:
		if m.input.cursor > len(m.input.text) {
			m.input.cursor = len(m.input.text)
		}
		if m.input.cursor > 0 {
			m.input.text = append(m.input.text[:m.input.cursor-1], m.input.text[m.input.cursor:]...)
			m.input.cursor--
		}
		return m, nil
	case tea.KeyDelete, tea.KeyCtrlD:
		if m.input.cursor < 0 {
			m.input.cursor = 0
		}
		if m.input.cursor < len(m.input.text) {
			m.input.text = append(m.input.text[:m.input.cursor], m.input.text[m.input.cursor+1:]...)
		}
		return m, nil
	case tea.KeyCtrlU:
		if m.input.cursor > len(m.input.text) {
			m.input.cursor = len(m.input.text)
		}
		if m.input.cursor > 0 {
			m.input.text = append([]rune{}, m.input.text[m.input.cursor:]...)
			m.input.cursor = 0
		}
		return m, nil
	case tea.KeyCtrlK:
		if m.input.cursor < 0 {
			m.input.cursor = 0
		}
		if m.input.cursor < len(m.input.text) {
			m.input.text = append([]rune{}, m.input.text[:m.input.cursor]...)
		}
		return m, nil
	case tea.KeyCtrlW:
		if m.input.cursor > len(m.input.text) {
			m.input.cursor = len(m.input.text)
		}
		if m.input.cursor > 0 {
			idx := m.input.cursor
			for idx > 0 && unicode.IsSpace(m.input.text[idx-1]) {
				idx--
			}
			for idx > 0 && !unicode.IsSpace(m.input.text[idx-1]) {
				idx--
			}
			m.input.text = append(m.input.text[:idx], m.input.text[m.input.cursor:]...)
			m.input.cursor = idx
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
			if m.input.cursor < 0 {
				m.input.cursor = 0
			}
			if m.input.cursor > len(m.input.text) {
				m.input.cursor = len(m.input.text)
			}
			newText := make([]rune, 0, len(m.input.text)+len(runes))
			newText = append(newText, m.input.text[:m.input.cursor]...)
			newText = append(newText, runes...)
			newText = append(newText, m.input.text[m.input.cursor:]...)
			m.input.text = newText
			m.input.cursor += len(runes)
		}
		return m, nil
	}
	return m, nil
}

func (m Model) styleInputCursor(ch string) string {
	if m.theme != nil {
		return m.theme.Cursor(ch)
	}
	return "\x1b[7m" + ch + "\x1b[0m"
}

// inputLayout wraps prompt + input text to terminal width w using go-runewidth,
// returning at most maxInputLines (3) visible lines with a sliding window that
// always keeps the caret line in view, plus the caret's 0-based line index
// within the returned slice and its 1-based column.
func (m Model) inputLayout(w int) (visible []string, caretLineInWin int, caretCol int) {
	if w <= 0 {
		w = 78
	}
	text := m.input.text
	cursor := m.input.cursor
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(text) {
		cursor = len(text)
	}

	var allLines []string
	var buf strings.Builder
	used := 0
	caretLine := 0
	caretCol = 1

	flush := func() {
		allLines = append(allLines, buf.String())
		buf.Reset()
		used = 0
	}

	for _, r := range Sanitize(m.input.prompt) {
		rw := runewidth.RuneWidth(r)
		if used > 0 && used+rw > w {
			flush()
		}
		buf.WriteRune(r)
		used += rw
	}

	for i, r := range text {
		rw := runewidth.RuneWidth(r)
		if used > 0 && used+rw > w {
			flush()
		}
		if i == cursor {
			caretLine = len(allLines)
			caretCol = used + 1
			buf.WriteString(m.styleInputCursor(string(r)))
		} else {
			buf.WriteRune(r)
		}
		used += rw
	}

	if cursor == len(text) {
		if used > 0 && used+1 > w {
			flush()
		}
		caretLine = len(allLines)
		caretCol = used + 1
		buf.WriteString(m.styleInputCursor(" "))
	}

	flush()
	if len(allLines) == 0 {
		allLines = []string{""}
	}

	winStart := 0
	if len(allLines) > maxInputLines {
		winStart = len(allLines) - maxInputLines
		if caretLine < winStart {
			winStart = caretLine
		}
		if caretLine >= winStart+maxInputLines {
			winStart = caretLine - maxInputLines + 1
		}
	}
	winEnd := min(len(allLines), winStart+maxInputLines)
	visible = allLines[winStart:winEnd]
	caretLineInWin = caretLine - winStart
	if caretCol < 1 {
		caretCol = 1
	}
	if caretCol > w {
		caretCol = w
	}
	return visible, caretLineInWin, caretCol
}

func (m Model) inputLineCount() int {
	if m.mode != modeInput {
		return 1
	}
	lines, _, _ := m.inputLayout(m.screenWidth())
	if len(lines) < 1 {
		return 1
	}
	return len(lines)
}

func (m Model) renderInputLine() string {
	lines, _, _ := m.inputLayout(m.screenWidth())
	return strings.Join(lines, "\n")
}

// inputCaretRowCol returns the 1-based terminal row and column for the caret
// inside a wrapped 1..3 line input block rendered immediately after rendered.
// Bubble Tea v0.24 drops lines from the top when the frame exceeds m.height
// (including the trailing newline), so the row is measured against the visible
// tail (issue #160).
func (m Model) inputCaretRowCol(rendered string, lineCount, caretLineInWin, caretCol, footerLines int) (row, col int) {
	if lineCount < 1 {
		lineCount = 1
	}
	row = strings.Count(rendered, "\n") + 1
	if total := row + lineCount - 1 + footerLines + 1; m.height > 0 && total > m.height {
		row -= total - m.height
	}
	row += caretLineInWin
	if row < 1 {
		row = 1
	}
	if m.height > 0 && row > m.height {
		row = m.height
	}
	col = caretCol
	if col < 1 {
		col = 1
	}
	if m.width > 0 && col > m.width {
		col = m.width
	}
	return row, col
}

// inputCaretPos returns the 1-based terminal row and column the input caret
// occupies once the current frame is rendered.
func (m Model) inputCaretPos(rendered string, footerLines int) (row, col int) {
	lines, caretLine, caretCol := m.inputLayout(m.screenWidth())
	return m.inputCaretRowCol(rendered, len(lines), caretLine, caretCol, footerLines)
}

func (m Model) updateDetail(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch keyString(msg) {
	case "esc", "q", "enter":
		m.mode = modeList
		m.inspectorFocus = m.detailReturnFocus
		m.detailReturnFocus = false
		m.detailOffset = 0
		return m, nil
	case "ctrl+c":
		return m, tea.Quit
	case ":", "ctrl+p":
		m.openPalette(modeDetail)
		return m, nil
	case "?":
		m.openHelp(modeDetail)
		return m, nil
	case "o":
		if row, ok := m.current(); ok && !row.IsHeader() {
			return m, m.openBrowserCmd(*row.Item)
		}
	case "j", "down":
		m.detailOffset++
	case "k", "up":
		if m.detailOffset > 0 {
			m.detailOffset--
		}
	case "pgdown":
		m.detailOffset += m.detailPageSize()
	case "pgup":
		if m.detailOffset > m.detailPageSize() {
			m.detailOffset -= m.detailPageSize()
		} else {
			m.detailOffset = 0
		}
	}
	return m, nil
}

func (m Model) detailPageSize() int {
	if m.height > 0 {
		return max(1, m.height-4)
	}
	return 10
}

// --- view ---------------------------------------------------------------------

// View implements tea.Model.
func (m Model) View() string {
	if (m.mode != modeInput && m.mode != modeFilter) || m.tooSmall() {
		m.caret.clear()
	}
	switch m.mode {
	case modeConfirm:
		return m.viewConfirm()
	case modePalette:
		return m.viewPalette()
	case modeDetail:
		return m.viewDetail()
	case modeSettings:
		return m.viewSettings()
	case modeLog:
		return m.viewLog()
	case modeHelp:
		return m.viewHelp()
	}
	return m.viewList()
}

func (m Model) rule() string {
	w := m.width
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
	return line
}

func (m Model) now() time.Time {
	if m.opts.Now != nil {
		return m.opts.Now()
	}
	return time.Now()
}

func (m Model) isPlain() bool {
	return m.theme != nil && (m.theme.Mode() == ModePlain || m.theme.Profile() == termenv.Ascii)
}

func (m Model) syncBadge() (text string, tok Token) {
	plain := m.isPlain()
	switch {
	case m.loading:
		if plain {
			return "* syncing", TokenStatusInfo
		}
		return "⟳ syncing", TokenStatusInfo
	case m.loadErr != nil && m.hasAnyItems():
		return "! stale", TokenStatusWarning
	case m.loadErr != nil:
		if plain {
			return "x error", TokenStatusError
		}
		return "✗ error", TokenStatusError
	case !m.refreshedAt.IsZero():
		if plain {
			return "* live " + m.refreshedAt.Format("15:04"), TokenStatusSuccess
		}
		return "◉ live " + m.refreshedAt.Format("15:04"), TokenStatusSuccess
	default:
		return "", TokenFgSecondary
	}
}

func (m Model) compactCounts() (parts []string, kinds []Kind) {
	glyphs := map[Kind]string{
		KindBlocked:     "!",
		KindNeedsReview: "◉",
		KindRunning:     "◦",
		KindReady:       "✓",
		KindMerged:      "✓",
	}
	if m.isPlain() {
		glyphs = map[Kind]string{
			KindBlocked:     "!",
			KindNeedsReview: "?",
			KindRunning:     "~",
			KindReady:       "+",
			KindMerged:      "v",
		}
	}
	for _, k := range []Kind{KindBlocked, KindNeedsReview, KindRunning, KindReady} {
		n := 0
		for _, s := range m.sections {
			if s.Kind == k {
				n = len(s.Items)
				break
			}
		}
		parts = append(parts, fmt.Sprintf("%s%d", glyphs[k], n))
		kinds = append(kinds, k)
	}
	return parts, kinds
}

func (m Model) fullCounts() (parts []string, kinds []Kind) {
	for _, s := range m.sections {
		suffix := fmt.Sprintf("%d", len(s.Items))
		if s.Truncated {
			suffix += "+"
		}
		parts = append(parts, s.Kind.Title()+" "+suffix)
		kinds = append(kinds, s.Kind)
	}
	return parts, kinds
}

func (m Model) headerLine(w int) string {
	app := "lead"
	if m.opts.Repo != "" {
		sep := " — "
		if m.isPlain() {
			sep = " - "
		}
		app += sep + Sanitize(m.opts.Repo)
	}
	syncText, syncTok := m.syncBadge()
	filterBadge := m.filterBadgeText()
	filterTok := TokenAccentPrimary
	if filterBadge != "" {
		if matched, _ := m.filterCounts(); matched == 0 {
			filterTok = TokenStatusWarning
		}
	}
	runCand := ""
	if m.opts.Parallel > 0 {
		runCand = fmt.Sprintf("Running %d / parallel %d", m.runningCount(), m.opts.Parallel)
	}

	fullParts, fullKinds := m.fullCounts()
	fullJoined := strings.Join(fullParts, "  ")
	compactParts, compactKinds := m.compactCounts()
	compactJoined := strings.Join(compactParts, " ")

	fits := func(appStr, countsStr, runStr string) bool {
		total := cellWidth(appStr)
		if countsStr != "" {
			total += 2 + cellWidth(countsStr)
		}
		if filterBadge != "" {
			total += 2 + cellWidth(filterBadge)
		}
		if runStr != "" {
			total += 2 + cellWidth(runStr)
		}
		if syncText != "" {
			total += 2 + cellWidth(syncText)
		}
		return total <= w
	}

	leftCounts := ""
	runPart := ""
	var countParts []string
	var countKinds []Kind
	countSep := "  "
	switch {
	case len(fullParts) > 0 && runCand != "" && fits(app, fullJoined, runCand):
		leftCounts, countParts, countKinds, countSep, runPart = fullJoined, fullParts, fullKinds, "  ", runCand
	case len(fullParts) > 0 && fits(app, fullJoined, ""):
		leftCounts, countParts, countKinds, countSep = fullJoined, fullParts, fullKinds, "  "
	case len(compactParts) > 0 && runCand != "" && fits(app, compactJoined, runCand):
		leftCounts, countParts, countKinds, countSep, runPart = compactJoined, compactParts, compactKinds, " ", runCand
	case len(compactParts) > 0 && fits(app, compactJoined, ""):
		leftCounts, countParts, countKinds, countSep = compactJoined, compactParts, compactKinds, " "
	default:
		rightW := cellWidth(syncText)
		minGap := 0
		if rightW > 0 {
			minGap = 2
		}
		maxLeft := max(0, w-rightW-minGap)
		if filterBadge != "" {
			if cellWidth(filterBadge) >= maxLeft {
				filterBadge = truncTail(filterBadge, maxLeft)
				app = ""
			} else if cellWidth(compactJoined)+2+cellWidth(filterBadge) < maxLeft {
				app = truncTail(app, maxLeft-cellWidth(compactJoined)-2-cellWidth(filterBadge)-2)
				leftCounts, countParts, countKinds, countSep = compactJoined, compactParts, compactKinds, " "
			} else {
				app = truncTail(app, max(0, maxLeft-cellWidth(filterBadge)-2))
			}
		} else if len(compactParts) > 0 && cellWidth(compactJoined)+2 < maxLeft {
			app = truncTail(app, maxLeft-cellWidth(compactJoined)-2)
			leftCounts, countParts, countKinds, countSep = compactJoined, compactParts, compactKinds, " "
		} else {
			app = truncTail(app, maxLeft)
		}
	}

	right := syncText
	if runPart != "" {
		if syncText != "" {
			right = runPart + "  " + syncText
		} else {
			right = runPart
		}
	}
	rightW := cellWidth(right)

	leftPlain := app
	if leftCounts != "" {
		if leftPlain != "" {
			leftPlain += "  "
		}
		leftPlain += leftCounts
	}
	if filterBadge != "" {
		if leftPlain != "" {
			leftPlain += "  "
		}
		leftPlain += filterBadge
	}
	gapW := max(0, w-cellWidth(leftPlain)-rightW)
	if m.theme == nil {
		return padRight(leftPlain+strings.Repeat(" ", gapW)+right, w)
	}
	if m.theme.Mode() == ModePlain || m.theme.Profile() == termenv.Ascii {
		plain := padRight(leftPlain+strings.Repeat(" ", gapW)+right, w)
		return m.theme.Render(plain, TokenFgEmphasis, TokenBgCanvas, false, false, false)
	}

	var sb strings.Builder
	if app != "" {
		sb.WriteString(m.theme.Render(app, TokenFgEmphasis, TokenBgCanvas, true, false, false))
	}
	if leftCounts != "" {
		if app != "" {
			sb.WriteString(m.theme.bgPad("  ", TokenBgCanvas))
		}
		sepStyled := m.theme.bgPad(countSep, TokenBgCanvas)
		for i, p := range countParts {
			if i > 0 {
				sb.WriteString(sepStyled)
			}
			has := false
			for _, s := range m.sections {
				if s.Kind == countKinds[i] && len(s.Items) > 0 {
					has = true
					break
				}
			}
			sb.WriteString(m.theme.SectionHeader(countKinds[i], p, has))
		}
	}
	if filterBadge != "" {
		if app != "" || leftCounts != "" {
			sb.WriteString(m.theme.bgPad("  ", TokenBgCanvas))
		}
		sb.WriteString(m.theme.Render(filterBadge, filterTok, TokenBgCanvas, true, false, false))
	}
	if gapW > 0 {
		sb.WriteString(m.theme.bgPad(strings.Repeat(" ", gapW), TokenBgCanvas))
	}
	if runPart != "" {
		sb.WriteString(m.theme.Render(runPart, TokenFgSecondary, TokenBgCanvas, false, false, false))
		if syncText != "" {
			sb.WriteString(m.theme.bgPad("  ", TokenBgCanvas))
		}
	}
	if syncText != "" {
		sb.WriteString(m.theme.Render(syncText, syncTok, TokenBgCanvas, false, false, false))
	}
	return m.fillLine(sb.String(), w, TokenBgCanvas)
}

func (m Model) borderChar(strong bool) string {
	if m.theme == nil {
		return "│"
	}
	return m.theme.Border(strong)
}

func (m Model) runningCount() int {
	if m.opts.RunningCount != nil {
		if n, err := m.opts.RunningCount(); err == nil {
			return n
		}
	}
	for _, s := range m.sections {
		if s.Kind == KindRunning {
			return len(s.Items)
		}
	}
	return 0
}

func (m Model) summaryLine(w int) string {
	parts := make([]string, 0, len(m.sections))
	for _, s := range m.sections {
		suffix := fmt.Sprintf("%d", len(s.Items))
		if s.Truncated {
			suffix += "+"
		}
		parts = append(parts, s.Kind.Title()+" "+suffix)
	}
	joined := strings.Join(parts, "   ")
	plain := padRight(truncTail(joined, w), w)
	if m.theme == nil {
		return plain
	}
	if m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii && cellWidth(joined) <= w {
		var styledParts []string
		for i, s := range m.sections {
			styledParts = append(styledParts, m.theme.SectionHeader(s.Kind, parts[i], len(s.Items) > 0))
		}
		sep := m.theme.Render("   ", TokenFgSecondary, TokenBgCanvas, false, false, false)
		pad := ""
		if d := w - cellWidth(joined); d > 0 {
			pad = m.theme.Render(strings.Repeat(" ", d), TokenFgSecondary, TokenBgCanvas, false, false, false)
		}
		return strings.Join(styledParts, sep) + pad
	}
	return m.theme.Render(plain, TokenFgSecondary, TokenBgCanvas, false, false, false)
}

// projectNoticeText is the repository setup guidance (issue #182).
const projectNoticeText = "repository not enabled — run `lead enable` to set it up"

// projectUnconfigured reports whether the inbox runs inside a repository
// whose AGENTS.md lacks the lead-flow managed block. Computed once in New
// so rendering never touches the filesystem.
func projectUnconfigured(opts Options) bool {
	if !opts.InRepo || opts.AgentsPath == "" {
		return false
	}
	raw, err := os.ReadFile(opts.AgentsPath)
	if err != nil {
		return true
	}
	return !projinit.HasBlock(string(raw))
}

// noticeLine renders the repository setup guidance (issue #182).
func (m Model) noticeLine(w int) string {
	plain := padRight(truncTail(projectNoticeText, w), w)
	if m.theme == nil {
		return plain
	}
	return m.theme.Render(plain, TokenFgSecondary, TokenBgCanvas, false, false, false)
}

func (m *Model) setStatus(s string) tea.Cmd {
	m.status = s
	m.statusGen++
	if m.opts.Headless || strings.HasPrefix(s, "Error:") || strings.HasPrefix(s, "Issue changed") {
		return nil
	}
	return m.statusClearCmd(m.statusGen)
}

func (m Model) statusClearCmd(gen int) tea.Cmd {
	return tea.Tick(5*time.Second, func(t time.Time) tea.Msg {
		return statusClearMsg{gen: gen}
	})
}

func (m Model) statusLine(w int) string {
	var s string
	switch {
	case m.loading && m.status == "cached":
		s = "Showing cached data (syncing...)"
	case m.status != "":
		s = m.status
	case m.loadErr != nil:
		s = "Error: Could not load inbox. " + Sanitize(m.loadErr.Error())
	case m.loading:
		if m.opts.Repo != "" {
			s = fmt.Sprintf("Fetching issues for %s...", m.opts.Repo)
		} else {
			s = "Fetching issues..."
		}
	case len(m.logs) > 0:
		s = m.logs[len(m.logs)-1]
	default:
		if m.inspectorFocus {
			s = "Inspector focused — j/k scroll  1/2/3 tab  </> resize  Tab/Esc back"
		} else {
			s = "j/k move  Tab inspector  1/2/3 view  Enter open  ? help  q quit"
		}
	}
	scrollHint := ""
	if m.status == "" && m.loadErr == nil && !m.loading && m.previewOverflows() {
		scrollHint = "  J/K scroll"
	}
	hint := " [L] Log"
	if cellWidth(hint) >= w {
		hint = ""
	}
	leftBudget := w - cellWidth(hint)
	if scrollHint != "" && cellWidth(scrollHint) < leftBudget {
		baseBudget := leftBudget - cellWidth(scrollHint)
		s = truncTail(Sanitize(s), baseBudget) + scrollHint
	}
	leftPlain := truncTail(Sanitize(s), leftBudget)
	gapW := max(0, leftBudget-cellWidth(leftPlain))
	if m.theme == nil {
		return leftPlain + strings.Repeat(" ", gapW) + hint
	}
	if m.theme.Mode() == ModePlain || m.theme.Profile() == termenv.Ascii {
		return m.theme.Render(leftPlain+strings.Repeat(" ", gapW)+hint, TokenFgSecondary, TokenBgCanvas, false, false, false)
	}
	leftStyled := m.theme.Status(leftPlain)
	if gapW > 0 {
		leftStyled += m.theme.bgPad(strings.Repeat(" ", gapW), TokenBgCanvas)
	}
	hintStyled := m.theme.Render(hint, TokenAccentPrimary, TokenBgCanvas, false, false, false)
	return m.fillLine(leftStyled+hintStyled, w, TokenBgCanvas)
}

func (m Model) viewList() string {
	if m.tooSmall() {
		return m.viewTooSmall()
	}
	var b strings.Builder
	w := m.screenWidth()
	footerStr := m.footer()
	footerLines := strings.Count(footerStr, "\n") + 1
	bodyH := m.bodyHeightFor(footerLines)
	rows := m.visible()

	b.WriteString(m.headerLine(w) + "\n")
	if m.needsEnable {
		b.WriteString(m.noticeLine(w) + "\n")
	}

	if m.isSplit() {
		leftW, rightW := m.splitWidths(w)
		cols := m.listColumns(leftW)
		div := m.borderChar(true)
		rightContentW := m.previewContentW(rightW)
		gap := " "
		if m.theme != nil {
			gap = m.theme.bgPad(" ", TokenBgSurface)
		}
		rightHeader := m.fitPreviewHeader(rightContentW)
		if m.theme != nil {
			rightHeader = m.theme.Preview(rightHeader, true)
		}
		b.WriteString(m.columnHeaderLine(cols, leftW) + div + gap + m.fillLine(rightHeader, rightContentW, TokenBgSurface) + "\n")
		var bodyLines []string
		if len(rows) == 0 && m.hasFilterQuery() {
			for _, wl := range wrapCells(m.emptyFilterMessage(), leftW) {
				if m.theme != nil {
					wl = m.theme.Render(wl, TokenStatusWarning, TokenBgCanvas, false, false, false)
				}
				bodyLines = append(bodyLines, wl)
			}
		} else {
			bodyLines = m.bodyLines(rows, m.listTop, bodyH, leftW, cols)
		}
		preview := m.previewLines(rightContentW, bodyH)
		titleLineCount := max(1, len(m.previewTitleLines(rightContentW, bodyH)))
		for i := 0; i < bodyH; i++ {
			left := ""
			if i < len(bodyLines) {
				left = bodyLines[i]
			}
			right := ""
			if i < len(preview) {
				right = preview[i]
			}
			right = padRight(right, rightContentW)
			if m.theme != nil {
				right = m.theme.Preview(right, i < titleLineCount)
			}
			b.WriteString(m.fillLine(left, leftW, TokenBgCanvas) + div + gap + m.fillLine(right, rightContentW, TokenBgSurface) + "\n")
		}
	} else {
		cols := m.listColumns(w)
		b.WriteString(m.columnHeaderLine(cols, w) + "\n")
		var bodyLines []string
		if len(rows) == 0 && m.hasFilterQuery() {
			for _, wl := range wrapCells(m.emptyFilterMessage(), w) {
				if m.theme != nil {
					wl = m.theme.Render(wl, TokenStatusWarning, TokenBgCanvas, false, false, false)
				}
				bodyLines = append(bodyLines, wl)
			}
		} else {
			bodyLines = m.bodyLines(rows, m.listTop, bodyH, w, cols)
		}
		for i := 0; i < bodyH; i++ {
			line := ""
			if i < len(bodyLines) {
				line = bodyLines[i]
			}
			b.WriteString(m.fillLine(line, w, TokenBgCanvas) + "\n")
		}
	}

	if m.mode == modeInput {
		inputLines, caretLine, caretCol := m.inputLayout(w)
		row, col := m.inputCaretRowCol(b.String(), len(inputLines), caretLine, caretCol, footerLines)
		m.caret.set(row, col)
		for _, il := range inputLines {
			if m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
				il = m.fillLine(il, w, TokenBgCanvas)
			}
			b.WriteString(il + "\n")
		}
	} else if m.mode == modeFilter {
		row, col := m.filterCaretPos(b.String(), footerLines)
		m.caret.set(row, col)
		b.WriteString(m.renderFilterLine(w) + "\n")
	} else {
		b.WriteString(m.statusLine(w) + "\n")
	}
	b.WriteString(footerStr + "\n")
	return b.String()
}

// bodyHeightFor is the number of body rows given the actual footer line count.
// Fixed chrome is 4 lines: header(1) + colHdr(1) + ticker/input(1..3) + footer(1),
// plus 1 line when the repository needsEnable notice is shown.
func (m Model) bodyHeightFor(footerLines int) int {
	if m.height <= 0 {
		if n := len(m.visible()); n > 0 {
			return n
		}
		return 1
	}
	inputLines := 1
	if m.mode == modeInput {
		inputLines = m.inputLineCount()
	}
	fixed := 2 + inputLines + footerLines
	if m.needsEnable {
		fixed++
	}
	if h := m.height - fixed; h > 0 {
		return h
	}
	return 1
}

// footer renders a single fixed line of context-sensitive key hints sourced
// from actionRegistry, measuring widths with lipgloss.Width / go-runewidth.
// When space is tight, low-priority tokens are dropped from the right while
// [?] Help remains pinned.
func (m Model) footer() string {
	entries := m.footerEntries()
	width := m.width
	if width <= 0 {
		width = 78
	}
	const sepPlain = "   "
	sepW := 3

	helpIdx := -1
	for i, e := range entries {
		if strings.HasPrefix(e.text, "[?] ") {
			helpIdx = i
			break
		}
	}

	lineWidth := func(toks []footerToken) int {
		total := 0
		for i, tok := range toks {
			if i > 0 {
				total += sepW
			}
			total += cellWidth(tok.text)
		}
		return total
	}

	chosen := append([]footerToken(nil), entries...)
	for len(chosen) > 1 && lineWidth(chosen) > width {
		// Drop the rightmost non-help token.
		dropIdx := len(chosen) - 1
		if helpIdx >= 0 && dropIdx == helpIdx {
			dropIdx--
		}
		if dropIdx < 0 {
			break
		}
		chosen = append(chosen[:dropIdx], chosen[dropIdx+1:]...)
		if helpIdx > dropIdx {
			helpIdx--
		}
	}
	if len(chosen) == 1 && cellWidth(chosen[0].text) > width {
		chosen[0].text = truncTail(chosen[0].text, width)
	}

	plainParts := make([]string, len(chosen))
	for i, c := range chosen {
		plainParts[i] = c.text
	}
	if m.theme == nil {
		return strings.Join(plainParts, sepPlain)
	}
	if m.theme.Mode() == ModePlain || m.theme.Profile() == termenv.Ascii {
		plain := truncTail(strings.Join(plainParts, sepPlain), width)
		return m.fillLine(m.theme.Render(plain, TokenFgSecondary, TokenBgCanvas, false, false, false), width, TokenBgCanvas)
	}
	sep := m.theme.bgPad(sepPlain, TokenBgCanvas)
	var styledTokens []string
	for _, c := range chosen {
		if c.global {
			styledTokens = append(styledTokens, m.theme.Render(c.text, TokenFgSecondary, TokenBgCanvas, false, false, false))
		} else {
			styledTokens = append(styledTokens, m.theme.Render(c.text, TokenAccentPrimary, TokenBgCanvas, true, false, false))
		}
	}
	return m.fillLine(strings.Join(styledTokens, sep), width, TokenBgCanvas)
}

func itemMeta(it Item, now time.Time) string {
	var parts []string
	if it.Kind == KindMerged {
		if age := relAge(it.MergedAt, now); age != "" {
			parts = append(parts, age)
		}
	}
	if it.Agent != "" {
		parts = append(parts, it.Agent)
	}
	if it.Attempts > 0 {
		parts = append(parts, fmt.Sprintf("×%d", it.Attempts))
	}
	if it.Stage != "" {
		parts = append(parts, "land:"+it.Stage)
	}
	if it.PID > 0 {
		parts = append(parts, fmt.Sprintf("pid %d", it.PID))
	}
	if len(parts) == 0 {
		return ""
	}
	return "    " + strings.Join(parts, " ")
}

func (m Model) viewDetail() string {
	var b strings.Builder
	w := m.screenWidth()
	b.WriteString(m.headerLine(w) + "\n")
	b.WriteString(m.ruleW(w) + "\n")
	content := m.detailContent()
	if content == "" {
		content = "No issue selected."
	}
	type detailLine struct {
		text   string
		inDiff bool
		kind   diffLineKind
	}
	var lines []detailLine
	diffSection := false
	for _, l := range strings.Split(content, "\n") {
		if strings.HasPrefix(l, "diff --git") || strings.HasPrefix(l, "## PR diff") || strings.HasPrefix(l, "@@") {
			diffSection = true
		} else if strings.HasPrefix(l, "## ") && !strings.HasPrefix(l, "## PR diff") {
			diffSection = false
		}
		dk := diffKindPlain
		if diffSection {
			dk = classifyDiffLine(l)
		}
		for _, wl := range wrapCells(Sanitize(l), w) {
			lines = append(lines, detailLine{text: wl, inDiff: diffSection, kind: dk})
		}
	}
	footerStr := m.footer()
	footerLines := strings.Count(footerStr, "\n") + 1
	bodyH := len(lines)
	if m.height > 0 {
		// header(1) + top rule(1) + bottom rule(1) + footer = 3 + footerLines.
		bodyH = max(1, m.height-3-footerLines)
	}
	off := m.detailOffset
	if off > len(lines)-1 {
		off = max(0, len(lines)-1)
	}
	end := min(len(lines), off+bodyH)
	for i := off; i < end; i++ {
		dl := lines[i]
		text := dl.text
		if m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
			padded := padRight(text, w)
			if dl.inDiff && dl.kind != diffKindPlain {
				padded = m.theme.HighlightDiffKind(padded, dl.kind)
			} else {
				padded = m.theme.Preview(padded, i == 0 && off == 0)
			}
			text = m.fillLine(padded, w, TokenBgSurface)
		} else if m.theme != nil {
			text = m.theme.Render(text, TokenFgPrimary, TokenBgSurface, false, false, false)
		}
		b.WriteString(text + "\n")
	}
	if m.height > 0 && m.theme != nil && m.theme.Mode() != ModePlain && m.theme.Profile() != termenv.Ascii {
		for i := end - off; i < bodyH; i++ {
			b.WriteString(m.theme.bgPad(strings.Repeat(" ", w), TokenBgSurface) + "\n")
		}
	}
	b.WriteString(m.ruleW(w) + "\n")
	b.WriteString(footerStr + "\n")
	return b.String()
}

// relAge renders compact ages ("1m"-style); zero time yields "".
func relAge(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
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

// RepoSlug extracts "owner/name" from a git remote URL ("" when unknown).
func RepoSlug(url string) string {
	u := strings.TrimSuffix(strings.TrimSpace(url), ".git")
	u = strings.TrimSuffix(u, "/")
	if u == "" {
		return ""
	}
	u = strings.ReplaceAll(u, ":", "/")
	parts := strings.Split(u, "/")
	if len(parts) < 2 {
		return ""
	}
	return parts[len(parts)-2] + "/" + parts[len(parts)-1]
}

func (m *Model) checkNotifications(sections []Section) {
	currentReview := make(map[int]bool)
	currentBlocked := make(map[int]bool)

	for _, sec := range sections {
		switch sec.Kind {
		case KindNeedsReview:
			for _, it := range sec.Items {
				currentReview[it.Number] = true
				if m.hasInitialLoad && !m.knownNeedsReview[it.Number] {
					m.notifyItem("Needs Review", it)
				}
			}
		case KindBlocked:
			// Blocked arrivals are reported by the dispatcher that caused
			// them (issue #189); the inbox only tracks them here.
			for _, it := range sec.Items {
				currentBlocked[it.Number] = true
			}
		}
	}
	m.knownNeedsReview = currentReview
	m.knownBlocked = currentBlocked
	m.hasInitialLoad = true
}

func (m Model) notifyItem(kind string, it Item) {
	if m.opts.Notifier == nil {
		return
	}
	title := fmt.Sprintf("%s: #%d %s", kind, it.Number, it.Title)
	msg := ""
	if it.Agent != "" {
		msg = fmt.Sprintf("Agent: %s", it.Agent)
	}
	if it.PRNumber > 0 {
		if msg != "" {
			msg += fmt.Sprintf(" (PR #%d)", it.PRNumber)
		} else {
			msg = fmt.Sprintf("PR #%d", it.PRNumber)
		}
	}
	_ = m.opts.Notifier.Notify(title, msg)
}

func isGuardrailText(s string) bool {
	return s != "" && ledger.ClassifyFailure(ledger.OutcomeBlocked, s) == ledger.FailureGuardrail
}

func isGuardrailIssue(iss ports.Issue) bool {
	if isGuardrailText(iss.BlockedReason) {
		return true
	}
	for _, lbl := range iss.Labels {
		if strings.Contains(strings.ToLower(lbl), "guardrail") {
			return true
		}
	}
	return false
}

func (m Model) isGuardrailBlocked(it Item) bool {
	if it.PolicyReason != "" || isGuardrailText(it.LastError) {
		return true
	}
	if m.detail.Number == it.Number && isGuardrailIssue(m.detail) {
		return true
	}
	return false
}
