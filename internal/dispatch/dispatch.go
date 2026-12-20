// Package dispatch hands `ready` issues to headless coding agents
// (docs/rfc-inbox-ux.md §7, issue #93 Part A).
//
// One pass (Once): list open issues labelled ready, defer ones with open
// issue dependencies, order the rest by their parent issue's sub-issue
// list (issue #207), skip ones the local state marks blocked, take up to
// Parallel, and for each: create/reuse an isolated worktree
// (workflow.Start), launch the agent non-interactively in that directory
// with its output going to a log file, wait, then check GitHub. A closed issue means the agent finished the whole loop
// (PR → CI → merge → close): the worktree and state record are removed.
// Anything else counts as a failed attempt; MaxAttempts failures swap the
// ready label for blocked and post the cause to the issue so the inbox
// surfaces it. GitHub remains the source of truth; workflows.json only
// holds what GitHub cannot (worktree, pid, attempts, log).
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/kuwa72/lead-cli/internal/adapters/agent"
	"github.com/kuwa72/lead-cli/internal/adapters/git"
	"github.com/kuwa72/lead-cli/internal/doctor"
	"github.com/kuwa72/lead-cli/internal/landing"
	"github.com/kuwa72/lead-cli/internal/ledger"
	"github.com/kuwa72/lead-cli/internal/logtail"
	"github.com/kuwa72/lead-cli/internal/notify"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/watchdog"
	"github.com/kuwa72/lead-cli/internal/workflow"
)

// Defaults (RFC §7, §13: label names are fixed for now).
const (
	DefaultParallel            = 2
	DefaultMaxAttempts         = 3
	DefaultMaxConflictAttempts = 2
	DefaultMaxVerifyAttempts   = 2
	DefaultReadyLabel          = "ready"
	DefaultBlockedLabel        = "blocked"
	// DefaultStuckAfter treats an agent with no log output this long as
	// failed (issue #186). Silent stretches cover legitimate CI waits,
	// so the default is generous. Shared with `lead say` via
	// watchdog.DefaultStallTimeout (issue #215).
	DefaultStuckAfter = watchdog.DefaultStallTimeout
	// DefaultMaxRuntime caps one headless run (issue #186).
	DefaultMaxRuntime = watchdog.DefaultMaxRuntime
)

// Options tunes one Dispatcher. Zero fields take the defaults above.
type Options struct {
	Parallel       int
	Agent          string   // headless implementation agent (agents.impl)
	FallbackAgents []string // fallback agents when primary hits quota/rate limit (issue #310)
	AgentMode      string   // headless dispatch mode (batch or dangerous; default batch)
	ReadyLabel          string
	BlockedLabel        string
	MaxAttempts         int
	MaxConflictAttempts int
	// VerifyCmd runs inside the worktree after the agent stops and before Land
	// (issue #349). Empty disables local pre-PR verification.
	VerifyCmd string
	// MaxVerifyAttempts caps verification repair retries before blocking
	// (2-round Inner Cap). Zero defaults to DefaultMaxVerifyAttempts.
	MaxVerifyAttempts int
	// VerifyRunner overrides how VerifyCmd runs (tests inject fakes).
	// Nil executes `sh -c <cmd>` inside workDir.
	VerifyRunner func(ctx context.Context, workDir, cmd string) (string, error)
	LogDir       string // agent stdout/stderr files; required
	WorkDir        string // repository context for workflow.Start; required
	// StuckAfter treats a running agent with no log output this long as
	// failed (issue #186). Zero means DefaultStuckAfter; negative
	// disables the idle check.
	StuckAfter time.Duration
	// MaxRuntime treats a running agent past this runtime as failed
	// (issue #186). Zero means DefaultMaxRuntime; negative disables the
	// wall-clock check.
	MaxRuntime time.Duration
	// LedgerPath receives one line per run (issue #274). Empty means
	// runs.jsonl next to the state file.
	LedgerPath string
}

func (o Options) withDefaults() Options {
	if o.Parallel <= 0 {
		o.Parallel = DefaultParallel
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultMaxAttempts
	}
	if o.MaxConflictAttempts <= 0 {
		o.MaxConflictAttempts = DefaultMaxConflictAttempts
	}
	if o.MaxVerifyAttempts <= 0 {
		o.MaxVerifyAttempts = DefaultMaxVerifyAttempts
	}
	if o.ReadyLabel == "" {
		o.ReadyLabel = DefaultReadyLabel
	}
	if o.BlockedLabel == "" {
		o.BlockedLabel = DefaultBlockedLabel
	}
	if o.StuckAfter == 0 {
		o.StuckAfter = DefaultStuckAfter
	}
	if o.MaxRuntime == 0 {
		o.MaxRuntime = DefaultMaxRuntime
	}
	o.Agent = agent.Resolve(o.Agent)
	return o
}

func (o Options) agentChain() []string {
	primary := agent.Resolve(o.Agent)
	chain := []string{primary}
	seen := map[string]bool{primary: true}
	for _, fb := range o.FallbackAgents {
		r := agent.Resolve(fb)
		if r != "" && !seen[r] {
			seen[r] = true
			chain = append(chain, r)
		}
	}
	return chain
}

// IsQuotaError reports whether an agent exit error or log tail indicates an
// API rate limit, quota exhaustion, or service overload (issue #310).
func IsQuotaError(waitErr error, logExcerpt string) bool {
	return agent.IsQuotaError(waitErr, logExcerpt)
}

func combineErrorText(waitErr error, logExcerpt string) string {
	if waitErr == nil {
		return logExcerpt
	}
	if logExcerpt == "" {
		return waitErr.Error()
	}
	return logExcerpt + "\n" + waitErr.Error()
}

// IsAuthError reports whether an agent exit error or log tail indicates an
// authentication or session expiration failure.
func IsAuthError(waitErr error, logExcerpt string) bool {
	return agent.IsAuthError(combineErrorText(waitErr, logExcerpt))
}

// IsFailoverError reports whether an agent exit error or log tail indicates a
// quota/rate-limit or authentication failure suitable for fallback failover.
func IsFailoverError(waitErr error, logExcerpt string) bool {
	return agent.IsFailoverError(combineErrorText(waitErr, logExcerpt))
}

// Process is a started agent.
type Process interface {
	Pid() int
	Wait() error
}

// Launcher starts an agent process in dir with argv, sending its output
// to logPath. Tests substitute fakes; production uses ExecLauncher.
type Launcher interface {
	Start(ctx context.Context, dir string, argv []string, logPath string) (Process, error)
}

// Outcome of one dispatched issue in one pass.
type Outcome string

const (
	OutcomeCompleted Outcome = ledger.OutcomeCompleted // issue closed on GitHub; cleaned up
	OutcomeRetry     Outcome = ledger.OutcomeRetry     // failed; stays ready for the next pass
	OutcomeBlocked   Outcome = ledger.OutcomeBlocked   // failed MaxAttempts times; labelled blocked
	OutcomeError     Outcome = ledger.OutcomeError     // dispatch itself failed before/around launch
)

// Result describes one issue handled in a pass.
type Result struct {
	Issue              int
	Outcome            Outcome
	Attempts           int
	ConflictRecoveries int
	FailureReason      string
	Worktree           string
	LogPath            string
	Err                error
}

// Running is an agent from an earlier pass (or an earlier `lead` process)
// that is still alive; it holds a parallel slot and is not re-dispatched.
type Running struct {
	Issue int
	PID   int
}

// Report is one pass.
type Report struct {
	Results []Result
	Running []Running
	// Deferred lists ready issues skipped because an open issue dependency
	// (blocked-by) is not yet closed (issue #207). They stay ready and are
	// re-evaluated on the next pass.
	Deferred []int
}

// Dispatcher wires the ports together. Store access is serialized with mu
// because *state.Store has no locking of its own.
type Dispatcher struct {
	Gh       ports.GhClient
	Git      workflow.GitRunner
	Store    *state.Store
	Launcher Launcher
	Opts     Options
	Out      io.Writer // pass summaries; nil = silent
	// Land runs after the implementation agent stops at the PR (issue #298).
	// Nil means no landing (tests and callers that only launch agents).
	Land func(ctx context.Context, issue, pr int) error
	// ProcessAlive reports whether pid still exists on this host (reconnect,
	// RFC §7). Nil means signal 0 via the OS.
	ProcessAlive func(pid int) bool
	// Kill terminates the agent process group (Stop, issue #185).
	// Nil means killProcessGroup (SIGKILL the group, ESRCH counts as gone).
	Kill func(pid int) error
	// Notify receives blocked and all-done milestones (issue #189).
	Notify notify.Notifier

	mu       sync.Mutex
	outMu    sync.Mutex
	starting map[int]bool
	wake     chan struct{}
}

