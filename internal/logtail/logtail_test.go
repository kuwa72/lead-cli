package logtail

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func writeLog(t *testing.T, lines int) string {
	t.Helper()
	var b strings.Builder
	for i := 1; i <= lines; i++ {
		b.WriteString("line " + strconv.Itoa(i) + "\n")
	}
	p := filepath.Join(t.TempDir(), "agent.log")
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTailReturnsLastLines(t *testing.T) {
	p := writeLog(t, 10)
	got := Tail(p, 3, 1<<20)
	if got != "line 8\nline 9\nline 10\n" {
		t.Errorf("Tail = %q, want last 3 lines", got)
	}
}

func TestTailCapsBytes(t *testing.T) {
	p := writeLog(t, 100)
	got := Tail(p, 1000, 100)
	if len(got) > 100 {
		t.Errorf("Tail len = %d, want within 100 bytes", len(got))
	}
	if !strings.HasSuffix(got, "line 100\n") {
		t.Errorf("Tail must end at the log end, got %q", got)
	}
}

func TestTailMissingFileIsEmpty(t *testing.T) {
	if got := Tail(filepath.Join(t.TempDir(), "missing.log"), 30, 8192); got != "" {
		t.Errorf("Tail missing = %q, want empty", got)
	}
	if got := Tail("", 30, 8192); got != "" {
		t.Errorf("Tail empty path = %q, want empty", got)
	}
}

func TestSummarizeText_ClaudeStreamJSON(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Inspecting ledger package"},{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"internal/ledger/ledger.go"}}],"usage":{"input_tokens":500,"output_tokens":80}}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t2","name":"Edit","input":{"file_path":"internal/ledger/ledger.go"}},{"type":"text","text":"Running unit tests now"}],"usage":{"input_tokens":700,"output_tokens":120}}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"All tests passed","total_cost_usd":0.0425,"usage":{"input_tokens":1200,"output_tokens":200}}`,
	}, "\n")

	got := SummarizeText(raw)
	if got.Format != "jsonl" {
		t.Fatalf("Format = %q, want jsonl", got.Format)
	}
	if got.ToolCalls != 2 {
		t.Errorf("ToolCalls = %d, want 2", got.ToolCalls)
	}
	if got.LastTool != "Edit" {
		t.Errorf("LastTool = %q, want Edit", got.LastTool)
	}
	if got.LastStep != "All tests passed" {
		t.Errorf("LastStep = %q, want All tests passed", got.LastStep)
	}
	if got.LastError != "" {
		t.Errorf("LastError = %q, want empty", got.LastError)
	}
	if got.InputTokens != 1200 || got.OutputTokens != 200 {
		t.Errorf("tokens = (%d, %d), want (1200, 200)", got.InputTokens, got.OutputTokens)
	}
	if got.CostUSD < 0.042 || got.CostUSD > 0.043 {
		t.Errorf("CostUSD = %v, want 0.0425", got.CostUSD)
	}
}

func TestSummarizeText_CodexJSONL(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th_1"}`,
		`{"type":"item.started","item":{"id":"i1","type":"command_execution","command":"go test ./..."}}`,
		`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"go test ./...","exit_code":0,"status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"Tests failed on edge case"}}`,
		`{"type":"item.completed","item":{"id":"i3","type":"command_execution","command":"go test ./internal/cli","exit_code":1,"status":"failed","aggregated_output":"FAIL internal/cli"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":800,"output_tokens":150}}`,
		`{"type":"turn.completed","usage":{"input_tokens":300,"output_tokens":50}}`,
	}, "\n")

	got := SummarizeText(raw)
	if got.Format != "jsonl" {
		t.Fatalf("Format = %q, want jsonl", got.Format)
	}
	if got.ToolCalls != 2 {
		t.Errorf("ToolCalls = %d, want 2 (started+completed deduplicated)", got.ToolCalls)
	}
	if got.LastTool != "command_execution" {
		t.Errorf("LastTool = %q, want command_execution", got.LastTool)
	}
	if got.LastError == "" || !strings.Contains(got.LastError, "FAIL internal/cli") {
		t.Errorf("LastError = %q, want FAIL internal/cli", got.LastError)
	}
	if got.InputTokens != 1100 || got.OutputTokens != 200 {
		t.Errorf("tokens = (%d, %d), want (1100, 200)", got.InputTokens, got.OutputTokens)
	}
}

