package watchdog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStuckReason(t *testing.T) {
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	touch := func(t *testing.T, mtime time.Time) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "agent.log")
		if err := os.WriteFile(p, []byte("out\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fresh := touch(t, now.Add(-time.Minute))
	stale := touch(t, now.Add(-time.Hour))
	cases := []struct {
		name    string
		log     string
		started time.Time
		idle    time.Duration
		maxRun  time.Duration
		stuck   bool
	}{
		{"active output", fresh, now.Add(-time.Hour), time.Minute * 30, time.Hour * 3, false},
		{"idle too long", stale, now.Add(-time.Hour), time.Minute * 30, time.Hour * 3, true},
		{"idle check disabled", stale, now.Add(-time.Hour), 0, time.Hour * 3, false},
		{"runtime exceeded", fresh, now.Add(-4 * time.Hour), time.Minute * 30, time.Hour * 3, true},
		{"runtime check disabled", fresh, now.Add(-4 * time.Hour), time.Minute * 30, 0, false},
		{"nothing known", "", time.Time{}, time.Minute * 30, time.Hour * 3, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := StuckReason(c.log, c.started, now, c.idle, c.maxRun)
			if (err != nil) != c.stuck {
				t.Errorf("StuckReason() = %v, want stuck=%v", err, c.stuck)
			}
		})
	}
}

func TestStuckReason_MessageMentionsDuration(t *testing.T) {
	now := time.Now()
	err := StuckReason("", now.Add(-time.Hour), now, 30*time.Minute, 0)
	if err == nil || !strings.Contains(err.Error(), "no output") {
		t.Fatalf("err = %v, want a no-output reason", err)
	}
}

func TestStalledError_UnwrapsReason(t *testing.T) {
	reason := errors.New("agent produced no output for 30m0s")
	err := &StalledError{Reason: reason}
	if !errors.Is(err, reason) {
		t.Errorf("StalledError does not unwrap: %v", err)
	}
	if !strings.Contains(err.Error(), "no output") {
		t.Errorf("Error() = %q, want the reason text", err.Error())
	}
}

func TestKillProcessGroup_GoneIsSuccess(t *testing.T) {
	// A pid that almost certainly does not exist: ESRCH counts as gone.
	if err := KillProcessGroup(1 << 30); err != nil {
		t.Errorf("KillProcessGroup on dead pid = %v, want nil", err)
	}
}

func TestDetectThrashing(t *testing.T) {
	writeLog := func(t *testing.T, content string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "agent.log")
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("missing and empty logs are safe", func(t *testing.T) {
		if _, _, ok := DetectThrashing("", DefaultThrashThreshold); ok {
			t.Error("empty path detected thrashing")
		}
		if _, _, ok := DetectThrashing(filepath.Join(t.TempDir(), "missing.log"), DefaultThrashThreshold); ok {
			t.Error("missing file detected thrashing")
		}
		empty := writeLog(t, "")
		if _, _, ok := DetectThrashing(empty, DefaultThrashThreshold); ok {
			t.Error("empty file detected thrashing")
		}
	})

	t.Run("non-positive threshold disables detection", func(t *testing.T) {
		p := writeLog(t, strings.Repeat("Error: connection refused\n", 10))
		if _, _, ok := DetectThrashing(p, 0); ok {
			t.Error("threshold=0 should disable thrashing detection")
		}
		if _, _, ok := DetectThrashing(p, -1); ok {
			t.Error("threshold=-1 should disable thrashing detection")
		}
	})

	t.Run("normal test progress does not false-positive", func(t *testing.T) {
		normal := strings.Join([]string{
			"=== RUN   TestOne",
			"--- PASS: TestOne (0.01s)",
			"PASS",
			"ok  github.com/kuwa72/lead-cli/internal/pkg 0.123s",
			"0 errors, 0 failed",
		}, "\n") + "\n"
		p := writeLog(t, strings.Repeat(normal, 8))
		if pat, cnt, ok := DetectThrashing(p, DefaultThrashThreshold); ok {
			t.Errorf("normal output false-positive: pattern=%q count=%d", pat, cnt)
		}
	})

	t.Run("below threshold or distinct errors do not trigger", func(t *testing.T) {
		below := writeLog(t, strings.Repeat("Error: exit status 1\n", DefaultThrashThreshold-1))
		if pat, cnt, ok := DetectThrashing(below, DefaultThrashThreshold); ok {
			t.Errorf("below threshold triggered: pattern=%q count=%d", pat, cnt)
		}
		distinct := writeLog(t, "FAIL: TestA\nFAIL: TestB\nFAIL: TestC\nFAIL: TestD\nFAIL: TestE\n")
		if pat, cnt, ok := DetectThrashing(distinct, DefaultThrashThreshold); ok {
			t.Errorf("distinct errors triggered: pattern=%q count=%d", pat, cnt)
		}
	})

	t.Run("consecutive identical error triggers", func(t *testing.T) {
		p := writeLog(t, strings.Repeat("Error: tool failed: permission denied\n", 5))
		pat, cnt, ok := DetectThrashing(p, DefaultThrashThreshold)
		if !ok {
			t.Fatal("expected thrashing to be detected")
		}
		if cnt < 5 {
			t.Errorf("count = %d, want >= 5", cnt)
		}
		if !strings.Contains(pat, "permission denied") {
			t.Errorf("pattern = %q, want permission denied", pat)
		}
	})

	t.Run("interleaved tool loop triggers", func(t *testing.T) {
		loop := "[tool] bash: go test ./...\nerror: undefined: FooBar\n"
		p := writeLog(t, strings.Repeat(loop, 5))
		pat, cnt, ok := DetectThrashing(p, DefaultThrashThreshold)
		if !ok {
			t.Fatal("expected interleaved tool loop thrashing to be detected")
		}
		if cnt < 5 || !strings.Contains(pat, "undefined: FooBar") {
			t.Errorf("got pattern=%q count=%d", pat, cnt)
		}
	})
}

func TestCheckHealth_KindsAndStuckReasonThrashing(t *testing.T) {
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	p := filepath.Join(t.TempDir(), "thrash.log")
	if err := os.WriteFile(p, []byte(strings.Repeat("fatal: unable to access repo\n", 6)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, now, now); err != nil {
		t.Fatal(err)
	}

	err := StuckReason(p, now.Add(-time.Minute), now, 30*time.Minute, 3*time.Hour)
	if err == nil {
		t.Fatal("StuckReason = nil on fresh thrashing log, want thrashing error")
	}
	var hi *HealthIssue
	if !errors.As(err, &hi) {
		t.Fatalf("err = %T, want *HealthIssue", err)
	}
	if hi.Kind != KindThrashing {
		t.Errorf("Kind = %q, want %q", hi.Kind, KindThrashing)
	}
	if !strings.Contains(err.Error(), "thrashing") {
		t.Errorf("err = %q, want thrashing mention", err.Error())
	}
}