func (d *Dispatcher) wakeCh() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wake == nil {
		d.wake = make(chan struct{}, 1)
	}
	return d.wake
}

// Wake triggers the next Loop pass immediately instead of waiting for the
// polling interval (issue #308).
func (d *Dispatcher) Wake() {
	select {
	case d.wakeCh() <- struct{}{}:
	default:
	}
}

// Preflight checks the repository safety of RFC §9 / issue #67: dispatched
// agents stop at the PR and the orchestrator lands it, so the repository
// should still reject unreviewed pushes and failing CI on its own. Since
// issue #200 a missing origin is the only hard error (agents cannot open
// pull requests without one); missing branch protection or required checks
// only warn (with the same guidance `lead doctor` prints) so repositories
// without admin setup can still dispatch.
func (d *Dispatcher) Preflight(ctx context.Context) error {
	opts := d.Opts.withDefaults()
	repoRoot, err := d.Git.RepoRoot(opts.WorkDir)
	if err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	slug := git.RepoSlug(d.Git.OriginURL(repoRoot))
	if slug == "" {
		return errors.New("dispatch: no GitHub origin remote; agents cannot open pull requests from here")
	}
	p, err := doctor.InspectProtection(ctx, d.Gh, slug)
	if err != nil {
		return fmt.Errorf("dispatch: preflight: %w", err)
	}
	if missing := p.Missing(); len(missing) > 0 && d.Out != nil {
		d.outMu.Lock()
		fmt.Fprintln(d.Out, "dispatch: WARNING: repository is not fully protected; unattended merges are less safe (see `lead doctor`)")
		for _, m := range missing {
			fmt.Fprintln(d.Out, "  - "+m)
		}
		d.outMu.Unlock()
	}
	// Headless agents stop at the PR; `lead land` runs in this process
	// (issue #298), so no PATH lookup of `lead` is required here.
	return nil
}

// Once runs a single dispatch pass: reconnect to agents left running by an
// earlier pass, settle the ones that have gone, then hand out every ready
// issue through a pool of Parallel slots (minus the reconnected ones) and
// return once the picked issues are all settled.
func (d *Dispatcher) Once(ctx context.Context) (Report, error) {
	opts := d.Opts.withDefaults()
	if opts.LedgerPath == "" {
		opts.LedgerPath = ledger.Path(d.Store.Path)
	}
	running, settled, err := d.reconnect(ctx, opts)
	if err != nil {
		return Report{}, err
	}
	rep := Report{Results: settled, Running: running}
	skip := map[int]bool{}
	for _, r := range running {
		skip[r.Issue] = true
	}
	for _, r := range settled {
		skip[r.Issue] = true // settled this pass; a retry waits for the next one
	}

	picks, deferred, err := d.pickReady(ctx, opts, skip)
	if err != nil {
		return Report{}, err
	}
	rep.Deferred = deferred
	rep.Results = append(rep.Results, d.runPool(ctx, opts, picks, opts.Parallel-len(running))...)
	if ctx.Err() == nil {
		d.print(rep)
		d.notifyResults(rep)
	}
	return rep, nil
}

func (d *Dispatcher) pickReady(ctx context.Context, opts Options, skip map[int]bool) (picks []int, deferred []int, err error) {
	ready, err := d.Gh.ListByLabel(ctx, opts.ReadyLabel)
	if err != nil {
		return nil, nil, fmt.Errorf("dispatch: list %s issues: %w", opts.ReadyLabel, err)
	}
	ordered := d.orderReady(ctx, ready)
	for _, s := range ordered {
		if skip[s.Number] {
			continue
		}
		d.mu.Lock()
		w, ok, gerr := d.Store.Get(s.Number, "")
		d.mu.Unlock()
		if gerr != nil {
			return nil, nil, fmt.Errorf("dispatch: %w", gerr)
		}
		if ok && w.Status == state.StatusBlocked {
			if !d.reopenIfReadiedOnGitHub(ctx, s.Number, opts) {
				continue // local blocked state wins until a human re-readies it
			}
		}
		picks = append(picks, s.Number)
	}
	for _, s := range ready {
		if hasOpenBlocker(s) && !skip[s.Number] {
			deferred = append(deferred, s.Number)
		}
	}
	if len(deferred) > 0 {
		d.reportDependencyCycles(ctx, ready)
	}
	return picks, deferred, nil
}

// notifyResults reports blocked issues and the all-done milestone
// (issue #189). Best-effort: notification failures never fail the pass.
// All-done fires only when the pass settled something and nothing remains
// running, queued, or deferred, so idle passes (including the first one)
// stay silent.
func (d *Dispatcher) notifyResults(rep Report) {
	if d.Notify == nil {
		return
	}
	for _, r := range rep.Results {
		if r.Outcome == OutcomeBlocked {
			_ = d.Notify.Notify(fmt.Sprintf("lead: #%d blocked", r.Issue), r.Err.Error())
		}
	}
	if len(rep.Results) == 0 || len(rep.Running) != 0 || len(rep.Deferred) != 0 {
		return
	}
	d.notifyAllDone(rep.Results)
}

func (d *Dispatcher) notifyAllDone(results []Result) {
	if d.Notify == nil || len(results) == 0 {
		return
	}
	completed, blocked := 0, 0
	for _, r := range results {
		switch r.Outcome {
		case OutcomeCompleted:
			completed++
		case OutcomeBlocked:
			blocked++
		default:
			return // retry/error keeps the issue queued: not done
		}
	}
	_ = d.Notify.Notify("lead: all done", fmt.Sprintf("%d completed, %d blocked", completed, blocked))
}

// orderReady gates and orders the ready queue (issue #207). Issues with an
// open issue dependency (blocked-by) are dropped — they stay `ready` on
// GitHub and are re-evaluated next pass. The rest is sorted by OrderReady,
// the same ordering the inbox Ready section displays (issue #212).
func (d *Dispatcher) orderReady(ctx context.Context, ready []ports.IssueSummary) []ports.IssueSummary {
	var eligible []ports.IssueSummary
	for _, s := range ready {
		if hasOpenBlocker(s) {
			continue
		}
		eligible = append(eligible, s)
	}
	return OrderReady(eligible, func(p int) (ports.SubIssueList, error) {
		return d.Gh.SubIssues(ctx, p)
	})
}

// OrderReady sorts a ready queue into dispatch order (issue #207): each
// issue takes its position in its parent issue's sub-issue list (the
// tracking issue's order, e.g. docs/roadmap.md's #50); parent groups run
// in parent-number order, and untracked issues (no parent, closed parent,
// or failed sub-issues lookup) run last in updatedAt order. The input is
// not mutated. subIssues resolves a parent's ordered sub-issue list —
// callers may cache it (the inbox does so per session, issue #212).
func OrderReady(ready []ports.IssueSummary, subIssues func(parent int) (ports.SubIssueList, error)) []ports.IssueSummary {
	ordered := append([]ports.IssueSummary(nil), ready...)
	if len(ordered) == 0 {
		return ordered
	}
	parents := map[int]bool{}
	for _, s := range ordered {
		if s.Parent > 0 {
			parents[s.Parent] = true
		}
	}
	rank := map[int]int{}
	for p := range parents {
		sub, err := subIssues(p)
		if err != nil || strings.EqualFold(sub.State, "CLOSED") {
			continue // no ordering signal: the group falls back to untracked
		}
		for i, n := range sub.Numbers {
			rank[n] = i
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		ra, aok := rank[a.Number]
		rb, bok := rank[b.Number]
		if aok != bok {
			return aok // tracked before untracked
		}
		if aok {
			if a.Parent != b.Parent {
				return a.Parent < b.Parent
			}
			return ra < rb
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.Before(b.UpdatedAt)
		}
		return a.Number < b.Number
	})
	return ordered
}

// OpenBlocker returns the first issue dependency of s that is still open
// on GitHub — the number the inbox shows as the deferred reason
// (issue #212).
func OpenBlocker(s ports.IssueSummary) (int, bool) {
	for _, dep := range s.BlockedBy {
		if strings.EqualFold(dep.State, "OPEN") {
			return dep.Number, true
		}
	}
	return 0, false
}

// hasOpenBlocker reports whether s has a dependency blocker that is still
// open on GitHub.
func hasOpenBlocker(s ports.IssueSummary) bool {
	_, ok := OpenBlocker(s)
	return ok
}

