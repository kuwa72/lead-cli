// Package git implements worktree/branch operations via the `git` CLI
// (issue #40). Destructive calls are guarded: WorktreeRemove only touches
// paths registered as worktrees of the target repo, never the main
// worktree or unrelated directories.
package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kuwa72/lead-cli/internal/ports"
)

const (
	defaultFetchTimeout  = 15 * time.Second
	defaultGitSSHCommand = "ssh -o BatchMode=yes -o ConnectTimeout=10"
)

// Runner calls the `git` CLI. Zero value is usable.
type Runner struct {
	// Bin is the git binary name or path. Empty means "git".
	Bin string
	// LookPath resolves the binary; defaults to exec.LookPath.
	LookPath func(name string) (string, error)
	// FetchTimeout bounds Fetch execution; <= 0 uses defaultFetchTimeout.
	FetchTimeout time.Duration
}

// New returns a Runner with defaults.
func New() *Runner { return &Runner{} }

func (r *Runner) bin() string {
	if r.Bin != "" {
		return r.Bin
	}
	return "git"
}

func (r *Runner) lookPath() func(string) (string, error) {
	if r.LookPath != nil {
		return r.LookPath
	}
	return exec.LookPath
}

func (r *Runner) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	bin := r.bin()
	if _, err := r.lookPath()(bin); err != nil {
		return nil, &ports.BinaryNotFoundError{Binary: bin}
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = nonInteractiveEnv(os.Environ())
	if ctx.Done() != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			return cmd.Process.Kill()
		}
		cmd.WaitDelay = 2 * time.Second
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

// RepoRoot returns the repository top level containing dir.
func (r *Runner) RepoRoot(dir string) (string, error) {
	out, err := r.run(context.Background(), dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// GitPath returns the absolute path of a file inside the repository's git
// directory (e.g. "info/exclude"). Linked worktrees resolve to the shared
// common dir, so repository-wide ignore decisions land in one file.
func (r *Runner) GitPath(dir, name string) (string, error) {
	out, err := r.run(context.Background(), dir, "rev-parse", "--git-path", name)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return p, nil
}

// BranchExists reports whether branch exists in the repo.
func (r *Runner) BranchExists(repoDir, branch string) (bool, error) {
	_, err := r.run(context.Background(), repoDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err == nil {
		return true, nil
	}
	// rev-parse --verify --quiet exits 1 for missing refs; distinguish that
	// from real failures by checking the ref directly.
	if strings.Contains(err.Error(), "exit status 1") {
		return false, nil
	}
	return false, err
}

// CreateBranch checks out branch (creating or resetting it, idempotent).
func (r *Runner) CreateBranch(repoDir, branch string) error {
	return r.CreateBranchFrom(repoDir, branch, "")
}

// CheckoutBranch checks out existing branch without resetting or creating.
func (r *Runner) CheckoutBranch(repoDir, branch string) error {
	_, err := r.run(context.Background(), repoDir, "checkout", branch)
	return err
}

// ListBranches returns all local branch names in repoDir.
func (r *Runner) ListBranches(repoDir string) ([]string, error) {
	out, err := r.run(context.Background(), repoDir, "branch", "--format=%(refname:short)")
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			branches = append(branches, line)
		}
	}
	return branches, nil
}

// WorktreeInfo is one entry of `git worktree list --porcelain`.
type WorktreeInfo struct {
	Path   string
	Branch string
	Bare   bool
}

// WorktreeList lists worktrees registered with the repo.
func (r *Runner) WorktreeList(repoDir string) ([]WorktreeInfo, error) {
	out, err := r.run(context.Background(), repoDir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var list []WorktreeInfo
	var cur WorktreeInfo
	flush := func() {
		if cur.Path != "" {
			list = append(list, cur)
		}
		cur = WorktreeInfo{}
	}
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur.Path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch "):
			cur.Branch = strings.TrimPrefix(line, "branch ")
		case line == "bare":
			cur.Bare = true
		case line == "":
			flush()
		}
	}
	flush()
	return list, nil
}

// WorktreeAdd creates a worktree at path on branch (creating the branch
// when needed). Re-adding an existing registered path is idempotent.
func (r *Runner) WorktreeAdd(repoDir, path, branch string) error {
	return r.WorktreeAddFrom(repoDir, path, branch, "")
}

// WorktreeAddFrom adds a worktree at path checking out branch (creating it from
// startPoint when non-empty and the branch does not yet exist).
func (r *Runner) WorktreeAddFrom(repoDir, path, branch, startPoint string) error {
	for _, w := range mustList(r, repoDir) {
		if samePath(w.Path, path) {
			return nil // already registered: idempotent success
		}
	}
	exists, err := r.BranchExists(repoDir, branch)
	if err != nil {
		return err
	}
	args := []string{"worktree", "add", path}
	if !exists {
		args = append(args, "-b", branch)
		if startPoint != "" {
			args = append(args, startPoint)
		}
	} else {
		args = append(args, branch)
	}
	_, err = r.run(context.Background(), repoDir, args...)
	return err
}

