// Package doctor implements `lead doctor`: environment diagnosis with
// required/optional separation (issue #44). See docs/rfc-26-distribution.md
// §6.6. Exit status reflects required items only; optional gaps warn.
package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/kuwa72/lead-cli/internal/adapters/agent"
	"github.com/kuwa72/lead-cli/internal/landing"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/projinit"
	"github.com/kuwa72/lead-cli/internal/setup"
)

// Check is one diagnosis row.
type Check struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	OK       bool   `json:"ok"`
	Detail   string `json:"detail"`
}

// Mark renders the check status: ok, FAIL (required), or -- (optional gap).
func (c Check) Mark() string {
	if c.OK {
		return "ok"
	}
	if c.Required {
		return "FAIL"
	}
	return "--"
}

// Report is the full diagnosis.
type Report struct {
	Checks []Check `json:"checks"`
}

// OK reports whether all required checks pass.
func (r Report) OK() bool {
	for _, c := range r.Checks {
		if c.Required && !c.OK {
			return false
		}
	}
	return true
}

// JSON renders the machine-readable report.
func (r Report) JSON() string {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(raw) + "\n"
}

// Deps injects the diagnosis environment.
type Deps struct {
	Gh       ports.GhClient
	LookPath func(string) (string, error)
	Home     string
	Shell    string // override; "" = detect from $SHELL
	Version  string
	Offline  bool
	// Repo is the "owner/name" of the current repository's origin; ""
	// skips the repository-side checks (issue #67).
	Repo string
	// Root is the local repository root for project-side checks; ""
	// skips them (issue #169). When set, doctor reports whether the
	// repository is enabled via `lead enable` (AGENTS.md managed block).
	Root string
	// StateDir is the lead state directory containing inbox-config.json,
	// locks/, and landing/. Empty skips state-directory diagnostics.
	StateDir string
	// ProcessAlive overrides OS signal-0 liveness checks for stale landing
	// detection in tests. Nil uses processAlive.
	ProcessAlive func(int) bool
	// GenCompletion renders the expected completion script (for drift check).
	GenCompletion func(shell string) (string, error)
}

