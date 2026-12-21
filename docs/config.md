# 設定リファレンス (issue #233)

`lead` の設定は状態ディレクトリ直下の `inbox-config.json` に置く。
既定は `~/.local/state/lead/inbox-config.json`（`$XDG_STATE_HOME` があれば
`$XDG_STATE_HOME/lead/`、`$LEAD_STATE_FILE` を指定した場合はそのファイルと同じ
ディレクトリ）。通常は inbox の Settings ビュー（`,` / `S`）が書き込むが、
手で編集してもよい。JSON が不正な場合はエラーになる（既定値への暗黙フォールバックはしない）。

```json
{
  "agent": "claude",
  "agents": {
    "spec": "codex",
    "impl": "devin",
    "review": "gemini",
    "fallbacks": ["codex", "gemini"]
  },
  "agent_mode": "batch",
  "issue_creation": "direct",
  "notify_disabled": false,
  "stall_timeout": "30m",
  "max_runtime": "3h"
}
```

## キー

| キー | 型 | 既定値 | 説明 |
|---|---|---|---|
| `agent` | string | `agy` | 使用するコーディングエージェント。`agy` / `claude` / `codex` / `devin` / `opencode` / `gemini`。空文字は `agy` と同じ |
| `agents.spec` | string | `agent` | 仕様 AI（`lead say`）のエージェント。未設定は `agent` |
| `agents.impl` | string | `agent` | 実装 AI（dispatch）のエージェント。未設定は `agent` |
| `agents.review` | string | `agents.impl` → `agent` | 独立レビュー（`lead review`）のエージェント。未設定は `agents.impl`、それも未設定なら `agent`（issue #246） |
| `agents.fallbacks` | string[] | なし | クォータ/レート制限および認証エラー（401 / OAuth 期限切れ等）時に自動で順に試すフォールバックエージェント一覧（`lead dispatch` / `lead say` 共用） |
| `agent_mode` | string | `batch` | inbox / `lead dispatch` のエージェント実行モード。`interactive` / `batch` / `dangerous`。`lead run` は `--agent-mode`（既定 `interactive`）を使う |
| `issue_creation` | string | `direct` | `s` キーの起票方法。`direct`（そのまま起票）/ `ai`（仕様エージェント経由） |
| `notify_disabled` | bool | `false` | `true` でデスクトップ通知を止める |
| `auto_start_low_risk` | bool | `false` | `true` で `lead say` のドラフトに対しリスク自動評価を有効化する（`risk:a` → `ready` + シナリオ凍結、`risk:b` → `needs-review` + 理由コメント）。リポジトリ設定では `false` からの昇格不可 |
| `stall_timeout` | duration string | `30m` | ヘッドレスエージェントのログがこの時間止まったらプロセスグループごと kill する（実行中ライブ Watchdog 含む）。`0` 以下で無効 |
| `max_runtime` | duration string | `3h`（dispatch / inbox）、無制限（`lead say`） | ヘッドレス実行の壁時計上限。`0` 以下で無効 |

`stall_timeout` / `max_runtime` は Go の duration 文字列（`30m`, `3h`, `-1s` など）。
不正な文字列はエラーになる。`stall_timeout` は inbox・`lead dispatch`・`lead say` の
すべてに効き、実行中のライブ Watchdog は無出力・最大時間に加えて同一エラーパターンの
反復（Thrashing、既定 5 回）も検知して停止する。`max_runtime` は dispatch / inbox が
既定 3h、`lead say` は未設定なら無制限（agy の `--print-timeout` には watchdog より
先に発火しない 24h をバックストップとして渡す）。

## リポジトリ設定（`.lead.json` と Base-Branch 信頼境界）

対象リポジトリのルートに `.lead.json` を置くと、リポジトリ固有の検証コマンドや
保護パス・Blast Radius・役割別エージェントを宣言できる（issue #349）。

