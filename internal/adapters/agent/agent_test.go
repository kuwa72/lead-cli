package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

// mkDummyAgent installs a dummy agent exiting with exitCode.
func mkDummyAgent(t *testing.T, name string, exitCode int) string {
	t.Helper()
	return testutil.InstallDummy(t, name, "exit "+strconv.Itoa(exitCode))
}

func TestLaunch_AgyUsesInteractiveFlag(t *testing.T) {
	logPath := mkDummyAgent(t, "agy", 0)

	if err := New().Launch(context.Background(), "agy", "do stuff"); err != nil {
		t.Fatalf("Launch agy: %v", err)
	}
	log := testutil.LogText(t, logPath)
	if !strings.Contains(log, "<-i>") {
		t.Errorf("agy argv missing -i/--prompt-interactive flag, got:\n%s", log)
	}
	if !strings.Contains(log, "<do stuff>") {
		t.Errorf("agy argv missing prompt, got:\n%s", log)
	}
}

func TestLaunch_BatchMode(t *testing.T) {
	logPath := mkDummyAgent(t, "agy", 0)

	if err := New().LaunchForMode(context.Background(), "agy", "do batch", "batch"); err != nil {
		t.Fatalf("LaunchForMode agy batch: %v", err)
	}
	log := testutil.LogText(t, logPath)
	if !strings.Contains(log, "<--dangerously-skip-permissions>") {
		t.Errorf("agy batch argv missing --dangerously-skip-permissions, got:\n%s", log)
	}
	if !strings.Contains(log, "<-p>") {
		t.Errorf("agy batch argv missing -p, got:\n%s", log)
	}
	if !strings.Contains(log, "<--print-timeout>") || !strings.Contains(log, "<24h0m0s>") {
		t.Errorf("agy batch argv missing --print-timeout 24h0m0s, got:\n%s", log)
	}
}

func TestLaunch_InteractiveUsesAgentSpecificFlags(t *testing.T) {
	cases := []struct {
		name     string
		wantArgs []string
	}{
		{"agy", []string{"-i", "do stuff"}},
		{"devin", []string{"--", "do stuff"}},
		{"opencode", []string{"--prompt", "do stuff"}},
		{"claude", []string{"do stuff"}},
		{"codex", []string{"do stuff"}},
		{"gemini", []string{"do stuff"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logPath := mkDummyAgent(t, tc.name, 0)

			if err := New().Launch(context.Background(), tc.name, "do stuff"); err != nil {
				t.Fatalf("Launch %s: %v", tc.name, err)
			}
			log := testutil.LogText(t, logPath)
			var wantLines []string
			for _, arg := range tc.wantArgs {
				wantLines = append(wantLines, "<"+arg+">")
			}
			wantBlock := strings.Join(wantLines, "\n")
			if !strings.Contains(log, wantBlock) {
				t.Errorf("Launch %s argv mismatch:\nwant consecutive lines:\n%s\ngot:\n%s", tc.name, wantBlock, log)
			}
		})
	}
}

func TestLaunch_EmptyAgentDefaultsToAgy(t *testing.T) {
	logPath := mkDummyAgent(t, "agy", 0)

	if err := New().Launch(context.Background(), "", "do stuff"); err != nil {
		t.Fatalf("Launch default: %v", err)
	}
	log := testutil.LogText(t, logPath)
	if !strings.Contains(log, "<-i>") || !strings.Contains(log, "<do stuff>") {
		t.Errorf("default agent argv = \n%s, want agy -i <prompt>", log)
	}
}

func TestLaunch_MissingAgentReturnsTypedError(t *testing.T) {
	testutil.EmptyBin(t) // no agent binaries on PATH

	err := New().Launch(context.Background(), "agy", "do stuff")
	if err == nil {
		t.Fatal("Launch with no agent binary = nil error, want typed not-found error")
	}
	if !ports.IsBinaryNotFound(err) {
		t.Fatalf("Launch error = %v (%T), want BinaryNotFoundError for graceful fallback", err, err)
	}
}

