# lead

`lead` is an Issue-driven coding orchestrator: an approved GitHub Issue becomes a branch, a TDD implementation, a PR, CI wait, and a squash merge.

Without a subcommand, `lead` opens the inbox (docs/rfc-inbox-ux.md §5). The inbox is the human gate: you approve an issue to start a headless coding agent.

## Inbox

`lead` needs an interactive terminal. Run `--help` or a subcommand when not in a TTY.

The UX v2 cockpit layout uses 4 fixed chrome rows (header, column header, event ticker / wrapped 3-line CJK-safe input, context-sensitive footer), theme tokens across every mode (Dark/Light/`NO_COLOR`/plain), and responsive breakpoints:

- `<60×18`: too-small guard with recommended sizes
- `60×24`: 1-pane narrow degraded layout (tmux split safe)
- `80×24`: standard single-pane list (empty sections compressed)
- `120×40`: 2-pane **55:45** split with tabbed inspector (`1:Overview`, `2:Diff`, `3:Log` with live `FOLLOW`)
- `160×+` (`200×60`): ultra-wide 52:48 split with readable body/title clamps

Sections (ordered by operator actionability):

- **Blocked** (`blocked`): stopped/failed agents and guardrail pauses; `a` opens a Tier 3 confirm modal showing protected files
- **Needs review** (`needs-review`): issues waiting for human approval
- **Running** (`running`): currently running agents
- **Ready** (`ready`): queued issues awaiting dispatch (deferred items show `blocked by #N`)
- **Merged** (`merged`, collapsible): recently merged issues; confirm individually with `c` (5s `:undo`) or in bulk with `C` (Tier 2 confirm + 5s `:undo`)
- **Backlog** (`backlog`, collapsible): unlabelled open issues

Selecting an issue shows a purified `Overview` decision card in the right pane, with `PR Diff` and `Agent Live Output` separated into `2:Diff` and `3:Log` tabs (`L` opens the full-screen Event Log overlay with `FOLLOW` auto-tail). Confirmation modals protect moderate (**Tier 2**: `x`, `d`, `m`→`dangerous`, `C`, quitting with pending ops) and severe (**Tier 3**: `a` guardrail override) actions, defaulting to `N`.

### Keys

| Key | Action |
|---|---|
| `a` | approve `needs-review` / `backlog` → `ready`, or override `blocked` (Tier 3 confirm if guardrail-stopped) |
| `e` | edit body with `$EDITOR`, then approve |
| `x` | reject and close the issue (reason + Tier 2 `[y/N]` confirm) |
| `t` | add a comment; spec or impl agent will re-run |
| `p` | peek at the agent log with `$PAGER` |
| `c` | mark selected `Merged` issue as read (5s Undo toast via `:undo`) |
| `C` | mark all visible unread `Merged` issues as read (Tier 2 `[y/N]` confirm, 5s `:undo`) |
| `n` | report real-machine NG and spawn a follow-up issue |
| `d` | stop running agent (`lead stop`, Tier 2 `[y/N]` confirm) |
| `r` | open `AGENTS.md` in `$EDITOR` |
| `s` | create a new `needs-review` issue (direct, or `!one-liner` for AI spec; wraps up to 3 lines) |
| `/` | live filter issues by `#`, title, section, agent, or PR |
| `:` / `Ctrl+P` | open command palette (fuzzy search, includes `:undo` when available) |
| `L` | open full-screen Event Log history overlay (`FOLLOW` / `f` / `G` to resume) |
| `,` / `S` | open Settings view (configure Issue creation default, agent, mode) |
| `o` | open the selected issue in a browser |
| `m` | cycle agent dispatch mode (`batch` / `dangerous` [Tier 2 confirm] / `interactive`) |
| `g` | cycle active agent (`agy` / `claude` / `codex` / `devin` / `opencode` / `gemini`) |
| `Tab` | toggle focus between list and inspector pane (keys isolated in inspector focus) |
| `1`/`2`/`3` or `[`/`]` | switch inspector tab (`1:Overview`, `2:Diff`, `3:Log`) |
| `<`/`>` or `-`/`+` / `=` | resize split panes (`=` resets to default 55:45) |
| `J`/`K` | scroll preview pane down/up |
| `f` / `G` | resume `FOLLOW` auto-tail in `3:Log` / `L` Event Log overlay |
| `Enter` | open full-screen issue detail view (or toggle section on a header) |
| `z` | toggle all sections expand/collapse |
| `R` | refresh and clear conflict/error state |
| `?` | open scrollable help generated from `actionRegistry` |
| `Esc` | step back (close modal/detail/filter/inspector focus; never quits root) |
| `q` | close overlay/focus, or quit root (Tier 2 confirm if pending ops) |
| `Ctrl+C` | quit immediately |

