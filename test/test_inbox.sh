#!/usr/bin/env bash
# issue #91: 受信箱 TUI（既定サブコマンド）の振る舞いテスト。
# 一時HOME・一時リポジトリ・ダミー gh/EDITOR の下で
#   非TTY の bare `lead` は非ゼロ終了し --help を案内する
#   `lead --help` / `--version` は従来どおり
#   LEAD_TEST_INBOX_KEYS で各キーが gh に渡す argv（ラベル付け外し・コメント・close・本文）
# をアサートする（grep検査なし・実HOME/実リポジトリに触れない）。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

REAL_GOPATH="$(go env GOPATH)"
REAL_GOCACHE="$(go env GOCACHE)"
export HOME="$tmp/home"
export GOPATH="$REAL_GOPATH" GOCACHE="$REAL_GOCACHE"
unset XDG_STATE_HOME LEAD_TEST_INBOX_KEYS || true
export LEAD_STATE_FILE="$tmp/state/workflows.json"
export PROTECTED=1
mkdir -p "$HOME"

repo="$tmp/repo"
git init -q -b main "$repo" || fail "git init failed"
git -C "$repo" config user.email "t@t"
git -C "$repo" config user.name "t"
git -C "$repo" remote add origin git@github.com:acme/widgets.git
echo "# rules" > "$repo/AGENTS.md"
git -C "$repo" add . && git -C "$repo" commit -qm init

export GH_LOG="$tmp/gh.log" GH_STDIN="$tmp/gh-stdin.txt" EDITOR_LOG="$tmp/editor.log" BROWSER_LOG="$tmp/browser.log"
: > "$GH_LOG"; : > "$EDITOR_LOG"; : > "$BROWSER_LOG"

mkdir -p "$tmp/bin"
cat > "$tmp/bin/gh" <<'EOF'
#!/bin/sh
echo "GH $*" >> "$GH_LOG"
case "$1 $2" in
  "issue list")
    case "$*" in
      *"--label needs-review"*) printf '[{"number":7,"title":"spec: warn on zero stock"},{"number":8,"title":"spec: second"}]' ;;
      *"--label blocked"*) printf '[{"number":9,"title":"impl: stuck on flaky test"}]' ;;
      *"--state closed"*) printf '[{"number":42,"title":"feat: merged","closedAt":"2026-09-09T17:00:00Z"}]' ;;
      *) printf '[]' ;;
    esac ;;
  "issue view")
    case "$*" in
      *"--json url"*) printf '{"url":"https://github.com/acme/widgets/issues/%s"}' "$3" ;;
      *) printf '{"number":%s,"title":"spec: warn on zero stock","body":"## Acceptance\\n- warns","state":"OPEN"}' "$3" ;;
    esac ;;
  "config get") echo 'could not find key' >&2; exit 1 ;;
  "issue edit")
    case "$*" in *"--body-file -"*) cat > "$GH_STDIN" ;; esac ;;
  "issue comment"|"issue close") : ;;
  "issue create") echo "https://github.com/acme/widgets/issues/101" ;;
  "pr view")
    case "$*" in
      *"--json body"*) printf '{"body":"## Acceptance\\n- [ ] task A\\n- [x] task B\\n"}' ;;
      *) echo "unexpected pr view: $*" >&2; exit 3 ;;
    esac ;;
  "api repos/acme/widgets")
    case "$*" in
      *default_branch*) printf 'main\n' ;;
      *allow_auto_merge*) printf 'true\n' ;;
      *) echo "unexpected gh api jq: $*" >&2; exit 3 ;;
    esac ;;
  "api repos/acme/widgets/branches/main/protection")
    if [ -n "${PROTECTED:-}" ]; then
      printf '{"required_status_checks":{"contexts":["test"]},"required_pull_request_reviews":{}}'
    else
      echo "gh: Branch not protected (HTTP 404)" >&2; exit 1
    fi ;;
  "api repos/acme/widgets/rules/branches/main") printf '[]' ;;
  *) echo "unexpected gh call: $*" >&2; exit 3 ;;
