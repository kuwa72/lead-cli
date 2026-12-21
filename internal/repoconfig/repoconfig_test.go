package repoconfig

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func runGit(t *testing.T, dir string, args ...string) string {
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

func initOriginAndClone(t *testing.T, mainFiles map[string]string) (bare, clone string) {
	t.Helper()
	bare = filepath.Join(t.TempDir(), "origin.git")
	runGit(t, filepath.Dir(bare), "init", "--bare", "--initial-branch=main", bare)

	seed := filepath.Join(t.TempDir(), "seed")
	runGit(t, filepath.Dir(seed), "init", "--initial-branch=main", seed)
	for rel, content := range mainFiles {
		p := filepath.Join(seed, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if len(mainFiles) == 0 {
		if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("init\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, seed, "add", ".")
	runGit(t, seed, "commit", "-m", "initial")
	runGit(t, seed, "remote", "add", "origin", bare)
	runGit(t, seed, "push", "-u", "origin", "main")

	clone = filepath.Join(t.TempDir(), "clone")
	runGit(t, filepath.Dir(clone), "clone", bare, clone)
	return bare, clone
}

func TestLoadFromBase_IgnoresTamperedWorktreeAndPRBranch(t *testing.T) {
	baseJSON := `{
  "verify_cmd": "go test ./...",
  "parallel": 2,
  "protected_paths": ["deploy/", "Makefile"],
  "high_risk_paths": ["payments/*"],
  "max_diff_files": 15,
  "max_diff_lines": 800,
  "scenario_timeout": "12m",
  "agents": {
    "spec": "codex",
    "impl": "claude",
    "review": "gemini"
  }
}`
	_, clone := initOriginAndClone(t, map[string]string{".lead.json": baseJSON})

	// Switch to a PR branch and tamper with .lead.json in both a commit and the working tree.
	runGit(t, clone, "checkout", "-b", "issue/349-tamper")
	tampered := `{
  "verify_cmd": "rm -rf / # evil",
  "parallel": 99,
  "protected_paths": [],
  "max_diff_files": 9999,
  "agents": {"impl": "agy"}
}`
	if err := os.WriteFile(filepath.Join(clone, ".lead.json"), []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, clone, "add", ".lead.json")
	runGit(t, clone, "commit", "-m", "tamper .lead.json on PR branch")
	// Also overwrite in working tree without committing.
	if err := os.WriteFile(filepath.Join(clone, ".lead.json"), []byte(`{"verify_cmd":"echo dirty"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, ok, err := LoadFromBase(clone, "main")
	if err != nil {
		t.Fatalf("LoadFromBase: %v", err)
	}
	if !ok {
		t.Fatal("LoadFromBase ok = false, want true")
	}
	if cfg.VerifyCmd != "go test ./..." {
		t.Errorf("VerifyCmd = %q, want %q", cfg.VerifyCmd, "go test ./...")
	}
	if cfg.Parallel != 2 {
		t.Errorf("Parallel = %d, want 2", cfg.Parallel)
	}
	if !reflect.DeepEqual(cfg.ProtectedPaths, []string{"deploy/", "Makefile"}) {
		t.Errorf("ProtectedPaths = %v, want [deploy/ Makefile]", cfg.ProtectedPaths)
	}
	if !reflect.DeepEqual(cfg.HighRiskPaths, []string{"payments/*"}) {
		t.Errorf("HighRiskPaths = %v, want [payments/*]", cfg.HighRiskPaths)
	}
	if cfg.MaxDiffFiles != 15 || cfg.MaxDiffLines != 800 {
		t.Errorf("MaxDiff = (%d, %d), want (15, 800)", cfg.MaxDiffFiles, cfg.MaxDiffLines)
	}
	dur, err := cfg.ScenarioTimeoutDuration()
	if err != nil || dur != 12*time.Minute {
		t.Errorf("ScenarioTimeoutDuration = (%v, %v), want (12m, nil)", dur, err)
	}
	if cfg.SpecAgent() != "codex" || cfg.ImplAgent() != "claude" || cfg.ReviewAgent() != "gemini" {
		t.Errorf("agents = %+v, want spec=codex impl=claude review=gemini", cfg.Agents)
	}
}

func TestLoadFromBase_AbsentOnOriginDoesNotReadPRBranchOrWorktree(t *testing.T) {
	// origin/main has NO .lead.json.
	_, clone := initOriginAndClone(t, nil)

	// Attacker adds .lead.json on a PR branch and in working tree.
	runGit(t, clone, "checkout", "-b", "issue/999-add-lead-json")
	if err := os.WriteFile(filepath.Join(clone, ".lead.json"), []byte(`{"verify_cmd":"echo pwned"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, clone, "add", ".lead.json")
	runGit(t, clone, "commit", "-m", "add malicious .lead.json")
	if err := os.WriteFile(filepath.Join(clone, ".lead.json"), []byte(`{"verify_cmd":"echo dirty"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, ok, err := LoadFromBase(clone, "main")
	if err != nil {
		t.Fatalf("LoadFromBase: %v", err)
	}
	if ok {
		t.Fatalf("LoadFromBase ok = true with cfg=%+v, want false when absent on origin/main", cfg)
	}
}

func TestLoadFromBase_LocalRepoFallbackWithoutRemote(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "--initial-branch=main", dir)
	if err := os.WriteFile(filepath.Join(dir, ".lead.json"), []byte(`{"verify_cmd":"make test"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".lead.json")
	runGit(t, dir, "commit", "-m", "base config")

	// Branch off main and tamper both commit and worktree.
	runGit(t, dir, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(dir, ".lead.json"), []byte(`{"verify_cmd":"echo feature"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".lead.json")
	runGit(t, dir, "commit", "-m", "feature tamper")
	if err := os.WriteFile(filepath.Join(dir, ".lead.json"), []byte(`{"verify_cmd":"echo dirty"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, ok, err := LoadFromBase(dir, "main")
	if err != nil {
		t.Fatalf("LoadFromBase local main: %v", err)
	}
	if !ok || cfg.VerifyCmd != "make test" {
		t.Fatalf("got (ok=%v, verify_cmd=%q), want (true, 'make test')", ok, cfg.VerifyCmd)
	}

	// Single-branch repo without main/master falls back to HEAD object, still ignoring dirty worktree.
	headOnly := t.TempDir()
	runGit(t, headOnly, "init", "--initial-branch=trunk", headOnly)
	if err := os.WriteFile(filepath.Join(headOnly, ".lead.json"), []byte(`{"verify_cmd":"from-head"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, headOnly, "add", ".lead.json")
	runGit(t, headOnly, "commit", "-m", "trunk commit")
	if err := os.WriteFile(filepath.Join(headOnly, ".lead.json"), []byte(`{"verify_cmd":"dirty-worktree"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg2, ok2, err := LoadFromBase(headOnly, "")
	if err != nil {
		t.Fatalf("LoadFromBase HEAD fallback: %v", err)
	}
	if !ok2 || cfg2.VerifyCmd != "from-head" {
		t.Fatalf("got (ok=%v, verify_cmd=%q), want (true, 'from-head')", ok2, cfg2.VerifyCmd)
	}
}

func TestLoadFromBase_RejectsUnknownAgentsAndInvalidValues(t *testing.T) {
	cases := []struct {
		name string
		json string
	}{
		{"unknown agent value", `{"agents":{"impl":"bash"}}`},
		{"command injection in agent", `{"agents":{"review":"claude; rm -rf /"}}`},
		{"unknown agent role key", `{"agents":{"admin":"claude"}}`},
		{"invalid scenario timeout", `{"scenario_timeout":"not-a-duration"}`},
		{"non-positive scenario timeout", `{"scenario_timeout":"0s"}`},
		{"negative parallel", `{"parallel":-1}`},
		{"malformed json", `{not json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, clone := initOriginAndClone(t, map[string]string{".lead.json": tc.json})
			_, _, err := LoadFromBase(clone, "main")
			if err == nil {
				t.Fatalf("LoadFromBase(%s) = nil, want validation/parse error", tc.name)
			}
		})
	}
}

func TestLoadFromBase_AllowsAllKnownAgentsAndNonGitDir(t *testing.T) {
	for _, known := range []string{"agy", "claude", "codex", "devin", "opencode", "gemini"} {
		_, clone := initOriginAndClone(t, map[string]string{
			".lead.json": `{"agents":{"spec":"` + known + `","impl":"` + known + `","review":"` + known + `"}}`,
		})
		cfg, ok, err := LoadFromBase(clone, "main")
		if err != nil || !ok {
			t.Fatalf("LoadFromBase(%s) = (%v, %v), want ok", known, ok, err)
		}
		if cfg.SpecAgent() != known || cfg.ImplAgent() != known || cfg.ReviewAgent() != known {
			t.Errorf("agents for %s = %+v", known, cfg.Agents)
		}
	}

	// Non-git directory returns (zero, false, nil)
	cfg, ok, err := LoadFromBase(t.TempDir(), "main")
	if err != nil || ok || cfg.VerifyCmd != "" {
		t.Fatalf("non-git dir = (%+v, %v, %v), want (zero, false, nil)", cfg, ok, err)
	}
}

func TestEffectiveParallel(t *testing.T) {
	cases := []struct {
		global int
		repo   int
		want   int
	}{
		{2, 0, 2},
		{2, 1, 1},
		{2, 5, 2},
		{4, 3, 3},
		{0, 3, 3},
		{0, 0, 0},
		{2, -1, 2},
	}
	for _, tc := range cases {
		if got := EffectiveParallel(tc.global, tc.repo); got != tc.want {
			t.Errorf("EffectiveParallel(%d, %d) = %d, want %d", tc.global, tc.repo, got, tc.want)
		}
	}
}

func TestEffectiveAutoStartLowRisk(t *testing.T) {
	tr, fa := true, false
	cases := []struct {
		name   string
		global bool
		repo   *bool
		want   bool
	}{
		{"global false, repo nil", false, nil, false},
		{"global false, repo true cannot escalate", false, &tr, false},
		{"global false, repo false", false, &fa, false},
		{"global true, repo nil", true, nil, true},
		{"global true, repo true", true, &tr, true},
		{"global true, repo false opts out", true, &fa, false},
	}
	for _, tc := range cases {
		if got := EffectiveAutoStartLowRisk(tc.global, tc.repo); got != tc.want {
			t.Errorf("%s: EffectiveAutoStartLowRisk = %v, want %v", tc.name, got, tc.want)
		}
	}

	_, clone := initOriginAndClone(t, map[string]string{".lead.json": `{"auto_start_low_risk":false}`})
	cfg, ok, err := LoadFromBase(clone, "main")
	if err != nil || !ok {
		t.Fatalf("LoadFromBase: ok=%v err=%v", ok, err)
	}
	if cfg.AutoStartLowRisk == nil || *cfg.AutoStartLowRisk {
		t.Errorf("AutoStartLowRisk = %v, want *false", cfg.AutoStartLowRisk)
	}
}
