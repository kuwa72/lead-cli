// Package ledger appends one line per agent run to runs.jsonl and
// aggregates them for `lead stats` (issue #274).
//
// GitHub stays the source of truth for issues and PRs; workflows.json only
// holds live work. This file is the history workflows.json deletes on
// completion: what ran, how long it took, and how it ended.
package ledger

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Phases of a record. Runs are attempts; merge events describe what finish
// did with the PR and never count as another attempt.
const (
	PhaseRun   = "run"
	PhaseMerge = "merge"
)

// Outcomes recorded by dispatch and finish.
const (
	OutcomeCompleted       = "completed"
	OutcomeRetry           = "retry"
	OutcomeBlocked         = "blocked"
	OutcomeGuardrail       = "guardrail"
	OutcomeAwaitingHuman   = "awaiting_human"
	OutcomePostMergeFailed = "postmerge-failed"
	OutcomeError           = "error"
	OutcomePaused          = "paused"
)

// Failure taxonomy constants recorded on failed runs/merges.
const (
	FailureCIFail          = "ci_fail"
	FailureReviewNeedsWork = "review_needs_work"
	FailureScenarioFail    = "scenario_fail"
	FailureScenarioError   = "scenario_error"
	FailureMergeConflict   = "merge_conflict"
	FailureStallTimeout    = "stall_timeout"
	FailureThrashingLoop   = "thrashing_loop"
	FailureRateLimit       = "rate_limit"
	FailureAuthError       = "auth_error"
	FailureGuardrail       = "guardrail"
	FailureVerifyFail      = "verify_fail"
	FailureAgentError      = "agent_error"
	FailurePostMergeRevert = "postmerge_revert"
)

