package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

// initRepo creates a git repo with one commit for worktree tests.
func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir(),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	return dir
}

func TestRepoRootFindsTopLevel(t *testing.T) {
	repo := initRepo(t)
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := New().RepoRoot(sub)
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	if got != repo {
		t.Errorf("RepoRoot = %q, want %q", got, repo)
	}
}

func TestRepoSlug(t *testing.T) {
	cases := map[string]string{
		"https://github.com/o/r.git":    "o/r",
		"https://github.com/o/r":        "o/r",
		"git@github.com:o/r.git":        "o/r",
		"ssh://git@github.com/o/r.git":  "o/r",
		"ssh://git@ghe.corp:2222/o/r":   "o/r",
		"github.com/o/r":                "o/r",
		"o/r":                           "o/r",
		" https://github.com/o/r.git/ ": "o/r",
		"local":                         "",
		"":                              "",
		"https://github.com/":           "",
	}
	for in, want := range cases {
		if got := RepoSlug(in); got != want {
			t.Errorf("RepoSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGitPathResolvesSharedExcludeFile(t *testing.T) {
	repo := initRepo(t)
	want := filepath.Join(repo, ".git", "info", "exclude")

	got, err := New().GitPath(repo, "info/exclude")
	if err != nil {
		t.Fatalf("GitPath: %v", err)
	}
	if got != want {
		t.Errorf("GitPath = %q, want %q", got, want)
	}

	// Linked worktrees share the main repository's info/exclude, so a
	// repo-level ignore decision must resolve to the same file.
	wt := filepath.Join(t.TempDir(), "wt")
	if err := New().WorktreeAdd(repo, wt, "feature"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	got, err = New().GitPath(wt, "info/exclude")
	if err != nil {
		t.Fatalf("GitPath from worktree: %v", err)
	}
	if got != want {
		t.Errorf("GitPath from worktree = %q, want shared %q", got, want)
	}
}

func TestRepoRootOutsideRepoFails(t *testing.T) {
	if _, err := New().RepoRoot(t.TempDir()); err == nil {
		t.Error("RepoRoot outside repo = nil, want failure")
	}
}

func TestCreateBranchAndBranchExists(t *testing.T) {
	repo := initRepo(t)
	r := New()

	if ok, err := r.BranchExists(repo, "issue/1-x"); err != nil || ok {
		t.Fatalf("BranchExists before = %v, %v; want false, nil", ok, err)
	}
	if err := r.CreateBranch(repo, "issue/1-x"); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	if ok, err := r.BranchExists(repo, "issue/1-x"); err != nil || !ok {
		t.Errorf("BranchExists after = %v, %v; want true, nil", ok, err)
	}
	// Idempotent: re-creating the same branch succeeds.
	if err := r.CreateBranch(repo, "issue/1-x"); err != nil {
		t.Errorf("re-CreateBranch: %v, want idempotent success", err)
	}
}

func TestWorktreeAddListRemoveRoundTrip(t *testing.T) {
	repo := initRepo(t)
	r := New()
	wt := filepath.Join(t.TempDir(), "wt-1")

	if err := r.WorktreeAdd(repo, wt, "issue/1-x"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	if st, err := os.Stat(filepath.Join(wt, "f.txt")); err != nil || st.IsDir() {
		t.Fatalf("worktree checkout missing f.txt: %v", err)
	}
	list, err := r.WorktreeList(repo)
	if err != nil {
		t.Fatalf("WorktreeList: %v", err)
	}
	found := false
	for _, w := range list {
		if w.Path == wt {
			found = true
		}
	}
	if !found {
		t.Errorf("WorktreeList = %+v, want %q listed", list, wt)
	}
	if err := r.WorktreeRemove(repo, wt, false); err != nil {
		t.Fatalf("WorktreeRemove: %v", err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Errorf("worktree dir still present after remove: %v", err)
	}
	// Idempotent: removing again succeeds.
	if err := r.WorktreeRemove(repo, wt, false); err != nil {
		t.Errorf("re-WorktreeRemove: %v, want idempotent success", err)
	}
}

// issue #250: review worktrees are detached at the PR head, and the main
// worktree is reported even when asked from a linked worktree.
func TestHeadSHA_MainWorktreeAndDetachedAdd(t *testing.T) {
	repo := initRepo(t)
	r := New()

	head, err := r.HeadSHA(repo)
	if err != nil || len(head) != 40 {
		t.Fatalf("HeadSHA = %q, %v; want a 40-char commit", head, err)
	}
	if err := r.EnsureCommit(repo, head); err != nil {
		t.Errorf("EnsureCommit(local head): %v", err)
	}
	if err := r.EnsureCommit(repo, strings.Repeat("0", 40)); err == nil {
		t.Error("EnsureCommit(unknown commit) = nil, want an error")
	}

	wt := filepath.Join(repo, ".worktrees", "review-pr7")
	if err := r.WorktreeAddDetached(repo, wt, head); err != nil {
		t.Fatalf("WorktreeAddDetached: %v", err)
	}
	got, err := r.HeadSHA(wt)
	if err != nil || got != head {
		t.Errorf("worktree HEAD = %q, %v; want %q", got, err, head)
	}
	main, err := r.MainWorktree(wt)
	if err != nil || !samePath(main, repo) {
		t.Errorf("MainWorktree = %q, %v; want %q", main, err, repo)
	}
	if err := r.WorktreeRemove(repo, wt, true); err != nil {
		t.Fatalf("WorktreeRemove: %v", err)
	}
}

func TestWorktreeRemoveRefusesNonWorktree(t *testing.T) {
	repo := initRepo(t)
	r := New()

	// The repo root itself must never be removed.
	if err := r.WorktreeRemove(repo, repo, true); err == nil {
		t.Error("WorktreeRemove(repo root, force) = nil, want refusal")
	}
	// An unrelated directory must never be removed.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.WorktreeRemove(repo, other, true); err == nil {
		t.Error("WorktreeRemove(unrelated dir, force) = nil, want refusal")
	}
	if _, err := os.Stat(filepath.Join(other, "keep.txt")); err != nil {
		t.Error("unrelated dir was touched by WorktreeRemove")
	}
}

func TestMissingGitReturnsTypedError(t *testing.T) {
	testutil.EmptyBin(t) // no git on PATH

	if _, err := New().RepoRoot("."); err == nil {
		t.Error("RepoRoot with no git = nil, want typed not-found error")
	} else if !ports.IsBinaryNotFound(err) {
		t.Errorf("RepoRoot error = %v (%T), want BinaryNotFoundError", err, err)
	}
}

func TestBranchName(t *testing.T) {
	cases := map[string]string{
		"ports＋Adapter（gh・herdr・エージェント抽象化）": "issue/36-ports-adapter-gh-herdr",
		"Simple Title Here!": "issue/1-simple-title-here",
		"UPPER and  spaces":  "issue/2-upper-and-spaces",
	}
	_ = cases
	got := BranchName(36, "ports＋Adapter（gh・herdr・エージェント抽象化）")
	if !strings.HasPrefix(got, "issue/36-") || len(got) > len("issue/36-")+30 {
		t.Errorf("BranchName = %q, want issue/36-<slug≤30>", got)
	}
	if got != "issue/36-ports-adapter-gh-herdr" {
		t.Errorf("BranchName = %q, want issue/36-ports-adapter-gh-herdr", got)
	}
	if got := BranchName(1, "Simple Title Here!"); got != "issue/1-simple-title-here" {
		t.Errorf("BranchName = %q", got)
	}
	if got := BranchName(9, ""); got != "issue/9-untitled" {
		t.Errorf("BranchName empty title = %q, want issue/9-untitled", got)
	}
}

func TestCheckoutBranchAndListBranches(t *testing.T) {
	repo := initRepo(t)
	r := New()
	if err := r.CreateBranch(repo, "branch-a"); err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch(repo, "branch-b"); err != nil {
		t.Fatal(err)
	}
	branches, err := r.ListBranches(repo)
	if err != nil {
		t.Fatalf("ListBranches: %v", err)
	}
	foundA, foundB := false, false
	for _, b := range branches {
		if b == "branch-a" {
			foundA = true
		}
		if b == "branch-b" {
			foundB = true
		}
	}
	if !foundA || !foundB {
		t.Errorf("ListBranches = %v, want branch-a and branch-b", branches)
	}

	if err := r.CheckoutBranch(repo, "branch-a"); err != nil {
		t.Fatalf("CheckoutBranch: %v", err)
	}
}

func TestResolveDefaultBaseAndBranchFromOrigin(t *testing.T) {
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
			"GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir(),
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git -C %s %v: %v\n%s", dir, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	bare := filepath.Join(t.TempDir(), "origin.git")
	runGit(".", "init", "--bare", "-b", "main", bare)

	repo := initRepo(t)
	runGit(repo, "remote", "add", "origin", bare)
	runGit(repo, "push", "-u", "origin", "main")
	staleSHA := runGit(repo, "rev-parse", "HEAD")

	// Simulate another PR merging to origin/main while repo's local main stays stale.
	other := filepath.Join(t.TempDir(), "other")
	runGit(".", "clone", "-q", bare, other)
	if err := os.WriteFile(filepath.Join(other, "upstream.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(other, "add", ".")
	runGit(other, "commit", "-m", "upstream commit")
	runGit(other, "push", "origin", "main")
	upstreamSHA := runGit(other, "rev-parse", "HEAD")

	r := New()
	if got := r.ResolveDefaultBase(repo); got != "main" {
		t.Fatalf("ResolveDefaultBase = %q, want main", got)
	}
	if err := r.Fetch(repo, "origin", "main"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	wt := filepath.Join(t.TempDir(), "wt-issue-1")
	if err := r.WorktreeAddFrom(repo, wt, "issue/1-a", "origin/main"); err != nil {
		t.Fatalf("WorktreeAddFrom: %v", err)
	}
	gotWT, err := r.HeadSHA(wt)
	if err != nil || gotWT != upstreamSHA || gotWT == staleSHA {
		t.Errorf("worktree HEAD = %q (err=%v), want upstream %q (stale=%q)", gotWT, err, upstreamSHA, staleSHA)
	}

	if err := r.CreateBranchFrom(repo, "issue/2-b", "origin/main"); err != nil {
		t.Fatalf("CreateBranchFrom: %v", err)
	}
	gotBr, err := r.HeadSHA(repo)
	if err != nil || gotBr != upstreamSHA {
		t.Errorf("branch HEAD = %q (err=%v), want upstream %q", gotBr, err, upstreamSHA)
	}
}

func TestRunSetsNonInteractiveSSHEnvWhenUnset(t *testing.T) {
	binDir := t.TempDir()
	envLog := filepath.Join(t.TempDir(), "env.log")
	dummyGit := filepath.Join(binDir, "git")
	script := "#!/bin/sh\nprintf 'GIT_TERMINAL_PROMPT=%s\\nGIT_SSH_COMMAND=%s\\n' \"$GIT_TERMINAL_PROMPT\" \"$GIT_SSH_COMMAND\" > " + envLog + "\n"
	if err := os.WriteFile(dummyGit, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("GIT_SSH_COMMAND", "")

	r := &Runner{Bin: dummyGit}
	if err := r.Fetch(t.TempDir(), "origin", "main"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	gotBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "GIT_TERMINAL_PROMPT=0\n") {
		t.Errorf("env missing GIT_TERMINAL_PROMPT=0:\n%s", got)
	}
	if !strings.Contains(got, "BatchMode=yes") {
		t.Errorf("GIT_SSH_COMMAND missing BatchMode=yes:\n%s", got)
	}
	if !strings.Contains(got, "ConnectTimeout=10") {
		t.Errorf("GIT_SSH_COMMAND missing ConnectTimeout=10:\n%s", got)
	}
}

func TestRunPreservesExistingGitSSHCommand(t *testing.T) {
	binDir := t.TempDir()
	envLog := filepath.Join(t.TempDir(), "env.log")
	dummyGit := filepath.Join(binDir, "git")
	script := "#!/bin/sh\nprintf 'GIT_SSH_COMMAND=%s\\n' \"$GIT_SSH_COMMAND\" > " + envLog + "\n"
	if err := os.WriteFile(dummyGit, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	const customSSH = "ssh -i /tmp/custom-key -o IdentitiesOnly=yes"
	t.Setenv("GIT_SSH_COMMAND", customSSH)

	r := &Runner{Bin: dummyGit}
	if err := r.Fetch(t.TempDir(), "origin", "main"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	gotBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(gotBytes)); got != "GIT_SSH_COMMAND="+customSSH {
		t.Errorf("got %q, want %q", got, "GIT_SSH_COMMAND="+customSSH)
	}
}

func TestFetchTimesOutOnUnresponsiveRemote(t *testing.T) {
	repo := initRepo(t)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("remote", "add", "origin", "ssh://git@127.0.0.1:1/acme/widgets.git")

	// Simulate an ssh transport that hangs when not timed out.
	hangSSH := filepath.Join(t.TempDir(), "hang-ssh.sh")
	if err := os.WriteFile(hangSSH, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", hangSSH)

	r := &Runner{FetchTimeout: 150 * time.Millisecond}
	start := time.Now()
	err := r.Fetch(repo, "origin", "main")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Fetch on hanging remote succeeded, want timeout error")
	}
	if elapsed < 140*time.Millisecond || elapsed >= 2*time.Second {
		t.Errorf("Fetch took %v, want timeout around 150ms (<2s)", elapsed)
	}
}

func TestDiffStat_IncludesCommittedAndUncommittedChanges(t *testing.T) {
	repo := initRepo(t)
	r := New()
	wt := filepath.Join(t.TempDir(), "wt")
	if err := r.WorktreeAdd(repo, wt, "issue/337-test"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	// Committed change on issue branch.
	if err := os.WriteFile(filepath.Join(wt, "committed.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "committed.go"},
		{"commit", "-m", "add committed"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// Uncommitted modification on tracked file (f.txt from initRepo).
	if err := os.WriteFile(filepath.Join(wt, "f.txt"), []byte("updated\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stat, err := r.DiffStat(wt, "")
	if err != nil {
		t.Fatalf("DiffStat: %v", err)
	}
	if !strings.Contains(stat, "committed.go") || !strings.Contains(stat, "f.txt") {
		t.Errorf("DiffStat = %q, want both committed.go and f.txt", stat)
	}
}
