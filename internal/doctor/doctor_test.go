package doctor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kuwa72/lead-cli/internal/landing"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/testutil"
)

var (
	errMissing  = errors.New("missing")
	errAuthBoom = errors.New("auth boom")
)

func baseDeps() Deps {
	return Deps{
		Gh:            &testutil.FakeGhClient{},
		LookPath:      func(string) (string, error) { return "", errMissing },
		Home:          "/nonexistent-home",
		Version:       "v0.0.0-test",
		GenCompletion: func(string) (string, error) { return "gen", nil },
	}
}

func findCheck(r Report, name string) Check {
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	return Check{}
}

func TestRun_AuthFailureFailsRequired(t *testing.T) {
	d := baseDeps()
	d.Gh = &testutil.FakeGhClient{AuthErr: errAuthBoom}

	rep := Run(d)
	if rep.OK() {
		t.Error("doctor with gh auth failure = OK, want required failure")
	}
	auth := findCheck(rep, "gh auth")
	if auth.OK || !auth.Required {
		t.Errorf("gh auth check = %+v, want required failure", auth)
	}
	if !strings.Contains(auth.Detail, "gh auth login") {
		t.Errorf("auth detail = %q, want login guidance", auth.Detail)
	}
}

func TestRun_OptionalShortagesDoNotFail(t *testing.T) {
	// No agents, no completion: all optional → still OK
	// as long as gh auth passes.
	rep := Run(baseDeps())
	if !rep.OK() {
		t.Errorf("doctor with only optional gaps = fail; checks: %+v", rep.Checks)
	}
	for _, name := range []string{"agents", "completion", "keybinding"} {
		c := findCheck(rep, name)
		if c.Required {
			t.Errorf("%s marked required, want optional", name)
		}
		if c.OK {
			t.Errorf("%s = ok with nothing present", name)
		}
	}
}

func TestRun_AgentsDetected(t *testing.T) {
	d := baseDeps()
	d.LookPath = func(name string) (string, error) {
		if name == "agy" {
			return "/bin/" + name, nil
		}
		return "", errMissing
	}

	rep := Run(d)
	if c := findCheck(rep, "agents"); !c.OK || !strings.Contains(c.Detail, "agy") {
		t.Errorf("agents check = %+v, want agy listed", c)
	}
}

func TestRun_OfflineSkipsNetworkProbe(t *testing.T) {
	d := baseDeps()
	fake := &testutil.FakeGhClient{ApiUserLogin: "octocat"}
	d.Gh = fake
	d.Offline = true

	rep := Run(d)
	if c := findCheck(rep, "github api"); c.OK || !strings.Contains(c.Detail, "skipped") {
		t.Errorf("api check offline = %+v, want skipped", c)
	}
}

func TestRun_OnlineProbesAPI(t *testing.T) {
	d := baseDeps()
	d.Gh = &testutil.FakeGhClient{ApiUserLogin: "octocat"}

	rep := Run(d)
	if c := findCheck(rep, "github api"); !c.OK || !strings.Contains(c.Detail, "octocat") {
		t.Errorf("api check = %+v, want login detail", c)
	}
}

// Issue #67/#200: repository-side gates are optional warnings when a
// GitHub origin is known (missing protection no longer blocks dispatch).
func TestRun_UnprotectedDefaultBranchWarnsWithGuidance(t *testing.T) {
	d := baseDeps()
	fake := &testutil.FakeGhClient{DefaultBranch: "trunk"} // Protection zero: 404 + no rulesets
	d.Gh = fake
	d.Repo = "o/r"

	rep := Run(d)
	if !rep.OK() {
		t.Errorf("doctor on unprotected repo = fail, want OK with optional warnings; checks: %+v", rep.Checks)
	}
	prot := findCheck(rep, CheckBranchProtection)
	if prot.OK || prot.Required || !strings.Contains(prot.Detail, "trunk") || !strings.Contains(prot.Detail, "ruleset") {
		t.Errorf("protection check = %+v, want optional warning naming the branch with fix guidance", prot)
	}
	req := findCheck(rep, CheckRequiredChecks)
	if req.OK || req.Required || !strings.Contains(req.Detail, "required") {
		t.Errorf("required-checks check = %+v, want optional warning with guidance", req)
	}
	auto := findCheck(rep, CheckAutoMerge)
	if auto.OK || auto.Required || !strings.Contains(auto.Detail, "--merge") || !strings.Contains(auto.Detail, "gh repo edit --enable-auto-merge") {
		t.Errorf("auto-merge check = %+v, want optional gap with fallback note and gh CLI hint", auto)
	}
	if got := fake.ProtectionCalls; len(got) != 1 || got[0] != "o/r@trunk" {
		t.Errorf("protection asked for %v, want the default branch reported by gh", got)
	}
}