// reportDependencyCycles finds blocked-by cycles inside the ready set and
// reports each one on its member issues (issue #213). GitHub rejects direct
// A↔B dependencies but accepts transitive cycles (A→B→C→A); every member
// then has an open blocker and stays deferred forever — a silent deadlock.
// Only edges between ready issues are traversed (the listing already
// carries their blockers, so a pass without a cycle makes no extra API
// calls); a cycle through a not-yet-ready issue surfaces once all its
// members are labelled ready. Best-effort: gh failures never fail the pass.
func (d *Dispatcher) reportDependencyCycles(ctx context.Context, ready []ports.IssueSummary) {
	inReady := map[int]bool{}
	for _, s := range ready {
		inReady[s.Number] = true
	}
	// Per-pass cache: ready issue → its open blockers inside the ready set.
	blockers := map[int][]int{}
	for _, s := range ready {
		for _, dep := range s.BlockedBy {
			if strings.EqualFold(dep.State, "OPEN") && inReady[dep.Number] {
				blockers[s.Number] = append(blockers[s.Number], dep.Number)
			}
		}
	}
	var stack []int
	const (
		white = iota // unvisited
		gray         // on the DFS stack
		black        // fully explored
	)
	color := map[int]int{}
	seen := map[string]bool{}
	var visit func(n int)
	visit = func(n int) {
		color[n] = gray
		stack = append(stack, n)
		for _, m := range blockers[n] {
			switch color[m] {
			case gray:
				cycle := append([]int(nil), stack[slices.Index(stack, m):]...)
				if key := cycleMarker(cycle); !seen[key] {
					seen[key] = true
					d.commentCycle(ctx, cycle)
				}
			case white:
				visit(m)
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
	}
	for _, s := range ready {
		if color[s.Number] == white {
			visit(s.Number)
		}
	}
}

// cycleMarker is the dedupe key embedded in a cycle report comment: the
// sorted member set, so the same cycle is recognized however the DFS
// entered it. Brackets keep member lists prefix-distinct ([1,2,3] vs
// [1,2,30]).
func cycleMarker(cycle []int) string {
	members := append([]int(nil), cycle...)
	sort.Ints(members)
	parts := make([]string, len(members))
	for i, n := range members {
		parts[i] = strconv.Itoa(n)
	}
	return "lead:dependency-cycle:[" + strings.Join(parts, ",") + "]"
}

// commentCycle posts the cycle report on every member issue that does not
// already carry it (the marker check keeps repeat passes quiet). Members
// stay deferred — untangling the dependency is a human decision.
func (d *Dispatcher) commentCycle(ctx context.Context, cycle []int) {
	marker := cycleMarker(cycle)
	var path strings.Builder
	for _, n := range cycle {
		fmt.Fprintf(&path, "#%d → ", n)
	}
	fmt.Fprintf(&path, "#%d", cycle[0])
	if d.Out != nil {
		d.outMu.Lock()
		fmt.Fprintf(d.Out, "dispatch: dependency cycle detected: %s\n", path.String())
		d.outMu.Unlock()
	}
	body := fmt.Sprintf(`lead dispatch: blocked-by 依存が循環しているため、この Issue は deferred のまま dispatch されません。

循環: %s

どれかの blocked-by 依存を外すと循環が解消します（依存関係の修正は人間が行ってください）。

<!-- %s -->`, path.String(), marker)
	for _, n := range cycle {
		existing, err := d.Gh.IssueComments(ctx, n)
		if err != nil {
			continue // cannot confirm absence; skip rather than risk a duplicate
		}
		if slices.ContainsFunc(existing, func(c ports.Comment) bool {
			return strings.Contains(c.Body, marker)
		}) {
			continue
		}
		_ = d.Gh.IssueComment(ctx, n, body)
	}
}

// runPool starts picks through slots workers: the next issue starts as soon
// as one finishes (no batch-then-wait). ctx cancellation stops new starts.
// On cancel it does not wait for already-started agents: they keep running
// and are never killed (RFC §7).
func (d *Dispatcher) runPool(ctx context.Context, opts Options, picks []int, slots int) []Result {
	if slots <= 0 || len(picks) == 0 {
		return nil
	}
	results := make([]Result, len(picks))
	sem := make(chan struct{}, slots)
	var wg sync.WaitGroup
	started := 0
	for i, n := range picks {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			i = len(picks) // stop starting
		}
		if i == len(picks) {
			break
		}
		started++
		wg.Add(1)
		go func(i, n int) {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = d.runOne(ctx, opts, n)
		}(i, n)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return results[:started]
	case <-ctx.Done():
		return []Result{}
	}
}

// reconnect scans workflows.json for this repository's records with a
// recorded PID (RFC §7: closing the inbox must not kill agents, reopening
// it must pick them up). Alive processes are reported as Running; gone
// ones have PID cleared and go through the normal evaluation (closed →
// cleanup, open → failed attempt).
func (d *Dispatcher) reconnect(ctx context.Context, opts Options) ([]Running, []Result, error) {
	return d.reconnectExcluding(ctx, opts, nil)
}

func (d *Dispatcher) reconnectExcluding(ctx context.Context, opts Options, exclude map[int]bool) ([]Running, []Result, error) {
	repoRoot, err := d.Git.RepoRoot(opts.WorkDir)
	if err != nil {
		return nil, nil, fmt.Errorf("dispatch: %w", err)
	}
	key := RepoKey(d.Git.OriginURL(repoRoot))
	d.mu.Lock()
	all, err := d.Store.List()
	d.mu.Unlock()
	if err != nil {
		return nil, nil, fmt.Errorf("dispatch: %w", err)
	}
	var running []Running
	var settled []Result
	for _, w := range all {
		if w.PID <= 0 || w.Part != "" || RepoKey(w.Repository) != key || exclude[w.Issue] {
			continue
		}
		if d.alive(w.PID) {
			if reason := watchdog.StuckReason(w.LogPath, w.StartedAt, time.Now(), opts.StuckAfter, opts.MaxRuntime); reason != nil {
				kill := d.Kill
				if kill == nil {
					kill = watchdog.KillProcessGroup
				}
				if err := kill(w.PID); err != nil {
					// Kill failed: leave it running; the next pass retries.
					running = append(running, Running{Issue: w.Issue, PID: w.PID})
					continue
				}
				res := d.evaluate(ctx, opts, w.Issue, repoRoot, w.Worktree, w.LogPath, reason)
				d.recordRun(opts, w.Issue, w.StartedAt, w.Agent, RepoKey(w.Repository), res)
				settled = append(settled, res)
				continue
			}
			running = append(running, Running{Issue: w.Issue, PID: w.PID})
			continue
		}
		gone := fmt.Errorf("agent process %d is gone without closing the issue", w.PID)
		res := d.evaluate(ctx, opts, w.Issue, repoRoot, w.Worktree, w.LogPath, gone)
		d.recordRun(opts, w.Issue, w.StartedAt, w.Agent, RepoKey(w.Repository), res)
		settled = append(settled, res)
	}
	return running, settled, nil
}

func (d *Dispatcher) alive(pid int) bool {
	if d.ProcessAlive != nil {
		return d.ProcessAlive(pid)
	}
	return processAlive(pid)
}

// processAlive sends signal 0: success or EPERM means the pid exists.
func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

// RepoKey normalizes what workflow.Start stores in Workflow.Repository so
// records of this repository can be matched whatever URL form origin had.
// It is also the key of the repository-scoped dispatch lock (issue #262).
func RepoKey(origin string) string {
	if s := git.RepoSlug(origin); s != "" {
		return s
	}
	if origin == "" {
		return "local"
	}
	return origin
}

// Loop runs a continuous worker pool up to Parallel slots until ctx is
// cancelled. Unlike Once, which waits for an entire batch to finish, Loop
// immediately re-polls and refills freed slots whenever any worker completes,
// so long-running issues never block newly ready or unblocked issues. Agents
// already running are not killed on cancel (RFC §7).
func (d *Dispatcher) Loop(ctx context.Context, interval time.Duration) error {
	opts := d.Opts.withDefaults()
	if opts.LedgerPath == "" {
		opts.LedgerPath = ledger.Path(d.Store.Path)
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}

	var (
		wg             sync.WaitGroup
		activeMu       sync.Mutex
		active         = map[int]bool{}
		pendingResults []Result
		cycleByIssue   = map[int]Result{}
		slotFreed      = make(chan struct{}, 1)
	)

	waitWorkers := func() {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
	}

	for {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-slotFreed:
		default:
		}

		activeMu.Lock()
		activeSnapshot := make(map[int]bool, len(active))
		for n := range active {
			activeSnapshot[n] = true
		}
		workerSettled := pendingResults
		pendingResults = nil
		activeMu.Unlock()

		running, reconnectedSettled, err := d.reconnectExcluding(ctx, opts, activeSnapshot)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			waitWorkers()
			return err
		}

		newlySettled := append(reconnectedSettled, workerSettled...)
		skip := make(map[int]bool, len(activeSnapshot)+len(running)+len(newlySettled))
		for n := range activeSnapshot {
			skip[n] = true
		}
		for _, r := range running {
			skip[r.Issue] = true
		}
		for _, r := range newlySettled {
			skip[r.Issue] = true
		}

		picks, deferred, err := d.pickReady(ctx, opts, skip)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			waitWorkers()
			return err
		}

		activeMu.Lock()
		used := len(active) + len(running)
		avail := opts.Parallel - used
		var toStart []int
		for _, n := range picks {
			if avail <= 0 {
				break
			}
			if active[n] {
				continue
			}
			active[n] = true
			toStart = append(toStart, n)
			avail--
		}
		activeMu.Unlock()

		for _, n := range toStart {
			if ctx.Err() != nil {
				activeMu.Lock()
				delete(active, n)
				activeMu.Unlock()
				continue
			}
			wg.Add(1)
			go func(issue int) {
				defer wg.Done()
				res := d.runOne(ctx, opts, issue)
				activeMu.Lock()
				delete(active, issue)
				if ctx.Err() == nil {
					pendingResults = append(pendingResults, res)
				}
				activeMu.Unlock()
				select {
				case slotFreed <- struct{}{}:
				default:
				}
			}(n)
		}

		if ctx.Err() != nil {
			return nil
		}

		activeMu.Lock()
		activeCount := len(active)
		activeMu.Unlock()

		if len(newlySettled) > 0 || (activeCount == 0 && (len(running) > 0 || len(deferred) > 0)) {
			d.print(Report{Results: newlySettled, Running: running, Deferred: deferred})
		} else if activeCount == 0 && len(running) == 0 && len(deferred) == 0 {
			d.print(Report{})
		}
		for _, r := range newlySettled {
			if r.Outcome == OutcomeBlocked && d.Notify != nil {
				_ = d.Notify.Notify(fmt.Sprintf("lead: #%d blocked", r.Issue), r.Err.Error())
			}
			cycleByIssue[r.Issue] = r
		}
		if activeCount == 0 && len(running) == 0 && len(deferred) == 0 && len(cycleByIssue) > 0 {
			allResults := make([]Result, 0, len(cycleByIssue))
			for _, r := range cycleByIssue {
				allResults = append(allResults, r)
			}
			d.notifyAllDone(allResults)
			cycleByIssue = map[int]Result{}
		}

		select {
		case <-slotFreed:
			continue
		default:
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-slotFreed:
			timer.Stop()
		case <-d.wakeCh():
			timer.Stop()
		case <-timer.C:
		}
	}
}

