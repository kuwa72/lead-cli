// Package inbox is lead's default screen (issue #91, docs/rfc-inbox-ux.md §5):
// the human-only work queue, sectioned by GitHub label plus local state.
//
// Sectioning is a pure function (Build) so the dummy-`gh` acceptance test
// in the RFC can assert it without a terminal. The bubbletea model in
// inbox.go maps single keys to exact gh calls; headless.go drives it
// without a TTY (unit tests and the LEAD_TEST_INBOX_KEYS hook).
package inbox

import (
	"sort"
	"strings"
	"time"

	"github.com/kuwa72/lead-cli/internal/dispatch"
	"github.com/kuwa72/lead-cli/internal/landing"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/state"
)

// State labels are fixed (RFC §13): one state label per issue, swapped by lead.
const (
	LabelNeedsReview = "needs-review"
	LabelReady       = "ready"
	LabelBlocked     = "blocked"
)

// Kind identifies one inbox section.
type Kind int

// Sections in display order: WIP resolution first (docs/rfc-inbox-ux-v2.md §2.4).
// Ready shows the dispatch queue (issue #212).
const (
	KindBlocked Kind = iota
	KindNeedsReview
	KindRunning
	KindReady
	KindMerged
	KindBacklog
)

// Title is the section heading shown on screen.
func (k Kind) Title() string {
	switch k {
	case KindNeedsReview:
		return "Needs review"
	case KindBlocked:
		return "Blocked"
	case KindReady:
		return "Ready"
	case KindMerged:
		return "Merged"
	case KindRunning:
		return "Running"
	case KindBacklog:
		return "Backlog"
	}
	return "?"
}

// IsIssueQueue reports whether items in this section accept the
// approve/reject keys (only label-driven sections do).
func (k Kind) IsIssueQueue() bool {
	return k == KindNeedsReview || k == KindBlocked || k == KindReady || k == KindBacklog
}

// MaxMergedItems caps the "Merged" section to keep the inbox readable.
const MaxMergedItems = 20

// Item is one row. Number/Title come from gh; the rest from workflows.json.
type Item struct {
	Number           int
	Title            string
	UpdatedAt        time.Time
	Kind             Kind
	Agent            string
	Attempts         int
	ConflictAttempts int
	PID              int
	LogPath          string
	LastError        string
	PolicyReason     string
	Branch           string
	PRNumber         int
	MergedAt         time.Time
	// StartedAt marks the latest headless launch (elapsed display).
	// Zero means unknown: elapsed is omitted.
	StartedAt time.Time
	// DeferredBy is the first open blocked-by issue number (issue #212);
	// the row shows "deferred: blocked by #N". 0 means dispatchable.
	DeferredBy int
	// Stage is the in-flight landing stage (ci/review/finish, issue #304).
	Stage string
}

// Section is one heading plus its rows.
type Section struct {
	Kind      Kind
	Items     []Item
	Collapsed bool
	// Truncated is true when Items was capped at a display limit (e.g.
	// MaxMergedItems); the count is rendered as "20+" so the cap is visible.
	Truncated bool
}

// BuildOptions configures filtering and context for Build.
type BuildOptions struct {
	Repo        string               // "owner/repo" slug; if set, wfs from other repositories are excluded
	OpenNumbers map[int]bool         // set of open issue numbers; if non-nil, issues not in this set are excluded from Running
	OpenIssues  []ports.IssueSummary // open issues in repository for the Backlog section
	// Ready holds ready-labelled issues already sorted by
	// dispatch.OrderReady (issue #212). Build keeps dispatchable items in
	// that order and moves deferred ones (open blocked-by) last with the
	// blocker number attached.
	Ready []ports.IssueSummary
	// Landings maps in-flight landing states by issue (issue #304).
	Landings map[int]landing.State
}

