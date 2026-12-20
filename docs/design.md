# アーキテクチャ & 設計判断

本ドキュメントは、`lead-cli`（`lead`）の設計思想、競合比較、画面構成、マルチエージェント選定理由、および今後の開発ロードマップをまとめたものです。

---

## 1. 背景と目的

- **課題**: コーディングエージェントを使った開発において、Issueの確認、ブランチ作成、プロンプトのコピペ、TDDの遵守、CIの監視とマージ作業を手動で行うとオーバーヘッドが大きい。また単一のエージェントに依存するとレート制限や障害、コスト増に直面する。
- **目的**: GitHub Issueをトリガーとして、Herdr等のマルチペイン機能と連携し、複数エージェントをローテーションさせながら TDD → PR作成 → CI通過 → マージまでを最小手数・高効率で回す。

---

## 2. 競合比較・作る意義

詳細な調査レポートは [`docs/rfc-24-competitor-analysis.md`](rfc-24-competitor-analysis.md) を参照。

| ツール / アプローチ | 特徴 | 課題・欠点 | `lead-cli` の強み |
| :--- | :--- | :--- | :--- |
| **`gh-dash` / `gh` ext** | TUI/CLIで一覧・操作 | Issue閲覧止まり。エージェントへのコンテキスト引渡しやTDD強制がない | **`fzf` プレビューから即座にブランチ作成＆エージェント起動。** |
| **Claude Code / Aider** | インライン対話型コーディング | 端末占有。Issue確認・TDD規約遵守・PR・CI待ち・マージが手動 | **左右ペインで人間が監視。Outer Loop（Issue〜マージ）を自動化。** |
| **Copilot Workspace** | Web UI完結で仕様→PR作成 | ローカル環境（テスト環境、独自スクリプト）との結合が弱くエージェント変更不可 | **ローカル環境で直接TDD実行。エージェント自由選択。** |
| **SWE-bench系自律フレームワーク** | Issue渡して放置でPR作成 | 完全自動化を狙いすぎて暴走しやすくトークン消費が激しい。監視しづらい | **マルチペインで人間の見守り・即時介入・事前レビューが手軽。** |

---

## 3. 設計方針とアーキテクチャ

### 3.1 AIネイティブ時代のIssue・コンテキスト管理
- **Issue粒度の再定義**: 人間時代の極小PRとは異なり、エージェントが自律走行しやすい「テスト込みで数ファイル・千行規模」を基本粒度と捉え、その受入条件をプロンプトとして動的注入する。
- **不変ルール**: [`AGENTS.md`](../AGENTS.md) にブランチ規約、TDD必須、PR・マージ完了定義のみを簡潔に定義。
- **動的コンテキスト注入**: `lead run <issue_no>` 実行時に `gh issue view` からタイトル・本文・受け入れ条件を動的に取得し、エージェントの起動時プロンプトにピンポイント注入（トークン消費の最小化）。

### 3.2 画面構成 & マルチペインUX（人間の役割とエージェントの役割）
- **左ペイン（人間の司令塔）**:
  - `lead` 実行、`git status` / `git diff` によるリアルタイムなコード改変監視、手動テスト検証、`bin/ci-wait` によるCI追従。
- **右ペイン（エージェント作業場）**:
  - `herdr pane split --direction right --ratio 0.5` で生成。エージェント起動コマンドとプロンプトが**入力待機状態**で展開され、人間が確認・編集して `[Enter]` で開始（Human-in-the-loop）。

#### 3.2.1 fzf のキーバインドと画面上ガイド表示 (`--expect` & `--header`)
Issue一覧から2段階の選択（Issue選定→エージェント選定）を挟まず、1アクションで直感的に起動できるようにする：
- **常時キーガイド表示**: `--header` および `--header-first` を使用し、検索窓の直下に各キーの割り当てを固定表示（暗記不要）。
- **キー別のアクション発火 (`--expect`)**:
  - `[Enter]`: デフォルトエージェント（`agy`）で通常TDD開発
  - `[Ctrl-C]`: `claude` を指定して起動（複雑なタスク向け）
  - `[Ctrl-X]`: `codex` を指定して起動（軽量・高速タスク向け）
  - `[Ctrl-W]`: `git worktree` による分離ディレクトリで起動
  - `[Ctrl-O]`: ブラウザで開く（`gh issue view --json url` + 自前 opener; issue #217）

### 3.3 堅牢な CI 待機 & マージ
- **`bin/ci-wait`**:
  - `xyzzy/tools/ci-wait.sh` の知見を導入。
  - PR作成直後のチェック未登録ラグ、force-push時のrun再生成、GitHub APIのコンフリクト非同期判定遅延を吸収。
  - 手動ポーリング連打によるAPI制限や待ちぼうけを防止。