func TestLaunch_NonZeroExitPropagates(t *testing.T) {
	mkDummyAgent(t, "agy", 2)

	err := New().Launch(context.Background(), "agy", "do stuff")
	if err == nil {
		t.Fatal("Launch with failing agent = nil error, want exit status propagation")
	}
	if ports.IsBinaryNotFound(err) {
		t.Fatalf("Launch error = %v, must not be classified as missing binary", err)
	}
	if !strings.Contains(err.Error(), "exit status 2") {
		t.Errorf("Launch error = %q, want exit status surfaced", err)
	}
}

func TestResolve(t *testing.T) {
	if got := Resolve(""); got != DefaultAgent {
		t.Errorf("Resolve(\"\") = %q, want default %q", got, DefaultAgent)
	}
	if got := Resolve("devin"); got != "devin" {
		t.Errorf("Resolve(devin) = %q, want devin", got)
	}
	if DefaultAgent != "agy" {
		t.Errorf("DefaultAgent = %q, want agy (legacy bin/hgf default)", DefaultAgent)
	}
}

func TestCommandString_BuildsReviewableCommand(t *testing.T) {
	// Legacy bin/hgf prepared these exact command strings in the new pane
	// for human review (not auto-sent), matching each CLI's `--help` syntax.
	cases := map[string]string{
		"agy":      `agy -i "hello"`,
		"devin":    `devin -- "hello"`,
		"opencode": `opencode --prompt "hello"`,
		"claude":   `claude "hello"`,
		"codex":    `codex "hello"`,
		"gemini":   `gemini "hello"`,
	}
	for agentName, want := range cases {
		if got := CommandString(agentName, "hello"); got != want {
			t.Errorf("CommandString(%s) = %q, want %q", agentName, got, want)
		}
	}
	if got := CommandString("", "hello"); got != `agy -i "hello"` {
		t.Errorf("CommandString default = %q, want agy form", got)
	}
}

func TestCommandStringForMode(t *testing.T) {
	cases := []struct {
		agent   string
		mode    string
		want    string
		wantErr bool
	}{
		{"agy", "interactive", `agy -i "hello"`, false},
		{"devin", "interactive", `devin -- "hello"`, false},
		{"opencode", "interactive", `opencode --prompt "hello"`, false},
		{"agy", "batch", `agy --dangerously-skip-permissions --print-timeout 24h0m0s --output-format stream-json -p "hello"`, false},
		{"agy", "dangerous", `agy --dangerously-skip-permissions --print-timeout 24h0m0s --output-format stream-json -p "hello"`, false},
		{"claude", "batch", `claude -p --dangerously-skip-permissions --output-format stream-json --verbose "hello"`, false},
		{"codex", "batch", `codex exec --dangerously-bypass-approvals-and-sandbox --json "hello"`, false},
		{"gemini", "batch", `gemini -y -o stream-json -p "hello"`, false},
		{"opencode", "batch", `opencode run --auto --format json "hello"`, false},
		{"devin", "batch", `devin --permission-mode dangerous -p "hello"`, false},
		{"unknown", "batch", "", true},
	}
	for _, tc := range cases {
		got, err := CommandStringForMode(tc.agent, "hello", tc.mode)
		if tc.wantErr {
			if err == nil {
				t.Errorf("CommandStringForMode(%s, %s) wanted error, got nil", tc.agent, tc.mode)
			}
			continue
		}
		if err != nil {
			t.Errorf("CommandStringForMode(%s, %s) unexpected error: %v", tc.agent, tc.mode, err)
			continue
		}
		if got != tc.want {
			t.Errorf("CommandStringForMode(%s, %s) = %q, want %q", tc.agent, tc.mode, got, tc.want)
		}
	}
}

func TestArgvForMode(t *testing.T) {
	cases := []struct {
		agent   string
		mode    string
		want    []string
		wantErr bool
	}{
		{"agy", "interactive", []string{"-i", "hello"}, false},
		{"devin", "interactive", []string{"--", "hello"}, false},
		{"opencode", "interactive", []string{"--prompt", "hello"}, false},
		{"agy", "batch", []string{"--dangerously-skip-permissions", "--print-timeout", "24h0m0s", "--output-format", "stream-json", "-p", "hello"}, false},
		{"claude", "batch", []string{"-p", "--dangerously-skip-permissions", "--output-format", "stream-json", "--verbose", "hello"}, false},
		{"codex", "batch", []string{"exec", "--dangerously-bypass-approvals-and-sandbox", "--json", "hello"}, false},
		{"gemini", "batch", []string{"-y", "-o", "stream-json", "-p", "hello"}, false},
		{"unknown", "batch", nil, true},
	}
	for _, tc := range cases {
		got, err := ArgvForMode(tc.agent, "hello", tc.mode)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ArgvForMode(%s, %s) wanted error, got nil", tc.agent, tc.mode)
			}
			continue
		}
		if err != nil {
			t.Errorf("ArgvForMode(%s, %s) unexpected error: %v", tc.agent, tc.mode, err)
			continue
		}
		if strings.Join(got, " ") != strings.Join(tc.want, " ") {
			t.Errorf("ArgvForMode(%s, %s) = %v, want %v", tc.agent, tc.mode, got, tc.want)
		}
	}
}