func TestRun_ProtectedRepoWithRequiredChecksPasses(t *testing.T) {
	d := baseDeps()
	d.Gh = &testutil.FakeGhClient{
		Protection:       ports.BranchProtection{Protected: true, RequiresPR: true, RequiredChecks: []string{"test", "lint"}},
		AutoMergeAllowed: true,
	}
	d.Repo = "o/r"

	rep := Run(d)
	if !rep.OK() {
		t.Errorf("doctor on protected repo = fail; checks: %+v", rep.Checks)
	}
	if c := findCheck(rep, CheckRequiredChecks); !c.OK || !strings.Contains(c.Detail, "test, lint") {
		t.Errorf("required-checks = %+v, want OK listing contexts", c)
	}
	if c := findCheck(rep, CheckBranchProtection); !c.OK || !strings.Contains(c.Detail, "PR required") {
		t.Errorf("protection = %+v, want OK with PR required", c)
	}
	if c := findCheck(rep, CheckAutoMerge); !c.OK {
		t.Errorf("auto-merge = %+v, want OK", c)
	}
}

func TestRun_ProtectionSkippedWithoutRepoOrOffline(t *testing.T) {
	rep := Run(baseDeps()) // Repo == ""
	if !rep.OK() {
		t.Errorf("doctor outside a GitHub repo = fail; checks: %+v", rep.Checks)
	}
	if c := findCheck(rep, CheckBranchProtection); c.Required || !strings.Contains(c.Detail, "skipped") {
		t.Errorf("protection without repo = %+v, want optional skipped", c)
	}

	d := baseDeps()
	d.Repo = "o/r"
	d.Offline = true
	fake := &testutil.FakeGhClient{}
	d.Gh = fake
	rep = Run(d)
	if c := findCheck(rep, CheckRequiredChecks); c.Required || !strings.Contains(c.Detail, "offline") {
		t.Errorf("required checks offline = %+v, want skipped", c)
	}
	if len(fake.ProtectionCalls) != 0 {
		t.Errorf("offline doctor called gh api: %v", fake.ProtectionCalls)
	}
}

func TestRun_ProtectionAPIErrorIsOptionalWarning(t *testing.T) {
	d := baseDeps()
	d.Gh = &testutil.FakeGhClient{ProtectionErr: errors.New("HTTP 403")}
	d.Repo = "o/r"
	rep := Run(d)
	if c := findCheck(rep, CheckBranchProtection); c.OK || c.Required || !strings.Contains(c.Detail, "HTTP 403") {
		t.Errorf("protection on API error = %+v, want optional warning surfacing the error", c)
	}
}

func TestProtectionGapMentionsDispatch(t *testing.T) {
	// Issue #197/#200: a protection gap must connect the cause to safe
	// unattended dispatch as an optional warning.
	d := baseDeps()
	d.Gh = &testutil.FakeGhClient{}
	d.Repo = "o/r"
	rep := Run(d)
	for _, name := range []string{CheckBranchProtection, CheckRequiredChecks} {
		c := findCheck(rep, name)
		if c.OK || c.Required || !strings.Contains(c.Detail, "dispatch") {
			t.Errorf("%s = %+v, want optional warning mentioning dispatch", name, c)
		}
	}
}

func TestReport_JSONShape(t *testing.T) {
	rep := Run(baseDeps())
	raw := rep.JSON()
	for _, want := range []string{`"name"`, `"required"`, `"ok"`, `"gh auth"`} {
		if !strings.Contains(raw, want) {
			t.Errorf("doctor JSON missing %s:\n%s", want, raw)
		}
	}
}