```json
{
  "verify_cmd": "./test/run-tests.sh",
  "parallel": 2,
  "protected_paths": ["deploy/", "Makefile"],
  "high_risk_paths": ["payments/*"],
  "max_diff_files": 20,
  "max_diff_lines": 1200,
  "scenario_timeout": "15m",
  "agents": {
    "spec": "codex",
    "impl": "claude",
    "review": "gemini"
  }
}
```

### Base-Branch 信頼境界

- `.lead.json` は **必ずベースブランチの git オブジェクト（`git show origin/<base>:.lead.json`、リモート未設定時のみ `<base>:.lead.json` → `HEAD:.lead.json`）** から読み込む。未マージの作業ツリーや PR ブランチ上の改変 `.lead.json` は一切参照しない。
- `.lead.json` 自体は `finish.ProtectedPaths` に含まれており、`--override-guardrail` なしでは自動マージされない。
- `protected_paths` と `high_risk_paths` は既存デフォルトへ追記のみ行い、デフォルト保護の削除はできない。
- `parallel` はグローバル指定（`--parallel`）との `min(global, repo)` で上限制約され、リポジトリ設定でグローバル上限を超えることはできない。
- `agents` のキーは `spec` / `impl` / `review`、値は既知エージェント（`agy` / `claude` / `codex` / `devin` / `opencode` / `gemini`）のみ許可し、未知値は検証エラーで拒否する。

| キー | 型 | 既定値 | 説明 |
|---|---|---|---|
| `verify_cmd` | string | なし | `lead dispatch` で実装エージェント終了後・`lead land` 前に worktree 内で実行する決定論的ローカル検証コマンド（失敗時は末尾ログを注入して最大 2 回まで修復リトライ） |
| `parallel` | int | グローバル設定 | 並列数のリポジトリ上限。グローバル値と両方正のときは `min(global, repo)` に制約 |
| `protected_paths` | string[] | なし | 既定の保護パスへ追記するパターン（`--override-guardrail` 必須化） |
| `high_risk_paths` | string[] | なし | 既定の高リスクパスへ追記するパターン（自動マージを人間確認へ格下げ） |
| `max_diff_files` | int | `30` | 自動マージを許可する変更ファイル数上限 |
| `max_diff_lines` | int | `2000` | 自動マージを許可する変更行数（追加+削除）上限 |
| `scenario_timeout` | duration string | `10m` | 生成シナリオテスト 1 回の実行上限時間（正の Go duration） |
| `auto_start_low_risk` | bool | グローバル設定 | 低リスク自動着手のオプトアウト用（単方向信頼境界: グローバル `false` を `true` に昇格させない） |
| `agents` | map[string]string | なし | 役割別エージェント（`spec` / `impl` / `review`）。既知エージェントのみ許可 |

## エージェント選択の優先順位

- `lead say`: `--agent` → `$LEAD_SPEC_AGENT` → `.lead.json` `agents.spec` → `inbox-config.json` `agents.spec` → `agent` → `agy`（クォータ/認証エラー時は `agents.fallbacks` へ順次フォールバック）
- `lead review`: `--agent` → `.lead.json` `agents.review` → `inbox-config.json` `agents.review` → `agents.impl` → `.lead.json` `agents.impl` → `agent` → `agy`
- `lead run` / `lead dispatch` / 番号なし `run` のピッカー: `--agent` → `.lead.json` `agents.impl` → `inbox-config.json` `agents.impl` → `agent` → `agy`（`lead dispatch` はクォータ/認証エラー時に `agents.fallbacks` へ順次フォールバック）
- `lead resume`: `--agent` → 状態ファイルに記録された前回のエージェント → `agent` → `agy`

## 環境変数

