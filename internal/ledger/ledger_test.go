package ledger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAppendReadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.jsonl")
	start := time.Date(2026, 10, 29, 1, 0, 0, 0, time.UTC)
	rec := Record{
		Repo: "o/r", Issue: 274, Agent: "devin", Mode: "implement",
		StartedAt: start, EndedAt: start.Add(90 * time.Minute),
		Outcome: OutcomeCompleted, Attempts: 1, PR: 282, Scenarios: "2/2",
	}
	if err := Append(path, rec); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("records = %d, want 1", len(got))
	}
	if got[0].Issue != 274 || got[0].Outcome != OutcomeCompleted || got[0].Scenarios != "2/2" {
		t.Fatalf("record = %+v", got[0])
	}
}

func TestReadMissingFileIsEmpty(t *testing.T) {
	recs, err := Read(filepath.Join(t.TempDir(), "absent.jsonl"))
	if err != nil || len(recs) != 0 {
		t.Fatalf("recs=%v err=%v, want empty", recs, err)
	}
}

func TestReadSkipsMalformedLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.jsonl")
	body := `{"issue":1,"outcome":"completed"}
not json
{"issue":2,"outcome":"blocked"}
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	recs, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].Issue != 1 || recs[1].Issue != 2 {
		t.Fatalf("recs = %+v", recs)
	}
}

func TestAggregateSuccessRate(t *testing.T) {
	recs := []Record{
		{Outcome: OutcomeCompleted},
		{Outcome: OutcomeCompleted},
		{Outcome: OutcomeBlocked},
	}
	s := Aggregate(recs)
	if s.Runs != 3 || s.Completed != 2 || s.Failed != 1 {
		t.Fatalf("stats = %+v", s)
	}
	if got := s.SuccessRate; got < 0.666 || got > 0.667 {
		t.Fatalf("success rate = %v, want ~0.667", got)
	}
	if !strings.Contains(s.String(), "success rate: 66.7%") {
		t.Fatalf("String() = %q", s.String())
	}
}

func TestAggregateEmpty(t *testing.T) {
	s := Aggregate(nil)
	if s.Runs != 0 || s.SuccessRate != 0 {
		t.Fatalf("stats = %+v, want zeros", s)
	}
	if !strings.Contains(s.String(), "success rate: 0.0%") {
		t.Fatalf("String() = %q", s.String())
	}
}

func TestAggregateMedianAndScenarios(t *testing.T) {
	base := time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
	recs := []Record{
		{Phase: PhaseRun, StartedAt: base, EndedAt: base.Add(10 * time.Minute), Outcome: OutcomeCompleted},
		{Phase: PhaseRun, StartedAt: base, EndedAt: base.Add(30 * time.Minute), Outcome: OutcomeCompleted},
		{Phase: PhaseRun, StartedAt: base, EndedAt: base.Add(20 * time.Minute), Outcome: OutcomePostMergeFailed},
		{Phase: PhaseMerge, Outcome: OutcomeCompleted, Scenarios: "1/2"},
		{Phase: PhaseMerge, Outcome: OutcomeCompleted, Scenarios: "2/2"},
	}
	s := Aggregate(recs)
	if s.MedianTime != 20*time.Minute {
		t.Fatalf("median = %v, want 20m", s.MedianTime)
	}
	if s.Scenarios != 3 || s.ScenarioAll != 4 {
		t.Fatalf("scenarios = %d/%d, want 3/4", s.Scenarios, s.ScenarioAll)
	}
	if s.Reverts != 1 {
		t.Fatalf("reverts = %d, want 1", s.Reverts)
	}
}

func TestPathIsNextToStateFile(t *testing.T) {
	if got := Path("/home/u/.local/state/lead/workflows.json"); got != "/home/u/.local/state/lead/runs.jsonl" {
		t.Fatalf("Path = %q", got)
	}
}

func TestAggregateAwaitingIsNotFailed(t *testing.T) {
	s := Aggregate([]Record{
		{Outcome: OutcomeCompleted},
		{Outcome: OutcomeAwaitingHuman},
	})
	if s.Failed != 0 || s.Awaiting != 1 {
		t.Fatalf("stats = %+v, want failed=0 awaiting=1", s)
	}
	if !strings.Contains(s.String(), "awaiting human: 1") {
		t.Fatalf("String() = %q", s.String())
	}
}

func TestAggregateMergePhaseIsNotARun(t *testing.T) {
	s := Aggregate([]Record{
		{Phase: PhaseRun, Outcome: OutcomeCompleted},
		{Phase: PhaseMerge, Outcome: OutcomeCompleted, Scenarios: "2/2"},
	})
	if s.Runs != 1 || s.Completed != 1 {
		t.Fatalf("stats = %+v, want one run", s)
	}
	if s.Scenarios != 2 || s.ScenarioAll != 2 {
		t.Fatalf("scenarios = %d/%d, want 2/2 from the merge record", s.Scenarios, s.ScenarioAll)
	}
}

func TestReadLegacyRecordsWithoutNewFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.jsonl")
	legacy := `{"repo":"o/r","issue":1,"phase":"run","agent":"devin","started_at":"2026-10-29T01:00:00Z","ended_at":"2026-10-29T01:10:00Z","outcome":"completed","attempts":1,"pr":10}
{"repo":"o/r","issue":2,"phase":"run","agent":"claude","started_at":"2026-10-29T02:00:00Z","ended_at":"2026-10-29T02:20:00Z","outcome":"blocked","attempts":3}
`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	recs, err := Read(path)
	if err != nil {
		t.Fatalf("Read legacy: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("len = %d, want 2", len(recs))
	}
	if recs[0].FailureReason != "" || recs[0].InputTokens != 0 || recs[0].CostUSD != 0 || recs[0].ToolCalls != 0 || recs[0].ConflictRecoveries != 0 {
		t.Errorf("legacy record should zero-default new fields, got %+v", recs[0])
	}
}

func TestClassifyFailure(t *testing.T) {
	cases := []struct {
		name    string
		outcome string
		errMsg  string
		want    string
	}{
		{"completed is empty", OutcomeCompleted, "", ""},
		{"awaiting human is empty", OutcomeAwaitingHuman, "", ""},
		{"postmerge failed", OutcomePostMergeFailed, "smoke failed", FailurePostMergeRevert},
		{"guardrail outcome", OutcomeGuardrail, "", FailureGuardrail},
		{"guardrail message", OutcomeBlocked, "requires --override-guardrail", FailureGuardrail},
		{"merge conflict", OutcomeRetry, "PR #9: merge conflict; resolve it first", FailureMergeConflict},
		{"thrashing", OutcomeRetry, "stalled: thrashing: repeated failure 5 times", FailureThrashingLoop},
		{"stall timeout", OutcomeRetry, "stalled: stall: agent produced no output for 30m", FailureStallTimeout},
		{"max runtime", OutcomeBlocked, "stalled: max_runtime: agent exceeded maximum runtime", FailureStallTimeout},
		{"rate limit", OutcomeRetry, "error: 429 Too Many Requests - rate limit exceeded", FailureRateLimit},
		{"auth 401", OutcomeRetry, "401 Unauthorized", FailureAuthError},
		{"oauth expired", OutcomeBlocked, "OAuth session expired", FailureAuthError},
		{"invalid auth header", OutcomeError, "Invalid 'Authorization' header", FailureAuthError},
		{"auth failed", OutcomeRetry, "authentication failed", FailureAuthError},
		{"not logged in", OutcomeRetry, "not logged in", FailureAuthError},
		{"login required", OutcomeRetry, "login required", FailureAuthError},
		{"scenario error", OutcomePaused, "scenario harness failed (scenarios=error)", FailureScenarioError},
		{"scenario fail", OutcomePaused, "generated scenarios are 1/2; fix failing steps", FailureScenarioFail},
		{"review needs work", OutcomeRetry, "land: review 9 --issue 7: exit status 1\nVERDICT: needs-work", FailureReviewNeedsWork},
		{"ci fail", OutcomeError, "PR #9: failing checks: test, lint", FailureCIFail},
		{"agent error fallback", OutcomeBlocked, "agent exited without closing the issue", FailureAgentError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyFailure(tc.outcome, tc.errMsg); got != tc.want {
				t.Errorf("ClassifyFailure(%q, %q) = %q, want %q", tc.outcome, tc.errMsg, got, tc.want)
			}
		})
	}
}

func TestAggregateFirstPassByAgentFailuresAndUsage(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	recs := []Record{
		{
			Phase: PhaseRun, Agent: "claude", Outcome: OutcomeCompleted, Attempts: 1,
			StartedAt: base, EndedAt: base.Add(10 * time.Minute),
			InputTokens: 1000, OutputTokens: 200, CostUSD: 0.05, ToolCalls: 8,
		},
		{
			Phase: PhaseRun, Agent: "claude", Outcome: OutcomeCompleted, Attempts: 2,
			StartedAt: base, EndedAt: base.Add(20 * time.Minute),
			InputTokens: 1500, OutputTokens: 300, CostUSD: 0.07, ToolCalls: 12,
		},
		{
			Phase: PhaseRun, Agent: "claude", Outcome: OutcomeCompleted, Attempts: 1, ConflictRecoveries: 1,
			StartedAt: base, EndedAt: base.Add(30 * time.Minute),
			InputTokens: 500, OutputTokens: 100, CostUSD: 0.02, ToolCalls: 4,
		},
		{
			Phase: PhaseRun, Agent: "codex", Outcome: OutcomeBlocked, Attempts: 3, FailureReason: FailureStallTimeout,
			StartedAt: base, EndedAt: base.Add(40 * time.Minute),
			InputTokens: 2000, OutputTokens: 400, CostUSD: 0.10, ToolCalls: 15,
		},
		{
			Phase: PhaseMerge, Outcome: OutcomeError, FailureReason: FailureCIFail,
		},
	}

	s := Aggregate(recs)
	if s.Runs != 4 || s.Completed != 3 || s.Failed != 1 {
		t.Fatalf("basic counts = %+v", s)
	}
	if s.FirstPassCount != 1 {
		t.Errorf("FirstPassCount = %d, want 1", s.FirstPassCount)
	}
	if s.FirstPassRate < 0.249 || s.FirstPassRate > 0.251 {
		t.Errorf("FirstPassRate = %v, want 0.25", s.FirstPassRate)
	}
	if s.ConflictRecoveries != 1 {
		t.Errorf("ConflictRecoveries = %d, want 1", s.ConflictRecoveries)
	}
	if s.TotalTokens != 6000 {
		t.Errorf("TotalTokens = %d, want 6000", s.TotalTokens)
	}
	if s.TotalCostUSD < 0.239 || s.TotalCostUSD > 0.241 {
		t.Errorf("TotalCostUSD = %v, want 0.24", s.TotalCostUSD)
	}
	if s.ByFailureReason[FailureStallTimeout] != 1 || s.ByFailureReason[FailureCIFail] != 1 {
		t.Errorf("ByFailureReason = %+v", s.ByFailureReason)
	}

	cl, ok := s.ByAgent["claude"]
	if !ok {
		t.Fatalf("missing claude in ByAgent: %+v", s.ByAgent)
	}
	if cl.Runs != 3 || cl.Completed != 3 || cl.SuccessRate != 1.0 {
		t.Errorf("claude stats = %+v", cl)
	}
	if cl.FirstPassRate < 0.33 || cl.FirstPassRate > 0.34 {
		t.Errorf("claude FirstPassRate = %v, want ~0.333", cl.FirstPassRate)
	}
	if cl.TotalTokens != 3600 || cl.MedianTime != 20*time.Minute {
		t.Errorf("claude tokens/median = %+v", cl)
	}
	cx := s.ByAgent["codex"]
	if cx.Runs != 1 || cx.Completed != 0 || cx.TotalTokens != 2400 {
		t.Errorf("codex stats = %+v", cx)
	}

	rendered := s.String()
	for _, want := range []string{"first-pass:", "by agent:", "claude:", "failures:", "stall_timeout: 1", "conflict recoveries: 1"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("Stats.String() missing %q:\n%s", want, rendered)
		}
	}
}

func TestSuggestDeterministic(t *testing.T) {
	if got := Suggest(Aggregate(nil)); len(got) != 0 {
		t.Fatalf("Suggest on empty = %+v, want empty", got)
	}

	s := Stats{
		Runs:               6,
		Completed:          2,
		Failed:             4,
		SuccessRate:        2.0 / 6.0,
		FirstPassCount:     1,
		FirstPassRate:      1.0 / 6.0,
		ConflictRecoveries: 2,
		ByFailureReason: map[string]int{
			FailureStallTimeout: 2,
			FailureRateLimit:    2,
		},
		ByAgent: map[string]AgentStats{
			"codex": {Runs: 3, Completed: 0, SuccessRate: 0},
		},
	}
	suggestions := Suggest(s)
	if len(suggestions) < 4 {
		t.Fatalf("expected multiple suggestions, got %+v", suggestions)
	}
	cats := map[string]bool{}
	for _, sg := range suggestions {
		if sg.Category == "" || sg.Metric == "" || sg.Action == "" {
			t.Errorf("incomplete suggestion: %+v", sg)
		}
		cats[sg.Category] = true
	}
	for _, want := range []string{"first_pass", "stall_timeout", "rate_limit", "merge_conflict", "agent_performance"} {
		if !cats[want] {
			t.Errorf("missing suggestion category %q in %+v", want, suggestions)
		}
	}
}

func TestClassifyAndSuggestVerifyFail(t *testing.T) {
	if got := ClassifyFailure(OutcomeRetry, "verify_cmd (go test ./...) failed: exit status 1"); got != FailureVerifyFail {
		t.Errorf("ClassifyFailure(verify_cmd) = %q, want %q", got, FailureVerifyFail)
	}
	if got := ClassifyFailure(OutcomeBlocked, "verify_fail"); got != FailureVerifyFail {
		t.Errorf("ClassifyFailure(verify_fail) = %q, want %q", got, FailureVerifyFail)
	}
	suggestions := Suggest(Stats{
		Runs: 4,
		ByFailureReason: map[string]int{
			FailureVerifyFail: 2,
		},
	})
	found := false
	for _, sg := range suggestions {
		if sg.Category == "verify_fail" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Suggest missing verify_fail category: %+v", suggestions)
	}
}

func TestTopPitfalls(t *testing.T) {
	if got := TopPitfalls(nil, 3); len(got) != 0 {
		t.Fatalf("TopPitfalls(nil) = %v, want empty", got)
	}
	// Single failures (< 2 occurrences) must not be emitted.
	single := []Record{
		{Outcome: OutcomeCompleted},
		{Outcome: OutcomeRetry, FailureReason: FailureMergeConflict},
		{Outcome: OutcomeRetry, FailureReason: FailureVerifyFail},
	}
	if got := TopPitfalls(single, 3); len(got) != 0 {
		t.Fatalf("TopPitfalls(single) = %v, want empty", got)
	}

	recs := []Record{
		{Outcome: OutcomeRetry, FailureReason: FailureMergeConflict},
		{Outcome: OutcomeRetry, FailureReason: FailureMergeConflict},
		{Outcome: OutcomeRetry, FailureReason: FailureMergeConflict},
		{Outcome: OutcomeRetry, FailureReason: FailureVerifyFail},
		{Outcome: OutcomeBlocked, FailureReason: FailureVerifyFail},
		{Outcome: OutcomeRetry, FailureReason: FailureCIFail},
		{Outcome: OutcomeRetry, FailureReason: FailureCIFail},
		{Outcome: OutcomeRetry, FailureReason: FailureGuardrail},
		{Outcome: OutcomeRetry, FailureReason: FailureGuardrail},
		{Outcome: OutcomeRetry, FailureReason: FailureStallTimeout},
	}
	got := TopPitfalls(recs, 3)
	if len(got) != 3 {
		t.Fatalf("TopPitfalls len = %d (%v), want 3", len(got), got)
	}
	if !strings.HasPrefix(got[0], "merge_conflict (3x): ") {
		t.Errorf("got[0] = %q, want prefix 'merge_conflict (3x): '", got[0])
	}
	// Tie between ci_fail (2x), guardrail (2x), verify_fail (2x) breaks alphabetically.
	if !strings.HasPrefix(got[1], "ci_fail (2x): ") {
		t.Errorf("got[1] = %q, want prefix 'ci_fail (2x): '", got[1])
	}
	if !strings.HasPrefix(got[2], "guardrail (2x): ") {
		t.Errorf("got[2] = %q, want prefix 'guardrail (2x): '", got[2])
	}
}
