// Package agent implements ports.AgentLauncher: direct (inline) execution
// of coding agents, plus agent resolution and reviewable command strings.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/kuwa72/lead-cli/internal/ports"
)

// DefaultAgent is the standard agent (legacy bin/hgf DEFAULT_AGENT).
const DefaultAgent = "agy"

// DefaultPrintTimeout is the --print-timeout lead passes to agy in headless
// mode. It is a backstop only: since issue #215 lead's own stall watchdog
// (watchdog.StuckReason over the log file) decides when a run ends, so the
// flag must never fire first. agy's own default (5m) truncated spec turns
// and made `lead say` end with empty output (issue #204).
const DefaultPrintTimeout = 24 * time.Hour

// KnownAgents lists the agents lead can dispatch to
// (docs/design.md §4 plus legacy bin/hgf options).
var KnownAgents = []string{"agy", "claude", "codex", "devin", "opencode", "gemini"}

// Resolve maps a requested agent name to the effective one.
// Empty requests fall back to DefaultAgent.
func Resolve(requested string) string {
	if requested == "" {
		return DefaultAgent
	}
	return requested
}

// IsKnown reports whether name is a recognized agent.
func IsKnown(name string) bool {
	for _, known := range KnownAgents {
		if name == known {
			return true
		}
	}
	return false
}

// Argv builds the exec argv for launching agent interactively with prompt.
// Per each CLI's `--help`: agy takes `-i`, devin requires `--` before the
// prompt, opencode takes `--prompt`, and claude/codex/gemini take the prompt
// positionally.
func Argv(agentName, prompt string) []string {
	name := Resolve(agentName)
	switch name {
	case "agy":
		return []string{"-i", prompt}
	case "devin":
		return []string{"--", prompt}
	case "opencode":
		return []string{"--prompt", prompt}
	default:
		return []string{prompt}
	}
}

// ArgvForMode returns the argv (without the binary name) for launching the agent
// in the requested mode (interactive vs batch/dangerous).
func ArgvForMode(agentName, prompt, mode string) ([]string, error) {
	name := Resolve(agentName)
	switch mode {
	case "", "interactive", "safe":
		if !IsKnown(name) {
			return nil, fmt.Errorf("%s: unknown agent", name)
		}
		return Argv(name, prompt), nil
	case "batch", "dangerous", "auto":
		argv, err := HeadlessArgv(name, prompt)
		if err != nil {
			return nil, err
		}
		if len(argv) <= 1 {
			return nil, fmt.Errorf("%s: headless argv too short", name)
		}
		return argv[1:], nil
	default:
		return nil, fmt.Errorf("unknown agent mode %q (supported: interactive, batch, dangerous)", mode)
	}
}

// ErrHeadlessUnsupported reports an agent with no verified headless
// (non-interactive, auto-approve) invocation.
var ErrHeadlessUnsupported = errors.New("agent has no verified headless mode")

// HeadlessArgv builds the full argv (binary first) that runs the agent
// non-interactively with permissions auto-approved and JSONL structured
// output enabled where supported, for `lead dispatch` and write-capable
// headless tasks (docs/rfc-inbox-ux.md §7). Every mapping below was confirmed
// against the CLI's own `--help` on 2026-12-20; do not add entries from memory.
//
//	claude   -p --dangerously-skip-permissions --output-format stream-json --verbose <prompt>
//	         (confirmed: `--print` + `--output-format=stream-json` requires `--verbose`)
//	codex    exec --dangerously-bypass-approvals-and-sandbox --json <prompt>
//	agy      --dangerously-skip-permissions --print-timeout <24h0m0s> --output-format stream-json -p <prompt>
//	         (help: `--print-timeout` "Optional time limit for print mode"; lead passes
//	         DefaultPrintTimeout as a backstop — the stall watchdog ends runs first,
//	         see issues #204, #215.
//	         The prompt must directly follow -p: since agy 1.4.7 -p/--print
//	         consumes the next token as the prompt value, so `--output-format`
//	         and all other flags must precede `-p` — issue #239)
//	gemini   -y -o stream-json -p <prompt>
//	         (help: `-p/--prompt` runs in non-interactive headless mode,
//	         `-y/--yolo` auto-accepts all actions, `-o stream-json` emits JSONL)
//	opencode run --auto --format json <prompt>
//	devin    --permission-mode dangerous -p <prompt>
//	         (help: `--permission-mode` "dangerous" auto-approves all tools;
//	         `-p/--print [<PROMPT>]` non-interactive; devin has no JSONL flag)
func HeadlessArgv(agentName, prompt string) ([]string, error) {
	name := Resolve(agentName)
	switch name {
	case "claude":
		return []string{"claude", "-p", "--dangerously-skip-permissions", "--output-format", "stream-json", "--verbose", prompt}, nil
	case "codex":
		return []string{"codex", "exec", "--dangerously-bypass-approvals-and-sandbox", "--json", prompt}, nil
	case "agy":
		return []string{"agy", "--dangerously-skip-permissions", "--print-timeout", DefaultPrintTimeout.String(), "--output-format", "stream-json", "-p", prompt}, nil
	case "gemini":
		return []string{"gemini", "-y", "-o", "stream-json", "-p", prompt}, nil
	case "opencode":
		return []string{"opencode", "run", "--auto", "--format", "json", prompt}, nil
	case "devin":
		return []string{"devin", "--permission-mode", "dangerous", "-p", prompt}, nil
	}
	return nil, fmt.Errorf("%s: %w", name, ErrHeadlessUnsupported)
}

