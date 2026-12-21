package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/risk"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

const triageLowBody = `## Mode
implement

## Goal
add formatting helper

## Scope
internal/util/format.go

## Acceptance criteria
- [ ] ` + "`go test ./internal/util/...`" + ` passes

## シナリオ
1. ` + "`go test ./internal/util/...`" + ` exits 0

## Open questions
none
`

const triageHighBody = `## Mode
implement

## Goal
update auth flow

## Scope
internal/auth/token.go

## Acceptance criteria
- [ ] ` + "`go test ./internal/auth/...`" + ` passes

## シナリオ
1. ` + "`go test ./internal/auth/...`" + ` exits 0

## Open questions
none
`

func TestTriage_DryRunJSON(t *testing.T) {
	fake := &testutil.FakeGhClient{
		Issues: map[int]ports.Issue{
			1: {Number: 1, Title: "feat(util): format", Body: triageLowBody, Labels: []string{"needs-review", "risk:b"}},
			2: {Number: 2, Title: "fix(auth): token", Body: triageHighBody, Labels: []string{"needs-review"}},
		},
		Labeled: map[string][]ports.IssueSummary{
			"needs-review": {{Number: 1, Title: "feat(util): format"}, {Number: 2, Title: "fix(auth): token"}},
		},
	}
	stateDir := t.TempDir()
	deps := Deps{Gh: fake, StateFile: filepath.Join(stateDir, "workflows.json"), WorkDir: t.TempDir()}

	out, err := executeWith(t, deps, "triage", "--all", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("triage --dry-run --json: %v\n%s", err, out)
	}
	var got []triageItemResult
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].Issue != 1 || got[0].Risk != "risk:a" || !got[0].AutoStart || got[0].Action != "would-ready" {
		t.Errorf("got[0] = %+v", got[0])
	}
	if got[1].Issue != 2 || got[1].Risk != "risk:b" || got[1].AutoStart || got[1].Action != "would-needs-review" {
		t.Errorf("got[1] = %+v", got[1])
	}
	if len(fake.AddedLabels) != 0 || len(fake.RemovedLabels) != 0 || len(fake.Comments) != 0 {
		t.Errorf("dry-run mutated gh: added=%v removed=%v comments=%v", fake.AddedLabels, fake.RemovedLabels, fake.Comments)
	}
}

func TestTriage_AppliesTransitionsAndSuppressesDuplicateComments(t *testing.T) {
	fake := &testutil.FakeGhClient{
		Issues: map[int]ports.Issue{
			1: {Number: 1, Title: "feat(util): format", Body: triageLowBody, Labels: []string{"needs-review", "risk:b"}},
			2: {Number: 2, Title: "fix(auth): token", Body: triageHighBody, Labels: []string{"needs-review"}},
		},
		Labeled: map[string][]ports.IssueSummary{
			"needs-review": {{Number: 1, Title: "feat(util): format"}, {Number: 2, Title: "fix(auth): token"}},
		},
		CommentsByNo: map[int][]ports.Comment{},
	}
	stateDir := t.TempDir()
	deps := Deps{
		Gh:        fake,
		Git:       &fakeGitRunner{root: t.TempDir(), origin: "https://github.com/o/r.git"},
		StateFile: filepath.Join(stateDir, "workflows.json"),
		WorkDir:   t.TempDir(),
	}

	out, err := executeWith(t, deps, "triage", "--all")
	if err != nil {
		t.Fatalf("triage --all: %v\n%s", err, out)
	}
	if !slices.Contains(fake.AddedLabels, testutil.LabelCall{Number: 1, Label: "risk:a"}) ||
		!slices.Contains(fake.AddedLabels, testutil.LabelCall{Number: 1, Label: "ready"}) {
		t.Errorf("issue 1 AddedLabels = %+v", fake.AddedLabels)
	}
	if !slices.Contains(fake.RemovedLabels, testutil.LabelCall{Number: 1, Label: "needs-review"}) ||
		!slices.Contains(fake.RemovedLabels, testutil.LabelCall{Number: 1, Label: "risk:b"}) {
		t.Errorf("issue 1 RemovedLabels = %+v", fake.RemovedLabels)
	}
	if _, err := os.Stat(scenario.Path(stateDir, "o/r", 1)); err != nil {
		t.Errorf("issue 1 scenario not frozen: %v", err)
	}
	if !slices.Contains(fake.AddedLabels, testutil.LabelCall{Number: 2, Label: "risk:b"}) {
		t.Errorf("issue 2 AddedLabels = %+v", fake.AddedLabels)
	}
	if len(fake.Comments) != 1 || fake.Comments[0].Number != 2 || !strings.Contains(fake.Comments[0].Body, "internal/auth/token.go") {
		t.Errorf("Comments = %+v", fake.Comments)
	}

	// Simulate the posted comment being present on re-run: duplicate suppressed.
	fake.CommentsByNo[2] = []ports.Comment{{Author: "lead", Body: fake.Comments[0].Body}}
	fake.Issues[2] = ports.Issue{Number: 2, Title: "fix(auth): token", Body: triageHighBody, Labels: []string{"needs-review", "risk:b"}}
	if _, err := executeWith(t, deps, "triage", "2"); err != nil {
		t.Fatalf("re-run triage 2: %v", err)
	}
	if len(fake.Comments) != 1 {
		t.Errorf("duplicate comment was not suppressed: %+v", fake.Comments)
	}
	_ = risk.CommentMarker
}

