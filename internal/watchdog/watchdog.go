// Package watchdog supervises headless agent processes (issue #186 model,
// extended to every headless launch path by issue #215): an agent whose log
// has been idle past the stall timeout, or whose run exceeds the wall-clock
// cap, is treated as failed and its process group is killed.
//
// The two checks are shared by `lead dispatch` (which re-evaluates
// reconnected agents via StuckReason) and `lead say` (whose ExecRunner
// supervises its own child). Both read the thresholds from the shared
// inbox-config.json settings (stall_timeout / max_runtime).
package watchdog

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"

	"github.com/kuwa72/lead-cli/internal/logtail"
	"github.com/kuwa72/lead-cli/internal/state"
)

// Defaults mirror the dispatch thresholds introduced in issue #186. Silent
// stretches cover legitimate CI waits, so the stall default is generous.
const (
	DefaultStallTimeout    = 30 * time.Minute
	DefaultMaxRuntime      = 3 * time.Hour
	DefaultThrashThreshold = 5
)

const (
	thrashTailLines = 80
	thrashTailBytes = 32 << 10
	maxPatternRunes = 160
)

// Kind identifies why the watchdog stopped an agent.
type Kind string

const (
	KindStall      Kind = "stall"
	KindMaxRuntime Kind = "max_runtime"
	KindThrashing  Kind = "thrashing"
)

// HealthIssue describes a specific watchdog trigger (stall, max_runtime, or thrashing).
type HealthIssue struct {
	Kind    Kind
	Message string
	Pattern string
	Count   int
}

func (h *HealthIssue) Error() string { return h.Message }

// StalledError marks a kill caused by the watchdog (stall, wall-clock cap,
// or thrashing) rather than the agent exiting on its own. Spec runs notify on it.
type StalledError struct {
	Reason error
}

func (e *StalledError) Error() string { return "stalled: " + e.Reason.Error() }
func (e *StalledError) Unwrap() error { return e.Reason }

// StuckReason returns non-nil when a running agent should be treated as
// failed: past maxRuntime, silent longer than stallTimeout (issue #186),
// or actively thrashing on the same error/failure pattern (issue #337).
// Non-positive timeouts disable their check. Zero startedAt with no log
// means nothing is known: never stuck.
func StuckReason(logPath string, startedAt, now time.Time, stallTimeout, maxRuntime time.Duration) error {
	return CheckHealth(logPath, startedAt, now, stallTimeout, maxRuntime, DefaultThrashThreshold)
}

// CheckHealth evaluates maxRuntime, stallTimeout, and active thrashing
// (repeated failure lines >= thrashThreshold) for a running agent.
// Non-positive thresholds disable their respective check.
func CheckHealth(logPath string, startedAt, now time.Time, stallTimeout, maxRuntime time.Duration, thrashThreshold int) error {
	if maxRuntime > 0 && !startedAt.IsZero() && now.Sub(startedAt) > maxRuntime {
		return &HealthIssue{
			Kind:    KindMaxRuntime,
			Message: fmt.Sprintf("max_runtime: agent exceeded maximum runtime of %s", maxRuntime),
		}
	}
	if stallTimeout > 0 {
		// Same liveness signal the status/progress views use (issue #216):
		// log mtime, falling back to the launch time.
		last := state.LastActivity(logPath, startedAt)
		if !last.IsZero() && now.Sub(last) > stallTimeout {
			return &HealthIssue{
				Kind:    KindStall,
				Message: fmt.Sprintf("stall: agent produced no output for %s", now.Sub(last).Round(time.Second)),
			}
		}
	}
	if pat, cnt, ok := DetectThrashing(logPath, thrashThreshold); ok {
		return &HealthIssue{
			Kind:    KindThrashing,
			Pattern: pat,
			Count:   cnt,
			Message: fmt.Sprintf("thrashing: repeated failure %d times: %s", cnt, pat),
		}
	}
	return nil
}

// DetectThrashing inspects the tail of logPath for an identical error or
// failure pattern repeating at least threshold times. Missing/empty logs and
// non-positive thresholds return ("", 0, false).
func DetectThrashing(logPath string, threshold int) (pattern string, count int, ok bool) {
	if logPath == "" || threshold <= 0 {
		return "", 0, false
	}
	tail := logtail.Tail(logPath, thrashTailLines, thrashTailBytes)
	if tail == "" {
		return "", 0, false
	}
	counts := map[string]int{}
	bestPat := ""
	bestCount := 0
	for _, raw := range strings.Split(tail, "\n") {
		line := normalizeLogLine(raw)
		if line == "" || !IsErrorLine(line) {
			continue
		}
		counts[line]++
		if counts[line] > bestCount {
			bestCount = counts[line]
			bestPat = line
		}
	}
	if bestCount >= threshold {
		return truncateRunes(bestPat, maxPatternRunes), bestCount, true
	}
	return "", 0, false
}

func normalizeLogLine(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

// IsErrorLine reports whether a log line looks like an error or failure
// rather than normal progress or a zero-error summary.
func IsErrorLine(line string) bool {
	lower := strings.ToLower(line)
	for _, benign := range []string{
		"0 error", "0 errors", "no error", "no errors", "errors: 0",
		"0 fail", "0 failed", "0 failure", "0 failures", "failed: 0", "failures: 0",
		"--- pass:",
	} {
		if strings.Contains(lower, benign) {
			// Check if another failure marker is also present? Usually a summary
			// line like "0 errors, 0 failed" is completely benign.
			return false
		}
	}
	for _, marker := range []string{
		"error", "err:", "fail", "failed", "failure", "fatal", "panic",
		"exception", "denied", "refused", "timeout", "timed out",
		"exit status", "exit code", "non-zero", "429", "rate limit",
		"rate_limit", "ratelimit", "quota", "cannot ", "unable to",
		"not found", "no such file", "traceback", "command not found",
		"broken pipe", "segmentation fault", "aborted", "unexpected ",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-3]) + "..."
}

// KillProcessGroup SIGKILLs the process group (agents start in their own
// group via Setpgid) and falls back to the single pid. ESRCH anywhere
// means already gone, which counts as success.
func KillProcessGroup(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// PollInterval picks the watchdog tick: a tenth of the tightest active
// limit, clamped so short test timeouts still fire promptly and long ones
// do not spin.
func PollInterval(stallTimeout, maxRuntime time.Duration) time.Duration {
	limit := time.Duration(0)
	for _, d := range []time.Duration{stallTimeout, maxRuntime} {
		if d > 0 && (limit == 0 || d < limit) {
			limit = d
		}
	}
	p := limit / 10
	if p < 50*time.Millisecond {
		p = 50 * time.Millisecond
	}
	if p > 30*time.Second {
		p = 30 * time.Second
	}
	return p
}
