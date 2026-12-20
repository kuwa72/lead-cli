#!/usr/bin/env bash
# issue #94: `lead say` (仕様 AI) の振る舞いテスト。
# 一時HOME・一時リポジトリ・ダミー gh・ダミーエージェント（claude）の下で
#   - 一言 → エージェントを Read-Only ヘッドレス起動（-p --permission-mode plan --output-format stream-json --verbose）
#   - 返った JSON 配列 → gh issue create --title ... --label needs-review
#   - 複数件は本文で相互参照（gh issue edit）
#   - --follow-up N: 元 Issue を取得し本文に #N を含む
#   - --redraft N: gh issue edit + コメント、create しない
#   - --dry-run: gh の変更系を一切呼ばない
#   - エージェントログが状態ディレクトリ配下に残る
# をアサートする（grep 検査なし・実HOME/実リポジトリに触れない）。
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
unset XDG_STATE_HOME LEAD_SPEC_AGENT || true
export LEAD_STATE_FILE="$tmp/state/workflows.json"
mkdir -p "$HOME"

repo="$tmp/repo"
git init -q -b main "$repo" || fail "git init failed"
git -C "$repo" config user.email "t@t"
git -C "$repo" config user.name "t"
printf '# rules\nNO GREP TESTS IN THIS REPO\n' > "$repo/AGENTS.md"
git -C "$repo" add . && git -C "$repo" commit -qm init

export GH_LOG="$tmp/gh.log" AGENT_LOG="$tmp/agent.log" AGENT_OUT="$tmp/agent.out" COUNTER="$tmp/counter"
: > "$GH_LOG"; : > "$AGENT_LOG"; echo 200 > "$COUNTER"

mkdir -p "$tmp/bin"
# Dummy gh: one line per call ("GH <args...>", newlines in args shown as ~), canned answers.
cat > "$tmp/bin/gh" <<'EOF'
#!/bin/sh
printf 'GH %s\n' "$(printf '%s' "$*" | tr '\n' '~')" >> "$GH_LOG"
case "$1 $2" in
  "issue create")
    n=$(cat "$COUNTER"); echo $((n+1)) > "$COUNTER"
    echo "https://github.com/o/r/issues/$n" ;;
  "issue view")
    if [ "$5" = "comments" ]; then
      printf '{"comments":[{"author":{"login":"kuwa72"},"body":"exit code also","createdAt":"2026-09-08T00:00:00Z"}]}'
    else
      printf '{"number":%s,"title":"parent issue","body":"parent body","state":"OPEN"}' "$3"
    fi ;;
  "issue edit")
    # capture the --body-file content (last arg) when present
    for a in "$@"; do last="$a"; done
    case "$*" in *"--body-file"*) cp "$last" "$GH_LOG.body-$3" ;; esac ;;
  "issue comment") ;;
  "issue list") echo '[]' ;;
  *) echo "unexpected: $*" >&2; exit 3 ;;
esac
EOF
# Dummy agent: log argv one per line, cwd, then print canned output.
# AGENT_STALL=<sec> sleeps silently first (watchdog bait, issue #215);
# AGENT_CHAT=<n> prints a tick every 0.3s before the payload (keeps the
# log mtime fresh so the stall watchdog must not fire);
# AGENT_SLEEP delays output so progress reporting can be observed (issue #216).
cat > "$tmp/bin/claude" <<'EOF'
#!/bin/sh
printf '<%s>\n' "$@" >> "$AGENT_LOG"
printf 'CWD=%s\n' "$(pwd)" >> "$AGENT_LOG"
if [ -n "${AGENT_STALL:-}" ]; then sleep "$AGENT_STALL"; fi
if [ -n "${AGENT_CHAT:-}" ]; then
  i=0; while [ "$i" -lt "$AGENT_CHAT" ]; do echo tick; sleep 0.3; i=$((i+1)); done
fi
sleep "${AGENT_SLEEP:-0}"
cat "$AGENT_OUT"
EOF
# Dummy agy: same argv recorder (issue #204 verifies --print-timeout reaches it).
cat > "$tmp/bin/agy" <<'EOF'
#!/bin/sh
printf '<%s>\n' "$@" >> "$AGENT_LOG"
cat "$AGENT_OUT"
EOF
chmod +x "$tmp/bin/gh" "$tmp/bin/claude" "$tmp/bin/agy"
export PATH="$tmp/bin:$PATH"

CGO_ENABLED=0 go build -o "$tmp/lead" ./cmd/lead || fail "go build failed"

# --- 1. one-liner → two issues, cross-referenced ---------------------------------
cat > "$AGENT_OUT" <<'EOF'
Sure, here are the issues:
```json
[{"title":"feat(cli): add lead say","body":"## Mode\nimplement\n\n## Purpose\nsay"},
 {"title":"docs: describe lead say","body":"## Mode\ndocs"}]
```
EOF
out="$(cd "$repo" && "$tmp/lead" say "一言で Issue を起票したい" --agent claude 2>&1)" || fail "lead say exited non-zero: $out"