func TestSummarizeText_OpenCodeAndGeminiJSONL(t *testing.T) {
	opencode := strings.Join([]string{
		`{"type":"step_start","part":{"type":"step-start"}}`,
		`{"type":"tool_use","part":{"type":"tool","tool":"bash","state":{"status":"completed","title":"Run tests"}}}`,
		`{"type":"text","part":{"type":"text","text":"Implemented fix"}}`,
		`{"type":"step_finish","part":{"type":"step-finish","cost":0.015,"tokens":{"input":400,"output":90}}}`,
	}, "\n")
	got := SummarizeText(opencode)
	if got.Format != "jsonl" || got.ToolCalls != 1 || got.LastTool != "bash" {
		t.Fatalf("opencode summary = %+v", got)
	}
	if got.LastStep != "Implemented fix" {
		t.Errorf("opencode LastStep = %q", got.LastStep)
	}
	if got.InputTokens != 400 || got.OutputTokens != 90 || got.CostUSD < 0.014 {
		t.Errorf("opencode usage = %+v", got)
	}

	gemini := strings.Join([]string{
		`{"type":"tool_use","tool_name":"read_file","tool_id":"g1"}`,
		`{"type":"tool_result","tool_id":"g1","status":"error","error":{"message":"permission denied"}}`,
		`{"type":"message","role":"assistant","content":"Retrying without protected path"}`,
		`{"type":"result","status":"success","stats":{"input_tokens":600,"output_tokens":110}}`,
	}, "\n")
	gemGot := SummarizeText(gemini)
	if gemGot.Format != "jsonl" || gemGot.ToolCalls != 1 || gemGot.LastTool != "read_file" {
		t.Fatalf("gemini summary = %+v", gemGot)
	}
	if !strings.Contains(gemGot.LastError, "permission denied") {
		t.Errorf("gemini LastError = %q", gemGot.LastError)
	}
	if gemGot.InputTokens != 600 || gemGot.OutputTokens != 110 {
		t.Errorf("gemini tokens = (%d, %d)", gemGot.InputTokens, gemGot.OutputTokens)
	}
}

func TestSummarizeText_PlainTextAndCorruptJSON(t *testing.T) {
	plain := "[agy] step 1: reading files\nFAIL\tgithub.com/kuwa72/lead-cli/internal/cli\nerror: exit status 1\n[agy] cleanup done\n"
	got := SummarizeText(plain)
	if got.Format != "text" {
		t.Fatalf("Format = %q, want text", got.Format)
	}
	if got.LastStep != "[agy] cleanup done" {
		t.Errorf("LastStep = %q, want last non-empty line", got.LastStep)
	}
	if got.LastError != "error: exit status 1" {
		t.Errorf("LastError = %q, want error: exit status 1", got.LastError)
	}

	mixed := "{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"tool_use\",\"name\":\"Bash\"}]}}\n{corrupt json line\n{\"type\":\"error\",\"message\":\"rate limit exceeded\"}\n"
	mgot := SummarizeText(mixed)
	if mgot.Format != "jsonl" {
		t.Fatalf("mixed Format = %q, want jsonl", mgot.Format)
	}
	if mgot.ToolCalls != 1 || mgot.LastTool != "Bash" {
		t.Errorf("mixed tools = (%d, %q)", mgot.ToolCalls, mgot.LastTool)
	}
	if mgot.LastError != "rate limit exceeded" {
		t.Errorf("mixed LastError = %q", mgot.LastError)
	}
}

func TestSummarize_EmptyAndLargeFileTailCap(t *testing.T) {
	emptyPath := filepath.Join(t.TempDir(), "empty.log")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Summarize(emptyPath)
	if err != nil {
		t.Fatalf("Summarize empty: %v", err)
	}
	if s.Format != "text" || s.ToolCalls != 0 || s.LastStep != "" {
		t.Errorf("empty summary = %+v", s)
	}

	// File larger than 256KB tail cap: only tail chunk is read safely.
	largePath := filepath.Join(t.TempDir(), "large.log")
	padding := strings.Repeat(`{"type":"assistant","message":{"content":[{"type":"text","text":"old line"}]}}`+"\n", 4000)
	tail := `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write"},{"type":"text","text":"finished tail"}]}}` + "\n"
	if err := os.WriteFile(largePath, []byte(padding+tail), 0o644); err != nil {
		t.Fatal(err)
	}
	ls, err := Summarize(largePath)
	if err != nil {
		t.Fatalf("Summarize large: %v", err)
	}
	if ls.Format != "jsonl" || ls.LastTool != "Write" || ls.LastStep != "finished tail" {
		t.Errorf("large summary = %+v", ls)
	}
}

func TestSummarizeText_AgyStreamJSON(t *testing.T) {
	raw := strings.Join([]string{
		`{"event":"init","conversation_id":"c1","init":{"cwd":"/tmp/repo"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"c1","step_index":0,"state":"DONE","step_type":"user_input"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"read_file"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"c1","step_index":1,"state":"DONE","step_type":"tool","tool_name":"read_file"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"c1","step_index":2,"state":"ACTIVE","step_type":"agent_response","text_delta":"VERDICT: "}}`,
		`{"event":"step_update","step_update":{"conversation_id":"c1","step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"pass\n","usage":{"input_tokens":18000,"output_tokens":320}}}`,
		`{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"VERDICT: pass\n","usage":{"input_tokens":18899,"output_tokens":340}}}`,
	}, "\n")

	got := SummarizeText(raw)
	if got.Format != "jsonl" {
		t.Fatalf("Format = %q, want jsonl", got.Format)
	}
	if got.ToolCalls != 1 || got.LastTool != "read_file" {
		t.Errorf("tools = (%d, %q), want (1, read_file)", got.ToolCalls, got.LastTool)
	}
	if got.LastStep != "VERDICT: pass" {
		t.Errorf("LastStep = %q, want VERDICT: pass", got.LastStep)
	}
	if got.InputTokens != 18899 || got.OutputTokens != 340 {
		t.Errorf("tokens = (%d, %d), want (18899, 340)", got.InputTokens, got.OutputTokens)
	}

	errRaw := strings.Join([]string{
		`{"event":"init","conversation_id":"c2"}`,
		`{"event":"result","result":{"conversation_id":"c2","status":"ERROR","error":"print timeout after 5s"}}`,
	}, "\n")
	egot := SummarizeText(errRaw)
	if !strings.Contains(egot.LastError, "print timeout after 5s") {
		t.Errorf("agy error LastError = %q, want print timeout", egot.LastError)
	}
}