// ReadOnlyArgv builds the full argv (binary first) that runs the agent
// non-interactively in read-only / plan mode with JSONL structured output
// enabled where supported, for `lead say` and `lead review` (issue #348).
// Every mapping was verified against each CLI's `--help` on 2026-12-20:
//
//	claude   -p --permission-mode plan --output-format stream-json --verbose <prompt>
//	codex    exec --sandbox read-only --json <prompt>
//	agy      --mode plan --print-timeout <24h0m0s> --output-format stream-json -p <prompt>
//	gemini   --approval-mode plan -o stream-json -p <prompt>
//	opencode run --agent plan --auto --format json <prompt>
//	         (opencode has no dedicated sandbox flag; `opencode debug agents`
//	         exposes the built-in `plan` agent which explicitly denies `edit`,
//	         combined with `--auto` so non-denied read tools do not block)
//	devin    --permission-mode normal -p <prompt>
//	         (devin has no read-only plan mode and `--sandbox` requires bwrap+socat;
//	         `--permission-mode normal` is the safest non-auto-approving mode)
func ReadOnlyArgv(agentName, prompt string) ([]string, error) {
	name := Resolve(agentName)
	switch name {
	case "claude":
		return []string{"claude", "-p", "--permission-mode", "plan", "--output-format", "stream-json", "--verbose", prompt}, nil
	case "codex":
		return []string{"codex", "exec", "--sandbox", "read-only", "--json", prompt}, nil
	case "agy":
		return []string{"agy", "--mode", "plan", "--print-timeout", DefaultPrintTimeout.String(), "--output-format", "stream-json", "-p", prompt}, nil
	case "gemini":
		return []string{"gemini", "--approval-mode", "plan", "-o", "stream-json", "-p", prompt}, nil
	case "opencode":
		return []string{"opencode", "run", "--agent", "plan", "--auto", "--format", "json", prompt}, nil
	case "devin":
		return []string{"devin", "--permission-mode", "normal", "-p", prompt}, nil
	}
	return nil, fmt.Errorf("%s: %w", name, ErrHeadlessUnsupported)
}

// CommandString builds the shell command string displayed inline for the
// user to run (not auto-sent).
func CommandString(agentName, prompt string) string {
	name := Resolve(agentName)
	return formatCommand(name, Argv(name, prompt))
}

// CommandStringForMode builds the shell command string for launching the agent
// in the requested mode (interactive vs batch/dangerous).
func CommandStringForMode(agentName, prompt, mode string) (string, error) {
	name := Resolve(agentName)
	switch mode {
	case "", "interactive", "safe":
		if !IsKnown(name) {
			return "", fmt.Errorf("%s: unknown agent", name)
		}
		return CommandString(name, prompt), nil
	case "batch", "dangerous", "auto":
		argv, err := HeadlessArgv(name, prompt)
		if err != nil {
			return "", err
		}
		return formatCommand(argv[0], argv[1:]), nil
	default:
		return "", fmt.Errorf("unknown agent mode %q (supported: interactive, batch, dangerous)", mode)
	}
}