// CreateBranchFrom creates/switches to branch at repoDir (starting from
// startPoint when non-empty).
func (r *Runner) CreateBranchFrom(repoDir, branch, startPoint string) error {
	args := []string{"checkout", "-B", branch}
	if startPoint != "" {
		args = append(args, startPoint)
	}
	_, err := r.run(context.Background(), repoDir, args...)
	return err
}

// ResolveDefaultBase detects the repository's default base branch name
// ("main", "master", etc.) without network calls, or "" if unknown.
func (r *Runner) ResolveDefaultBase(dir string) string {
	if out, err := r.run(context.Background(), dir, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if base := strings.TrimPrefix(strings.TrimSpace(string(out)), "origin/"); base != "" {
			return base
		}
	}
	for _, cand := range []string{"main", "master"} {
		for _, ref := range []string{"refs/remotes/origin/" + cand, "refs/heads/" + cand} {
			if _, err := r.run(context.Background(), dir, "rev-parse", "--verify", "--quiet", ref); err == nil {
				return cand
			}
		}
	}
	return ""
}

// HeadSHA returns the commit checked out in dir.
func (r *Runner) HeadSHA(dir string) (string, error) {
	out, err := r.run(context.Background(), dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// MainWorktree returns the repository's main worktree (the first entry of
// `git worktree list`), even when dir is itself a linked worktree. Review
// worktrees live under its .worktrees/ directory (issue #250).
func (r *Runner) MainWorktree(dir string) (string, error) {
	list, err := r.WorktreeList(dir)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "", fmt.Errorf("git worktree list: no worktrees in %s", dir)
	}
	return list[0].Path, nil
}

// EnsureCommit makes sha available locally, fetching it from origin when
// the checkout does not have it (a PR head pushed elsewhere, issue #250).
func (r *Runner) EnsureCommit(repoDir, sha string) error {
	if _, err := r.run(context.Background(), repoDir, "cat-file", "-e", sha+"^{commit}"); err == nil {
		return nil
	}
	if _, err := r.run(context.Background(), repoDir, "fetch", "origin", sha); err != nil {
		return err
	}
	_, err := r.run(context.Background(), repoDir, "cat-file", "-e", sha+"^{commit}")
	return err
}

// WorktreeAddDetached creates a worktree at path with HEAD detached at
// commit. Unlike WorktreeAdd it never creates or checks out a branch.
func (r *Runner) WorktreeAddDetached(repoDir, path, commit string) error {
	for _, w := range mustList(r, repoDir) {
		if samePath(w.Path, path) {
			return nil // already registered: idempotent success
		}
	}
	_, err := r.run(context.Background(), repoDir, "worktree", "add", "--detach", path, commit)
	return err
}

func mustList(r *Runner, repoDir string) []WorktreeInfo {
	list, _ := r.WorktreeList(repoDir)
	return list
}

// WorktreeRemove removes the worktree at path. It refuses paths that are
// not registered worktrees of repoDir, and the main worktree, even with
// force=true. Removing an already-gone path is idempotent success.
func (r *Runner) WorktreeRemove(repoDir, path string, force bool) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("git worktree remove: %w", err)
	}
	list, err := r.WorktreeList(repoDir)
	if err != nil {
		return err
	}
	registered := false
	for _, w := range list[1:] { // list[0] is the main worktree: never removable
		if samePath(w.Path, abs) {
			registered = true
			break
		}
	}
	if !registered {
		if _, statErr := os.Stat(abs); os.IsNotExist(statErr) {
			return nil // already gone: idempotent success
		}
		return fmt.Errorf("git worktree remove: refusing %q (not a registered worktree of %s)", abs, repoDir)
	}
	args := []string{"worktree", "remove", abs}
	if force {
		args = append(args, "--force")
	}
	_, err = r.run(context.Background(), repoDir, args...)
	return err
}

// WorktreePrune removes stale administrative metadata for worktrees whose
// working directories have already been deleted.
func (r *Runner) WorktreePrune(repoDir string) error {
	_, err := r.run(context.Background(), repoDir, "worktree", "prune")
	return err
}

// Revert creates a revert commit for sha in dir. A merge commit needs a
// mainline parent, so retry with -m 1 when the plain revert refuses
// (squash merges stay single-parent and take the first path).
func (r *Runner) Revert(dir, sha string) error {
	if _, err := r.run(context.Background(), dir, "revert", "--no-edit", sha); err == nil {
		return nil
	}
	_, err := r.run(context.Background(), dir, "revert", "--no-edit", "-m", "1", sha)
	return err
}