func TestExtractAssistantText_CLIFormats(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "claude result wins over earlier assistant chatter",
			raw: strings.Join([]string{
				`{"type":"system","subtype":"init"}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"Reading diff..."},{"type":"tool_use","id":"t1","name":"Read"}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"## Review\nVERDICT: pass"}]}}`,
				`{"type":"result","subtype":"success","is_error":false,"result":"## Review\nVERDICT: pass"}`,
			}, "\n"),
			want: "## Review\nVERDICT: pass",
		},
		{
			name: "claude assistant fallback when result absent",
			raw: strings.Join([]string{
				`{"type":"assistant","message":{"content":[{"type":"text","text":"first turn"}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"final turn"}]}}`,
			}, "\n"),
			want: "final turn",
		},
		{
			name: "codex agent_message takes last message",
			raw: strings.Join([]string{
				`{"type":"thread.started","thread_id":"th_1"}`,
				`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"inspecting files"}}`,
				`{"type":"item.completed","item":{"id":"i2","type":"command_execution","command":"go test"}}`,
				`{"type":"item.completed","item":{"id":"i3","type":"agent_message","text":"SMOKE: pass"}}`,
			}, "\n"),
			want: "SMOKE: pass",
		},
		{
			name: "gemini streaming delta messages",
			raw: strings.Join([]string{
				`{"type":"message","role":"assistant","content":"Checking repo"}`,
				`{"type":"tool_use","tool_name":"read_file","tool_id":"g1"}`,
				`{"type":"message","role":"assistant","content":"VERDICT: ","delta":true}`,
				`{"type":"message","role":"assistant","content":"pass","delta":true}`,
				`{"type":"result","status":"success","stats":{"input_tokens":100,"output_tokens":10}}`,
			}, "\n"),
			want: "VERDICT: pass",
		},
		{
			name: "gemini result response overrides",
			raw: strings.Join([]string{
				`{"type":"message","role":"assistant","content":"partial"}`,
				`{"type":"result","status":"success","response":"[{\"title\":\"t\",\"body\":\"b\"}]"}`,
			}, "\n"),
			want: `[{"title":"t","body":"b"}]`,
		},
		{
			name: "opencode text events in final step",
			raw: strings.Join([]string{
				`{"type":"step_start","part":{"type":"step-start"}}`,
				`{"type":"text","part":{"type":"text","text":"thinking..."}}`,
				`{"type":"tool_use","part":{"type":"tool","tool":"read"}}`,
				`{"type":"step_start","part":{"type":"step-start"}}`,
				`{"type":"text","part":{"type":"text","text":"VERDICT: "}}`,
				`{"type":"text","part":{"type":"text","text":"needs-work"}}`,
				`{"type":"step_finish","part":{"type":"step-finish","cost":0.01}}`,
			}, "\n"),
			want: "VERDICT: needs-work",
		},
		{
			name: "agy stream-json result response",
			raw: strings.Join([]string{
				`{"event":"init","conversation_id":"c1"}`,
				`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"OK"}}`,
				`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"\n"}}`,
				`{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"## Summary\nVERDICT: pass\n"}}`,
			}, "\n"),
			want: "## Summary\nVERDICT: pass\n",
		},
		{
			name: "agy stream-json deltas without result",
			raw: strings.Join([]string{
				`{"event":"init","conversation_id":"c1"}`,
				`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"SMOKE: "}}`,
				`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"pass"}}`,
			}, "\n"),
			want: "SMOKE: pass",
		},
		{
			name: "mixed corrupt json lines skipped",
			raw: strings.Join([]string{
				`not json warning`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"VERDICT: pass"}]}}`,
				`{corrupt json`,
			}, "\n"),
			want: "VERDICT: pass",
		},
		{
			name: "plain text passes through unmodified",
			raw:  "## Findings\nEverything looks good.\nVERDICT: pass\n",
			want: "## Findings\nEverything looks good.\nVERDICT: pass\n",
		},
		{
			name: "single json draft object passes through unmodified",
			raw:  `{"title":"old","body":"new body"}`,
			want: `{"title":"old","body":"new body"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractAssistantText(tc.raw); got != tc.want {
				t.Errorf("ExtractAssistantText() = %q, want %q", got, tc.want)
			}
		})
	}
}