func (d Deps) lookPath() func(string) (string, error) {
	if d.LookPath != nil {
		return d.LookPath
	}
	return exec.LookPath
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

// Run executes all checks.
func Run(d Deps) Report {
	var rep Report
	ctx := context.Background()

	rep.Checks = append(rep.Checks, Check{
		Name: "lead version", Required: true, OK: d.Version != "",
		Detail: fmt.Sprintf("lead version %s", d.Version),
	})

	if d.Gh == nil {
		rep.Checks = append(rep.Checks, Check{Name: "gh auth", Required: true, Detail: "gh client unavailable"})
	} else if err := d.Gh.AuthStatus(ctx); err != nil {
		rep.Checks = append(rep.Checks, Check{Name: "gh auth", Required: true,
			Detail: fmt.Sprintf("not authenticated (%v); run `gh auth login`", err)})
	} else {
		rep.Checks = append(rep.Checks, Check{Name: "gh auth", Required: true, OK: true, Detail: "authenticated"})
	}

	if d.Offline {
		rep.Checks = append(rep.Checks, Check{Name: "github api", Detail: "skipped (--offline)"})
	} else if d.Gh == nil {
		rep.Checks = append(rep.Checks, Check{Name: "github api", Detail: "gh client unavailable"})
	} else if login, err := d.Gh.ApiUser(ctx); err != nil {
		rep.Checks = append(rep.Checks, Check{Name: "github api", Detail: fmt.Sprintf("unreachable: %v", err)})
	} else {
		rep.Checks = append(rep.Checks, Check{Name: "github api", OK: true, Detail: fmt.Sprintf("reachable as %s", login)})
	}

	var found []string
	for _, name := range agent.KnownAgents {
		if _, err := d.lookPath()(name); err == nil {
			found = append(found, name)
		}
	}
	if len(found) == 0 {
		rep.Checks = append(rep.Checks, Check{Name: "agents", Detail: "none of agy/claude/codex/devin/opencode/gemini on PATH"})
	} else {
		rep.Checks = append(rep.Checks, Check{Name: "agents", OK: true, Detail: fmt.Sprintf("found: %s", strings.Join(found, ", "))})
	}

	rep.Checks = append(rep.Checks, protectionChecks(ctx, d)...)
	rep.Checks = append(rep.Checks, completionCheck(d))
	rep.Checks = append(rep.Checks, keybindingCheck(d))
	if c, ok := projectCheck(d); ok {
		rep.Checks = append(rep.Checks, c)
	}
	if d.StateDir != "" {
		rep.Checks = append(rep.Checks, stateDirChecks(d)...)
	}
	return rep
}

func shellOf(d Deps) (setup.Shell, error) {
	return setup.DetectShell(d.Shell)
}

func completionCheck(d Deps) Check {
	sh, err := shellOf(d)
	if err != nil {
		return Check{Name: "completion", Detail: fmt.Sprintf("shell undetected: %v", err)}
	}
	paths := setup.PathsFor(sh, d.home())
	got, err := os.ReadFile(paths.CompletionFile)
	if err != nil {
		return Check{Name: "completion", Detail: fmt.Sprintf("missing (%s); run `lead setup --write`", paths.CompletionFile)}
	}
	if d.GenCompletion != nil {
		if want, genErr := d.GenCompletion(string(sh)); genErr == nil && string(got) != want {
			return Check{Name: "completion", Detail: fmt.Sprintf("differs (%s); run `lead setup --write`", paths.CompletionFile)}
		}
	}
	return Check{Name: "completion", OK: true, Detail: fmt.Sprintf("placed (%s)", paths.CompletionFile)}
}

func keybindingCheck(d Deps) Check {
	sh, err := shellOf(d)
	if err != nil {
		return Check{Name: "keybinding", Detail: "shell undetected"}
	}
	paths := setup.PathsFor(sh, d.home())
	b, err := os.ReadFile(paths.RCFile)
	if err != nil || !setup.HasBlock(string(b)) {
		return Check{Name: "keybinding", Detail: "no lead block (opt-in via `lead setup --write`)"}
	}
	if strings.Contains(string(b), "C-g") || strings.Contains(string(b), "^G") || strings.Contains(string(b), "\\cg") {
		return Check{Name: "keybinding", OK: true, Detail: "Ctrl-G enabled"}
	}
	return Check{Name: "keybinding", Detail: "block present, keybinding off"}
}

// projectCheck reports whether the repository at d.Root carries the
// `lead enable` managed block (issue #169). ok=false means no block was
// found; the check is optional so a plain checkout never fails doctor.
// The second return is false when Root is unset (check skipped).
func projectCheck(d Deps) (Check, bool) {
	if d.Root == "" {
		return Check{}, false
	}
	path := d.Root + "/AGENTS.md"
	b, err := os.ReadFile(path)
	if err != nil || !projinit.HasBlock(string(b)) {
		return Check{Name: "project",
			Detail: "this repository is not enabled (no lead-flow block in AGENTS.md); run `lead enable`"}, true
	}
	return Check{Name: "project", OK: true, Detail: "enabled (AGENTS.md carries the lead-flow block)"}, true
}

func (d Deps) alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if d.ProcessAlive != nil {
		return d.ProcessAlive(pid)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

func stateDirChecks(d Deps) []Check {
	var checks []Check
	checks = append(checks, inboxConfigChecks(d)...)
	checks = append(checks, locksCheck(d))
	checks = append(checks, landingCheck(d))
	return checks
}

func inboxConfigChecks(d Deps) []Check {
	path := filepath.Join(d.StateDir, "inbox-config.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return []Check{{Name: "inbox-config", OK: true, Detail: fmt.Sprintf("not present (%s; using defaults)", path)}}
	}
	if err != nil {
		return []Check{{Name: "inbox-config", Detail: fmt.Sprintf("unreadable (%s): %v", path, err)}}
	}
	var cfg struct {
		Agent  string `json:"agent"`
		Agents *struct {
			Spec      string   `json:"spec"`
			Impl      string   `json:"impl"`
			Review    string   `json:"review"`
			Fallbacks []string `json:"fallbacks"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return []Check{{Name: "inbox-config", Detail: fmt.Sprintf("invalid JSON (%s): %v", path, err)}}
	}
	checks := []Check{{Name: "inbox-config", OK: true, Detail: fmt.Sprintf("valid (%s)", path)}}

	type roleAgent struct {
		role string
		name string
	}
	var configured []roleAgent
	if cfg.Agent != "" {
		configured = append(configured, roleAgent{"agent", cfg.Agent})
	}
	if cfg.Agents != nil {
		if cfg.Agents.Impl != "" {
			configured = append(configured, roleAgent{"impl", cfg.Agents.Impl})
		}
		if cfg.Agents.Spec != "" {
			configured = append(configured, roleAgent{"spec", cfg.Agents.Spec})
		}
		if cfg.Agents.Review != "" {
			configured = append(configured, roleAgent{"review", cfg.Agents.Review})
		}
		for _, fb := range cfg.Agents.Fallbacks {
			if fb != "" {
				configured = append(configured, roleAgent{"fallback", fb})
			}
		}
	}
	if len(configured) == 0 {
		checks = append(checks, Check{Name: "configured agents", OK: true, Detail: "none configured (using default)"})
		return checks
	}

	lookPath := d.lookPath()
	cached := map[string]bool{}
	var found, missing []string
	for _, ra := range configured {
		ok, seen := cached[ra.name]
		if !seen {
			_, lerr := lookPath(ra.name)
			ok = lerr == nil
			cached[ra.name] = ok
		}
		label := fmt.Sprintf("%s=%s", ra.role, ra.name)
		if ok {
			found = append(found, label)
		} else {
			missing = append(missing, label)
		}
	}
	if len(missing) > 0 {
		checks = append(checks, Check{
			Name:   "configured agents",
			Detail: fmt.Sprintf("missing on PATH: %s", strings.Join(missing, ", ")),
		})
	} else {
		checks = append(checks, Check{
			Name:   "configured agents",
			OK:     true,
			Detail: fmt.Sprintf("all on PATH: %s", strings.Join(found, ", ")),
		})
	}
	return checks
}

func locksCheck(d Deps) Check {
	dir := filepath.Join(d.StateDir, "locks")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return Check{Name: "locks", OK: true, Detail: "no lock files"}
	}
	if err != nil {
		return Check{Name: "locks", Detail: fmt.Sprintf("unreadable (%s): %v", dir, err)}
	}
	active := 0
	var stale []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		f, oerr := os.OpenFile(p, os.O_RDWR, 0)
		if oerr != nil {
			stale = append(stale, e.Name())
			continue
		}
		ferr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if ferr != nil {
			f.Close()
			if errors.Is(ferr, syscall.EWOULDBLOCK) {
				active++
				continue
			}
			stale = append(stale, e.Name())
			continue
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		stale = append(stale, e.Name())
	}
	if len(stale) > 0 {
		return Check{Name: "locks", Detail: fmt.Sprintf("stale unheld lock file(s): %s", strings.Join(stale, ", "))}
	}
	if active == 0 {
		return Check{Name: "locks", OK: true, Detail: "no lock files"}
	}
	return Check{Name: "locks", OK: true, Detail: fmt.Sprintf("%d active lock(s)", active)}
}

func landingCheck(d Deps) Check {
	dir := landing.Dir(d.StateDir)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return Check{Name: "landing", OK: true, Detail: "no in-flight landing files"}
	}
	if err != nil {
		return Check{Name: "landing", Detail: fmt.Sprintf("unreadable (%s): %v", dir, err)}
	}
	active := 0
	var stale []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			stale = append(stale, e.Name())
			continue
		}
		var st landing.State
		if uerr := json.Unmarshal(raw, &st); uerr != nil || st.Issue <= 0 || !d.alive(st.PID) {
			if st.Issue > 0 {
				stale = append(stale, fmt.Sprintf("#%d (%s)", st.Issue, e.Name()))
			} else {
				stale = append(stale, e.Name())
			}
			continue
		}
		active++
	}
	if len(stale) > 0 {
		return Check{
			Name:   "landing",
			Detail: fmt.Sprintf("stale landing file(s): %s; clear with `lead clean <issue>` or `lead stop <issue>`", strings.Join(stale, ", ")),
		}
	}
	if active == 0 {
		return Check{Name: "landing", OK: true, Detail: "no in-flight landing files"}
	}
	return Check{Name: "landing", OK: true, Detail: fmt.Sprintf("%d active landing(s)", active)}
}