grep -qxF '<-p>' "$AGENT_LOG" || fail "agent missing -p: $(cat "$AGENT_LOG")"
grep -qxF '<--permission-mode>' "$AGENT_LOG" || fail "agent missing --permission-mode flag: $(cat "$AGENT_LOG")"
grep -qxF '<plan>' "$AGENT_LOG" || fail "agent missing plan mode value: $(cat "$AGENT_LOG")"
grep -qxF '<stream-json>' "$AGENT_LOG" || fail "agent missing stream-json format: $(cat "$AGENT_LOG")"
grep -q '一言で Issue を起票したい' "$AGENT_LOG" || fail "prompt lacks the one-liner"
grep -q 'NO GREP TESTS IN THIS REPO' "$AGENT_LOG" || fail "prompt lacks AGENTS.md content"
grep -qxF "CWD=$repo" "$AGENT_LOG" || fail "agent cwd was not the repo: $(cat "$AGENT_LOG")"

grep -q '^GH issue create --title feat(cli): add lead say --body ' "$GH_LOG" || fail "first issue create missing: $(cat "$GH_LOG")"
grep -q '^GH issue create --title docs: describe lead say --body ' "$GH_LOG" || fail "second issue create missing"
[ "$(grep -c '^GH issue create .* --label needs-review$' "$GH_LOG")" -eq 2 ] || fail "needs-review label not on both creates: $(cat "$GH_LOG")"
grep -q '^GH issue edit 200 --title feat(cli): add lead say --body-file ' "$GH_LOG" || fail "cross-reference edit for #200 missing"
grep -q '^GH issue edit 201 --title docs: describe lead say --body-file ' "$GH_LOG" || fail "cross-reference edit for #201 missing"
grep -q '#201' "$GH_LOG.body-200" || fail "#200 body does not reference #201: $(cat "$GH_LOG.body-200")"
grep -q '#200' "$GH_LOG.body-201" || fail "#201 body does not reference #200"
grep -q '^## Mode' "$GH_LOG.body-200" || fail "original body lost in cross-reference edit"
case "$out" in *"created #200 https://github.com/o/r/issues/200"*"created #201"*) ;; *) fail "output lacks created lines: $out";; esac
ls "$tmp/state/logs"/say-*.log >/dev/null 2>&1 || fail "agent log not written under state dir"
grep -q 'feat(cli): add lead say' "$tmp/state/logs"/say-*.log || fail "agent log lacks agent output"

# --- 2. --dry-run: agent runs, gh mutates nothing --------------------------------
: > "$GH_LOG"; : > "$AGENT_LOG"
out="$(cd "$repo" && "$tmp/lead" say "dry" --agent claude --dry-run 2>&1)" || fail "dry-run exited non-zero: $out"
if grep -Eq '^GH (issue create|issue edit|issue comment)' "$GH_LOG"; then fail "dry-run mutated gh: $(cat "$GH_LOG")"; fi
grep -q '^GH issue list --state closed' "$GH_LOG" || fail "dry-run did not read the merge evidence: $(cat "$GH_LOG")"
grep -q '^GH issue list --state open' "$GH_LOG" || fail "dry-run did not read the open issues: $(cat "$GH_LOG")"
grep -qxF '<-p>' "$AGENT_LOG" || fail "dry-run did not run the agent"
case "$out" in *"[dry-run] would create issue 1/2"*"labels: needs-review"*"docs: describe lead say"*) ;; *) fail "dry-run output unexpected: $out";; esac

# --- 3. --follow-up N: fetches N, body references #N -----------------------------
: > "$GH_LOG"; : > "$AGENT_LOG"
echo '[{"title":"fix(dispatch): handle NG","body":"## Purpose\nno explicit ref"}]' > "$AGENT_OUT"
(cd "$repo" && "$tmp/lead" say "実機で NG" --agent claude --follow-up 42 >/dev/null 2>&1) || fail "follow-up exited non-zero"
grep -q '^GH issue view 42 --json number,title,body,state,labels$' "$GH_LOG" || fail "parent issue not fetched: $(cat "$GH_LOG")"
grep -q 'parent body' "$AGENT_LOG" || fail "prompt lacks parent issue body"
grep -q '^GH issue create --title fix(dispatch): handle NG --body .*#42.* --label needs-review$' "$GH_LOG" || fail "follow-up body lacks #42: $(cat "$GH_LOG")"
grep -q '^GH issue edit' "$GH_LOG" && fail "single follow-up issue should not be edited"

# --- 4. --redraft N: edit + label + comment, no create ---------------------------
: > "$GH_LOG"; : > "$AGENT_LOG"
echo '{"title":"parent issue (revised)","body":"parent body\n- exit code asserted"}' > "$AGENT_OUT"
out="$(cd "$repo" && "$tmp/lead" say "exit code を受入条件に" --agent claude --redraft 42 2>&1)" || fail "redraft exited non-zero: $out"
grep -q '^GH issue view 42 --json comments$' "$GH_LOG" || fail "comments not fetched: $(cat "$GH_LOG")"
grep -q 'exit code also' "$AGENT_LOG" || fail "prompt lacks existing comments"
grep -q '^GH issue edit 42 --title parent issue (revised) --body-file ' "$GH_LOG" || fail "redraft edit missing: $(cat "$GH_LOG")"
grep -q 'exit code asserted' "$GH_LOG.body-42" || fail "redraft body not written"
grep -q '^GH issue edit 42 --add-label needs-review$' "$GH_LOG" || fail "needs-review label not kept"
grep -q '^GH issue comment 42 --body .*exit code を受入条件に' "$GH_LOG" || fail "change summary comment missing"
grep -q '^GH issue create' "$GH_LOG" && fail "redraft must not create issues"
case "$out" in *"redrafted #42"*) ;; *) fail "output lacks redrafted line: $out";; esac