| 変数 | 既定値 | 説明 |
|---|---|---|
| `LEAD_STATE_FILE` | `$XDG_STATE_HOME/lead/workflows.json` または `~/.local/state/lead/workflows.json` | 状態ファイルのパス。`inbox-config.json` は同じディレクトリに置かれる |
| `LEAD_SPEC_AGENT` | なし | `lead say` の仕様エージェント。`--agent` の次、`agent` より優先 |
| `LEAD_SPEC_PROGRESS_INTERVAL` | `10s` | `lead say` の進捗行の更新間隔。負値で無効 |
| `LEAD_SCENARIO_TIMEOUT` | `10m` | `lead scenario` / `lead review` の生成シナリオ実行タイムアウト（`.lead.json` の `scenario_timeout` 未設定時に適用） |
| `LEAD_NOTIFY` | なし | `0` / `false` / `off` / `no` で通知を無効化（`notify_disabled` と同じ） |
| `LEAD_THEME` | `terminal` | inbox の配色。`terminal` / `dark` / `light`。`NO_COLOR` / `TERM=dumb` が優先 |
| `LEAD_ISSUE_LIMIT` | `300` | `gh issue list` 1 回あたりの取得件数 |

## `lead finish` のマージ判定（承認なし）

`lead finish <n> --merge` は次のすべてが通るときだけマージする（issues #278, #347, #349）。

1. CI が pass（`skipping` / `fail` / `cancel` は不合格。`neutral` は待機し、
   タイムアウトする）。
2. `lead review <pr>` が記録した生成シナリオがすべて pass（`SCENARIOS: n/n`）。
   シナリオ未設定ならこの層は飛ばす。シナリオファイルがあるのにレビュー結果が
   無い場合はマージせず停止する。`lead ready` は Issue 本文の `## シナリオ` を
   実装前に凍結する。本文に `## シナリオ` があるのに保存済みシナリオが無い場合も
   停止する。シナリオ実行で `.lead-scenario` 外の worktree が汚染された場合は
   fail-closed で停止し、起動/タイムアウト等の一時的環境エラーは最大 1 回
   自動リトライする（`DefaultMaxInfraRetries = 1`）。`lead review` は事前に
   決定的 diff 検査（テスト改ざん兆候・変更範囲・160 KiB 予算）を実行し、
   `### BLOCKERS` と `### ADVISORIES` を分離して出力する（Blocker が 1 件以上あれば
   `VERDICT: needs-work` となり、シナリオ `0/0` でも自動マージを停止する）。
3. 保護パスとリスク階層化ゲートを通過する:
   - PR が規約・設定ファイル（`AGENTS.md`, `.lead.json`, `.github/`, `.claude/` 等および
     `.lead.json` の `protected_paths`）を含まない。
   - 高リスクパス（`*auth*`, `*migration*`, `*secret*`, `*.tf`, `Dockerfile*`,
     `.goreleaser*` および `.lead.json` の `high_risk_paths`）、テスト改ざん兆候、
     Blast Radius 上限超過（既定 30 ファイル / 2000 行、`.lead.json` で設定可）に
     該当しない（該当時は自動マージを人間確認へ格下げ）。

承認ステップと `risk:*` ラベルによるゲートは無い。`review:pass` は助言で、
単独ではマージを決めない。シナリオ・規約パスでマージを止めたときは exit 0 で
理由を標準出力と Issue のコメントに残す。CI 不合格は exit 1 で、pause としては
投稿しない。

`--override-guardrail` だけが人間専用フラグで、規約ファイル保護を解除する
唯一の手段。エージェントは付けてはならない。

`risk:a` / `risk:b` は `lead new` / `lead ready` と inbox が使う Issue メタデータ
として残るが、マージ判定には影響しない（issue #278）。

シナリオを実行したいときに `lead review <pr>` を回す。`lead dispatch` は
連続ワーカープールで空きスロットを即時補充しつつ、エージェントが PR で止まった後に
`lead land`（専用ランドロックによる直列化、CI/レビュー前の自動リベースと
リベース後 HeadSHA 検証、review→finish）を実行する。

## 関連

- 設定画面と inbox の仕様: [rfc-inbox-ux.md](rfc-inbox-ux.md)
- エージェント別プロンプトとタイムアウトの詳細: [prompts.md](prompts.md)