### 3.4 連続ワーカープール・コンフリクト耐性・ライブ Watchdog（#336, #337, #340）
- **連続ワーカープール (`lead dispatch`)**:
  - `Dispatcher.Loop` は `active` マップとスロット解放通知により、並列実行中の 1 件が完了した瞬間に再ポーリングして後続の `ready` Issue や `blocked-by` 解除済み Issue を即時投入する（`Dispatcher.Once` は単発バッチ完了を待つ同期契約を維持）。
  - `workflow.Start` の `git fetch` / `git worktree add` 等の外部コマンド実行は `d.mu` ロック外で行い、重複起動防止の予約と完了後の `state.Store` 更新のみを同期する。
- **コンフリクト耐性**:
  - 新規ブランチは `origin/<base>` を fetch して分岐する。
  - `lead land` はリポジトリ単位のランドロック (`AcquireLandLock`) で直列化し、CI・レビュー前に自動リベースおよびリベース後の PR HeadSHA 検証を行う。マージコンフリクト時は専用のリトライ予算 (`DefaultMaxConflictAttempts = 2`) で専用のリベース解消プロンプトを投入する。
- **ライブ Watchdog & 構造化引継ぎ**:
  - `ExecLauncher` 実行中も定期的にログを監視し、無出力タイムアウト (`stall_timeout`)・壁時計上限 (`max_runtime`)・同一エラーパターンの反復（Thrashing、既定 5 回）を検知するとプロセスグループごと停止する。
  - 再試行や既存 PR 引き継ぎ時は、直近エラー・ログ末尾エラー要約・PR レビューコメント・`git diff --stat`・Issue コメントを構造化してプロンプトへ注入する。

### 3.5 決定的レビュー事前検査・Fail-Closed シナリオ・計測（#338, #339）
- **決定的 diff 検査 (`lead review`)**:
  - LLM レビュー前に統一 diff を決定的解析し、テスト改ざん兆候（スキップ追加・テスト削除）と変更範囲を抽出し、160 KiB 予算（`DefaultMaxDiffBytes`）で重要ファイル優先のトランケーションを行う。
  - レビュー出力は `### BLOCKERS` と `### ADVISORIES` に分離し、Blocker が 1 件以上あれば `VERDICT: needs-work` として扱う。
- **シナリオ汚染検知 (`lead scenario`)**:
  - シナリオ実行前後の worktree 状態を比較し、`.lead-scenario` 以外へのファイル変更・作成・削除があれば `ErrWorktreePolluted` として fail-closed で失敗させる。
- **Failure Taxonomy・統計・証跡サマリ**:
  - `runs.jsonl` に構造化された失敗理由（`ci_fail`, `review_needs_work`, `scenario_fail`, `scenario_error`, `merge_conflict`, `stall_timeout`, `thrashing_loop`, `rate_limit`, `auth_error`, `guardrail`, `verify_fail`, `agent_error`, `postmerge_revert`）と JSONL ログ解析によるトークン数・コスト・ツール呼び出し回数を記録する。
  - `lead stats` で `FirstPassRate` やエージェント別・失敗理由別の集計を算出し、`--suggest` で再発傾向に基づくハーネス改善提案を出力する。
  - Inbox の Inspector 先頭には `Evidence & Status` サマリ（レビュー判定・シナリオ結果・Blocker 数・失敗理由・ログ活動要約）を表示する。

### 3.6 安全性・信頼境界・PR 前検証・Failure Memory（#346〜#349）
- **`OutcomeError` 保護・認証エラーフォールバック・`lead doctor` 拡張（#346）**:
  - `dispatch` の起動前エラー（`failPreLaunch`）でも `w.Attempts` を加算し、`MaxAttempts` 到達時に `blocked` へ遷移させて無限エラー再試行ループを防止する。
  - クォータ/レート制限に加え、認証エラー（`401`・OAuth 期限切れ等）を `IsAuthError` / `IsFailoverError` で検知し、`agents.fallbacks` へ自動フォールバック（記録時は `auth_error`）する。
  - `lead doctor` は `inbox-config.json` の構文・設定エージェントの PATH 存在・`locks/` の孤立ロック・`landing/` の滞留ファイルを診断する。
- **リスク階層化マージゲート・シナリオ環境リトライ（#347）**:
  - `lead finish` は自動マージ前に高リスクパス（`DefaultHighRiskPaths` + `.lead.json` `high_risk_paths`）、テスト改ざん兆候（`TamperingSignals`）、Blast Radius 上限（既定 30 ファイル / 2000 行）を検査し、該当時は `--override-guardrail` を要求して人間確認へ格下げする。シナリオ未設定（`0/0`）でも `VERDICT: needs-work` かつ Blocker ありなら停止する。
  - `lead scenario` は `LEAD_SCENARIO_TIMEOUT` によるタイムアウト制御と、一時的な起動/タイムアウトエラーに対する 1 回の自動リトライ（`DefaultMaxInfraRetries = 1`）を備える。