func TestSay_AutoTriageFlagAndConfigBoundary(t *testing.T) {
	payload := `[{"title":"feat(util): helper","body":` + jsonQuote(t, triageLowBody) + `}]`

	t.Run("--auto-triage flag enables triage", func(t *testing.T) {
		fake := &testutil.FakeGhClient{Issues: map[int]ports.Issue{}}
		ag := &recordingSpecAgent{Output: payload}
		stateDir := t.TempDir()
		deps := Deps{Gh: fake, SpecAgent: ag, StateFile: filepath.Join(stateDir, "workflows.json"), WorkDir: t.TempDir()}

		out, err := executeSay(t, deps, "helper", "--agent", "claude", "--auto-triage", "--dry-run")
		if err != nil {
			t.Fatalf("say --auto-triage: %v\n%s", err, out)
		}
		if !strings.Contains(out, "risk:a -> auto-start (ready)") {
			t.Errorf("output = %q", out)
		}
	})

	t.Run("repo auto_start_low_risk=true cannot escalate global false", func(t *testing.T) {
		repo := setupRepoWithBaseLeadJSON(t, `{"auto_start_low_risk":true}`, "")
		stateDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stateDir, "inbox-config.json"), []byte(`{"auto_start_low_risk":false}`), 0o644); err != nil {
			t.Fatal(err)
		}
		fake := &testutil.FakeGhClient{Issues: map[int]ports.Issue{}}
		ag := &recordingSpecAgent{Output: payload}
		deps := Deps{Gh: fake, SpecAgent: ag, StateFile: filepath.Join(stateDir, "workflows.json"), WorkDir: repo}

		out, err := executeSay(t, deps, "helper", "--agent", "claude", "--dry-run")
		if err != nil {
			t.Fatalf("say: %v\n%s", err, out)
		}
		if strings.Contains(out, "auto-start (ready)") {
			t.Errorf("repo config escalated global false to auto-triage:\n%s", out)
		}
		if !strings.Contains(out, "labels: needs-review") {
			t.Errorf("expected plain needs-review without auto-triage:\n%s", out)
		}
	})

	t.Run("global true enables auto-triage unless repo sets false", func(t *testing.T) {
		repo := setupRepoWithBaseLeadJSON(t, `{"auto_start_low_risk":false}`, "")
		stateDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stateDir, "inbox-config.json"), []byte(`{"auto_start_low_risk":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		fake := &testutil.FakeGhClient{Issues: map[int]ports.Issue{}}
		ag := &recordingSpecAgent{Output: payload}
		deps := Deps{Gh: fake, SpecAgent: ag, StateFile: filepath.Join(stateDir, "workflows.json"), WorkDir: repo}

		out, err := executeSay(t, deps, "helper", "--agent", "claude", "--dry-run")
		if err != nil {
			t.Fatalf("say: %v\n%s", err, out)
		}
		if strings.Contains(out, "auto-start (ready)") {
			t.Errorf("repo false did not opt out of auto-triage:\n%s", out)
		}
	})
}

func jsonQuote(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