## Subcommands

| Command | Purpose |
|---|---|
| `lead run [n]` | start an issue with an interactive agent (`--mode implement/review`, interactive picker without `n`) |
| `lead bootstrap [goal]` | initialize an uninitialized directory 0→1 through an interactive coding agent |
| `lead resume <issue\|branch\|pr>` | reconnect to existing work without creating a new branch or PR |
| `lead lgtm <n>` | add `lgtm` label and post LGTM comment |
| `lead unlgtm <n>` | remove `lgtm` label |
| `lead dispatch` | hand `ready` issues to headless agents via a continuous worker pool (immediate slot refill, live watchdog/thrashing detection, structured retry handoff, quota failover) |
| `lead status` | show active workflows and in-flight landings (CI / review / finish) |
| `lead stats` | aggregate recorded runs (`FirstPassRate`, per-agent/failure-reason breakdown, `--suggest`) |
| `lead say <one-liner>` | create `needs-review` issues from a one-liner (`--settled` files validated issues as `ready`; `--auto-triage` auto-starts low-risk `risk:a` drafts as `ready` and holds `risk:b` drafts in `needs-review`) |
| `lead new` | create an issue from a validated template (`--ready` enqueues it directly) |
| `lead ready <n>` | validate an existing issue body and move it to `ready` |
| `lead grill <n>` | settle an issue body in `$EDITOR`, then validate and move it to `ready` |
| `lead triage [n...]` | run fail-closed risk assessment (`--all`, `--dry-run`, `--json`): promote `risk:a` to `ready` with frozen scenario; hold `risk:b` in `needs-review` with reason comment |
| `lead finish <n>` | wait CI, squash-merge the PR, and close the issue |
| `lead postmerge <n>` | re-run the post-merge smoke; revert main and file an incident when it fails |
| `lead review <pr>` | run an independent headless review with deterministic diff pre-checks (`BLOCKERS` / `ADVISORIES`); label `review:pass` / `review:needs-work` |
| `lead land <n>` | serialize via land lock, auto-rebase, review then finish a dispatched PR (`--pr` overrides) |
| `lead scenario` | store issue scenarios outside the worktree; generate and run throwaway tests (`add` / `list` / `run`) |
| `lead clean <n>` | remove the workflow worktree and state |
| `lead peek <n>` | open the running agent log with `$PAGER` |
| `lead stop <n>` | stop a running agent (kill, clean up, record interruption) |
| `lead server` | run the headless socket API daemon |
| `lead api <schema\|snapshot\|call>` | query the socket API |
| `lead enable` | enable this repository (`AGENTS.md` management block, lead-flow skill to `.agents/skills` + detected agents' skills dirs, generated-path ignores in `.git/info/exclude`) |
| `lead disable` | disable this repository (remove lead-flow skill from all known skills dirs and the managed ignore block) |
| `lead setup` | set up your user environment (shell completions, keybinding) |
| `lead completion <shell>` | print a completion script (bash, zsh, fish, powershell) |
| `lead doctor` | diagnose `gh`, agents, branch protection, `inbox-config.json`, locks, and stale landings |
| `lead update` | replace this binary with the latest release (direct installs only) |
| `lead version` | show version |

## Creating issues

`lead new` opens `$EDITOR` with a template and validates the body before
creating anything. `lead ready <n>` applies the same validation to an existing
issue and then swaps `needs-review` for `ready`. `lead grill <n>` opens an
unsettled issue's body in `$EDITOR`, saves the edit, and then readies it the
same way; `lead say --settled` validates its drafts before creating them and
files them as `ready` with a frozen scenario (plain `lead say` still files
`needs-review`).

A body passes when it has all of:

- a `## 受入条件` section with at least one `- [ ]` item
- at least one executable acceptance condition in that section: a
  backtick-quoted command (`` `./test/run-tests.sh` ``) or a test path
  (`test/`, `*_test.go`, `*.spec.*`, …)
- a `## スコープ外` section
- a `## シナリオ` (`## Scenarios`) section with at least one step that contains
  a backtick-quoted command or a test path (the executable check is the same
  as the acceptance condition)
- a risk label: `risk:a` or `risk:b` (`lead new --risk`, default `b`; for
  `lead ready` the label must already be on the issue)

On failure the command creates or relabels nothing, lists every missing item,
and exits 1.

```sh
lead new                       # $EDITOR; labels risk:b + needs-review
lead new --risk a --ready      # labels risk:a + ready (skips needs-review)
lead new --body-file body.md   # non-interactive; title from the first heading
lead ready 254                 # validate #254 and move it to ready
lead grill 254                 # edit #254's body, then validate and ready it
lead say --settled "..."       # validated drafts land as ready with a scenario
```

Without `--body-file`, `lead new` needs an interactive terminal; non-TTY runs
fail with a hint (the same rule as the inbox).

## Install and setup

```sh
# from a clone
bin/install-local
# or from a release
curl -fsSL https://raw.githubusercontent.com/kuwa72/lead-cli/main/install.sh | sh
lead setup --write          # user environment ($HOME only)
lead enable                 # this repository (skill + AGENTS.md block)
```

`lead setup --write` sets up your user environment (shell completion and a keybinding, `$HOME` only); `lead enable` enables this repository (the `AGENTS.md` rule block and the lead-flow skill, written to `.agents/skills/lead-flow` plus the skills directory of each agent detected on `PATH` or configured in `inbox-config.json`).

### Generated files and `git status`

`lead enable` offers to add the paths it generates to the repository's local git exclude file (`.git/info/exclude`, resolved with `git rev-parse --git-path info/exclude`):

```
.worktrees/
.agents/skills/lead-flow/
.claude/skills/lead-flow/
...
```

This keeps `git status` clean after enabling: `.worktrees/` (used by `lead run --worktree` and `lead dispatch`) and the lead-flow skill copies no longer appear as untracked. The prompt defaults to yes and `--yes` applies it without asking. Decline if the project wants to commit its skills; the command prints the entries and a hint so the choice is explicit. `lead disable` removes the managed block and leaves foreign exclude entries untouched.

## Configuration

User-global settings are stored in `inbox-config.json` next to the state file
(`~/.local/state/lead/inbox-config.json` by default; `$XDG_STATE_HOME` and
`$LEAD_STATE_FILE` move it). The file is normally written by the inbox
Settings view (`,` / `S`), but can be edited by hand.

Repository-level settings can also be placed in `.lead.json` at the repository
root (`verify_cmd`, `parallel`, `protected_paths`, `high_risk_paths`,
`max_diff_files`, `max_diff_lines`, `scenario_timeout`, `auto_start_low_risk`,
`agents`). To prevent unmerged PRs from weakening guardrails or injecting
commands, `.lead.json` is read strictly from the base branch git object
(`origin/<base>`), never from the PR branch or working tree, and `.lead.json`
itself is a protected file.

Keys, types, defaults, and the environment variables that override them are
documented in [docs/config.md](docs/config.md).

## Merge gate (computed, no approval)

`lead finish <n> --merge` merges when four checks pass (issues #278, #347, #349):

1. CI is green — `skipping`, `fail`, and `cancel` are failures; `neutral`
   keeps waiting and times out. `./test/run-tests.sh` must pass.
2. The generated scenarios recorded by `lead review <pr>` are all passing
   (`SCENARIOS: n/n`). No scenario configured skips this layer. If a
   scenario file exists but no review result was recorded, finish pauses
   instead of merging. `lead ready` freezes the issue body's `## シナリオ`
   before implementation; a body that declares one but has no stored
   scenario also pauses. Scenario runs support `LEAD_SCENARIO_TIMEOUT`
   (default 10m), retry transient startup/timeout errors once
   (`DefaultMaxInfraRetries = 1`), and fail closed if they pollute the
   worktree outside `.lead-scenario`.
3. `lead review <pr>` runs read-only (`ReadOnlyArgv`) with JSONL structured
   output extraction and deterministic diff pre-checks (test-tampering
   signals, change scope, 160 KiB priority-preserving diff budget), separating
   `BLOCKERS` from `ADVISORIES`. Any non-empty `### BLOCKERS` forces
   `VERDICT: needs-work` and pauses auto-merge even when scenarios are `0/0`.
4. Protected files and risk-tiered gates pass:
   - Protected convention files (`AGENTS.md`, `.lead.json`, `.github/`,
     `.claude/`, plus `.lead.json` `protected_paths`) never auto-merge.
   - High-risk paths (`*auth*`, `*migration*`, `*secret*`, `*.tf`,
     `Dockerfile*`, `.goreleaser*`, plus `.lead.json` `high_risk_paths`),
     test-tampering signals, and blast-radius limits (default 30 files /
     2000 lines, overridable via `.lead.json`) downgrade auto-merge to a human
     pause.

There is no approval step and no `risk:*` label gate any more; `review:pass`
is advisory (it decides nothing on its own). When a scenario, risk-tiered
gate, or protected path stops an attempted merge (`--merge` or the auto path),
`lead finish` exits 0, prints the reason, and comments it on the issue. A
failing CI check is an error (exit 1) and is not posted as a pause.

`lead dispatch` branches new worktrees from `origin/<base>`, injects recurring
repository pitfalls (`## Known Repo Pitfalls`, extracted from `runs.jsonl` via
`ledger.TopPitfalls`) into initial prompts, refills freed slots continuously
without waiting for slower sibling workers, stops the implementation agent at
the PR, runs `.lead.json`'s `verify_cmd` inside the worktree with up to 2
repair rounds (`DefaultMaxVerifyAttempts = 2`, recording `verify_fail`) before
landing, and runs `lead land <issue> --pr <pr>` under a repository land lock:
auto-rebasing against `origin/<base>` when needed, re-checking the post-rebase
head SHA, reviewing first, and finishing only when the review passed. Merge
conflicts use a dedicated conflict-resolution retry budget
(`DefaultMaxConflictAttempts = 2`), pre-launch `OutcomeError` failures count
against `MaxAttempts`, and quota/auth errors fail over across
`agents.fallbacks`. The implementer never judges or merges its own work
(issue #298).

`--override-guardrail` is the only human-only flag: it is the one way past the
protected-file guardrail. An unattended agent must never pass it.

`risk:a` / `risk:b` remain issue metadata used by `lead new`/`lead ready` and
the inbox; they no longer affect the merge decision (issue #278).

Run `lead review <pr>` when you want the generated scenario tests to run;
`lead dispatch` calls `lead land` after the agent stops at the PR (review
then finish), so the implementer never runs that step itself.

## Conventions

- `AGENTS.md` is the single entry point for project conventions.
- Work follows the issue-driven TDD, branch-per-PR, CI-wait, squash-merge flow in `AGENTS.md`.
- The full inbox UX v2 spec is in [docs/rfc-inbox-ux-v2.md](docs/rfc-inbox-ux-v2.md) (previous v1 spec: `docs/rfc-inbox-ux.md`).
- Self-hosting and dogfooding workflow is documented in `docs/selfhost.md`.
