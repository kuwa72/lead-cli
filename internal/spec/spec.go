// Package spec is the 仕様 AI (docs/rfc-inbox-ux.md §8, issue #94):
// `lead say "<one-liner>"` runs a spec agent headlessly and files the
// resulting issue drafts with `gh issue create --label needs-review`.
//
// Flow: build a prompt (one-liner + repository rules + optional parent
// issue or redraft target) → run the agent via agent.HeadlessArgv with its
// output captured to a log file → parse the JSON it prints → lint titles
// with prompter.LintTitle → create (or edit) issues through ports.GhClient.
// GitHub is the only state: nothing is written besides the agent log.
package spec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"text/template"
	"time"

	"golang.org/x/term"

	"github.com/kuwa72/lead-cli/internal/adapters/agent"
	"github.com/kuwa72/lead-cli/internal/issuecheck"
	"github.com/kuwa72/lead-cli/internal/logtail"
	"github.com/kuwa72/lead-cli/internal/notify"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/prompter"
	"github.com/kuwa72/lead-cli/internal/risk"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/watchdog"
)

// DefaultLabel marks issues awaiting human approval (RFC §8, §13).
const DefaultLabel = "needs-review"

// Settled issues skip the human inbox: they are filed with the same risk:b +
// ready pair as `lead new --ready` (issue #302).
const (
	settledRisk  = "risk:b"
	settledLabel = "ready"
)

// DefaultRules is used when the working directory has no AGENTS.md.
const DefaultRules = "TDD必須。テストなき実装・PRは受け付けない。"

// Draft is one issue the agent proposes (JSON shape it must print).
type Draft struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// AgentRunner runs the spec agent to completion in dir with argv, tees
// its stdout/stderr to logPath, and returns stdout. Tests inject fakes.
type AgentRunner interface {
	Run(ctx context.Context, dir string, argv []string, logPath string) ([]byte, error)
}

// Options tunes one Runner.
type Options struct {
	Agent      string // spec agent (agents.spec); empty = agent.DefaultAgent
	Label      string // default needs-review
	LogDir     string // agent output files; required unless DryRun with a fake
	WorkDir    string // repository the one-liner is about (AGENTS.md source)
	Repository string // informational slug/URL for the prompt; "" = local
	Rules      string // repository rules; "" = read WorkDir/AGENTS.md, else DefaultRules
	DryRun     bool   // print would-be issues, no gh mutation
	FollowUp   int    // 実機 NG → 追い Issue: reference this parent issue
	Redraft    int    // rewrite this issue's body instead of creating
	// Settled files the drafts as ready instead of needs-review and freezes
	// their scenarios (issue #302). The drafts are validated before creation.
	Settled bool
	// AutoReady files the drafts (or redraft) as ready with frozen scenarios
	// when all drafts pass issuecheck.Check, falling back to needs-review
	// without error when any draft is incomplete (issue #307).
	AutoReady bool
	// AutoTriage runs deterministic fail-closed risk assessment per draft:
	// risk:a drafts become ready with frozen scenarios; risk:b drafts stay
	// needs-review with an explanatory comment (issue #359).
	AutoTriage     bool
	ProtectedPaths []string // extra repo-level protected paths for AutoTriage
	HighRiskPaths  []string // extra repo-level high-risk paths for AutoTriage
	// StateDir and RepoSlug locate the scenario store for Settled / AutoReady / AutoTriage.
	StateDir string
	RepoSlug string
	// ProgressInterval is the cadence of the running status line while the
	// agent works (issue #216). 0 = DefaultProgressInterval; <0 disables it.
	ProgressInterval time.Duration
}

// DefaultProgressInterval is how often `say` prints the elapsed /
// last-output status line while the spec agent runs.
const DefaultProgressInterval = 10 * time.Second

func (o Options) progressInterval() time.Duration {
	if o.ProgressInterval == 0 {
		return DefaultProgressInterval
	}
	return o.ProgressInterval
}

func (o Options) withDefaults() (Options, error) {
	o.Agent = agent.Resolve(o.Agent)
	if o.Label == "" {
		o.Label = DefaultLabel
	}
	if o.Repository == "" {
		o.Repository = "local"
	}
	if o.FollowUp < 0 || o.Redraft < 0 {
		return o, errors.New("say: issue numbers must be positive")
	}
	if o.FollowUp > 0 && o.Redraft > 0 {
		return o, errors.New("say: --follow-up and --redraft are mutually exclusive")
	}
	if o.Settled && o.Redraft > 0 {
		return o, errors.New("say: --settled and --redraft are mutually exclusive")
	}
	if o.Settled && o.AutoTriage {
		return o, errors.New("say: --settled and --auto-triage are mutually exclusive")
	}
	if strings.TrimSpace(o.Rules) == "" {
		o.Rules = loadRules(o.WorkDir)
	}
	return o, nil
}

func loadRules(dir string) string {
	if dir == "" {
		return DefaultRules
	}
	b, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return DefaultRules
	}
	return strings.TrimSpace(string(b))
}

// Result is what one Say produced.
type Result struct {
	Drafts      []Draft           // parsed and linted drafts (create mode), or the single redraft
	Created     []ports.IssueRef  // created issues (empty in dry-run / redraft)
	Redrafted   int               // issue edited in redraft mode
	Settled     bool              // true when all drafts/redraft were filed as ready with frozen scenarios
	Assessments []risk.Assessment // per-draft assessments when AutoTriage is enabled
	LogPath     string            // agent output log
}