// Build sections issues: `needs-review` and `blocked` come from gh label
// listings (an issue carrying both stays in needs-review only); `merged`
// comes from `ListMergedSince` filtered by the read-state; `running` is
// derived locally from workflows.json (RFC §13.1); `backlog` contains
// other open issues without lead state labels.
func Build(needsReview, blocked []ports.IssueSummary, merged []ports.MergedIssue, seen *SeenState, wfs []state.Workflow, opts ...BuildOptions) []Section {
	var bo BuildOptions
	if len(opts) > 0 {
		bo = opts[0]
	}
	byIssue := map[int]state.Workflow{}
	for _, w := range wfs {
		if w.Part == "" {
			byIssue[w.Issue] = w
		} else if _, ok := byIssue[w.Issue]; !ok {
			byIssue[w.Issue] = w
		}
	}
	enrich := func(it Item) Item {
		if w, ok := byIssue[it.Number]; ok {
			it.Agent, it.Attempts, it.ConflictAttempts, it.PID, it.LogPath, it.LastError, it.PolicyReason, it.Branch, it.PRNumber = w.Agent, w.Attempts, w.ConflictAttempts, w.PID, w.LogPath, w.LastError, w.PolicyReason, w.Branch, firstPRNumber(w.PullRequests)
		}
		return it
	}

	mergedNumbers := make(map[int]bool, len(merged))
	for _, m := range merged {
		mergedNumbers[m.Number] = true
	}

	review := Section{Kind: KindNeedsReview}
	seenNumbers := map[int]bool{}
	for _, s := range needsReview {
		if seenNumbers[s.Number] {
			continue
		}
		seenNumbers[s.Number] = true
		review.Items = append(review.Items, enrich(Item{Number: s.Number, Title: s.Title, Kind: KindNeedsReview, UpdatedAt: s.UpdatedAt}))
	}
	stuck := Section{Kind: KindBlocked}
	for _, s := range blocked {
		if seenNumbers[s.Number] {
			continue
		}
		seenNumbers[s.Number] = true
		stuck.Items = append(stuck.Items, enrich(Item{Number: s.Number, Title: s.Title, Kind: KindBlocked, UpdatedAt: s.UpdatedAt}))
	}

	confirmed := make(map[int]bool)
	lastSeen := time.Time{}
	if seen != nil {
		confirmed = seen.ConfirmedSet()
		lastSeen = seen.LastSeenAt
	}
	mergedSection := Section{Kind: KindMerged, Collapsed: true}
	for _, it := range FilterUnseenMerged(merged, lastSeen, confirmed) {
		seenNumbers[it.Number] = true
		mergedSection.Items = append(mergedSection.Items, enrich(Item{
			Number:   it.Number,
			Title:    it.Title,
			Kind:     KindMerged,
			MergedAt: it.MergedAt,
		}))
	}
	if len(mergedSection.Items) > MaxMergedItems {
		mergedSection.Items = mergedSection.Items[:MaxMergedItems]
		mergedSection.Truncated = true
	}

	running := Section{Kind: KindRunning, Collapsed: false}
	titleByIssue := map[int]string{}
	for _, list := range [][]ports.IssueSummary{bo.OpenIssues, needsReview, blocked, bo.Ready} {
		for _, s := range list {
			if t := strings.TrimSpace(s.Title); t != "" && titleByIssue[s.Number] == "" {
				titleByIssue[s.Number] = t
			}
		}
	}
	for _, w := range wfs {
		if w.Status != state.StatusInProgress {
			continue
		}
		if seenNumbers[w.Issue] || mergedNumbers[w.Issue] {
			continue
		}
		if bo.Repo != "" && w.Repository != "" && w.Repository != "local" {
			if slug := RepoSlug(w.Repository); slug != "" && slug != bo.Repo {
				continue
			}
		}
		if bo.OpenNumbers != nil && !bo.OpenNumbers[w.Issue] {
			continue
		}
		seenNumbers[w.Issue] = true
		title := strings.TrimSpace(w.Branch)
		if t := titleByIssue[w.Issue]; t != "" {
			title = t
		}
		it := Item{Number: w.Issue, Title: title, Agent: w.Agent, Attempts: w.Attempts, ConflictAttempts: w.ConflictAttempts, PID: w.PID, LogPath: w.LogPath, LastError: w.LastError, Branch: w.Branch, PRNumber: firstPRNumber(w.PullRequests), StartedAt: w.StartedAt, Kind: KindRunning}
		if l, ok := bo.Landings[w.Issue]; ok {
			it.Stage = l.Stage
		}
		running.Items = append(running.Items, it)
	}

	// bo.Ready arrives in dispatch order (dispatch.OrderReady). Deferred
	// issues are parked at the end with the open blocker annotated so the
	// section reads as the actual dispatch queue (issue #212). Issues
	// already in Running/NeedsReview/Blocked/Merged are excluded.
	readySection := Section{Kind: KindReady}
	var deferred []Item
	for _, s := range bo.Ready {
		if seenNumbers[s.Number] || mergedNumbers[s.Number] {
			continue
		}
		seenNumbers[s.Number] = true
		it := Item{Number: s.Number, Title: s.Title, Kind: KindReady, UpdatedAt: s.UpdatedAt}
		if n, ok := dispatch.OpenBlocker(s); ok {
			it.DeferredBy = n
			deferred = append(deferred, enrich(it))
			continue
		}
		readySection.Items = append(readySection.Items, enrich(it))
	}
	readySection.Items = append(readySection.Items, deferred...)

	backlogSection := Section{Kind: KindBacklog, Collapsed: true}
	for _, s := range bo.OpenIssues {
		if seenNumbers[s.Number] {
			continue
		}
		seenNumbers[s.Number] = true
		backlogSection.Items = append(backlogSection.Items, enrich(Item{
			Number:    s.Number,
			Title:     s.Title,
			Kind:      KindBacklog,
			UpdatedAt: s.UpdatedAt,
		}))
	}

	return []Section{stuck, review, running, readySection, mergedSection, backlogSection}
}

func firstPRNumber(prs []state.PRRef) int {
	if len(prs) == 0 {
		return 0
	}
	return prs[0].Number
}

// FilterUnseenMerged returns merged issues with MergedAt after lastSeen and
// whose number is not in confirmed, sorted newest-first.
func FilterUnseenMerged(merged []ports.MergedIssue, lastSeen time.Time, confirmed map[int]bool) []ports.MergedIssue {
	out := make([]ports.MergedIssue, 0, len(merged))
	for _, it := range merged {
		if confirmed != nil && confirmed[it.Number] {
			continue
		}
		if !lastSeen.IsZero() && !it.MergedAt.After(lastSeen) {
			continue
		}
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MergedAt.After(out[j].MergedAt) })
	return out
}
