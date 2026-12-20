// Package workflow implements the branch/worktree/state half of `lead run`
// (issue #40 core, shared by the CLI and the #48 socket server so both
// entry points produce identical records).
package workflow

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/kuwa72/lead-cli/internal/adapters/git"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/state"
)

// GitRunner abstracts the git operations Start and Resume need.
// *git.Runner implements it.
type GitRunner interface {
	RepoRoot(dir string) (string, error)
	CreateBranch(repoDir, branch string) error
	WorktreeAdd(repoDir, path, branch string) error
	WorktreeAddDetached(repoDir, path, commit string) error
	WorktreeRemove(repoDir, path string, force bool) error
	OriginURL(repoDir string) string
	BranchExists(repoDir, branch string) (bool, error)
	WorktreeList(repoDir string) ([]git.WorktreeInfo, error)
	ListBranches(repoDir string) ([]string, error)
	CheckoutBranch(repoDir, branch string) error
	// Review worktrees (issue #250): locate the PR head, make it local,
	// and pin the main worktree that owns .worktrees/.
	HeadSHA(dir string) (string, error)
	MainWorktree(dir string) (string, error)
	EnsureCommit(repoDir, sha string) error
	// Post-merge revert (issue #275): undo a merge commit and publish it.
	Revert(dir, sha string) error
	Push(dir, remote, refspec string) error
}

// StartOptions controls one Start call.
type StartOptions struct {
	Issue      ports.Issue // resolved issue (number and title)
	Mode       string      // default implement
	Branch     string      // "" = issue/<n>-<slug>
	BaseBranch string      // optional remote base (e.g. "main"); empty auto-resolves
	Part       string
	Worktree   string // "" = none, "auto" = <repo>/.worktrees/issue-<n>[-<part>]
	WorkDir    string // repo context (required)
	AgentMode  string // interactive|batch|dangerous
	// StoreLock, when non-nil, serializes store.Get/Upsert at the end of Start
	// while keeping git/fetch/worktree operations unlocked.
	StoreLock sync.Locker
}

// BaseBranchGit is optionally implemented by GitRunner so Start can branch
// newly created issue branches from freshly fetched origin/<base> instead of
// stale local HEAD.
type BaseBranchGit interface {
	Fetch(dir, remote, ref string) error
	ResolveDefaultBase(dir string) string
	CreateBranchFrom(dir, branch, startPoint string) error
	WorktreeAddFrom(repoDir, path, branch, startPoint string) error
}

// StartResult describes the established workflow.
type StartResult struct {
	Branch     string
	Worktree   string
	Status     state.Status
	Repository string
	Mode       string
	RepoRoot   string
	AgentMode  string
}

