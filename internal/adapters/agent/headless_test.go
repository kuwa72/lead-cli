package agent

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// Flags below were confirmed against each CLI's `--help` on 2026-12-20
// (AGENTS.md test rule 2: never guess external CLI flags).
func TestHeadlessArgv_MapsVerifiedFlags(t *testing.T) {
	const p = "Issue #7: do it"
	cases := []struct {
		agent string
		want  []string
	}{
		{"claude", []string{"claude", "-p", "--dangerously-skip-permissions", "--output-format", "stream-json", "--verbose", p}},
		{"codex", []string{"codex", "exec", "--dangerously-bypass-approvals-and-sandbox", "--json", p}},
		{"agy", []string{"agy", "--dangerously-skip-permissions", "--print-timeout", "24h0m0s", "--output-format", "stream-json", "-p", p}},
		{"", []string{"agy", "--dangerously-skip-permissions", "--print-timeout", "24h0m0s", "--output-format", "stream-json", "-p", p}},
		{"gemini", []string{"gemini", "-y", "-o", "stream-json", "-p", p}},
		{"opencode", []string{"opencode", "run", "--auto", "--format", "json", p}},
		{"devin", []string{"devin", "--permission-mode", "dangerous", "-p", p}},
	}
	for _, c := range cases {
		got, err := HeadlessArgv(c.agent, p)
		if err != nil {
			t.Fatalf("%q: unexpected error %v", c.agent, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: argv = %q, want %q", c.agent, got, c.want)
		}
	}
}

func TestReadOnlyArgv_MapsVerifiedFlags(t *testing.T) {
	const p = "Review PR #7"
	cases := []struct {
		agent string
		want  []string
	}{
		{"claude", []string{"claude", "-p", "--permission-mode", "plan", "--output-format", "stream-json", "--verbose", p}},
		{"codex", []string{"codex", "exec", "--sandbox", "read-only", "--json", p}},
		{"agy", []string{"agy", "--mode", "plan", "--print-timeout", "24h0m0s", "--output-format", "stream-json", "-p", p}},
		{"", []string{"agy", "--mode", "plan", "--print-timeout", "24h0m0s", "--output-format", "stream-json", "-p", p}},
		{"gemini", []string{"gemini", "--approval-mode", "plan", "-o", "stream-json", "-p", p}},
		{"opencode", []string{"opencode", "run", "--agent", "plan", "--auto", "--format", "json", p}},
		{"devin", []string{"devin", "--permission-mode", "normal", "-p", p}},
	}
	for _, c := range cases {
		got, err := ReadOnlyArgv(c.agent, p)
		if err != nil {
			t.Fatalf("%q: unexpected error %v", c.agent, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: argv = %q, want %q", c.agent, got, c.want)
		}
	}
}

func TestReadOnlyArgv_AgyPromptFollowsPrintFlag(t *testing.T) {
	const prompt = "Issue #348: keep -p adjacent to prompt in read-only mode"
	argv, err := ReadOnlyArgv("agy", prompt)
	if err != nil {
		t.Fatal(err)
	}
	pi, oi := -1, -1
	for i, a := range argv {
		switch a {
		case "-p":
			pi = i
		case "--output-format":
			oi = i
		}
	}
	if pi < 0 || pi+1 >= len(argv) || argv[pi+1] != prompt {
		t.Fatalf("token after -p = %v, want %q", argv, prompt)
	}
	if oi < 0 || oi > pi {
		t.Errorf("--output-format must precede -p (index %d vs -p at %d): %q", oi, pi, argv)
	}
}

func TestReadOnlyArgv_UnsupportedAgents(t *testing.T) {
	for _, name := range []string{"nope", "cursor"} {
		_, err := ReadOnlyArgv(name, "x")
		if !errors.Is(err, ErrHeadlessUnsupported) {
			t.Errorf("%q: err = %v, want ErrHeadlessUnsupported", name, err)
		}
	}
}

// issue #204: agy's own --print-timeout default is 5m, too short for
// headless spec drafting. Since issue #215 it is only a backstop — lead's
// stall watchdog ends runs — so it must sit far above the watchdog limits.
func TestHeadlessArgv_AgyPrintTimeout(t *testing.T) {
	argv, err := HeadlessArgv("agy", "p")
	if err != nil {
		t.Fatal(err)
	}
	timeout := argvValue(argv, "--print-timeout")
	if timeout == "" {
		t.Fatalf("agy argv missing --print-timeout: %q", argv)
	}
	d, err := time.ParseDuration(timeout)
	if err != nil || d < 12*time.Hour {
		t.Errorf("--print-timeout = %q, want a backstop well over the 3h max-runtime default", timeout)
	}
}

// issue #239: agy 1.4.7's -p/--print consumes the very next token as the
// prompt value, so `agy -p --print-timeout 24h0m0s <prompt>` made agy take
// "--print-timeout" as the prompt and reject the real one (exit status 2).
// The prompt must directly follow -p; every other flag must come before it.
func TestHeadlessArgv_AgyPromptFollowsPrintFlag(t *testing.T) {
	const prompt = "Issue #239: keep -p adjacent to the prompt"
	argv, err := HeadlessArgv("agy", prompt)
	if err != nil {
		t.Fatal(err)
	}
	pi, ti := -1, -1
	for i, a := range argv {
		switch a {
		case "-p":
			pi = i
		case "--print-timeout":
			ti = i
		}
	}
	if pi < 0 {
		t.Fatalf("agy argv missing -p: %q", argv)
	}
	if pi+1 >= len(argv) || argv[pi+1] != prompt {
		t.Errorf("token after -p = %q, want the prompt %q (argv: %q)", argv[pi+1], prompt, argv)
	}
	if ti < 0 || ti > pi {
		t.Errorf("--print-timeout must precede -p (index %d vs -p at %d): %q", ti, pi, argv)
	}
}

func argvValue(argv []string, flag string) string {
	for i, a := range argv {
		if a == flag && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func TestHeadlessArgv_UnsupportedAgents(t *testing.T) {
	for _, name := range []string{"nope", "cursor"} {
		_, err := HeadlessArgv(name, "x")
		if !errors.Is(err, ErrHeadlessUnsupported) {
			t.Errorf("%q: err = %v, want ErrHeadlessUnsupported", name, err)
		}
	}
}
