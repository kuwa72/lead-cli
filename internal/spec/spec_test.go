package spec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kuwa72/lead-cli/internal/issuecheck"
	"github.com/kuwa72/lead-cli/internal/ports"
	"github.com/kuwa72/lead-cli/internal/scenario"
	"github.com/kuwa72/lead-cli/internal/testutil"
	"github.com/kuwa72/lead-cli/internal/watchdog"
)

// fakeAgent records the launch and prints canned output. Hook, when set,
// runs inside Run before the canned output is returned (tests simulate
// slow agents that write partial output to the log).
type fakeAgent struct {
	Output string
	Err    error
	Hook   func(ctx context.Context, logPath string)
	Calls  []struct {
		Dir     string
		Argv    []string
		LogPath string
	}
}

func (f *fakeAgent) Run(ctx context.Context, dir string, argv []string, logPath string) ([]byte, error) {
	f.Calls = append(f.Calls, struct {
		Dir     string
		Argv    []string
		LogPath string
	}{dir, argv, logPath})
	if f.Hook != nil {
		f.Hook(ctx, logPath)
	}
	return []byte(f.Output), f.Err
}

const twoDrafts = `[{"title":"feat(cli): add lead say for one-liner issues","body":"## Mode\nimplement\n\n## Purpose\nfile issues"},
{"title":"docs: describe lead say in docs/prompts.md","body":"## Mode\ndocs\n\n## Purpose\ndocument it"}]`

func newRunner(t *testing.T, out string) (*Runner, *testutil.FakeGhClient, *fakeAgent, *bytes.Buffer) {
	t.Helper()
	gh := &testutil.FakeGhClient{Issues: map[int]ports.Issue{}}
	ag := &fakeAgent{Output: out}
	var buf bytes.Buffer
	r := &Runner{Gh: gh, Agent: ag, Out: &buf, Opts: Options{
		Agent: "claude", LogDir: t.TempDir(), WorkDir: t.TempDir(), Repository: "o/r", Rules: "TDD required",
	}}
	return r, gh, ag, &buf
}

// --- prompt goldens ---------------------------------------------------------

func TestBuildPrompt_Create_MatchesGolden(t *testing.T) {
	out, err := BuildPrompt(PromptInput{Repository: "o/r", OneLiner: "lead say で一言から Issue を起票したい", Rules: "TDD required",
		Evidence: Evidence{
			Files:  []string{"internal/spec/spec.go", "internal/cli/cli.go"},
			Merged: []string{"#264 fix(issuecheck): accept English headings"},
			Open:   []string{"#281 docs(agents): drop approval"},
		}})
	if err != nil {
		t.Fatal(err)
	}
	testutil.AssertGoldenString(t, "testdata/prompt_create.golden", out)
}

func TestBuildPrompt_FollowUp_MatchesGolden(t *testing.T) {
	out, err := BuildPrompt(PromptInput{Repository: "o/r", OneLiner: "実機で --agent 省略時に落ちる", Rules: "TDD required",
		Parent: &ports.Issue{Number: 42, Title: "feat: dispatch", Body: "ready を払い出す"}})
	if err != nil {
		t.Fatal(err)
	}
	testutil.AssertGoldenString(t, "testdata/prompt_followup.golden", out)
}

