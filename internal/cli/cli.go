// Package cli defines lead's cobra command tree and subcommand wiring.
//
// Framework decision: cobra (see docs/rfc-26-distribution.md §6.3, §10 item 1).
// Rationale: `lead completion <bash|zsh|fish|powershell>` generation comes for
// free, the help体系 is uniform, and subcommands (including `server`/`api`)
// nest naturally. The cost is two small deps (cobra, pflag).
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/kuwa72/lead-cli/internal/adapters/agent"
	"github.com/kuwa72/lead-cli/internal/adapters/ghcli"
	"github.com/kuwa72/lead-cli/internal/adapters/git"
	"github.com/kuwa72/lead-cli/internal/bootstrap"
	"github.com/kuwa72/lead-cli/internal/dispatch"
	"github.com/kuwa72/lead-cli/internal/doctor"
	"github.com/kuwa72/lead-cli/internal/finish"
	"github.com/kuwa72/lead-cli/internal/inbox"
	"github.com/kuwa72/lead-cli/internal/issuecheck"
	"github.com/kuwa72/lead-cli/internal/landing"
	"github.com/kuwa72/lead-cli/internal/ledger"
	"github.com/kuwa72/lead-cli/internal/logtail"
	"github.com/kuwa72/lead-cli/internal/notify"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/projinit"
	"github.com/kuwa72/lead-cli/internal/prompter"
	"github.com/kuwa72/lead-cli/internal/repoconfig"
	"github.com/kuwa72/lead-cli/internal/review"
	"github.com/kuwa72/lead-cli/internal/risk"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/server"
	"github.com/kuwa72/lead-cli/internal/setup"
	"github.com/kuwa72/lead-cli/internal/spec"
	"github.com/kuwa72/lead-cli/internal/state"
	"github.com/kuwa72/lead-cli/internal/tui"
	"github.com/kuwa72/lead-cli/internal/update"
	"github.com/kuwa72/lead-cli/internal/watchdog"
	"github.com/kuwa72/lead-cli/internal/workflow"
)

// VersionInfo carries ldflags-injected build metadata from cmd/lead.
type VersionInfo struct {
	Version string
	Commit  string
	Date    string
}

func (v VersionInfo) String() string {
	return fmt.Sprintf("lead version %s (commit: %s, built: %s)", v.Version, v.Commit, v.Date)
}

// GitRunner abstracts the git operations `work`/`clean` need.
// *git.Runner implements it; tests substitute fakes or temp repos.
// (Alias of workflow.GitRunner so CLI and server share one contract.)
type GitRunner = workflow.GitRunner

// Deps injects external dependencies. Zero Deps means production defaults
// (real gh CLI, real git, resolved state file, process working directory,
// user home, stdin, and the running binary path).
type Deps struct {
	Gh         ports.GhClient
	Git        GitRunner
	StateFile  string
	WorkDir    string
	Home       string
	Stdin      io.Reader
	ExePath    string
	LookPath   func(string) (string, error)
	BrewPrefix func() (string, error)
	// Selector picks issues when `run` has no number.
	// Nil means the embedded go-fzf picker (or LEAD_TEST_SELECTION below).
	Selector tui.Selector
	// Launcher starts headless agents for `dispatch`. Nil means real processes.
	Launcher dispatch.Launcher
	// SpecAgent runs the headless spec agent for `say`. Nil means real processes.
	SpecAgent spec.AgentRunner
}

func (d Deps) specAgent(stallTimeout, maxRuntime time.Duration, fallbacks ...string) spec.AgentRunner {
	return d.specAgentWithReadOnly(false, stallTimeout, maxRuntime, fallbacks...)
}

func (d Deps) readOnlySpecAgent(stallTimeout, maxRuntime time.Duration, fallbacks ...string) spec.AgentRunner {
	return d.specAgentWithReadOnly(true, stallTimeout, maxRuntime, fallbacks...)
}

func (d Deps) specAgentWithReadOnly(readOnly bool, stallTimeout, maxRuntime time.Duration, fallbacks ...string) spec.AgentRunner {
	if d.SpecAgent != nil {
		return d.SpecAgent
	}
	return &spec.ExecRunner{
		LookPath:     d.LookPath,
		StallTimeout: stallTimeout,
		MaxRuntime:   maxRuntime,
		Fallbacks:    fallbacks,
		ReadOnly:     readOnly,
	}
}

// headlessConfig loads the shared inbox-config.json next to the state file
// (issue #215): stall_timeout / max_runtime apply to every headless launch
// path (`say`, `dispatch`, inbox).
func (d Deps) headlessConfig() (inbox.Config, error) {
	return inbox.LoadConfig(filepath.Join(filepath.Dir(d.stateFile()), "inbox-config.json"))
}

func (d Deps) launcher() dispatch.Launcher {
	if d.Launcher != nil {
		return d.Launcher
	}
	return &dispatch.ExecLauncher{LookPath: d.LookPath}
}

func (d Deps) gh() ports.GhClient {
	if d.Gh != nil {
		return d.Gh
	}
	return ghcli.New()
}

func (d Deps) gitRunner() GitRunner {
	if d.Git != nil {
		return d.Git
	}
	return git.New()
}

func (d Deps) stateFile() string {
	if d.StateFile != "" {
		return d.StateFile
	}
	return state.ResolvePath()
}

// inboxConfigPath locates the persisted inbox settings beside the state file.
func (d Deps) inboxConfigPath() string {
	return filepath.Join(filepath.Dir(d.stateFile()), "inbox-config.json")
}

// loadInboxConfig reads the inbox settings written by the settings view
// (issue #214). Missing or corrupt files are not errors: a zero Config is
// returned so every caller falls back to built-in defaults.
func (d Deps) loadInboxConfig() inbox.Config {
	var cfg inbox.Config
	if data, err := os.ReadFile(d.inboxConfigPath()); err == nil {
		_ = json.Unmarshal(data, &cfg)
	}
	return cfg
}

// configuredAgent is the inbox settings' active coding agent ("" = unset).
// Subcommands layer it between an explicit --agent / $LEAD_SPEC_AGENT and
// agent.Resolve's agy fallback.
func (d Deps) configuredAgent() string {
	return d.loadInboxConfig().Agent
}

// configuredSpecAgent is the spec AI's agent: agents.spec, else the shared
// agent (docs/rfc-inbox-ux.md §13, issue #231).
func (d Deps) configuredSpecAgent() string {
	return d.loadInboxConfig().SpecAgent()
}

// configuredImplAgent is the implementation AI's agent: agents.impl, else
// the shared agent.
func (d Deps) configuredImplAgent() string {
	return d.loadInboxConfig().ImplAgent()
}

func (d Deps) loadRepoConfig(dir string) (repoconfig.Config, bool, error) {
	if dir == "" {
		var err error
		dir, err = d.workDir()
		if err != nil {
			return repoconfig.Config{}, false, nil
		}
	}
	base := ""
	if resolver, ok := d.gitRunner().(interface{ ResolveDefaultBase(string) string }); ok {
		base = resolver.ResolveDefaultBase(dir)
	}
	return repoconfig.LoadFromBase(dir, base)
}

func (d Deps) workDir() (string, error) {
	if d.WorkDir != "" {
		return d.WorkDir, nil
	}
	return os.Getwd()
}

// repoSlug is "owner/repo" of the working directory's origin, or "" when
// not inside a git repository with a GitHub remote (doctor #67 checks).
func (d Deps) repoSlug() string {
	cwd, err := d.workDir()
	if err != nil {
		return ""
	}
	root, err := d.gitRunner().RepoRoot(cwd)
	if err != nil {
		return ""
	}
	return git.RepoSlug(d.gitRunner().OriginURL(root))
}

// dispatchRepoKey is the repository-scoped key for dispatch locks and
// workflow records: the origin slug of dir's repository, or "local"
// (issue #262).
func (d Deps) dispatchRepoKey(dir string) string {
	root := dir
	if r, err := d.gitRunner().RepoRoot(dir); err == nil && r != "" {
		root = r
	}
	return dispatch.RepoKey(d.gitRunner().OriginURL(root))
}

// dispatchLock reports the repository lock holder for `lead status`.
func (d Deps) dispatchLock() (dispatch.LockInfo, bool) {
	cwd, err := d.workDir()
	if err != nil {
		return dispatch.LockInfo{}, false
	}
	return dispatch.LockHolder(filepath.Dir(d.stateFile()), d.dispatchRepoKey(cwd))
}

// repoRoot is the working directory's repository root, or "" when not
// inside a git repository (doctor's project check is then skipped).
func (d Deps) repoRoot() string {
	cwd, err := d.workDir()
	if err != nil {
		return ""
	}
	root, err := d.gitRunner().RepoRoot(cwd)
	if err != nil {
		return ""
	}
	return root
}

