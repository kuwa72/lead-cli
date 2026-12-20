package logtail

import (
	"encoding/json"
	"strings"
)

// ExtractAssistantText extracts the final assistant text response from a
// JSONL agent stream (Claude, Codex, Gemini, OpenCode, or agy). If raw does
// not contain recognized agent JSONL events, raw is returned unchanged.
func ExtractAssistantText(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	ext := assistantExtractor{lastAgyStepIdx: -1}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
			continue
		}
		if !isAgentJSONLEvent(obj) {
			continue
		}
		ext.foundEvent = true
		ext.consume(obj)
	}
	if !ext.foundEvent {
		return raw
	}
	if ext.resultText != "" {
		return ext.resultText
	}
	return ext.turnText
}

func isAgentJSONLEvent(obj map[string]any) bool {
	switch strField(obj, "type") {
	case "system", "assistant", "user", "result",
		"thread.started", "turn.started", "turn.completed", "turn.failed",
		"item.started", "item.updated", "item.completed",
		"error", "init", "message", "tool_use", "tool_result",
		"text", "step_start", "step_finish":
		return true
	}
	switch strField(obj, "event") {
	case "init", "step_update", "result", "assistant", "message", "error":
		return true
	}
	return false
}

type assistantExtractor struct {
	foundEvent       bool
	resultText       string
	turnText         string
	turnBuf          strings.Builder
	turnResetPending bool
	lastAgyStepIdx   int
}

func (e *assistantExtractor) consume(obj map[string]any) {
	if typ := strField(obj, "type"); typ != "" {
		switch typ {
		case "assistant":
			e.consumeClaudeAssistant(obj)
		case "result":
			if !boolField(obj, "is_error") && !strings.EqualFold(strField(obj, "status"), "error") {
				if res := firstNonEmpty(strField(obj, "result"), strField(obj, "response")); res != "" {
					e.resultText = res
				}
			}
		case "item.completed":
			if item := mapField(obj, "item"); item != nil && strField(item, "type") == "agent_message" {
				if txt := strField(item, "text"); txt != "" {
					e.turnText = txt
				}
			}
		case "message":
			if strings.EqualFold(strField(obj, "role"), "assistant") {
				content := strField(obj, "content")
				if boolField(obj, "delta") {
					if e.turnResetPending {
						e.turnBuf.Reset()
						e.turnResetPending = false
					}
					e.turnBuf.WriteString(content)
					e.turnText = e.turnBuf.String()
				} else if content != "" {
					e.turnBuf.Reset()
					e.turnBuf.WriteString(content)
					e.turnText = content
					e.turnResetPending = false
				}
			}
		case "tool_use", "step_start":
			e.turnResetPending = true
		case "text":
			var txt string
			if part := mapField(obj, "part"); part != nil {
				txt = strField(part, "text")
			} else {
				txt = strField(obj, "text")
			}
			if txt != "" {
				if e.turnResetPending {
					e.turnBuf.Reset()
					e.turnResetPending = false
				}
				e.turnBuf.WriteString(txt)
				e.turnText = e.turnBuf.String()
			}
		case "step_finish":
			if part := mapField(obj, "part"); part != nil {
				if txt := strField(part, "text"); txt != "" {
					e.turnText = txt
				}
			}
		}
		return
	}

	switch strField(obj, "event") {
	case "step_update":
		su := mapField(obj, "step_update")
		if su == nil {
			return
		}
		switch strField(su, "step_type") {
		case "tool":
			e.turnResetPending = true
		case "agent_response":
			td := strField(su, "text_delta")
			if td == "" {
				return
			}
			idx := intField(su, "step_index")
			if e.turnResetPending || (e.lastAgyStepIdx >= 0 && idx != e.lastAgyStepIdx) {
				e.turnBuf.Reset()
				e.turnResetPending = false
			}
			e.lastAgyStepIdx = idx
			e.turnBuf.WriteString(td)
			e.turnText = e.turnBuf.String()
		}
	case "result":
		res := mapField(obj, "result")
		if res == nil {
			return
		}
		if !strings.EqualFold(strField(res, "status"), "error") && strField(res, "error") == "" {
			if resp := strField(res, "response"); resp != "" {
				e.resultText = resp
			}
		}
	case "assistant":
		e.consumeClaudeAssistant(obj)
		if txt := firstNonEmpty(strField(obj, "content"), strField(obj, "text")); txt != "" {
			e.turnText = txt
		}
	}
}

func (e *assistantExtractor) consumeClaudeAssistant(obj map[string]any) {
	msg := mapField(obj, "message")
	if msg == nil {
		return
	}
	contents, ok := msg["content"].([]any)
	if !ok {
		return
	}
	var b strings.Builder
	for _, raw := range contents {
		block, ok := raw.(map[string]any)
		if !ok || strField(block, "type") != "text" {
			continue
		}
		txt := strField(block, "text")
		if txt == "" {
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") && !strings.HasPrefix(txt, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString(txt)
	}
	if b.Len() > 0 {
		e.turnText = b.String()
	}
}
