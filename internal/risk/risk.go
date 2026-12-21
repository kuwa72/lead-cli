// Package risk evaluates GitHub issue drafts and existing issues with a
// deterministic, fail-closed policy (issue #359).
//
// Label conventions follow the repository's existing scheme:
//   - risk:a = low risk (eligible for auto-start as ready with frozen scenario)
//   - risk:b = high risk / needs human review (needs-review + reason comment)
//
// This package also serves as the single source of truth for ProtectedPaths,
// DefaultHighRiskPaths, GuardedFiles, and HighRiskFiles shared by lead finish,
// lead spec, and lead triage.
package risk

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kuwa72/lead-cli/internal/issuecheck"
)

// Risk labels aligned with repository conventions.
const (
	RiskLow  = "risk:a"
	RiskHigh = "risk:b"
	// CommentMarker identifies comments emitted by lead risk triage so
	// repeated runs can suppress duplicate comments cleanly.
	CommentMarker = "<!-- lead-risk-triage -->"
)

// DefaultHighRiskPaths lists file/path patterns that downgrade unattended
// automation to human review unless explicitly overridden (issue #347).
var DefaultHighRiskPaths = []string{
	"*auth*",
	"*migration*",
	"*secret*",
	"*.tf",
	"Dockerfile*",
	".goreleaser*",
}

// ProtectedPaths are the project-convention files an unattended agent must
// not modify/merge on its own (docs/rfc-inbox-ux.md §7 guardrail, §9).
// A trailing "/" matches the whole directory; a trailing "*" matches a
// prefix; a bare name matches that file at the repository root (AGENTS.md
// also anywhere below, since nested rule files bind agents the same way).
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

// Input holds the fields evaluated by Assess.
type Input struct {
	Title                   string
	Body                    string
	Labels                  []string
	ProtectedPaths          []string // additional repo-level protected patterns
	HighRiskPaths           []string // additional repo-level high-risk patterns
	IgnoreExistingRiskLabel bool     // true for explicit re-assessment (triage / redraft)
}