// Runner wires the ports together.
type Runner struct {
	Gh    ports.GhClient
	Agent AgentRunner
	Opts  Options
	Out   io.Writer // human-readable progress; nil = silent
	// Notify receives a stalled-run notification when the agent watchdog
	// kills the process (issue #215). Nil means silent.
	Notify notify.Notifier
}

// Say turns oneLiner into issues (or a redraft) per Opts.
func (r *Runner) Say(ctx context.Context, oneLiner string) (Result, error) {
	oneLiner = strings.TrimSpace(oneLiner)
	if oneLiner == "" {
		return Result{}, errors.New("say: the one-liner is empty")
	}
	opts, err := r.Opts.withDefaults()
	if err != nil {
		return Result{}, err
	}
	if opts.Redraft > 0 {
		return r.redraft(ctx, opts, oneLiner)
	}
	return r.create(ctx, opts, oneLiner)
}

func (r *Runner) create(ctx context.Context, opts Options, oneLiner string) (Result, error) {
	in := PromptInput{Repository: opts.Repository, OneLiner: oneLiner, Rules: opts.Rules,
		Evidence: r.gatherEvidence(ctx, opts.WorkDir)}
	if opts.FollowUp > 0 {
		parent, err := r.Gh.View(ctx, opts.FollowUp)
		if err != nil {
			return Result{}, fmt.Errorf("say: follow-up #%d: %w", opts.FollowUp, err)
		}
		in.Parent = &parent
	}
	prompt, err := BuildPrompt(in)
	if err != nil {
		return Result{}, err
	}
	out, logPath, err := r.runAgent(ctx, opts, prompt)
	res := Result{LogPath: logPath}
	if err != nil {
		return res, err
	}
	drafts, err := ParseDrafts(out)
	if err != nil {
		return res, outputError(logPath, out, err)
	}
	if err := Validate(drafts); err != nil {
		return res, fmt.Errorf("say: %w", err)
	}
	if opts.FollowUp > 0 {
		for i := range drafts {
			drafts[i].Body = EnsureReference(drafts[i].Body, opts.FollowUp)
		}
	}
	res.Drafts = drafts
	if opts.AutoTriage {
		return r.createWithAutoTriage(ctx, opts, drafts, res)
	}
	settled := opts.Settled
	if !settled && opts.AutoReady {
		allReady := len(drafts) > 0
		for _, d := range drafts {
			if len(issuecheck.Check(d.Body, []string{settledRisk, settledLabel})) > 0 {
				allReady = false
				break
			}
		}
		settled = allReady
	}
	res.Settled = settled
	labels := []string{opts.Label}
	if settled {
		labels = []string{settledRisk, settledLabel}
		// Settled means the human already decided: an incomplete draft is an
		// error, not something to hand to the inbox.
		for i, d := range drafts {
			if missing := issuecheck.Check(d.Body, labels); len(missing) > 0 {
				return res, fmt.Errorf("say: --settled draft %d: %s", i+1, issuecheck.Message(missing))
			}
		}
	}

	if opts.DryRun {
		for i, d := range drafts {
			r.printf("[dry-run] would create issue %d/%d\n  title: %s\n  labels: %s\n---\n%s\n---\n",
				i+1, len(drafts), d.Title, strings.Join(labels, ","), strings.TrimRight(d.Body, "\n"))
		}
		return res, nil
	}

	for _, d := range drafts {
		ref, err := r.Gh.IssueCreate(ctx, d.Title, d.Body, labels)
		if err != nil {
			return res, fmt.Errorf("say: create %q: %w", d.Title, err)
		}
		res.Created = append(res.Created, ref)
		r.printf("created #%d %s  %s\n", ref.Number, ref.URL, d.Title)
		if settled {
			if _, err := scenario.EnsureFromIssue(opts.StateDir, opts.RepoSlug, ref.Number, d.Body); err != nil {
				// Never leave an issue ready without its frozen acceptance test.
				_ = r.Gh.IssueRemoveLabel(ctx, ref.Number, settledLabel)
				_ = r.Gh.IssueAddLabel(ctx, ref.Number, opts.Label)
				return res, fmt.Errorf("say: #%d created but the scenario was not frozen: %w", ref.Number, err)
			}
		}
	}
	// Siblings cross-reference each other in the body (RFC §8: 親子は本文で相互参照).
	if len(res.Created) > 1 {
		for i, d := range drafts {
			body := d.Body + siblingFooter(res.Created, i)
			if err := r.Gh.IssueEdit(ctx, res.Created[i].Number, d.Title, body); err != nil {
				return res, fmt.Errorf("say: cross-reference #%d: %w", res.Created[i].Number, err)
			}
		}
	}
	return res, nil
}

