package logtail

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// MaxSummarizeBytes caps how much of the log tail Summarize reads so
	// multi-megabyte logs stay O(1) in memory and fast to inspect.
	MaxSummarizeBytes = 256 << 10
	maxSummaryRunes   = 200
)

// Summary holds structured metrics and recent activity extracted from an
// agent log (JSONL streams or plain-text fallback).
type Summary struct {
	Format       string  `json:"format"`
	ToolCalls    int     `json:"tool_calls,omitempty"`
	LastTool     string  `json:"last_tool,omitempty"`
	LastStep     string  `json:"last_step,omitempty"`
	LastError    string  `json:"last_error,omitempty"`
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
}

// Summarize reads up to MaxSummarizeBytes from the end of path and returns a
// structured summary of tool calls, recent step, errors, and usage.
func Summarize(path string) (Summary, error) {
	if path == "" {
		return Summary{Format: "text"}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return Summary{}, err
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		return Summary{}, err
	}
	if stat.Size() == 0 {
		return Summary{Format: "text"}, nil
	}

	offset := int64(0)
	if stat.Size() > MaxSummarizeBytes {
		offset = stat.Size() - MaxSummarizeBytes
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return Summary{}, err
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return Summary{}, err
	}
	text := string(data)
	if offset > 0 {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		} else {
			return Summary{Format: "text"}, nil
		}
	}
	return SummarizeText(text), nil
}

// SummarizeText parses raw agent log text, extracting JSONL events (Claude,
// Codex, Gemini, OpenCode) when present or falling back to plain-text scanning.
func SummarizeText(raw string) Summary {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var acc jsonAccumulator
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
			continue
		}
		acc.validJSON++
		acc.consume(obj)
	}

	if acc.validJSON > 0 {
		return acc.finish()
	}
	return summarizePlainText(lines)
}

type jsonAccumulator struct {
	validJSON int
	summary   Summary
	seenTools map[string]bool

	resultIn, resultOut int
	resultCost          float64
	turnIn, turnOut     int
	turnCost            float64
	msgIn, msgOut       int
	msgCost             float64
}

func (a *jsonAccumulator) finish() Summary {
	s := a.summary
	s.Format = "jsonl"
	switch {
	case a.resultIn > 0 || a.resultOut > 0:
		s.InputTokens, s.OutputTokens = a.resultIn, a.resultOut
	case a.turnIn > 0 || a.turnOut > 0:
		s.InputTokens, s.OutputTokens = a.turnIn, a.turnOut
	default:
		s.InputTokens, s.OutputTokens = a.msgIn, a.msgOut
	}
	switch {
	case a.resultCost > 0:
		s.CostUSD = a.resultCost
	case a.turnCost > 0:
		s.CostUSD = a.turnCost
	default:
		s.CostUSD = a.msgCost
	}
	return s
}

func (a *jsonAccumulator) recordTool(id, name string) {
	if name == "" {
		return
	}
	a.summary.LastTool = name
	if id != "" {
		if a.seenTools == nil {
			a.seenTools = make(map[string]bool)
		}
		if a.seenTools[id] {
			return
		}
		a.seenTools[id] = true
	}
	a.summary.ToolCalls++
}

func (a *jsonAccumulator) setStep(s string) {
	if clean := sanitizeSummary(s); clean != "" {
		a.summary.LastStep = clean
	}
}

func (a *jsonAccumulator) setError(s string) {
	if clean := sanitizeSummary(s); clean != "" {
		a.summary.LastError = clean
	}
}

func (a *jsonAccumulator) consume(obj map[string]any) {
	typ := strField(obj, "type")
	switch typ {
	case "assistant":
		a.consumeClaudeAssistant(obj)
	case "result":
		a.consumeResult(obj)
	case "item.started", "item.completed":
		a.consumeCodexItem(obj)
	case "turn.completed":
		if u := mapField(obj, "usage"); u != nil {
			in, out := extractTokens(u)
			a.turnIn += in
			a.turnOut += out
		}
	case "turn.failed", "error":
		a.setError(extractErrorText(obj))
	case "tool_use":
		a.consumeToolUse(obj)
	case "tool_result":
		if boolField(obj, "is_error") || strings.EqualFold(strField(obj, "status"), "error") {
			a.setError(extractErrorText(obj))
		}
	case "message":
		if strings.EqualFold(strField(obj, "role"), "assistant") {
			a.setStep(strField(obj, "content"))
		}
	case "text":
		if part := mapField(obj, "part"); part != nil {
			a.setStep(strField(part, "text"))
		} else {
			a.setStep(strField(obj, "text"))
		}
	case "step_start":
		if part := mapField(obj, "part"); part != nil {
			a.setStep(strField(part, "text"))
		}
	case "step_finish":
		a.consumeStepFinish(obj)
	case "":
		if ev := strField(obj, "event"); ev != "" {
			a.consumeEvent(ev, obj)
		}
	}
}