esac
EOF
# Dummy spec agent (default: agy): record argv, print one draft on stdout.
cat > "$tmp/bin/agy" <<'EOF'
#!/bin/sh
echo "AGY $*" >> "$AGY_LOG"
printf '[{"title":"fix(stock): warn on zero stock","body":"## Acceptance\\n- warns"}]\n'
EOF
# Dummy $EDITOR: log argv, append one line to the file it was given.
cat > "$tmp/bin/fake-editor" <<'EOF'
#!/bin/sh
for a in "$@"; do printf '<%s>\n' "$a" >> "$EDITOR_LOG"; done
printf -- '- edited by human\n' >> "$1"
EOF
chmod +x "$tmp/bin/gh" "$tmp/bin/fake-editor" "$tmp/bin/agy"

# Dummy herdr (must never be called — issue #225) and less ($PAGER) for p.
export HERDR_LOG="$tmp/herdr.log" PAGER_LOG="$tmp/pager.log"
: > "$HERDR_LOG"; : > "$PAGER_LOG"
cat > "$tmp/bin/herdr" <<'EOF'
#!/bin/sh
for a in "$@"; do printf '<%s>\n' "$a" >> "$HERDR_LOG"; done
EOF
cat > "$tmp/bin/less" <<'EOF'
#!/bin/sh
for a in "$@"; do printf '<%s>\n' "$a" >> "$PAGER_LOG"; done
EOF
# Dummy browser for the o key: log argv so the test can assert the URL
# the self-implemented opener received (issue #217).
cat > "$tmp/bin/fakebrowser" <<'EOF'
#!/bin/sh
for a in "$@"; do printf '<%s>\n' "$a" >> "$BROWSER_LOG"; done
EOF
chmod +x "$tmp/bin/herdr" "$tmp/bin/less" "$tmp/bin/fakebrowser"

export AGY_LOG="$tmp/agy.log"; : > "$AGY_LOG"
export PATH="$tmp/bin:$PATH"
export EDITOR=fake-editor
export GH_BROWSER=fakebrowser

# Provide a workflow record so the blocked issue has an agent log to peek.
mkdir -p "$(dirname "$LEAD_STATE_FILE")"
cat > "$LEAD_STATE_FILE" <<'EOF'
{"version":1,"workflows":[{"issue":9,"status":"blocked","agent":"claude","attempts":3,"log_path":"/logs/issue-9.log","branch":"issue/9-stuck","pull_requests":[{"number":99,"status":"open"}]}]}
EOF
cat > "$(dirname "$LEAD_STATE_FILE")/inbox-seen.json" <<'EOF'
{"help_shown":true}
EOF

CGO_ENABLED=0 go build -o "$tmp/lead" ./cmd/lead || fail "go build failed"
cd "$repo"

# --- 1. non-TTY bare lead: non-zero + --help hint; help/version still work -----
set +e
err_out="$("$tmp/lead" </dev/null 2>&1 >/dev/null)"
rc=$?
set -e
[ "$rc" -ne 0 ] || fail "bare lead on non-TTY exited 0"
case "$err_out" in *"--help"*) ;; *) fail "non-TTY error lacks --help hint: $err_out";; esac
[ ! -s "$GH_LOG" ] || fail "non-TTY bare lead must not call gh: $(cat "$GH_LOG")"

help_out="$("$tmp/lead" --help)" || fail "lead --help exited non-zero"
case "$help_out" in *"dispatch"*"run"*|*"run"*"dispatch"*) ;; *) fail "lead --help lacks command list";; esac
"$tmp/lead" -h >/dev/null || fail "lead -h exited non-zero"
ver_out="$("$tmp/lead" --version)" || fail "lead --version exited non-zero"
case "$ver_out" in *lead*) ;; *) fail "lead --version output unexpected: $ver_out";; esac

