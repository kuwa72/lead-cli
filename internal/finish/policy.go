// Package finish implements `lead finish`: PR re-verification, CI wait,
// policy-gated squash merge, and issue close (issue #41).
// See docs/rfc-25-workflow-flexibility.md §7.
//
// Relationship with bin/ci-wait: the wait loop here is a Go re-implementation
// of ci-wait's polling semantics (pending/empty checks keep waiting, fail
// buckets stop, conflicts stop) so it is unit-testable with fakes and dummy
// gh. bin/ci-wait stays for direct human use (AGENTS.md references it);
// removal or delegation is out of scope.
package finish

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/kuwa72/lead-cli/internal/state"
)

// Default blast-radius limits for unattended auto-merge (issue #347).
const (
	DefaultMaxAutoMergeFiles = 30
	DefaultMaxAutoMergeLines = 2000
)

// DefaultHighRiskPaths lists file/path patterns that downgrade PolicyAuto to
// a human pause unless --override-guardrail is passed (issue #347).
var DefaultHighRiskPaths = []string{
	"*auth*",
	"*migration*",
	"*secret*",
	"*.tf",
	"Dockerfile*",
	".goreleaser*",
}

// HighRiskFiles returns the subset of files matching DefaultHighRiskPaths or
// extra, preserving input order.
func HighRiskFiles(files []string, extra []string) []string {
	var hit []string
	for _, f := range files {
		if isHighRiskPath(f, DefaultHighRiskPaths) || isHighRiskPath(f, extra) {
			hit = append(hit, f)
		}
	}
	return hit
}

func isHighRiskPath(file string, patterns []string) bool {
	for _, p := range patterns {
		if matchRiskPattern(file, p) {
			return true
		}
	}
	return false
}

func matchRiskPattern(file, pattern string) bool {
	f := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(file)), "./"))
	p := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(pattern)), "./"))
	if f == "" || p == "" {
		return false
	}
	if strings.HasSuffix(p, "/") {
		return strings.HasPrefix(f, p) || strings.Contains("/"+f, "/"+p)
	}
	if strings.Contains(p, "/") {
		if ok, err := path.Match(p, f); err == nil && ok {
			return true
		}
		if strings.HasSuffix(p, "/*") {
			prefix := strings.TrimSuffix(p, "*")
			return strings.HasPrefix(f, prefix)
		}
		return false
	}
	if ok, err := path.Match(p, path.Base(f)); err == nil && ok {
		return true
	}
	for _, seg := range strings.Split(f, "/") {
		if ok, err := path.Match(p, seg); err == nil && ok {
			return true
		}
	}
	return false
}

// ProtectedPaths are the project-convention files an unattended agent must
// not merge changes to on its own (docs/rfc-inbox-ux.md §7 guardrail, §9).
// A trailing "/" matches the whole directory; a trailing "*" matches a
// prefix; a bare name matches that file at the repository root (AGENTS.md
// also anywhere below, since nested rule files bind agents the same way).
// Single source of truth: `lead finish` reads it, tests exercise it.
var ProtectedPaths = []string{
	"AGENTS.md",
	".lead.json",
	".github/",
	".agents/",
	".claude/",
	".devin/",
	".gemini/",
	".opencode/",
	".goreleaser*",
	"install.sh",
}

// GuardedFiles returns the subset of files matching ProtectedPaths or
// extraProtectedPaths, in input order.
func GuardedFiles(files []string, extraProtectedPaths ...string) []string {
	var hit []string
	for _, f := range files {
		if isProtectedPath(f, extraProtectedPaths) {
			hit = append(hit, f)
		}
	}
	return hit
}

func isProtectedPath(file string, extra []string) bool {
	f := strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(file)), "./")
	if f == "" {
		return false
	}
	for _, p := range ProtectedPaths {
		if matchProtectedPattern(f, p) {
			return true
		}
	}
	for _, p := range extra {
		if matchProtectedPattern(f, p) {
			return true
		}
	}
	return false
}

func matchProtectedPattern(file, pattern string) bool {
	p := strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(pattern)), "./")
	if p == "" {
		return false
	}
	switch {
	case strings.HasSuffix(p, "/"):
		return strings.HasPrefix(file, p)
	case p == "AGENTS.md":
		return path.Base(file) == p
	case strings.ContainsAny(p, "*?["):
		if !strings.Contains(p, "/") && strings.HasSuffix(p, "*") && !strings.ContainsAny(strings.TrimSuffix(p, "*"), "*?[") {
			return strings.HasPrefix(file, strings.TrimSuffix(p, "*"))
		}
		if ok, err := path.Match(p, file); err == nil && ok {
			return true
		}
		if strings.HasSuffix(p, "/*") {
			return strings.HasPrefix(file, strings.TrimSuffix(p, "*"))
		}
		return false
	default:
		return file == p
	}
}

// Policy is the merge policy (RFC §7.1).
type Policy string

const (
	PolicyAuto    Policy = "auto"
	PolicyConfirm Policy = "confirm"
	PolicyNever   Policy = "never"
)

// DefaultForMode returns the mode default: implement/split children auto,
// docs/research never, anything unknown fails safe to confirm.
func DefaultForMode(mode string) Policy {
	switch mode {
	case state.ModeImplement, state.ModeSplit:
		return PolicyAuto
	case state.ModeDocs, state.ModeResearch:
		return PolicyNever
	default:
		return PolicyConfirm
	}
}

func validPolicy(s string) (Policy, bool) {
	switch Policy(s) {
	case PolicyAuto, PolicyConfirm, PolicyNever:
		return Policy(s), true
	default:
		return PolicyConfirm, false
	}
}

// Resolve picks the merge policy by priority (RFC §7.1):
// CLI flag > issue record > repository setting > mode default.
// Invalid values fall back to the safe side (confirm).
func Resolve(mode, recordPolicy, repoPolicy, flag string) Policy {
	if flag != "" {
		if p, ok := validPolicy(flag); ok {
			return p
		}
		return PolicyConfirm
	}
	if recordPolicy != "" {
		if p, ok := validPolicy(recordPolicy); ok {
			return p
		}
		return PolicyConfirm
	}
	if repoPolicy != "" {
		if p, ok := validPolicy(repoPolicy); ok {
			return p
		}
		return PolicyConfirm
	}
	return DefaultForMode(mode)
}