// Start creates/checks out the branch, optionally creates a worktree, and
// records the workflow. Re-running with the same branch is idempotent:
// progress status and unre-specified fields are preserved.
func Start(ctx context.Context, g GitRunner, store *state.Store, opts StartOptions) (StartResult, error) {
	_ = ctx
	number := opts.Issue.Number
	if number <= 0 {
		return StartResult{}, fmt.Errorf("work: invalid issue number %d", number)
	}
	mode := opts.Mode
	if mode == "" {
		mode = state.ModeImplement
	}
	if opts.WorkDir == "" {
		return StartResult{}, fmt.Errorf("work #%d: working directory is required", number)
	}
	repoRoot, err := g.RepoRoot(opts.WorkDir)
	if err != nil {
		return StartResult{}, fmt.Errorf("work #%d: %w", number, err)
	}
	branch := opts.Branch
	if branch == "" {
		branch = git.BranchName(number, opts.Issue.Title)
	}
	bg, startPoint := resolveStartPoint(g, repoRoot, branch, opts.BaseBranch)
	wantWorktree := opts.Worktree != ""
	if !wantWorktree {
		var berr error
		if bg != nil {
			berr = bg.CreateBranchFrom(repoRoot, branch, startPoint)
		} else {
			berr = g.CreateBranch(repoRoot, branch)
		}
		if berr != nil {
			return StartResult{}, fmt.Errorf("work #%d: branch %s: %w", number, branch, berr)
		}
	}
	worktree := ""
	if wantWorktree {
		// NOTE: create the branch inside the new worktree (`git worktree add
		// -b`); checking it out in the main repo first would make the branch
		// busy and the add would fail.
		worktree = opts.Worktree
		if worktree == "" || worktree == "auto" {
			worktree = filepath.Join(repoRoot, ".worktrees", fmt.Sprintf("issue-%d", number))
			if opts.Part != "" {
				worktree += "-" + opts.Part
			}
		}
		var werr error
		if bg != nil {
			werr = bg.WorktreeAddFrom(repoRoot, worktree, branch, startPoint)
		} else {
			werr = g.WorktreeAdd(repoRoot, worktree, branch)
		}
		if werr != nil {
			return StartResult{}, fmt.Errorf("work #%d: worktree %s: %w", number, worktree, werr)
		}
	}

	repo := g.OriginURL(repoRoot)
	if repo == "" {
		repo = "local"
	}
	if opts.StoreLock != nil {
		opts.StoreLock.Lock()
		defer opts.StoreLock.Unlock()
	}
	existing, ok, err := store.Get(number, opts.Part)
	if err != nil {
		return StartResult{}, fmt.Errorf("work #%d: %w", number, err)
	}
	w := state.Workflow{
		Repository: repo,
		Issue:      number,
		Mode:       mode,
		Part:       opts.Part,
		Branch:     branch,
		Worktree:   worktree,
		Status:     state.StatusInProgress,
		AgentMode:  opts.AgentMode,
	}
	if ok {
		reinit := (existing.Status == state.StatusCompleted || existing.Status == state.StatusClosed) && strings.EqualFold(opts.Issue.State, "OPEN")
		if reinit {
			w.Status = state.StatusInProgress
			if worktree == "" {
				w.Worktree = existing.Worktree
			}
			if opts.AgentMode == "" {
				w.AgentMode = existing.AgentMode
			}
		} else {
			if err := state.CheckTransition(existing.Status, state.StatusInProgress); err != nil && existing.Status != state.StatusInProgress {
				return StartResult{}, fmt.Errorf("work #%d: %w", number, err)
			}
			w.Status = existing.Status
			if worktree == "" {
				w.Worktree = existing.Worktree
			}
			w.PullRequests = existing.PullRequests
			w.MergePolicy = existing.MergePolicy
			w.PolicyReason = existing.PolicyReason
			w.Artifacts = existing.Artifacts
			w.Agent = existing.Agent
			if opts.AgentMode == "" {
				w.AgentMode = existing.AgentMode
			}
			w.Attempts = existing.Attempts
			w.ConflictAttempts = existing.ConflictAttempts
			w.ConflictPending = existing.ConflictPending
			w.VerifyAttempts = existing.VerifyAttempts
			w.LastError = existing.LastError
			w.PID = existing.PID
			w.LogPath = existing.LogPath
		}
	}
	if err := store.Upsert(w); err != nil {
		return StartResult{}, fmt.Errorf("work #%d: %w", number, err)
	}
	return StartResult{
		Branch: branch, Worktree: w.Worktree, Status: w.Status,
		Repository: repo, Mode: mode, RepoRoot: repoRoot,
		AgentMode: w.AgentMode,
	}, nil
}

func resolveStartPoint(g GitRunner, repoRoot, branch, baseBranch string) (BaseBranchGit, string) {
	bg, ok := g.(BaseBranchGit)
	if !ok {
		return nil, ""
	}
	if exists, err := g.BranchExists(repoRoot, branch); err == nil && exists {
		return bg, ""
	}
	base := strings.TrimSpace(baseBranch)
	if base == "" {
		base = bg.ResolveDefaultBase(repoRoot)
	}
	if base == "" {
		return bg, ""
	}
	if err := bg.Fetch(repoRoot, "origin", base); err != nil {
		return bg, ""
	}
	return bg, "origin/" + base
}