// Assessment is the deterministic output of Assess.
type Assessment struct {
	Risk         string   `json:"risk"`
	AutoStart    bool     `json:"auto_start"`
	Reasons      []string `json:"reasons,omitempty"`
	MatchedPaths []string `json:"matched_paths,omitempty"`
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

var (
	htmlCommentRE = regexp.MustCompile(`(?s)<!--.*?-->`)
	codeSpanRE    = regexp.MustCompile("`([^`\n]+)`")
	listPrefixRE  = regexp.MustCompile(`^(?:\d+[.)]|[-*+])\s+`)
	extRE         = regexp.MustCompile(`\.[A-Za-z][A-Za-z0-9]{0,7}$`)
	// asciiPathRunRE splits prose words glued to Japanese text (e.g. "対象はinstall.sh。").
	asciiPathRunRE = regexp.MustCompile(`[A-Za-z0-9._/@-]+`)
)

// highRiskKeywords lists explicit destructive or large-scale change signals.
var highRiskKeywords = []string{
	"breaking change",
	"drop table",
	"delete production",
	"schema migration",
	"force push",
	"irreversible",
	"rollback impossible",
	"破壊的変更",
	"本番データ削除",
	"スキーママイグレーション",
	"後方互換性を破壊",
}

// Assess classifies an issue as risk:a (AutoStart: true) or risk:b
// (AutoStart: false) using strict fail-closed rules.
func Assess(in Input) Assessment {
	var reasons []string
	var matchedPaths []string

	// 1. Structural readiness check (acceptance criteria, out-of-scope, runnable scenario).
	if missing := issuecheck.Check(in.Body, []string{RiskLow, "ready"}); len(missing) > 0 {
		for _, m := range missing {
			reasons = append(reasons, "構造不備: "+m)
		}
	}

	// 2. Existing explicit risk:b label is respected unless re-evaluating.
	if !in.IgnoreExistingRiskLabel && issuecheck.RiskFromLabels(in.Labels) == RiskHigh {
		reasons = append(reasons, "既存ラベル risk:b が指定されています")
	}

	// 3. ## Mode must be "implement" when specified.
	if mode := extractMode(in.Body); mode != "" && !strings.EqualFold(mode, "implement") {
		reasons = append(reasons, fmt.Sprintf("## Mode が implement 以外です (%s)", mode))
	}

	// 4. ## Open questions must be empty / none / なし after stripping HTML comments.
	if q := extractOpenQuestion(in.Body); q != "" {
		reasons = append(reasons, "未解決の Open questions があります: "+q)
	}

	// 5. Protected and high-risk path mentions in Title + Body.
	combined := htmlCommentRE.ReplaceAllString(in.Title+"\n"+in.Body, " ")
	tokens := extractPathTokens(combined, in.ProtectedPaths, in.HighRiskPaths)
	guardedHits := GuardedFiles(tokens, in.ProtectedPaths...)
	highRiskHits := HighRiskFiles(tokens, in.HighRiskPaths)
	matchedPaths = dedupStrings(append(guardedHits, highRiskHits...))
	if len(guardedHits) > 0 {
		reasons = append(reasons, "保護パスへの言及があります: "+strings.Join(dedupStrings(guardedHits), ", "))
	}
	if len(highRiskHits) > 0 {
		reasons = append(reasons, "高リスクパスへの言及があります: "+strings.Join(dedupStrings(highRiskHits), ", "))
	}

	// 6. Explicit destructive / large-scale change keywords.
	lowerText := strings.ToLower(combined)
	for _, kw := range highRiskKeywords {
		if strings.Contains(lowerText, strings.ToLower(kw)) {
			reasons = append(reasons, fmt.Sprintf("高リスクキーワードが含まれます: %s", kw))
		}
	}

	if len(reasons) == 0 {
		return Assessment{
			Risk:      RiskLow,
			AutoStart: true,
		}
	}
	return Assessment{
		Risk:         RiskHigh,
		AutoStart:    false,
		Reasons:      reasons,
		MatchedPaths: matchedPaths,
	}
}

// FormatComment renders a Markdown risk assessment comment for GitHub issues.
func FormatComment(a Assessment) string {
	var b strings.Builder
	b.WriteString(CommentMarker)
	b.WriteString("\n")
	if a.AutoStart {
		b.WriteString("## リスク自動評価: `risk:a`（自動着手可）\n\n")
		b.WriteString("必須セクションおよび安全チェックをすべて通過したため、`ready` として自動着手可能です。\n")
		return b.String()
	}
	b.WriteString("## リスク自動評価: `risk:b`（人間レビュー待ち）\n\n")
	b.WriteString("以下の理由により自動着手を見送り、`needs-review` としました。\n")
	if len(a.Reasons) > 0 {
		b.WriteString("\n### 判定理由\n")
		for _, r := range a.Reasons {
			fmt.Fprintf(&b, "- %s\n", r)
		}
	}
	if len(a.MatchedPaths) > 0 {
		b.WriteString("\n### 検出パス\n")
		for _, p := range a.MatchedPaths {
			fmt.Fprintf(&b, "- `%s`\n", p)
		}
	}
	b.WriteString("\n内容を確認し、問題なければ `lead ready <issue>` で着手キューへ進めてください。\n")
	return b.String()
}

func extractSection(body, targetHeading string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	start := -1
	for i, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), targetHeading) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return "", false
	}
	var b strings.Builder
	for _, line := range lines[start:] {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "# ") || strings.HasPrefix(s, "## ") {
			break
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String(), true
}

func extractMode(body string) string {
	sec, ok := extractSection(body, "## Mode")
	if !ok {
		return ""
	}
	cleaned := htmlCommentRE.ReplaceAllString(sec, "")
	for _, line := range strings.Split(cleaned, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		s = strings.TrimSpace(listPrefixRE.ReplaceAllString(s, ""))
		s = strings.Trim(s, "` ")
		if s != "" {
			return s
		}
	}
	return ""
}