// Push publishes refspec to remote from dir.
func (r *Runner) Push(dir, remote, refspec string) error {
	_, err := r.run(context.Background(), dir, "push", remote, refspec)
	return err
}

// Fetch fetches ref from remote in dir (issue #310).
func (r *Runner) Fetch(dir, remote, ref string) error {
	timeout := r.FetchTimeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err := r.run(ctx, dir, "fetch", remote, ref)
	return err
}

// Rebase rebases the current branch in dir onto the given ref (issue #310).
func (r *Runner) Rebase(dir, onto string) error {
	_, err := r.run(context.Background(), dir, "rebase", onto)
	return err
}

// RebaseAbort aborts an in-progress rebase in dir (issue #310).
func (r *Runner) RebaseAbort(dir string) error {
	_, err := r.run(context.Background(), dir, "rebase", "--abort")
	return err
}

// PushForceWithLease pushes refspec to remote with --force-with-lease (issue #310).
func (r *Runner) PushForceWithLease(dir, remote, refspec string) error {
	_, err := r.run(context.Background(), dir, "push", "--force-with-lease", remote, refspec)
	return err
}

// DiffStat returns `git diff --stat` for dir against the merge-base with base
// (auto-resolved when empty), covering both committed branch changes and
// uncommitted edits. Falls back to `HEAD` when no base ref exists.
func (r *Runner) DiffStat(dir, base string) (string, error) {
	if base == "" {
		base = r.ResolveDefaultBase(dir)
	}
	target := ""
	if base != "" {
		for _, cand := range []string{"origin/" + base, base} {
			if out, err := r.run(context.Background(), dir, "merge-base", cand, "HEAD"); err == nil {
				if sha := strings.TrimSpace(string(out)); sha != "" {
					target = sha
					break
				}
			}
		}
	}
	if target == "" {
		target = "HEAD"
	}
	out, err := r.run(context.Background(), dir, "diff", "--stat", target)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}


// OriginURL returns remote.origin.url ("" when unset).
func (r *Runner) OriginURL(repoDir string) string {
	out, err := r.run(context.Background(), repoDir, "config", "--get", "remote.origin.url")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// RepoSlug reduces a remote URL to "owner/repo" for `gh api repos/<slug>`.
// Accepts https://host/o/r(.git), git@host:o/r(.git), ssh://git@host/o/r,
// host/o/r and a bare o/r. Anything else (including "local" and "") is "".
func RepoSlug(remote string) string {
	u := strings.TrimSpace(remote)
	u = strings.TrimSuffix(u, "/")
	u = strings.TrimSuffix(u, ".git")
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	if i := strings.Index(u, "@"); i >= 0 {
		u = u[i+1:]
	}
	u = strings.Replace(u, ":", "/", 1)
	parts := strings.Split(u, "/")
	for _, p := range parts {
		if p == "" {
			return ""
		}
	}
	switch {
	case len(parts) >= 3:
		return parts[len(parts)-2] + "/" + parts[len(parts)-1]
	case len(parts) == 2 && !strings.Contains(parts[0], "."):
		return u
	}
	return ""
}

func nonInteractiveEnv(base []string) []string {
	env := make([]string, 0, len(base)+2)
	hasSSH := false
	for _, kv := range base {
		switch {
		case strings.HasPrefix(kv, "GIT_TERMINAL_PROMPT="):
			continue
		case strings.HasPrefix(kv, "GIT_SSH_COMMAND="):
			if strings.TrimPrefix(kv, "GIT_SSH_COMMAND=") == "" {
				continue
			}
			hasSSH = true
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	if !hasSSH {
		env = append(env, "GIT_SSH_COMMAND="+defaultGitSSHCommand)
	}
	return env
}

func samePath(a, b string) bool {
	aa, err := filepath.Abs(a)
	if err != nil {
		return a == b
	}
	bb, err := filepath.Abs(b)
	if err != nil {
		return a == b
	}
	return aa == bb
}

// BranchName builds "issue/<n>-<slug>" like legacy bin/hgf: lowercase,
// non-alphanumeric runs become one '-', trimmed, capped at 30 chars.
func BranchName(number int, title string) string {
	slug := strings.ToLower(title)
	var sb strings.Builder
	dash := false
	for _, c := range slug {
		isAlnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if isAlnum {
			sb.WriteRune(c)
			dash = false
			continue
		}
		if !dash && sb.Len() > 0 {
			sb.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(sb.String(), "-")
	if len(s) > 30 {
		s = strings.Trim(s[:30], "-")
	}
	if s == "" {
		s = "untitled"
	}
	return fmt.Sprintf("issue/%d-%s", number, s)
}