func formatCommand(bin string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, bin)
	for i, arg := range args {
		if i == len(args)-1 {
			parts = append(parts, strconv.Quote(arg))
		} else {
			parts = append(parts, arg)
		}
	}
	return strings.Join(parts, " ")
}

// Launcher runs the agent binary directly in the current terminal
// (inline fallback). Zero value is usable.
type Launcher struct {
	// LookPath resolves the agent binary; defaults to exec.LookPath.
	LookPath func(name string) (string, error)
	// Stdin feeds the interactive agent process when non-nil.
	Stdin io.Reader
	// Stdout/Stderr receive the agent's output; nil inherits os.Stdout/os.Stderr.
	Stdout io.Writer
	Stderr io.Writer
	// Dir sets the working directory of the agent command.
	Dir string
}

// New returns a Launcher with defaults.
func New() *Launcher { return &Launcher{} }

var _ ports.AgentLauncher = (*Launcher)(nil)

func (l *Launcher) lookPath() func(string) (string, error) {
	if l.LookPath != nil {
		return l.LookPath
	}
	return exec.LookPath
}

// Launch resolves the agent, verifies its binary is on PATH, and execs it.
// A missing binary yields *ports.BinaryNotFoundError; a failing agent
// propagates its exit status.
func (l *Launcher) Launch(ctx context.Context, agentName string, prompt string) error {
	return l.LaunchForMode(ctx, agentName, prompt, "interactive")
}

// LaunchInDir resolves the agent and execs it in dir with mode-specific flags.
func (l *Launcher) LaunchInDir(ctx context.Context, dir, agentName, prompt, mode string) error {
	cp := *l
	if dir != "" {
		cp.Dir = dir
	}
	return cp.LaunchForMode(ctx, agentName, prompt, mode)
}

// LaunchForMode resolves the agent and execs it with mode-specific flags.
func (l *Launcher) LaunchForMode(ctx context.Context, agentName, prompt, mode string) error {
	name := Resolve(agentName)
	binPath, err := l.lookPath()(name)
	if err != nil {
		return &ports.BinaryNotFoundError{Binary: name}
	}
	if binPath == "" {
		binPath = name
	}
	argv, err := ArgvForMode(name, prompt, mode)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, binPath, argv...)
	if l.Dir != "" {
		cmd.Dir = l.Dir
	}
	if l.Stdin != nil {
		cmd.Stdin = l.Stdin
	}
	if l.Stdout != nil {
		cmd.Stdout = l.Stdout
	} else {
		cmd.Stdout = os.Stdout
	}
	if l.Stderr != nil {
		cmd.Stderr = l.Stderr
	} else {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("agent %s: %w", name, err)
	}
	return nil
}

// IsQuotaError reports whether an agent exit error or log tail indicates an
// API rate limit, quota exhaustion, or service overload (issue #310, #337).
func IsQuotaError(waitErr error, logExcerpt string) bool {
	combined := strings.ToLower(logExcerpt)
	if waitErr != nil {
		combined += "\n" + strings.ToLower(waitErr.Error())
	}
	for _, kw := range []string{
		"rate limit",
		"rate_limit",
		"ratelimit",
		"quota exceeded",
		"quota_exceeded",
		"exceeded your current quota",
		"insufficient_quota",
		"usage limit",
		"too many requests",
		"resource_exhausted",
		"overloaded_error",
		"429 ",
		" 429",
		"http 429",
		"status 429",
	} {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

// IsAuthError reports whether text indicates an authentication or session
// expiration error (401 Unauthorized, expired OAuth session, missing login).
func IsAuthError(text string) bool {
	lower := strings.ToLower(text)
	for _, kw := range []string{
		"401 unauthorized",
		"http 401",
		"status 401",
		"status: 401",
		"oauth session expired",
		"invalid 'authorization' header",
		"invalid authorization header",
		"authentication failed",
		"authentication_error",
		"invalid_api_key",
		"invalid api key",
		"not logged in",
		"login required",
		"please log in",
		"re-authenticate",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// IsFailoverError reports whether text indicates a provider-side quota or
// authentication error where failing over to a fallback agent can recover.
func IsFailoverError(text string) bool {
	return IsQuotaError(nil, text) || IsAuthError(text)
}