func TestRun_ProjectCheckFollowsEnable(t *testing.T) {
	// No Root: no project check (user-environment-only diagnosis).
	rep := Run(baseDeps())
	if got := findCheck(rep, "project"); got.Name != "" {
		t.Errorf("project check without Root = %+v, want absent", got)
	}
	// Root without a managed block: optional failure guiding to `lead enable`.
	root := t.TempDir()
	d := baseDeps()
	d.Root = root
	rep = Run(d)
	proj := findCheck(rep, "project")
	if proj.Name == "" {
		t.Fatal("project check missing with Root set")
	}
	if proj.Required {
		t.Errorf("project check = required, want optional: %+v", proj)
	}
	if proj.OK {
		t.Errorf("project check = ok without a managed block: %+v", proj)
	}
	if !strings.Contains(proj.Detail, "lead enable") {
		t.Errorf("project detail = %q, want `lead enable` guidance", proj.Detail)
	}
	if rep.OK() != true {
		t.Errorf("rep.OK() = false on optional project gap, want true")
	}
	// Root with a managed block: ok.
	agents := "<!-- lead-flow begin (managed by `lead enable`; do not edit) -->\ntest\n<!-- lead-flow end -->\n"
	if err := os.WriteFile(root+"/AGENTS.md", []byte(agents), 0o644); err != nil {
		t.Fatal(err)
	}
	rep = Run(d)
	if proj := findCheck(rep, "project"); !proj.OK {
		t.Errorf("project check = %+v, want ok with a managed block", proj)
	}
}

func TestRun_InboxConfigAgentsAndStaleLocksLandingOffline(t *testing.T) {
	stateDir := t.TempDir()
	d := baseDeps()
	d.Offline = true
	d.StateDir = stateDir
	d.LookPath = func(name string) (string, error) {
		if name == "claude" || name == "codex" {
			return "/usr/bin/" + name, nil
		}
		return "", errMissing
	}

	// 1. Invalid JSON inbox-config.json -> optional warning
	cfgPath := filepath.Join(stateDir, "inbox-config.json")
	if err := os.WriteFile(cfgPath, []byte("{invalid"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := Run(d)
	if !rep.OK() {
		t.Fatalf("rep.OK() = false on invalid inbox-config.json, want true (optional warning)")
	}
	if c := findCheck(rep, "inbox-config"); c.Name == "" || c.OK {
		t.Errorf("inbox-config on invalid JSON = %+v, want non-OK check", c)
	}

	// 2. Valid JSON with missing role agents (spec=gemini, fallbacks=[opencode])
	validCfg := `{"agent":"claude","agents":{"impl":"claude","spec":"gemini","review":"codex","fallbacks":["opencode"]}}`
	if err := os.WriteFile(cfgPath, []byte(validCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	rep = Run(d)
	if c := findCheck(rep, "inbox-config"); !c.OK {
		t.Errorf("inbox-config on valid JSON = %+v, want OK", c)
	}
	ca := findCheck(rep, "configured agents")
	if ca.Name == "" || ca.OK || !strings.Contains(ca.Detail, "gemini") || !strings.Contains(ca.Detail, "opencode") {
		t.Errorf("configured agents with missing binaries = %+v, want missing gemini/opencode", ca)
	}

	// 3. All configured role agents present on PATH -> OK
	d.LookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	rep = Run(d)
	if ca := findCheck(rep, "configured agents"); !ca.OK {
		t.Errorf("configured agents when all on PATH = %+v, want OK", ca)
	}

	// 4. Stale locks/*.lock and landing/*.json detected offline
	locksDir := filepath.Join(stateDir, "locks")
	if err := os.MkdirAll(locksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locksDir, "o-r.lock"), []byte(`{"pid":999999,"repo":"o/r"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := landing.Write(stateDir, landing.State{Issue: 42, PR: 99, Stage: landing.StageCI, PID: 999999}); err != nil {
		t.Fatal(err)
	}
	d.ProcessAlive = func(pid int) bool { return false }

	rep = Run(d)
	if lc := findCheck(rep, "locks"); lc.Name == "" || lc.OK {
		t.Errorf("locks with stale lock file = %+v, want non-OK warning", lc)
	}
	if ld := findCheck(rep, "landing"); ld.Name == "" || ld.OK || !strings.Contains(ld.Detail, "42") {
		t.Errorf("landing with stale 42.json = %+v, want non-OK warning mentioning #42", ld)
	}
}