# --- 2. a: approve first needs-review issue (7) ------------------------------------
: > "$GH_LOG"
out="$(LEAD_TEST_INBOX_KEYS=j,j,a,q "$tmp/lead" 2>&1)" || fail "headless j,j,a,q exited non-zero: $out"
grep -qxF 'GH issue list --state open --label needs-review --limit 300 --json number,title,updatedAt,parent,blockedBy' "$GH_LOG" \
  || fail "needs-review listing argv wrong: $(cat "$GH_LOG")"
grep -qxF 'GH issue list --state open --label blocked --limit 300 --json number,title,updatedAt,parent,blockedBy' "$GH_LOG" \
  || fail "blocked listing argv wrong"
grep -qxF 'GH issue edit 7 --remove-label needs-review' "$GH_LOG" || fail "needs-review not removed: $(cat "$GH_LOG")"
grep -qxF 'GH issue edit 7 --add-label ready' "$GH_LOG" || fail "ready not added"
grep -q 'issue close' "$GH_LOG" && fail "approve must not close"
case "$out" in *"acme/widgets"*"#7"*) ;; *) fail "screen lacks repo header / issue row: $out";; esac
case "$out" in *"Blocked (1)"*"#9"*) ;; *) fail "blocked section missing: $out";; esac

# --- 3. j,j,j,a: approve second issue (8) ----------------------------------------
: > "$GH_LOG"
LEAD_TEST_INBOX_KEYS=j,j,j,a,q "$tmp/lead" >/dev/null 2>&1 || fail "headless j,j,j,a,q failed"
grep -qxF 'GH issue edit 8 --add-label ready' "$GH_LOG" || fail "second issue not approved: $(cat "$GH_LOG")"
grep -q 'edit 7 ' "$GH_LOG" && fail "first issue touched by j,j,j,a"

# --- 4. a on blocked issue (9): opens confirm modal, q cancels without edits ----
: > "$GH_LOG"
LEAD_TEST_INBOX_KEYS=a,q "$tmp/lead" >/dev/null 2>&1 || fail "headless a,q failed"
grep -q 'issue edit' "$GH_LOG" && fail "blocked issue must not be approved without confirm: $(cat "$GH_LOG")"

# --- 5. x with reason: confirm (y) then comment then close -----------------------
: > "$GH_LOG"
LEAD_TEST_INBOX_KEYS='j,j,x,text:duplicate of #3,enter,y,q' "$tmp/lead" >/dev/null 2>&1 || fail "headless x flow failed"
grep -qxF 'GH issue comment 7 --body duplicate of #3' "$GH_LOG" || fail "reject comment wrong: $(cat "$GH_LOG")"
grep -qxF 'GH issue close 7' "$GH_LOG" || fail "reject did not close"
c_line="$(grep -n 'issue comment 7' "$GH_LOG" | cut -d: -f1)"
x_line="$(grep -n 'issue close 7' "$GH_LOG" | cut -d: -f1)"
[ "$c_line" -lt "$x_line" ] || fail "comment must precede close"

# --- 6. t on blocked issue: comment and unblock to ready --------------------------
: > "$GH_LOG"
LEAD_TEST_INBOX_KEYS='t,text:retry with -race,enter,q' "$tmp/lead" >/dev/null 2>&1 || fail "headless t flow failed"
grep -qxF 'GH issue comment 9 --body retry with -race' "$GH_LOG" || fail "t comment wrong: $(cat "$GH_LOG")"
grep -q 'issue close' "$GH_LOG" && fail "t must not close"
grep -qxF 'GH issue edit 9 --remove-label blocked' "$GH_LOG" || fail "t did not remove blocked: $(cat "$GH_LOG")"
grep -qxF 'GH issue edit 9 --add-label ready' "$GH_LOG" || fail "t did not add ready: $(cat "$GH_LOG")"