// RunningCount returns the number of in-progress workflows for the current
// repository. It is safe to call from the UI while a dispatch pass is running.
func (d *Dispatcher) RunningCount() (int, error) {
	opts := d.Opts.withDefaults()
	repoRoot, err := d.Git.RepoRoot(opts.WorkDir)
	if err != nil {
		return 0, err
	}
	key := RepoKey(d.Git.OriginURL(repoRoot))
	d.mu.Lock()
	all, err := d.Store.List()
	d.mu.Unlock()
	if err != nil {
		return 0, err
	}
	var count int
	for _, w := range all {
		if w.Status != state.StatusInProgress || w.Part != "" {
			continue
		}
		if RepoKey(w.Repository) != key {
			continue
		}
		count++
	}
	return count, nil
}

func (d *Dispatcher) runOne(ctx context.Context, opts Options, number int) (res Result) {
	res = Result{Issue: number}
	started := time.Now()
	repo := ""
	originURL := ""
	repoRoot := ""
	slug := ""
	if root, err := d.Git.RepoRoot(opts.WorkDir); err == nil {
		repoRoot = root
		originURL = d.Git.OriginURL(root)
		repo = RepoKey(originURL)
		slug = git.RepoSlug(originURL)
	}
	activeAgent := opts.Agent
	d.mu.Lock()
	if d.starting == nil {
		d.starting = map[int]bool{}
	}
	if d.starting[number] {
		d.mu.Unlock()
		res.Outcome, res.Err = OutcomeError, fmt.Errorf("#%d: already starting", number)
		return res
	}
	d.starting[number] = true
	prevWf, hadPrev, _ := d.Store.Get(number, "")
	d.mu.Unlock()
	defer func() {
		// On cancellation reconnect owns the record only while the PID is
		// still in the state file. evaluate's failure path clears the PID,
		// and then this defer is the only place the attempt can be recorded.
		if ctx.Err() != nil {
			d.mu.Lock()
			w, ok, err := d.Store.Get(number, "")
			d.mu.Unlock()
			if err == nil && ok && w.PID > 0 {
				d.mu.Lock()
				delete(d.starting, number)
				d.mu.Unlock()
				return
			}
		}
		d.recordRun(opts, number, started, activeAgent, repo, res)
		d.mu.Lock()
		delete(d.starting, number)
		d.mu.Unlock()
	}()

	iss, err := d.Gh.View(ctx, number)
	if err != nil {
		return d.failPreLaunch(ctx, opts, number, "", "", "", originURL, fmt.Errorf("#%d: view: %w", number, err))
	}
	if strings.EqualFold(iss.State, "CLOSED") {
		return d.evaluate(ctx, opts, number, repoRoot, prevWf.Worktree, prevWf.LogPath, nil)
	}
	if _, err := scenario.EnsureFromIssue(filepath.Dir(d.Store.Path), slug, number, iss.Body); err != nil {
		return d.failPreLaunch(ctx, opts, number, git.BranchName(number, iss.Title), "", "", originURL, fmt.Errorf("#%d: freeze scenario: %w", number, err))
	}

	start, err := workflow.Start(ctx, d.Git, d.Store, workflow.StartOptions{
		Issue: iss, Mode: state.ModeImplement, Worktree: "auto", WorkDir: opts.WorkDir, StoreLock: &d.mu,
	})
	if err != nil {
		return d.failPreLaunch(ctx, opts, number, git.BranchName(number, iss.Title), "", "", originURL, err)
	}
	res.Worktree = start.Worktree
	if hadPrev && prevWf.Status == state.StatusCompleted {
		hadPrev = false
	}

	prompt := d.buildPromptForRun(ctx, iss, prevWf, hadPrev, start.Worktree, start.Branch)
	if opts.LogDir != "" {
		_ = os.MkdirAll(opts.LogDir, 0o755)
	}
	launcher := d.Launcher
	if el, ok := launcher.(*ExecLauncher); ok {
		cp := *el
		if cp.StuckAfter == 0 {
			cp.StuckAfter = opts.StuckAfter
		}
		if cp.MaxRuntime == 0 {
			cp.MaxRuntime = opts.MaxRuntime
		}
		launcher = &cp
	}
	agents := opts.agentChain()
	var logPath string
	var waitErr error
	for idx, curAgent := range agents {
		activeAgent = curAgent
		argv, err := agent.HeadlessArgv(curAgent, prompt)
		if err != nil {
			return d.failPreLaunch(ctx, opts, number, start.Branch, start.Worktree, "", originURL, fmt.Errorf("#%d: %w", number, err))
		}
		logPath = filepath.Join(opts.LogDir, fmt.Sprintf("issue-%d-%s.log", number, time.Now().UTC().Format("20060102T150405Z")))
		res.LogPath = logPath

		proc, err := launcher.Start(ctx, start.Worktree, argv, logPath)
		if err != nil {
			return d.failPreLaunch(ctx, opts, number, start.Branch, start.Worktree, logPath, originURL, fmt.Errorf("#%d: launch %s: %w", number, curAgent, err))
		}
		if err := d.update(number, func(w *state.Workflow) {
			w.Agent, w.PID, w.LogPath = curAgent, proc.Pid(), logPath
			w.StartedAt = time.Now()
		}); err != nil {
			return d.failPreLaunch(ctx, opts, number, start.Branch, start.Worktree, logPath, originURL, err)
		}

		waitErr = proc.Wait()
		if ctx.Err() != nil {
			return Result{Issue: number, Worktree: start.Worktree, LogPath: logPath, Outcome: OutcomeRetry}
		}
		if idx+1 < len(agents) && waitErr != nil {
			tail := logtail.Tail(logPath, BlockedLogLines, BlockedLogBytes)
			if IsFailoverError(waitErr, tail) {
				if d.Out != nil {
					d.outMu.Lock()
					fmt.Fprintf(d.Out, "#%d: %s hit quota/auth error, failing over to %s\n", number, curAgent, agents[idx+1])
					d.outMu.Unlock()
				}
				continue
			}
		}
		break
	}
	opts.Agent = activeAgent
	return d.evaluate(ctx, opts, number, start.RepoRoot, start.Worktree, logPath, waitErr)
}