func (r *Runner) createWithAutoTriage(ctx context.Context, opts Options, drafts []Draft, res Result) (Result, error) {
	assessments := make([]risk.Assessment, len(drafts))
	for i, d := range drafts {
		assessments[i] = risk.Assess(risk.Input{
			Title:          d.Title,
			Body:           d.Body,
			ProtectedPaths: opts.ProtectedPaths,
			HighRiskPaths:  opts.HighRiskPaths,
		})
	}
	applyBlockedByCascade(drafts, assessments)
	res.Assessments = assessments

	labelsFor := func(a risk.Assessment) []string {
		if a.AutoStart {
			return []string{risk.RiskLow, settledLabel}
		}
		return []string{risk.RiskHigh, opts.Label}
	}

	if opts.DryRun {
		allAuto := len(assessments) > 0
		for i, d := range drafts {
			a := assessments[i]
			labels := labelsFor(a)
			verdict := "risk:a -> auto-start (ready)"
			if !a.AutoStart {
				allAuto = false
				verdict = "risk:b -> needs-review"
				if len(a.Reasons) > 0 {
					verdict += " (" + strings.Join(a.Reasons, "; ") + ")"
				}
			}
			r.printf("[dry-run] would create issue %d/%d\n  title: %s\n  labels: %s\n  triage: %s\n---\n%s\n---\n",
				i+1, len(drafts), d.Title, strings.Join(labels, ","), verdict, strings.TrimRight(d.Body, "\n"))
		}
		res.Settled = allAuto
		return res, nil
	}

	allAuto := len(assessments) > 0
	for i, d := range drafts {
		a := assessments[i]
		labels := labelsFor(a)
		ref, err := r.Gh.IssueCreate(ctx, d.Title, d.Body, labels)
		if err != nil {
			return res, fmt.Errorf("say: create %q: %w", d.Title, err)
		}
		res.Created = append(res.Created, ref)
		r.printf("created #%d %s  %s\n", ref.Number, ref.URL, d.Title)
		if a.AutoStart {
			if _, err := scenario.EnsureFromIssue(opts.StateDir, opts.RepoSlug, ref.Number, d.Body); err != nil {
				// Never leave an issue ready without its frozen acceptance test.
				_ = r.Gh.IssueRemoveLabel(ctx, ref.Number, settledLabel)
				_ = r.Gh.IssueRemoveLabel(ctx, ref.Number, risk.RiskLow)
				_ = r.Gh.IssueAddLabel(ctx, ref.Number, risk.RiskHigh)
				_ = r.Gh.IssueAddLabel(ctx, ref.Number, opts.Label)
				allAuto = false
				return res, fmt.Errorf("say: #%d created but the scenario was not frozen: %w", ref.Number, err)
			}
		} else {
			allAuto = false
			if err := r.Gh.IssueComment(ctx, ref.Number, risk.FormatComment(a)); err != nil {
				return res, fmt.Errorf("say: #%d risk comment: %w", ref.Number, err)
			}
		}
	}
	res.Settled = allAuto
	if len(res.Created) > 1 {
		for i, d := range drafts {
			body := d.Body + siblingFooter(res.Created, i)
			if err := r.Gh.IssueEdit(ctx, res.Created[i].Number, d.Title, body); err != nil {
				return res, fmt.Errorf("say: cross-reference #%d: %w", res.Created[i].Number, err)
			}
		}
	}
	return res, nil
}

// applyBlockedByCascade downgrades drafts that declare a blocked-by / depends-on
// dependency on any sibling draft classified as risk:b (propagated transitively).
func applyBlockedByCascade(drafts []Draft, assessments []risk.Assessment) {
	if len(drafts) < 2 {
		return
	}
	changed := true
	for changed {
		changed = false
		for i, d := range drafts {
			if !assessments[i].AutoStart {
				continue
			}
			for _, line := range strings.Split(strings.ReplaceAll(d.Body, "\r\n", "\n"), "\n") {
				lower := strings.ToLower(strings.TrimSpace(line))
				if !strings.Contains(lower, "blocked-by") && !strings.Contains(lower, "blocked by") &&
					!strings.Contains(lower, "depends on") && !strings.Contains(lower, "依存") {
					continue
				}
				for j, other := range drafts {
					if i == j || assessments[j].AutoStart {
						continue
					}
					titleMatch := strings.TrimSpace(other.Title) != "" && strings.Contains(lower, strings.ToLower(strings.TrimSpace(other.Title)))
					idxMatch := strings.Contains(lower, fmt.Sprintf("draft %d", j+1)) ||
						strings.Contains(lower, fmt.Sprintf("draft-%d", j+1)) ||
						containsRef(line, fmt.Sprintf("#%d", j+1))
					if titleMatch || idxMatch {
						assessments[i] = risk.Assessment{
							Risk:         risk.RiskHigh,
							AutoStart:    false,
							Reasons:      []string{fmt.Sprintf("依存するドラフト「%s」が要レビュー (risk:b) のため自動着手を保留", other.Title)},
							MatchedPaths: assessments[i].MatchedPaths,
						}
						changed = true
						break
					}
				}
				if changed {
					break
				}
			}
		}
	}
}

// gatherEvidence reads the repository snapshot the prompt shows (issue #279).
// git/gh failures are not fatal: the prompt still works, just with less
// context, and the one-liner's issue must not fail because a listing failed.
func (r *Runner) gatherEvidence(ctx context.Context, workDir string) Evidence {
	var ev Evidence
	if workDir != "" {
		if out, err := exec.CommandContext(ctx, "git", "-C", workDir, "ls-files").Output(); err == nil {
			for _, f := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if f == "" {
					continue
				}
				if len(ev.Files) == evidenceFiles {
					break
				}
				ev.Files = append(ev.Files, f)
			}
		}
	}
	if r.Gh != nil {
		if merged, err := r.Gh.ListMergedSince(ctx, time.Now().AddDate(0, 0, -30)); err == nil {
			for _, m := range merged {
				if len(ev.Merged) == evidenceLimit {
					break
				}
				ev.Merged = append(ev.Merged, fmt.Sprintf("#%d %s", m.Number, m.Title))
			}
		}
		if open, err := r.Gh.ListOpen(ctx); err == nil {
			for _, o := range open {
				if len(ev.Open) == evidenceLimit {
					break
				}
				ev.Open = append(ev.Open, fmt.Sprintf("#%d %s", o.Number, o.Title))
			}
		}
	}
	return ev
}