# --- 7. e: $EDITOR edits body, then body update + approve --------------------------
: > "$GH_LOG"; : > "$EDITOR_LOG"; rm -f "$GH_STDIN"
LEAD_TEST_INBOX_KEYS=j,j,e,q "$tmp/lead" >/dev/null 2>&1 || fail "headless e flow failed"
grep -q '^<' "$EDITOR_LOG" || fail "editor was not invoked"
grep -qxF 'GH issue view 7 --json number,title,body,state,labels' "$GH_LOG" || fail "e did not fetch body: $(cat "$GH_LOG")"
grep -qxF 'GH issue edit 7 --body-file -' "$GH_LOG" || fail "body not updated via stdin: $(cat "$GH_LOG")"
[ -f "$GH_STDIN" ] || fail "gh did not receive body on stdin"
printf '## Acceptance\n- warns- edited by human\n' | cmp -s - "$GH_STDIN" \
  || fail "edited body mismatch: $(cat "$GH_STDIN")"
grep -qxF 'GH issue edit 7 --remove-label needs-review' "$GH_LOG" || fail "e did not remove needs-review"
grep -qxF 'GH issue edit 7 --add-label ready' "$GH_LOG" || fail "e did not add ready"

# --- 8. r: AGENTS.md opens in $EDITOR, gh untouched ------------------------------
: > "$GH_LOG"; : > "$EDITOR_LOG"
LEAD_TEST_INBOX_KEYS=r,q "$tmp/lead" >/dev/null 2>&1 || fail "headless r failed"
grep -qxF "<$repo/AGENTS.md>" "$EDITOR_LOG" || fail "editor did not open repo AGENTS.md: $(cat "$EDITOR_LOG")"
grep -q 'issue edit\|issue comment\|issue close' "$GH_LOG" && fail "r must not touch gh"

# --- 9. o: browser; enter: detail fetch --------------------------------------------
: > "$GH_LOG"; : > "$BROWSER_LOG"
LEAD_TEST_INBOX_KEYS=j,j,o,enter,esc,q "$tmp/lead" >/dev/null 2>&1 || fail "headless o/enter failed"
grep -qxF 'GH issue view 7 --json url' "$GH_LOG" || fail "o did not fetch the issue URL: $(cat "$GH_LOG")"
grep -qxF '<https://github.com/acme/widgets/issues/7>' "$BROWSER_LOG" \
  || fail "o opener did not receive the URL: $(cat "$BROWSER_LOG")"
grep -q 'issue view 7 --web' "$GH_LOG" && fail "--web must not be used"
grep -qxF 'GH issue view 7 --json number,title,body,state,labels' "$GH_LOG" || fail "enter did not fetch detail"

# --- 9.5. enter on blocked issue with linked PR: shows issue body + PR checklist ----
: > "$GH_LOG"
out="$(LEAD_TEST_INBOX_KEYS='enter' "$tmp/lead" 2>&1)" || fail "headless detail with PR failed"
case "$out" in *"## Acceptance"*) ;; *) fail "detail missing issue body: $out";; esac
case "$out" in *"PR body"*) ;; *) fail "detail missing PR header: $out";; esac
case "$out" in *"- [ ] task A"*) ;; *) fail "detail missing PR checklist: $out";; esac
case "$out" in *"（PR 未記録）"*) fail "detail should not show 'no PR' when linked: $out";; esac
grep -qxF 'GH issue view 9 --json number,title,body,state,labels' "$GH_LOG" || fail "enter did not fetch issue #9: $(cat "$GH_LOG")"
grep -qxF 'GH pr view 99 --json body' "$GH_LOG" || fail "enter did not fetch PR body: $(cat "$GH_LOG")"

