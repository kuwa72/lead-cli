package review

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kuwa72/lead-cli/internal/logtail"
)

// DefaultMaxDiffBytes caps the PR diff size passed to the LLM reviewer so
// huge lockfile or generated diffs do not blow up prompt context.
const DefaultMaxDiffBytes = 160 * 1024

// DiffStats summarizes deterministic metrics extracted from a unified diff.
type DiffStats struct {
	FilesChanged  int
	AddedLines    int
	RemovedLines  int
	Files         []string
	Truncated     bool
	OriginalBytes int
	KeptBytes     int
}

// TruncatedFile records a file whose diff was omitted or trimmed due to budget.
type TruncatedFile struct {
	Path         string
	AddedLines   int
	RemovedLines int
}

// DiffAnalysis holds the deterministic pre-check output for a PR diff.
type DiffAnalysis struct {
	DiffStats
	TamperingSignals []string
	BudgetDiff       string
	TruncatedFiles   []TruncatedFile
}

type diffSection struct {
	Path         string
	Raw          string
	AddedLines   int
	RemovedLines int
	DeletedFile  bool
	Added        []string
	Removed      []string
}

var (
	skipLinePatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bt\.Skip(?:f|Now)?\s*\(`),
		regexp.MustCompile(`\.skip\s*\(`),
		regexp.MustCompile(`@pytest\.mark\.skip(?:if)?\b`),
		regexp.MustCompile(`\bx(?:it|test|describe)\s*\(`),
	}
	deletedFuncPatterns = []*regexp.Regexp{
		regexp.MustCompile(`^\s*func\s+(Test[A-Za-z0-9_]*)\s*\(`),
		regexp.MustCompile(`^\s*(?:async\s+)?def\s+(test_[A-Za-z0-9_]*)\s*\(`),
		regexp.MustCompile(`^\s*(?:function\s+)?(test_[A-Za-z0-9_]*)\s*\(\)`),
		regexp.MustCompile(`^\s*(?:export\s+)?(?:async\s+)?function\s+(test[A-Za-z0-9_]*)\s*\(`),
	}
	assertionLinePatterns = []*regexp.Regexp{
		regexp.MustCompile(`\b(?:t|tb)\.(?:Error|Errorf|Fatal|Fatalf|Fail|FailNow)\s*\(`),
		regexp.MustCompile(`\brequire\.[A-Za-z0-9_]+\s*\(`),
		regexp.MustCompile(`\bassert\.[A-Za-z0-9_]+\s*\(`),
		regexp.MustCompile(`\bassert(?:_[A-Za-z0-9_]+)?\s*(?:\(|!|\s+[^:=])`),
		regexp.MustCompile(`\b(?:self\.)?assert[A-Z][A-Za-z0-9_]*\s*\(`),
		regexp.MustCompile(`\bexpect\s*\(`),
		regexp.MustCompile(`\bfail\s+["']`),
	}
)

// AnalyzeDiff parses a unified diff deterministically, computing change stats,
// detecting test-tampering signals, and applying a priority-preserving byte
// budget when the diff exceeds maxBytes (<= 0 defaults to DefaultMaxDiffBytes).
func AnalyzeDiff(diff string, maxBytes int) DiffAnalysis {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDiffBytes
	}
	if strings.TrimSpace(diff) == "" {
		return DiffAnalysis{
			DiffStats:  DiffStats{OriginalBytes: len(diff), KeptBytes: len(diff)},
			BudgetDiff: diff,
		}
	}

	sections := splitDiffSections(diff)
	var out DiffAnalysis
	out.OriginalBytes = len(diff)
	out.FilesChanged = len(sections)
	for _, s := range sections {
		out.Files = append(out.Files, s.Path)
		out.AddedLines += s.AddedLines
		out.RemovedLines += s.RemovedLines
		out.TamperingSignals = append(out.TamperingSignals, detectTampering(s)...)
	}

	if len(diff) <= maxBytes {
		out.BudgetDiff = diff
		out.KeptBytes = len(diff)
		return out
	}

	applyDiffBudget(&out, sections, maxBytes)
	return out
}

func splitDiffSections(diff string) []diffSection {
	normalized := strings.ReplaceAll(diff, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var rawChunks [][]string
	var cur []string
	sawGitHeader := false
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			sawGitHeader = true
			if len(cur) > 0 {
				rawChunks = append(rawChunks, cur)
			}
			cur = []string{line}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		if sawGitHeader || strings.TrimSpace(strings.Join(cur, "\n")) != "" {
			rawChunks = append(rawChunks, cur)
		}
	}

	sections := make([]diffSection, 0, len(rawChunks))
	for i, chunk := range rawChunks {
		raw := strings.Join(chunk, "\n")
		if i < len(rawChunks)-1 && !strings.HasSuffix(raw, "\n") {
			raw += "\n"
		}
		sections = append(sections, parseDiffSection(chunk, raw))
	}
	return sections
}

func parseDiffSection(lines []string, raw string) diffSection {
	s := diffSection{Raw: raw}
	var plusPath, minusPath, gitHeader string
	inHunk := false
	deletedMode := false

	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			gitHeader = line
			inHunk = false
		case strings.HasPrefix(line, "deleted file mode "):
			deletedMode = true
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
		case !inHunk && strings.HasPrefix(line, "+++ "):
			plusPath = strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
		case !inHunk && strings.HasPrefix(line, "--- "):
			minusPath = strings.TrimSpace(strings.TrimPrefix(line, "--- "))
		case !inHunk && isDiffMetaLine(line):
			// header metadata
		case strings.HasPrefix(line, "+"):
			s.AddedLines++
			s.Added = append(s.Added, line[1:])
		case strings.HasPrefix(line, "-"):
			s.RemovedLines++
			s.Removed = append(s.Removed, line[1:])
		}
	}

	s.DeletedFile = deletedMode || (plusPath == "/dev/null" && minusPath != "" && minusPath != "/dev/null")
	s.Path = resolveSectionPath(gitHeader, plusPath, minusPath)
	return s
}

func isDiffMetaLine(line string) bool {
	for _, prefix := range []string{
		"index ", "new file mode ", "old mode ", "new mode ",
		"similarity index ", "dissimilarity index ",
		"rename from ", "rename to ", "copy from ", "copy to ",
		"Binary files ", "GIT binary patch",
	} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func resolveSectionPath(gitHeader, plusPath, minusPath string) string {
	clean := func(p string) string {
		p = strings.TrimSpace(p)
		p = strings.Trim(p, `"`)
		if p == "" || p == "/dev/null" {
			return ""
		}
		p = strings.TrimPrefix(p, "a/")
		p = strings.TrimPrefix(p, "b/")
		return p
	}
	if p := clean(plusPath); p != "" {
		return p
	}
	if p := clean(minusPath); p != "" {
		return p
	}
	if rest, ok := strings.CutPrefix(gitHeader, "diff --git "); ok {
		if idx := strings.LastIndex(rest, " b/"); idx >= 0 {
			return strings.Trim(rest[idx+len(" b/"):], `"`)
		}
		fields := strings.Fields(rest)
		if len(fields) > 0 {
			return clean(fields[len(fields)-1])
		}
	}
	return "unknown"
}

func isTestFile(path string) bool {
	lower := strings.ToLower(filepath.Base(filepath.ToSlash(path)))
	switch {
	case strings.HasSuffix(lower, "_test.go"),
		strings.HasSuffix(lower, "_test.py"),
		strings.HasSuffix(lower, "_test.exs"),
		strings.HasSuffix(lower, "_test.rs"),
		strings.HasSuffix(lower, "_spec.rb"):
		return true
	case strings.HasSuffix(lower, ".sh") && (strings.HasPrefix(lower, "test_") || strings.HasSuffix(lower, "_test.sh")):
		return true
	case strings.HasSuffix(lower, ".py") && strings.HasPrefix(lower, "test_"):
		return true
	case strings.Contains(lower, ".spec.") || strings.Contains(lower, ".test."):
		return true
	default:
		return false
	}
}

func detectTampering(s diffSection) []string {
	if !isTestFile(s.Path) {
		return nil
	}
	var signals []string
	if s.DeletedFile {
		signals = append(signals, fmt.Sprintf("deleted test file: %s", s.Path))
		return signals
	}

	addedFuncs := map[string]bool{}
	addedAssertions := 0
	for _, line := range s.Added {
		if isAssertionLine(line) {
			addedAssertions++
		}
		for _, re := range deletedFuncPatterns {
			if m := re.FindStringSubmatch(line); m != nil {
				addedFuncs[m[1]] = true
			}
		}
		for _, re := range skipLinePatterns {
			if re.MatchString(line) {
				trimmed := strings.TrimSpace(line)
				if len(trimmed) > 100 {
					trimmed = trimmed[:100] + "..."
				}
				signals = append(signals, fmt.Sprintf("skip added in %s: %s", s.Path, trimmed))
				break
			}
		}
	}

	seenRemovedFunc := map[string]bool{}
	removedAssertions := 0
	for _, line := range s.Removed {
		if isAssertionLine(line) {
			removedAssertions++
		}
		for _, re := range deletedFuncPatterns {
			if m := re.FindStringSubmatch(line); m != nil {
				fn := m[1]
				if !addedFuncs[fn] && !seenRemovedFunc[fn] {
					seenRemovedFunc[fn] = true
					signals = append(signals, fmt.Sprintf("deleted test function %s in %s", fn, s.Path))
				}
			}
		}
	}
	if removedAssertions > 0 && (addedAssertions == 0 || removedAssertions > addedAssertions) {
		signals = append(signals, fmt.Sprintf("removed assertions in %s (-%d/+%d)", s.Path, removedAssertions, addedAssertions))
	}
	return signals
}

func isAssertionLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" ||
		strings.HasPrefix(trimmed, "//") ||
		strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, "/*") ||
		strings.HasPrefix(trimmed, "*") {
		return false
	}
	for _, re := range assertionLinePatterns {
		if re.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func isLowPriorityDiff(path string) bool {
	slash := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(slash)
	switch base {
	case "go.sum", "package-lock.json", "yarn.lock", "pnpm-lock.yaml",
		"cargo.lock", "gemfile.lock", "poetry.lock", "composer.lock",
		"mix.lock", "flake.lock", "bun.lockb", "bun.lock":
		return true
	}
	for _, suffix := range []string{
		".pb.go", "_pb2.py", "_pb2_grpc.py", "_gen.go",
		".min.js", ".min.css", ".snap", ".svg",
	} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	if strings.Contains(base, ".generated.") || strings.Contains(base, ".gen.") {
		return true
	}
	for _, dir := range []string{"vendor/", "node_modules/", "dist/"} {
		if strings.HasPrefix(slash, dir) {
			return true
		}
	}
	return false
}

func applyDiffBudget(out *DiffAnalysis, sections []diffSection, maxBytes int) {
	kept := make([]bool, len(sections))
	partial := make(map[int]string)
	used := 0

	// Pass 1: fit high-priority (source/test) files in full.
	for i, s := range sections {
		if isLowPriorityDiff(s.Path) {
			continue
		}
		if used+len(s.Raw) <= maxBytes {
			kept[i] = true
			used += len(s.Raw)
		}
	}
	// Pass 2: fit low-priority (lockfile/generated) files in full if budget remains.
	for i, s := range sections {
		if !isLowPriorityDiff(s.Path) {
			continue
		}
		if used+len(s.Raw) <= maxBytes {
			kept[i] = true
			used += len(s.Raw)
		}
	}
	// Pass 3: if a high-priority file was too large to fit whole, keep a prefix
	// within remaining budget so single-file huge diffs still surface code.
	for i, s := range sections {
		if kept[i] || isLowPriorityDiff(s.Path) {
			continue
		}
		rem := maxBytes - used
		if rem < 256 {
			break
		}
		cut := rem
		if cut > len(s.Raw) {
			cut = len(s.Raw)
		}
		partial[i] = s.Raw[:cut]
		used += cut
	}

	var b strings.Builder
	for i, s := range sections {
		if kept[i] {
			b.WriteString(s.Raw)
			continue
		}
		if p, ok := partial[i]; ok {
			b.WriteString(p)
			if !strings.HasSuffix(p, "\n") {
				b.WriteByte('\n')
			}
		}
		out.TruncatedFiles = append(out.TruncatedFiles, TruncatedFile{
			Path:         s.Path,
			AddedLines:   s.AddedLines,
			RemovedLines: s.RemovedLines,
		})
	}

	out.Truncated = len(out.TruncatedFiles) > 0
	if out.Truncated {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "\n... [diff truncated: kept %d of %d bytes; omitted/trimmed %d file(s):]\n",
			used, out.OriginalBytes, len(out.TruncatedFiles))
		for _, tf := range out.TruncatedFiles {
			fmt.Fprintf(&b, "- %s (+%d/-%d lines)\n", tf.Path, tf.AddedLines, tf.RemovedLines)
		}
	}
	out.BudgetDiff = b.String()
	out.KeptBytes = len(out.BudgetDiff)
}

var (
	blockersHeaderPattern   = regexp.MustCompile(`(?i)^#{2,3}\s+blockers\b`)
	advisoriesHeaderPattern = regexp.MustCompile(`(?i)^#{2,3}\s+advisories\b`)
	anyHeaderPattern        = regexp.MustCompile(`^#{1,6}\s+`)
	numberedBulletPattern   = regexp.MustCompile(`^\d+[.)]\s+`)
	blockersCountPattern    = regexp.MustCompile(`(?m)^BLOCKERS:\s*([1-9]\d*)\b`)
)

// HasBlockers reports whether a review comment body carries at least one
// blocker (either a positive `BLOCKERS: N` summary or non-empty items under
// `### BLOCKERS`).
func HasBlockers(body string) bool {
	if blockersCountPattern.MatchString(body) {
		return true
	}
	blockers, _ := ParseFindings([]byte(body))
	return len(blockers) > 0
}

// ParseFindings extracts items from optional `### BLOCKERS` and
// `### ADVISORIES` sections. Legacy review outputs without those headings
// return empty slices without error.
func ParseFindings(out []byte) (blockers, advisories []string) {
	const (
		secNone = iota
		secBlockers
		secAdvisories
	)
	section := secNone
	text := logtail.ExtractAssistantText(string(out))
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		switch {
		case blockersHeaderPattern.MatchString(trimmed):
			section = secBlockers
			continue
		case advisoriesHeaderPattern.MatchString(trimmed):
			section = secAdvisories
			continue
		case anyHeaderPattern.MatchString(trimmed),
			strings.HasPrefix(trimmed, "VERDICT:"),
			strings.HasPrefix(trimmed, "SCENARIOS:"):
			section = secNone
			continue
		}
		if section == secNone || trimmed == "" {
			continue
		}
		item := stripBulletPrefix(trimmed)
		if isNoneItem(item) {
			continue
		}
		if section == secBlockers {
			blockers = append(blockers, item)
		} else {
			advisories = append(advisories, item)
		}
	}
	return blockers, advisories
}

func stripBulletPrefix(s string) string {
	for _, prefix := range []string{"- ", "* ", "+ "} {
		if after, ok := strings.CutPrefix(s, prefix); ok {
			return strings.TrimSpace(after)
		}
	}
	if loc := numberedBulletPattern.FindStringIndex(s); loc != nil {
		return strings.TrimSpace(s[loc[1]:])
	}
	return s
}

func isNoneItem(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(strings.Trim(s, "`")))
	switch lower {
	case "", "none", "(none)", "n/a", "なし", "無し":
		return true
	default:
		return false
	}
}
