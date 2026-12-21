#!/usr/bin/env bash
set -euo pipefail

# test_inbox_running_preview.sh: verifies real-time log preview and attach for running agents (issue #143).
# Asserts that In Progress issues show live agent logs in the preview pane and support peek/attach.

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

REAL_GOPATH="$(go env GOPATH)"
REAL_GOCACHE="$(go env GOCACHE)"
export HOME="$tmp/home"
export GOPATH="$REAL_GOPATH" GOCACHE="$REAL_GOCACHE"
if [ -d "/home/linuxbrew/.linuxbrew/bin" ]; then
  export PATH="/home/linuxbrew/.linuxbrew/bin:$PATH"
fi
unset XDG_STATE_HOME || true
unset LEAD_STATE_FILE || true
mkdir -p "$HOME"

repo="$tmp/repo"
git init -q -b main "$repo" || fail "git init failed"
git -C "$repo" config user.email "t@t"
git -C "$repo" config user.name "t"
git -C "$repo" remote add origin https://github.com/kuwa72/lead-cli.git
echo x > "$repo/f.txt"
git -C "$repo" add .
git -C "$repo" commit -qm init || fail "fixture commit failed"

log_file="$tmp/agent-143.log"
cat > "$log_file" <<'EOF'
[agy] Initializing workspace
[agy] Step 1: reading issue requirements
[agy] Step 2: running TDD tests
[agy] Result: all checks passed!
EOF

started_144="$(date -u -d '2 hours ago' +%Y-%m-%dT%H:%M:%SZ)"

state_dir="$HOME/.local/state/lead"
mkdir -p "$state_dir"
cat > "$state_dir/workflows.json" <<EOF
{
  "version": 1,
  "workflows": [
    {
      "repository": "https://github.com/kuwa72/lead-cli.git",
      "issue": 143,
      "mode": "implement",
      "status": "in_progress",
      "branch": "issue/143-preview-test",
      "agent": "agy",
      "log_path": "$log_file",
      "updated_at": "2026-09-11T07:00:00Z"
    },
    {
      "repository": "https://github.com/kuwa72/lead-cli.git",
      "issue": 144,
      "mode": "implement",
      "status": "in_progress",
      "branch": "issue/144-no-log",
      "agent": "claude",
      "log_path": "$tmp/missing-144.log",
      "started_at": "$started_144",
      "updated_at": "2026-09-11T07:00:00Z"
    }
  ]
}
EOF

cat > "$state_dir/inbox-seen.json" <<'EOF'
{"last_seen_at":"2026-09-11T00:00:00Z","confirmed":[],"help_shown":true}
EOF

mkdir -p "$tmp/bin"
cat > "$tmp/bin/gh" <<'EOF'
#!/bin/sh
case "$*" in
  *"--jq .default_branch"*)
    echo "main"
    ;;
  *"--jq .allow_auto_merge"*)
    echo "true"
    ;;
  *"branches/main/protection"*)
    printf '{"required_status_checks":{"contexts":["ci"]},"required_pull_request_reviews":{}}'
    ;;
  *"rules/branches/main"*)
    printf '[]'
    ;;
  *"api repos/"*)
    printf '{"default_branch":"main","allow_auto_merge":true}'
    ;;
  *"issue list"*)
    printf '[]'
    ;;
  *"issue view 143"*)
    printf '{"number":143,"title":"feat: running agent log preview","body":"issue body","state":"OPEN"}'
    ;;
  *"issue view 144"*)
    printf '{"number":144,"title":"feat: no log file yet","body":"issue body","state":"OPEN"}'
    ;;
  *)
    printf '[]'
    ;;
esac
EOF
chmod +x "$tmp/bin/gh"

herdr_log="$tmp/herdr.log"
pager_log="$tmp/pager.log"
: > "$herdr_log"; : > "$pager_log"
# Dummy herdr must never be invoked (issue #225); dummy less acts as $PAGER.
cat > "$tmp/bin/herdr" <<EOF
#!/bin/sh
echo "HERDR \$*" >> "$herdr_log"
EOF
cat > "$tmp/bin/less" <<EOF
#!/bin/sh
for a in "\$@"; do printf '<%s>\n' "\$a" >> "$pager_log"; done
EOF
chmod +x "$tmp/bin/herdr" "$tmp/bin/less"

export PATH="$tmp/bin:$PATH"
CGO_ENABLED=0 go build -o "$tmp/lead" ./cmd/lead || fail "go build failed"

cd "$repo"

# 1. Start inbox headless: Running is expanded by default and focuses #143; tab 3:Log shows Agent Live Output, then quit
out="$(LEAD_TEST_INBOX_WIDTH=130 LEAD_TEST_INBOX_HEIGHT=30 LEAD_TEST_INBOX_KEYS=k,j,3,q "$tmp/lead" 2>&1)" || fail "lead exited non-zero: $out"
printf '%s\n' "$out" > "$tmp/screen.log"

case "$out" in
  *"Agent Live Output"*) ;;
  *) fail "3:Log tab did not contain 'Agent Live Output': $out" ;;
esac

case "$out" in
  *"Step 2: running TDD tests"*) ;;
  *) fail "3:Log tab did not contain expected log lines: $out" ;;
esac

case "$out" in
  *"Agent: agy"*) ;;
  *) fail "3:Log tab did not contain 'Agent: agy': $out" ;;
esac

case "$out" in
  *"Active:"*" ago"*) ;;
  *) fail "3:Log tab did not contain last-activity (Active: ... ago): $out" ;;
esac

# 1b. #144 has no log file: last-activity must fall back to started_at
# (issue #216 — same definition as the dispatch watchdog).
out="$(LEAD_TEST_INBOX_WIDTH=130 LEAD_TEST_INBOX_HEIGHT=30 LEAD_TEST_INBOX_KEYS=j,q "$tmp/lead" 2>&1)" || fail "lead exited non-zero: $out"
printf '%s\n' "$out" > "$tmp/screen-144.log"
case "$out" in
  *"Active: 2h ago"*) ;;
  *) fail "preview for #144 did not fall back to started_at: $out" ;;
esac

# 2. Peek with 'p' opens the agent log via $PAGER (herdr removed, issue #225)
: > "$herdr_log"; : > "$pager_log"
HERDR_ENV=1 PAGER=less LEAD_TEST_INBOX_KEYS=p,q "$tmp/lead" >/dev/null 2>&1 || fail "peek keypress failed"
grep -qxF "<$log_file>" "$pager_log" || fail "p did not open the log via pager: $(cat "$pager_log")"
[ ! -s "$herdr_log" ] || fail "p must not invoke herdr: $(cat "$herdr_log")"

echo "inbox running log preview and attach checks passed"