# --- 10. s: 直接起票（デフォルト） & !prefix での spec AI 起票 -------------------------
: > "$GH_LOG"; : > "$AGY_LOG"
LEAD_TEST_INBOX_KEYS='s,text:direct quick issue,enter,q' "$tmp/lead" >/dev/null 2>&1 || fail "headless direct s flow failed"
tr '\n' ' ' < "$GH_LOG" | grep -q 'issue create --title direct quick issue --body Created from lead inbox. --label needs-review' \
  || fail "s did not create a direct needs-review issue: $(cat "$GH_LOG")"

: > "$GH_LOG"; : > "$AGY_LOG"
LEAD_TEST_INBOX_KEYS='s,text:!add alert on zero stock,enter,q' "$tmp/lead" >/dev/null 2>&1 || fail "headless !s flow failed"
grep -q 'add alert on zero stock' "$AGY_LOG" || fail "one-liner not passed to spec agent: $(cat "$AGY_LOG")"
# --body contains a newline, so the argv record spans two log lines.
tr '\n' ' ' < "$GH_LOG" | grep -q 'issue create --title fix(stock): warn on zero stock --body ## Acceptance - warns --label risk:b --label needs-review' \
  || fail "s did not create a risk:b needs-review issue from the draft: $(cat "$GH_LOG")"
grep -q 'lead-risk-triage' "$GH_LOG" \
  || fail "s did not post the risk triage comment for the incomplete draft: $(cat "$GH_LOG")"

# --- 11. n: 実機NG → 元 Issue 参照つき追い Issue --------------------------------------
: > "$GH_LOG"; : > "$AGY_LOG"
LEAD_TEST_INBOX_KEYS='j,j,n,text:still broken on main,enter,q' "$tmp/lead" >/dev/null 2>&1 || fail "headless n flow failed"
grep -qxF 'GH issue view 7 --json number,title,body,state,labels' "$GH_LOG" \
  || fail "n did not fetch the parent issue: $(cat "$GH_LOG")"
grep -q 'issue create' "$GH_LOG" || fail "n did not create a follow-up issue"
tr '\n' ' ' < "$GH_LOG" | grep -q 'issue create.*#7' \
  || fail "follow-up body lacks the #7 reference: $(cat "$GH_LOG")"

# --- 12. p under HERDR_ENV=1: pager (less) opens the log, herdr stays silent ---
: > "$HERDR_LOG"; : > "$PAGER_LOG"
HERDR_ENV=1 PAGER= LEAD_TEST_INBOX_KEYS='p,q' "$tmp/lead" >/dev/null 2>&1 || fail "headless p failed"
[ ! -s "$HERDR_LOG" ] || fail "p must not invoke herdr: $(cat "$HERDR_LOG")"
grep -qxF '</logs/issue-9.log>' "$PAGER_LOG" || fail "p did not open the log via pager: $(cat "$PAGER_LOG")"

# --- 13. p without herdr env: same pager path ------------------------------------
: > "$PAGER_LOG"
LEAD_TEST_INBOX_KEYS='p,q' PAGER= "$tmp/lead" >/dev/null 2>&1 || fail "headless p pager failed"
grep -qxF '</logs/issue-9.log>' "$PAGER_LOG" || fail "p did not open the log via $PAGER/less: $(cat "$PAGER_LOG")"

# --- 14. unknown key token is an error ------------------------------------------------
LEAD_TEST_INBOX_KEYS=bogus-key "$tmp/lead" >/dev/null 2>&1 && fail "unknown key token exited 0"

# --- 14.5. header selection and per-section toggle ----------------------------------
: > "$GH_LOG"
out="$(LEAD_TEST_INBOX_KEYS='j,enter,q' "$tmp/lead" 2>&1)" || fail "header toggle failed"
case "$out" in *"▸ Needs review (2)"*|*"> Needs review (2)"*) ;; *) fail "review header not collapsed: $out";; esac
grep -qE 'issue view|issue edit|issue close|issue comment' "$GH_LOG" && fail "header enter must not call gh issue: $(cat "$GH_LOG")"