# --- 5. bad agent output → non-zero, nothing created -----------------------------
: > "$GH_LOG"
echo 'I refuse.' > "$AGENT_OUT"
if (cd "$repo" && "$tmp/lead" say "x" --agent claude >/dev/null 2>&1); then fail "invalid agent output accepted"; fi
if grep -Eq '^GH (issue create|issue edit|issue comment)' "$GH_LOG"; then fail "gh mutated despite invalid agent output: $(cat "$GH_LOG")"; fi

# --- 6. agy gets a --print-timeout backstop; --timeout/LEAD_SPEC_TIMEOUT are gone (issue #215) ---
: > "$AGENT_LOG"
echo '[{"title":"feat: t","body":"b"}]' > "$AGENT_OUT"
(cd "$repo" && "$tmp/lead" say "x" --agent agy --dry-run >/dev/null 2>&1) || fail "agy say exited non-zero"
grep -qxF '<--print-timeout>' "$AGENT_LOG" || fail "agy argv missing --print-timeout: $(cat "$AGENT_LOG")"
grep -qxF '<24h0m0s>' "$AGENT_LOG" || fail "agy argv missing 24h0m0s backstop: $(cat "$AGENT_LOG")"

if (cd "$repo" && "$tmp/lead" say "x" --agent agy --timeout 42m --dry-run >/dev/null 2>&1); then
  fail "--timeout flag is still accepted"
fi

: > "$AGENT_LOG"
(cd "$repo" && LEAD_SPEC_TIMEOUT=25m "$tmp/lead" say "x" --agent agy --dry-run >/dev/null 2>&1) || fail "env-timeout say exited non-zero"
grep -qxF '<25m0s>' "$AGENT_LOG" && fail "LEAD_SPEC_TIMEOUT still reaches agy: $(cat "$AGENT_LOG")"
grep -qxF '<24h0m0s>' "$AGENT_LOG" || fail "agy argv lost the 24h0m0s backstop: $(cat "$AGENT_LOG")"

# --- 7. stall watchdog: silent agent is killed at stall_timeout (issue #215) ------
mkdir -p "$tmp/state"
printf '{"stall_timeout":"1s"}' > "$tmp/state/inbox-config.json"
: > "$AGENT_LOG"
out="$(cd "$repo" && AGENT_STALL=60 timeout 30 "$tmp/lead" say "x" --agent claude 2>&1)" && fail "silent agent run succeeded: $out"
case "$out" in *stalled*"no output"*) ;; *) fail "error lacks stall reason: $out";; esac
case "$out" in *say-*".log"*) ;; *) fail "error lacks log path: $out";; esac

# --- 7b. an agent that keeps writing is never killed by the stall watchdog -------
: > "$AGENT_LOG"; : > "$GH_LOG"
echo '[{"title":"feat: chatty","body":"b"}]' > "$AGENT_OUT"
out="$(cd "$repo" && AGENT_CHAT=8 timeout 30 "$tmp/lead" say "chatty" --agent claude 2>&1)" || fail "chatty agent was killed: $out"
grep -q '^GH issue create --title feat: chatty ' "$GH_LOG" || fail "chatty run did not file the issue: $(cat "$GH_LOG")"

rm -f "$tmp/state/inbox-config.json"

# --- 7c. progress: 遅延出力エージェント実行中に経過時間・最終出力からの経過を表示 ---
: > "$AGENT_LOG"
echo '[{"title":"feat: t","body":"b"}]' > "$AGENT_OUT"
out="$(cd "$repo" && AGENT_SLEEP=3 LEAD_SPEC_PROGRESS_INTERVAL=1s "$tmp/lead" say "x" --agent claude --dry-run 2>&1)" \
  || fail "slow say exited non-zero: $out"
case "$out" in *"running"*"last output"*) ;; *) fail "no elapsed/last-output progress lines: $out";; esac

# --- 8. help ---------------------------------------------------------------------
# Capture first: `lead ... | grep -q` closes the pipe early and, under
# pipefail, turns the producer's SIGPIPE into a spurious test failure.
say_help="$("$tmp/lead" say --help)"
case "$say_help" in *"--follow-up"*) ;; *) fail "say --help lacks --follow-up" ;; esac
case "$say_help" in *"--timeout"*) fail "say --help still lists --timeout" ;; esac
root_help="$("$tmp/lead" --help)"
case "$root_help" in *"say"*) ;; *) fail "root help lacks say" ;; esac

echo "PASS: test_say"
