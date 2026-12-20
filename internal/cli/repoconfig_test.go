package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuwa72/lead-cli/internal/adapters/git"
	"github.com/kuwa72/lead-cli/internal/dispatch"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

func runGitCLI(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupRepoWithBaseLeadJSON(t *testing.T, baseJSON, tamperedWorktreeJSON string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	runGitCLI(t, filepath.Dir(bare), "init", "--bare", "--initial-branch=main", bare)

	seed := filepath.Join(t.TempDir(), "seed")
	runGitCLI(t, filepath.Dir(seed), "init", "--initial-branch=main", seed)
	if err := os.WriteFile(filepath.Join(seed, ".lead.json"), []byte(baseJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, seed, "add", ".lead.json")
	runGitCLI(t, seed, "commit", "-m", "add .lead.json")
	runGitCLI(t, seed, "remote", "add", "origin", bare)
	runGitCLI(t, seed, "push", "-u", "origin", "main")

	clone := filepath.Join(t.TempDir(), "clone")
	runGitCLI(t, filepath.Dir(clone), "clone", bare, clone)
	runGitCLI(t, clone, "remote", "set-url", "origin", "https://github.com/o/r.git")
	if tamperedWorktreeJSON != "" {
		if err := os.WriteFile(filepath.Join(clone, ".lead.json"), []byte(tamperedWorktreeJSON), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return clone
}

func TestFinish_WiresRepoConfigFromBaseBranch(t *testing.T) {
	baseJSON := `{
  "protected_paths": ["deploy/"],
  "high_risk_paths": ["billing/*"],
  "max_diff_files": 2,
  "max_diff_lines": 10
}`
	tampered := `{
  "protected_paths": [],
  "high_risk_paths": [],
  "max_diff_files": 999,
  "max_diff_lines": 99999
}`
	repo := setupRepoWithBaseLeadJSON(t, baseJSON, tampered)

	t.Run("protected_paths pauses merge", func(t *testing.T) {
		stateFile := filepath.Join(t.TempDir(), "wf.json")
		fake := seedFinishRecord(t, stateFile, nil)
		fake.Files = []string{"deploy/app.yaml"}

		out, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile, WorkDir: repo}, "finish", "36", "--merge")
		if err != nil {
			t.Fatalf("finish: %v\n%s", err, out)
		}
		if len(fake.MergeCalls) != 0 || !strings.Contains(out, "deploy/app.yaml") {
			t.Errorf("merges=%v out=%q; want guardrail pause for deploy/app.yaml", fake.MergeCalls, out)
		}
	})

	t.Run("high_risk_paths pauses auto-merge", func(t *testing.T) {
		stateFile := filepath.Join(t.TempDir(), "wf.json")
		fake := seedFinishRecord(t, stateFile, nil)
		fake.Files = []string{"billing/charge.go"}

		out, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile, WorkDir: repo}, "finish", "36", "--merge")
		if err != nil {
			t.Fatalf("finish: %v\n%s", err, out)
		}
		if len(fake.MergeCalls) != 0 || !strings.Contains(out, "billing/charge.go") {
			t.Errorf("merges=%v out=%q; want high-risk pause for billing/charge.go", fake.MergeCalls, out)
		}
	})

	t.Run("max_diff_files pauses auto-merge", func(t *testing.T) {
		stateFile := filepath.Join(t.TempDir(), "wf.json")
		fake := seedFinishRecord(t, stateFile, nil)
		fake.Files = []string{"a.go", "b.go", "c.go"}

		out, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile, WorkDir: repo}, "finish", "36", "--merge")
		if err != nil {
			t.Fatalf("finish: %v\n%s", err, out)
		}
		if len(fake.MergeCalls) != 0 || !strings.Contains(out, "blast radius") {
			t.Errorf("merges=%v out=%q; want blast radius pause", fake.MergeCalls, out)
		}
	})
}

func TestReview_WiresRepoConfigAgentFromBaseBranch(t *testing.T) {
	baseJSON := `{"agents":{"review":"gemini"},"scenario_timeout":"7m"}`
	tampered := `{"agents":{"review":"codex"},"scenario_timeout":"1s"}`
	repo := setupRepoWithBaseLeadJSON(t, baseJSON, tampered)

	headSHA := runGitCLI(t, repo, "rev-parse", "HEAD")
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := &testutil.FakeGhClient{
		PR:        ports.PRInfo{Number: 7, State: "OPEN"},
		PRHeadSHA: headSHA,
		Issues:    map[int]ports.Issue{36: {Number: 36, Title: "x", Body: "body"}},
		PrBodies:  map[int]string{7: "Closes #36"},
		PrDiffs:   map[int]string{7: "diff --git a/a.go b/a.go\n+1\n"},
	}
	ag := &recordingSpecAgent{Output: "ok\nVERDICT: pass\n"}

	out, err := executeWith(t, Deps{
		Gh: fake, SpecAgent: ag, StateFile: stateFile, WorkDir: repo,
	}, "review", "7", "--issue", "36")
	if err != nil {
		t.Fatalf("review: %v\n%s", err, out)
	}
	if len(ag.Argv) != 1 || ag.Argv[0][0] != "gemini" {
		t.Errorf("review agent argv = %q, want gemini from origin/main .lead.json", ag.Argv)
	}
}