func siblingFooter(refs []ports.IssueRef, self int) string {
	var b strings.Builder
	b.WriteString("\n\n## 関連 Issue（lead say で同時起票）\n")
	for j, ref := range refs {
		if j == self {
			continue
		}
		fmt.Fprintf(&b, "- #%d\n", ref.Number)
	}
	return b.String()
}

func (r *Runner) redraft(ctx context.Context, opts Options, oneLiner string) (Result, error) {
	n := opts.Redraft
	iss, err := r.Gh.View(ctx, n)
	if err != nil {
		return Result{}, fmt.Errorf("say: redraft #%d: %w", n, err)
	}
	comments, err := r.Gh.IssueComments(ctx, n)
	if err != nil {
		return Result{}, fmt.Errorf("say: redraft #%d comments: %w", n, err)
	}
	prompt, err := BuildPrompt(PromptInput{
		Repository: opts.Repository, OneLiner: oneLiner, Rules: opts.Rules,
		Evidence: r.gatherEvidence(ctx, opts.WorkDir),
		Redraft:  &RedraftInput{Issue: iss, Comments: comments},
	})
	if err != nil {
		return Result{}, err
	}
	out, logPath, err := r.runAgent(ctx, opts, prompt)
	res := Result{LogPath: logPath}
	if err != nil {
		return res, err
	}
	d, err := ParseDraft(out)
	if err != nil {
		return res, outputError(logPath, out, err)
	}
	if err := Validate([]Draft{d}); err != nil {
		return res, fmt.Errorf("say: %w", err)
	}
	res.Drafts = []Draft{d}
	summary := ChangeSummary(oneLiner, iss, d)

	if opts.AutoTriage {
		a := risk.Assess(risk.Input{
			Title:                   d.Title,
			Body:                    d.Body,
			Labels:                  iss.Labels,
			ProtectedPaths:          opts.ProtectedPaths,
			HighRiskPaths:           opts.HighRiskPaths,
			IgnoreExistingRiskLabel: true,
		})
		res.Assessments = []risk.Assessment{a}
		if opts.DryRun {
			verdict := "risk:a -> auto-start (ready)"
			if !a.AutoStart {
				verdict = "risk:b -> needs-review"
				if len(a.Reasons) > 0 {
					verdict += " (" + strings.Join(a.Reasons, "; ") + ")"
				}
			}
			r.printf("[dry-run] would edit #%d\n  title: %s\n  triage: %s\n---\n%s\n---\n[dry-run] would comment:\n%s\n", n, d.Title, verdict, strings.TrimRight(d.Body, "\n"), summary)
			res.Settled = a.AutoStart
			return res, nil
		}
		if err := r.Gh.IssueEdit(ctx, n, d.Title, d.Body); err != nil {
			return res, fmt.Errorf("say: redraft #%d: edit: %w", n, err)
		}
		if a.AutoStart {
			if _, err := scenario.EnsureFromIssue(opts.StateDir, opts.RepoSlug, n, d.Body); err != nil {
				a = risk.Assessment{
					Risk:      risk.RiskHigh,
					AutoStart: false,
					Reasons:   []string{"シナリオ凍結に失敗しました: " + err.Error()},
				}
				res.Assessments = []risk.Assessment{a}
			} else {
				_ = r.Gh.IssueAddLabel(ctx, n, risk.RiskLow)
				_ = r.Gh.IssueAddLabel(ctx, n, settledLabel)
				_ = r.Gh.IssueRemoveLabel(ctx, n, opts.Label)
				_ = r.Gh.IssueRemoveLabel(ctx, n, risk.RiskHigh)
				res.Settled = true
			}
		}
		if !res.Settled {
			if err := r.Gh.IssueAddLabel(ctx, n, risk.RiskHigh); err != nil {
				return res, fmt.Errorf("say: redraft #%d: label %s: %w", n, risk.RiskHigh, err)
			}
			if err := r.Gh.IssueAddLabel(ctx, n, opts.Label); err != nil {
				return res, fmt.Errorf("say: redraft #%d: label %s: %w", n, opts.Label, err)
			}
			_ = r.Gh.IssueRemoveLabel(ctx, n, settledLabel)
			_ = r.Gh.IssueRemoveLabel(ctx, n, risk.RiskLow)
			summary += "\n\n" + risk.FormatComment(a)
		}
		if err := r.Gh.IssueComment(ctx, n, summary); err != nil {
			return res, fmt.Errorf("say: redraft #%d: comment: %w", n, err)
		}
		res.Redrafted = n
		r.printf("redrafted #%d  %s\n", n, d.Title)
		return res, nil
	}

	if opts.DryRun {
		r.printf("[dry-run] would edit #%d\n  title: %s\n---\n%s\n---\n[dry-run] would comment:\n%s\n", n, d.Title, strings.TrimRight(d.Body, "\n"), summary)
		return res, nil
	}
	if err := r.Gh.IssueEdit(ctx, n, d.Title, d.Body); err != nil {
		return res, fmt.Errorf("say: redraft #%d: edit: %w", n, err)
	}
	if opts.AutoReady && len(issuecheck.Check(d.Body, []string{settledRisk, settledLabel})) == 0 {
		if _, err := scenario.EnsureFromIssue(opts.StateDir, opts.RepoSlug, n, d.Body); err == nil {
			_ = r.Gh.IssueAddLabel(ctx, n, settledRisk)
			_ = r.Gh.IssueAddLabel(ctx, n, settledLabel)
			_ = r.Gh.IssueRemoveLabel(ctx, n, opts.Label)
			res.Settled = true
		}
	}
	if !res.Settled {
		if err := r.Gh.IssueAddLabel(ctx, n, opts.Label); err != nil {
			return res, fmt.Errorf("say: redraft #%d: label %s: %w", n, opts.Label, err)
		}
	}
	if err := r.Gh.IssueComment(ctx, n, summary); err != nil {
		return res, fmt.Errorf("say: redraft #%d: comment: %w", n, err)
	}
	res.Redrafted = n
	r.printf("redrafted #%d  %s\n", n, d.Title)
	return res, nil
}