func (d *Dispatcher) failPreLaunch(ctx context.Context, opts Options, number int, branch, worktree, logPath, origin string, err error) Result {
	res := Result{Issue: number, Worktree: worktree, LogPath: logPath, Err: err}
	if ctx.Err() != nil {
		res.Outcome = OutcomeError
		return res
	}
	cause := err.Error()
	var attempts int
	d.mu.Lock()
	w, ok, gerr := d.Store.Get(number, "")
	if gerr != nil {
		d.mu.Unlock()
		res.Outcome, res.Err = OutcomeError, gerr
		return res
	}
	if !ok {
		repo := origin
		if repo == "" {
			repo = "local"
		}
		w = state.Workflow{
			Repository: repo,
			Issue:      number,
			Mode:       state.ModeImplement,
			Branch:     branch,
			Worktree:   worktree,
			Status:     state.StatusInProgress,
			Agent:      opts.Agent,
		}
	}
	w.Attempts++
	w.ConflictPending = false
	w.PID = 0
	w.LastError = cause
	if logPath != "" {
		w.LogPath = logPath
	}
	attempts = w.Attempts
	uerr := d.Store.Upsert(w)
	d.mu.Unlock()
	if uerr != nil {
		res.Outcome, res.Err = OutcomeError, uerr
		return res
	}
	res.Attempts = attempts
	if attempts < opts.MaxAttempts {
		res.Outcome = OutcomeError
		res.FailureReason = classifyDispatchFailure(string(res.Outcome), err, cause, logPath)
		return res
	}
	if berr := d.block(ctx, opts, number, attempts, cause, logPath, worktree); berr != nil {
		res.Outcome, res.Err = OutcomeError, berr
		return res
	}
	res.Outcome = OutcomeBlocked
	res.FailureReason = classifyDispatchFailure(string(res.Outcome), err, cause, logPath)
	return res
}

// recordRun appends one ledger line for a finished run (issue #274). The
// history workflows.json deletes on completion lives here.
func (d *Dispatcher) recordRun(opts Options, number int, started time.Time, agent, repo string, res Result) {
	if opts.LedgerPath == "" {
		return
	}
	rec := ledger.Record{
		Repo:               repo,
		Issue:              number,
		Phase:              ledger.PhaseRun,
		Agent:              agent,
		Mode:               state.ModeImplement,
		StartedAt:          started,
		EndedAt:            time.Now(),
		Outcome:            string(res.Outcome),
		Attempts:           res.Attempts,
		ConflictRecoveries: res.ConflictRecoveries,
		FailureReason:      res.FailureReason,
	}
	if rec.FailureReason == "" && res.Outcome != OutcomeCompleted && res.Err != nil {
		rec.FailureReason = ledger.ClassifyFailure(string(res.Outcome), res.Err.Error())
	}
	if res.LogPath != "" {
		if sum, err := logtail.Summarize(res.LogPath); err == nil {
			rec.InputTokens = sum.InputTokens
			rec.OutputTokens = sum.OutputTokens
			rec.CostUSD = sum.CostUSD
			rec.ToolCalls = sum.ToolCalls
		}
	}
	if err := ledger.Append(opts.LedgerPath, rec); err != nil {
		fmt.Fprintf(os.Stderr, "dispatch: ledger: %v\n", err)
	}
}

// evaluate settles an issue whose agent is no longer running: closed on
// GitHub → remove worktree and record (completed); otherwise count the
// attempt and, at MaxAttempts, block it. waitErr is the agent's exit error
// (nil = exited cleanly but left the issue open).
func (d *Dispatcher) evaluate(ctx context.Context, opts Options, number int, repoRoot, worktree, logPath string, waitErr error) Result {
	res := Result{Issue: number, Worktree: worktree, LogPath: logPath}

	after, viewErr := d.Gh.View(ctx, number)
	if viewErr == nil && !strings.EqualFold(after.State, "CLOSED") && waitErr == nil && opts.VerifyCmd != "" && dirExists(worktree) {
		runner := opts.VerifyRunner
		if runner == nil {
			runner = defaultVerifyRunner
		}
		vout, verr := runner(ctx, worktree, opts.VerifyCmd)
		if verr != nil {
			cause := formatVerifyFailure(opts.VerifyCmd, verr, vout)
			res.Err = fmt.Errorf("#%d: %s", number, cause)
			res.FailureReason = ledger.FailureVerifyFail
			var verifyAttempts int
			if uerr := d.update(number, func(w *state.Workflow) {
				w.VerifyAttempts++
				w.PID = 0
				w.LastError = cause
				verifyAttempts = w.VerifyAttempts
			}); uerr != nil {
				res.Outcome, res.Err = OutcomeError, uerr
				return res
			}
			res.Attempts = verifyAttempts
			maxVerify := opts.MaxVerifyAttempts
			if maxVerify <= 0 {
				maxVerify = DefaultMaxVerifyAttempts
			}
			if verifyAttempts < maxVerify {
				res.Outcome = OutcomeRetry
				return res
			}
			if berr := d.block(ctx, opts, number, verifyAttempts, cause, logPath, worktree); berr != nil {
				res.Outcome, res.Err = OutcomeError, berr
				return res
			}
			res.Outcome = OutcomeBlocked
			return res
		}
		_ = d.update(number, func(w *state.Workflow) {
			w.VerifyAttempts = 0
		})
	}

	landCause := ""
	ranLand := false
	if viewErr == nil && !strings.EqualFold(after.State, "CLOSED") && d.Land != nil && waitErr == nil {
		d.mu.Lock()
		w, ok, werr := d.Store.Get(number, "")
		d.mu.Unlock()
		switch {
		case werr != nil:
			landCause = "state read for landing: " + werr.Error()
		case !ok || w.Branch == "":
			landCause = "no workflow branch for landing"
		default:
			pr, perr := d.Gh.PrNumberForBranch(ctx, w.Branch)
			switch {
			case perr != nil:
				landCause = "PR lookup for landing: " + perr.Error()
			case pr == 0:
				landCause = "no open PR for branch " + w.Branch
			default:
				ranLand = true
				if lerr := d.Land(ctx, number, pr); lerr != nil {
					waitErr = fmt.Errorf("land: %w", lerr)
				}
				after, viewErr = d.Gh.View(ctx, number)
			}
		}
	}
	if viewErr == nil && strings.EqualFold(after.State, "CLOSED") {
		d.mu.Lock()
		if w, ok, gerr := d.Store.Get(number, ""); gerr == nil && ok {
			if w.Attempts > 0 {
				res.Attempts = w.Attempts + 1
			}
			res.ConflictRecoveries = w.ConflictAttempts
		}
		d.mu.Unlock()
		if worktree != "" {
			if err := d.Git.WorktreeRemove(repoRoot, worktree, true); err != nil {
				res.Outcome, res.Err = OutcomeError, fmt.Errorf("#%d: closed, but worktree cleanup failed: %w", number, err)
				return res
			}
		}
		d.mu.Lock()
		_, err := d.Store.Delete(number, "")
		d.mu.Unlock()
		if err != nil {
			res.Outcome, res.Err = OutcomeError, err
			return res
		}
		res.Outcome = OutcomeCompleted
		return res
	}

	cause := "agent exited without closing the issue"
	if waitErr == nil && landCause != "" {
		cause = landCause
	}
	switch {
	case waitErr != nil:
		cause = waitErr.Error()
	case viewErr != nil:
		cause = "could not re-check issue state: " + viewErr.Error()
	}
	res.Err = fmt.Errorf("#%d: %s", number, cause)

	if ranLand && ports.IsMergeConflictError(waitErr) {
		var conflictAttempts int
		if err := d.update(number, func(w *state.Workflow) {
			w.ConflictAttempts++
			w.ConflictPending = true
			w.PID = 0
			w.LastError = cause
			conflictAttempts = w.ConflictAttempts
		}); err != nil {
			res.Outcome, res.Err = OutcomeError, err
			return res
		}
		res.FailureReason = ledger.FailureMergeConflict
		if conflictAttempts <= opts.MaxConflictAttempts {
			res.Outcome = OutcomeRetry
			return res
		}
		_ = d.update(number, func(w *state.Workflow) {
			w.ConflictPending = false
		})
		if err := d.block(ctx, opts, number, conflictAttempts, cause, logPath, worktree); err != nil {
			res.Outcome, res.Err = OutcomeError, err
			return res
		}
		res.Outcome = OutcomeBlocked
		return res
	}

	var attempts int
	if err := d.update(number, func(w *state.Workflow) {
		w.Attempts++
		w.ConflictPending = false
		w.PID = 0
		w.LastError = cause
		attempts = w.Attempts
	}); err != nil {
		res.Outcome, res.Err = OutcomeError, err
		return res
	}
	res.Attempts = attempts
	if attempts < opts.MaxAttempts && !strings.Contains(cause, "--override-guardrail") {
		res.Outcome = OutcomeRetry
		res.FailureReason = classifyDispatchFailure(string(res.Outcome), waitErr, cause, logPath)
		return res
	}

	if err := d.block(ctx, opts, number, attempts, cause, logPath, worktree); err != nil {
		res.Outcome, res.Err = OutcomeError, err
		return res
	}
	res.Outcome = OutcomeBlocked
	res.FailureReason = classifyDispatchFailure(string(res.Outcome), waitErr, cause, logPath)
	return res
}