type concurrencyLauncher struct {
	mu        sync.Mutex
	active    int
	maxActive int
	argv      [][]string
}

func (l *concurrencyLauncher) Start(_ context.Context, _ string, argv []string, _ string) (dispatch.Process, error) {
	l.mu.Lock()
	l.argv = append(l.argv, argv)
	l.active++
	if l.active > l.maxActive {
		l.maxActive = l.active
	}
	l.mu.Unlock()
	return &concurrencyProc{l: l}, nil
}

type concurrencyProc struct{ l *concurrencyLauncher }

func (p *concurrencyProc) Pid() int { return 4242 }
func (p *concurrencyProc) Wait() error {
	time.Sleep(40 * time.Millisecond)
	p.l.mu.Lock()
	p.l.active--
	p.l.mu.Unlock()
	return nil
}

func TestDispatch_WiresRepoConfigAgentEffectiveParallelAndVerifyCmd(t *testing.T) {
	baseJSON := `{"agents":{"impl":"codex"},"parallel":1,"verify_cmd":"test -f verified.ok"}`
	tampered := `{"agents":{"impl":"agy"},"parallel":5,"verify_cmd":"true"}`
	repo := setupRepoWithBaseLeadJSON(t, baseJSON, tampered)

	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := &testutil.FakeGhClient{
		Issues: map[int]ports.Issue{
			1: {Number: 1, Title: "one", Body: "body", State: "OPEN"},
			2: {Number: 2, Title: "two", Body: "body", State: "OPEN"},
		},
		Labeled: map[string][]ports.IssueSummary{
			"ready": {
				{Number: 1, Title: "one"},
				{Number: 2, Title: "two"},
			},
		},
	}
	l := &concurrencyLauncher{}
	t.Cleanup(func() {
		_ = git.New().WorktreeRemove(repo, filepath.Join(repo, ".worktrees", "issue-1"), true)
		_ = git.New().WorktreeRemove(repo, filepath.Join(repo, ".worktrees", "issue-2"), true)
	})

	out, err := executeWith(t, Deps{
		Gh:        fake,
		Git:       &fakeGitRunner{root: repo, origin: "https://github.com/o/r.git"},
		Launcher:  l,
		StateFile: stateFile,
		WorkDir:   repo,
	}, "dispatch", "--once", "--parallel", "4")
	if err != nil {
		t.Fatalf("dispatch --once: %v\n%s", err, out)
	}
	if l.maxActive != 1 {
		t.Fatalf("max concurrent launches = %d, want 1 (effective parallel min(4,1)=1)", l.maxActive)
	}
	if len(l.argv) != 2 || l.argv[0][0] != "codex" {
		t.Errorf("launched agent = %q, want codex from origin/main .lead.json", l.argv)
	}
	// verify_cmd (`test -f verified.ok`) failed, so VerifyAttempts incremented to 1.
	w, ok, err := (&state.Store{Path: stateFile}).Get(1, "")
	if err != nil || !ok {
		t.Fatalf("Store.Get(1): ok=%v err=%v", ok, err)
	}
	if w.VerifyAttempts != 1 {
		t.Errorf("VerifyAttempts = %d, want 1 (verify_cmd must run from base .lead.json)", w.VerifyAttempts)
	}
}

func TestLand_RejectsInvalidRepoConfig(t *testing.T) {
	repo := setupRepoWithBaseLeadJSON(t, `{"agents":{"impl":"evil-agent"}}`, "")
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := seedFinishRecord(t, stateFile, nil)
	t.Setenv("LEAD_TEST_SKIP_LAND_CI", "1")
	fakeLead := filepath.Join(t.TempDir(), "fake-lead")
	if err := os.WriteFile(fakeLead, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEAD_LAND_BIN", fakeLead)

	_, err := executeWith(t, Deps{Gh: fake, StateFile: stateFile, WorkDir: repo}, "land", "36", "--pr", "7")
	if err == nil || !strings.Contains(err.Error(), "unknown agent") {
		t.Fatalf("land error = %v, want unknown agent validation error", err)
	}
}

func TestInbox_LoadsRepoConfigAndWarnsOnInvalid(t *testing.T) {
	repo := setupRepoWithBaseLeadJSON(t, `{"agents":{"impl":"evil-agent"}}`, "")
	stateFile := filepath.Join(t.TempDir(), "wf.json")
	fake := &testutil.FakeGhClient{}
	t.Setenv("LEAD_TEST_INBOX_KEYS", "q")
	t.Setenv("LEAD_TEST_SKIP_POSTMERGE", "1")

	out, err := executeWith(t, Deps{
		Gh:        fake,
		Git:       &fakeGitRunner{root: repo, origin: "https://github.com/o/r.git"},
		StateFile: stateFile,
		WorkDir:   repo,
	})
	if err != nil {
		t.Fatalf("inbox headless quit: %v\n%s", err, out)
	}
}