func (r *Runner) runAgent(ctx context.Context, opts Options, prompt string) ([]byte, string, error) {
	argv, err := agent.ReadOnlyArgv(opts.Agent, prompt)
	if err != nil {
		return nil, "", fmt.Errorf("say: %w", err)
	}
	logPath := filepath.Join(opts.LogDir, "say-"+time.Now().UTC().Format("20060102T150405Z")+".log")
	stop := r.startProgress(logPath, opts.progressInterval())
	out, err := r.Agent.Run(ctx, opts.WorkDir, argv, logPath)
	stop()
	if err != nil {
		var stalled *watchdog.StalledError
		if errors.As(err, &stalled) && r.Notify != nil {
			_ = r.Notify.Notify("lead say: agent stalled", fmt.Sprintf("%s (log: %s)", stalled.Reason, logPath))
		}
		return nil, logPath, fmt.Errorf("say: agent %s failed (log: %s): %w", opts.Agent, logPath, err)
	}
	return out, logPath, nil
}

// startProgress reports, once per interval, how long the spec agent has
// been running and how long since its last output (issue #216; the
// watchdog's last-activity definition: log mtime, else launch time). On a
// terminal it rewrites one status line; on a pipe it appends one line per
// tick. The returned stopper waits for the reporter goroutine to exit.
func (r *Runner) startProgress(logPath string, interval time.Duration) func() {
	if r.Out == nil || interval <= 0 {
		return func() {}
	}
	tty := false
	if f, ok := r.Out.(*os.File); ok {
		tty = term.IsTerminal(int(f.Fd()))
	}
	started := time.Now()
	stop, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		wrote := false
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				if tty && wrote {
					fmt.Fprintf(r.Out, "\r%s\r", strings.Repeat(" ", 79))
				}
				return
			case now := <-t.C:
				last := state.LastActivity(logPath, started)
				idle := now.Sub(last)
				if idle < 0 {
					idle = 0
				}
				line := fmt.Sprintf("say: running %s, last output %s ago",
					now.Sub(started).Round(time.Second), idle.Round(time.Second))
				if tty {
					fmt.Fprintf(r.Out, "\r%-79s", line)
				} else {
					fmt.Fprintln(r.Out, line)
				}
				wrote = true
			}
		}
	}()
	return func() { close(stop); <-finished }
}

// outputError wraps a parse failure; empty output suggests the agent died
// before printing (issue #204), which since issue #215 means the stall
// watchdog — tunable via stall_timeout in inbox-config.json.
func outputError(logPath string, out []byte, err error) error {
	if len(bytes.TrimSpace(out)) == 0 {
		return fmt.Errorf("say: agent printed nothing (see %s) — the stall watchdog may have killed it; tune stall_timeout in inbox-config.json: %w", logPath, err)
	}
	return fmt.Errorf("say: agent output (see %s): %w", logPath, err)
}

func (r *Runner) printf(format string, args ...any) {
	if r.Out != nil {
		fmt.Fprintf(r.Out, format, args...)
	}
}

// ChangeSummary is the comment posted after a redraft: what the one-liner
// was and how title/body changed (line-level, order-insensitive).
func ChangeSummary(oneLiner string, before ports.Issue, after Draft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "lead say --redraft: 一言「%s」を反映して本文を再起案しました。\n\n", oneLiner)
	if before.Title == after.Title {
		b.WriteString("- タイトル: 変更なし\n")
	} else {
		fmt.Fprintf(&b, "- タイトル: `%s` → `%s`\n", before.Title, after.Title)
	}
	added, removed := lineDelta(before.Body, after.Body)
	fmt.Fprintf(&b, "- 本文: +%d 行 / -%d 行\n", len(added), len(removed))
	if len(added)+len(removed) > 0 {
		b.WriteString("\n<details><summary>差分（行単位）</summary>\n\n```diff\n")
		for _, l := range removed {
			b.WriteString("- " + l + "\n")
		}
		for _, l := range added {
			b.WriteString("+ " + l + "\n")
		}
		b.WriteString("```\n</details>\n")
	}
	return b.String()
}