- **役割別 Read-Only 実行 & JSONL 構造化出力（#348）**:
  - `lead say` / `lead review` は `agent.ReadOnlyArgv` により各 CLI の Read-Only / Plan モードで実行され、`HeadlessArgv` / `ReadOnlyArgv` の JSONL 出力から `logtail.ExtractAssistantText` で最終応答を抽出し、トークン数・コスト集計にも活用する。
- **`.lead.json` Base-Branch 信頼境界・PR 前ローカル検証・Failure Memory（#349）**:
  - `internal/repoconfig` は `.lead.json` を `origin/<base>`（リモート未設定時のみ `<base>` → `HEAD`）の git オブジェクトから読み込み、作業ツリーや未マージ PR ブランチの改変を遮断する。`.lead.json` 自体も `ProtectedPaths` で保護し、`parallel` は `EffectiveParallel(global, repo)` で上限制約、`agents` は既知エージェントのみ許可する。
  - `dispatch.evaluate` は `verify_cmd` 設定時に `lead land` 投入前に worktree 内で検証を実行し、失敗時は失敗ログ末尾（最大 1.5 KiB）を注入して最大 2 回（`DefaultMaxVerifyAttempts = 2`、2-round Inner Cap）修復リトライした後に `blocked` 化・`verify_fail` 記録する。
  - `dispatch.buildPromptForRun` は `runs.jsonl` がある場合、`ledger.TopPitfalls` で対象リポジトリの頻出失敗（2 回以上・最大 3 件）を抽出し、`## Known Repo Pitfalls` として初回プロンプトに軽量注入する。

---

## 4. マルチエージェント・ローテーション戦略

環境内の複数エージェントを状況に応じて使い分ける：
- **`agy` (Antigravity CLI)**: デフォルトの標準エージェント。
- **`claude` (Claude Code)**: 複雑なリファクタリングや高難度ロジックの実装。
- **`codex`**: 軽量なスクリプト作成やクイックフィックス。
- **`devin` / `gemini` / `opencode`**: タスクの性質や API クォータ/レート制限時の代替。`inbox-config.json` の `agents.spec` / `agents.impl` / `agents.review` で役割別に指定でき、`agents.fallbacks` を設定すると `lead dispatch` や `lead say` がレート制限/クォータエラーを検知した際に自動で次のエージェントへフォールバックする。

### 4.1 エージェント起動モード仕様 (`--agent-mode`, Issue #83)

| エージェント | 対話モード (`interactive`) | 自走/一括モード (`batch` / `dangerous`) | Read-Only モード (`ReadOnlyArgv`, `say` / `review`) | 権限・承認スキップ仕様 (実機確認済み) |
|---|---|---|---|---|
| `agy` | `agy -i "<prompt>"` | `agy --dangerously-skip-permissions --print-timeout 24h0m0s --output-format stream-json -p "<prompt>"` | `agy --mode plan --print-timeout 24h0m0s --output-format stream-json -p "<prompt>"` | `--dangerously-skip-permissions`: 全自動承認。`--mode plan`: Read-Only 計画モード。`-p` 直後にプロンプトを置く。 |
| `claude` | `claude "<prompt>"` | `claude -p --dangerously-skip-permissions --output-format stream-json --verbose "<prompt>"` | `claude -p --permission-mode plan --output-format stream-json --verbose "<prompt>"` | `--dangerously-skip-permissions`: 全自動承認。`--permission-mode plan`: Read-Only 計画モード。`--output-format stream-json` で JSONL 出力。 |
| `codex` | `codex "<prompt>"` | `codex exec --dangerously-bypass-approvals-and-sandbox --json "<prompt>"` | `codex exec --sandbox read-only --json "<prompt>"` | `exec`: 非対話実行。`--sandbox read-only`: 読み取り専用サンドボックス。`--json` で JSONL 出力。 |
| `gemini` | `gemini "<prompt>"` | `gemini -y -o stream-json -p "<prompt>"` | `gemini --approval-mode plan -o stream-json -p "<prompt>"` | `-y`: 全自動承認。`--approval-mode plan`: 読み取り専用モード。`-o stream-json` で JSONL 出力。 |
| `opencode` | `opencode --prompt "<prompt>"` | `opencode run --auto --format json "<prompt>"` | `opencode run --agent plan --auto --format json "<prompt>"` | `run --auto`: 非対話自動承認。`--agent plan`: 組み込み plan エージェント。`--format json` で JSONL 出力。 |
| `devin` | `devin -- "<prompt>"` | `devin --permission-mode dangerous -p "<prompt>"` | `devin --permission-mode normal -p "<prompt>"` | 対話モードは `--` でプロンプトを区切る。`--permission-mode dangerous`（実装）/ `normal`（読み取り中心の分析）。 |

