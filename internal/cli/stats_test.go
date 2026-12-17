package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kuwa72/lead-cli/internal/ledger"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

func seedStatsLedger(t *testing.T, stateFile string, recs []ledger.Record) {
	t.Helper()
	path := ledger.Path(stateFile)
	for _, r := range recs {
		if err := ledger.Append(path, r); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStats_TextAndJSONIncludeNewMetrics(t *testing.T) {
	tmp := t.TempDir()
	stateFile := filepath.Join(tmp, "workflows.json")
	t.Setenv("LEAD_STATE_FILE", stateFile)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	seedStatsLedger(t, stateFile, []ledger.Record{
		{
			Repo: "o/r", Issue: 1, Phase: ledger.PhaseRun, Agent: "claude",
			Outcome: ledger.OutcomeCompleted, Attempts: 1,
			StartedAt: base, EndedAt: base.Add(5 * time.Minute),
			InputTokens: 1000, OutputTokens: 200, CostUSD: 0.04, ToolCalls: 6,
		},
		{
			Repo: "o/r", Issue: 2, Phase: ledger.PhaseRun, Agent: "claude",
			Outcome: ledger.OutcomeCompleted, Attempts: 1, ConflictRecoveries: 1,
			StartedAt: base, EndedAt: base.Add(15 * time.Minute),
			InputTokens: 800, OutputTokens: 150, CostUSD: 0.03, ToolCalls: 4,
		},
		{
			Repo: "o/r", Issue: 3, Phase: ledger.PhaseRun, Agent: "codex",
			Outcome: ledger.OutcomeBlocked, Attempts: 3, FailureReason: ledger.FailureStallTimeout,
			StartedAt: base, EndedAt: base.Add(30 * time.Minute),
			InputTokens: 1200, OutputTokens: 100, CostUSD: 0.05, ToolCalls: 9,
		},
	})

	deps := Deps{
		Gh:      &testutil.FakeGhClient{},
		Git:     &fakeGitRunner{root: tmp, origin: "https://github.com/o/r.git"},
		WorkDir: tmp,
	}

	out, err := runLeadCmd(t, deps, "stats")
	if err != nil {
		t.Fatalf("stats: %v\n%s", err, out)
	}
	for _, want := range []string{
		"runs: 3",
		"first-pass: 1/3 (33.3%)",
		"conflict recoveries: 1",
		"usage: 3450 tokens ($0.1200)",
		"by agent:",
		"claude:",
		"codex:",
		"failures:",
		"stall_timeout: 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stats output missing %q:\n%s", want, out)
		}
	}

	jsonOut, err := runLeadCmd(t, deps, "stats", "--json")
	if err != nil {
		t.Fatalf("stats --json: %v\n%s", err, jsonOut)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("unmarshal stats json: %v\n%s", err, jsonOut)
	}
	if parsed["first_pass_count"] != float64(1) {
		t.Errorf("first_pass_count = %v, want 1", parsed["first_pass_count"])
	}
	if parsed["conflict_recoveries"] != float64(1) {
		t.Errorf("conflict_recoveries = %v, want 1", parsed["conflict_recoveries"])
	}
	if parsed["total_tokens"] != float64(3450) {
		t.Errorf("total_tokens = %v, want 3450", parsed["total_tokens"])
	}
	if _, ok := parsed["by_agent"]; !ok {
		t.Errorf("missing by_agent in %s", jsonOut)
	}
	if _, ok := parsed["by_failure_reason"]; !ok {
		t.Errorf("missing by_failure_reason in %s", jsonOut)
	}
}

func TestStats_SuggestTextAndJSON(t *testing.T) {
	tmp := t.TempDir()
	stateFile := filepath.Join(tmp, "workflows.json")
	t.Setenv("LEAD_STATE_FILE", stateFile)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	seedStatsLedger(t, stateFile, []ledger.Record{
		{Repo: "o/r", Issue: 1, Phase: ledger.PhaseRun, Agent: "codex", Outcome: ledger.OutcomeBlocked, FailureReason: ledger.FailureStallTimeout, StartedAt: base, EndedAt: base.Add(30 * time.Minute)},
		{Repo: "o/r", Issue: 2, Phase: ledger.PhaseRun, Agent: "codex", Outcome: ledger.OutcomeBlocked, FailureReason: ledger.FailureStallTimeout, StartedAt: base, EndedAt: base.Add(30 * time.Minute)},
		{Repo: "o/r", Issue: 3, Phase: ledger.PhaseRun, Agent: "claude", Outcome: ledger.OutcomeCompleted, Attempts: 1, StartedAt: base, EndedAt: base.Add(10 * time.Minute)},
	})

	deps := Deps{
		Gh:      &testutil.FakeGhClient{},
		Git:     &fakeGitRunner{root: tmp, origin: "https://github.com/o/r.git"},
		WorkDir: tmp,
	}

	out, err := runLeadCmd(t, deps, "stats", "--suggest")
	if err != nil {
		t.Fatalf("stats --suggest: %v\n%s", err, out)
	}
	for _, want := range []string{"suggestions:", "stall_timeout", "first_pass"} {
		if !strings.Contains(out, want) {
			t.Errorf("stats --suggest output missing %q:\n%s", want, out)
		}
	}

	jsonOut, err := runLeadCmd(t, deps, "stats", "--json", "--suggest")
	if err != nil {
		t.Fatalf("stats --json --suggest: %v\n%s", err, jsonOut)
	}
	var parsed struct {
		Runs        int                 `json:"runs"`
		Suggestions []ledger.Suggestion `json:"suggestions"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("unmarshal stats --json --suggest: %v\n%s", err, jsonOut)
	}
	if parsed.Runs != 3 || len(parsed.Suggestions) == 0 {
		t.Fatalf("parsed = %+v, want runs=3 and non-empty suggestions", parsed)
	}

	// Empty state with --suggest must not crash.
	emptyFile := filepath.Join(t.TempDir(), "workflows.json")
	t.Setenv("LEAD_STATE_FILE", emptyFile)
	_ = os.MkdirAll(filepath.Dir(emptyFile), 0o755)
	emptyOut, err := runLeadCmd(t, deps, "stats", "--suggest")
	if err != nil {
		t.Fatalf("empty stats --suggest: %v", err)
	}
	if !strings.Contains(emptyOut, "no runs recorded") {
		t.Errorf("empty stats --suggest = %q", emptyOut)
	}
}