func TestLaunch_RunsInSpecifiedDir(t *testing.T) {
	tmpDir := t.TempDir()
	pwdLog := filepath.Join(tmpDir, "pwd.log")
	testutil.InstallDummy(t, "agy", "pwd >> "+pwdLog+"\nexit 0")

	targetDir := filepath.Join(tmpDir, "worktree")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}

	l := &Launcher{Dir: targetDir}
	if err := l.Launch(context.Background(), "agy", "test"); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	content, err := os.ReadFile(pwdLog)
	if err != nil {
		t.Fatalf("ReadFile pwd.log: %v", err)
	}
	gotDir := strings.TrimSpace(string(content))
	realTarget, _ := filepath.EvalSymlinks(targetDir)
	realGot, _ := filepath.EvalSymlinks(gotDir)
	if realGot != realTarget {
		t.Errorf("Launcher ran in %q, want %q", gotDir, targetDir)
	}
}

func TestLaunchInDir_AllKnownAgents(t *testing.T) {
	tmpDir := t.TempDir()

	for _, name := range KnownAgents {
		pwdLog := filepath.Join(tmpDir, name+"_pwd.log")
		testutil.InstallDummy(t, name, "pwd >> "+pwdLog+"\nexit 0")

		targetDir := filepath.Join(tmpDir, "worktree-"+name)
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}

		l := New()
		if err := l.LaunchInDir(context.Background(), targetDir, name, "test", "interactive"); err != nil {
			t.Fatalf("LaunchInDir %s: %v", name, err)
		}

		content, err := os.ReadFile(pwdLog)
		if err != nil {
			t.Fatalf("ReadFile %s: %v", pwdLog, err)
		}
		gotDir := strings.TrimSpace(string(content))
		realTarget, _ := filepath.EvalSymlinks(targetDir)
		realGot, _ := filepath.EvalSymlinks(gotDir)
		if realGot != realTarget {
			t.Errorf("LaunchInDir for %s ran in %q, want %q", name, gotDir, targetDir)
		}
	}
}

func TestIsAuthErrorAndFailoverError(t *testing.T) {
	authCases := []string{
		"Error: 401 Unauthorized",
		"OAuth session expired. Please run login again.",
		"Invalid 'Authorization' header",
		"authentication failed: token invalid",
		"You are not logged in.",
		"login required to continue",
	}
	for _, msg := range authCases {
		if !IsAuthError(msg) {
			t.Errorf("IsAuthError(%q) = false, want true", msg)
		}
		if !IsFailoverError(msg) {
			t.Errorf("IsFailoverError(%q) = false, want true", msg)
		}
	}

	quotaCases := []string{
		"429 Too Many Requests",
		"API rate limit exceeded",
		"insufficient_quota",
	}
	for _, msg := range quotaCases {
		if IsAuthError(msg) {
			t.Errorf("IsAuthError(%q) = true for quota error, want false", msg)
		}
		if !IsFailoverError(msg) {
			t.Errorf("IsFailoverError(%q) = false for quota error, want true", msg)
		}
	}

	nonFailoverCases := []string{
		"",
		"unexpected syntax error",
		"exit status 1",
		"FAIL: TestFoo expected 1 got 2",
	}
	for _, msg := range nonFailoverCases {
		if IsAuthError(msg) {
			t.Errorf("IsAuthError(%q) = true, want false", msg)
		}
		if IsFailoverError(msg) {
			t.Errorf("IsFailoverError(%q) = true, want false", msg)
		}
	}
}