func lineDelta(before, after string) (added, removed []string) {
	set := func(s string) map[string]int {
		m := map[string]int{}
		for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
			if t := strings.TrimSpace(l); t != "" {
				m[t]++
			}
		}
		return m
	}
	bm, am := set(before), set(after)
	for _, l := range strings.Split(strings.ReplaceAll(after, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(l); t != "" && bm[t] == 0 {
			added = append(added, t)
			bm[t] = -1 // report each distinct line once
		}
	}
	for _, l := range strings.Split(strings.ReplaceAll(before, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(l); t != "" && am[t] == 0 {
			removed = append(removed, t)
			am[t] = -1
		}
	}
	return added, removed
}

// EnsureReference guarantees body mentions #n (follow-up issues must
// point at the issue whose 実機 NG spawned them).
func EnsureReference(body string, n int) string {
	ref := fmt.Sprintf("#%d", n)
	if containsRef(body, ref) {
		return body
	}
	return strings.TrimRight(body, "\n") + fmt.Sprintf("\n\n元 Issue: %s\n", ref)
}

// containsRef finds #n not immediately followed by another digit (#12 must
// not satisfy #1).
func containsRef(body, ref string) bool {
	for i := 0; ; {
		j := strings.Index(body[i:], ref)
		if j < 0 {
			return false
		}
		end := i + j + len(ref)
		if end >= len(body) || body[end] < '0' || body[end] > '9' {
			return true
		}
		i = end
	}
}

// Validate applies prompter.LintTitle to every draft and requires a body.
func Validate(drafts []Draft) error {
	if len(drafts) == 0 {
		return errors.New("agent proposed no issues")
	}
	var problems []string
	for i, d := range drafts {
		for _, p := range prompter.LintTitle(d.Title) {
			problems = append(problems, fmt.Sprintf("draft %d: %s", i+1, p))
		}
		if strings.TrimSpace(d.Body) == "" {
			problems = append(problems, fmt.Sprintf("draft %d: body is empty", i+1))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("title lint failed:\n  %s", strings.Join(problems, "\n  "))
	}
	return nil
}

// ParseDrafts extracts the JSON array of drafts from agent output. It
// tolerates JSONL agent streams, ``` fences, and leading/trailing prose;
// a single object is accepted as a one-element array.
func ParseDrafts(raw []byte) ([]Draft, error) {
	extracted := []byte(logtail.ExtractAssistantText(string(raw)))
	payload, err := extractJSON(extracted)
	if err != nil {
		return nil, err
	}
	if payload[0] == '{' {
		var d Draft
		if err := json.Unmarshal(payload, &d); err != nil {
			return nil, fmt.Errorf("invalid JSON object: %w", err)
		}
		return []Draft{d}, nil
	}
	var drafts []Draft
	if err := json.Unmarshal(payload, &drafts); err != nil {
		return nil, fmt.Errorf("invalid JSON array: %w", err)
	}
	return drafts, nil
}

// ParseDraft extracts a single {"title","body"} object (redraft mode). A
// one-element array is accepted too.
func ParseDraft(raw []byte) (Draft, error) {
	drafts, err := ParseDrafts(raw)
	if err != nil {
		return Draft{}, err
	}
	if len(drafts) != 1 {
		return Draft{}, fmt.Errorf("expected exactly one draft, got %d", len(drafts))
	}
	return drafts[0], nil
}

// extractJSON returns the outermost JSON array/object in raw: fences are
// stripped, then the text from the first '[' or '{' to the matching last
// ']' or '}' is taken.
func extractJSON(raw []byte) ([]byte, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return nil, errors.New("agent printed nothing")
	}
	// Prefer a fenced block when present.
	if i := strings.Index(s, "```"); i >= 0 {
		rest := s[i+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:] // drop the info string (json, etc.)
			if j := strings.Index(rest, "```"); j >= 0 {
				s = rest[:j]
			}
		}
	}
	start := -1
	var closer byte
	for i := 0; i < len(s); i++ {
		if s[i] == '[' {
			start, closer = i, ']'
			break
		}
		if s[i] == '{' {
			start, closer = i, '}'
			break
		}
	}
	if start < 0 {
		return nil, errors.New("no JSON array or object in agent output")
	}
	end := strings.LastIndexByte(s, closer)
	if end < start {
		return nil, errors.New("unterminated JSON in agent output")
	}
	payload := bytes.TrimSpace([]byte(s[start : end+1]))
	if !json.Valid(payload) {
		return nil, errors.New("agent output is not valid JSON")
	}
	return payload, nil
}

// PromptInput feeds BuildPrompt. Exactly one of Parent/Redraft may be set.
type PromptInput struct {
	Repository string
	OneLiner   string
	Rules      string
	Evidence   Evidence      // repository context the agent must read before writing (issue #279)
	Parent     *ports.Issue  // follow-up: the issue whose 実機 NG this addresses
	Redraft    *RedraftInput // redraft: rewrite this issue instead of creating
}

// Evidence is the repository snapshot the spec prompt carries so the agent
// grounds file names in reality instead of guessing (issue #279). Lines are
// already formatted ("#264 title") for direct display.
type Evidence struct {
	Files  []string // `git ls-files` head
	Merged []string // recently closed issues (merge proxies)
	Open   []string // open issues
}