func TestBuildPrompt_Redraft_MatchesGolden(t *testing.T) {
	out, err := BuildPrompt(PromptInput{Repository: "o/r", OneLiner: "受入条件に exit code を足して", Rules: "TDD required",
		Redraft: &RedraftInput{
			Issue:    ports.Issue{Number: 7, Title: "feat: x", Body: "## Purpose\ndo x"},
			Comments: []ports.Comment{{Author: "kuwa72", CreatedAt: "2026-09-08T00:00:00Z", Body: "exit code も見たい"}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	testutil.AssertGoldenString(t, "testdata/prompt_redraft.golden", out)
}

func TestBuildPrompt_DefaultsAndErrors(t *testing.T) {
	out, err := BuildPrompt(PromptInput{OneLiner: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, DefaultRules) || !strings.Contains(out, "\nlocal\n") {
		t.Errorf("defaults not applied:\n%s", out)
	}
	if _, err := BuildPrompt(PromptInput{}); err == nil {
		t.Error("empty one-liner accepted")
	}
	if _, err := BuildPrompt(PromptInput{OneLiner: "x", Parent: &ports.Issue{Number: 1}, Redraft: &RedraftInput{}}); err == nil {
		t.Error("parent+redraft accepted")
	}
}

// issue #279: the spec agent must see the repository before it writes file
// names, so its prompt carries files, recent merges and open issues.
func TestBuildPrompt_IncludesRepositoryEvidence(t *testing.T) {
	out, err := BuildPrompt(PromptInput{
		Repository: "o/r", OneLiner: "x", Rules: "r",
		Evidence: Evidence{
			Files:  []string{"internal/spec/spec.go", "internal/cli/cli.go"},
			Merged: []string{"#264 fix(issuecheck): accept English headings"},
			Open:   []string{"#281 docs(agents): drop approval"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"リポジトリの現状", "internal/spec/spec.go", "#264", "#281", "読んで確認したものだけ"} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt lacks %q:\n%s", want, out)
		}
	}
}

// issue #279: the schema itself must satisfy the gate `lead new` applies.
func TestBodyFormat_SatisfiesIssueCheck(t *testing.T) {
	body := "# t\n\n" + strings.NewReplacer(
		"- 実行結果・生成物・終了状態で検証できる条件（チェックリスト）",
		"- [ ] `go test ./...` が pass する",
		"1. <!-- 実行するコマンド → 期待する出力・終了コード -->（実装後に使い捨てテストで検証する）",
		"1. `lead x` → exit 0",
	).Replace(bodyFormat)
	if missing := issuecheck.Check(body, []string{"risk:a"}); len(missing) != 0 {
		t.Fatalf("bodyFormat fails issuecheck: %v\n%s", missing, body)
	}
}

// issue #279: evidence collection must cap the prompt and must not fail the
// whole run when gh is unavailable.
func TestGatherEvidenceCapsAndSurvivesGHErrors(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	for i := 0; i < 65; i++ {
		name := filepath.Join(dir, fmt.Sprintf("f%02d.txt", i))
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "init")

	gh := &testutil.FakeGhClient{MergedErr: errors.New("gh down"), Merged: make([]ports.MergedIssue, 12)}
	for i := 0; i < 12; i++ {
		gh.Summaries = append(gh.Summaries, ports.IssueSummary{Number: i + 1, Title: "x"})
	}
	ev := (&Runner{Gh: gh}).gatherEvidence(context.Background(), dir)
	if len(ev.Files) != evidenceFiles {
		t.Errorf("files = %d, want %d", len(ev.Files), evidenceFiles)
	}
	if len(ev.Open) != evidenceLimit {
		t.Errorf("open = %d, want %d", len(ev.Open), evidenceLimit)
	}
	if len(ev.Merged) != 0 {
		t.Errorf("merged = %v, want empty on gh error", ev.Merged)
	}
	gh.MergedErr = nil
	ev = (&Runner{Gh: gh}).gatherEvidence(context.Background(), dir)
	if len(ev.Merged) != evidenceLimit {
		t.Errorf("merged = %d, want %d", len(ev.Merged), evidenceLimit)
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// issue #279: what `lead say --dry-run` prints must be a body `lead new` /
// `lead ready` accept.
func TestDryRunBodyPassesIssueCheck(t *testing.T) {
	body := "# feat: x\n\n" + strings.NewReplacer(
		"- 実行結果・生成物・終了状態で検証できる条件（チェックリスト）",
		"- [ ] `go test ./...` が pass する",
		"1. <!-- 実行するコマンド → 期待する出力・終了コード -->（実装後に使い捨てテストで検証する）",
		"1. `lead x` → exit 0",
	).Replace(bodyFormat)
	r, _, _, buf := newRunner(t, `[{"title":"feat: x","body":`+strconv.Quote(body)+`}]`)
	r.Opts.DryRun = true
	if _, err := r.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	const sep = "\n---\n"
	i := strings.Index(got, sep)
	j := strings.Index(got[i+len(sep):], sep)
	if i < 0 || j < 0 {
		t.Fatalf("dry-run output lacks the body fence:\n%s", got)
	}
	printed := got[i+len(sep) : i+len(sep)+j]
	if missing := issuecheck.Check(printed, []string{"risk:a"}); len(missing) != 0 {
		t.Fatalf("dry-run body fails issuecheck: %v\n%s", missing, printed)
	}
}

// --- JSON parsing -------------------------------------------------------------

func TestParseDrafts(t *testing.T) {
	cases := map[string]struct {
		in      string
		want    int
		wantErr bool
	}{
		"clean array":   {twoDrafts, 2, false},
		"fenced json":   {"Here you go:\n```json\n" + twoDrafts + "\n```\nDone.", 2, false},
		"prose prefix":  {"Sure! The issues are:\n" + twoDrafts, 2, false},
		"single object": {`{"title":"t","body":"b"}`, 1, false},
		"fence no lang": {"```\n" + `[{"title":"t","body":"b"}]` + "\n```", 1, false},
		"empty":         {"", 0, true},
		"no json":       {"I cannot do that.", 0, true},
		"broken json":   {`[{"title":"t","body":}]`, 0, true},
		"wrong type":    {`["just","strings"]`, 0, true},
		"unterminated":  {`[{"title":"t","body":"b"}`, 0, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ParseDrafts([]byte(tc.in))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want {
				t.Fatalf("got %d drafts, want %d: %+v", len(got), tc.want, got)
			}
		})
	}
}

func TestParseDraft_RequiresExactlyOne(t *testing.T) {
	if _, err := ParseDraft([]byte(twoDrafts)); err == nil {
		t.Error("two drafts accepted for redraft")
	}
	d, err := ParseDraft([]byte("```json\n{\"title\":\"t\",\"body\":\"b\"}\n```"))
	if err != nil || d.Title != "t" || d.Body != "b" {
		t.Errorf("ParseDraft = %+v, %v", d, err)
	}
}

func TestParseDrafts_JSONLStreams(t *testing.T) {
	claudeJSONL := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Inspecting repo..."},{"type":"tool_use","id":"t1","name":"Read"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"[{\"title\":\"feat(cli): jsonl\",\"body\":\"## Mode\\nimplement\"}]"}`,
	}, "\n")
	got, err := ParseDrafts([]byte(claudeJSONL))
	if err != nil || len(got) != 1 || got[0].Title != "feat(cli): jsonl" {
		t.Fatalf("ParseDrafts(claudeJSONL) = %+v, %v", got, err)
	}

	agyJSONL := strings.Join([]string{
		`{"event":"init","conversation_id":"c1"}`,
		`{"event":"result","result":{"status":"SUCCESS","response":"{\"title\":\"fix: redraft\",\"body\":\"updated\"}"}}`,
	}, "\n")
	d, err := ParseDraft([]byte(agyJSONL))
	if err != nil || d.Title != "fix: redraft" || d.Body != "updated" {
		t.Fatalf("ParseDraft(agyJSONL) = %+v, %v", d, err)
	}
}

// --- validation -----------------------------------------------------------------

func TestValidate_RejectsBadTitles(t *testing.T) {
	long := strings.Repeat("あ", 257)
	for name, d := range map[string]Draft{
		"empty title":  {Title: " ", Body: "b"},
		"trailing dot": {Title: "fix: thing.", Body: "b"},
		"multiline":    {Title: "a\nb", Body: "b"},
		"too long":     {Title: long, Body: "b"},
		"empty body":   {Title: "ok", Body: ""},
	} {
		if err := Validate([]Draft{d}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := Validate(nil); err == nil {
		t.Error("no drafts accepted")
	}
	if err := Validate([]Draft{{Title: "feat(cli): ok", Body: "b"}}); err != nil {
		t.Errorf("valid draft rejected: %v", err)
	}
}

func TestEnsureReference(t *testing.T) {
	if got := EnsureReference("see #42 for context", 42); got != "see #42 for context" {
		t.Errorf("already referenced body changed: %q", got)
	}
	if got := EnsureReference("see #421", 42); !strings.Contains(got, "元 Issue: #42\n") {
		t.Errorf("#421 counted as #42: %q", got)
	}
	if got := EnsureReference("no ref\n", 42); !strings.HasSuffix(got, "\n\n元 Issue: #42\n") {
		t.Errorf("reference not appended: %q", got)
	}
}

// --- Say: create --------------------------------------------------------------

func TestSay_CreatesIssuesWithLabelAndCrossReferences(t *testing.T) {
	r, gh, ag, out := newRunner(t, twoDrafts)
	res, err := r.Say(context.Background(), "一言")
	if err != nil {
		t.Fatal(err)
	}
	if len(ag.Calls) != 1 {
		t.Fatalf("agent calls = %d", len(ag.Calls))
	}
	call := ag.Calls[0]
	wantArgv := []string{"claude", "-p", "--permission-mode", "plan", "--output-format", "stream-json", "--verbose"}
	if len(call.Argv) != len(wantArgv)+1 {
		t.Fatalf("argv = %q, want prefix %q + prompt", call.Argv, wantArgv)
	}
	for i, w := range wantArgv {
		if call.Argv[i] != w {
			t.Fatalf("argv = %q, want prefix %q", call.Argv, wantArgv)
		}
	}
	prompt := call.Argv[len(call.Argv)-1]
	if !strings.Contains(prompt, "一言") || !strings.Contains(prompt, "TDD required") {
		t.Errorf("prompt lacks one-liner/rules")
	}
	if call.Dir != r.Opts.WorkDir || !strings.HasPrefix(call.LogPath, r.Opts.LogDir) || !strings.HasSuffix(call.LogPath, ".log") {
		t.Errorf("dir/log = %q %q", call.Dir, call.LogPath)
	}
	if len(gh.Created) != 2 {
		t.Fatalf("created = %+v", gh.Created)
	}
	c0 := gh.Created[0]
	if c0.Title != "feat(cli): add lead say for one-liner issues" || c0.Body != "## Mode\nimplement\n\n## Purpose\nfile issues" ||
		len(c0.Labels) != 1 || c0.Labels[0] != "needs-review" {
		t.Errorf("create[0] = %+v", c0)
	}
	if gh.Created[1].Title != "docs: describe lead say in docs/prompts.md" {
		t.Errorf("create[1] = %+v", gh.Created[1])
	}
	if len(res.Created) != 2 || res.Created[0].Number != 101 || res.Created[1].Number != 102 {
		t.Errorf("res.Created = %+v", res.Created)
	}
	// cross references via edit
	if len(gh.Edits) != 2 {
		t.Fatalf("edits = %+v", gh.Edits)
	}
	if gh.Edits[0].Number != 101 || !strings.Contains(gh.Edits[0].Body, "- #102\n") || strings.Contains(gh.Edits[0].Body, "- #101\n") {
		t.Errorf("edit[0] = %+v", gh.Edits[0])
	}
	if gh.Edits[1].Number != 102 || !strings.Contains(gh.Edits[1].Body, "- #101\n") {
		t.Errorf("edit[1] = %+v", gh.Edits[1])
	}
	if !strings.Contains(out.String(), "created #101 https://github.com/o/r/issues/101") {
		t.Errorf("output = %q", out.String())
	}
}

func TestSay_SingleIssueHasNoCrossReferenceEdit(t *testing.T) {
	r, gh, _, _ := newRunner(t, `[{"title":"feat: one","body":"b"}]`)
	if _, err := r.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if len(gh.Created) != 1 || len(gh.Edits) != 0 {
		t.Errorf("created=%d edits=%d", len(gh.Created), len(gh.Edits))
	}
}

func TestSay_DryRunMakesNoMutatingCalls(t *testing.T) {
	r, gh, ag, out := newRunner(t, twoDrafts)
	r.Opts.DryRun = true
	res, err := r.Say(context.Background(), "一言")
	if err != nil {
		t.Fatal(err)
	}
	if len(ag.Calls) != 1 {
		t.Errorf("agent should still run in dry-run, calls=%d", len(ag.Calls))
	}
	if len(gh.Created)+len(gh.Edits)+len(gh.Comments)+len(gh.AddedLabels)+len(gh.RemovedLabels)+len(gh.Closed) != 0 {
		t.Errorf("dry-run mutated: %+v", gh)
	}
	if len(res.Drafts) != 2 || len(res.Created) != 0 {
		t.Errorf("res = %+v", res)
	}
	s := out.String()
	if !strings.Contains(s, "[dry-run] would create issue 1/2") || !strings.Contains(s, "labels: needs-review") ||
		!strings.Contains(s, "feat(cli): add lead say for one-liner issues") {
		t.Errorf("dry-run output = %q", s)
	}
}

func TestSay_TitleLintRejectsBeforeCreate(t *testing.T) {
	r, gh, _, _ := newRunner(t, `[{"title":"fix: ends with period.","body":"b"}]`)
	_, err := r.Say(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "period") {
		t.Fatalf("err = %v", err)
	}
	if len(gh.Created) != 0 {
		t.Errorf("created despite lint failure: %+v", gh.Created)
	}
}

func TestSay_InvalidAgentOutputMentionsLog(t *testing.T) {
	r, gh, _, _ := newRunner(t, "sorry, no")
	_, err := r.Say(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "say-") {
		t.Fatalf("err = %v", err)
	}
	if len(gh.Created) != 0 {
		t.Error("created despite bad output")
	}
}

func TestSay_AgentFailurePropagates(t *testing.T) {
	r, _, ag, _ := newRunner(t, "")
	ag.Err = errors.New("exit status 1")
	if _, err := r.Say(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("err = %v", err)
	}
}

func TestSay_RejectsEmptyOneLinerAndConflictingFlags(t *testing.T) {
	r, _, ag, _ := newRunner(t, twoDrafts)
	if _, err := r.Say(context.Background(), "  "); err == nil {
		t.Error("empty one-liner accepted")
	}
	r.Opts.FollowUp, r.Opts.Redraft = 1, 2
	if _, err := r.Say(context.Background(), "x"); err == nil {
		t.Error("follow-up + redraft accepted")
	}
	if len(ag.Calls) != 0 {
		t.Error("agent ran despite invalid options")
	}
}

// issue #204: agy must get --print-timeout (its own 5m default caused
// "agent printed nothing" failures). Since issue #215 lead's own watchdog
// decides when a headless run ends, so the flag is a generous backstop.
func TestSay_AgyPrintTimeoutArgv(t *testing.T) {
	r, _, ag, _ := newRunner(t, `[{"title":"feat: x","body":"b"}]`)
	r.Opts.Agent = "agy"
	if _, err := r.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	argv := ag.Calls[0].Argv
	if argv[0] != "agy" {
		t.Fatalf("argv = %q", argv)
	}
	var timeout string
	for i, a := range argv {
		if a == "--print-timeout" && i+1 < len(argv) {
			timeout = argv[i+1]
		}
	}
	d, err := time.ParseDuration(timeout)
	if err != nil || d < 12*time.Hour {
		t.Errorf("agy --print-timeout = %q, want a backstop far beyond the watchdog's stall threshold: %q", timeout, argv)
	}
}

func TestSay_EmptyOutputHintsStallTimeout(t *testing.T) {
	r, _, _, _ := newRunner(t, "")
	_, err := r.Say(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "stall_timeout") || !strings.Contains(err.Error(), "printed nothing") {
		t.Fatalf("err = %v, want a hint pointing at stall_timeout in inbox-config.json", err)
	}
}

// issue #215: a stalled run must reach notify.Notifier (desktop/OSC).
type fakeNotifier struct{ calls []string }

func (f *fakeNotifier) Notify(title, message string) error {
	f.calls = append(f.calls, title+"\n"+message)
	return nil
}

func TestSay_NotifiesOnStall(t *testing.T) {
	r, _, ag, _ := newRunner(t, "")
	ag.Err = &watchdog.StalledError{Reason: errors.New("agent produced no output for 30m0s")}
	n := &fakeNotifier{}
	r.Notify = n
	_, err := r.Say(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "stalled") || !strings.Contains(err.Error(), "log:") {
		t.Fatalf("err = %v, want stalled reason plus log path", err)
	}
	if len(n.calls) != 1 || !strings.Contains(n.calls[0], "stall") {
		t.Errorf("notify calls = %v, want one stalled notification", n.calls)
	}
}

func TestSay_NoNotifyOnOtherFailures(t *testing.T) {
	r, _, ag, _ := newRunner(t, "")
	ag.Err = errors.New("exit status 1")
	n := &fakeNotifier{}
	r.Notify = n
	if _, err := r.Say(context.Background(), "x"); err == nil {
		t.Fatal("expected error")
	}
	if len(n.calls) != 0 {
		t.Errorf("non-stall failure notified: %v", n.calls)
	}
}

func TestSay_UnsupportedHeadlessAgent(t *testing.T) {
	r, _, ag, _ := newRunner(t, twoDrafts)
	r.Opts.Agent = "cursor"
	if _, err := r.Say(context.Background(), "x"); err == nil {
		t.Error("cursor accepted")
	}
	if len(ag.Calls) != 0 {
		t.Error("agent ran")
	}
}

func TestSay_ReadsAgentsMdFromWorkDir(t *testing.T) {
	r, _, ag, _ := newRunner(t, twoDrafts)
	r.Opts.Rules = ""
	if err := os.WriteFile(filepath.Join(r.Opts.WorkDir, "AGENTS.md"), []byte("# rules\nno grep tests"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ag.Calls[0].Argv[len(ag.Calls[0].Argv)-1], "no grep tests") {
		t.Error("AGENTS.md not inlined into prompt")
	}
	// Missing AGENTS.md → default rules.
	r2, _, ag2, _ := newRunner(t, twoDrafts)
	r2.Opts.Rules = ""
	if _, err := r2.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ag2.Calls[0].Argv[len(ag2.Calls[0].Argv)-1], DefaultRules) {
		t.Error("default rules not used")
	}
}

// --- Say: follow-up -------------------------------------------------------------

func TestSay_FollowUpFetchesParentAndReferencesIt(t *testing.T) {
	r, gh, ag, _ := newRunner(t, `[{"title":"fix(dispatch): handle missing --agent","body":"## Purpose\nno ref here"}]`)
	gh.Issues[42] = ports.Issue{Number: 42, Title: "feat: dispatch", Body: "ready を払い出す", State: "OPEN"}
	r.Opts.FollowUp = 42
	if _, err := r.Say(context.Background(), "実機で落ちた"); err != nil {
		t.Fatal(err)
	}
	if len(gh.ViewCalls) != 1 || gh.ViewCalls[0] != 42 {
		t.Errorf("view calls = %v", gh.ViewCalls)
	}
	prompt := ag.Calls[0].Argv[len(ag.Calls[0].Argv)-1]
	if !strings.Contains(prompt, "#42") || !strings.Contains(prompt, "ready を払い出す") {
		t.Error("prompt lacks parent issue")
	}
	if len(gh.Created) != 1 || !strings.Contains(gh.Created[0].Body, "#42") {
		t.Errorf("created body lacks #42: %+v", gh.Created)
	}
}

func TestSay_FollowUpKeepsAgentReference(t *testing.T) {
	r, gh, _, _ := newRunner(t, `[{"title":"fix: x","body":"元 Issue #42 で NG"}]`)
	gh.Issues[42] = ports.Issue{Number: 42, Title: "t"}
	r.Opts.FollowUp = 42
	if _, err := r.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if gh.Created[0].Body != "元 Issue #42 で NG" {
		t.Errorf("body altered: %q", gh.Created[0].Body)
	}
}

func TestSay_FollowUpMissingParentFailsBeforeAgent(t *testing.T) {
	r, _, ag, _ := newRunner(t, twoDrafts)
	r.Opts.FollowUp = 999
	if _, err := r.Say(context.Background(), "x"); err == nil {
		t.Error("missing parent accepted")
	}
	if len(ag.Calls) != 0 {
		t.Error("agent ran without parent")
	}
}

// --- Say: redraft -----------------------------------------------------------------

func TestSay_RedraftEditsLabelsAndComments(t *testing.T) {
	r, gh, ag, _ := newRunner(t, `{"title":"feat: x (revised)","body":"## Purpose\ndo x\n- exit code is asserted"}`)
	gh.Issues[7] = ports.Issue{Number: 7, Title: "feat: x", Body: "## Purpose\ndo x", State: "OPEN"}
	gh.CommentsByNo = map[int][]ports.Comment{7: {{Author: "kuwa72", Body: "exit code も見たい"}}}
	r.Opts.Redraft = 7
	res, err := r.Say(context.Background(), "受入条件に exit code を足して")
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.CommentsCalls) != 1 || gh.CommentsCalls[0] != 7 {
		t.Errorf("comments calls = %v", gh.CommentsCalls)
	}
	prompt := ag.Calls[0].Argv[len(ag.Calls[0].Argv)-1]
	if !strings.Contains(prompt, "exit code も見たい") || !strings.Contains(prompt, "#7") {
		t.Error("prompt lacks issue/comments")
	}
	if len(gh.Edits) != 1 || gh.Edits[0].Number != 7 || gh.Edits[0].Title != "feat: x (revised)" ||
		gh.Edits[0].Body != "## Purpose\ndo x\n- exit code is asserted" {
		t.Errorf("edits = %+v", gh.Edits)
	}
	if len(gh.AddedLabels) != 1 || gh.AddedLabels[0] != (testutil.LabelCall{Number: 7, Label: "needs-review"}) {
		t.Errorf("labels = %+v", gh.AddedLabels)
	}
	if len(gh.Comments) != 1 || gh.Comments[0].Number != 7 {
		t.Fatalf("comments = %+v", gh.Comments)
	}
	c := gh.Comments[0].Body
	if !strings.Contains(c, "受入条件に exit code を足して") || !strings.Contains(c, "`feat: x` → `feat: x (revised)`") ||
		!strings.Contains(c, "+1 行 / -0 行") || !strings.Contains(c, "+ - exit code is asserted") {
		t.Errorf("summary = %q", c)
	}
	if len(gh.Created) != 0 || res.Redrafted != 7 {
		t.Errorf("created=%d redrafted=%d", len(gh.Created), res.Redrafted)
	}
}

func TestSay_RedraftDryRunMutatesNothing(t *testing.T) {
	r, gh, _, out := newRunner(t, `{"title":"feat: x","body":"new"}`)
	gh.Issues[7] = ports.Issue{Number: 7, Title: "feat: x", Body: "old"}
	r.Opts.Redraft, r.Opts.DryRun = 7, true
	if _, err := r.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if len(gh.Edits)+len(gh.Comments)+len(gh.AddedLabels)+len(gh.Created) != 0 {
		t.Errorf("dry-run mutated: %+v", gh)
	}
	if !strings.Contains(out.String(), "[dry-run] would edit #7") || !strings.Contains(out.String(), "タイトル: 変更なし") {
		t.Errorf("output = %q", out.String())
	}
}

func TestChangeSummary_NoChange(t *testing.T) {
	s := ChangeSummary("x", ports.Issue{Title: "t", Body: "a\nb"}, Draft{Title: "t", Body: "b\na\n"})
	if !strings.Contains(s, "変更なし") || !strings.Contains(s, "+0 行 / -0 行") || strings.Contains(s, "<details>") {
		t.Errorf("summary = %q", s)
	}
}

// --- ExecRunner -------------------------------------------------------------------

func TestExecRunner_CapturesStdoutAndLogs(t *testing.T) {
	logPath := testutil.InstallDummy(t, "claude", `echo '[{"title":"t","body":"b"}]'; echo warn >&2`)
	agentLog := filepath.Join(t.TempDir(), "logs", "say.log")
	out, err := (&ExecRunner{}).Run(context.Background(), t.TempDir(), []string{"claude", "-p", "--dangerously-skip-permissions", "prompt"}, agentLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(out)) != `[{"title":"t","body":"b"}]` {
		t.Errorf("stdout = %q", out)
	}
	args := testutil.LogLines(t, logPath)
	want := []string{"<-p>", "<--dangerously-skip-permissions>", "<prompt>"}
	if len(args) != 3 || args[0] != want[0] || args[1] != want[1] || args[2] != want[2] {
		t.Errorf("argv = %q", args)
	}
	logged, err := os.ReadFile(agentLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), `"title":"t"`) || !strings.Contains(string(logged), "warn") {
		t.Errorf("log = %q", logged)
	}
}

func TestExecRunner_MissingBinaryAndFailure(t *testing.T) {
	testutil.EmptyBin(t)
	_, err := (&ExecRunner{}).Run(context.Background(), t.TempDir(), []string{"claude", "x"}, filepath.Join(t.TempDir(), "l.log"))
	if !ports.IsBinaryNotFound(err) {
		t.Errorf("err = %v", err)
	}
	testutil.InstallDummy(t, "claude", `exit 3`)
	_, err = (&ExecRunner{}).Run(context.Background(), t.TempDir(), []string{"claude", "x"}, filepath.Join(t.TempDir(), "l.log"))
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("err = %v", err)
	}
}

// issue #215: a silent agent is killed once the log has been idle for
// StallTimeout, with a StalledError carrying the reason. The whole process
// group (script + its children) must be dead afterwards.
func TestExecRunner_StallKillsSilentAgent(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv("STALL_PID_FILE", pidFile)
	testutil.InstallDummy(t, "claude", "echo $$ > \"$STALL_PID_FILE\"\nsleep 60")
	r := &ExecRunner{StallTimeout: 300 * time.Millisecond}
	logPath := filepath.Join(t.TempDir(), "say.log")
	start := time.Now()
	_, err := r.Run(context.Background(), t.TempDir(), []string{"claude", "p"}, logPath)
	if err == nil {
		t.Fatal("silent agent run succeeded")
	}
	var se *watchdog.StalledError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want StalledError", err, err)
	}
	if !strings.Contains(err.Error(), "no output") {
		t.Errorf("err = %v, want the stall reason", err)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Errorf("watchdog took %s for a 300ms stall timeout", elapsed)
	}
	pidB, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("dummy did not record its pid: %v", readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(pidB)))
	if convErr != nil {
		t.Fatalf("pid file = %q", pidB)
	}
	if sigErr := syscall.Kill(pid, 0); sigErr == nil {
		t.Errorf("agent pid %d still alive after stall kill", pid)
	}
}

// issue #215: output resets the clock — an agent that keeps logging must
// not be killed even when the run lasts longer than StallTimeout.
func TestExecRunner_KeepsAliveWhileOutputFlows(t *testing.T) {
	testutil.InstallDummy(t, "claude", "for i in 1 2 3 4 5 6; do echo tick; sleep 0.1; done\necho '[{\"title\":\"t\",\"body\":\"b\"}]'")
	r := &ExecRunner{StallTimeout: 250 * time.Millisecond}
	out, err := r.Run(context.Background(), t.TempDir(), []string{"claude", "p"}, filepath.Join(t.TempDir(), "say.log"))
	if err != nil {
		t.Fatalf("chatty agent killed: %v", err)
	}
	if !strings.Contains(string(out), `"title":"t"`) {
		t.Errorf("stdout = %q", out)
	}
}

// A stalled run that dies between the last output and the kill still
// reports StalledError rather than the raw exit status.
func TestExecRunner_StallBeatsExitError(t *testing.T) {
	testutil.InstallDummy(t, "claude", "sleep 60")
	r := &ExecRunner{StallTimeout: 200 * time.Millisecond}
	_, err := r.Run(context.Background(), t.TempDir(), []string{"claude", "p"}, filepath.Join(t.TempDir(), "say.log"))
	var se *watchdog.StalledError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want StalledError (not exit status)", err)
	}
}

func TestExecRunner_QuotaErrorFailsOverToFallbackAgent(t *testing.T) {
	claudeLog := testutil.InstallDummy(t, "claude", `echo "Error: 429 Too Many Requests - rate limit exceeded" >&2; exit 1`)
	codexLog := testutil.InstallDummy(t, "codex", `echo '[{"title":"t","body":"b"}]'`)
	r := &ExecRunner{Fallbacks: []string{"codex"}}
	logPath := filepath.Join(t.TempDir(), "say.log")
	out, err := r.Run(context.Background(), t.TempDir(), []string{"claude", "-p", "--dangerously-skip-permissions", "my prompt"}, logPath)
	if err != nil {
		t.Fatalf("Run failed after fallback: %v", err)
	}
	if strings.TrimSpace(string(out)) != `[{"title":"t","body":"b"}]` {
		t.Errorf("stdout = %q, want codex output", out)
	}
	if len(testutil.LogLines(t, claudeLog)) == 0 {
		t.Error("expected primary claude to be invoked")
	}
	gotCodex := testutil.LogLines(t, codexLog)
	wantCodex := []string{"<exec>", "<--dangerously-bypass-approvals-and-sandbox>", "<--json>", "<my prompt>"}
	if !reflect.DeepEqual(gotCodex, wantCodex) {
		t.Errorf("codex argv = %q, want %q", gotCodex, wantCodex)
	}
}

func TestExecRunner_AuthErrorFailsOverToFallbackAgent(t *testing.T) {
	claudeLog := testutil.InstallDummy(t, "claude", `echo "OAuth session expired. Please login." >&2; exit 1`)
	codexLog := testutil.InstallDummy(t, "codex", `echo '[{"title":"t","body":"b"}]'`)
	r := &ExecRunner{Fallbacks: []string{"codex"}}
	logPath := filepath.Join(t.TempDir(), "say.log")
	out, err := r.Run(context.Background(), t.TempDir(), []string{"claude", "-p", "--dangerously-skip-permissions", "my prompt"}, logPath)
	if err != nil {
		t.Fatalf("Run failed after auth fallback: %v", err)
	}
	if strings.TrimSpace(string(out)) != `[{"title":"t","body":"b"}]` {
		t.Errorf("stdout = %q, want codex output", out)
	}
	if len(testutil.LogLines(t, claudeLog)) == 0 {
		t.Error("expected primary claude to be invoked")
	}
	if len(testutil.LogLines(t, codexLog)) == 0 {
		t.Error("expected fallback codex to be invoked on auth error")
	}
}

func TestExecRunner_NonQuotaErrorDoesNotFallback(t *testing.T) {
	testutil.InstallDummy(t, "claude", `echo "unexpected syntax error" >&2; exit 1`)
	codexLog := testutil.InstallDummy(t, "codex", `echo ok`)
	r := &ExecRunner{Fallbacks: []string{"codex"}}
	_, err := r.Run(context.Background(), t.TempDir(), []string{"claude", "-p", "prompt"}, filepath.Join(t.TempDir(), "say.log"))
	if err == nil {
		t.Fatal("expected error when primary fails with non-quota error")
	}
	if _, statErr := os.Stat(codexLog); statErr == nil {
		t.Errorf("codex should not have been called on non-quota error")
	}
}

func TestExecRunner_ChainedFallbackIgnoresStale429FromPriorAttempt(t *testing.T) {
	testutil.InstallDummy(t, "claude", `echo "429 Too Many Requests" >&2; exit 1`)
	testutil.InstallDummy(t, "codex", `echo "invalid flag" >&2; exit 2`)
	geminiLog := testutil.InstallDummy(t, "gemini", `echo ok`)
	r := &ExecRunner{Fallbacks: []string{"codex", "gemini"}}
	_, err := r.Run(context.Background(), t.TempDir(), []string{"claude", "-p", "prompt"}, filepath.Join(t.TempDir(), "say.log"))
	if err == nil || !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("err = %v, want exit status 2 from codex", err)
	}
	if _, statErr := os.Stat(geminiLog); statErr == nil {
		t.Errorf("gemini should not have been called when codex failed with non-quota error")
	}
}

func TestExecRunner_ReadOnlyUsesReadOnlyArgvAndFallback(t *testing.T) {
	claudeLog := testutil.InstallDummy(t, "claude", `echo "429 Too Many Requests" >&2; exit 1`)
	codexLog := testutil.InstallDummy(t, "codex", `echo '[{"title":"t","body":"b"}]'`)
	r := &ExecRunner{Fallbacks: []string{"codex"}, ReadOnly: true}
	logPath := filepath.Join(t.TempDir(), "say.log")
	out, err := r.Run(context.Background(), t.TempDir(), []string{"claude", "-p", "--dangerously-skip-permissions", "my prompt"}, logPath)
	if err != nil {
		t.Fatalf("Run failed after read-only fallback: %v", err)
	}
	if strings.TrimSpace(string(out)) != `[{"title":"t","body":"b"}]` {
		t.Errorf("stdout = %q", out)
	}
	gotClaude := testutil.LogLines(t, claudeLog)
	wantClaude := []string{"<-p>", "<--permission-mode>", "<plan>", "<--output-format>", "<stream-json>", "<--verbose>", "<my prompt>"}
	if !reflect.DeepEqual(gotClaude, wantClaude) {
		t.Errorf("primary claude read-only argv = %q, want %q", gotClaude, wantClaude)
	}
	gotCodex := testutil.LogLines(t, codexLog)
	wantCodex := []string{"<exec>", "<--sandbox>", "<read-only>", "<--json>", "<my prompt>"}
	if !reflect.DeepEqual(gotCodex, wantCodex) {
		t.Errorf("fallback codex read-only argv = %q, want %q", gotCodex, wantCodex)
	}
}

// issue #216: while the spec agent runs, `say` periodically reports the
// elapsed time and the time since the last log write (watchdog's
// last-activity: log mtime, else launch time). Non-TTY Out gets one line
// per tick.
func TestSay_ReportsProgressWhileAgentRuns(t *testing.T) {
	gh := &testutil.FakeGhClient{Issues: map[int]ports.Issue{}}
	logWritten := make(chan struct{})
	ag := &fakeAgent{
		Output: `[{"title":"t","body":"b"}]`,
		Hook: func(ctx context.Context, logPath string) {
			// Stay silent ~150ms (idle since launch), then emit output and
			// keep running so a later tick sees a fresh last-activity.
			time.Sleep(150 * time.Millisecond)
			_ = os.WriteFile(logPath, []byte("partial output\n"), 0o644)
			close(logWritten)
			time.Sleep(150 * time.Millisecond)
		},
	}
	var buf bytes.Buffer
	r := &Runner{Gh: gh, Agent: ag, Out: &buf, Opts: Options{
		Agent: "claude", LogDir: t.TempDir(), WorkDir: t.TempDir(), Repository: "o/r", Rules: "x",
		ProgressInterval: 30 * time.Millisecond,
	}}
	if _, err := r.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	<-logWritten
	out := buf.String()
	if !strings.Contains(out, "running") || !strings.Contains(out, "last output") {
		t.Errorf("no elapsed/last-output progress lines in output:\n%s", out)
	}
}

func TestSay_NoProgressWhenIntervalNegative(t *testing.T) {
	gh := &testutil.FakeGhClient{Issues: map[int]ports.Issue{}}
	ag := &fakeAgent{
		Output: `[{"title":"t","body":"b"}]`,
		Hook:   func(ctx context.Context, logPath string) { time.Sleep(80 * time.Millisecond) },
	}
	var buf bytes.Buffer
	r := &Runner{Gh: gh, Agent: ag, Out: &buf, Opts: Options{
		Agent: "claude", LogDir: t.TempDir(), WorkDir: t.TempDir(), Repository: "o/r", Rules: "x",
		ProgressInterval: -1,
	}}
	if _, err := r.Say(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "last output") {
		t.Errorf("progress lines emitted despite disabled interval:\n%s", buf.String())
	}
}

// issue #307: TUI's AutoReady mode files complete specs directly as ready
// (with frozen scenarios) and falls back to needs-review when a draft is
// incomplete.
func TestSay_AutoReadyFilesCompleteDraftAsReadyAndFreezesScenario(t *testing.T) {
	body := "# feat: x\n\n## 受入条件\n\n- [ ] `go test ./...` が pass する\n\n## スコープ外\n\n- なし\n\n## シナリオ\n\n1. `go test ./...` を実行して pass することを確認する\n"
	r, gh, _, _ := newRunner(t, `[{"title":"feat: x","body":`+strconv.Quote(body)+`}]`)
	stateDir := t.TempDir()
	r.Opts.AutoReady = true
	r.Opts.StateDir = stateDir
	r.Opts.RepoSlug = "acme/widgets"

	res, err := r.Say(context.Background(), "add x")
	if err != nil {
		t.Fatalf("Say AutoReady error: %v", err)
	}
	if !res.Settled {
		t.Errorf("res.Settled = false, want true for complete draft")
	}
	if len(gh.Created) != 1 || !reflect.DeepEqual(gh.Created[0].Labels, []string{"risk:b", "ready"}) {
		t.Errorf("Created = %+v, want labels [risk:b ready]", gh.Created)
	}
}

func TestSay_AutoReadyFallsBackToNeedsReviewOnIncompleteDraft(t *testing.T) {
	r, gh, _, _ := newRunner(t, `[{"title":"feat: x","body":"incomplete body without sections"}]`)
	r.Opts.AutoReady = true
	r.Opts.StateDir = t.TempDir()
	r.Opts.RepoSlug = "acme/widgets"

	res, err := r.Say(context.Background(), "add x")
	if err != nil {
		t.Fatalf("Say AutoReady fallback error: %v", err)
	}
	if res.Settled {
		t.Errorf("res.Settled = true, want false for incomplete draft")
	}
	if len(gh.Created) != 1 || !reflect.DeepEqual(gh.Created[0].Labels, []string{"needs-review"}) {
		t.Errorf("Created = %+v, want labels [needs-review]", gh.Created)
	}
}

func TestSay_AutoTriageMixedDrafts(t *testing.T) {
	lowBody := "## Mode\nimplement\n\n## Goal\nadd helper\n\n## Scope\ninternal/util/x.go\n\n## 受入条件\n\n- [ ] `go test ./internal/util/...` passes\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `go test ./internal/util/...` exits 0\n\n## Open questions\nnone\n"
	highBody := "## Mode\nimplement\n\n## Goal\ntweak auth\n\n## Scope\ninternal/auth/token.go\n\n## 受入条件\n\n- [ ] `go test ./internal/auth/...` passes\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `go test ./internal/auth/...` exits 0\n\n## Open questions\nnone\n"
	payload := `[{"title":"feat(util): helper","body":` + strconv.Quote(lowBody) + `},{"title":"fix(auth): token","body":` + strconv.Quote(highBody) + `}]`
	r, gh, _, _ := newRunner(t, payload)
	stateDir := t.TempDir()
	r.Opts.AutoTriage = true
	r.Opts.StateDir = stateDir
	r.Opts.RepoSlug = "acme/widgets"

	res, err := r.Say(context.Background(), "helper and auth fix")
	if err != nil {
		t.Fatalf("Say AutoTriage error: %v", err)
	}
	if len(gh.Created) != 2 {
		t.Fatalf("Created = %d, want 2", len(gh.Created))
	}
	if !reflect.DeepEqual(gh.Created[0].Labels, []string{"risk:a", "ready"}) {
		t.Errorf("draft 0 labels = %v, want [risk:a ready]", gh.Created[0].Labels)
	}
	if !reflect.DeepEqual(gh.Created[1].Labels, []string{"risk:b", "needs-review"}) {
		t.Errorf("draft 1 labels = %v, want [risk:b needs-review]", gh.Created[1].Labels)
	}
	if len(gh.Comments) != 1 || gh.Comments[0].Number != res.Created[1].Number || !strings.Contains(gh.Comments[0].Body, "internal/auth/token.go") {
		t.Errorf("Comments = %+v, want risk comment on high-risk draft", gh.Comments)
	}
	if len(res.Assessments) != 2 || !res.Assessments[0].AutoStart || res.Assessments[1].AutoStart {
		t.Errorf("Assessments = %+v", res.Assessments)
	}
	if res.Settled {
		t.Errorf("res.Settled = true, want false when any draft needs review")
	}
	if _, err := os.Stat(scenario.Path(stateDir, "acme/widgets", res.Created[0].Number)); err != nil {
		t.Errorf("low-risk scenario not frozen: %v", err)
	}
}

func TestSay_AutoTriageDryRunPrintsVerdicts(t *testing.T) {
	lowBody := "## Mode\nimplement\n\n## Goal\nadd helper\n\n## 受入条件\n\n- [ ] `go test ./...` passes\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `go test ./...` exits 0\n\n## Open questions\nnone\n"
	highBody := "## Mode\ndocs\n\n## Goal\ndocs only\n\n## 受入条件\n\n- [ ] `echo ok`\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `echo ok`\n\n## Open questions\nnone\n"
	payload := `[{"title":"feat(util): helper","body":` + strconv.Quote(lowBody) + `},{"title":"docs: readme","body":` + strconv.Quote(highBody) + `}]`
	r, gh, _, out := newRunner(t, payload)
	r.Opts.AutoTriage = true
	r.Opts.DryRun = true

	if _, err := r.Say(context.Background(), "mixed"); err != nil {
		t.Fatalf("dry-run error: %v", err)
	}
	if len(gh.Created) != 0 || len(gh.Comments) != 0 {
		t.Fatalf("dry-run mutated gh: created=%v comments=%v", gh.Created, gh.Comments)
	}
	got := out.String()
	for _, want := range []string{"risk:a -> auto-start (ready)", "risk:b -> needs-review", "Mode"} {
		if !strings.Contains(got, want) {
			t.Errorf("dry-run output missing %q:\n%s", want, got)
		}
	}
}

func TestSay_AutoTriageBlockedByCascade(t *testing.T) {
	highBody := "## Mode\nimplement\n\n## Goal\nupdate auth\n\n## Scope\ninternal/auth/a.go\n\n## 受入条件\n\n- [ ] `go test ./...`\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `go test ./...`\n\n## Open questions\nnone\n"
	depBody := "## Mode\nimplement\n\n## Goal\nfollow-up\n\n## Scope\ninternal/util/b.go\n\n## 受入条件\n\n- [ ] `go test ./...`\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `go test ./...`\n\n## Open questions\nnone\n\nblocked-by: fix(auth): update auth\n"
	payload := `[{"title":"fix(auth): update auth","body":` + strconv.Quote(highBody) + `},{"title":"feat(util): follow-up","body":` + strconv.Quote(depBody) + `}]`
	r, gh, _, _ := newRunner(t, payload)
	r.Opts.AutoTriage = true
	r.Opts.StateDir = t.TempDir()
	r.Opts.RepoSlug = "acme/widgets"

	res, err := r.Say(context.Background(), "auth then util")
	if err != nil {
		t.Fatalf("Say AutoTriage error: %v", err)
	}
	if !reflect.DeepEqual(gh.Created[1].Labels, []string{"risk:b", "needs-review"}) {
		t.Errorf("dependent draft labels = %v, want [risk:b needs-review]", gh.Created[1].Labels)
	}
	if len(res.Assessments) != 2 || res.Assessments[1].AutoStart {
		t.Errorf("dependent assessment should be downgraded: %+v", res.Assessments)
	}
}

func TestSay_AutoTriageFreezeFailureRollsBack(t *testing.T) {
	lowBody := "## Mode\nimplement\n\n## Goal\nadd helper\n\n## 受入条件\n\n- [ ] `go test ./...`\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `go test ./...`\n\n## Open questions\nnone\n"
	r, gh, _, _ := newRunner(t, `[{"title":"feat(util): helper","body":`+strconv.Quote(lowBody)+`}]`)
	// Make StateDir a regular file so scenario freeze fails with ENOTDIR.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Opts.AutoTriage = true
	r.Opts.StateDir = blocker
	r.Opts.RepoSlug = "acme/widgets"

	res, err := r.Say(context.Background(), "add helper")
	if err == nil {
		t.Fatal("expected error when scenario freeze fails")
	}
	if len(res.Created) != 1 {
		t.Fatalf("Created = %+v", res.Created)
	}
	num := res.Created[0].Number
	if !slices.Contains(gh.RemovedLabels, testutil.LabelCall{Number: num, Label: "ready"}) {
		t.Errorf("ready label not removed on rollback: %+v", gh.RemovedLabels)
	}
	if !slices.Contains(gh.RemovedLabels, testutil.LabelCall{Number: num, Label: "risk:a"}) {
		t.Errorf("risk:a label not removed on rollback: %+v", gh.RemovedLabels)
	}
	if !slices.Contains(gh.AddedLabels, testutil.LabelCall{Number: num, Label: "needs-review"}) {
		t.Errorf("needs-review label not added on rollback: %+v", gh.AddedLabels)
	}
	if !slices.Contains(gh.AddedLabels, testutil.LabelCall{Number: num, Label: "risk:b"}) {
		t.Errorf("risk:b label not added on rollback: %+v", gh.AddedLabels)
	}
}

func TestSay_AutoTriageRedraft(t *testing.T) {
	lowBody := "## Mode\nimplement\n\n## Goal\nadd helper\n\n## 受入条件\n\n- [ ] `go test ./...`\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `go test ./...`\n\n## Open questions\nnone\n"
	highBody := "## Mode\nimplement\n\n## Goal\nedit payments\n\n## Scope\npayments/stripe.go\n\n## 受入条件\n\n- [ ] `go test ./...`\n\n## スコープ外\n\n- none\n\n## シナリオ\n\n1. `go test ./...`\n\n## Open questions\nnone\n"

	t.Run("low-risk redraft promotes to risk:a + ready", func(t *testing.T) {
		r, gh, _, _ := newRunner(t, `{"title":"feat(util): helper","body":`+strconv.Quote(lowBody)+`}`)
		gh.Issues[5] = ports.Issue{Number: 5, Title: "old", Body: "old body", Labels: []string{"needs-review", "risk:b"}}
		r.Opts.Redraft = 5
		r.Opts.AutoTriage = true
		r.Opts.StateDir = t.TempDir()
		r.Opts.RepoSlug = "acme/widgets"

		res, err := r.Say(context.Background(), "make it ready")
		if err != nil {
			t.Fatalf("redraft: %v", err)
		}
		if !res.Settled {
			t.Errorf("res.Settled = false, want true")
		}
		if !slices.Contains(gh.AddedLabels, testutil.LabelCall{Number: 5, Label: "risk:a"}) ||
			!slices.Contains(gh.AddedLabels, testutil.LabelCall{Number: 5, Label: "ready"}) {
			t.Errorf("AddedLabels = %+v", gh.AddedLabels)
		}
		if !slices.Contains(gh.RemovedLabels, testutil.LabelCall{Number: 5, Label: "needs-review"}) ||
			!slices.Contains(gh.RemovedLabels, testutil.LabelCall{Number: 5, Label: "risk:b"}) {
			t.Errorf("RemovedLabels = %+v", gh.RemovedLabels)
		}
	})

	t.Run("high-risk redraft keeps risk:b + needs-review with reason comment", func(t *testing.T) {
		r, gh, _, _ := newRunner(t, `{"title":"feat(pay): stripe","body":`+strconv.Quote(highBody)+`}`)
		gh.Issues[6] = ports.Issue{Number: 6, Title: "old", Body: "old body", Labels: []string{"needs-review"}}
		r.Opts.Redraft = 6
		r.Opts.AutoTriage = true
		r.Opts.HighRiskPaths = []string{"payments/*"}
		r.Opts.StateDir = t.TempDir()
		r.Opts.RepoSlug = "acme/widgets"

		res, err := r.Say(context.Background(), "touch payments")
		if err != nil {
			t.Fatalf("redraft: %v", err)
		}
		if res.Settled {
			t.Errorf("res.Settled = true, want false")
		}
		if !slices.Contains(gh.AddedLabels, testutil.LabelCall{Number: 6, Label: "risk:b"}) ||
			!slices.Contains(gh.AddedLabels, testutil.LabelCall{Number: 6, Label: "needs-review"}) {
			t.Errorf("AddedLabels = %+v", gh.AddedLabels)
		}
		if len(gh.Comments) == 0 || !strings.Contains(gh.Comments[0].Body, "payments/stripe.go") {
			t.Errorf("Comments = %+v, want matched path reason", gh.Comments)
		}
	})
}