func (a *jsonAccumulator) consumeEvent(ev string, obj map[string]any) {
	switch ev {
	case "step_update":
		su := mapField(obj, "step_update")
		if su == nil {
			return
		}
		switch strField(su, "step_type") {
		case "tool":
			id := fmt.Sprintf("agy:%s:%d", strField(su, "conversation_id"), intField(su, "step_index"))
			a.recordTool(id, strField(su, "tool_name"))
		case "agent_response":
			if td := strField(su, "text_delta"); td != "" {
				a.setStep(td)
			}
			if u := mapField(su, "usage"); u != nil {
				in, out := extractTokens(u)
				a.msgIn, a.msgOut = in, out
			}
		}
	case "result":
		res := mapField(obj, "result")
		if res == nil {
			return
		}
		if u := mapField(res, "usage"); u != nil {
			a.resultIn, a.resultOut = extractTokens(u)
		}
		if strings.EqualFold(strField(res, "status"), "error") || strField(res, "error") != "" {
			a.setError(firstNonEmpty(strField(res, "error"), extractErrorText(res)))
			return
		}
		if resp := strField(res, "response"); resp != "" {
			a.setStep(resp)
		}
	case "error":
		a.setError(extractErrorText(obj))
	}
}

func (a *jsonAccumulator) consumeClaudeAssistant(obj map[string]any) {
	msg := mapField(obj, "message")
	if msg == nil {
		return
	}
	if contents, ok := msg["content"].([]any); ok {
		for _, raw := range contents {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch strField(block, "type") {
			case "tool_use":
				a.recordTool(strField(block, "id"), strField(block, "name"))
			case "text":
				a.setStep(strField(block, "text"))
			}
		}
	}
	if u := mapField(msg, "usage"); u != nil {
		in, out := extractTokens(u)
		a.msgIn += in
		a.msgOut += out
	} else if u := mapField(obj, "usage"); u != nil {
		in, out := extractTokens(u)
		a.msgIn += in
		a.msgOut += out
	}
	if c := firstFloat(obj, "cost_usd", "total_cost_usd"); c > 0 {
		a.msgCost += c
	}
}

func (a *jsonAccumulator) consumeResult(obj map[string]any) {
	if u := mapField(obj, "usage"); u != nil {
		a.resultIn, a.resultOut = extractTokens(u)
	} else if st := mapField(obj, "stats"); st != nil {
		a.resultIn, a.resultOut = extractTokens(st)
	}
	if c := firstFloat(obj, "total_cost_usd", "cost_usd"); c > 0 {
		a.resultCost = c
	}
	if boolField(obj, "is_error") || strings.EqualFold(strField(obj, "status"), "error") {
		if errTxt := extractErrorText(obj); errTxt != "" {
			a.setError(errTxt)
		} else {
			a.setError(strField(obj, "result"))
		}
		return
	}
	if res := strField(obj, "result"); res != "" {
		a.setStep(res)
	}
}

func (a *jsonAccumulator) consumeCodexItem(obj map[string]any) {
	item := mapField(obj, "item")
	if item == nil {
		return
	}
	id := strField(item, "id")
	itemType := strField(item, "type")
	switch itemType {
	case "command_execution":
		a.recordTool(id, "command_execution")
		if cmd := strField(item, "command"); cmd != "" {
			a.setStep(cmd)
		}
	case "mcp_tool_call":
		tool := strField(item, "tool")
		if tool == "" {
			tool = "mcp_tool_call"
		}
		a.recordTool(id, tool)
	case "file_change", "web_search":
		a.recordTool(id, itemType)
	case "agent_message", "reasoning":
		a.setStep(strField(item, "text"))
	case "error":
		a.setError(extractErrorText(item))
	}
	if strings.EqualFold(strField(item, "status"), "failed") || intField(item, "exit_code") != 0 {
		if out := firstNonEmpty(strField(item, "aggregated_output"), extractErrorText(item), strField(item, "command")); out != "" {
			a.setError(out)
		}
	}
}