// Evidence sizes: enough context to orient, small enough for a prompt.
const (
	evidenceFiles = 60
	evidenceLimit = 10
)

// RedraftInput is the issue being re-proposed plus its discussion.
type RedraftInput struct {
	Issue    ports.Issue
	Comments []ports.Comment
}

// bodyFormat mirrors the issue schema (RFC #279: Goal / Non-goals /
// シナリオ included).
const bodyFormat = `## Mode
implement | research | docs のいずれか

## Goal
このIssueで完了させること（1〜3文）

## Scope
変更対象と対象外

## Non-goals
このIssueでやらないこと

## Acceptance criteria
- 実行結果・生成物・終了状態で検証できる条件（チェックリスト）

## シナリオ
1. <!-- 実行するコマンド → 期待する出力・終了コード -->（実装後に使い捨てテストで検証する）

## TDD first step
最初に追加してRedを確認するテスト。該当しない場合は理由

## Open questions
判断が必要な点。なければ none`

const promptTemplate = `あなたはGitHub Issueの起票担当（仕様AI）です。人間の一言を、コーディングエージェントがTDDで1セッション（PR 1本）で完了できる粒度のIssueに変換します。

## リポジトリ
{{.Repository}}

## 人間の一言
{{.OneLiner}}
{{if .Parent}}
## 元 Issue（実機確認で NG になった Issue。追い Issue を起票する）
- Number: #{{.Parent.Number}}
- Title: {{.Parent.Title}}
- Body:
{{.Parent.Body}}
{{end}}{{if .Redraft}}
## 再起案する Issue（本文を書き直す。新規作成はしない）
- Number: #{{.Redraft.Issue.Number}}
- Title: {{.Redraft.Issue.Title}}
- Body:
{{.Redraft.Issue.Body}}
{{if .Redraft.Comments}}
### これまでのコメント
{{range .Redraft.Comments}}- {{.Author}} ({{.CreatedAt}}):
{{.Body}}
{{end}}{{end}}{{end}}
## リポジトリ規約（AGENTS.md）
{{.Rules}}
{{if or .Evidence.Files .Evidence.Merged .Evidence.Open}}
## リポジトリの現状（起票前に必ず読むこと）
{{if .Evidence.Files}}- ファイル一覧: {{range $i, $f := .Evidence.Files}}{{if $i}}, {{end}}{{$f}}{{end}}
{{end}}{{if .Evidence.Merged}}- 直近のクローズ Issue: {{range $i, $m := .Evidence.Merged}}{{if $i}}, {{end}}{{$m}}{{end}}
{{end}}{{if .Evidence.Open}}- open の Issue: {{range $i, $o := .Evidence.Open}}{{if $i}}, {{end}}{{$o}}{{end}}
{{end}}{{end}}
## 制約
1. 各Issueは、目的・対象範囲・受入条件・検証方法が1つのまとまりになっていること。1セッションで終わらない場合は複数Issueに分け、本文で相互に参照すること。
2. 受入条件は実行結果、生成物、終了状態など検証可能な形で書くこと。
3. 実装Issueでは、最初に追加する失敗テスト（Red）を明記すること。
4. 一言にない要件を勝手に追加しないこと。不明点は Open questions に分離すること。
5. タイトルは256文字以内・1行・文末ピリオドなし。要点（何を）・対象（どこに）・意図（なぜ）が読めること。動詞始まりの接頭辞（例: feat(cli):, fix(dispatch):, docs:）を推奨。
6. 本文に書くファイル名・関数名は推測せず、リポジトリで読んで確認したものだけを書くこと。読んでいないものは Open questions に分離すること。
{{if .Parent}}7. 本文に元 Issue「#{{.Parent.Number}}」への参照と、実機で何がNGだったかに加え、なぜその問題が起きたかを設計・実装・確認（なぜ既存テストが見逃したか）の3レイヤーで分析し、同種の問題が再発しない不変条件を受入条件とシナリオに組み込むこと。
{{end}}{{if .Redraft}}7. 一言で指示された点だけを反映し、他の内容は保つこと。タイトルは必要なときだけ変えること。
{{end}}
## 本文の形式（Markdown）
` + bodyFormat + `

## 出力形式
{{if .Redraft}}JSON オブジェクト 1 つだけを出力してください。前後に説明文やコードフェンスを付けないこと。
{"title": "<タイトル>", "body": "<Markdown 本文>"}
{{else}}JSON 配列だけを出力してください。前後に説明文やコードフェンスを付けないこと。Issue が1件でも配列にすること。
[{"title": "<タイトル>", "body": "<Markdown 本文>"}]
{{end}}`

// BuildPrompt renders the spec-agent prompt. Repository and OneLiner are
// required; Rules defaults to DefaultRules.
func BuildPrompt(in PromptInput) (string, error) {
	if strings.TrimSpace(in.OneLiner) == "" {
		return "", errors.New("say: the one-liner is empty")
	}
	if in.Parent != nil && in.Redraft != nil {
		return "", errors.New("say: follow-up and redraft are mutually exclusive")
	}
	if strings.TrimSpace(in.Repository) == "" {
		in.Repository = "local"
	}
	if strings.TrimSpace(in.Rules) == "" {
		in.Rules = DefaultRules
	}
	tpl, err := template.New("say").Parse(promptTemplate)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	if err := tpl.Execute(&sb, in); err != nil {
		return "", err
	}
	return sb.String(), nil
}

