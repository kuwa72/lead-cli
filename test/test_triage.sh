#!/usr/bin/env bash
# issue #359: `lead triage` and `lead say --auto-triage` behavior tests.
# Uses a temp HOME, temp repo, dummy gh, and dummy claude (no source grep).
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
mkdir -p "$HOME" "$tmp/bin"

repo="$tmp/repo"
git init -q -b main "$repo" || fail "git init failed"
git -C "$repo" config user.email "t@t"
git -C "$repo" config user.name "t"
git -C "$repo" remote add origin "https://github.com/acme/widgets.git"
printf '# rules\nTDD\n' > "$repo/AGENTS.md"
git -C "$repo" add . && git -C "$repo" commit -qm init

export GH_LOG="$tmp/gh.log" AGENT_OUT="$tmp/agent.out"
: > "$GH_LOG"

cat > "$tmp/bin/gh" <<'EOF'
#!/bin/sh
printf 'GH %s\n' "$(printf '%s' "$*" | tr '\n' '~')" >> "$GH_LOG"
case "$1 $2" in
  "issue list")
    case "$*" in
      *"--label needs-review"*)
        printf '[{"number":11,"title":"feat(util): helper","updatedAt":"2026-12-01T00:00:00Z"},{"number":12,"title":"fix(auth): token","updatedAt":"2026-12-01T00:00:00Z"}]' ;;
      *)
        printf '[]' ;;
    esac ;;
  "issue view")
    if [ "${5:-}" = "comments" ]; then
      printf '{"comments":[]}'
    elif [ "$3" = "11" ]; then
      printf '{"number":11,"title":"feat(util): helper","body":"## Mode\\nimplement\\n\\n## Goal\\nadd helper\\n\\n## Scope\\ninternal/util/h.go\\n\\n## Acceptance criteria\\n- [ ] `go test ./internal/util/...` passes\\n\\n## シナリオ\\n1. `go test ./internal/util/...` exits 0\\n\\n## Open questions\\nnone\\n","state":"OPEN","labels":[{"name":"needs-review"},{"name":"risk:b"}]}'
    elif [ "$3" = "12" ]; then
      printf '{"number":12,"title":"fix(auth): token","body":"## Mode\\nimplement\\n\\n## Goal\\nfix token\\n\\n## Scope\\ninternal/auth/token.go\\n\\n## Acceptance criteria\\n- [ ] `go test ./internal/auth/...` passes\\n\\n## シナリオ\\n1. `go test ./internal/auth/...` exits 0\\n\\n## Open questions\\nnone\\n","state":"OPEN","labels":[{"name":"needs-review"}]}'
    else
      echo "unexpected issue: $3" >&2; exit 2
    fi ;;
  "issue edit") ;;
  "issue comment") ;;
  *) echo "unexpected: $*" >&2; exit 3 ;;
esac
EOF

cat > "$tmp/bin/claude" <<'EOF'
#!/bin/sh
cat "$AGENT_OUT"
EOF

chmod +x "$tmp/bin/gh" "$tmp/bin/claude"
export PATH="$tmp/bin:$PATH"

CGO_ENABLED=0 go build -o "$tmp/lead" ./cmd/lead || fail "go build failed"

# --- 1. lead triage --all --dry-run --json mutates nothing -------------------
: > "$GH_LOG"
out="$(cd "$repo" && "$tmp/lead" triage --all --dry-run --json 2>&1)" || fail "triage dry-run failed: $out"
if grep -Eq '^GH (issue edit|issue comment)' "$GH_LOG"; then fail "dry-run mutated gh: $(cat "$GH_LOG")"; fi
case "$out" in *'"risk": "risk:a"'*'"action": "would-ready"'*'"risk": "risk:b"'*'"action": "would-needs-review"'*) ;; *) fail "unexpected dry-run json: $out";; esac

# --- 2. lead triage --all applies transitions and freezes low-risk scenario ---
: > "$GH_LOG"
out="$(cd "$repo" && "$tmp/lead" triage --all 2>&1)" || fail "triage --all failed: $out"
grep -qxF 'GH issue edit 11 --add-label risk:a' "$GH_LOG" || fail "issue 11 missing risk:a add: $(cat "$GH_LOG")"
grep -qxF 'GH issue edit 11 --add-label ready' "$GH_LOG" || fail "issue 11 missing ready add: $(cat "$GH_LOG")"
grep -qxF 'GH issue edit 11 --remove-label needs-review' "$GH_LOG" || fail "issue 11 missing needs-review remove: $(cat "$GH_LOG")"
grep -qxF 'GH issue edit 11 --remove-label risk:b' "$GH_LOG" || fail "issue 11 missing risk:b remove: $(cat "$GH_LOG")"
[ -f "$tmp/state/scenarios/acme_widgets/11.md" ] || fail "issue 11 scenario was not frozen"
grep -qxF 'GH issue edit 12 --add-label risk:b' "$GH_LOG" || fail "issue 12 missing risk:b add: $(cat "$GH_LOG")"
gh_log_text="$(cat "$GH_LOG")"
case "$gh_log_text" in
  *"GH issue comment 12 --body "*"internal/auth/token.go"*) ;;
  *) fail "issue 12 missing reason comment: $gh_log_text" ;;
esac

# --- 3. lead say --auto-triage --dry-run prints triage verdicts ---------------
: > "$GH_LOG"
cat > "$AGENT_OUT" <<'EOF'
[{"title":"feat(util): helper","body":"## Mode\nimplement\n\n## Goal\nhelper\n\n## 受入条件\n- [ ] `go test ./...`\n\n## スコープ外\n- none\n\n## シナリオ\n1. `go test ./...`\n\n## Open questions\nnone"},
 {"title":"fix(auth): token","body":"## Mode\nimplement\n\n## Goal\nauth\n\n## Scope\ninternal/auth/token.go\n\n## 受入条件\n- [ ] `go test ./...`\n\n## スコープ外\n- none\n\n## シナリオ\n1. `go test ./...`\n\n## Open questions\nnone"}]
EOF
out="$(cd "$repo" && "$tmp/lead" say "mixed" --agent claude --auto-triage --dry-run 2>&1)" || fail "say --auto-triage --dry-run failed: $out"
if grep -Eq '^GH (issue create|issue edit|issue comment)' "$GH_LOG"; then fail "say dry-run mutated gh: $(cat "$GH_LOG")"; fi
case "$out" in *"risk:a -> auto-start (ready)"*"risk:b -> needs-review"*) ;; *) fail "unexpected say --auto-triage output: $out";; esac

echo "PASS: test_triage"