func (a *jsonAccumulator) consumeToolUse(obj map[string]any) {
	if part := mapField(obj, "part"); part != nil {
		name := firstNonEmpty(strField(part, "tool"), strField(part, "name"))
		id := firstNonEmpty(strField(part, "callID"), strField(part, "id"))
		a.recordTool(id, name)
		if st := mapField(part, "state"); st != nil {
			if title := strField(st, "title"); title != "" {
				a.setStep(title)
			}
			if strings.EqualFold(strField(st, "status"), "error") {
				a.setError(extractErrorText(st))
			}
		}
		return
	}
	name := firstNonEmpty(strField(obj, "tool_name"), strField(obj, "name"), strField(obj, "tool"))
	id := firstNonEmpty(strField(obj, "tool_id"), strField(obj, "call_id"), strField(obj, "id"))
	a.recordTool(id, name)
}

func (a *jsonAccumulator) consumeStepFinish(obj map[string]any) {
	if part := mapField(obj, "part"); part != nil {
		if tok := mapField(part, "tokens"); tok != nil {
			in, out := extractTokens(tok)
			a.turnIn += in
			a.turnOut += out
		}
		if c := firstFloat(part, "cost"); c > 0 {
			a.turnCost += c
		}
	}
	if tok := mapField(obj, "tokens"); tok != nil {
		in, out := extractTokens(tok)
		a.turnIn += in
		a.turnOut += out
	}
	if c := firstFloat(obj, "cost"); c > 0 {
		a.turnCost += c
	}
}

func summarizePlainText(lines []string) Summary {
	s := Summary{Format: "text"}
	var lastNonEmpty, lastErr string
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		lastNonEmpty = line
		if isTextErrorLine(line) {
			lastErr = line
		}
	}
	s.LastStep = sanitizeSummary(lastNonEmpty)
	s.LastError = sanitizeSummary(lastErr)
	return s
}

func isTextErrorLine(line string) bool {
	lower := strings.ToLower(line)
	for _, benign := range []string{
		"0 error", "0 errors", "no error", "no errors", "errors: 0",
		"0 fail", "0 failed", "0 failure", "0 failures", "failed: 0", "failures: 0",
		"--- pass:",
	} {
		if strings.Contains(lower, benign) {
			return false
		}
	}
	for _, marker := range []string{
		"error:", "err:", "fatal:", "panic:", "fail\t", "fail ", "--- fail:",
		"exception", "rate limit", "rate_limit", "429 ", "exit status ", "exit code ",
		"command not found", "permission denied",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return strings.HasPrefix(lower, "fail") || strings.HasPrefix(lower, "error")
}

func sanitizeSummary(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	runes := []rune(joined)
	if len(runes) <= maxSummaryRunes {
		return joined
	}
	return string(runes[:maxSummaryRunes-3]) + "..."
}

func extractTokens(m map[string]any) (int, int) {
	in := firstInt(m, "input_tokens", "input", "prompt_tokens")
	out := firstInt(m, "output_tokens", "output", "completion_tokens")
	return in, out
}

func extractErrorText(m map[string]any) string {
	if s := strField(m, "message"); s != "" {
		return s
	}
	if s := strField(m, "error"); s != "" {
		return s
	}
	if em := mapField(m, "error"); em != nil {
		if s := firstNonEmpty(strField(em, "message"), strField(em, "text")); s != "" {
			return s
		}
		if dm := mapField(em, "data"); dm != nil {
			if s := strField(dm, "message"); s != "" {
				return s
			}
		}
	}
	return firstNonEmpty(strField(m, "output"), strField(m, "content"), strField(m, "result"))
}

func mapField(m map[string]any, key string) map[string]any {
	v, ok := m[key].(map[string]any)
	if !ok {
		return nil
	}
	return v
}

func strField(m map[string]any, key string) string {
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return v
}

func boolField(m map[string]any, key string) bool {
	v, ok := m[key].(bool)
	return ok && v
}

func intField(m map[string]any, key string) int {
	v, ok := m[key].(float64)
	if !ok {
		return 0
	}
	return int(v)
}

func firstInt(m map[string]any, keys ...string) int {
	for _, k := range keys {
		if v, ok := m[k].(float64); ok {
			return int(v)
		}
	}
	return 0
}

func firstFloat(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		if v, ok := m[k].(float64); ok {
			return v
		}
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