func classifyDispatchFailure(outcome string, waitErr error, cause, logPath string) string {
	var hi *watchdog.HealthIssue
	if errors.As(waitErr, &hi) {
		switch hi.Kind {
		case watchdog.KindThrashing:
			return ledger.FailureThrashingLoop
		case watchdog.KindStall, watchdog.KindMaxRuntime:
			return ledger.FailureStallTimeout
		}
	}
	if ports.IsMergeConflictError(waitErr) {
		return ledger.FailureMergeConflict
	}
	var tail string
	if logPath != "" {
		tail = logtail.Tail(logPath, BlockedLogLines, BlockedLogBytes)
	}
	if IsQuotaError(waitErr, tail) {
		return ledger.FailureRateLimit
	}
	if IsAuthError(waitErr, tail) {
		return ledger.FailureAuthError
	}
	return ledger.ClassifyFailure(outcome, cause)
}

// Blocked report log caps (issue #188): the excerpt stays readable.
const (
	BlockedLogLines = 30
	BlockedLogBytes = 8 << 10
)

// block swaps ready→blocked on GitHub, posts the cause, and marks local state.
func (d *Dispatcher) block(ctx context.Context, opts Options, number, attempts int, cause, logPath, worktree string) error {
	if err := d.Gh.IssueRemoveLabel(ctx, number, opts.ReadyLabel); err != nil {
		return fmt.Errorf("#%d: remove label %s: %w", number, opts.ReadyLabel, err)
	}
	if err := d.Gh.IssueAddLabel(ctx, number, opts.BlockedLabel); err != nil {
		return fmt.Errorf("#%d: add label %s: %w", number, opts.BlockedLabel, err)
	}
	body := fmt.Sprintf(`lead dispatch: %d 回連続で完了（PR マージ・Issue クローズ）まで到達できなかったため `+"`%s`"+` にしました。

- エージェント: %s
- 最終エラー: %s
- ログ: %s
- worktree: %s
- ログ抜粋（末尾%d行）:

%s
原因を直すか方針をこの Issue にコメントしてから `+"`%s`"+` ラベルを戻すと再走します。`,
		attempts, opts.BlockedLabel, opts.Agent, cause, logPath, worktree, BlockedLogLines, indentExcerpt(logtail.Tail(logPath, BlockedLogLines, BlockedLogBytes)), opts.ReadyLabel)
	if err := d.Gh.IssueComment(ctx, number, body); err != nil {
		return fmt.Errorf("#%d: comment: %w", number, err)
	}
	return d.update(number, func(w *state.Workflow) { w.Status = state.StatusBlocked })
}

func (d *Dispatcher) reopenIfReadiedOnGitHub(ctx context.Context, number int, opts Options) bool {
	if d.Gh == nil {
		return false
	}
	iss, err := d.Gh.View(ctx, number)
	if err != nil {
		return false
	}
	if !slices.Contains(iss.Labels, opts.ReadyLabel) || slices.Contains(iss.Labels, opts.BlockedLabel) {
		return false
	}
	_ = d.update(number, func(w *state.Workflow) {
		w.Status = state.StatusInProgress
		w.Attempts = 0
		w.ConflictAttempts = 0
		w.ConflictPending = false
		w.VerifyAttempts = 0
		w.LastError = ""
		w.PID = 0
	})
	return true
}

// indentExcerpt renders a log tail as an indented markdown block so fences
// inside agent output cannot break the comment. Empty tail → "(ログなし)".
func indentExcerpt(tail string) string {
	if tail == "" {
		return "    (ログなし)"
	}
	lines := strings.Split(strings.TrimSuffix(tail, "\n"), "\n")
	for i := range lines {
		lines[i] = "    " + lines[i]
	}
	return strings.Join(lines, "\n")
}

// update applies fn to the stored record under the dispatcher lock.
// Stop terminates the running agent for number and cleans up: kill the
// process group, remove the worktree, comment on the issue, and delete the
// state record. The ready label is kept so the issue returns to the
// dispatch queue (issue #185). Records of other repositories, or issues
// with no live entry, report an error.
func (d *Dispatcher) Stop(ctx context.Context, number int) error {
	opts := d.Opts.withDefaults()
	repoRoot, err := d.Git.RepoRoot(opts.WorkDir)
	if err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	key := RepoKey(d.Git.OriginURL(repoRoot))
	d.mu.Lock()
	defer d.mu.Unlock()
	w, ok, err := d.Store.Get(number, "")
	if err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	stateDir := filepath.Dir(d.Store.Path)
	_, statErr := os.Stat(landing.Path(stateDir, number))
	hasLanding := statErr == nil
	repoMatch := ok && RepoKey(w.Repository) == key
	hasRunningAgent := repoMatch && w.PID > 0
	if !hasRunningAgent && !hasLanding {
		return fmt.Errorf("stop: no running agent for #%d", number)
	}
	if hasRunningAgent {
		kill := d.Kill
		if kill == nil {
			kill = watchdog.KillProcessGroup
		}
		if err := kill(w.PID); err != nil {
			return fmt.Errorf("stop: kill agent for #%d: %w", number, err)
		}
	}
	if repoMatch && w.Worktree != "" {
		if err := d.Git.WorktreeRemove(repoRoot, w.Worktree, true); err != nil {
			return fmt.Errorf("stop: remove worktree for #%d: %w", number, err)
		}
	}
	if hasLanding {
		if err := landing.Clear(stateDir, number); err != nil {
			return fmt.Errorf("stop: clear landing for #%d: %w", number, err)
		}
	}
	if err := d.Gh.IssueComment(ctx, number, "Interrupted by user (`lead stop`); the issue stays ready for redispatch."); err != nil {
		return fmt.Errorf("stop: comment on #%d: %w", number, err)
	}
	if repoMatch {
		if _, err := d.Store.Delete(number, ""); err != nil {
			return fmt.Errorf("stop: delete state for #%d: %w", number, err)
		}
	}
	return nil
}

func (d *Dispatcher) update(number int, fn func(*state.Workflow)) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	w, ok, err := d.Store.Get(number, "")
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("#%d: state record vanished", number)
	}
	fn(&w)
	return d.Store.Upsert(w)
}

func (d *Dispatcher) print(rep Report) {
	if d.Out == nil {
		return
	}
	d.outMu.Lock()
	defer d.outMu.Unlock()
	for _, r := range rep.Running {
		fmt.Fprintf(d.Out, "#%d running (pid %d, reconnected)\n", r.Issue, r.PID)
	}
	for _, n := range rep.Deferred {
		fmt.Fprintf(d.Out, "#%d deferred (open dependencies)\n", n)
	}
	if len(rep.Results) == 0 {
		if len(rep.Running) == 0 && len(rep.Deferred) == 0 {
			fmt.Fprintln(d.Out, "dispatch: no ready issues")
		}
		return
	}
	for _, r := range rep.Results {
		line := fmt.Sprintf("#%d %s", r.Issue, r.Outcome)
		if r.Attempts > 0 {
			line += fmt.Sprintf(" (attempt %d)", r.Attempts)
		}
		if r.Err != nil {
			line += ": " + r.Err.Error()
		}
		if r.LogPath != "" {
			line += "  log=" + r.LogPath
		}
		fmt.Fprintln(d.Out, line)
	}
}