// Record is one run. Fields that a caller cannot know stay empty.
type Record struct {
	Repo  string `json:"repo,omitempty"`
	Issue int    `json:"issue"`
	// Phase separates the dispatch run ("run", default) from the merge
	// event ("merge"): both are appended, but only runs count as attempts.
	Phase     string    `json:"phase,omitempty"`
	Agent     string    `json:"agent,omitempty"`
	Mode      string    `json:"mode,omitempty"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	Outcome   string    `json:"outcome"`
	Attempts  int       `json:"attempts,omitempty"`
	PR        int       `json:"pr,omitempty"`
	// Scenarios is "passed/total" (e.g. "3/4"); empty when none ran.
	Scenarios          string  `json:"scenarios,omitempty"`
	RevertOf           string  `json:"revert_of,omitempty"`
	FailureReason      string  `json:"failure_reason,omitempty"`
	InputTokens        int     `json:"input_tokens,omitempty"`
	OutputTokens       int     `json:"output_tokens,omitempty"`
	CostUSD            float64 `json:"cost_usd,omitempty"`
	ToolCalls          int     `json:"tool_calls,omitempty"`
	ConflictRecoveries int     `json:"conflict_recoveries,omitempty"`
}

// ClassifyFailure maps an outcome and error/pause message to a failure
// taxonomy code. Success and non-failure outcomes yield "".
func ClassifyFailure(outcome string, errMsg string) string {
	switch outcome {
	case OutcomeCompleted, OutcomeAwaitingHuman:
		return ""
	case OutcomePostMergeFailed:
		return FailurePostMergeRevert
	case OutcomeGuardrail:
		return FailureGuardrail
	}

	lower := strings.ToLower(errMsg)
	switch {
	case strings.Contains(lower, "--override-guardrail") ||
		strings.Contains(lower, "protected files") ||
		strings.Contains(lower, "guardrail"):
		return FailureGuardrail
	case strings.Contains(lower, "merge conflict") ||
		strings.Contains(lower, "not mergeable") ||
		strings.Contains(lower, "merge commit cannot be cleanly created") ||
		strings.Contains(lower, "is dirty") ||
		strings.Contains(lower, "conflicting"):
		return FailureMergeConflict
	case strings.Contains(lower, "thrashing"):
		return FailureThrashingLoop
	case strings.Contains(lower, "stall:") ||
		strings.Contains(lower, "max_runtime") ||
		strings.Contains(lower, "exceeded maximum runtime") ||
		strings.Contains(lower, "produced no output"):
		return FailureStallTimeout
	case containsAny(lower,
		"rate limit", "rate_limit", "ratelimit",
		"quota exceeded", "quota_exceeded", "exceeded your current quota",
		"insufficient_quota", "usage limit", "too many requests",
		"resource_exhausted", "overloaded_error",
		"http 429", "status 429", " 429", "429 ",
	):
		return FailureRateLimit
	case containsAny(lower,
		"401 unauthorized", "http 401", "status 401", "status: 401",
		"oauth session expired", "invalid 'authorization' header", "invalid authorization header",
		"authentication failed", "authentication_error",
		"invalid_api_key", "invalid api key",
		"not logged in", "login required", "please log in", "re-authenticate",
	):
		return FailureAuthError
	case strings.Contains(lower, "scenarios=error") ||
		strings.Contains(lower, "scenario harness failed") ||
		strings.Contains(lower, "scenario_error"):
		return FailureScenarioError
	case strings.Contains(lower, "generated scenarios are") ||
		strings.Contains(lower, "scenario gate") ||
		strings.Contains(lower, "no passing review result") ||
		strings.Contains(lower, "no stored scenario") ||
		strings.Contains(lower, "scenario score") ||
		strings.Contains(lower, "scenario_fail"):
		return FailureScenarioFail
	case strings.Contains(lower, "review:needs-work") ||
		strings.Contains(lower, "needs-work") ||
		strings.Contains(lower, "land: review "):
		return FailureReviewNeedsWork
	case strings.Contains(lower, "failing checks:") ||
		strings.Contains(lower, "skipped checks are not a pass") ||
		strings.Contains(lower, "timeout waiting for checks") ||
		strings.Contains(lower, "land: ci:"):
		return FailureCIFail
	case strings.Contains(lower, "verify_cmd") ||
		strings.Contains(lower, "verify_fail"):
		return FailureVerifyFail
	}

	if outcome == OutcomePaused {
		return ""
	}
	if outcome == "" && errMsg == "" {
		return ""
	}
	return FailureAgentError
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// ForRepo keeps the records that belong to repo. Records without a repo
// (hand-written or pre-#274 history) are kept: the filter must not make an
// existing ledger disappear. repo == "" keeps everything.
func ForRepo(recs []Record, repo string) []Record {
	if repo == "" {
		return recs
	}
	kept := recs[:0]
	for _, r := range recs {
		if r.Repo == "" || r.Repo == repo {
			kept = append(kept, r)
		}
	}
	return kept
}

// Path returns the ledger next to the state file.
func Path(stateFile string) string {
	return filepath.Join(filepath.Dir(stateFile), "runs.jsonl")
}

// Append writes rec as one JSON line. The file is append-only.
func Append(path string, rec Record) error {
	if rec.EndedAt.IsZero() {
		rec.EndedAt = time.Now()
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("ledger: marshal: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("ledger: dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("ledger: open: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("ledger: write: %w", err)
	}
	return nil
}

// Read returns every parsable record. Malformed lines are skipped: a
// half-written line must not make the whole history unreadable.
func Read(path string) ([]Record, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: open: %w", err)
	}
	defer f.Close()

	var recs []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		recs = append(recs, rec)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("ledger: read: %w", err)
	}
	return recs, nil
}

// AgentStats aggregates performance and usage metrics for a single agent.
type AgentStats struct {
	Runs           int           `json:"runs"`
	Completed      int           `json:"completed"`
	FirstPassCount int           `json:"first_pass_count"`
	SuccessRate    float64       `json:"success_rate"`
	FirstPassRate  float64       `json:"first_pass_rate"`
	MedianTime     time.Duration `json:"-"`
	MedianSecs     float64       `json:"median_duration_seconds"`
	TotalCostUSD   float64       `json:"total_cost_usd,omitempty"`
	TotalTokens    int           `json:"total_tokens,omitempty"`
}

// Stats is the aggregate `lead stats` prints.
type Stats struct {
	Runs               int                   `json:"runs"`
	Completed          int                   `json:"completed"`
	Failed             int                   `json:"failed"`
	Awaiting           int                   `json:"awaiting_human"`
	FirstPassCount     int                   `json:"first_pass_count"`
	FirstPassRate      float64               `json:"first_pass_rate"`
	SuccessRate        float64               `json:"success_rate"`
	MedianTime         time.Duration         `json:"-"`
	MedianSecs         float64               `json:"median_duration_seconds"`
	Reverts            int                   `json:"reverts"`
	Scenarios          int                   `json:"scenarios_passed"`
	ScenarioAll        int                   `json:"scenarios_total"`
	ConflictRecoveries int                   `json:"conflict_recoveries,omitempty"`
	TotalCostUSD       float64               `json:"total_cost_usd,omitempty"`
	TotalTokens        int                   `json:"total_tokens,omitempty"`
	ByAgent            map[string]AgentStats `json:"by_agent,omitempty"`
	ByFailureReason    map[string]int        `json:"by_failure_reason,omitempty"`
}

// Aggregate folds records into Stats. Empty input yields zeros (never NaN).
func Aggregate(recs []Record) Stats {
	var s Stats
	var durations []time.Duration
	type agentAcc struct {
		stats     AgentStats
		durations []time.Duration
	}
	agents := map[string]*agentAcc{}
	failures := map[string]int{}

	// The same revert can be recorded by finish and by a manual
	// `lead postmerge` retry; count the merge commit once (issue #275 F8).
	seenReverts := map[string]bool{}
	countRevert := func(r Record) bool {
		if r.RevertOf != "" {
			if seenReverts[r.RevertOf] {
				return false
			}
			seenReverts[r.RevertOf] = true
		}
		s.Reverts++
		return true
	}

	for _, r := range recs {
		tokens := r.InputTokens + r.OutputTokens
		s.TotalTokens += tokens
		s.TotalCostUSD += r.CostUSD
		s.ConflictRecoveries += r.ConflictRecoveries

		if r.Phase == PhaseMerge {
			// A merge event: contributes scenarios/reverts/failure taxonomy, not attempts.
			if pass, total, ok := parseScenarios(r.Scenarios); ok {
				s.Scenarios += pass
				s.ScenarioAll += total
			}
			countedRevert := true
			if r.Outcome == OutcomePostMergeFailed {
				countedRevert = countRevert(r)
			}
			if r.FailureReason != "" && (r.FailureReason != FailurePostMergeRevert || countedRevert) {
				failures[r.FailureReason]++
			}
			continue
		}

		s.Runs++
		isFirstPass := false
		switch r.Outcome {
		case OutcomeCompleted:
			s.Completed++
			if r.Attempts <= 1 && r.ConflictRecoveries == 0 {
				s.FirstPassCount++
				isFirstPass = true
			}
		case OutcomeAwaitingHuman:
			s.Awaiting++
		case OutcomePostMergeFailed:
			s.Failed++
			countRevert(r)
		default:
			s.Failed++
		}
		if r.FailureReason != "" {
			failures[r.FailureReason]++
		}
		var dur time.Duration
		if !r.StartedAt.IsZero() && !r.EndedAt.IsZero() && r.EndedAt.After(r.StartedAt) {
			dur = r.EndedAt.Sub(r.StartedAt)
			durations = append(durations, dur)
		}
		if r.Agent != "" {
			acc, ok := agents[r.Agent]
			if !ok {
				acc = &agentAcc{}
				agents[r.Agent] = acc
			}
			acc.stats.Runs++
			if r.Outcome == OutcomeCompleted {
				acc.stats.Completed++
			}
			if isFirstPass {
				acc.stats.FirstPassCount++
			}
			acc.stats.TotalTokens += tokens
			acc.stats.TotalCostUSD += r.CostUSD
			if dur > 0 {
				acc.durations = append(acc.durations, dur)
			}
		}
	}

	if s.Runs > 0 {
		s.SuccessRate = float64(s.Completed) / float64(s.Runs)
		s.FirstPassRate = float64(s.FirstPassCount) / float64(s.Runs)
	}
	if len(durations) > 0 {
		s.MedianTime = medianDuration(durations)
		s.MedianSecs = s.MedianTime.Seconds()
	}
	if len(agents) > 0 {
		s.ByAgent = make(map[string]AgentStats, len(agents))
		for name, acc := range agents {
			st := acc.stats
			if st.Runs > 0 {
				st.SuccessRate = float64(st.Completed) / float64(st.Runs)
				st.FirstPassRate = float64(st.FirstPassCount) / float64(st.Runs)
			}
			if len(acc.durations) > 0 {
				st.MedianTime = medianDuration(acc.durations)
				st.MedianSecs = st.MedianTime.Seconds()
			}
			s.ByAgent[name] = st
		}
	}
	if len(failures) > 0 {
		s.ByFailureReason = failures
	}
	return s
}

func medianDuration(durations []time.Duration) time.Duration {
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	return durations[len(durations)/2]
}

func parseScenarios(v string) (pass, total int, ok bool) {
	before, after, found := strings.Cut(v, "/")
	if !found {
		return 0, 0, false
	}
	p, err1 := strconv.Atoi(strings.TrimSpace(before))
	t, err2 := strconv.Atoi(strings.TrimSpace(after))
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return p, t, true
}

// String renders the human-readable form of Stats.
func (s Stats) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "runs: %d\n", s.Runs)
	fmt.Fprintf(&b, "completed: %d\n", s.Completed)
	fmt.Fprintf(&b, "failed: %d\n", s.Failed)
	if s.Awaiting > 0 {
		fmt.Fprintf(&b, "awaiting human: %d\n", s.Awaiting)
	}
	fmt.Fprintf(&b, "success rate: %.1f%%\n", s.SuccessRate*100)
	fmt.Fprintf(&b, "first-pass: %d/%d (%.1f%%)\n", s.FirstPassCount, s.Runs, s.FirstPassRate*100)
	if s.MedianTime > 0 {
		fmt.Fprintf(&b, "median duration: %s\n", s.MedianTime.Round(time.Second))
	}
	if s.Reverts > 0 {
		fmt.Fprintf(&b, "reverts: %d\n", s.Reverts)
	}
	if s.ScenarioAll > 0 {
		fmt.Fprintf(&b, "scenarios: %d/%d\n", s.Scenarios, s.ScenarioAll)
	}
	if s.ConflictRecoveries > 0 {
		fmt.Fprintf(&b, "conflict recoveries: %d\n", s.ConflictRecoveries)
	}
	if s.TotalTokens > 0 || s.TotalCostUSD > 0 {
		if s.TotalCostUSD > 0 {
			fmt.Fprintf(&b, "usage: %d tokens ($%.4f)\n", s.TotalTokens, s.TotalCostUSD)
		} else {
			fmt.Fprintf(&b, "usage: %d tokens\n", s.TotalTokens)
		}
	}
	if len(s.ByAgent) > 0 {
		b.WriteString("by agent:\n")
		names := make([]string, 0, len(s.ByAgent))
		for name := range s.ByAgent {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			st := s.ByAgent[name]
			line := fmt.Sprintf("  %s: %d runs, %d completed, %.1f%% success, %.1f%% first-pass",
				name, st.Runs, st.Completed, st.SuccessRate*100, st.FirstPassRate*100)
			if st.MedianTime > 0 {
				line += fmt.Sprintf(", median %s", st.MedianTime.Round(time.Second))
			}
			if st.TotalTokens > 0 || st.TotalCostUSD > 0 {
				if st.TotalCostUSD > 0 {
					line += fmt.Sprintf(", %d tokens ($%.4f)", st.TotalTokens, st.TotalCostUSD)
				} else {
					line += fmt.Sprintf(", %d tokens", st.TotalTokens)
				}
			}
			b.WriteString(line + "\n")
		}
	}
	if len(s.ByFailureReason) > 0 {
		b.WriteString("failures:\n")
		reasons := make([]string, 0, len(s.ByFailureReason))
		for r := range s.ByFailureReason {
			reasons = append(reasons, r)
		}
		sort.Slice(reasons, func(i, j int) bool {
			if s.ByFailureReason[reasons[i]] != s.ByFailureReason[reasons[j]] {
				return s.ByFailureReason[reasons[i]] > s.ByFailureReason[reasons[j]]
			}
			return reasons[i] < reasons[j]
		})
		for _, r := range reasons {
			fmt.Fprintf(&b, "  %s: %d\n", r, s.ByFailureReason[r])
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// Suggestion is a deterministic harness improvement recommendation derived from Stats.
type Suggestion struct {
	Category string `json:"category"`
	Metric   string `json:"metric"`
	Action   string `json:"action"`
}

// Suggest analyzes aggregated stats and returns deterministic harness improvement
// recommendations. Empty or insufficient histories yield nil.
func Suggest(s Stats) []Suggestion {
	if s.Runs == 0 {
		return nil
	}
	var out []Suggestion
	if s.Runs >= 3 && s.FirstPassRate < 0.5 {
		out = append(out, Suggestion{
			Category: "first_pass",
			Metric:   fmt.Sprintf("first-pass rate %.1f%% (%d/%d)", s.FirstPassRate*100, s.FirstPassCount, s.Runs),
			Action:   "Strengthen issue acceptance criteria and pre-dispatch scenarios (`lead ready` / `lead grill`) so agents succeed on the first attempt.",
		})
	}

	isFrequent := func(count int) bool {
		return count >= 2 || (s.Runs >= 2 && float64(count)/float64(s.Runs) >= 0.3)
	}

	reasonRules := []struct {
		reason   string
		category string
		action   string
	}{
		{FailureStallTimeout, "stall_timeout", "Review `stall_timeout` / `max_runtime` in inbox-config.json or split oversized issues into smaller tasks."},
		{FailureThrashingLoop, "thrashing_loop", "Inspect repeated error patterns in agent logs and add missing test fixtures, setup scripts, or AGENTS.md guidance."},
		{FailureRateLimit, "rate_limit", "Configure `fallback_agents` in inbox-config.json or reduce `--parallel` to avoid API quota exhaustion."},
		{FailureAuthError, "auth_error", "Refresh expired agent credentials/OAuth login and configure `agents.fallbacks` in inbox-config.json."},
		{FailureReviewNeedsWork, "review_needs_work", "Align implementation prompts/AGENTS.md with review standards and require local `./test/run-tests.sh` before PR creation."},
		{FailureCIFail, "ci_fail", "Ensure agents run the full local test/lint suite matching CI before opening or updating PRs."},
		{FailureVerifyFail, "verify_fail", "Review `.lead.json` `verify_cmd` failures and ensure agents run the exact command locally before stopping."},
		{FailureGuardrail, "guardrail", "Keep protected files (`AGENTS.md`, `.lead.json`, `.agents/`) out of automated agent scope unless explicitly required."},
		{FailurePostMergeRevert, "postmerge_revert", "Strengthen pre-merge CI and scenario coverage to catch regressions before landing on main."},
	}
	for _, rule := range reasonRules {
		if cnt := s.ByFailureReason[rule.reason]; cnt > 0 && isFrequent(cnt) {
			out = append(out, Suggestion{
				Category: rule.category,
				Metric:   fmt.Sprintf("%s: %d", rule.reason, cnt),
				Action:   rule.action,
			})
		}
	}

	scenarioFailures := s.ByFailureReason[FailureScenarioFail] + s.ByFailureReason[FailureScenarioError]
	if scenarioFailures > 0 && isFrequent(scenarioFailures) {
		out = append(out, Suggestion{
			Category: "scenario",
			Metric:   fmt.Sprintf("scenario failures/errors: %d", scenarioFailures),
			Action:   "Audit scenario test commands and environment prerequisites (`lead scenario`) to eliminate flaky or failing steps.",
		})
	}

	conflictCount := s.ByFailureReason[FailureMergeConflict] + s.ConflictRecoveries
	if conflictCount > 0 && isFrequent(conflictCount) {
		out = append(out, Suggestion{
			Category: "merge_conflict",
			Metric:   fmt.Sprintf("merge conflicts/recoveries: %d", conflictCount),
			Action:   "Lower `--parallel` concurrency or avoid dispatching overlapping files simultaneously.",
		})
	}

	if len(s.ByAgent) > 0 {
		names := make([]string, 0, len(s.ByAgent))
		for name := range s.ByAgent {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			st := s.ByAgent[name]
			if st.Runs >= 2 && st.SuccessRate < 0.5 {
				out = append(out, Suggestion{
					Category: "agent_performance",
					Metric:   fmt.Sprintf("agent %s success rate %.1f%% (%d/%d)", name, st.SuccessRate*100, st.Completed, st.Runs),
					Action:   fmt.Sprintf("Consider switching default/fallback agent away from %s or narrowing its task types.", name),
				})
			}
		}
	}

	return out
}

const (
	minPitfallCount         = 2
	maxRecentPitfallRecords = 100
)

// TopPitfalls extracts up to maxItems recurring (>= 2 occurrences) failure
// patterns from recent repository records, ordered by frequency descending,
// formatted as single-line guidance strings for prompt injection (issue #349).
func TopPitfalls(records []Record, maxItems int) []string {
	if maxItems <= 0 || len(records) == 0 {
		return nil
	}
	if len(records) > maxRecentPitfallRecords {
		records = records[len(records)-maxRecentPitfallRecords:]
	}
	counts := map[string]int{}
	seenReverts := map[string]bool{}
	for _, r := range records {
		if r.FailureReason == "" {
			continue
		}
		if r.FailureReason == FailurePostMergeRevert && r.RevertOf != "" {
			if seenReverts[r.RevertOf] {
				continue
			}
			seenReverts[r.RevertOf] = true
		}
		counts[r.FailureReason]++
	}
	type item struct {
		reason string
		count  int
	}
	var frequent []item
	for reason, cnt := range counts {
		if cnt >= minPitfallCount {
			frequent = append(frequent, item{reason: reason, count: cnt})
		}
	}
	if len(frequent) == 0 {
		return nil
	}
	sort.Slice(frequent, func(i, j int) bool {
		if frequent[i].count != frequent[j].count {
			return frequent[i].count > frequent[j].count
		}
		return frequent[i].reason < frequent[j].reason
	})
	if len(frequent) > maxItems {
		frequent = frequent[:maxItems]
	}
	out := make([]string, 0, len(frequent))
	for _, it := range frequent {
		out = append(out, fmt.Sprintf("%s (%dx): %s", it.reason, it.count, pitfallAdvice(it.reason)))
	}
	return out
}

func pitfallAdvice(reason string) string {
	switch reason {
	case FailureMergeConflict:
		return "rebase onto origin/main early and keep edits minimal"
	case FailureVerifyFail:
		return "run the repo verify_cmd locally and fix all failures before pushing"
	case FailureCIFail:
		return "run the full local test/lint suite matching CI before opening or updating the PR"
	case FailureReviewNeedsWork:
		return "verify acceptance criteria, edge cases, and tests before stopping at the PR"
	case FailureScenarioFail:
		return "validate issue scenario steps end-to-end with real inputs and keep worktree clean"
	case FailureScenarioError:
		return "ensure scenario prerequisites and test commands execute cleanly without errors"
	case FailureStallTimeout:
		return "keep commands bounded with timeouts and avoid silent hangs"
	case FailureThrashingLoop:
		return "stop repeating failing commands; inspect the root cause before retrying"
	case FailureGuardrail:
		return "never modify protected files (AGENTS.md, .lead.json, .github/, .claude/, etc.)"
	case FailurePostMergeRevert:
		return "verify build and smoke checks on a clean state before finishing"
	case FailureRateLimit:
		return "keep tool calls and diff inspection concise to avoid quota limits"
	case FailureAuthError:
		return "avoid repeated auth retries when credentials are missing"
	case FailureAgentError:
		return "confirm everything compiles, tests pass, and the PR is pushed cleanly"
	default:
		return "avoid repeating this failure pattern; inspect prior cause carefully"
	}
}