// ExecRunner runs the agent binary as a child process: stdout is captured
// and, together with stderr, appended to logPath; stdin is /dev/null so a
// prompt for input fails fast instead of hanging.
//
// The child runs in its own process group under a stall watchdog
// (issue #215): while the log keeps growing the agent runs unbounded; once
// output stops for StallTimeout the whole group is SIGKILLed and Run
// returns *watchdog.StalledError. MaxRuntime additionally caps the wall
// clock when set.
type ExecRunner struct {
	LookPath func(name string) (string, error)
	// StallTimeout kills the agent after this much log silence.
	// Zero = watchdog.DefaultStallTimeout; negative disables the check.
	StallTimeout time.Duration
	// MaxRuntime caps the whole run. Zero disables the wall-clock check.
	MaxRuntime time.Duration
	// Fallbacks lists fallback agent names to try sequentially when the
	// running agent fails with a quota, rate-limit, or auth error (issue #337, #346).
	Fallbacks []string
	// ReadOnly enforces agent.ReadOnlyArgv for both the primary command and
	// any fallback agents (used by read-only workflows such as `say` and `review`).
	ReadOnly bool
}

var _ AgentRunner = (*ExecRunner)(nil)

// Run implements AgentRunner.
func (e *ExecRunner) Run(ctx context.Context, dir string, argv []string, logPath string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("spec: empty argv")
	}
	fallbacks := e.uniqueFallbacks(argv[0])
	prompt := ""
	if len(argv) > 1 {
		prompt = argv[len(argv)-1]
	}

	curArgv := argv
	if e.ReadOnly {
		roArgv, rerr := agent.ReadOnlyArgv(argv[0], prompt)
		if rerr != nil {
			return nil, rerr
		}
		curArgv = roArgv
	}
	for idx := 0; ; idx++ {
		startOffset := logSize(logPath)
		out, err := e.runOnce(ctx, dir, curArgv, logPath)
		if err == nil || ctx.Err() != nil || idx >= len(fallbacks) || ports.IsBinaryNotFound(err) {
			return out, err
		}
		excerpt := string(out) + "\n" + readLogSince(logPath, startOffset, 16<<10)
		if !agent.IsFailoverError(err.Error() + "\n" + excerpt) {
			return out, err
		}
		var nextArgv []string
		var herr error
		if e.ReadOnly {
			nextArgv, herr = agent.ReadOnlyArgv(fallbacks[idx], prompt)
		} else {
			nextArgv, herr = agent.HeadlessArgv(fallbacks[idx], prompt)
		}
		if herr != nil {
			return out, herr
		}
		curArgv = nextArgv
	}
}

func (e *ExecRunner) uniqueFallbacks(primary string) []string {
	if len(e.Fallbacks) == 0 {
		return nil
	}
	seen := map[string]bool{agent.Resolve(primary): true}
	var out []string
	for _, fb := range e.Fallbacks {
		r := agent.Resolve(fb)
		if r != "" && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

func (e *ExecRunner) runOnce(ctx context.Context, dir string, argv []string, logPath string) ([]byte, error) {
	lookPath := e.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if _, err := lookPath(argv[0]); err != nil {
		return nil, &ports.BinaryNotFoundError{Binary: argv[0]}
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, fmt.Errorf("spec: log dir: %w", err)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("spec: open log: %w", err)
	}
	defer f.Close()
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Stdin = nil // /dev/null
	cmd.Stdout = io.MultiWriter(&stdout, f)
	cmd.Stderr = f
	// Own process group so the watchdog can SIGKILL the whole tree.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spec: start %s: %w", argv[0], err)
	}
	stop := make(chan struct{})
	killReason := e.watch(cmd.Process.Pid, logPath, stop)
	err = cmd.Wait()
	close(stop)
	if reason := <-killReason; reason != nil {
		return stdout.Bytes(), &watchdog.StalledError{Reason: reason}
	}
	if err != nil {
		return stdout.Bytes(), fmt.Errorf("spec: %s: %w", argv[0], err)
	}
	return stdout.Bytes(), nil
}

func logSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

func readLogSince(path string, offset, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= offset {
		return ""
	}
	start := offset
	if st.Size()-start > maxBytes {
		start = st.Size() - maxBytes
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return string(data)
}

// watch polls the agent's log mtime until stop is closed (i.e. cmd.Wait
// returned), killing the process group on stall or wall-clock overrun.
// The returned channel yields the kill reason (nil when the agent ended
// on its own); it always receives exactly one value.
func (e *ExecRunner) watch(pid int, logPath string, stop <-chan struct{}) <-chan error {
	out := make(chan error, 1)
	stall := e.StallTimeout
	if stall == 0 {
		stall = watchdog.DefaultStallTimeout
	}
	if stall <= 0 && e.MaxRuntime <= 0 {
		out <- nil
		return out
	}
	started := time.Now()
	go func() {
		ticker := time.NewTicker(watchdog.PollInterval(stall, e.MaxRuntime))
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				out <- nil
				return
			case now := <-ticker.C:
				if reason := watchdog.StuckReason(logPath, started, now, stall, e.MaxRuntime); reason != nil {
					_ = watchdog.KillProcessGroup(pid)
					out <- reason
					return
				}
			}
		}
	}()
	return out
}