// BuildPrompt is the headless implementation prompt: the issue itself plus
// the steps through PR creation. The orchestrator (`lead land`) runs review
// and merge afterwards (issue #298), so the agent must leave the issue open.
// Project rules files are read by the agent CLI itself and are not inlined.
func BuildPrompt(iss ports.Issue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Issue #%d: %s\n", iss.Number, iss.Title)
	if body := strings.TrimSpace(iss.Body); body != "" {
		b.WriteString("\n" + body + "\n")
	}
	fmt.Fprintf(&b, `
---
## 完了定義（lead dispatch）

この Issue の実装と PR 作成までをヘッドレスで担当する。review と merge はオーケストレーターが行うので、次を守ること。

1. 現在のディレクトリ（この Issue 専用の worktree・ブランチ）で作業する。main には直接 push しない。
2. TDD: 先に失敗するテストを追加して Red を確認し、実装して Green にする。
3. リポジトリのテストをすべてパスさせる（./test/run-tests.sh、なければ go test ./... 等プロジェクト固有のコマンド）。
4. git push -u origin <現在のブランチ> し、gh pr create --fill --base main で PR を作る。PR 本文に Issue の受入条件をチェックリストとして転記し、Closes #%d を含める。既に PR がある場合は新規作成せず、その PR を更新する。
5. PR を作ったら終了する。review と merge はオーケストレーターが行う。あなたはマージも Issue の close もしない（open のまま残す）。リポジトリの AGENTS.md やスキルに review→finish の手順があっても、このヘッドレス実行ではこのプロンプトが優先され、PR 作成で止まる。再試行で起動された場合は、PR の review 所見コメントや CI 失敗を読んで直す。

AGENTS.md、.claude/、.devin/ などプロジェクト規約ファイルは、この Issue で明示されていない限り編集しない。
`, iss.Number)
	return b.String()
}

const (
	maxVerifyErrorBytes      = 1536
	maxHandoffErrorChars     = 1600
	maxLogSummaryChars       = 1200
	maxPRCommentChars        = 1000
	maxPRCommentsTotalChars  = 3000
	maxDiffStatChars         = 1500
	maxHandoffCommentsCount  = 5
)

func dirExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func defaultVerifyRunner(ctx context.Context, workDir, cmd string) (string, error) {
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	c.Dir = workDir
	out, err := c.CombinedOutput()
	return string(out), err
}

func formatVerifyFailure(cmd string, err error, output string) string {
	prefix := fmt.Sprintf("verify_cmd (%s) failed: %v", cmd, err)
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return tailUTF8Bytes(prefix, maxVerifyErrorBytes)
	}
	msg := prefix + "\n" + trimmed
	if len(msg) <= maxVerifyErrorBytes {
		return msg
	}
	const sep = "\n...(truncated)\n"
	budget := maxVerifyErrorBytes - len(prefix) - len(sep)
	if budget <= 0 {
		return tailUTF8Bytes(msg, maxVerifyErrorBytes)
	}
	return prefix + sep + tailUTF8Bytes(trimmed, budget)
}

func tailUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// buildPromptForRun appends structured handoff context (previous failure cause,
// log error summary, PR review comments, git diff --stat, and issue comments)
// on retries or when an open PR already exists (issues #309, #337), or emits
// a dedicated conflict resolution prompt when landing hit a merge conflict.
func (d *Dispatcher) buildPromptForRun(ctx context.Context, iss ports.Issue, prev state.Workflow, hadPrev bool, startWorktree, startBranch string) string {
	if hadPrev && prev.ConflictPending {
		return d.buildConflictPrompt(ctx, iss, prev)
	}
	base := BuildPrompt(iss)
	if pitfalls := d.knownRepoPitfallsSection(prev, startWorktree); pitfalls != "" {
		base += pitfalls
	}

	worktree := prev.Worktree
	if worktree == "" {
		worktree = startWorktree
	}
	branch := prev.Branch
	if branch == "" {
		branch = startBranch
	}
	if branch == "" && iss.Number > 0 && iss.Title != "" {
		branch = git.BranchName(iss.Number, iss.Title)
	}

	pr := d.lookupOpenPR(ctx, prev, branch)
	isRetry := hadPrev && (prev.Attempts > 0 || prev.LastError != "")
	if !isRetry && pr == 0 {
		return base
	}

	attemptNo := prev.Attempts + 1
	if !hadPrev {
		attemptNo = 1
	}

	var fb strings.Builder
	fmt.Fprintf(&fb, "\n---\n## 前回試行からの構造化引継ぎ（試行 %d 回目）\n", attemptNo)
	fb.WriteString("\n- 再発防止原則: 表面的な対症療法にとどめず、なぜ前回失敗したかを設計（状態の単一情報源・不変条件）・実装（境界条件）・確認（なぜ既存テストが見逃したか）の3レイヤーで分析し、同種の問題が再発しないテストを追加してから修正すること。\n")
	if prev.LastError != "" {
		fmt.Fprintf(&fb, "\n### 直近の失敗理由\n- %s\n", truncateRunes(sanitizeFeedback(prev.LastError), maxHandoffErrorChars))
	}
	if summary := summarizeLogErrors(prev.LogPath); summary != "" {
		fmt.Fprintf(&fb, "\n### ログ末尾エラー要約\n%s\n", indentExcerpt(sanitizeFeedback(summary)))
	}
	if pr > 0 && d.Gh != nil {
		if prComments, err := d.Gh.PrComments(ctx, pr); err == nil && len(prComments) > 0 {
			fmt.Fprintf(&fb, "\n### PR #%d レビュー所見・コメント\n", pr)
			start := max(0, len(prComments)-maxHandoffCommentsCount)
			remaining := maxPRCommentsTotalChars
			for _, c := range prComments[start:] {
				if remaining <= 0 {
					break
				}
				body := truncateRunes(sanitizeFeedback(strings.TrimSpace(c.Body)), min(maxPRCommentChars, remaining))
				if body == "" {
					continue
				}
				fmt.Fprintf(&fb, "- @%s: %s\n", c.Author, body)
				remaining -= len([]rune(body))
			}
		}
	}
	if stat := d.worktreeDiffStat(worktree); stat != "" {
		fmt.Fprintf(&fb, "\n### 変更済みファイル (git diff --stat)\n%s\n", indentExcerpt(truncateRunes(stat, maxDiffStatChars)))
	}
	if d.Gh != nil {
		if comments, err := d.Gh.IssueComments(ctx, iss.Number); err == nil && len(comments) > 0 {
			fb.WriteString("\n### Issue コメント\n")
			start := max(0, len(comments)-maxHandoffCommentsCount)
			for _, c := range comments[start:] {
				body := truncateRunes(sanitizeFeedback(strings.TrimSpace(c.Body)), maxPRCommentChars)
				if body == "" {
					continue
				}
				fmt.Fprintf(&fb, "- @%s: %s\n", c.Author, body)
			}
		}
	}
	return base + fb.String()
}

func (d *Dispatcher) knownRepoPitfallsSection(prev state.Workflow, startWorktree string) string {
	if d.Opts.LedgerPath == "" {
		return ""
	}
	recs, err := ledger.Read(d.Opts.LedgerPath)
	if err != nil || len(recs) == 0 {
		return ""
	}
	repo := ""
	if prev.Repository != "" {
		repo = RepoKey(prev.Repository)
	} else if d.Git != nil {
		for _, dir := range []string{startWorktree, d.Opts.WorkDir} {
			if dir == "" {
				continue
			}
			if root, rerr := d.Git.RepoRoot(dir); rerr == nil && root != "" {
				repo = RepoKey(d.Git.OriginURL(root))
				break
			}
		}
	}
	pitfalls := ledger.TopPitfalls(ledger.ForRepo(recs, repo), 3)
	if len(pitfalls) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n## Known Repo Pitfalls\n")
	for _, p := range pitfalls {
		b.WriteString("- " + p + "\n")
	}
	return b.String()
}

func (d *Dispatcher) lookupOpenPR(ctx context.Context, prev state.Workflow, branch string) int {
	if d.Gh != nil && branch != "" {
		if n, err := d.Gh.PrNumberForBranch(ctx, branch); err == nil && n > 0 {
			return n
		}
	}
	if len(prev.PullRequests) > 0 {
		return prev.PullRequests[len(prev.PullRequests)-1].Number
	}
	return 0
}