func extractOpenQuestion(body string) string {
	sec, ok := extractSection(body, "## Open questions")
	if !ok {
		return ""
	}
	cleaned := htmlCommentRE.ReplaceAllString(sec, "")
	for _, line := range strings.Split(cleaned, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		s = strings.TrimSpace(listPrefixRE.ReplaceAllString(s, ""))
		s = strings.TrimSpace(strings.Trim(s, "`"))
		lower := strings.ToLower(s)
		if lower == "" || lower == "none" || lower == "なし" {
			continue
		}
		if len(s) > 120 {
			return s[:120] + "..."
		}
		return s
	}
	return ""
}

func extractPathTokens(text string, extraProtected, extraHighRisk []string) []string {
	exactNames := collectExactBareNames(extraProtected, extraHighRisk)
	var tokens []string
	seen := map[string]bool{}
	add := func(raw string, fromBacktick bool) {
		tok := cleanToken(raw)
		if !isPathLikeToken(tok, fromBacktick, exactNames) {
			return
		}
		if !seen[tok] {
			seen[tok] = true
			tokens = append(tokens, tok)
		}
	}

	// Pass 1: tokens inside backticks (may include bare filenames like `Makefile`, `Dockerfile`).
	for _, m := range codeSpanRE.FindAllStringSubmatch(text, -1) {
		for _, part := range strings.Fields(m[1]) {
			add(part, true)
		}
	}

	// Pass 2: prose outside backticks (strip code spans and URLs first).
	outside := codeSpanRE.ReplaceAllString(text, " ")
	for _, field := range strings.Fields(outside) {
		if strings.Contains(field, "://") {
			continue
		}
		tok := cleanToken(field)
		if isASCII(tok) && isPathLikeToken(tok, false, exactNames) {
			add(tok, false)
			continue
		}
		// Handle paths embedded inside Japanese sentences (e.g. "対象はinstall.sh。").
		for _, run := range asciiPathRunRE.FindAllString(field, -1) {
			add(run, false)
		}
	}
	return tokens
}

func collectExactBareNames(extraProtected, extraHighRisk []string) map[string]bool {
	names := map[string]bool{
		"Dockerfile": true,
		"Makefile":   true,
	}
	for _, list := range [][]string{ProtectedPaths, extraProtected, extraHighRisk} {
		for _, p := range list {
			t := strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(p)), "./")
			if t != "" && !strings.Contains(t, "/") && !strings.ContainsAny(t, "*?[") {
				names[t] = true
			}
		}
	}
	return names
}

func cleanToken(s string) string {
	const trimCut = "`\"'()[]{}<>,;:!?、。・「」『』（）【】"
	s = strings.TrimSpace(s)
	s = strings.Trim(s, trimCut)
	// Strip trailing sentence dots, preserving leading dot for dotfiles (.lead.json, .github/).
	s = strings.TrimRight(s, ".")
	return strings.TrimSpace(s)
}

func isPathLikeToken(tok string, fromBacktick bool, exactNames map[string]bool) bool {
	if tok == "" || strings.Contains(tok, "://") || strings.HasPrefix(tok, "-") {
		return false
	}
	if fromBacktick && exactNames[tok] {
		return true
	}
	if strings.Contains(tok, "/") {
		// Reject bare numeric ratios like 1/2 or 0/0.
		if !hasAlpha(tok) {
			return false
		}
		return true
	}
	if strings.HasPrefix(tok, ".") && len(tok) > 1 && hasAlpha(tok) {
		return true
	}
	if extRE.MatchString(tok) && hasAlpha(tok) {
		return true
	}
	return false
}

func hasAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 127 {
			return false
		}
	}
	return true
}

func dedupStrings(in []string) []string {
	var out []string
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