func (d Deps) home() string {
	if d.Home != "" {
		return d.Home
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

func (d Deps) stdin() io.Reader {
	if d.Stdin != nil {
		return d.Stdin
	}
	return os.Stdin
}

func (d Deps) exePath() string {
	if d.ExePath != "" {
		return d.ExePath
	}
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	return exe
}

func (d Deps) lookPath() func(string) (string, error) {
	if d.LookPath != nil {
		return d.LookPath
	}
	return exec.LookPath
}

// selector resolves the issue picker: explicit Deps first, then the
// LEAD_TEST_SELECTION hook (<number>[:<agent|browser>] for headless tests),
// then the interactive embedded picker.
func (d Deps) selector() tui.Selector {
	if d.Selector != nil {
		return d.Selector
	}
	if raw := os.Getenv("LEAD_TEST_SELECTION"); raw != "" {
		sel, err := parseTestSelection(raw)
		if err != nil {
			return &tui.FakeSelector{Err: fmt.Errorf("invalid LEAD_TEST_SELECTION %q: %w", raw, err)}
		}
		return &tui.FakeSelector{Selection: sel}
	}
	return &tui.BubbleteaSelector{DefaultAgent: d.configuredAgent()}
}

// parseTestSelection parses the LEAD_TEST_SELECTION hook:
// "36" (no explicit agent — the default resolution chain applies),
// "36:devin", or "36:browser".
func parseTestSelection(raw string) (tui.Selection, error) {
	parts := strings.SplitN(raw, ":", 2)
	number, err := strconv.Atoi(parts[0])
	if err != nil || number <= 0 {
		return tui.Selection{}, fmt.Errorf("invalid LEAD_TEST_SELECTION %q: want <number>[:<agent|browser>]", raw)
	}
	if len(parts) == 1 {
		return tui.Selection{IssueNumber: number, Action: tui.ActionWork}, nil
	}
	if parts[1] == "" {
		return tui.Selection{}, fmt.Errorf("invalid LEAD_TEST_SELECTION %q: empty action", raw)
	}
	if parts[1] == "browser" {
		return tui.Selection{IssueNumber: number, Action: tui.ActionBrowse}, nil
	}
	return tui.Selection{IssueNumber: number, Agent: parts[1], Action: tui.ActionWork}, nil
}

// NewRootCmd builds the lead command tree with production defaults.
// Callers set Out/Err/Args in tests.
func NewRootCmd(version, commit, date string) *cobra.Command {
	return NewRootCmdWithDeps(version, commit, date, Deps{})
}

// NewRootCmdWithDeps builds the command tree with injected dependencies.
func NewRootCmdWithDeps(version, commit, date string, deps Deps) *cobra.Command {
	info := VersionInfo{Version: version, Commit: commit, Date: date}

	root := &cobra.Command{
		Use:   "lead",
		Short: "GitHub Issue–triggered multi-agent orchestrator",
		Long: `lead drives Issues to completion: select an issue, branch, launch a
coding agent (inline command), then wait CI and merge.

Without a subcommand lead opens the inbox (docs/rfc-inbox-ux.md §5): the
needs-review / blocked issues plus locally derived merged/running sections,
with single-key approve (a), edit-and-approve (e), reject (x), comment (t).
It needs an interactive terminal; use --help for the subcommand list.`,
		SilenceUsage: true, // runtime errors print the error, not full usage
		// Historical #35 behavior: bare `lead --version`/`-v` prints the same
		// stamped string as `lead version` (cobra's built-in --version flag
		// cannot take a shorthand or custom template output, so handle it here).
		RunE: func(cmd *cobra.Command, args []string) error {
			if v, _ := cmd.Flags().GetBool("version"); v {
				fmt.Fprintln(cmd.OutOrStdout(), info.String())
				return nil
			}
			return runInbox(cmd, deps)
		},
	}
	root.PersistentFlags().BoolP("version", "v", false, "print version information and exit")
	root.Flags().Int("parallel", dispatch.DefaultParallel, "max agents running at once")

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprintln(cmd.OutOrStdout(), info.String())
			return nil
		},
	}

	// `run` is the manual override of the inbox flow (docs/rfc-inbox-ux.md §6);
	// `work` stays as a hidden alias for scripts written before the rename.
	newRunCmd := func(use string, hidden bool) *cobra.Command {
		c := &cobra.Command{
			Use:    use + " [issue-number]",
			Short:  "Manually start one issue (branch + worktree + interactive agent)",
			Hidden: hidden,
			Long: `Manual override of the dispatch flow. With an issue number: fetch the
issue, create/check out the working branch, optionally create a worktree,
record the workflow state, and print the agent command inline. Without a
number, the embedded picker selects the issue. Normal operation is
` + "`lead dispatch`" + `, which needs no human step.`,
			Args: cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if len(args) == 0 {
					return runWorkTUI(cmd, deps)
				}
				return runWork(cmd, deps, args[0])
			},
		}
		// Flags per docs/rfc-25-workflow-flexibility.md §6.1.
		c.Flags().String("mode", state.ModeImplement, "execution mode (implement|review|split|research|docs)")
		c.Flags().String("branch", "", "use existing branch instead of creating one")
		c.Flags().String("pr", "", "attach to existing PR instead of creating one")
		c.Flags().String("worktree", "", "create isolated worktree: bare flag = auto path, or --worktree=<path>")
		c.Flags().String("part", "", "work unit within a multi-PR issue")
		c.Flags().Bool("draft", false, "create PR as draft")
		c.Flags().String("agent", "", "coding agent (default: inbox settings agent, then agy)")
		c.Flags().String("agent-mode", "interactive", "agent execution mode (interactive|batch|dangerous)")
		c.Flags().String("prompt-template", "", "prompt template name (resolves from prompts/<name>.md or built-in)")
		// Bare `--worktree` means "auto path under <repo>/.worktrees".
		c.Flags().Lookup("worktree").NoOptDefVal = "auto"
		return c
	}
	runCmd := newRunCmd("run", false)

	resumeCmd := &cobra.Command{
		Use:   "resume <issue|branch|pr>",
		Short: "Resume work on an existing issue, branch, or PR",
		Long: `Reconnect safely to existing work without creating any new branch
or PR. The target can be an issue number, branch name, or PR number.
If the state file is corrupted, --repair reconstructs the state record from
Git and GitHub.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runResume(cmd, deps, args[0])
		},
	}
	resumeCmd.Flags().String("worktree", "", "use or create isolated worktree: bare flag = auto path, or --worktree=<path>")
	resumeCmd.Flags().Lookup("worktree").NoOptDefVal = "auto"
	resumeCmd.Flags().String("agent", "", "coding agent (default: previous agent, then inbox settings, then agy)")
	resumeCmd.Flags().String("agent-mode", "", "agent execution mode (interactive|batch|dangerous)")
	resumeCmd.Flags().Bool("repair", false, "reconstruct state file from Git/GitHub if corrupt or missing")
	resumeCmd.Flags().String("prompt-template", "", "prompt template name (resolves from prompts/<name>.md or built-in)")

	dispatchCmd := &cobra.Command{
		Use:   "dispatch",
		Short: "Hand ready issues to headless agents (worktree per issue)",
		Long: `Foreground dispatcher (docs/rfc-inbox-ux.md §7). Each pass lists open
issues labelled "ready", skips locally blocked ones, and for up to
--parallel of them creates a worktree and runs the agent non-interactively
with the issue as its prompt. The agent stops at the pull request; dispatch
then runs ` + "`lead land`" + ` (review -> finish) and the issue is closed. If
landing fails, the attempt is counted; after 3 failures the issue is
relabelled "blocked" with the cause posted as a comment.
Without --once the pass repeats every --interval until Ctrl-C; running
agents are not killed on exit.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDispatch(cmd, deps)
		},
	}
	dispatchCmd.Flags().Int("parallel", dispatch.DefaultParallel, "max agents running at once")
	dispatchCmd.Flags().Bool("once", false, "run a single pass and exit")
	dispatchCmd.Flags().Duration("interval", 30*time.Second, "pause between passes")
	dispatchCmd.Flags().String("agent", "", "headless implementation agent (default: inbox settings agent, then agy)")

	sayCmd := &cobra.Command{
		Use:   "say <one-liner>",
		Short: "Turn a one-liner into needs-review issues via the spec agent",
		Long: `Spec AI (docs/rfc-inbox-ux.md §8). Runs the spec agent headlessly with
the one-liner, this repository's AGENTS.md and (with --follow-up) the
original issue, then files the drafts it returns with
` + "`gh issue create --label needs-review`" + ` (titles are linted, siblings
cross-reference each other). With --settled the drafts must pass the same
validation as ` + "`lead new`/`lead ready`" + ` before anything is created; they
are then filed with risk:b + ready and their scenarios are frozen outside the
worktree (issue #302). --redraft <n> rewrites issue n's body instead
and posts a comment describing the change. --dry-run prints the would-be
issues and touches nothing on GitHub. The agent's output is logged under
the state directory (logs/say-*.log). Agent: --agent, else $LEAD_SPEC_AGENT,
else the inbox settings agent, else agy. The run ends when the log goes
silent for stall_timeout (inbox-config.json, default 30m); a stalled run is
reported and notified. While the agent runs, a status line reports elapsed
time and time since the last output (every 10s, or
$LEAD_SPEC_PROGRESS_INTERVAL; negative disables).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSay(cmd, deps, args[0])
		},
	}
	sayCmd.Flags().String("agent", "", "headless spec agent (default: $LEAD_SPEC_AGENT, then inbox settings, then agy)")
	sayCmd.Flags().Bool("dry-run", false, "print the would-be issues; no gh mutation")
	sayCmd.Flags().Bool("settled", false, "file validated issues as ready and freeze their scenarios (default: needs-review)")
	sayCmd.Flags().Bool("auto-triage", false, "assess risk per draft: low-risk (risk:a) -> ready + frozen scenario, high-risk (risk:b) -> needs-review + reason comment")
	sayCmd.Flags().Int("follow-up", 0, "file follow-up issue(s) for issue <n> (実機 NG); body references #<n>")
	sayCmd.Flags().Int("redraft", 0, "rewrite issue <n>'s title/body from the one-liner and comment the change")

	newCmd := &cobra.Command{
		Use:   "new",
		Short: "Create an issue from a validated template",
		Long: `Create an issue from a validated template (issue #254).

` + "`lead new`" + ` opens $EDITOR with a skeleton and validates the saved body
before creating anything. The body must contain a ` + "`## 受入条件`" + ` section with
at least one ` + "`- [ ]`" + ` item, at least one executable acceptance condition (a
バッククォートで囲まれたコマンド、または test/・*_test.go・*.spec.* などの
テストパス), a ` + "`## スコープ外`" + ` section, and a ` + "`## シナリオ`" + ` (or
` + "`## Scenarios`" + `) section with at least one step containing a
backtick-quoted command or a test path. The issue also needs a risk label:
risk:a or risk:b (--risk, default b).

Labels: always risk:*; with --ready the issue is enqueued as ready, otherwise
it is filed as needs-review. Without --body-file the command needs an
interactive terminal and $EDITOR. --body-file <path> (- for stdin) is the
non-interactive form for tests and automation. The title comes from --title,
else from the first Markdown heading in the body.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runNew(cmd, deps)
		},
	}
	newCmd.Flags().String("title", "", "issue title (default: first Markdown heading in the body)")
	newCmd.Flags().String("risk", "b", "risk classification (a|b)")
	newCmd.Flags().Bool("ready", false, "enqueue after validation (ready instead of needs-review)")
	newCmd.Flags().String("body-file", "", "read the body from <path> (- for stdin) instead of $EDITOR")

	readyCmd := &cobra.Command{
		Use:   "ready <issue-number>",
		Short: "Validate an issue body and move it to the ready queue",
		Long: `Validate an issue body and move it to the ready queue (issue #254).

Fetches issue <n> and applies the same rules as ` + "`lead new`" + `: an
acceptance section (` + "`## 受入条件`" + ` or ` + "`## Acceptance criteria`" + `) with at least
one executable ` + "`- [ ]`" + ` item, an out-of-scope section (` + "`## スコープ外`" + `,
` + "`## Scope`" + `, ` + "`## Out of scope`" + `, or a bold ` + "`**対象外**`" + `), a scenario
section (` + "`## シナリオ`" + ` or ` + "`## Scenarios`" + `) with at least one step
containing a backtick-quoted command or a test path, and a risk
label (risk:a or risk:b). Use --risk to apply the classification when the
issue has none. On success it labels the issue risk:* and ready and removes
needs-review. It also freezes the issue's scenario outside the worktree so
the implementation agent cannot edit it (issue #295); an existing frozen
scenario is never overwritten. On failure it changes no labels, lists the
missing items, and exits 1.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runReady(cmd, deps, args[0])
		},
	}
	readyCmd.Flags().String("risk", "", "risk classification to apply when the issue has none (a|b)")

	grillCmd := &cobra.Command{
		Use:   "grill <issue-number>",
		Short: "Settle an unsettled issue in $EDITOR and move it to ready",
		Long: `Settle an unsettled issue (issue #302). Fetches issue <n>, opens its body
in $EDITOR, saves the edited body back, then applies the same validation,
scenario freeze, and ready labelling as ` + "`lead ready`" + `. An issue that still
lacks the required sections is rejected: the edited body is saved, but no
label changes and the command exits 1. Needs an interactive terminal and
$EDITOR. --risk (default b) classifies the issue when it has no risk label.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGrill(cmd, deps, args[0])
		},
	}
	grillCmd.Flags().String("risk", "b", "risk classification to apply when the issue has none (a|b)")

	setupCmd := &cobra.Command{
		Use:   "setup",
		Short: "Set up your user environment (shell completions, keybinding)",
		Long: `Set up your user environment: detect the shell, place the
completion script, and manage the marker-fenced rc block. Operates only
on $HOME and never touches a repository; for repository setup see
` + "`lead enable`" + `. Dry-run by default; --write applies after
approval. Finishes with a doctor summary.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSetup(cmd, deps, info)
		},
	}
	setupCmd.Flags().Bool("write", false, "write changes after approval")
	setupCmd.Flags().String("shell", "", "target shell (bash|zsh|fish; default: detect $SHELL)")
	setupCmd.Flags().Bool("no-keybinding", false, "never ask for the Ctrl-G keybinding")
	setupCmd.Flags().Bool("check", false, "verify placement only (no changes)")
	setupCmd.Flags().Bool("uninstall", false, "remove the managed block and completion files")
	setupCmd.Flags().Bool("yes", false, "assume yes to approval prompts")

	completionCmd := &cobra.Command{
		Use:   "completion <bash|zsh|fish|powershell>",
		Short: "Generate shell completion script to stdout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch args[0] {
			case "bash":
				return cmd.Root().GenBashCompletion(cmd.OutOrStdout())
			case "zsh":
				return cmd.Root().GenZshCompletion(cmd.OutOrStdout())
			case "fish":
				return cmd.Root().GenFishCompletion(cmd.OutOrStdout(), true)
			case "powershell":
				return cmd.Root().GenPowerShellCompletion(cmd.OutOrStdout())
			default:
				return fmt.Errorf("unsupported shell %q: want bash, zsh, fish, or powershell", args[0])
			}
		},
	}

	doctorCmd := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose environment (gh auth, agents, shell integration)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDoctor(cmd, deps, info)
		},
	}
	doctorCmd.Flags().Bool("offline", false, "skip network probes")
	doctorCmd.Flags().Bool("json", false, "machine-readable output")
	doctorCmd.Flags().String("shell", "", "target shell for integration checks (default: detect $SHELL)")

	updateCmd := &cobra.Command{
		Use:   "update",
		Short: "Update lead to the latest release (direct installs only)",
		Long: `Checks releases/latest and replaces this binary (sha256-verified,
atomic swap). Brew-managed installs print ` + "`brew upgrade` guidance instead." + `
--check exits 0 when up-to-date, 1 when an update is available.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpdate(cmd, deps, info)
		},
	}
	updateCmd.Flags().Bool("check", false, "report availability only (no download)")
	updateCmd.Flags().Bool("yes", false, "skip the replacement approval prompt")
	updateCmd.Flags().String("version", "", "install a specific tag (default: latest)")

	// `enable` is the canonical repository setup (issue #169).
	enableCmd := &cobra.Command{
		Use:   "enable",
		Short: "Enable this repository for the lead workflow (lead-flow skill)",
		Long: `Install the /lead-flow skill and update AGENTS.md so a coding agent
in this repository can run the lead issue-driven TDD workflow. The skill
is written to .agents/skills/lead-flow and, for each agent detected on
PATH or configured in inbox-config.json, to that agent's skills
directory (.claude/skills, .devin/skills, .gemini/skills, .opencode/skills).
It also offers to add the paths it generates (.worktrees/ and the
lead-flow skill dirs) to the repository's git exclude file
(.git/info/exclude) so ` + "`git status`" + ` stays clean; decline to commit
those paths instead. --yes applies the ignore entries without asking.
Operates only on this repository and never touches $HOME; for
user-environment setup (shell completions, keybinding) see ` + "`lead setup`" + `.
Applies changes after approval (use --yes non-interactively); --dry-run
previews without changing anything, --check verifies only.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runEnable(cmd, deps)
		},
	}
	enableCmd.Flags().Bool("dry-run", false, "preview changes without applying them")
	enableCmd.Flags().Bool("check", false, "verify installation only (no changes)")
	enableCmd.Flags().Bool("yes", false, "assume yes to approval prompts")

	disableCmd := &cobra.Command{
		Use:   "disable",
		Short: "Disable this repository for the lead workflow (remove lead-flow skill)",
		Long: `Remove the /lead-flow skill files, the AGENTS.md managed block, and
the managed generated-path block in .git/info/exclude installed by
` + "`lead enable`" + ` from every known skills directory (.agents, .claude,
.devin, .gemini, .opencode). Operates only on this repository and never
touches $HOME. Repository issue labels are kept.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDisable(cmd, deps)
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show recorded workflows and in-flight landings",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStatus(cmd, deps)
		},
	}
	statusCmd.Flags().Bool("json", false, "machine-readable output")

	statsCmd := &cobra.Command{
		Use:   "stats",
		Short: "Aggregate recorded runs (success rate, first-pass, failures, usage)",
		Long: `Aggregate the run history (issue #274, #339).

dispatch appends one line per run to ` + "`runs.jsonl`" + ` next to the state
file; workflows.json only holds live work. stats reports this repository's
runs, completed, failed, awaiting human, success rate, first-pass rate,
median duration, per-agent breakdown, failure taxonomy, and usage metrics.
--json prints the same numbers for scripts; --suggest adds deterministic
harness improvement recommendations.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStats(cmd, deps)
		},
	}
	statsCmd.Flags().Bool("json", false, "machine-readable output")
	statsCmd.Flags().Bool("suggest", false, "print deterministic harness improvement suggestions")

	cleanCmd := &cobra.Command{
		Use:   "clean <issue-number>",
		Short: "Safely remove a workflow's worktree and state record",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runClean(cmd, deps, args[0])
		},
	}
	cleanCmd.Flags().String("part", "", "work unit within a multi-PR issue")

	peekCmd := &cobra.Command{
		Use:   "peek <issue-number>",
		Short: "Open the recorded agent log in $PAGER",
		Long: `Open the log of the headless agent recorded for the issue with $PAGER
(default less). This is the CLI counterpart of the inbox p key
(docs/rfc-inbox-ux.md §6).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPeek(cmd, deps, args[0])
		},
	}
	peekCmd.Flags().String("part", "", "work unit within a multi-PR issue")

	stopCmd := &cobra.Command{
		Use:   "stop <issue-number>",
		Short: "Stop a running agent (kill, clean up, record interruption)",
		Long: `Terminate the running agent for the issue: kill its process
group, remove the worktree, comment the interruption on the issue,
and delete the state record. The ready label is kept so the issue
returns to the dispatch queue.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStop(cmd, deps, args[0])
		},
	}
	finishCmd := &cobra.Command{
		Use:   "finish <issue-number>",
		Short: "Wait CI, squash-merge the PR, and close the issue",
		Long: `Re-verify the recorded PR, wait for CI, then merge (squash) and close.

The merge is computed, not approved (issue #278): CI must pass (skipped or
neutral checks do not count), every generated scenario recorded by
` + "`lead review`" + ` must pass, and the PR must not touch protected convention
files. ` + "`review:pass`" + ` is advisory and is not required. An issue body with
` + "`## シナリオ`" + ` but no stored scenario also pauses: ` + "`lead ready`" + ` freezes it
before implementation (issue #295).

Pauses — confirm/never policy, auto-merge-disabled repos, protected files,
and failing or stale scenarios — exit 0 with the next step and leave the
reason on the issue. ` + "`--override-guardrail`" + ` is the only human-only flag:
it is the one way past the protected-file guardrail.

After the merge, finish runs the post-merge smoke on main and, when it fails,
opens a revert PR (auto-merge enabled) and files an incident issue (issue
#275). That failure exits non-zero and leaves the issue open.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runFinish(cmd, deps, args[0])
		},
	}
	finishCmd.Flags().Int("pr", 0, "use this PR number instead of the recorded one")
	finishCmd.Flags().String("part", "", "work unit within a multi-PR issue")
	finishCmd.Flags().Bool("merge", false, "merge after CI passes (overrides confirm pause)")
	finishCmd.Flags().Bool("override-guardrail", false, "merge even though the PR touches protected convention files (human confirmation; never pass this from an unattended agent)")
	finishCmd.Flags().Bool("close", false, "close the issue")
	finishCmd.Flags().Bool("no-close", false, "never close the issue")
	finishCmd.Flags().String("comment", "", "post a completion comment")
	finishCmd.Flags().String("outcome", "", "record a non-PR outcome (research/docs without PR)")
	finishCmd.Flags().String("merge-policy", "", "policy override (auto|confirm|never)")
	finishCmd.Flags().Duration("timeout", 0, "CI wait cap (default 30m)")
	finishCmd.Flags().Duration("poll-interval", 0, "CI poll interval (default 10s)")

	postmergeCmd := &cobra.Command{
		Use:   "postmerge <issue-number>",
		Short: "Re-run the post-merge smoke and revert main when it fails",
		Long: `Verify main at the PR's merge commit in a temporary worktree using
the configured headless agent for a fast build/smoke check. A failure opens a
revert PR against the default branch, enables auto-merge, and files an incident
issue (P0 equivalent). The revert goes through a PR because protected main refuses
direct pushes; if auto-merge is refused, the incident asks a human to merge it.
Run it manually to re-check a merge that already happened; ` + "`lead finish`" + `
runs the same check right after merging (issue #275).
When the revert itself fails, main stays broken and the incident says manual
recovery is required.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPostmerge(cmd, deps, args[0])
		},
	}
	postmergeCmd.Flags().Int("pr", 0, "PR number (default: the issue's recorded PR)")
	postmergeCmd.Flags().Duration("timeout", 0, "smoke cap (default 10m)")

	reviewCmd := &cobra.Command{
		Use:   "review <pr-number>",
		Short: "Run an independent headless review of a PR",
		Long: `Run a separate headless agent over the PR diff, the linked issue's
acceptance criteria, and the CI results (issue #246). The reviewer's full
output is posted to the PR and its final line must be one of:

  VERDICT: pass
  VERDICT: needs-work

The PR gets review:pass or review:needs-work (created first when the
repository does not have them yet). Exit status is 0 for pass and
1 for needs-work (or a missing/unrecognized verdict, which never passes).
The comment also records the reviewed head SHA and ` + "`SCENARIOS: n/m`" + `;
` + "`lead finish`" + ` uses the scenario score when one is configured (the diff
verdict itself is advisory, issue #278).

The reviewer runs in the PR head's worktree: a checkout already at that
commit is reused, otherwise a temporary worktree is created under
<repo>/.worktrees/ and removed afterwards (issue #250). The prompt is
passed through a file, so diffs larger than MAX_ARG_STRLEN still work.

The issue number is read from a closing keyword in the PR body (Closes #n)
or from an issue/<n>-<slug> branch; --issue overrides it. The reviewer is
read-only. Agent: --agent, else agents.review, else agents.impl, else agent.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runReview(cmd, deps, args[0])
		},
	}
	reviewCmd.Flags().Int("issue", 0, "issue number the PR implements (default: derive from the PR)")
	reviewCmd.Flags().String("agent", "", "headless reviewer (default: agents.review, agents.impl, then agent)")

	scenarioCmd := &cobra.Command{
		Use:   "scenario",
		Short: "Store issue scenarios outside the worktree and run generated tests",
		Long: `Issue scenarios live outside the repository, at
<state-dir>/scenarios/<owner>_<repo>/<issue>.md, so the implementation agent
cannot edit them. ` + "`lead scenario run`" + ` hands the scenario and the PR-head
worktree to a headless agent, which writes a throwaway runner to a temporary
directory. lead copies it into the worktree, runs it, reports one
` + "`SCENARIO <n>: pass|fail`" + ` line per step, and deletes it again.`,
	}
	scenarioAddCmd := &cobra.Command{
		Use:   "add <issue>",
		Short: "Save a scenario for an issue (--file <path>, or stdin)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runScenarioAdd(cmd, deps, args[0])
		},
	}
	scenarioAddCmd.Flags().String("file", "", "read the scenario from this file ('-' = stdin)")
	scenarioListCmd := &cobra.Command{
		Use:   "list",
		Short: "List saved scenarios for this repository",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runScenarioList(cmd, deps)
		},
	}
	scenarioRunCmd := &cobra.Command{
		Use:   "run <issue>",
		Short: "Generate and run throwaway tests in the worktree",
		Long: `Generate throwaway tests from the saved scenario and run them in the
worktree (default: the current directory). The generated files are removed
afterwards; nothing is left in the repository. An issue without a scenario
reports 0/0 and exits 0.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runScenarioRun(cmd, deps, args[0])
		},
	}
	scenarioRunCmd.Flags().String("worktree", "", "PR-head worktree to test (default: current directory)")
	scenarioRunCmd.Flags().String("agent", "", "headless generator (default: agents.impl, then agent)")
	scenarioRunCmd.Flags().Duration("timeout", 0, "generated test run cap (default 10m)")
	scenarioCmd.AddCommand(scenarioAddCmd, scenarioListCmd, scenarioRunCmd)

	serverCmd := &cobra.Command{
		Use:   "server",
		Short: "Run the headless socket API daemon (see design.md §7)",
		Long: `Hold workflows state behind a unix socket (dir 0700, socket 0600).
Single-run CLI mode keeps working without any server. Stops on SIGINT/SIGTERM.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runServer(cmd, deps, info)
		},
	}
	serverCmd.Flags().String("socket", "", "socket path (default: runtime dir or state dir)")
	serverCmd.Flags().String("session", "", "named session (socket lead-<name>.sock)")

	apiCmd := &cobra.Command{
		Use:   "api",
		Short: "Query the socket API (schema/snapshot/call)",
	}
	apiCmd.PersistentFlags().String("socket", "", "socket path")
	apiCmd.PersistentFlags().String("session", "", "named session")

	schemaCmd := &cobra.Command{
		Use:   "schema",
		Short: "Print the socket API definition",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprint(cmd.OutOrStdout(), server.Schema())
			return nil
		},
	}
	snapshotCmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Print server state (workflows, staged prompts, notifications)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAPICall(cmd, deps, "snapshot", "")
		},
	}
	callCmd := &cobra.Command{
		Use:   "call <op>",
		Short: "Call a socket API op with JSON args",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rawArgs, _ := cmd.Flags().GetString("args")
			return runAPICall(cmd, deps, args[0], rawArgs)
		},
	}
	callCmd.Flags().String("args", "", "JSON object args (default {})")
	apiCmd.AddCommand(schemaCmd, snapshotCmd, callCmd)

	lgtmCmd := &cobra.Command{
		Use:   "lgtm <issue-number>",
		Short: "Add lgtm label and post LGTM comment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLgtm(cmd, deps, args[0])
		},
	}

	unlgtmCmd := &cobra.Command{
		Use:   "unlgtm <issue-number>",
		Short: "Remove lgtm label",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUnlgtm(cmd, deps, args[0])
		},
	}

	landCmd := &cobra.Command{
		Use:   "land <issue-number>",
		Short: "Review then finish a dispatched PR (orchestrator step)",
		Long: `Run the landing station for a dispatched issue: ` + "`lead review <pr>`" + ` first,
then ` + "`lead finish <issue> --merge`" + ` only when the review passed. This is what
` + "`lead dispatch`" + ` runs after the implementation agent stops at the PR, so
the implementer does not judge or merge its own work (issue #298).

The PR is resolved from the workflow branch unless --pr is given. Review
failure stops before finish; finish pauses (scenario/protected path) leave
the issue open for the dispatcher to retry or block.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLand(cmd, deps, args[0])
		},
	}
	landCmd.Flags().Int("pr", 0, "PR number (default: resolve from the workflow branch)")

	bootstrapCmd := &cobra.Command{
		Use:   "bootstrap [goal]",
		Short: "Initialize an uninitialized directory 0→1 via an interactive agent",
		Long: `Inspect the current directory (git repo, GitHub origin, AGENTS.md, CI workflows)
and launch an interactive LLM coding agent to bootstrap the project from 0→1:
git init, initial starter files + tests + CI workflow, GitHub remote creation,
` + "`lead enable`" + `, repository auto-merge / branch protection, initial issues,
and ` + "`lead doctor`" + ` verification.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBootstrap(cmd, deps, args)
		},
	}
	bootstrapCmd.Flags().String("agent", "", "interactive coding agent (default: inbox settings agent, then agy)")
	bootstrapCmd.Flags().Bool("dry-run", false, "print the bootstrap prompt and agent command without launching")

	root.AddCommand(versionCmd, dispatchCmd, runCmd, resumeCmd, statusCmd, statsCmd, cleanCmd, peekCmd, stopCmd, finishCmd, postmergeCmd, reviewCmd, landCmd, bootstrapCmd, serverCmd, apiCmd, setupCmd, completionCmd, doctorCmd, updateCmd, enableCmd, disableCmd, lgtmCmd, unlgtmCmd)
	triageCmd := &cobra.Command{
		Use:   "triage [issue-number...]",
		Short: "Assess issue risk and auto-start low-risk (risk:a) issues as ready",
		Long: `Run deterministic, fail-closed risk assessment on the given issue(s),
or on all open needs-review issues with --all (issue #359).

Low-risk issues (risk:a) have their scenario frozen outside the worktree and
move to ready (needs-review and risk:b removed). High-risk issues (risk:b)
stay in needs-review with an explanatory comment (duplicate comments are
suppressed). Existing risk:* labels are ignored during re-assessment.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTriage(cmd, deps, args)
		},
	}
	triageCmd.Flags().Bool("all", false, "triage all open needs-review issues")
	triageCmd.Flags().Bool("dry-run", false, "print triage verdicts without mutating GitHub or freezing scenarios")
	triageCmd.Flags().Bool("json", false, "print structured JSON results")

	root.AddCommand(sayCmd)
	root.AddCommand(newCmd, readyCmd, grillCmd, triageCmd, scenarioCmd)
	return root
}

// runInbox implements bare `lead` (issue #91): the inbox TUI. Without a TTY it
// exits non-zero with a hint (#81 requirement), unless LEAD_TEST_INBOX_KEYS
// replays keys headlessly for shell tests (same idea as LEAD_TEST_SELECTION).
func runInbox(cmd *cobra.Command, deps Deps) error {
	parallel, _ := cmd.Flags().GetInt("parallel")
	if parallel <= 0 {
		parallel = dispatch.DefaultParallel
	}

	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("inbox: working directory: %w", err)
	}
	root := cwd
	inRepo := false
	if r, err := deps.gitRunner().RepoRoot(cwd); err == nil && r != "" {
		root = r
		inRepo = true
	}
	if err := inbox.ValidateTheme(os.Getenv("LEAD_THEME")); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
		os.Exit(2)
	}

	repoSlug := inbox.RepoSlug(deps.gitRunner().OriginURL(root))
	store := &state.Store{Path: deps.stateFile()}

	// Shared headless settings (issue #215): stall_timeout / max_runtime in
	// inbox-config.json feed both the dispatcher and the spec-agent watchdog.
	configDir := filepath.Dir(deps.stateFile())
	configFile := filepath.Join(configDir, "inbox-config.json")
	cfg, cfgErr := inbox.LoadConfig(configFile)
	repoCfg, _, repoCfgErr := deps.loadRepoConfig(root)
	stallTimeout, stallErr := cfg.StallTimeoutOr(dispatch.DefaultStuckAfter)
	maxRuntime, maxErr := cfg.MaxRuntimeOr(dispatch.DefaultMaxRuntime)
	sayMaxRuntime, sayMaxErr := cfg.MaxRuntimeOr(0)
	notifier := notify.New(notify.Options{Disabled: cfg.NotifyDisabled})

	opts := inbox.Options{
		Gh:           deps.gh(),
		Store:        store,
		Seen:         &inbox.SeenStore{Path: inbox.ResolveSeenPath()},
		Cache:        &inbox.CacheStore{Path: inbox.ResolveCachePath(repoSlug)},
		PreviewCache: &inbox.PreviewCacheStore{Dir: inbox.ResolvePreviewCacheDir(repoSlug), Repo: repoSlug},
		Editor:       os.Getenv("EDITOR"),
		AgentsPath:   filepath.Join(root, "AGENTS.md"),
		InRepo:       inRepo,
		Repo:         repoSlug,
		Parallel:     repoconfig.EffectiveParallel(parallel, repoCfg.Parallel),
		Theme:        os.Getenv("LEAD_THEME"),
	}
	opts.Stop = func(ctx context.Context, number int) (string, error) {
		d := &dispatch.Dispatcher{
			Gh:    deps.gh(),
			Git:   deps.gitRunner(),
			Store: store,
			Opts:  dispatch.Options{WorkDir: cwd},
		}
		if err := d.Stop(ctx, number); err != nil {
			return "", err
		}
		return fmt.Sprintf("Stopped #%d", number), nil
	}
	opts.Say = func(ctx context.Context, oneLiner string, followUp int) (string, error) {
		// Under the TUI stdout is a terminal owned by bubbletea: progress
		// lines would corrupt the screen, and the status bar already shows
		// "Generating issue with spec AI...". Headless runs get the lines.
		progressInterval, _ := sayProgressInterval()
		if isTerminal(os.Stdout) {
			progressInterval = -1
		}
		// agents.spec (else the shared agent) is the spec AI's default;
		// $LEAD_SPEC_AGENT still wins (issue #231).
		specAgent := os.Getenv("LEAD_SPEC_AGENT")
		if specAgent == "" {
			specAgent = repoCfg.SpecAgent()
		}
		if specAgent == "" {
			specAgent = cfg.SpecAgent()
		}
		r := &spec.Runner{
			Gh:     deps.gh(),
			Agent:  deps.readOnlySpecAgent(stallTimeout, sayMaxRuntime, cfg.FallbackAgents()...),
			Out:    cmd.OutOrStdout(),
			Notify: notifier,
			Opts: spec.Options{
				Agent:            specAgent,
				LogDir:           filepath.Join(filepath.Dir(deps.stateFile()), "logs"),
				WorkDir:          root,
				Repository:       deps.gitRunner().OriginURL(root),
				FollowUp:         followUp,
				AutoTriage:       true,
				ProtectedPaths:   repoCfg.ProtectedPaths,
				HighRiskPaths:    repoCfg.HighRiskPaths,
				StateDir:         filepath.Dir(deps.stateFile()),
				RepoSlug:         deps.repoSlug(),
				ProgressInterval: progressInterval,
			},
		}
		res, err := r.Say(ctx, oneLiner)
		if err != nil {
			return "", err
		}
		var readyNums, reviewNums []string
		for i, c := range res.Created {
			ref := fmt.Sprintf("#%d", c.Number)
			if i < len(res.Assessments) && res.Assessments[i].AutoStart {
				readyNums = append(readyNums, ref)
			} else {
				reviewNums = append(reviewNums, ref)
			}
		}
		switch {
		case len(readyNums) > 0 && len(reviewNums) > 0:
			return fmt.Sprintf("Filed %s as ready, %s as needs-review", strings.Join(readyNums, ", "), strings.Join(reviewNums, ", ")), nil
		case len(readyNums) > 0:
			return fmt.Sprintf("Filed %s as ready", strings.Join(readyNums, ", ")), nil
		default:
			return fmt.Sprintf("Filed %s as needs-review", strings.Join(reviewNums, ", ")), nil
		}
	}
	opts.Redraft = func(ctx context.Context, instruction string, number int) (string, error) {
		progressInterval, _ := sayProgressInterval()
		if isTerminal(os.Stdout) {
			progressInterval = -1
		}
		specAgent := os.Getenv("LEAD_SPEC_AGENT")
		if specAgent == "" {
			specAgent = repoCfg.SpecAgent()
		}
		if specAgent == "" {
			specAgent = cfg.SpecAgent()
		}
		r := &spec.Runner{
			Gh:     deps.gh(),
			Agent:  deps.readOnlySpecAgent(stallTimeout, sayMaxRuntime, cfg.FallbackAgents()...),
			Out:    cmd.OutOrStdout(),
			Notify: notifier,
			Opts: spec.Options{
				Agent:            specAgent,
				LogDir:           filepath.Join(filepath.Dir(deps.stateFile()), "logs"),
				WorkDir:          root,
				Repository:       deps.gitRunner().OriginURL(root),
				Redraft:          number,
				AutoTriage:       true,
				ProtectedPaths:   repoCfg.ProtectedPaths,
				HighRiskPaths:    repoCfg.HighRiskPaths,
				StateDir:         filepath.Dir(deps.stateFile()),
				RepoSlug:         deps.repoSlug(),
				ProgressInterval: progressInterval,
			},
		}
		res, err := r.Say(ctx, instruction)
		if err != nil {
			return "", err
		}
		if res.Settled {
			return fmt.Sprintf("Redrafted #%d (ready)", number), nil
		}
		return fmt.Sprintf("Redrafted #%d (needs-review)", number), nil
	}
	opts.OverrideBlocked = func(ctx context.Context, number int, prNumber int, overrideGuardrail bool) (string, error) {
		var postMerge *finish.PostMergeOptions
		if os.Getenv("LEAD_TEST_SKIP_POSTMERGE") == "" {
			pm, err := postMergeOptions(deps, 0)
			if err != nil {
				return "", err
			}
			postMerge = &pm
		}
		res, err := finish.Run(ctx, deps.gh(), store, number, finish.Options{
			PR:                prNumber,
			Merge:             true,
			Close:             true,
			OverrideGuardrail: overrideGuardrail,
			ProtectedPaths:    repoCfg.ProtectedPaths,
			HighRiskPaths:     repoCfg.HighRiskPaths,
			MaxAutoMergeFiles: repoCfg.MaxDiffFiles,
			MaxAutoMergeLines: repoCfg.MaxDiffLines,
			LedgerPath:        ledger.Path(deps.stateFile()),
			Git:               deps.gitRunner(),
			WorkDir:           cwd,
			PostMerge:         postMerge,
		})
		if err != nil {
			return "", err
		}
		if res.Message != "" {
			return res.Message, nil
		}
		if overrideGuardrail {
			return fmt.Sprintf("Merged #%d (guardrail overridden)", number), nil
		}
		return fmt.Sprintf("Merged #%d", number), nil
	}

	keys := os.Getenv("LEAD_TEST_INBOX_KEYS")
	interactive := (isTerminal(os.Stdin) && isTerminal(os.Stdout)) || os.Getenv("LEAD_TEST_TTY") == "1"
	if keys == "" && !interactive {
		return errors.New("lead: the inbox needs an interactive terminal (stdin/stdout are not a TTY); run `lead --help` for subcommands")
	}
	if keys == "" {
		st := bootstrap.Inspect(cwd, deps.gitRunner())
		if st.IsUninitialized() {
			confirmed, err := confirmBootstrap(deps.stdin(), cmd.OutOrStdout(), st)
			if err != nil {
				return err
			}
			if !confirmed {
				fmt.Fprintln(cmd.OutOrStdout(), "Cancelled. Run `lead bootstrap` when ready to initialize this directory.")
				return nil
			}
			targetDir := st.WorkDir()
			return bootstrap.Run(cmd.Context(), bootstrap.Options{
				Dir:      targetDir,
				Agent:    cfg.ImplAgent(),
				Git:      deps.gitRunner(),
				Launcher: newAgentLauncher(deps, cmd, targetDir),
				Out:      cmd.OutOrStdout(),
			})
		}
	}

	if implAgent := repoCfg.ImplAgent(); implAgent != "" {
		opts.Agent = implAgent
	} else if implAgent := cfg.ImplAgent(); implAgent != "" {
		opts.Agent = implAgent
	}
	if cfg.AgentMode != "" {
		opts.AgentMode = cfg.AgentMode
	}
	if cfg.IssueCreation != "" {
		opts.IssueCreation = cfg.IssueCreation
	}
	opts.NotifyDisabled = cfg.NotifyDisabled
	opts.Notifier = notifier

	dctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	d := &dispatch.Dispatcher{
		Gh:       deps.gh(),
		Git:      deps.gitRunner(),
		Store:    store,
		Launcher: deps.launcher(),
		Out:      io.Discard,
		Notify:   notifier,
		Opts: dispatch.Options{
			Parallel:       repoconfig.EffectiveParallel(parallel, repoCfg.Parallel),
			Agent:          opts.Agent,
			FallbackAgents: cfg.FallbackAgents(),
			AgentMode:      opts.AgentMode,
			VerifyCmd:      repoCfg.VerifyCmd,
			LogDir:         filepath.Join(configDir, "logs"),
			WorkDir:        cwd,
			StuckAfter:     stallTimeout,
			MaxRuntime:     maxRuntime,
			LedgerPath:     ledger.Path(deps.stateFile()),
		},
	}
	opts.RunningCount = d.RunningCount
	opts.Wake = d.Wake
	d.Land = landRunner(cwd, filepath.Join(filepath.Dir(deps.stateFile()), "logs"))
	bindInboxConfigCallbacks(&opts, &cfg, configDir, configFile, d, notifier)

	// A malformed inbox-config.json must not kill the inbox: fall back to
	// defaults and surface the problem in the log pane (issue #215).
	var configWarn strings.Builder
	for _, e := range []error{cfgErr, stallErr, maxErr, sayMaxErr, repoCfgErr} {
		if e != nil {
			fmt.Fprintln(&configWarn, e)
		}
	}

	var preflightWarn strings.Builder
	d.Out = &preflightWarn
	if err := d.Preflight(dctx); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
		// Keep the warning visible inside the TUI: stderr scrolls away
		// under the alternate screen, but the log pane stays (issue #196).
		opts.StartupNotice = err.Error()
	} else {
		// Missing protection only warns since issue #200: surface the
		// warning in the log pane as well, then silence the loop.
		opts.StartupNotice = strings.TrimSpace(preflightWarn.String())
		d.Out = io.Discard
		// The inbox holds the repository lock for its lifetime (issue #262).
		// If another lead already dispatches this repository, the TUI still
		// opens but the loop stays off so nothing runs in parallel.
		lock, lockErr := dispatch.AcquireLock(configDir, dispatch.RepoKey(deps.gitRunner().OriginURL(root)))
		if lockErr != nil {
			notice := "dispatch disabled: " + lockErr.Error()
			if opts.StartupNotice != "" {
				opts.StartupNotice += "\n"
			}
			opts.StartupNotice += notice
			fmt.Fprintln(cmd.ErrOrStderr(), notice)
		} else {
			loopDone := make(chan struct{})
			defer func() {
				cancel()
				<-loopDone
				lock.Release()
			}()
			go func() {
				defer close(loopDone)
				if err := d.Loop(dctx, 30*time.Second); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "dispatch:", err)
				}
			}()
		}
	}
	if w := configWarn.String(); w != "" {
		opts.StartupNotice = strings.TrimSpace(opts.StartupNotice + "\n" + w)
	}

	if keys != "" {
		opts.Shell = inbox.SyncShell{}
		return inbox.RunHeadless(inbox.New(opts), strings.Split(keys, ","), cmd.OutOrStdout())
	}
	opts.Refresh = 30 * time.Second
	return inbox.Run(inbox.New(opts))
}

func bindInboxConfigCallbacks(opts *inbox.Options, cfg *inbox.Config, configDir, configFile string, d *dispatch.Dispatcher, notifier *notify.OSNotifier) {
	persist := func() {
		if raw, err := json.MarshalIndent(cfg, "", "  "); err == nil {
			_ = os.MkdirAll(configDir, 0o755)
			_ = os.WriteFile(configFile, raw, 0o644)
		}
	}
	opts.OnSettingsChange = func(c inbox.Config) {
		cfg.Agent = c.Agent
		cfg.AgentMode = c.AgentMode
		cfg.IssueCreation = c.IssueCreation
		cfg.NotifyDisabled = c.NotifyDisabled
		persist()
		// agents.impl (when set in the file) still wins over the shared
		// agent edited in the settings view (issues #231, #337).
		d.Opts.Agent = cfg.ImplAgent()
		d.Opts.AgentMode = c.AgentMode
		if notifier != nil {
			notifier.SetDisabled(c.NotifyDisabled)
		}
	}
	opts.OnConfigChange = func(agent, mode string) {
		cfg.Agent = agent
		cfg.AgentMode = mode
		persist()
		// OnConfigChange fires immediately after OnSettingsChange; keep
		// agents.impl intact instead of overwriting with the shared agent.
		d.Opts.Agent = cfg.ImplAgent()
		d.Opts.AgentMode = mode
	}
}

func isTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

// sayProgressInterval reads LEAD_SPEC_PROGRESS_INTERVAL (issue #216); unset
// means spec.DefaultProgressInterval. An invalid value is an error.
func sayProgressInterval() (time.Duration, error) {
	env := os.Getenv("LEAD_SPEC_PROGRESS_INTERVAL")
	if env == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(env)
	if err != nil {
		return 0, fmt.Errorf("say: LEAD_SPEC_PROGRESS_INTERVAL: %w", err)
	}
	return d, nil
}

// runNew implements `lead new` (issue #254): open a template in $EDITOR (or
// read --body-file), validate the body, then create the issue with risk:* and
// either needs-review or (--ready) ready.
func runNew(cmd *cobra.Command, deps Deps) error {
	flags := cmd.Flags()
	title, _ := flags.GetString("title")
	risk, _ := flags.GetString("risk")
	ready, _ := flags.GetBool("ready")
	bodyFile, _ := flags.GetString("body-file")

	if risk != "a" && risk != "b" {
		return fmt.Errorf("lead new: --risk must be a or b, got %q", risk)
	}

	body, err := newBody(deps, bodyFile)
	if err != nil {
		return err
	}

	if missing := issuecheck.Check(body, []string{issuecheck.RiskLabel(risk)}); len(missing) > 0 {
		return errors.New(issuecheck.Message(missing))
	}
	if title == "" {
		title = issuecheck.Title(body)
	}
	if title == "" {
		return errors.New("lead new: cannot derive a title; pass --title or start the body with a Markdown heading")
	}

	labels := []string{issuecheck.RiskLabel(risk)}
	if ready {
		labels = append(labels, inbox.LabelReady)
	} else {
		labels = append(labels, inbox.LabelNeedsReview)
	}
	ref, err := deps.gh().IssueCreate(cmd.Context(), title, body, labels)
	if err != nil {
		return fmt.Errorf("lead new: %w", err)
	}
	if ready {
		if _, err := scenario.EnsureFromIssue(filepath.Dir(deps.stateFile()), deps.repoSlug(), ref.Number, body); err != nil {
			// Never leave an issue ready without the frozen acceptance test.
			_ = deps.gh().IssueRemoveLabel(cmd.Context(), ref.Number, inbox.LabelReady)
			_ = deps.gh().IssueAddLabel(cmd.Context(), ref.Number, inbox.LabelNeedsReview)
			return fmt.Errorf("lead new: #%d created but the scenario was not frozen: %w", ref.Number, err)
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "created #%d %s\n", ref.Number, ref.URL)
	return nil
}

// newBody returns the issue body from --body-file, stdin ("-"), or $EDITOR.
// Non-TTY runs without --body-file fail before touching $EDITOR (same rule as
// the inbox). LEAD_TEST_TTY is the headless test hook for the editor path.
func newBody(deps Deps, bodyFile string) (string, error) {
	if bodyFile == "-" {
		b, err := io.ReadAll(deps.stdin())
		if err != nil {
			return "", fmt.Errorf("lead new: read stdin: %w", err)
		}
		return string(b), nil
	}
	if bodyFile != "" {
		b, err := os.ReadFile(bodyFile)
		if err != nil {
			return "", fmt.Errorf("lead new: read %s: %w", bodyFile, err)
		}
		return string(b), nil
	}
	if os.Getenv("LEAD_TEST_TTY") == "" && (!isTerminal(os.Stdin) || !isTerminal(os.Stdout)) {
		return "", errors.New("lead new: needs an interactive terminal (or --body-file <path>)")
	}
	editor := os.Getenv("EDITOR")
	if editor == "" {
		return "", errors.New("lead new: $EDITOR is not set; pass --body-file <path>")
	}
	return editNewTemplate(editor)
}

func editNewTemplate(editor string) (string, error) {
	body, err := editInEditor(editor, issuecheck.Template)
	if err != nil {
		return "", fmt.Errorf("lead new: editor: %w", err)
	}
	return body, nil
}

// editInEditor opens initial in $EDITOR and returns the saved text.
func editInEditor(editor, initial string) (string, error) {
	f, err := os.CreateTemp("", "lead-edit-*.md")
	if err != nil {
		return "", err
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err := f.WriteString(initial); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	argv := append(strings.Fields(editor), path)
	c := exec.Command(argv[0], argv[1:]...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// runReady implements `lead ready <n>` (issue #254): validate the existing
// body and risk label, then swap needs-review for ready.
func runReady(cmd *cobra.Command, deps Deps, raw string) error {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fmt.Errorf("%s: invalid issue number %q", cmd.Name(), raw)
	}
	iss, err := deps.gh().View(cmd.Context(), n)
	if err != nil {
		return fmt.Errorf("%s: %w", cmd.Name(), err)
	}
	riskFlag, _ := cmd.Flags().GetString("risk")
	if riskFlag != "" && riskFlag != "a" && riskFlag != "b" {
		return fmt.Errorf("%s: --risk must be a or b, got %q", cmd.Name(), riskFlag)
	}
	checkLabels := append([]string(nil), iss.Labels...)
	if riskFlag != "" {
		checkLabels = append(checkLabels, issuecheck.RiskLabel(riskFlag))
	}
	return markReady(cmd, deps, n, iss.Body, checkLabels)
}

// runGrill implements `lead grill <n>` (issue #302): open the issue body in
// $EDITOR, save the edited body, then ready it like `lead ready`.
func runGrill(cmd *cobra.Command, deps Deps, raw string) error {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fmt.Errorf("%s: invalid issue number %q", cmd.Name(), raw)
	}
	riskFlag, _ := cmd.Flags().GetString("risk")
	if riskFlag != "" && riskFlag != "a" && riskFlag != "b" {
		return fmt.Errorf("%s: --risk must be a or b, got %q", cmd.Name(), riskFlag)
	}
	iss, err := deps.gh().View(cmd.Context(), n)
	if err != nil {
		return fmt.Errorf("%s: %w", cmd.Name(), err)
	}
	if os.Getenv("LEAD_TEST_TTY") == "" && (!isTerminal(os.Stdin) || !isTerminal(os.Stdout)) {
		return fmt.Errorf("%s: needs an interactive terminal", cmd.Name())
	}
	editor := os.Getenv("EDITOR")
	if editor == "" {
		return fmt.Errorf("%s: $EDITOR is not set", cmd.Name())
	}
	body, err := editInEditor(editor, iss.Body)
	if err != nil {
		return fmt.Errorf("%s: editor: %w", cmd.Name(), err)
	}
	if body != iss.Body {
		if err := deps.gh().IssueEdit(cmd.Context(), n, iss.Title, body); err != nil {
			return fmt.Errorf("%s: save #%d: %w", cmd.Name(), n, err)
		}
	}
	labels := append([]string(nil), iss.Labels...)
	if riskFlag != "" {
		labels = append(labels, issuecheck.RiskLabel(riskFlag))
	}
	return markReady(cmd, deps, n, body, labels)
}

// markReady validates body/labels, freezes the scenario, and swaps
// needs-review for ready. Shared by `lead ready` and `lead grill`.
func markReady(cmd *cobra.Command, deps Deps, n int, body string, labels []string) error {
	if missing := issuecheck.Check(body, labels); len(missing) > 0 {
		return errors.New(issuecheck.Message(missing))
	}
	ctx := cmd.Context()
	if _, err := scenario.EnsureFromIssue(filepath.Dir(deps.stateFile()), deps.repoSlug(), n, body); err != nil {
		return fmt.Errorf("%s: %w", cmd.Name(), err)
	}
	risk := issuecheck.RiskFromLabels(labels)
	if err := deps.gh().IssueAddLabel(ctx, n, risk); err != nil {
		return fmt.Errorf("%s: add %s: %w", cmd.Name(), risk, err)
	}
	if !hasLabel(labels, inbox.LabelReady) {
		if err := deps.gh().IssueAddLabel(ctx, n, inbox.LabelReady); err != nil {
			return fmt.Errorf("%s: add %s: %w", cmd.Name(), inbox.LabelReady, err)
		}
	}
	if hasLabel(labels, inbox.LabelNeedsReview) {
		if err := deps.gh().IssueRemoveLabel(ctx, n, inbox.LabelNeedsReview); err != nil {
			return fmt.Errorf("%s: remove %s: %w", cmd.Name(), inbox.LabelNeedsReview, err)
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "ready #%d\n", n)
	return nil
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

// runSay implements `lead say` (RFC inbox §8, issue #94). The headless run
// is bounded by the shared stall watchdog (issue #215): stall_timeout in
// inbox-config.json, with no wall-clock cap unless max_runtime is set.
func runSay(cmd *cobra.Command, deps Deps, oneLiner string) error {
	flags := cmd.Flags()
	agentName, _ := flags.GetString("agent")
	if agentName == "" {
		agentName = os.Getenv("LEAD_SPEC_AGENT")
	}
	if agentName == "" {
		agentName = deps.configuredSpecAgent()
	}
	dryRun, _ := flags.GetBool("dry-run")
	settled, _ := flags.GetBool("settled")
	autoTriageFlag, _ := flags.GetBool("auto-triage")
	followUp, _ := flags.GetInt("follow-up")
	redraft, _ := flags.GetInt("redraft")

	// An unreadable config is not fatal (issue #214 semantics): warn and
	// fall back to the built-in defaults. A readable config with a malformed
	// duration value is still an error below.
	cfg, err := deps.headlessConfig()
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "say: %v (using defaults)\n", err)
		cfg = inbox.Config{}
	}
	stall, err := cfg.StallTimeoutOr(watchdog.DefaultStallTimeout)
	if err != nil {
		return fmt.Errorf("say: %w", err)
	}
	maxRun, err := cfg.MaxRuntimeOr(0)
	if err != nil {
		return fmt.Errorf("say: %w", err)
	}
	progressInterval, err := sayProgressInterval()
	if err != nil {
		return err
	}

	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("say: working directory: %w", err)
	}
	repoCfg, _, err := deps.loadRepoConfig(cwd)
	if err != nil {
		return fmt.Errorf("say: %w", err)
	}
	autoTriage := autoTriageFlag || repoconfig.EffectiveAutoStartLowRisk(cfg.AutoStartLowRisk, repoCfg.AutoStartLowRisk)
	repo := deps.gitRunner().OriginURL(cwd)
	r := &spec.Runner{
		Gh:     deps.gh(),
		Agent:  deps.readOnlySpecAgent(stall, maxRun, cfg.FallbackAgents()...),
		Out:    cmd.OutOrStdout(),
		Notify: notify.New(notify.Options{Disabled: cfg.NotifyDisabled}),
		Opts: spec.Options{
			Agent:            agentName,
			LogDir:           filepath.Join(filepath.Dir(deps.stateFile()), "logs"),
			WorkDir:          cwd,
			Repository:       repo,
			DryRun:           dryRun,
			Settled:          settled,
			AutoTriage:       autoTriage,
			ProtectedPaths:   repoCfg.ProtectedPaths,
			HighRiskPaths:    repoCfg.HighRiskPaths,
			StateDir:         filepath.Dir(deps.stateFile()),
			RepoSlug:         deps.repoSlug(),
			FollowUp:         followUp,
			Redraft:          redraft,
			ProgressInterval: progressInterval,
		},
	}
	_, err = r.Say(cmd.Context(), oneLiner)
	return err
}

type triageItemResult struct {
	Issue        int      `json:"issue"`
	Title        string   `json:"title"`
	Risk         string   `json:"risk"`
	AutoStart    bool     `json:"auto_start"`
	Action       string   `json:"action"`
	Reasons      []string `json:"reasons,omitempty"`
	MatchedPaths []string `json:"matched_paths,omitempty"`
	Commented    bool     `json:"commented,omitempty"`
}

// runTriage implements `lead triage [issue-number...]` (issue #359).
func runTriage(cmd *cobra.Command, deps Deps, args []string) error {
	flags := cmd.Flags()
	all, _ := flags.GetBool("all")
	dryRun, _ := flags.GetBool("dry-run")
	jsonOut, _ := flags.GetBool("json")

	if all && len(args) > 0 {
		return errors.New("triage: --all cannot be combined with explicit issue numbers")
	}
	if !all && len(args) == 0 {
		return errors.New("triage: specify issue number(s) or --all")
	}

	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("triage: working directory: %w", err)
	}
	repoCfg, _, err := deps.loadRepoConfig(cwd)
	if err != nil {
		return fmt.Errorf("triage: %w", err)
	}

	ctx := cmd.Context()
	var numbers []int
	if all {
		summaries, err := deps.gh().ListByLabel(ctx, inbox.LabelNeedsReview)
		if err != nil {
			return fmt.Errorf("triage: list %s: %w", inbox.LabelNeedsReview, err)
		}
		for _, s := range summaries {
			numbers = append(numbers, s.Number)
		}
	} else {
		for _, raw := range args {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				return fmt.Errorf("triage: invalid issue number %q", raw)
			}
			numbers = append(numbers, n)
		}
	}

	stateDir := filepath.Dir(deps.stateFile())
	repoSlug := deps.repoSlug()
	results := make([]triageItemResult, 0, len(numbers))
	for _, n := range numbers {
		iss, err := deps.gh().View(ctx, n)
		if err != nil {
			return fmt.Errorf("triage: view #%d: %w", n, err)
		}
		a := risk.Assess(risk.Input{
			Title:                   iss.Title,
			Body:                    iss.Body,
			Labels:                  iss.Labels,
			ProtectedPaths:          repoCfg.ProtectedPaths,
			HighRiskPaths:           repoCfg.HighRiskPaths,
			IgnoreExistingRiskLabel: true,
		})
		item := triageItemResult{
			Issue:        n,
			Title:        iss.Title,
			Risk:         a.Risk,
			AutoStart:    a.AutoStart,
			Reasons:      a.Reasons,
			MatchedPaths: a.MatchedPaths,
		}
		if dryRun {
			if a.AutoStart {
				item.Action = "would-ready"
			} else {
				item.Action = "would-needs-review"
			}
			results = append(results, item)
			continue
		}

		if a.AutoStart {
			if _, err := scenario.EnsureFromIssue(stateDir, repoSlug, n, iss.Body); err != nil {
				a = risk.Assessment{
					Risk:      risk.RiskHigh,
					AutoStart: false,
					Reasons:   []string{"シナリオ凍結に失敗しました: " + err.Error()},
				}
				item.Risk = a.Risk
				item.AutoStart = false
				item.Reasons = a.Reasons
			} else {
				if !hasLabel(iss.Labels, risk.RiskLow) {
					if err := deps.gh().IssueAddLabel(ctx, n, risk.RiskLow); err != nil {
						return fmt.Errorf("triage #%d: add %s: %w", n, risk.RiskLow, err)
					}
				}
				if !hasLabel(iss.Labels, inbox.LabelReady) {
					if err := deps.gh().IssueAddLabel(ctx, n, inbox.LabelReady); err != nil {
						return fmt.Errorf("triage #%d: add %s: %w", n, inbox.LabelReady, err)
					}
				}
				if hasLabel(iss.Labels, inbox.LabelNeedsReview) {
					if err := deps.gh().IssueRemoveLabel(ctx, n, inbox.LabelNeedsReview); err != nil {
						return fmt.Errorf("triage #%d: remove %s: %w", n, inbox.LabelNeedsReview, err)
					}
				}
				if hasLabel(iss.Labels, risk.RiskHigh) {
					if err := deps.gh().IssueRemoveLabel(ctx, n, risk.RiskHigh); err != nil {
						return fmt.Errorf("triage #%d: remove %s: %w", n, risk.RiskHigh, err)
					}
				}
				item.Action = "ready"
				results = append(results, item)
				continue
			}
		}

		// High-risk / fail-closed: keep needs-review + risk:b and post reason comment once.
		if !hasLabel(iss.Labels, risk.RiskHigh) {
			if err := deps.gh().IssueAddLabel(ctx, n, risk.RiskHigh); err != nil {
				return fmt.Errorf("triage #%d: add %s: %w", n, risk.RiskHigh, err)
			}
		}
		if !hasLabel(iss.Labels, inbox.LabelNeedsReview) {
			if err := deps.gh().IssueAddLabel(ctx, n, inbox.LabelNeedsReview); err != nil {
				return fmt.Errorf("triage #%d: add %s: %w", n, inbox.LabelNeedsReview, err)
			}
		}
		if hasLabel(iss.Labels, inbox.LabelReady) {
			if err := deps.gh().IssueRemoveLabel(ctx, n, inbox.LabelReady); err != nil {
				return fmt.Errorf("triage #%d: remove %s: %w", n, inbox.LabelReady, err)
			}
		}
		if hasLabel(iss.Labels, risk.RiskLow) {
			if err := deps.gh().IssueRemoveLabel(ctx, n, risk.RiskLow); err != nil {
				return fmt.Errorf("triage #%d: remove %s: %w", n, risk.RiskLow, err)
			}
		}
		comment := risk.FormatComment(a)
		comments, err := deps.gh().IssueComments(ctx, n)
		if err != nil {
			return fmt.Errorf("triage #%d: comments: %w", n, err)
		}
		if !hasDuplicateTriageComment(comments, comment) {
			if err := deps.gh().IssueComment(ctx, n, comment); err != nil {
				return fmt.Errorf("triage #%d: comment: %w", n, err)
			}
			item.Commented = true
		}
		item.Action = "needs-review"
		results = append(results, item)
	}

	if jsonOut {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(results)
	}
	for _, item := range results {
		line := fmt.Sprintf("#%d  %s -> %s", item.Issue, item.Risk, item.Action)
		if len(item.Reasons) > 0 {
			line += "  (" + strings.Join(item.Reasons, "; ") + ")"
		}
		fmt.Fprintln(cmd.OutOrStdout(), line)
	}
	return nil
}

func hasDuplicateTriageComment(comments []ports.Comment, body string) bool {
	want := strings.TrimSpace(body)
	for i := len(comments) - 1; i >= 0; i-- {
		if strings.Contains(comments[i].Body, risk.CommentMarker) {
			return strings.TrimSpace(comments[i].Body) == want
		}
	}
	return false
}

// runWorkTUI implements `lead run` without a number: embedded picker
// (issue list + cached preview, then agent/browser action).
func runWorkTUI(cmd *cobra.Command, deps Deps) error {
	ctx := cmd.Context()
	mode, _ := cmd.Flags().GetString("mode")
	var summaries []ports.IssueSummary
	var err error
	if mode == state.ModeReview {
		reviewList, rerr := deps.gh().ListByLabel(ctx, inbox.LabelNeedsReview)
		if rerr == nil && len(reviewList) > 0 {
			summaries = reviewList
		} else {
			summaries, err = deps.gh().ListOpen(ctx)
		}
	} else {
		lgtmList, lerr := deps.gh().ListByLabel(ctx, "lgtm")
		if lerr == nil && len(lgtmList) > 0 {
			summaries = lgtmList
		} else {
			summaries, err = deps.gh().ListOpen(ctx)
		}
	}
	if err != nil {
		return fmt.Errorf("work: %w", err)
	}
	// TTY check before any picker/empty-list early return: the picker needs
	// an interactive terminal, so a non-TTY bare `lead run` must fail
	// regardless of the live issue list (consistent with the inbox).
	if deps.Selector == nil && os.Getenv("LEAD_TEST_SELECTION") == "" && (!isTerminal(os.Stdin) || !isTerminal(os.Stdout)) {
		return errors.New("lead run: the issue picker needs an interactive terminal; specify an issue number or run `lead --help`")
	}
	if len(summaries) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "no open issues")
		return nil
	}
	items := make([]tui.IssueItem, len(summaries))
	for i, s := range summaries {
		items[i] = tui.IssueItem{Number: s.Number, Title: s.Title}
	}
	cache := &tui.Cache{Dir: tui.DefaultDir()}
	sel, err := deps.selector().SelectIssue(ctx, items, tui.Previewer(deps.gh(), cache))
	if err != nil {
		return fmt.Errorf("work: %w", err)
	}
	if sel.Action == tui.ActionBrowse {
		if err := deps.gh().BrowseIssue(ctx, sel.IssueNumber); err != nil {
			return fmt.Errorf("work: browse #%d: %w", sel.IssueNumber, err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "opened #%d in browser\n", sel.IssueNumber)
		return nil
	}
	if flag := cmd.Flags().Lookup("agent"); flag != nil && !flag.Changed && sel.Agent != "" {
		_ = flag.Value.Set(sel.Agent)
	}
	// The list only carries number/title; fetch the body so the scenario is
	// frozen from GitHub, not from a stale cross-repository preview cache
	// (issue #295 review). A body fetch failure stops before implementation.
	full, err := deps.gh().View(ctx, sel.IssueNumber)
	if err != nil {
		return fmt.Errorf("work: view #%d: %w", sel.IssueNumber, err)
	}
	return runWorkIssue(cmd, deps, full)
}

// runDispatch implements `lead dispatch` (RFC inbox §7 Part A).
func runDispatch(cmd *cobra.Command, deps Deps) error {
	flags := cmd.Flags()
	parallel, _ := flags.GetInt("parallel")
	once, _ := flags.GetBool("once")
	interval, _ := flags.GetDuration("interval")
	agentName, _ := flags.GetString("agent")

	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("dispatch: working directory: %w", err)
	}
	repoCfg, _, err := deps.loadRepoConfig(cwd)
	if err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	parallel = repoconfig.EffectiveParallel(parallel, repoCfg.Parallel)
	if agentName == "" {
		agentName = repoCfg.ImplAgent()
	}
	if agentName == "" {
		agentName = deps.configuredImplAgent()
	}
	// Shared stall-detection settings (issue #215): stall_timeout /
	// max_runtime in inbox-config.json; unset keys keep the #186 defaults.
	cfg, err := deps.headlessConfig()
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "dispatch: %v (using defaults)\n", err)
		cfg = inbox.Config{}
	}
	stuckAfter, err := cfg.StallTimeoutOr(dispatch.DefaultStuckAfter)
	if err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	maxRuntime, err := cfg.MaxRuntimeOr(dispatch.DefaultMaxRuntime)
	if err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	stateFile := deps.stateFile()
	// One dispatcher per repository (issue #262): a second `lead dispatch`
	// must not hand out the same ready issues (and worktrees) in parallel.
	lock, err := dispatch.AcquireLock(filepath.Dir(stateFile), deps.dispatchRepoKey(cwd))
	if err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	defer lock.Release()
	d := &dispatch.Dispatcher{
		Gh:       deps.gh(),
		Git:      deps.gitRunner(),
		Store:    &state.Store{Path: stateFile},
		Launcher: deps.launcher(),
		Out:      cmd.OutOrStdout(),
		Notify:   notify.New(notify.Options{Disabled: cfg.NotifyDisabled}),
		Land:     landRunner(cwd, filepath.Join(filepath.Dir(stateFile), "logs")),
		Opts: dispatch.Options{
			Parallel:       parallel,
			Agent:          agentName,
			FallbackAgents: cfg.FallbackAgents(),
			VerifyCmd:      repoCfg.VerifyCmd,
			LogDir:         filepath.Join(filepath.Dir(stateFile), "logs"),
			WorkDir:        cwd,
			StuckAfter:     stuckAfter,
			MaxRuntime:     maxRuntime,
			LedgerPath:     ledger.Path(stateFile),
		},
	}
	if err := d.Preflight(cmd.Context()); err != nil {
		return err
	}
	if once {
		_, err := d.Once(cmd.Context())
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return d.Loop(ctx, interval)
}

// landRunner runs `lead land` in this binary for a dispatched issue. The
// subprocess keeps review/finish on the same CLI path a human would use;
// LEAD_LAND_BIN substitutes a fake in tests (issues #298).
func landRunner(cwd, logDir string) func(context.Context, int, int) error {
	return func(ctx context.Context, issue, pr int) error {
		bin := os.Getenv("LEAD_LAND_BIN")
		if bin == "" {
			var err error
			bin, err = os.Executable()
			if err != nil {
				return fmt.Errorf("land: executable: %w", err)
			}
		}
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			return fmt.Errorf("land: log dir: %w", err)
		}
		logPath := filepath.Join(logDir, fmt.Sprintf("land-%d-%s.log", issue, time.Now().UTC().Format("20060102T150405.000000000Z")))
		f, err := os.Create(logPath)
		if err != nil {
			return fmt.Errorf("land: log: %w", err)
		}
		defer f.Close()
		c := exec.CommandContext(ctx, bin, "land", strconv.Itoa(issue), "--pr", strconv.Itoa(pr))
		c.Dir = cwd
		c.Stdout, c.Stderr = f, f
		if err := c.Run(); err != nil {
			if tail := strings.TrimSpace(logtail.Tail(logPath, 20, 1024)); tail != "" {
				return fmt.Errorf("land failed (log: %s): %w: %s", logPath, err, tail)
			}
			return fmt.Errorf("land failed (log: %s): %w", logPath, err)
		}
		return nil
	}
}

// runWork implements `lead run <number>` (and the hidden `work` alias):
// fetch the issue, then branch + optional worktree + state record.
// Re-running is idempotent.
func runWork(cmd *cobra.Command, deps Deps, raw string) error {
	number, err := strconv.Atoi(raw)
	if err != nil || number <= 0 {
		return fmt.Errorf("invalid issue number %q", raw)
	}
	iss, err := deps.gh().View(cmd.Context(), number)
	if err != nil {
		return fmt.Errorf("work #%d: %w", number, err)
	}
	return runWorkIssue(cmd, deps, iss)
}

// runWorkIssue implements the branch/worktree/state half of work given a
// resolved issue (title sources: gh View, or the TUI list which already
// fetched it — never fetch twice).
// runWorkIssue implements the branch/worktree/state half of work given a
// resolved issue (title sources: gh View, or the TUI list which already
// fetched it — never fetch twice). The core lives in internal/workflow so
// the #48 socket server produces identical records.
func runWorkIssue(cmd *cobra.Command, deps Deps, iss ports.Issue) error {
	flags := cmd.Flags()
	mode, _ := flags.GetString("mode")
	branchFlag, _ := flags.GetString("branch")
	part, _ := flags.GetString("part")
	agentMode, _ := flags.GetString("agent-mode")
	promptTemplate, _ := flags.GetString("prompt-template")
	worktreeOpt := ""
	if wtFlag := flags.Lookup("worktree"); wtFlag != nil && wtFlag.Changed {
		worktreeOpt = wtFlag.Value.String()
		if worktreeOpt == "" {
			worktreeOpt = "auto"
		}
	}
	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("work #%d: working directory: %w", iss.Number, err)
	}
	store := &state.Store{Path: deps.stateFile()}
	if _, err := scenario.EnsureFromIssue(filepath.Dir(store.Path), deps.repoSlug(), iss.Number, iss.Body); err != nil {
		return fmt.Errorf("work #%d: freeze scenario: %w", iss.Number, err)
	}
	res, err := workflow.Start(cmd.Context(), deps.gitRunner(), store, workflow.StartOptions{
		Issue: iss, Mode: mode, Branch: branchFlag, Part: part,
		Worktree: worktreeOpt, WorkDir: cwd, AgentMode: agentMode,
	})
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	agentName, _ := flags.GetString("agent")
	if agentName == "" {
		agentName = deps.configuredImplAgent()
	}
	resolvedAgent := agent.Resolve(agentName)
	launchDir := res.RepoRoot
	if res.Worktree != "" {
		launchDir = res.Worktree
	}

	fmt.Fprintf(out, "Issue #%d  %s  %s\n", iss.Number, res.Mode, res.Status)
	fmt.Fprintf(out, "Branch: %s", res.Branch)
	if res.Worktree != "" {
		fmt.Fprintf(out, "  Worktree: %s", res.Worktree)
	} else {
		fmt.Fprintf(out, "  Dir: %s", launchDir)
	}
	fmt.Fprintf(out, "  Agent: %s\n", resolvedAgent)

	if err := launchAgent(out, res, agentName, iss, agentMode, promptTemplate); err != nil {
		return err
	}

	fmt.Fprintln(out, "Next: review the prompt, launch the agent, then `lead status`.")
	return nil
}

// runResume implements `lead resume <issue|branch|pr>`:
// Reconnect safely to existing work without creating new branches or PRs.
func runResume(cmd *cobra.Command, deps Deps, target string) error {
	flags := cmd.Flags()
	repair, _ := flags.GetBool("repair")
	agentName, _ := flags.GetString("agent")
	agentMode, _ := flags.GetString("agent-mode")
	promptTemplate, _ := flags.GetString("prompt-template")

	worktreeOpt := ""
	if wtFlag := flags.Lookup("worktree"); wtFlag != nil && wtFlag.Changed {
		worktreeOpt = wtFlag.Value.String()
		if worktreeOpt == "" {
			worktreeOpt = "auto"
		}
	}

	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("resume: working directory: %w", err)
	}

	store := &state.Store{Path: deps.stateFile()}
	res, err := workflow.Resume(cmd.Context(), deps.gitRunner(), store, deps.gh(), workflow.ResumeOptions{
		Target:         target,
		WorkDir:        cwd,
		Worktree:       worktreeOpt,
		Agent:          agentName,
		AgentMode:      agentMode,
		PromptTemplate: promptTemplate,
		Repair:         repair,
	})
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if agentName == "" {
		agentName = res.Agent
	}
	if agentName == "" {
		agentName = deps.configuredImplAgent()
	}
	resolvedAgent := agent.Resolve(agentName)
	launchDir := res.RepoRoot
	if res.Worktree != "" {
		launchDir = res.Worktree
	}

	if res.Issue.Number > 0 {
		fmt.Fprintf(out, "Issue #%d  %s  %s\n", res.Issue.Number, res.Mode, res.Status)
	} else {
		fmt.Fprintf(out, "Branch %s  %s  %s\n", res.Branch, res.Mode, res.Status)
	}
	fmt.Fprintf(out, "Branch: %s", res.Branch)
	if res.Worktree != "" {
		fmt.Fprintf(out, "  Worktree: %s", res.Worktree)
	} else {
		fmt.Fprintf(out, "  Dir: %s", launchDir)
	}
	fmt.Fprintf(out, "  Agent: %s\n", resolvedAgent)

	{
		effectiveMode := agentMode
		if effectiveMode == "" {
			effectiveMode = res.AgentMode
		}
		if effectiveMode == "" {
			effectiveMode = "interactive"
		}
		err := launchAgent(out, workflow.StartResult{
			Branch: res.Branch, Worktree: res.Worktree, Status: res.Status,
			Repository: res.Repository, Mode: res.Mode, RepoRoot: res.RepoRoot,
			AgentMode: effectiveMode,
		}, agentName, res.Issue, effectiveMode, promptTemplate)
		if err != nil {
			return err
		}
	}

	fmt.Fprintln(out, "Next: review the prompt, launch the agent, then `lead status`.")
	return nil
}

func buildPrompt(opts prompter.PromptOptions, iss ports.Issue) string {
	opts.Number = iss.Number
	opts.Title = iss.Title
	opts.Body = iss.Body
	if rendered, err := prompter.RenderWorkflowPromptWithOptions(opts); err == nil {
		return rendered
	}
	prompt := fmt.Sprintf("Issue #%d: %s", iss.Number, iss.Title)
	if body := strings.TrimSpace(iss.Body); body != "" {
		prompt += "\n\n" + body
	}
	return prompt
}

// launchAgent surfaces `cd <dir> && <agent cmd>` on out for the user to
// review and run inline (issue #225: the herdr pane path is removed).
func launchAgent(out io.Writer, res workflow.StartResult, agentName string, iss ports.Issue, agentMode string, promptTemplate string) error {
	launchDir := res.RepoRoot
	if res.Worktree != "" {
		launchDir = res.Worktree
	}
	prompt := buildPrompt(prompter.PromptOptions{
		Template:  promptTemplate,
		Mode:      res.Mode,
		Branch:    res.Branch,
		AgentMode: agentMode,
		RepoDir:   launchDir,
	}, iss)
	command, err := agent.CommandStringForMode(agentName, prompt, agentMode)
	if err != nil {
		return fmt.Errorf("work #%d: agent command: %w", iss.Number, err)
	}
	_, err = fmt.Fprintln(out, "cd "+strconv.Quote(launchDir)+" && "+command)
	return err
}

// runStats implements `lead stats`: aggregate the run history (issue #274, #339).
func runStats(cmd *cobra.Command, deps Deps) error {
	asJSON, _ := cmd.Flags().GetBool("json")
	suggest, _ := cmd.Flags().GetBool("suggest")
	recs, err := ledger.Read(ledger.Path(deps.stateFile()))
	if err != nil {
		return err
	}
	repo := ""
	if cwd, derr := deps.workDir(); derr == nil {
		if root, rerr := deps.gitRunner().RepoRoot(cwd); rerr == nil {
			repo = dispatch.RepoKey(deps.gitRunner().OriginURL(root))
		}
	}
	s := ledger.Aggregate(ledger.ForRepo(recs, repo))
	out := cmd.OutOrStdout()
	if asJSON {
		var payload any = s
		if suggest {
			suggestions := ledger.Suggest(s)
			if suggestions == nil {
				suggestions = []ledger.Suggestion{}
			}
			payload = struct {
				ledger.Stats
				Suggestions []ledger.Suggestion `json:"suggestions"`
			}{
				Stats:       s,
				Suggestions: suggestions,
			}
		}
		raw, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(out, string(raw))
		return nil
	}
	if s.Runs == 0 {
		fmt.Fprintln(out, "no runs recorded")
		return nil
	}
	fmt.Fprintln(out, s.String())
	if suggest {
		suggestions := ledger.Suggest(s)
		fmt.Fprintln(out, "suggestions:")
		if len(suggestions) == 0 {
			fmt.Fprintln(out, "  none (no recurring harness issues detected)")
		} else {
			for _, sg := range suggestions {
				fmt.Fprintf(out, "  [%s] %s -> %s\n", sg.Category, sg.Metric, sg.Action)
			}
		}
	}
	return nil
}

// runStatus implements `lead status`: local workflow records (RFC §5.3).
// Live GitHub/Git enrichment lands with #41; corrupt files surface an error.
func runStatus(cmd *cobra.Command, deps Deps) error {
	asJSON, _ := cmd.Flags().GetBool("json")
	all, err := (&state.Store{Path: deps.stateFile()}).List()
	if err != nil {
		return err
	}
	landings, _ := landing.List(filepath.Dir(deps.stateFile()))
	byIssue := make(map[int]landing.State, len(landings))
	for _, l := range landings {
		byIssue[l.Issue] = l
	}
	out := cmd.OutOrStdout()
	now := time.Now()
	lockInfo, lockHeld := deps.dispatchLock()
	if asJSON {
		lock := statusLock{Held: lockHeld, PID: lockInfo.PID}
		if lockHeld && !lockInfo.StartedAt.IsZero() {
			lock.Since = lockInfo.StartedAt.Format(time.RFC3339)
		}
		raw, err := json.MarshalIndent(struct {
			Workflows    []statusWorkflow `json:"workflows"`
			Landings     []landing.State  `json:"landings,omitempty"`
			DispatchLock statusLock       `json:"dispatch_lock"`
		}{Workflows: statusRows(all, now, byIssue), Landings: landings, DispatchLock: lock}, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(out, string(raw))
		return nil
	}
	if len(all) == 0 {
		if len(landings) == 0 {
			fmt.Fprintln(out, "no workflows recorded")
		}
		for _, l := range landings {
			fmt.Fprintln(out, landingLine(l, now))
		}
		fmt.Fprintln(out, statusLockLine(lockInfo, lockHeld))
		return nil
	}
	for _, w := range all {
		fmt.Fprintf(out, "Issue #%d  %s  %s\n", w.Issue, w.Mode, w.Status)
		fmt.Fprintf(out, "Branch: %s", w.Branch)
		if w.Worktree != "" {
			fmt.Fprintf(out, "  Worktree: %s", w.Worktree)
		}
		fmt.Fprintln(out)
		if w.Status == state.StatusInProgress {
			// Same last-activity as the dispatch watchdog (issue #216):
			// log mtime, else started_at.
			var parts []string
			if !w.StartedAt.IsZero() {
				parts = append(parts, fmt.Sprintf("Elapsed: %s", shortDur(now.Sub(w.StartedAt))))
			}
			if last := state.LastActivity(w.LogPath, w.StartedAt); !last.IsZero() {
				parts = append(parts, fmt.Sprintf("Last activity: %s ago", shortDur(now.Sub(last))))
			}
			if l, ok := byIssue[w.Issue]; ok {
				stage := l.Stage
				if now.Sub(l.StartedAt) > 2*time.Hour {
					stage += " (stale)"
				}
				parts = append(parts, fmt.Sprintf("Landing: %s (%s)", stage, shortDur(now.Sub(l.StartedAt))))
			}
			if len(parts) > 0 {
				fmt.Fprintf(out, "%s\n", strings.Join(parts, "   "))
			}
		}
		if w.Status != state.StatusClosed && w.Status != state.StatusCompleted {
			target := strconv.Itoa(w.Issue)
			if w.Issue <= 0 && w.Branch != "" {
				target = w.Branch
			} else if w.Part != "" {
				target = fmt.Sprintf("%d:%s", w.Issue, w.Part)
			}
			fmt.Fprintf(out, "Next: resume with lead resume %s\n", target)
		}
	}
	fmt.Fprintln(out, statusLockLine(lockInfo, lockHeld))
	return nil
}

// statusLock is the `lead status --json` view of the repository dispatch
// lock (issue #262).
type statusLock struct {
	Held  bool   `json:"held"`
	PID   int    `json:"pid,omitempty"`
	Since string `json:"since,omitempty"`
}

func statusLockLine(info dispatch.LockInfo, held bool) string {
	if !held {
		return "Dispatch lock: free"
	}
	if info.PID > 0 {
		if info.StartedAt.IsZero() {
			return fmt.Sprintf("Dispatch lock: held by pid %d", info.PID)
		}
		return fmt.Sprintf("Dispatch lock: held by pid %d since %s", info.PID, info.StartedAt.Format(time.RFC3339))
	}
	return "Dispatch lock: held by another process"
}

// runPeek implements `lead peek <issue>` (docs/rfc-inbox-ux.md §6): the
// CLI counterpart of the inbox p key. It opens the log of the headless
// agent recorded for the issue with $PAGER (default less).
func runPeek(cmd *cobra.Command, deps Deps, raw string) error {
	number, err := strconv.Atoi(raw)
	if err != nil || number <= 0 {
		return fmt.Errorf("invalid issue number %q", raw)
	}
	part, _ := cmd.Flags().GetString("part")
	store := &state.Store{Path: deps.stateFile()}
	w, ok, err := store.Get(number, part)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no workflow for #%d", number)
	}
	if w.LogPath == "" {
		return fmt.Errorf("#%d has no agent log", number)
	}
	if _, err := os.Stat(w.LogPath); err != nil {
		return fmt.Errorf("#%d: agent log not found: %s", number, w.LogPath)
	}
	pager := strings.TrimSpace(os.Getenv("PAGER"))
	if pager == "" {
		pager = "less"
	}
	argv := append(strings.Fields(pager), w.LogPath)
	c := exec.Command(argv[0], argv[1:]...)
	c.Stdin = cmd.InOrStdin()
	c.Stdout = cmd.OutOrStdout()
	c.Stderr = cmd.ErrOrStderr()
	if err := c.Run(); err != nil {
		return fmt.Errorf("peek #%d: pager: %w", number, err)
	}
	return nil
}

// statusWorkflow is a state.Workflow plus computed liveness fields for
// `lead status --json` (issue #216). The fields appear only on in_progress
// records: elapsed is started_at→now, last_activity is the watchdog's
// definition (log mtime, else started_at).
type statusWorkflow struct {
	state.Workflow
	ElapsedSeconds      *int64         `json:"elapsed_seconds,omitempty"`
	LastActivityAt      *time.Time     `json:"last_activity_at,omitempty"`
	LastActivitySeconds *int64         `json:"last_activity_seconds,omitempty"`
	Landing             *landing.State `json:"landing,omitempty"`
}

// landingLine renders one in-flight landing for `lead status` when no
// workflow row carries it.
func landingLine(l landing.State, now time.Time) string {
	stage := l.Stage
	age := now.Sub(l.StartedAt)
	if age > 2*time.Hour {
		stage += " (stale)"
	}
	return fmt.Sprintf("Issue #%d  landing  %s (%s)", l.Issue, stage, shortDur(age))
}

func statusRows(all []state.Workflow, now time.Time, landings map[int]landing.State) []statusWorkflow {
	rows := make([]statusWorkflow, len(all))
	for i, w := range all {
		rows[i].Workflow = w
		if w.Status != state.StatusInProgress {
			continue
		}
		if l, ok := landings[w.Issue]; ok {
			rows[i].Landing = &l
		}
		if !w.StartedAt.IsZero() {
			s := int64(now.Sub(w.StartedAt).Seconds())
			rows[i].ElapsedSeconds = &s
		}
		if last := state.LastActivity(w.LogPath, w.StartedAt); !last.IsZero() {
			l := last.UTC()
			s := int64(now.Sub(last).Seconds())
			if s < 0 {
				s = 0
			}
			rows[i].LastActivityAt = &l
			rows[i].LastActivitySeconds = &s
		}
	}
	return rows
}

// shortDur renders a compact duration like the inbox ages ("45s"/"12m"/"3h"/"2d").
func shortDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// genCompletion renders the cobra completion script for a setup shell name.
func genCompletion(root *cobra.Command, shell string) (string, error) {
	var sb strings.Builder
	var err error
	switch shell {
	case "bash":
		err = root.GenBashCompletion(&sb)
	case "zsh":
		err = root.GenZshCompletion(&sb)
	case "fish":
		err = root.GenFishCompletion(&sb, true)
	default:
		return "", fmt.Errorf("unsupported shell %q", shell)
	}
	return sb.String(), err
}

// runSetup implements `lead setup` (RFC §6.2): dry-run preview by default,
// approved writes with --write, verification with --check.
func runSetup(cmd *cobra.Command, deps Deps, info VersionInfo) error {
	flags := cmd.Flags()
	shellFlag, _ := flags.GetString("shell")
	write, _ := flags.GetBool("write")
	check, _ := flags.GetBool("check")
	uninstall, _ := flags.GetBool("uninstall")
	noBinding, _ := flags.GetBool("no-keybinding")
	yes, _ := flags.GetBool("yes")

	sh, err := setup.DetectShell(shellFlag)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	rep, err := setup.Run(setup.Options{
		Home:         deps.home(),
		Sh:           sh,
		Write:        write,
		Check:        check,
		Uninstall:    uninstall,
		NoKeybinding: noBinding,
		Yes:          yes,
		Stdin:        deps.stdin(),
		Stdout:       out,
		GenCompletion: func(s setup.Shell) (string, error) {
			return genCompletion(cmd.Root(), string(s))
		},
	})
	if err != nil {
		return err
	}
	for _, line := range rep.Lines {
		fmt.Fprintln(out, line)
	}
	if check && !rep.Complete {
		return errors.New("setup incomplete")
	}
	if write && rep.Changed {
		// RFC §6.2: setup finishes by running the diagnosis.
		rep2 := doctor.Run(doctor.Deps{
			Gh: deps.gh(), Home: deps.home(), Shell: string(sh),
			Version: info.Version, GenCompletion: func(shell string) (string, error) {
				return genCompletion(cmd.Root(), shell)
			},
		})
		ok, total := 0, 0
		for _, c := range rep2.Checks {
			if c.Required {
				total++
				if c.OK {
					ok++
				}
			}
		}
		fmt.Fprintf(out, "doctor: %d/%d required checks pass\n", ok, total)
		fmt.Fprintln(out, "Next: enable this repository with `lead enable`")
	}
	return nil
}

// runDoctor implements `lead doctor` (RFC §6.6). Exit status reflects
// required checks only.
func runDoctor(cmd *cobra.Command, deps Deps, info VersionInfo) error {
	flags := cmd.Flags()
	offline, _ := flags.GetBool("offline")
	asJSON, _ := flags.GetBool("json")
	shellFlag, _ := flags.GetString("shell")

	rep := doctor.Run(doctor.Deps{
		Gh: deps.gh(), LookPath: deps.LookPath, Home: deps.home(), Shell: shellFlag,
		Version: info.Version, Offline: offline, Repo: deps.repoSlug(),
		Root: deps.repoRoot(), StateDir: filepath.Dir(deps.stateFile()),
		GenCompletion: func(shell string) (string, error) {
			return genCompletion(cmd.Root(), shell)
		},
	})
	out := cmd.OutOrStdout()
	if asJSON {
		fmt.Fprint(out, rep.JSON())
	} else {
		for _, c := range rep.Checks {
			fmt.Fprintf(out, "%s %s: %s\n", c.Mark(), c.Name, c.Detail)
		}
	}
	if !rep.OK() {
		return errors.New("doctor: required checks failed")
	}
	return nil
}

// runUpdate implements `lead update` (RFC §7).
func runUpdate(cmd *cobra.Command, deps Deps, info VersionInfo) error {
	flags := cmd.Flags()
	check, _ := flags.GetBool("check")
	yes, _ := flags.GetBool("yes")
	version, _ := flags.GetString("version")
	out := cmd.OutOrStdout()

	exe := deps.exePath()
	if update.BrewManaged(exe, deps.lookPath(), deps.BrewPrefix) {
		fmt.Fprintln(out, "lead is brew-managed; run: brew upgrade kuwa72/tap/lead")
		return nil
	}

	ctx := cmd.Context()
	if version == "" {
		latest, err := deps.gh().LatestReleaseTag(ctx, update.UpstreamRepo)
		if err != nil {
			return fmt.Errorf("latest release: %w", err)
		}
		version = latest
	}
	avail := update.CompareVersions(info.Version, version) < 0
	if check {
		if avail {
			fmt.Fprintf(out, "Update available: %s -> %s\n", info.Version, version)
			return errUpdateAvailable
		}
		fmt.Fprintf(out, "up to date: %s\n", info.Version)
		return nil
	}
	if !avail {
		fmt.Fprintf(out, "up to date: %s\n", info.Version)
		return nil
	}
	fmt.Fprintf(out, "Updating lead %s -> %s ...\n", info.Version, version)
	if !yes && !promptConfirm(deps.stdin(), fmt.Sprintf("Replace %s with %s? [y/N] ", exe, version)) {
		fmt.Fprintln(out, "aborted: no changes")
		return nil
	}
	if err := update.Replace(cmd.Context(), update.Options{Version: version, ExePath: exe}); err != nil {
		return err
	}
	fmt.Fprintf(out, "Installed lead %s to %s\n", version, exe)
	return nil
}

var errUpdateAvailable = errors.New("update available")

func promptConfirm(stdin io.Reader, question string) bool {
	if stdin == nil {
		return false
	}
	var ans string
	if _, err := fmt.Fscanln(stdin, &ans); err != nil {
		return false
	}
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "y" || ans == "yes"
}

// defaultSocketDir prefers the runtime dir, else the state file's dir.
func defaultSocketDir(stateFile string) string {
	if r := os.Getenv("XDG_RUNTIME_DIR"); r != "" {
		return r
	}
	return filepath.Dir(stateFile)
}

// resolveSocket picks the socket path: --socket, --session
// (lead-<session>.sock), or the default lead.sock.
func resolveSocket(cmd *cobra.Command, deps Deps) (string, error) {
	if sock, _ := cmd.Flags().GetString("socket"); sock != "" {
		return sock, nil
	}
	session, _ := cmd.Flags().GetString("session")
	name := "lead.sock"
	if session != "" {
		if strings.ContainsAny(session, "/\\") {
			return "", fmt.Errorf("invalid session %q", session)
		}
		name = "lead-" + session + ".sock"
	}
	return filepath.Join(defaultSocketDir(deps.stateFile()), name), nil
}

// runServer implements `lead server`: listen until SIGINT/SIGTERM.
func runServer(cmd *cobra.Command, deps Deps, info VersionInfo) error {
	sock, err := resolveSocket(cmd, deps)
	if err != nil {
		return err
	}
	cwd, _ := deps.workDir()
	srv, err := server.Listen(sock, server.Deps{
		Gh: deps.gh(), Git: deps.gitRunner(), StateFile: deps.stateFile(),
		WorkDir: cwd, Version: info.Version,
	})
	if err != nil {
		return err
	}
	defer srv.Close()
	fmt.Fprintf(cmd.OutOrStdout(), "serving on %s (Ctrl-C to stop)\n", sock)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		srv.Close()
	}()
	if err := srv.Serve(); err != nil && !isClosedConn(err) {
		return err
	}
	return nil
}

func isClosedConn(err error) bool {
	return err != nil && strings.Contains(err.Error(), "use of closed network connection")
}

// runAPICall implements `lead api snapshot|call`: thin client over the socket.
func runAPICall(cmd *cobra.Command, deps Deps, op, rawArgs string) error {
	sock, err := resolveSocket(cmd, deps)
	if err != nil {
		return err
	}
	var args any
	if rawArgs != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return fmt.Errorf("invalid --args JSON: %w", err)
		}
	}
	data, err := server.Call(sock, op, args)
	if err != nil {
		return err
	}
	var pretty bytes.Buffer
	out := cmd.OutOrStdout()
	if err := json.Indent(&pretty, data, "", "  "); err != nil {
		fmt.Fprintln(out, string(data))
		return nil
	}
	fmt.Fprintln(out, pretty.String())
	return nil
}

func runFinish(cmd *cobra.Command, deps Deps, raw string) error {
	number, err := strconv.Atoi(raw)
	if err != nil || number <= 0 {
		return fmt.Errorf("invalid issue number %q", raw)
	}
	flags := cmd.Flags()
	pr, _ := flags.GetInt("pr")
	part, _ := flags.GetString("part")
	merge, _ := flags.GetBool("merge")
	overrideGuardrail, _ := flags.GetBool("override-guardrail")
	closeIssue, _ := flags.GetBool("close")
	noClose, _ := flags.GetBool("no-close")
	comment, _ := flags.GetString("comment")
	outcome, _ := flags.GetString("outcome")
	policy, _ := flags.GetString("merge-policy")
	timeout, _ := flags.GetDuration("timeout")
	interval, _ := flags.GetDuration("poll-interval")
	workDir, err := deps.workDir()
	if err != nil {
		return err
	}
	repoCfg, _, err := deps.loadRepoConfig(workDir)
	if err != nil {
		return err
	}

	// The post-merge smoke needs a real repository (worktree add); CLI
	// wiring tests that use a temp dir opt out with LEAD_TEST_SKIP_POSTMERGE.
	var postMerge *finish.PostMergeOptions
	if os.Getenv("LEAD_TEST_SKIP_POSTMERGE") == "" {
		pm, err := postMergeOptions(deps, 0)
		if err != nil {
			return err
		}
		postMerge = &pm
	}
	res, err := finish.Run(cmd.Context(), deps.gh(), &state.Store{Path: deps.stateFile()}, number, finish.Options{
		PR: pr, Part: part, Merge: merge, Close: closeIssue, NoClose: noClose,
		Comment: comment, Outcome: outcome, MergePolicy: policy,
		LedgerPath:        ledger.Path(deps.stateFile()),
		OverrideGuardrail: overrideGuardrail,
		ProtectedPaths:    repoCfg.ProtectedPaths,
		HighRiskPaths:     repoCfg.HighRiskPaths,
		MaxAutoMergeFiles: repoCfg.MaxDiffFiles,
		MaxAutoMergeLines: repoCfg.MaxDiffLines,
		Git:               deps.gitRunner(), WorkDir: workDir,
		Timeout: timeout, PollInterval: interval,
		PostMerge: postMerge,
	})
	if res.Message != "" {
		fmt.Fprintln(cmd.OutOrStdout(), res.Message)
	}
	return err
}

// postMergeOptions builds PostMergeOptions using LEAD_TEST_POSTMERGE_SMOKE when
// set, otherwise wiring the configured headless review/smoke agent.
func postMergeOptions(deps Deps, timeout time.Duration) (finish.PostMergeOptions, error) {
	opts := finish.PostMergeOptions{
		Smoke:   postMergeSmoke(),
		LogDir:  filepath.Join(filepath.Dir(deps.stateFile()), "logs"),
		Timeout: timeout,
	}
	if opts.Smoke != nil {
		return opts, nil
	}
	cfg, err := deps.headlessConfig()
	if err != nil {
		return finish.PostMergeOptions{}, err
	}
	stallTimeout, err := cfg.StallTimeoutOr(dispatch.DefaultStuckAfter)
	if err != nil {
		return finish.PostMergeOptions{}, err
	}
	maxRuntime, err := cfg.MaxRuntimeOr(dispatch.DefaultMaxRuntime)
	if err != nil {
		return finish.PostMergeOptions{}, err
	}
	opts.Agent = deps.specAgent(stallTimeout, maxRuntime, cfg.FallbackAgents()...)
	opts.AgentName = cfg.ReviewAgent()
	return opts, nil
}

// postMergeSmoke returns the smoke override for LEAD_TEST_POSTMERGE_SMOKE
// (headless shell tests); nil means finish.AgentSmoke.
func postMergeSmoke() func(context.Context, string) error {
	raw := os.Getenv("LEAD_TEST_POSTMERGE_SMOKE")
	if raw == "" {
		return nil
	}
	return func(ctx context.Context, dir string) error {
		cmd := exec.CommandContext(ctx, "sh", "-c", raw)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("smoke %q: %w: %s", raw, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}

// runPostmerge implements `lead postmerge <issue>`: re-run the post-merge
// smoke for the issue's merged PR (issue #275).
func runPostmerge(cmd *cobra.Command, deps Deps, raw string) error {
	number, err := strconv.Atoi(raw)
	if err != nil || number <= 0 {
		return fmt.Errorf("invalid issue number %q", raw)
	}
	pr, _ := cmd.Flags().GetInt("pr")
	timeout, _ := cmd.Flags().GetDuration("timeout")
	workDir, err := deps.workDir()
	if err != nil {
		return err
	}
	store := &state.Store{Path: deps.stateFile()}
	w, ok, err := store.Get(number, "")
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no workflow for #%d; run `lead run %d` first", number, number)
	}
	if pr == 0 {
		for _, p := range w.PullRequests {
			if p.Status == "merged" {
				pr = p.Number
			}
		}
		if pr == 0 && len(w.PullRequests) > 0 {
			pr = w.PullRequests[len(w.PullRequests)-1].Number
		}
	}
	if pr == 0 {
		return fmt.Errorf("no PR recorded for #%d; pass --pr", number)
	}

	started := time.Now()
	pm, err := postMergeOptions(deps, timeout)
	if err != nil {
		return err
	}
	pm.Issue = number
	pm.PR = pr
	pm.WorkDir = workDir
	pm.Git = deps.gitRunner()
	pm.Repo = git.RepoSlug(w.Repository)
	res, err := finish.PostMerge(cmd.Context(), deps.gh(), pm)
	if res.Message != "" {
		fmt.Fprintln(cmd.OutOrStdout(), res.Message)
	}
	if err != nil && res.SmokeFailed && w.Status != state.StatusClosed {
		w.Status = state.StatusBlocked
		w.PostMergeFailed = true
		w.PostMergeIncident = res.Incident
		w.PostMergeRevertOf = res.RevertOf
		if uerr := store.Upsert(w); uerr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "postmerge: state: %v\n", uerr)
		}
	}
	// A later success proves main is healthy again: return the issue to the
	// queue instead of leaving it blocked forever (issue #275 F7).
	if res.Passed && w.PostMergeFailed {
		w.PostMergeFailed = false
		w.PostMergeIncident = 0
		w.PostMergeRevertOf = ""
		if w.Status == state.StatusBlocked {
			w.Status = state.StatusInProgress
		}
		if uerr := store.Upsert(w); uerr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "postmerge: state: %v\n", uerr)
		}
		if w.Status != state.StatusClosed {
			_ = deps.gh().IssueRemoveLabel(cmd.Context(), number, inbox.LabelBlocked)
			_ = deps.gh().IssueAddLabel(cmd.Context(), number, inbox.LabelReady)
			_ = deps.gh().IssueComment(cmd.Context(), number, "postmerge: 再実行が成功しました。ready に戻しました。")
		}
	}
	if res.Passed || res.SmokeFailed {
		outcome := ledger.OutcomeCompleted
		failureReason := ""
		if res.SmokeFailed {
			outcome = ledger.OutcomePostMergeFailed
			failureReason = ledger.FailurePostMergeRevert
		}
		if aerr := ledger.Append(ledger.Path(deps.stateFile()), ledger.Record{
			Repo:  git.RepoSlug(w.Repository),
			Issue: number, Phase: ledger.PhaseMerge, PR: pr,
			StartedAt: started, EndedAt: time.Now(),
			Outcome: outcome, RevertOf: res.RevertOf, FailureReason: failureReason,
		}); aerr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "postmerge: ledger: %v\n", aerr)
		}
	}
	return err
}

// runReview implements `lead review <pr>` (issue #246): resolve the reviewer
// agent from the shared config, run the read-only review, publish the
// verdict, and exit 1 for needs-work (or an unusable verdict).
func runReview(cmd *cobra.Command, deps Deps, raw string) error {
	pr, err := strconv.Atoi(raw)
	if err != nil || pr <= 0 {
		return fmt.Errorf("invalid PR number %q", raw)
	}
	issueNumber, _ := cmd.Flags().GetInt("issue")
	agentName, _ := cmd.Flags().GetString("agent")

	cfg, err := deps.headlessConfig()
	if err != nil {
		return err
	}
	stallTimeout, err := cfg.StallTimeoutOr(dispatch.DefaultStuckAfter)
	if err != nil {
		return err
	}
	maxRuntime, err := cfg.MaxRuntimeOr(dispatch.DefaultMaxRuntime)
	if err != nil {
		return err
	}
	workDir, err := deps.workDir()
	if err != nil {
		return err
	}
	repoCfg, _, err := deps.loadRepoConfig(workDir)
	if err != nil {
		return err
	}
	scenarioTimeout, err := repoCfg.ScenarioTimeoutDuration()
	if err != nil {
		return err
	}
	if agentName == "" {
		agentName = repoCfg.ReviewAgent()
	}
	if agentName == "" {
		agentName = cfg.ReviewAgent()
	}
	if agentName == "" {
		agentName = repoCfg.ImplAgent()
	}

	r := &review.Runner{
		Gh:            deps.gh(),
		Agent:         deps.readOnlySpecAgent(stallTimeout, maxRuntime, cfg.FallbackAgents()...),
		ScenarioAgent: deps.specAgent(stallTimeout, maxRuntime, cfg.FallbackAgents()...),
		Git:           deps.gitRunner(),
		Opts: review.Options{
			PR:              pr,
			Issue:           issueNumber,
			Agent:           agentName,
			LogDir:          filepath.Join(filepath.Dir(deps.stateFile()), "logs"),
			WorkDir:         workDir,
			Repository:      deps.gitRunner().OriginURL(workDir),
			RepoSlug:        git.RepoSlug(deps.gitRunner().OriginURL(workDir)),
			StateDir:        filepath.Dir(deps.stateFile()),
			ScenarioTimeout: scenarioTimeout,
		},
	}
	res, err := r.Review(cmd.Context())
	if res.Message != "" {
		fmt.Fprintln(cmd.OutOrStdout(), res.Message)
	}
	if err != nil {
		return err
	}
	if !res.Passed {
		return fmt.Errorf("%w (PR #%d; see the PR comment)", review.ErrNeedsWork, pr)
	}
	return nil
}

// runLand implements `lead land <issue>` (issue #298): the orchestrator's
// landing station. Review first; finish only when the review passed. The two
// steps are separate CLI processes so this stays a thin, testable seam
// (LEAD_LAND_BIN replaces the binary in tests).
func runLand(cmd *cobra.Command, deps Deps, raw string) error {
	issue, err := strconv.Atoi(raw)
	if err != nil || issue <= 0 {
		return fmt.Errorf("land: invalid issue number %q", raw)
	}
	pr, _ := cmd.Flags().GetInt("pr")
	if pr < 0 {
		return fmt.Errorf("land: --pr must not be negative, got %d", pr)
	}
	if pr == 0 {
		w, ok, err := (&state.Store{Path: deps.stateFile()}).Get(issue, "")
		if err != nil {
			return fmt.Errorf("land: %w", err)
		}
		if !ok || w.Branch == "" {
			return fmt.Errorf("land: no workflow for #%d; pass --pr", issue)
		}
		pr, err = deps.gh().PrNumberForBranch(cmd.Context(), w.Branch)
		if err != nil {
			return fmt.Errorf("land: PR for %s: %w", w.Branch, err)
		}
		if pr == 0 {
			return fmt.Errorf("land: no open PR for %s; pass --pr", w.Branch)
		}
	}
	bin := os.Getenv("LEAD_LAND_BIN")
	if bin == "" {
		bin, err = os.Executable()
		if err != nil {
			return fmt.Errorf("land: %w", err)
		}
	}
	workDir, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("land: working directory: %w", err)
	}
	if _, _, err := deps.loadRepoConfig(workDir); err != nil {
		return fmt.Errorf("land: %w", err)
	}
	stateDir := filepath.Dir(deps.stateFile())
	landLock, err := dispatch.AcquireLandLock(cmd.Context(), stateDir, deps.dispatchRepoKey(workDir))
	if err != nil {
		return fmt.Errorf("land: lock: %w", err)
	}
	defer func() { _ = landLock.Release() }()

	defer func() { _ = landing.Clear(stateDir, issue) }()
	landingStart := time.Now()
	writeLanding := func(stage string) {
		_ = landing.Write(stateDir, landing.State{
			Issue: issue, PR: pr, Stage: stage, PID: os.Getpid(), StartedAt: landingStart,
		})
	}
	writeLanding(landing.StageCI)
	run := func(args ...string) error {
		c := exec.CommandContext(cmd.Context(), bin, args...)
		c.Dir = workDir
		c.Stdout, c.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
		if err := c.Run(); err != nil {
			return fmt.Errorf("land: %s: %w", strings.Join(args, " "), err)
		}
		return nil
	}
	// Review reads the CI result; wait for it before asking for a verdict.
	// Tests use a fake lead binary and set LEAD_TEST_SKIP_LAND_CI.
	if os.Getenv("LEAD_TEST_SKIP_LAND_CI") == "" {
		store := &state.Store{Path: deps.stateFile()}
		pmGit, _ := deps.gitRunner().(finish.PostMergeGit)
		prepOpts := finish.Options{Git: pmGit, WorkDir: workDir}
		if _, err := finish.PrepareLandingPR(cmd.Context(), deps.gh(), store, issue, pr, prepOpts); err != nil {
			return fmt.Errorf("land: prepare: %w", err)
		}
		if err := finish.WaitChecksInDir(cmd.Context(), deps.gh(), pr, workDir, finish.DefaultTimeout, finish.DefaultPollInterval, nil); err != nil {
			if errors.Is(err, finish.ErrMergeConflict) {
				if _, rerr := finish.PrepareLandingPR(cmd.Context(), deps.gh(), store, issue, pr, prepOpts); rerr != nil {
					return fmt.Errorf("land: prepare: %w", rerr)
				}
				if cerr := finish.WaitChecksInDir(cmd.Context(), deps.gh(), pr, workDir, finish.DefaultTimeout, finish.DefaultPollInterval, nil); cerr != nil {
					return fmt.Errorf("land: CI: %w", cerr)
				}
			} else {
				return fmt.Errorf("land: CI: %w", err)
			}
		}
	}
	writeLanding(landing.StageReview)
	if err := run("review", strconv.Itoa(pr), "--issue", strconv.Itoa(issue)); err != nil {
		return err
	}
	writeLanding(landing.StageFinish)
	if err := run("finish", strconv.Itoa(issue), "--merge", "--pr", strconv.Itoa(pr)); err != nil {
		return err
	}
	// finish exits 0 on a pause (scenario/protected path). For the dispatcher
	// that is a failed landing, not a success: leave the issue open and say so
	// so the cause reaches the retry/blocked comment.
	iss, err := deps.gh().View(cmd.Context(), issue)
	if err != nil {
		return fmt.Errorf("land: re-check #%d: %w", issue, err)
	}
	if !strings.EqualFold(iss.State, "CLOSED") {
		return fmt.Errorf("land: #%d is still open after finish (see the issue comment for the pause reason)", issue)
	}
	return nil
}

// runScenarioAdd stores one scenario outside the repository (issue #276).
func runScenarioAdd(cmd *cobra.Command, deps Deps, raw string) error {
	issue, err := strconv.Atoi(raw)
	if err != nil || issue <= 0 {
		return fmt.Errorf("lead scenario add: invalid issue number %q", raw)
	}
	file, _ := cmd.Flags().GetString("file")
	var body []byte
	switch {
	case file == "-":
		body, err = io.ReadAll(deps.stdin())
	case file != "":
		body, err = os.ReadFile(file)
	default:
		if f, ok := deps.stdin().(*os.File); ok && isTerminal(f) {
			return errors.New("lead scenario add: pass --file <path> or pipe the scenario on stdin")
		}
		body, err = io.ReadAll(deps.stdin())
	}
	if err != nil {
		return fmt.Errorf("lead scenario add: %w", err)
	}
	if len(scenario.Parse(string(body)).Steps) == 0 {
		return errors.New("lead scenario add: no steps found under ## Steps")
	}
	path := scenario.Path(filepath.Dir(deps.stateFile()), deps.repoSlug(), issue)
	if err := scenario.Save(path, string(body)); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "saved scenario #%d: %s\n", issue, path)
	return nil
}

// runScenarioList prints the repository's saved scenarios.
func runScenarioList(cmd *cobra.Command, deps Deps) error {
	entries, err := scenario.List(filepath.Dir(deps.stateFile()), deps.repoSlug())
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "no scenarios")
		return nil
	}
	for _, e := range entries {
		fmt.Fprintf(cmd.OutOrStdout(), "#%d\t%s\n", e.Issue, e.Path)
	}
	return nil
}

// runScenarioRun generates throwaway tests from the stored scenario and
// executes them in the PR-head worktree.
func runScenarioRun(cmd *cobra.Command, deps Deps, raw string) error {
	issue, err := strconv.Atoi(raw)
	if err != nil || issue <= 0 {
		return fmt.Errorf("lead scenario run: invalid issue number %q", raw)
	}
	scenarioPath := scenario.Path(filepath.Dir(deps.stateFile()), deps.repoSlug(), issue)
	// Resolve 0/0 before reading the agent config: an unconfigured issue must
	// not fail on an unrelated corrupt inbox-config.json.
	body, loadErr := scenario.Load(scenarioPath)
	if loadErr != nil && !os.IsNotExist(loadErr) {
		return fmt.Errorf("lead scenario run: %w", loadErr)
	}
	if os.IsNotExist(loadErr) || len(scenario.Parse(body).Steps) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "scenarios: 0/0")
		return nil
	}
	agentName, _ := cmd.Flags().GetString("agent")
	if agentName == "" {
		agentName = deps.configuredImplAgent()
	}
	worktree, _ := cmd.Flags().GetString("worktree")
	if worktree == "" {
		if worktree, err = deps.workDir(); err != nil {
			return fmt.Errorf("lead scenario run: %w", err)
		}
	}
	timeout, _ := cmd.Flags().GetDuration("timeout")
	cfg, err := deps.headlessConfig()
	if err != nil {
		return err
	}
	stallTimeout, err := cfg.StallTimeoutOr(dispatch.DefaultStuckAfter)
	if err != nil {
		return err
	}
	maxRuntime, err := cfg.MaxRuntimeOr(dispatch.DefaultMaxRuntime)
	if err != nil {
		return err
	}
	r := &scenario.Runner{
		Agent: deps.specAgent(stallTimeout, maxRuntime, cfg.FallbackAgents()...),
		Opts: scenario.Options{
			Issue:        issue,
			ScenarioPath: scenarioPath,
			WorkDir:      worktree,
			Agent:        agentName,
			LogDir:       filepath.Join(filepath.Dir(deps.stateFile()), "logs"),
			ExecTimeout:  timeout,
		},
	}
	res, err := r.Run(cmd.Context())
	if err != nil {
		return err
	}
	for _, s := range res.Steps {
		fmt.Fprintf(cmd.OutOrStdout(), "SCENARIO %d: %s\n", s.Number, s.Verdict)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "scenarios: %s\n", res.Score())
	if res.Passed < res.Total {
		return fmt.Errorf("%w (%s)", scenario.ErrScenariosFailed, res.Score())
	}
	return nil
}

type worktreePruner interface {
	WorktreePrune(repoDir string) error
}

// runClean implements `lead clean <number>`: safely remove the recorded
// worktree (guarded by the git adapter, or prune metadata if the directory
// is already gone), clear any landing state, and delete the state record.
// Missing records or already-gone worktrees succeed (idempotent).
func runClean(cmd *cobra.Command, deps Deps, raw string) error {
	number, err := strconv.Atoi(raw)
	if err != nil || number <= 0 {
		return fmt.Errorf("invalid issue number %q", raw)
	}
	part, _ := cmd.Flags().GetString("part")
	stateFile := deps.stateFile()
	stateDir := filepath.Dir(stateFile)
	store := &state.Store{Path: stateFile}
	w, ok, err := store.Get(number, part)
	if err != nil {
		return err
	}
	_, landingStatErr := os.Stat(landing.Path(stateDir, number))
	hasLanding := landingStatErr == nil
	if hasLanding {
		if err := landing.Clear(stateDir, number); err != nil {
			return fmt.Errorf("clean #%d: %w", number, err)
		}
	}
	if !ok {
		if hasLanding {
			fmt.Fprintf(cmd.OutOrStdout(), "cleaned #%d (landing)\n", number)
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "no workflow for #%d (nothing to do)\n", number)
		}
		return nil
	}
	if w.Worktree != "" {
		g := deps.gitRunner()
		if _, statErr := os.Stat(w.Worktree); statErr == nil {
			repoRoot, rootErr := g.RepoRoot(w.Worktree)
			if rootErr != nil {
				return fmt.Errorf("clean #%d: %w", number, rootErr)
			}
			if rmErr := g.WorktreeRemove(repoRoot, w.Worktree, false); rmErr != nil {
				return fmt.Errorf("clean #%d: %w", number, rmErr)
			}
		} else if os.IsNotExist(statErr) {
			if pruner, ok := g.(worktreePruner); ok {
				if cwd, derr := deps.workDir(); derr == nil {
					if repoRoot, rootErr := g.RepoRoot(cwd); rootErr == nil {
						if pruneErr := pruner.WorktreePrune(repoRoot); pruneErr != nil {
							return fmt.Errorf("clean #%d: %w", number, pruneErr)
						}
					}
				}
			}
		}
	}
	if _, err := store.Delete(number, part); err != nil {
		return fmt.Errorf("clean #%d: %w", number, err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "cleaned #%d (%s)\n", number, w.Branch)
	return nil
}

// runStop implements `lead stop <issue-number>` (issue #185): terminate
// the running agent via the dispatcher (kill process group, remove the
// worktree, comment the interruption, delete the state record).
func runStop(cmd *cobra.Command, deps Deps, raw string) error {
	number, err := strconv.Atoi(raw)
	if err != nil || number <= 0 {
		return fmt.Errorf("invalid issue number %q", raw)
	}
	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	d := &dispatch.Dispatcher{
		Gh:    deps.gh(),
		Git:   deps.gitRunner(),
		Store: &state.Store{Path: deps.stateFile()},
		Opts:  dispatch.Options{WorkDir: cwd},
	}
	if err := d.Stop(cmd.Context(), number); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "stopped #%d\n", number)
	return nil
}

// gitPathRunner is the optional git capability that resolves a file inside
// the repository's git dir (info/exclude, issue #232). Fakes without it
// simply skip generated-path ignore handling.
type gitPathRunner interface {
	GitPath(dir, name string) (string, error)
}

// gitExcludePath resolves the repository's shared git exclude file, or ""
// when the git implementation cannot resolve it.
func gitExcludePath(g GitRunner, dir string) string {
	r, ok := g.(gitPathRunner)
	if !ok {
		return ""
	}
	p, err := r.GitPath(dir, "info/exclude")
	if err != nil {
		return ""
	}
	return p
}

// runEnable implements `lead enable` (issue #169): repository-oriented
// agent configuration (lead-flow skill + AGENTS.md managed block).
// Operates only on the repository, never on $HOME. Applies by default
// after approval; --dry-run previews, --check verifies
// (removal lives in `lead disable`).
func runEnable(cmd *cobra.Command, deps Deps) error {
	flags := cmd.Flags()
	dryRun, _ := flags.GetBool("dry-run")
	check, _ := flags.GetBool("check")
	yes, _ := flags.GetBool("yes")

	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("enable: %w", err)
	}
	repoRoot, err := deps.gitRunner().RepoRoot(cwd)
	if err != nil {
		return fmt.Errorf("enable: project root: %w", err)
	}

	rep, err := projinit.Run(projinit.Options{
		Root:        repoRoot,
		DryRun:      dryRun,
		Check:       check,
		Yes:         yes,
		Stdin:       deps.stdin(),
		Gh:          deps.gh(),
		Protection:  deps.gh(),
		Repo:        deps.repoSlug(),
		Agent:       deps.configuredAgent(),
		LookPath:    deps.LookPath,
		ExcludePath: gitExcludePath(deps.gitRunner(), repoRoot),
	})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	for _, line := range rep.Lines {
		fmt.Fprintln(out, line)
	}
	if check && !rep.Complete {
		if hasMissingLabel(rep.Lines) {
			return errors.New("required issue labels missing (see report above)")
		}
		return errors.New("lead-flow not installed")
	}
	if rep.Changed {
		fmt.Fprintln(out, "Next: run `lead doctor --offline` to verify your environment")
	}
	return nil
}

// runDisable implements `lead disable` (issue #176): remove the managed
// skill files and the AGENTS.md block installed by `lead enable`.
// Repository issue labels are kept.
func runDisable(cmd *cobra.Command, deps Deps) error {
	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("disable: %w", err)
	}
	repoRoot, err := deps.gitRunner().RepoRoot(cwd)
	if err != nil {
		return fmt.Errorf("disable: project root: %w", err)
	}

	rep, err := projinit.Run(projinit.Options{
		Root:        repoRoot,
		Uninstall:   true,
		ExcludePath: gitExcludePath(deps.gitRunner(), repoRoot),
	})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	for _, line := range rep.Lines {
		fmt.Fprintln(out, line)
	}
	return nil
}

// hasMissingLabel reports whether an enable report lists a required
// issue label as missing (issue #172).
func hasMissingLabel(lines []string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, "label/") && strings.HasSuffix(l, ": missing") {
			return true
		}
	}
	return false
}

func runLgtm(cmd *cobra.Command, deps Deps, raw string) error {
	number, err := strconv.Atoi(raw)
	if err != nil || number <= 0 {
		return fmt.Errorf("invalid issue number %q", raw)
	}
	ctx := cmd.Context()
	gh := deps.gh()
	if err := gh.IssueAddLabel(ctx, number, "lgtm"); err != nil {
		return fmt.Errorf("lgtm #%d: add label: %w", number, err)
	}
	// Also remove needs-review if present
	_ = gh.IssueRemoveLabel(ctx, number, "needs-review")
	comment := "LGTM"
	if err := gh.IssueComment(ctx, number, comment); err != nil {
		return fmt.Errorf("lgtm #%d: comment: %w", number, err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "approved #%d with lgtm\n", number)
	return nil
}

func runUnlgtm(cmd *cobra.Command, deps Deps, raw string) error {
	number, err := strconv.Atoi(raw)
	if err != nil || number <= 0 {
		return fmt.Errorf("invalid issue number %q", raw)
	}
	ctx := cmd.Context()
	gh := deps.gh()
	if err := gh.IssueRemoveLabel(ctx, number, "lgtm"); err != nil {
		return fmt.Errorf("unlgtm #%d: remove label: %w", number, err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "removed lgtm from #%d\n", number)
	return nil
}

func runBootstrap(cmd *cobra.Command, deps Deps, args []string) error {
	cwd, err := deps.workDir()
	if err != nil {
		return fmt.Errorf("bootstrap: working directory: %w", err)
	}
	agentFlag, _ := cmd.Flags().GetString("agent")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if agentFlag == "" {
		if cfg, err := deps.headlessConfig(); err == nil {
			agentFlag = cfg.ImplAgent()
		}
	}
	var goal string
	if len(args) > 0 {
		goal = args[0]
	}
	st := bootstrap.Inspect(cwd, deps.gitRunner())
	targetDir := st.WorkDir()
	return bootstrap.Run(cmd.Context(), bootstrap.Options{
		Dir:      targetDir,
		Goal:     goal,
		Agent:    agentFlag,
		DryRun:   dryRun,
		Git:      deps.gitRunner(),
		Launcher: newAgentLauncher(deps, cmd, targetDir),
		Out:      cmd.OutOrStdout(),
	})
}

func newAgentLauncher(deps Deps, cmd *cobra.Command, dir string) *agent.Launcher {
	return &agent.Launcher{
		LookPath: deps.LookPath,
		Stdin:    deps.stdin(),
		Stdout:   cmd.OutOrStdout(),
		Stderr:   cmd.ErrOrStderr(),
		Dir:      dir,
	}
}

func confirmBootstrap(r io.Reader, out io.Writer, st bootstrap.Status) (bool, error) {
	if !st.InGitRepo {
		fmt.Fprint(out, "このディレクトリは git 管理外です (`lead bootstrap`)。0→1 で立ち上げますか？ [Y/n] ")
	} else {
		fmt.Fprint(out, "GitHub `origin` リモートが未設定です (`lead bootstrap`)。0→1 で立ち上げますか？ [Y/n] ")
	}
	line, eof, err := readSingleLine(r)
	if err != nil {
		return false, fmt.Errorf("bootstrap: read confirmation: %w", err)
	}
	if eof && len(line) == 0 {
		return false, nil
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "" || ans == "y" || ans == "yes", nil
}

// readSingleLine reads up to '\n' one byte at a time so remaining stdin bytes
// are preserved untouched for the spawned interactive agent process.
func readSingleLine(r io.Reader) (string, bool, error) {
	var buf []byte
	var b [1]byte
	for {
		n, err := r.Read(b[:])
		if n > 0 {
			if b[0] == '\n' {
				return string(buf), false, nil
			}
			if b[0] != '\r' {
				buf = append(buf, b[0])
			}
		}
		if err != nil {
			if err == io.EOF {
				return string(buf), true, nil
			}
			return string(buf), false, err
		}
	}
}