func (d *Dispatcher) worktreeDiffStat(worktree string) string {
	if worktree == "" {
		return ""
	}
	base := ""
	if resolver, ok := d.Git.(interface{ ResolveDefaultBase(string) string }); ok {
		base = resolver.ResolveDefaultBase(worktree)
	}
	if dg, ok := d.Git.(interface{ DiffStat(dir, base string) (string, error) }); ok {
		if out, err := dg.DiffStat(worktree, base); err == nil {
			return strings.TrimSpace(out)
		}
		return ""
	}
	if _, err := os.Stat(filepath.Join(worktree, ".git")); err == nil {
		if out, err := git.New().DiffStat(worktree, base); err == nil {
			return strings.TrimSpace(out)
		}
	}
	return ""
}

func summarizeLogErrors(logPath string) string {
	if logPath == "" {
		return ""
	}
	tail := logtail.Tail(logPath, BlockedLogLines, BlockedLogBytes)
	if tail == "" {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(tail), "\n")
	var errs []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && watchdog.IsErrorLine(trimmed) {
			errs = append(errs, trimmed)
		}
	}
	if len(errs) == 0 {
		start := max(0, len(lines)-5)
		errs = lines[start:]
	} else if len(errs) > 8 {
		errs = errs[len(errs)-8:]
	}
	return truncateRunes(strings.Join(errs, "\n"), maxLogSummaryChars)
}

func truncateRunes(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}

func sanitizeFeedback(s string) string {
	r := strings.NewReplacer(
		"lead review", "orchestrator-review",
		"lead finish", "orchestrator-finish",
		"gh pr merge", "pr-merge",
		"SCENARIOS", "scenarios-score",
	)
	return r.Replace(s)
}

func (d *Dispatcher) buildConflictPrompt(ctx context.Context, iss ports.Issue, prev state.Workflow) string {
	pr := 0
	if d.Gh != nil && prev.Branch != "" {
		if n, err := d.Gh.PrNumberForBranch(ctx, prev.Branch); err == nil && n > 0 {
			pr = n
		}
	}
	if pr == 0 && len(prev.PullRequests) > 0 {
		pr = prev.PullRequests[len(prev.PullRequests)-1].Number
	}
	base := "main"
	if prev.Worktree != "" {
		if resolver, ok := d.Git.(interface{ ResolveDefaultBase(string) string }); ok {
			if b := resolver.ResolveDefaultBase(prev.Worktree); b != "" {
				base = b
			}
		}
	}
	prLabel := "open PR"
	if pr > 0 {
		prLabel = fmt.Sprintf("PR #%d", pr)
	}
	branch := prev.Branch
	if branch == "" {
		branch = "HEAD"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Issue #%d: %s\n", iss.Number, iss.Title)
	if body := strings.TrimSpace(iss.Body); body != "" {
		b.WriteString("\n" + body + "\n")
	}
	fmt.Fprintf(&b, `
---
## コンフリクト解消指示（lead dispatch: リベース復旧 %d 回目）

%s（ブランチ: %s）はベースブランチ %s とマージコンフリクトしているため、現在の worktree でクリーンにリベースしてコンフリクトを解消してください。

- 失敗状況: %s

### 実行手順
1. ベースブランチを取得してリベースを開始する:
   - git fetch origin %s
   - git rebase origin/%s
2. 衝突したファイルを確認（git status）し、上流 origin/%s に先にマージされた他 Issue の変更（新しいモジュール、設定、テスト、登録処理など）を削除・上書きせず、この Issue #%d の機能・受入条件も両立する形で丁寧に統合する。
3. 解消後に git add <解消ファイル> && git rebase --continue でリベースを完了させる。
4. リベース後のコードでプロジェクトのテストを実行し、全テストがパスすることを確認する。
5. git push --force-with-lease origin %s で既存の %s を更新する（新しい PR は作らない・マージや Issue クローズもしない）。

AGENTS.md、.claude/、.devin/ などプロジェクト規約ファイルは、この Issue で明示されていない限り編集しない。
`, prev.ConflictAttempts, prLabel, branch, base, sanitizeFeedback(prev.LastError), base, base, base, iss.Number, branch, prLabel)
	return b.String()
}

// ExecLauncher runs the agent binary as a child process. Output is
// appended to logPath; stdin is /dev/null so a prompt for input fails
// fast instead of hanging. exec.Command (not CommandContext) on purpose:
// cancelling lead must not kill a running agent (RFC §7).
//
// While Wait() runs, a live watchdog periodically checks stall, max runtime,
// and thrashing via watchdog.CheckHealth, killing the process group and
// returning *watchdog.StalledError on failure (issue #337).
type ExecLauncher struct {
	LookPath func(name string) (string, error)
	// StuckAfter treats an agent with no log output this long as failed.
	// Zero uses DefaultStuckAfter; negative disables the idle check.
	StuckAfter time.Duration
	// MaxRuntime caps one run. Zero uses DefaultMaxRuntime; negative disables.
	MaxRuntime time.Duration
	// PollInterval overrides the watchdog tick interval when positive.
	PollInterval time.Duration
	// ThrashThreshold sets repeated error line count for thrashing detection.
	// Zero uses watchdog.DefaultThrashThreshold; negative disables.
	ThrashThreshold int
}

var _ Launcher = (*ExecLauncher)(nil)

// Start implements Launcher.
func (l *ExecLauncher) Start(ctx context.Context, dir string, argv []string, logPath string) (Process, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("dispatch: empty argv")
	}
	lookPath := l.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if _, err := lookPath(argv[0]); err != nil {
		return nil, &ports.BinaryNotFoundError{Binary: argv[0]}
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, fmt.Errorf("dispatch: log dir: %w", err)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("dispatch: open log: %w", err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Stdout = f
	cmd.Stderr = f
	// Own process group so Stop can SIGKILL the whole tree (issue #185).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		f.Close()
		return nil, fmt.Errorf("dispatch: start %s: %w", argv[0], err)
	}
	stuckAfter := l.StuckAfter
	if stuckAfter == 0 {
		stuckAfter = DefaultStuckAfter
	} else if stuckAfter < 0 {
		stuckAfter = 0
	}
	maxRuntime := l.MaxRuntime
	if maxRuntime == 0 {
		maxRuntime = DefaultMaxRuntime
	} else if maxRuntime < 0 {
		maxRuntime = 0
	}
	thrash := l.ThrashThreshold
	if thrash == 0 {
		thrash = watchdog.DefaultThrashThreshold
	} else if thrash < 0 {
		thrash = 0
	}
	return &execProcess{
		cmd:             cmd,
		log:             f,
		logPath:         logPath,
		startedAt:       time.Now(),
		stuckAfter:      stuckAfter,
		maxRuntime:      maxRuntime,
		pollInterval:    l.PollInterval,
		thrashThreshold: thrash,
	}, nil
}

type execProcess struct {
	cmd             *exec.Cmd
	log             *os.File
	logPath         string
	startedAt       time.Time
	stuckAfter      time.Duration
	maxRuntime      time.Duration
	pollInterval    time.Duration
	thrashThreshold int
}

func (p *execProcess) Pid() int { return p.cmd.Process.Pid }

func (p *execProcess) Wait() error {
	stop := make(chan struct{})
	killReason := p.watch(stop)
	err := p.cmd.Wait()
	close(stop)
	reason := <-killReason
	p.log.Close()
	if reason != nil {
		return &watchdog.StalledError{Reason: reason}
	}
	return err
}

func (p *execProcess) watch(stop <-chan struct{}) <-chan error {
	out := make(chan error, 1)
	if p.stuckAfter <= 0 && p.maxRuntime <= 0 && p.thrashThreshold <= 0 {
		out <- nil
		return out
	}
	interval := p.pollInterval
	if interval <= 0 {
		if p.stuckAfter > 0 || p.maxRuntime > 0 {
			interval = watchdog.PollInterval(p.stuckAfter, p.maxRuntime)
		} else {
			interval = 5 * time.Second
		}
	}
	pid := p.cmd.Process.Pid
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				out <- nil
				return
			case now := <-ticker.C:
				if reason := watchdog.CheckHealth(p.logPath, p.startedAt, now, p.stuckAfter, p.maxRuntime, p.thrashThreshold); reason != nil {
					_ = watchdog.KillProcessGroup(pid)
					out <- reason
					return
				}
			}
		}
	}()
	return out
}