---

## 5. 今後の改善方向

主要機能（`git worktree` 分離、連続ワーカープール、`agents.fallbacks` 自動フォールバック、独立レビュー、統計・失敗分類）は実装済み。引き続き、実行安定性・観察性・配布体験の改善を Issue 駆動で進める。

---

## 6. 提供形態・基本UXモデルの決定（RFC #16）

> **§6.2 と §3.2 の UX モデル（Human-in-the-loop プロンプト確認・左右マルチペイン）は [rfc-inbox-ux.md](rfc-inbox-ux.md) で置き換えられた。** 人間のゲートは Issue 承認のみ、エージェントはヘッドレス並列、人間の常設画面は受信箱。§6.1 の提供形態は有効。

本節は [`docs/rfc-16-product-ux.md`](rfc-16-product-ux.md) で正式に決定・承認された内容を要約する。

### 6.1 提供形態

- **スタンドアロン単体 CLI バイナリ `lead`**: Go 製の単一静的バイナリ。`fzf` などの外部依存を組み込み TUI で排除する。
- **`gh extension` は採用しない**（`lead` の責務は GitHub 操作ではなくオーケストレーションであり、配布・リリースサイクルを `gh` エコシステムに縛る理由がない。詳細は RFC 2.2 節）。
- **配布経路**: GitHub Releases、Homebrew、インストールスクリプト（#26 で詳細設計）。
- **Herdr 環境自動検出**（issue #225 で削除）: `HERDR_ENV=1` および `herdr` コマンドの有無を判定し、Herdr がある場合は左右マルチペインを生成、ない場合はインラインフォールバックする、という設計だった。ペイン戦略が未整理のため連携は全削除され、エージェントコマンドは常にインライン表示される。

### 6.2 基本UXモデル

- **1ストローク選定**: `go-fzf` 組み込み TUI で Issue 選択とエージェント決定を同時に行う。
- **Human-in-the-loop レビュー**: プロンプトを勝手に送信せず、入力欄に事前展開してユーザーが確認・発火する。
- **左右マルチペイン**: 左ペインで人間が `git diff` / テスト / CI 監視、右ペインでエージェントが作業する。

---

## 7. 自己外部操作機構（herdr 参考・Issue #46）

`lead` 自身を外部（別ペイン・別エージェント・スクリプト・リモート）から操作できる仕組みを持つ。モデルは herdr を参考にする。

### 7.1 herdr の参考点

- **永続 server + headless 実行**: セッション状態を保持する server を持ち、`server stop` / `reload-config` で制御する。
- **socket API**: `api schema`（API 定義の公開）/ `api snapshot`（実行時状態の取得）で外部から状態を覗ける。
- **CLI は薄いクライアント**: `pane` / `agent` / `tab` / `workspace` / `worktree` / `notification` / `session` の各サブコマンドは socket API 越しの操作である。
- **接続形態**: `--session`（名前付き永続セッション）、`--remote`（SSH 透過）、`--no-session`（単発実行の逃がし口）。

### 7.2 設計原則

1. **TUI と等価な非対話操作**: TUI でできる操作（Issue 一覧・選択、work ディスパッチ、状態確認、プロンプト投入、CI 待機状態の取得）は、非対話 CLI / API でも等価に実行できる。TUI 自体を API の一クライアントと位置づける。
2. **常駐を強制しない**: 単発実行モード（現行 CLI の使い方）を維持し、daemon 常駐は必要な場合のみ選択する。
3. **RFC-16 との関係**: RFC-16 §3 の UX モデル（1ストローク選定・Human-in-the-loop・左右マルチペイン）は維持し、本節はその操作面を外部に開く追加要件である。Human-in-the-loop を破る自動送信は行わない（プロンプト投入も確認待機を経る）。

### 7.3 構成案

- **`lead server`**: `workflows.json` の状態を保持する headless daemon（§5 の状態管理と結合）。
- **socket API**: `lead api schema`（定義公開）/ `lead api snapshot`（状態取得）。機械可読は `--json` で統一する。
- **操作プリミティブ案**: issue 一覧・選択、work ディスパッチ、状態取得、プロンプト投入、CI 待機状態、通知。
- **接続形態案**: 名前付きセッション、SSH 透過のリモート接続、単発実行モード。

### 7.4 セキュリティ方針

- socket はパーミッションで保護し、localhost からの接続に限定する。
- リモート認証基盤は自作せず SSH 透過に委譲する。

### 7.5 非目標

- daemon 常駐の強制、利用統計・テレメトリ収集。
- リモート認証基盤の自作。