# --- 15. merged section: recently closed issues show, c confirms and hides them ----
seen_dir="$(dirname "$LEAD_STATE_FILE")"
mkdir -p "$seen_dir"
cat > "$seen_dir/inbox-seen.json" <<'EOF'
{"last_seen_at":"2026-09-09T00:00:00Z","confirmed":[],"help_shown":true}
EOF

out="$(LEAD_TEST_INBOX_KEYS='z,q' "$tmp/lead" 2>&1)" || fail "headless merged show failed"
case "$out" in *"Merged (1)"*"#42"*"feat: merged"*) ;; *) fail "merged issue #42 not shown: $out";; esac
grep -q 'issue list --state closed' "$GH_LOG" || fail "ListMergedSince not called: $(cat "$GH_LOG")"

# Reset the open timestamp and confirm the merged issue.
cat > "$seen_dir/inbox-seen.json" <<'EOF'
{"last_seen_at":"2026-09-09T00:00:00Z","confirmed":[],"help_shown":true}
EOF
out="$(LEAD_TEST_INBOX_KEYS='z,j,j,j,j,j,j,j,c,q' "$tmp/lead" 2>&1)" || fail "headless c on merged failed"
case "$out" in *"Merged (0)"*) ;; *) fail "merged issue still shown after c: $out";; esac
case "$out" in *"Confirmed #42 as read"*":undo"*) ;; *) fail "c status missing: $out";; esac
grep -q '42' "$seen_dir/inbox-seen.json" || fail "inbox-seen not updated: $(cat "$seen_dir/inbox-seen.json")"

# --- 17. first launch shows help and persists dismissal ----------------------
rm -f "$seen_dir/inbox-seen.json"
out="$(LEAD_TEST_INBOX_KEYS='q' "$tmp/lead" 2>&1)" || fail "headless first launch failed"
case "$out" in *"Inbox actions"*) ;; *) fail "first-launch help missing: $out";; esac
case "$out" in *"[Esc/q/?] Close"*) ;; *) fail "help close hint missing: $out";; esac
case "$out" in *"lines"*) ;; *) fail "help scroll position indicator missing: $out";; esac
case "$(cat "$seen_dir/inbox-seen.json")" in *'"help_shown":true'*|*'"help_shown": true'*) ;; *) fail "help dismissal was not persisted: $(cat "$seen_dir/inbox-seen.json")";; esac

# --- 18. second launch starts in list mode after help was dismissed -----------
out="$(LEAD_TEST_INBOX_KEYS='q' "$tmp/lead" 2>&1)" || fail "headless second launch failed"
case "$out" in *"Inbox actions"*) fail "help unexpectedly shown on second launch: $out";; esac
case "$out" in *"[Enter] Open"*"[?] Help"*) ;; *) fail "list footer labels missing: $out";; esac

# --- 18. organized scrollable help generated from actionRegistry -------------
out1="$(LEAD_TEST_INBOX_KEYS='?' "$tmp/lead" 2>&1)" || fail "explicit help page 1 failed"
out2="$(LEAD_TEST_INBOX_KEYS='?,pgdown' "$tmp/lead" 2>&1)" || fail "explicit help page 2 failed"
out3="$(LEAD_TEST_INBOX_KEYS='?,pgdown,pgdown' "$tmp/lead" 2>&1)" || fail "explicit help page 3 failed"
out="$out1
$out2
$out3"
for label in "Move" "[Tab]" "[z]" "Issue actions" "[p]" "[c]" "[n]" "Global" "[s]" "[/]" "[:]" "[?]" "Log Follow"; do
  case "$out" in *"$label"*) ;; *) fail "help missing $label: $out";; esac
done

# --- 19. L key opens log history ----------------------------------------------
out="$(LEAD_TEST_INBOX_KEYS='L' "$tmp/lead" 2>&1)" || fail "headless L failed"
case "$out" in *"Event Log"*) ;; *) fail "log history view missing: $out";; esac

echo "inbox tests passed"

