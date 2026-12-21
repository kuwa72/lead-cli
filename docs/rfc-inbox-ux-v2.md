# `lead-cli` Inbox TUI v2 — UX 再設計仕様書

- **対象**: `lead-cli` (`internal/inbox/`)
- **技術スタック**: Go 1.24 / `github.com/charmbracelet/bubbletea v0.24.2` / `github.com/charmbracelet/lipgloss v0.7.1` / `github.com/mattn/go-runewidth v0.0.15` / `github.com/muesli/termenv v0.15.2` (Charm v1 系)
- **準拠・適用スキル**: `gfargo/tui-design-skill@tui-design` / `existential-birds/beagle@bubbletea-code-review` / `wondelai/skills@ux-heuristics` / `ui-craft` / `ui-craft-dense-dashboard` / `desktop-app-design`
- **ステータス**: Implemented (Phase 1–5 completed)
- **後方互換ポリシー**: WIP のため UI/キーの非互換簡素化を許容。既存のファイルデータ読み取り互換（`workflows.json`, `cache/*.json`, `seen.json`, `inbox-config.json`）のみ維持する。

---

## 0. 全体ビジュアル概要（Operator Cockpit Architecture & Before / After）

> _（図版: lead-cli Inbox TUI v2 — UX Cockpit Architecture — ローカルレビュー用モック画像は本 RFC から省略）_

> _（図版: Before vs After 120x40 Comparison — ローカルレビュー用モック画像は本 RFC から省略）_

---

## 1. エグゼクティブサマリー & Before / After 定量スコアカード

`lead-cli` Inbox TUI は「人間が判断すべき GitHub Issue キュー（承認・差し戻し・ブロック解除・実行監視・マージ確認）」を 60 秒以内に片付けるための**操作台（Decision Cockpit）**である。現行 v1（`internal/inbox/`）の実描画監査により、80×24 標準端末での縦横オーバーフロー（実測 `82×25`）、クローム過多（62.5%）、Overview の情報重複（`Blocked reason` 3重表示＋Diff 混在）、破壊的操作の無確認実行、テーマバイパス、毎フレーム 3〜4 回の重複再計算が判明した。

本設計（v2）は、**情報密度を落とさずノイズと操作事故だけを削ぎ落とす**ことを原則とし、以下を達成する。

- **80×24 での溢れ 0 行・0 列・クローム 4/24 行（16.7%）**: 常設 7 行 Log ペインを折りたたみ（1 行ティッカー + `L` オーバーレイ）、`Loaded:` 二重表示を統合し、`needsEnable` 行を高さ予算へ正確に算入する。
- **120×40 での日本語タイトル可読幅の倍増（21 セル → 38〜46 セル）**: 分割比を 50:50 から **55:45** へ変更し、通常行の補助列を圧縮・段階非表示化する。
- **Overview の純化と重複解消**: 意思決定に必要な要約だけを Hero/Support 層に集約し、`PR Diff` / `Agent Live Output` を専用タブへ分離、`Blocked reason` の 3 重重複を 1 箇所へ統合する。
- **誤爆ゼロのフォーカス隔離と 3 段階確認**: `inspectorFocus` 中に `q` / `a` / `x` / `d` が一覧へ突き抜ける欠陥を根絶し、ガードレール解除・稼働中停止・`dangerous` 切替に明確な確認モーダル（デフォルト `N`）を設ける。
- **描画コストの抜本削減**: `View()` 1 フレームあたり 3〜4 回走る `previewContent` + `wrapCells` を、世代キー（Issue 番号・タブ・幅・データ版）付きの描画キャッシュへ置き換える。

### 1.1 Krug Trunk Test / Nielsen 10 ヒューリスティック採点表（10 点満点モデル）

| # | 評価項目 | v1 現状 (Before) | v2 目標 (After) | 差分 | v1 の具体的減点根拠（実測） | v2 の改善策 |
| --- | --- | :---: | :---: | :---: | --- | --- |
| T1 | **Krug Trunk Test**（現在地・主対象・操作・抜け道・絞り込みを 3 秒で言えるか） | 4.5 / 10 | 9.0 / 10 | +4.5 | `Loaded:` 二重表示、常設 Log が視線を奪う、検索 `/`・フィルタ不在、`inspectorFocus` 中の `q` 即終了 | 1 行ヘッダ＋件数ピル、クローム 4 行、文脈連動フッター、`Esc` 5 段 Quit Ladder、`/` ライブ絞り込み |
| H1 | システム状態の可視性 | 6.0 / 10 | 9.0 / 10 | +3.0 | `Loaded:` 二重表示、`pendingOps` の行内反映が弱い、Stale/Offline 識別がステータス文字列依存 | ヘッダ右端に同期状態バッジ（`live` / `syncing` / `stale`）、行内スピナー＋トースト |
| H2 | 実世界との一致 | 6.5 / 10 | 9.0 / 10 | +2.5 | `Overview` に Diff・生ログが混在し `Blocked reason` が 3 重重複、`m` で即 `dangerous` 切替 | `Overview` を意思決定カード化、用語統一（`承認`/`差し戻し`/`停止`/`ガードレール解除`） |
| H3 | ユーザー制御と自由 | 4.0 / 10 | 9.0 / 10 | +5.0 | `inspectorFocus` 中に `q` が即終了、`modeHelp` がスクロール不可、`modeLog` のホイール逆転、Undo なし | 厳格 Quit Ladder、`inspectorFocus` キー隔離、スクロール可能 `?` ヘルプ、ホイール整合、`c` 既読 Undo トースト |
| H4 | 一貫性と標準 | 4.5 / 10 | 9.0 / 10 | +4.5 | `viewSettings` の hex 直書き、`viewDetail` の diff 色消失、`viewHelp` の記載乖離（`x`/`n`/`Tab`/`[s]`） | 全モード `Theme` 経由化、`viewDetail` の行単位ハイライト維持、ヘルプをキー定義表から自動生成 |
| H5 | エラー防止 | 3.0 / 10 | 9.0 / 10 | +6.0 | `blocked` の `a`（ガードレール解除含む）・`running` の `d`（即停止）・`m`（`dangerous` 切替）が無確認＆フッター非表示 | 3 段階確認ティア導入、影響範囲・保護対象ファイル明示、危険モードは色＋確認で二段防護 |
| H6 | 記憶より認識 | 5.0 / 10 | 9.0 / 10 | +4.0 | フッターに `d`/`a`（blocked 時）等が出ない、コマンドパレット `:` 不在、`viewHelp` が 41 行×112 列で切れやすい | 文脈連動フッター（3〜5 個＋`?` 常駐）、`:` コマンドパレット（あいまい検索・キー併記） |
| H7 | 柔軟性と効率 | 4.5 / 10 | 9.0 / 10 | +4.5 | 検索 `/`・フィルタ・一括既読が未実装、60 列 tmux 分割で非対応（`minWidth=80`） | `/` ライブ絞り込み、`:` パレット、`C` 一括既読（確認付き）、60×24 1 ペイン縮退対応 |
| H8 | 美的・最小限のデザイン | 3.5 / 10 | 9.0 / 10 | +5.5 | 80×24 で **15/24 行（62.5%）がクローム**、120×40 で日本語タイトル 21 セル、背景塗り漏れ | 80×24 でクローム **4/24 行（16.7%）**、55:45 分割＋補助列圧縮、`bg` 塗り漏れゼロ |
| H9 | エラー認識・診断・復旧 | 5.5 / 10 | 9.0 / 10 | +3.5 | `previewErr` が 1 行のみ、`Blocked reason` 3 重重複で要点が埋もれる | 9 状態 State Lattice で原因＋次操作キーを 1 ブロック表示（例: `[R] 再試行` / `[p] ログ` / `[t] 返信`） |
| H10 | ヘルプとドキュメント | 4.0 / 10 | 9.0 / 10 | +5.0 | `viewHelp` が 41 行×112 列でスクロール不可、実装キーと不一致 | Single Source of Truth（キー定義マップ）からスクロール可能ヘルプ・パレット・フッターを生成 |
| **総合** | **Nielsen 10 平均** | **4.65 / 10** | **9.00 / 10** | **+4.35** | 誤爆リスク・溢れ・情報重複が支配的 | 操作台として一貫した安全性・密度・応答性を達成 |

### 1.2 Clutter Audit 5 指標（定量 Before → After）

| 指標 | v1 現状 (実測) | v2 目標値 | 計測条件・算出式 |
| --- | --- | --- | --- |
| **1. Chrome 比率（@80×24）** | **15 / 24 行 = 62.5%**（`needsEnable` 1 行漏れで実測 `82×25` 溢れ） | **4 / 24 行 = 16.7%**（Header 1 + ColHdr 1 + Ticker 1 + Footer 1） | `bodyH = 24 - 4 = 20 行`（`needsEnable` 時 19 行・溢れ 0 行）。`asciiReplace` の `…`→`...` 膨張も 1 セル代替へ変更し横溢れ 0 列 |
| **2. 枠線深度（Nesting Depth）** | 最大 2（外枠/区切り罫線＋`viewSettings` RoundedBorder 内枠） | **≤ 1**（メイン画面はペイン境界 `│` 1 本のみ、外枠禁止。モーダルのみ 1 層枠線） | 任意セルから画面端までに通過する罫線層数 |
| **3. 状態シグナル密度（1 行あたり）** | 色＋記号＋長い英語テキスト（`deferred: blocked by #N` 等）が混在し 3〜4 重 | **≤ 色 1 + 非色 1**（状態トークン 1 色 ＋ 狭幅記号 1 文字） | 1 セル/1 トークンに割り当てる強調チャネル数 |
| **4. 日本語タイトル可読幅（@120×40 Split）** | **21 セル（約 10 文字）**（50:50 分割 `leftW=59`、メタ列 38 セル占有） | **38〜46 セル（約 19〜23 文字）**（55:45 分割 `leftW=65`、補助列を 19〜27 セルに圧縮） | `leftW - (cursor2 + issue6 + gap + age4〜5 + meta)` |
| **5. `View()` 1 フレームあたり `previewContent` + `wrapCells` 実行回数** | **3〜4 回 / frame** | **0 回 / frame（キャッシュヒット時）** / 最大 1 回（幅・世代変更時のみ） | 同一 `(issueNum, tab, width, dataRev, isLiveTail)` 条件での再計算回数 |

---

## 2. 情報アーキテクチャ & 60 秒ドミナントループ

### 2.1 主要 4 ループの全体像（Mermaid `flowchart TD`）

```mermaid
flowchart TD
    Start["Inbox 起動 (SWR キャッシュ即表示)"] --> Sync["バックグラウンド同期 (gh + workflows.json)"]
    Sync --> Queue["優先度順セクション一覧 (60秒トリアージ)"]

    Queue --> L1["Loop 1: 承認トリアージ (Needs review)"]
    Queue --> L2["Loop 2: ブロック診断・解除 (Blocked)"]
    Queue --> L3["Loop 3: 実行中監視・ログ追従 (Running)"]
    Queue --> L4["Loop 4: マージ確認・一括既読 (Merged)"]

    L1 --> L1A["Overview 要約確認 (10秒)"]
    L1A --> L1B{"判断"}
    L1B -->|"承認 (a)"| L1C["競合検知 → Ready へ昇格 + Wake"]
    L1B -->|"編集承認 (e)"| L1D["$EDITOR → 確認 → 承認"]
    L1B -->|"返信 (t)"| L1E["再起草 / コメント送信"]
    L1B -->|"却下 (x)"| L1F["確認モーダル [y/N] → クローズ"]

    L2 --> L2A["Blocked reason (1箇所) + 失敗ログ確認"]
    L2A --> L2B{"原因種別"}
    L2B -->|"通常ブロック"| L2C["返信 (t) または PR 修正"]
    L2B -->|"ガードレール停止"| L2D["a → 確認モーダル (保護ファイル明示)"]
    L2D -->|"確認承認"| L2E["OverrideBlocked 実行 + 監査ログ"]

    L3 --> L3A["3:Log タブ (Follow 自動追従)"]
    L3A --> L3B{"異常・停滞?"}
    L3B -->|"はい"| L3C["d → 確認モーダル [y/N] → 停止"]
    L3B -->|"いいえ"| L3D["一覧に戻り次項目処理"]

    L4 --> L4A["Diff/概要をさっと確認"]
    L4A --> L4B["c (個別既読+Undo) / C (一括既読確認)"]
    L4B --> L4C["不具合発見時 n (フォローアップ Issue 作成)"]

    L1C --> Queue
    L1E --> Queue
    L1F --> Queue
    L2C --> Queue
    L2E --> Queue
    L3C --> Queue
    L3D --> Queue
    L4C --> Queue
```

### 2.2 60 秒トリアージの動線（PlantUML Activity 図）

```plantuml
@startuml
title Lead Inbox v2 - 60秒ドミナントループ (Activity)
start
:Inbox 起動;
:IssueCache / PreviewCache から即描画 (<100ms);
fork
  :バックグラウンドで gh + workflows.json 同期;
fork again
  :初期フォーカスを最初の Actionable 行へ配置;
end fork

while (未処理 Actionable あり?) is (yes)
  if (Needs review?) then (承認トリアージ)
    :Overview カード確認 (目的・変更規模・未解決チェック);
    switch (人間判断)
    case (a 承認)
      :UpdatedAt 競合チェック;
      if (更新なし?) then (ok)
        :ready 付与 + Dispatcher Wake;
        :トースト表示 + 次行へ移動;
      else (conflict)
        :Conflict バナー表示 (再読込/上書き選択);
      endif
    case (e 編集承認)
      :$EDITOR で本文編集後に承認;
    case (t 返信)
      :modeInput で修正指示 (Redraft) またはコメント;
    case (x 却下)
      :modeConfirm [y/N] → クローズ;
    endswitch
  elseif (Blocked?) then (ブロック診断)
    :Blocked reason (単一ブロック) と対象ファイル確認;
    if (ガードレール停止?) then (yes)
      :a → Severe 確認モーダル (保護ファイル一覧明示);
      :明示確認後のみ overrideGuardrail=true 実行;
    else (no)
      :t で返信 / p でログ確認 / a で解除確認;
    endif
  elseif (Running?) then (実行監視)
    :3:Log で Follow 追従 (上スクロールで自動一時停止);
    if (停滞/暴走?) then (yes)
      :d → Moderate 確認モーダル [y/N] → lead stop;
    endif
  else (Merged / Ready)
    :Merged を c (Undo可) または C (一括確認) で既読化;
    :必要に応じ n で回帰バグ Issue 作成;
  endif
endwhile (no)
:Empty / All Caught Up 画面表示 (次の作成ヒント [s]);
stop
@enduml
```

### 2.3 Signal-to-Noise 4 階層（Overview 純化モデル）

| 階層 | 名称 | 表示場所 | 含める情報 | 除外・移動先 |
| --- | --- | --- | --- | --- |
| **L1** | **Hero（即断情報）** | Inspector `1:Overview` 先頭 3〜5 行 | `#番号`・折り返しタイトル・状態バッジ（1 語）・**Blocked reason（1 箇所に統合）**・次アクション 1 行要約 | 重複見出し（`Blocked reason · Issue` の 3 重出力）、生パス長文 |
| **L2** | **Support（根拠情報）** | Inspector `1:Overview` 中段 | 変更ファイル数/`+add -del` 統計・チェックリスト進捗（`3/4`）・`PR #N` と CI/Review 要約・試行回数/最終活動時刻・依存ブロッカー（`blocked by #N`） | 全文 Diff（→ `2:Diff`）、全ログ行（→ `3:Log`） |
| **L3** | **Context（文脈情報）** | Inspector `1:Overview` 下段 / 折りたたみ | Issue 本文（先頭要約＋続きは `Enter` 全画面）・最新コメント 2 件（作成者・経過時間・抜粋） | 過去全コメント（→ `Enter` 全画面 `modeDetail`） |
| **L4** | **Deep-Dive（詳細検証）** | `2:Diff` / `3:Log` / `modeDetail` / `modeLog` | 完全 Unified Diff（行単位色維持）、Live Agent Output（Follow 追従）、全イベント履歴（200 件）、`$EDITOR` / ブラウザ連携 | 一覧常設の 7 行 Log ペイン（→ 1 行ティッカー＋`L` オーバーレイへ移設） |

### 2.4 セクション再編ポリシー（Actionable 優先 & 空セクション圧縮）

1. **表示順序（人間の意思決定コスト順 — Little's Law による WIP 解消最優先）**:
   1. `Blocked`（既に着手済み WIP の進行停止解消）
   2. `Needs review`（新規投入の承認待ち）
   3. `Running`（進行中・監視対象）
   4. `Ready`（ディスパッチ待ちキュー・依存先があるものは末尾へ `blocked by #N`）
   5. `Merged`（デフォルト折りたたみ。未読件数を `(3)` 表示、上限 `20+`）
   6. `Backlog`（デフォルト折りたたみ。件数のみ表示）
2. **空セクションの圧縮ルール**:
   - 80×24 以下の狭高画面では件数 `0` のセクションを最下部 1 行（例: `Empty: Ready(0) Backlog(0)`）へ圧縮して縦行を節約する。
   - 120×40 以上では空セクションも 1 行折りたたみ（`▸ Ready (0)`）を維持する。
   - **Actionable 優先カーソル**: 起動時および選択 Issue 消失時は `Blocked → Needs review → Running → Ready → Merged → Backlog` 順で最初の実アイテムへ着地する。

---

## 3. UI モード・フォーカス状態機械 & 厳格 Quit Ladder

### 3.1 モード・フォーカス遷移図（Mermaid `stateDiagram-v2`）

```mermaid
stateDiagram-v2
    [*] --> modeList_Left
    modeList_Left: modeList (Left Focus)
    modeList_Insp: modeList (Inspector Focus)
    modeDetail: modeDetail (Full Screen)
    modeFilter: modeFilter (/ Live Search)
    modePalette: modePalette (: Command Palette)
    modeInput: modeInput (Reply / New / Reason)
    modeConfirm: modeConfirm (Tier 2 / Tier 3)
    modeHelp: modeHelp (Scrollable Help)
    modeSettings: modeSettings (Themed Settings)
    modeLog: modeLog (Event Log Overlay)
    tooSmall: tooSmall (<60x18 Guard)

    modeList_Left --> modeList_Insp: "Tab (Split & Item selected)"
    modeList_Insp --> modeList_Left: "Tab / Esc / q / h"

    modeList_Left --> modeFilter: "/ (Live filter)"
    modeFilter --> modeList_Left: "Enter (apply) / Esc (clear)"

    modeList_Left --> modePalette: ": (Palette)"
    modeList_Insp --> modePalette: ": (Palette)"
    modePalette --> modeList_Left: "Esc / Action done"

    modeList_Left --> modeDetail: "Enter (item)"
    modeList_Insp --> modeDetail: "Enter (expand)"
    modeDetail --> modeList_Left: "Esc / q (from Left)"
    modeDetail --> modeList_Insp: "Esc / q (from Inspector)"

    modeList_Left --> modeInput: "s / t / n / x(reason)"
    modeInput --> modeList_Left: "Enter (submit) / Esc (cancel)"

    modeList_Left --> modeConfirm: "x / d / a(blocked) / m(dangerous) / C"
    modeConfirm --> modeList_Left: "y (confirm) / n or Esc (cancel)"

    modeList_Left --> modeSettings: ","
    modeSettings --> modeList_Left: "Esc / q / ,"

    modeList_Left --> modeLog: "L"
    modeLog --> modeList_Left: "Esc / q / L"

    modeList_Left --> modeHelp: "?"
    modeList_Insp --> modeHelp: "?"
    modeDetail --> modeHelp: "?"
    modeLog --> modeHelp: "?"
    modeHelp --> modeList_Left: "Esc / q / ? (restore helpReturnMode)"

    state "Resize < 60x18" as RSmall
    RSmall --> tooSmall
    tooSmall --> modeList_Left: "Resize >= 60x18"

    modeList_Left --> [*]: "q (root only) / Ctrl+C"
```

### 3.2 フォーカス隔離と確認遷移（PlantUML State 図）

```plantuml
@startuml
title Lead Inbox v2 - Focus Isolation & Quit Ladder (State)
hide empty description

state "modeList (Root)" as Root {
  state "LeftFocus (Queue)" as Left
  state "InspectorFocus (Preview/Diff/Log)" as Insp
  Left --> Insp : Tab / Click right pane
  Insp --> Left : Tab / Esc / q / h / Click left pane
  note right of Insp
    キー隔離ルール:
    a / x / d / e / m / g / C は無効化
    (「Esc で左ペインへ戻る」をトースト通知)
    j/k/PgUp/PgDn は右ペインのみスクロール
    1/2/3/[/] はタブ切替のみ許可
    q は終了せず LeftFocus へ復帰
  end note
}

state "Overlay Modes" as Overlay {
  state "modeFilter (/)" as Filter
  state "modePalette (:)" as Palette
  state "modeInput" as Input
  state "modeConfirm (Tier2/3)" as Confirm
  state "modeHelp (Scrollable)" as Help
  state "modeSettings (Themed)" as Settings
  state "modeLog (Follow Overlay)" as Log
}

Left --> Filter : /
Filter --> Left : Esc (step1: clear query & exit)
Left --> Confirm : d / a(blocked) / x / m(dangerous) / C
Confirm --> Left : n / Esc / Enter(default=N)
Confirm --> Left : y (execute & toast)
Left --> Help : ?
Help --> Left : Esc / q / ?
Left --> Settings : ,
Settings --> Left : Esc / q / ,
Left --> Log : L
Log --> Left : Esc / q / L

state "Exit" as Exit <<end>>
Left --> Exit : q (no active filter, no overlay)
Root --> Exit : Ctrl+C (always quit, immediate)
Overlay --> Exit : Ctrl+C (always quit, immediate)
@enduml
```

### 3.3 厳格 Quit Ladder 契約（`Esc` 5 段階 / `q` / `Ctrl+C` / `Ctrl+Z`）

| キー | 動作契約 | 補足・誤爆防止根拠 |
| --- | --- | --- |
| **`Esc`（5 段階 1 ステップ戻し）** | 1. **最上位モーダル/入力の解除**: `modeConfirm` / `modePalette` / `modeInput` / `modeHelp` / `modeSettings` / `modeLog` を閉じる<br>2. **全画面詳細の解除**: `modeDetail` → 元の `modeList`（元のフォーカス状態も復元）<br>3. **フィルタ解除**: `modeFilter` 編集中なら閉じる / 適用中フィルタがある場合は**クエリをクリアして全件表示に戻す**<br>4. **インスペクタフォーカス解除**: `inspectorFocus == true` → `inspectorFocus = false`（左ペイン復帰）<br>5. **ルート不終了**: 上記すべて非該当の `modeList`（Left Focus, フィルタなし）では **絶対に終了しない**（トースト `終了は q / Ctrl+C` を 1.5 秒表示） | Vim / lazygit / k9s 互換。「Esc 連打で意図せずアプリが落ちる」事故を根絶する |
| **`q`** | - オーバーレイ（`modeHelp`/`modeSettings`/`modeLog`/`modeDetail`）: 1 階層戻す<br>- `modeInput` / `modeFilter` / `modePalette`: **リテラル文字 `q` 入力**（閉じない）<br>- `modeConfirm`: キャンセル（`N` と同義）<br>- `modeList` + `inspectorFocus`: **終了せず左ペインへ復帰**<br>- `modeList`（Left Focus）: 終了（`tea.Quit`）。`pendingOps` 進行中のみ `[y/N]` 確認を表示 | v1 の「Inspector 閲覧中に `q` で即終了」を完全に解消 |
| **`Ctrl+C`** | どのモード・状態からでも **即時安全終了**（`tea.Quit`）。ターミナル状態復帰（alt-screen 解除・マウス無効化・カーソル表示）を完了させる | tmux/SSH 切断やハング疑い時の最終脱出ハッチ |
| **`Ctrl+Z`** | `tea.Suspend` 非対応の Bubble Tea v0.24.2 では**誤入力で壊さないため明示的ハンドル**し、シェル側 `tmux detach` を案内（将来の Bubble Tea v2 `tea.Suspend` 移行時に解禁） | `bubbletea v0.24.2` 制約に基づく安全設計 |

### 3.4 `inspectorFocus` キー隔離マトリクス

`m.inspectorFocus == true` のとき、`updateList` は**ホワイトリスト方式**でキーを処理し、未登録のキーは一覧アクションへフォールスルーさせない。

| カテゴリ | キー | 動作 |
| --- | --- | --- |
| **許可（移動・閲覧）** | `j`/`k`/`↑`/`↓`/`PgUp`/`PgDn`/`Ctrl+d`/`Ctrl+u`/`g`/`G` | 右ペインのみスクロール（`3:Log` で上スクロールすると Follow を自動停止） |
| **許可（タブ・レイアウト）** | `1`/`2`/`3`/`[`/`]`/`<`/`>`/`-`/`+`/`=` | タブ切替・分割幅調整 |
| **許可（遷移・補助）** | `Enter` / `o` / `p` / `:` / `?` / `Tab` / `Esc` / `q` / `h` | `Enter`=`modeDetail` 拡大、`Tab`/`Esc`/`q`/`h`=左ペイン復帰 |
| **遮断（誤爆防止）** | **`a` / `e` / `t` / `x` / `d` / `n` / `c` / `C` / `m` / `s`** | **一切実行しない**。トースト `インスペクタ閲覧中は無効です（Esc で一覧へ戻る）` を表示 |

---

## 4. 全 5 ブレークポイント ビジュアル & ASCII Art (AA) ワイヤーフレーム

> _（図版: Responsive Breakpoints Grid (<60x18 / 60x24 / 80x24 / 120x40) — ローカルレビュー用モック画像は本 RFC から省略）_

> 以下の AA はすべて **東アジア全角文字 = 2 セル幅、半角文字 = 1 セル幅** で実測幅を厳密検証済み。

### 4.1 `<60×18` — Too Small Guard（例: 48×14）

```text
+----------------------------------------------+
|  lead inbox                                  |
|                                              |
|  ! 端末サイズが小さすぎます                  |
|    現在: 48x14   最小: 60x18                 |
|                                              |
|  推奨サイズ:                                 |
|    60x24  1ペイン縮退 (tmux 分割)            |
|    80x24  標準一覧                           |
|   120x40  2ペイン分割 (55:45)                |
|                                              |
|  [q] 終了                                    |
+----------------------------------------------+
```

### 4.2 `60×24` — Narrow（tmux 左右分割・1 ペイン縮退・溢れ 0）

- 構成: Header(1) + ColHdr(1) + Body(20) + Status/Ticker(1) + Footer(1) = **24 行**（クローム 4 行 = 16.7%）
- 列構成: `カーソル(2) + #Num(5) + gap(1) + Title(45) + gap(1) + Age(4) + gap(1) + 状態(1)` = **60 セル**（タイトル実幅 **45 セル = 日本語約 22 文字**）

```text
lead-cli  !2 ◉2 ◦1 ✓1   live  a:claude/batch   [1-pane] 24h 
  #Num  Title                                         Age  S
▸ ! Blocked (2)                                             
> #318  認証トークン更新時のレースコンディション修正   12m !
  #304  ガードレール保護ファイル変更の確認待ち          1h !
▾ ◉ Needs review (2)                                        
  #325  Inbox の 80x24 クローム削減と Log 畳み込み      4m ◉
  #321  設定画面を Theme トークン経由に統一             2h ◉
▾ ◦ Running (1)                                             
  #329  viewDetail の diff 色消失を修正 [ci]            1m ◦
▸ Ready (2)                                                 
▸ Merged (3)                                                
▸ Backlog (0)                                               
                                                            
                                                            
                                                            
                                                            
                                                            
                                                            
                                                            
                                                            
                                                            
[12:04] #325 を再同期しました  (L:ログ履歴)                 
Enter詳細  a承認  t返信  /検索  :操作  ?ヘルプ              
```

### 4.3 `80×24` — Standard（溢れ 0・クローム 4 行 = 16.7%）

- 従来 v1 の常設 7 行 Log ペイン・`Loaded:` 二重表示・`ruleW`×2 を撤廃し、**表示行数を 9 行 → 20 行（2.2 倍）** に拡大。

```text
lead-cli  !2 ◉2 ◦1 ✓3   ◉ live 12:04   claude / batch                ? Help     
  #Num   Title                                         Updated Agent   PR      S
▾ ! Blocked (2)                                                                 
> #318   認証トークン更新時のレースコンディション修正      12m claude  #412    !
  #304   ガードレール保護ファイル変更の確認待ち             1h codex   #398    !
▾ ◉ Needs review (2)                                                            
  #325   Inbox の 80x24 クローム削減と Log 畳み込み         4m agy     #420    ◉
  #321   設定画面を Theme トークン経由に統一                2h claude  #415    ◉
▾ ◦ Running (1)                                                                 
  #329   viewDetail の diff 色消失を修正  [land:ci]         1m claude  #422    ◦
▾ Ready (2)                                                                     
  #330   ヘルプ画面のスクロール対応とキー自動生成           5m -       -       ·
  #331   コマンドパレット : の実装 (deferred: #318)        18m -       -       !
▸ Merged (3)   (c 既読 / C 一括既読)                                            
▸ Empty: Backlog (0)                                                            
                                                                                
                                                                                
                                                                                
                                                                                
                                                                                
                                                                                
                                                                                
[12:04:11] #325 同期完了 (stale なし)   [L] 履歴 18件                           
Enter詳細  a解除確認  t返信  pログ  /検索  :操作  ?ヘルプ                       
```

### 4.4 `120×40` — Wide Split 55:45（`leftW = 65` / `border = 1` / `rightW = 54`）

- **左ペイン（65 セル）**: **日本語タイトル 40〜46 セル（20〜23 文字）** を確保（v1 の 21 セルから約 2 倍）。
- **右ペイン（54 セル）**: `1:Overview` は意思決定カードに純化、`Blocked reason` を 1 箇所へ統合。

```text
lead-cli  !2 ◉2 ◦1 ✓3   ◉ live 12:04   claude / batch                                             ? Help  , 設定  L ログ
  #Num  Title                                      Age PR   S    │#318 Blocked  [1:Overview] 2:Diff 3:Log
▾ ! Blocked (2)                                                  │認証トークン更新時のレースコンディション修正
> #318  認証トークン更新時のレースコンディション   12m #412 !    │
  #304  ガードレール保護ファイル変更の確認待ち      1h #398 !    │! Blocked reason
▾ ◉ Needs review (2)                                             │  保護ファイル (AGENTS.md) への変更が検出
  #325  Inbox の 80x24 クローム削減と Log 畳み      4m #420 ◉    │  されたため、自動マージを停止しました。
  #321  設定画面を Theme トークン経由に統一         2h #415 ◉    │
▾ ◦ Running (1)                                                  │─────────────────────────────────────────
  #329  viewDetail の diff 色消失 [land:ci]         1m #422 ◦    │変更規模 : 4 files  +86 / -24
▾ Ready (2)                                                      │PR / CI  : #412  CI pass  SCENARIOS 3/3
  #330  ヘルプ画面のスクロール対応とキー生成        5m -    ·    │進捗     : [✓] テスト  [!] 規約ファイル
  #331  パレット : 実装 (blocked by #318)          18m -    !    │Agent    : claude  試行 2回  12m前活動
▸ Merged (3)                                                     │
▸ Backlog (0)                                                    │─────────────────────────────────────────
                                                                 │Issue 要約
                                                                 │  並列リフレッシュ時に旧トークンが上書
                                                                 │  きされる競合を mutex + generation で
                                                                 │  解消する。単体テストとレース検出済。
                                                                 │
                                                                 │最新コメント (12m前 / lead-bot)
                                                                 │  Guardrail stopped: AGENTS.md modified.
                                                                 │  Human override required via 'a'.
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │
                                                                 │Enter: 全画面詳細  Tab: このペインを操作
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
[12:04:11] 同期完了 (128ms)  選択中 #318 はガードレール停止です — [a] で確認モーダルが開きます   [L] 履歴 18件
Enter詳細  a解除確認  t返信  pログ  Tabインスペクタ  /検索  :操作  ?ヘルプ
```

### 4.5 `200×60` — Ultra-Wide（最大列幅クランプ + 左 52% / 右 48%）

```text
lead-cli  !2 ◉2 ◦1 ✓3   ◉ live 12:04   parallel 2/3   claude / batch                                                                                                 ? Help   , 設定   L ログ
  #Num   Title                                                                Updated Agent   Tries PR     Branch                  S│#318 Blocked  [1:Overview] 2:Diff 3:Log
▾ ! Blocked (2)                                                                                                                     │認証トークン更新時のレースコンディション修正
> #318   認証トークン更新時のレースコンディション修正                            12m claude      2 #412   issue/318-auth-race     ! │
  #304   ガードレール保護ファイル変更の確認待ち                                   1h codex       1 #398   issue/304-guardrail     ! │! Blocked reason
▾ ◉ Needs review (2)                                                                                                                │  保護ファイル (AGENTS.md) への変更が検出されたため、
  #325   Inbox の 80x24 クローム削減と Log 畳み込み                               4m agy         1 #420   issue/325-chrome-cut    ◉ │  自動マージを停止しました。解除には影響範囲確認が必要です。
  #321   設定画面を Theme トークン経由に統一                                      2h claude      1 #415   issue/321-theme-unify   ◉ │
▾ ◦ Running (1)                                                                                                                     │─────────────────────────────────────────────────────────────
  #329   viewDetail の diff 色消失を修正  [land:ci]                               1m claude      1 #422   issue/329-diff-color    ◦ │変更規模 : 4 files  +86 / -24     状態 : Guardrail Stopped
▾ Ready (2)                                                                                                                         │PR / CI  : #412  CI pass          シナリオ : 3/3 pass
  #330   ヘルプ画面のスクロール対応とキー自動生成                                 5m -           - -      -                       · │チェック : [✓] 単体  [✓] race  [!] 規約ファイル (AGENTS.md)
  #331   コマンドパレット : の実装  (deferred: blocked by #318)                  18m -           - -      -                       ! │Agent    : claude  試行 2回       最終活動 : 12m前
▸ Merged (3)                                                                                                                        │─────────────────────────────────────────────────────────────
▸ Backlog (0)                                                                                                                       │Issue 要約 (可読幅 84 セル上限で中央寄せ余白を保持)
  (以下、bodyH = 56 行まで一覧を表示。右ペインには Issue 本文・                                                                     │  並列リフレッシュ時に旧トークンが上書きされる競合を
   最新コメント 3 件・チェックリスト進捗を余裕を持って配置)                                                                         │  mutex と generation カウンタで解消する。
                                                                                                                                    │  ...
                                                                                                                                    │最新コメント (12m前 / lead-bot)
                                                                                                                                    │  Guardrail stopped: AGENTS.md modified.
                                                                                                                                    │
                                                                                                                                    │(2:Diff で Unified Diff、3:Log で Agent Live Output を表示)
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
[12:04:11] 同期完了 (128ms)   フィルタなし   キャッシュ命中 94%                                                                                                                        [L] 履歴 18件
Enter詳細  a解除確認  t返信  pログ  Tabインスペクタ  /検索  :操作  gエージェント  mモード  ,設定  ?ヘルプ  q終了
```

### 4.6 主要インタラクティブ状態（ビジュアル & 5 種 AA）

> _（図版: Interactive States & Safety Modals v2 — ローカルレビュー用モック画像は本 RFC から省略）_

#### (1) `/` ライブフィルタ

```text
lead-cli  !2 ◉2 ◦1 ✓3   filter: "認証" (2/10)   ◉ live                          
  #Num   Title                                         Updated Agent   PR      S
▾ ! Blocked (1/2)
> #318   [認証]トークン更新時のレースコンディション修正   12m claude  #412    !
▾ ◉ Needs review (1/2)
  #327   [認証]キャッシュの TTL 期限切れ再試行            18m claude  #419    ◉



/ 認証_                                                      (一致: 2 件)       
Enter確定  Esc解除  Ctrl+U全消去  ↑/↓選択                                      
```

#### (2) `:` コマンドパレット

```text
   ┌─ コマンドパレット ──────────────────────────────────────┐
   │ > 既読_                                                 │
   ├─────────────────────────────────────────────────────────┤
   │ > Merged をすべて既読にする                   [C]       │
   │   選択中の Merged を既読にする                [c]       │
   │   直前の既読操作を取り消す (Undo)             [:]       │
   │   イベントログ履歴を開く                      [L]       │
   │   フィルタをすべて解除                        [Esc]     │
   ├─────────────────────────────────────────────────────────┤
   │ ↑/↓ 選択   Enter 実行   Esc 閉じる                      │
   └─────────────────────────────────────────────────────────┘
```

#### (3) `modeConfirm` — Tier 3 ガードレール解除確認（デフォルト `N`）

```text
   ┌─ ! ガードレール解除の確認 (Tier 3: Severe) ─────────────┐
   │ #318 認証トークン更新時のレースコンディション修正       │
   │ PR #412 は保護対象ファイルへの変更を含んでいます:       │
   │                                                         │
   │   ! AGENTS.md                         (+14 / -3)        │
   │   ! .agents/rules/testing.md          (+6 / -0)         │
   │                                                         │
   │ 解除してマージ・Issue クローズを実行しますか?           │
   │ この操作は自動保護を上書きし、監査ログに記録されます。  │
   │                                                         │
   │    [y] 解除して実行        [N] キャンセル (既定)        │
   └─────────────────────────────────────────────────────────┘
```

#### (4) `3:Log` — Follow 自動追従 & 一時停止バナー

```text
#329 Running  1:Overview 2:Diff [3:Log]          [● FOLLOW]
viewDetail の diff 色消失を修正
Log: ~/.local/state/lead/logs/329.log  (pid 48219 / 12s前)
──────────────────────────────────────────────────────────
[12:03:54] go test ./internal/inbox/...
[12:03:56] ok   github.com/kuwa72/lead-cli/internal/inbox
[12:03:59] pushing branch issue/329-diff-color ...
[12:04:05] gh pr checks 422 --watch
[12:04:09]   ci / unit-test     ✓ pass (14s)
[12:04:11]   ci / no-source-grep ✓ pass (2s)
```

上スクロールで追従一時停止中:

```text
#329 Running  1:Overview 2:Diff [3:Log]   [|| PAUSED +14]
  ▲ 追従一時停止中 (新着 14 行) — [f] または [G] で末尾へ 
──────────────────────────────────────────────────────────
[12:02:11] starting implementation agent: claude
[12:02:18] reading internal/inbox/inbox.go:2148
...
```

#### (5) `Empty` / `Stale` / `Error` 状態

```text
[Empty 状態: 全件完了 / 対象なし]
  ✓ 対応待ちの Issue はありません
    Repository: 12 open issues (needs-review / blocked なし)
    次の操作:
      [s] 新しい Issue を作成 (Direct / !AI仕様)
      [R] GitHub から再同期    [L] イベント履歴

[Stale / Offline 状態: キャッシュ表示継続 + 警告ピル]
lead-cli  !2 ◉2 ◦1   ! stale (9m前)   claude / batch        ? Help
  ▲ GitHub API 到達不可: キャッシュを表示中 (操作前に [R] 再同期を推奨)

[Error 状態: 読み込み失敗時の復旧導線]
  ✗ #318 の詳細取得に失敗しました (exit 1: HTTP 403 rate limit exceeded)
    キャッシュなし / 他の Issue は引き続き操作できます
    [R] 再試行   [o] ブラウザで開く   [L] 詳細エラーログ
```

---

## 5. 非同期データフロー & Bubble Tea v1 描画最適化アーキテクチャ

### 5.1 SWR キャッシュ + 150ms デバウンス + 競合検知承認（Mermaid `sequenceDiagram`）

```mermaid
sequenceDiagram
    participant U as User
    participant M as Model (Update)
    participant C as IssueCache / PreviewCache
    participant W as RenderCache (View)
    participant G as GitHub CLI (gh)

    U->>M: 起動 / Init()
    M->>C: Load() (SWR 即表示)
    C-->>M: cached sections (stale flag=true)
    M->>W: invalidate(dataRev++)
    M->>G: loadCmd() (非同期リフレッシュ)
    G-->>M: loadedMsg (sections, openCount)
    M->>M: 安定 Issue ID でカーソル追従 (selectedIssue)
    M->>C: Save() (atomic tmp+rename)
    M->>W: invalidate(dataRev++)

    U->>M: j / k 連打 (カーソル移動)
    M->>M: previewReq++ / 150ms デバウンス開始
    M->>C: PreviewCache.Load(issueNum)
    alt Fresh Cache Hit
        C-->>M: 即時表示 (gh 呼び出し省略)
    else Stale or Miss
        M-->>M: 150ms 待機 (途中移動の req は破棄)
        M->>G: fetchPreviewCmd(req, issueNum)
        G-->>M: previewMsg(req, snapshot)
        M->>M: if req != m.previewReq then discard
        M->>C: Save(snapshot)
    end
    M->>W: getWrapped(issueNum, tab, width, dataRev)

    U->>M: a (Approve)
    M->>G: approvalCheckCmd(issueNum)
    G-->>M: approvalCheckMsg(remoteUpdatedAt)
    alt 競合なし (UpdatedAt 一致)
        M->>G: doApproveCmd(ready + Wake)
        G-->>M: doneMsg(ok)
        M->>M: Toast("Approved #N") + loadCmd()
    else 競合検知 (リモートで更新済み)
        M->>M: State=Conflict (バナー表示・上書き防止)
    end
```

### 5.2 モデル・キャッシュ分離クラス図（Mermaid `classDiagram`）

```mermaid
classDiagram
    class Model {
        +int width
        +int height
        +mode mode
        +bool inspectorFocus
        +int inspectorTab
        +int selectedIssue
        +int dataRev
        +string filterQuery
        +bool filterActive
        +bool logFollow
        +int logNewSincePause
        +confirmState confirm
        +paletteState palette
        +renderCache renderCache
        +Update(msg) (Model, Cmd)
        +View() string
    }

    class renderCache {
        +int issueNum
        +int tab
        +int width
        +int dataRev
        +bool liveTail
        +[]string titleLines
        +[]string bodyVisual
        +bool overflows
        +int maxOffset
        +lookup(key) (entry, bool)
        +store(key, entry)
    }

    class confirmState {
        +confirmTier tier
        +string title
        +[]string details
        +[]string files
        +func onConfirm
    }

    class filterState {
        +string query
        +bool editing
        +bool active
        +[]Row matchedRows
    }

    class paletteState {
        +string query
        +int cursor
        +[]paletteAction actions
    }

    class actionRegistry {
        +[]ActionSpec All()
        +FooterTokens(ctx) []string
        +HelpSections() []HelpSection
        +FilterPalette(q) []ActionSpec
    }

    class Theme {
        +Mode mode
        +Profile profile
        +Styles styleSet
        +Render(text, fg, bg, attrs) string
        +HighlightDiffLine(line) string
    }

    class styleSet {
        +lipgloss.Style canvas
        +lipgloss.Style surface
        +lipgloss.Style selected
        +lipgloss.Style borderStrong
        +lipgloss.Style borderMuted
        +lipgloss.Style diffAdd
        +lipgloss.Style diffDel
        +lipgloss.Style diffHunk
    }

    Model *-- renderCache
    Model *-- confirmState
    Model *-- filterState
    Model *-- paletteState
    Model --> actionRegistry : Single Source of Truth
    Model --> Theme
    Theme *-- styleSet : prebuilt at init
```

### 5.3 Charm v1 制約と将来の Bubble Tea v2 移行境界（PlantUML Component 図）

```plantuml
@startuml
title Lead Inbox v2 - Component Boundary (Charm v1 -> v2 Ready)
package "Domain / Core (Framework-agnostic)" {
  [sections.go\n(Build / Filter / Order)] as Sec
  [cache.go / preview_cache.go\n(Atomic JSON SWR)] as Cache
  [actionRegistry\n(Key/Footer/Help/Palette SSoT)] as Reg
  [wrapEngine\n(go-runewidth + sanitize + renderCache)] as Wrap
}

package "Adapter: Charm v1 (bubbletea v0.24.2 / lipgloss v0.7.1)" {
  [Model.Update\n(KeyMsg/MouseMsg/Cmd)] as Upd
  [Model.View\n(Pure string assembly)] as View
  [Theme + styleSet\n(AdaptiveColor + prebuilt Styles)] as Thm
  [caretSync / caretWriter\n(IME CUP workaround for v0.24)] as Caret
}

package "External Ports" {
  [ports.GhClient] as Gh
  [state.Store (workflows.json)] as Store
  [notify.Notifier] as Notify
}

Upd --> Sec
Upd --> Cache
Upd --> Reg
Upd --> Gh
Upd --> Store
Upd --> Notify
View --> Wrap
View --> Thm
View --> Reg
View --> Caret
note bottom of Caret
  Bubble Tea v2 移行時に削除可能な隔離アダプタ
  (v2 では View() の tea.Cursor フィールドへ置換)
end note
@enduml
```

### 5.4 Charm v1（`bubbletea v0.24.2` / `lipgloss v0.7.1`）固有ガード 6 箇条

1. **Lipgloss v1 内側幅計算ルール**: `lipgloss.Style.Width(w)` は Padding を含み Border を含まない。モーダル描画時は `innerW = boxWidth - borderW(2) - padH(4)` を明示算出し、本文を `wrapCells(text, innerW)` で先に折り返してから `Render()` に渡す（`modalBox` 共通ヘルパー化）。
2. **スタイル事前構築（毎フレーム `NewStyle()` 禁止）**: `NewTheme` 時に `styleSet` をキャッシュして再利用し GC 圧を低減する。
3. **Dark/Light `AdaptiveColor` と `NO_COLOR` 優先順位**: `TERM=dumb` → `ModePlain`、`NO_COLOR!=""` → `ModeMonochrome`、`LEAD_THEME=dark|light` → TrueColor/256/16 自動縮退、未指定 → `ModeTerminal`。`viewSettings` を含む**全画面で hex 直書き禁止**。
4. **`go-runewidth` 明示トランケート・サニタイズ**: 外部入力は計測前に必ず `Sanitize()` し、幅計算は `lipgloss.Width` / `runewidth.RuneWidth` に統一（`footer()` 内の `len([]rune(token))` バグも同時解消）。
5. **CJK / IME キャレット管理と複数行折り返し**: `modeInput` を最大 3 行折り返し入力欄へ拡張し、カーソルまでの表示幅を `runewidth` で合算して `caretSync.set(row, col)` を更新する。
6. **`View()` 純粋性と描画キャッシュ（重複計算根絶）**: `renderCache` キー `(issueNum, inspectorTab, paneW, dataRev, previewOffset==0 && isLiveLog)` が一致する間は `titleLines`, `bodyVisual`, `overflows`, `maxOffset` を再利用し、毎フレーム 3〜4 回の重複再計算をゼロにする。

---

## 6. 9 状態 State Lattice 契約表

| # | 状態 | 発生条件 | 画面表示（一覧 / インスペクタ / ヘッダ） | 許可操作 | 復旧・次操作キー |
| --- | --- | --- | --- | --- | --- |
| 1 | **`Initial`** | 起動直後（キャッシュ読込前、`<50ms`） | スピナーなし・骨格ヘッダ + `読み込み中…` 1 行 | `q` / `Ctrl+C` | 自動遷移 → `Loading` / `Success` / `Stale` |
| 2 | **`Loading`** | キャッシュなしで同期中、またはプレビュー初回取得中 | ヘッダ右端 `⟳ syncing`、対象領域に `読み込み中 #N…`（高さ保持） | 移動・タブ・`?`・`q` | 自動完了 / 失敗時 `Error` |
| 3 | **`Empty`** | 同期成功・表示対象 0 件（全体空またはフィルタ一致 0 件） | 全体空: `✓ 対応待ちの Issue はありません`＋開始ヒント<br>フィルタ空: `「<query>」に一致する項目がありません` | `s` / `R` / `L` / `,` / `:` | `[s]` 新規作成 / `[Esc]` フィルタ解除 |
| 4 | **`Partial`** | 一覧成功・PR/Diff/Comments/Log の一部取得失敗 | 取得済み情報は正常表示。欠損スロットのみ `! 一部取得失敗 (理由)` をインライン表示 | 取得済み全操作 | `[R]` 再取得 / `[o]` ブラウザ確認 |
| 5 | **`Success`** | 全データ新鮮・同期正常 | ヘッダ `◉ live HH:MM`、全セクション正常描画 | 全操作可 | `[R]` 手動同期 |
| 6 | **`Error`** | `gh` 失敗・レート制限・ネットワーク断（キャッシュもなし） | ヘッダ `✗ error`、原因＋終了コード＋次手を 1 ブロック表示 | `R` / `o` / `L` / `:` / `q` | `[R]` 再試行 / `[L]` エラー履歴 |
| 7 | **`Stale / Offline`** | `gh` 失敗だがキャッシュが存在 | ヘッダ `! stale (Xm前)`（警告色）。ティッカーに `キャッシュ表示中` を常示 | 閲覧・コピー・`o`（書込時は再同期確認） | `[R]` 再同期 / 復帰時に自動 `Success` |
| 8 | **`Conflict`** | 承認 `a` 実行直前にリモート `UpdatedAt` 変更を検知 | インスペクタ先頭＋モーダルに `! 競合検知: #N がリモートで更新されました` | `R` / `Enter` / `o` / `Esc` | `[R]` 最新読込後に再判断 |
| 9 | **`TooSmall`** | ターミナル幅 `<60` または高さ `<18` | 現在サイズ・最小サイズ・推奨 3 ブレークポイント（`60x24`/`80x24`/`120x40`）表示 | `q` / `Ctrl+C` のみ | リサイズで自動復帰 |

---

## 7. キーボード人間工学・文脈連動フッター・安全確認ティア表

### 7.1 L0 / L1 / L2 / L3 全キーバインド再設計表

> **衝突回避ルール**: tmux（`Ctrl+b`）・Zellij（`Ctrl+p/n/o/t/s/g/q`）・端末予約（`Ctrl+I/H/M/[`）・`Shift+Enter` 非依存を徹底。

| 層 | キー | 対象コンテキスト | 動作 | 確認ティア | 備考 / v1 からの変更 |
| --- | --- | --- | --- | :---: | --- |
| **L0: Global** | `Ctrl+C` | 全モード | 即時安全終了 | なし | 常時脱出ハッチ |
| **L0: Global** | `Esc` | 全モード | 5 段階 1 ステップ戻し（ルート不終了） | なし | ルート誤終了を禁止 |
| **L0: Global** | `q` | Left Focus / Overlay | オーバーレイ解除、ルート時のみ終了（`inspectorFocus` 中は左復帰） | 処理中のみ Tier 2 | v1 の Inspector 即終了を修正 |
| **L0: Global** | `?` | 全表示モード | スクロール可能ヘルプを開く（単一定義表から生成） | なし | v1 の 41×112 固定を刷新 |
| **L0: Global** | `:` | List / Detail | コマンドパレットを開く | なし | **v2 新規** |
| **L0: Global** | `/` | List | ライブフィルタ入力を開始 | なし | **v2 新規** |
| **L0: Global** | `,` | List | 設定モーダル（`Theme` 完全準拠） | なし | hex 直書き撤廃 |
| **L0: Global** | `L` | List | イベントログ全画面オーバーレイ（`Follow` 対応） | なし | 常設 7 行ペインから移設 |
| **L0: Global** | `R` | List / Detail / Error | 手動リロード（強制同期） | なし | — |
| **L1: Nav** | `j` / `k` / `↑` / `↓` | List / Inspector / Log / Help | カーソル移動（またはフォーカス中のペインスクロール） | なし | ホイール方向と完全統一 |
| **L1: Nav** | `PgUp` / `PgDn` / `Ctrl+u` / `Ctrl+d` | Inspector / Detail / Log / Help | 半ページ / ページスクロール | なし | `Ctrl+b/f` 非依存で tmux 安全 |
| **L1: Nav** | `Tab` | Split View | Left Focus ↔ Inspector Focus 切替（非分割時は `z` 同義にしない） | なし | **v1 の二重役割を解消** |
| **L1: Nav** | `z` | List | 全セクション一括折りたたみ / 展開 | なし | `Tab` から分離 |
| **L1: Nav** | `1` / `2` / `3` / `[` / `]` | Split View | インスペクタタブ切替（`1:Overview`, `2:Diff`, `3:Log`） | なし | — |
| **L1: Nav** | `<` / `>` / `-` / `+` / `=` | Split View | 分割比率調整（`=` で 55:45 リセット） | なし | 既定 50:50 → **55:45** |
| **L1: Nav** | `Enter` | List | セクション展開/折畳、または Issue 全画面詳細（`modeDetail`） | なし | — |
| **L1: Nav** | `o` / `p` | Item | ブラウザで開く / ログをページャーで開く | なし | — |
| **L1: Nav** | `f` / `G` | `3:Log` / `modeLog` | Follow 追従再開（最新末尾へジャンプ） | なし | **v2 新規** |
| **L2: Action** | `a` | Needs review / Backlog | 承認（競合チェック → `ready` 付与 + Wake） | Tier 1 (+競合検知) | トースト通知 |
| **L2: Action** | `a` | Blocked | ブロック解除 / マージ実行（ガードレール停止時は保護ファイル明示） | **Tier 3 (Severe)** | **v1 の無確認を是正** |
| **L2: Action** | `e` / `t` / `s` / `n` | 対象区画 | 編集承認 / 返信 / 新規作成 / 回帰バグ起票 | Tier 1 | — |
| **L2: Action** | `c` | Merged | 個別既読化（**5 秒 Undo トースト**付き） | Tier 1 | **v2 Undo 追加** |
| **L2: Action** | `C` | Merged / List | 表示中 Merged の**一括既読化**（件数確認付き） | **Tier 2** | **v2 新規** |
| **L2: Action** | `x` / `d` | Any / Running | 却下・クローズ / 稼働中エージェント停止（`lead stop`） | **Tier 2** | **v1 の無確認を是正** |
| **L3: Config** | `m` | List | モード切替（**`dangerous` 遷移時のみ確認**） | **Tier 2 (`dangerous` 時)** | **v1 の無確認を是正** |
| **L3: Config** | `g` / `r` | Left Focus | 使用エージェント切替 / `AGENTS.md` を `$EDITOR` で開く | Tier 1 / なし | Inspector 内では無効 |

### 7.2 コンテキスト別フッター自動生成表（1 行固定・幅不足時は右から省略・`?` 常駐）

| コンテキスト | 優先順（左 → 右） |
| --- | --- |
| `modeList` / `Blocked` | `Enter詳細` · `a解除確認` · `t返信` · `pログ` · `/検索` · `:操作` · `?ヘルプ` |
| `modeList` / `Needs review` | `Enter詳細` · `a承認` · `e編集承認` · `t返信` · `x却下` · `:操作` · `?ヘルプ` |
| `modeList` / `Running` | `Enter詳細` · `3ログ` · `pページャ` · `d停止` · `o開く` · `?ヘルプ` |
| `modeList` / `Ready` | `Enter詳細` · `t返信` · `x却下` · `o開く` · `/検索` · `?ヘルプ` |
| `modeList` / `Merged` | `Enter詳細` · `c既読` · `C一括既読` · `nバグ起票` · `?ヘルプ` |
| `modeList` / `inspectorFocus` | `Esc一覧へ` · `1/2/3タブ` · `j/kスクロール` · `Enter拡大` · `?ヘルプ` |
| `modeFilter` / `modeDetail` / `modeLog` | 各モードの最小 3〜4 操作＋`Esc`＋`?ヘルプ` |

### 7.3 3 段階確認ティア定義

| ティア | 分類 | 対象操作 | UI 挙動 | デフォルト |
| --- | --- | --- | --- | :---: |
| **Tier 1** | **Reversible** | `a`（`Needs review` 承認）、`c`（個別既読・5 秒 Undo 可）、`g`、`m`（`interactive`↔`batch`） | 即時実行 + 下部トースト通知 | — |
| **Tier 2** | **Moderate** | `d`（稼働中停止）、`x`（却下/クローズ）、`m`（`dangerous` 遷移）、`C`（一括既読）、`pendingOps` 中の `q` | `modeConfirm` モーダル（要約 + 影響対象 + `[y/N]`） | **`N`** |
| **Tier 3** | **Severe** | `a`（`Blocked` の **ガードレール停止解除 / `overrideGuardrail=true`**） | `modeConfirm` モーダル（**保護ファイル一覧・行数差・監査ログ警告**を明示、`y` のみ実行） | **`N`** |

---

## 8. カラー・タイポグラフィ・Unicode 幅・アクセシビリティ仕様

### 8.1 Semantic Color Token 表（16 ANSI 基盤 + Dark/Light + `NO_COLOR` 完全生存）

| Token | 用途 | 16 ANSI (`ModeTerminal`) | Dark (`TrueColor` / `256`) | Light (`TrueColor` / `256`) | `NO_COLOR` (`ModeMonochrome`) |
| --- | --- | --- | --- | --- | --- |
| `bg.canvas` | 一覧・クローム背景 | 端末既定 (`nil`) | `#161B22` / `234` | `#F6F8FA` / `255` | なし |
| `bg.surface` | インスペクタ・詳細・モーダル背景 | 端末既定 (`nil`) | `#21262D` / `235` | `#FFFFFF` / `231` | なし |
| `bg.selection` | 選択行背景 | Reverse | `#263C46` / `237` | `#D8EBF0` / `254` | Reverse |
| `fg.primary` / `fg.secondary` | 標準本文 / 補助メタ | 端末既定 / `8` | `#E6EDF3` / `#A8B3BF` | `#1F2328` / `#59636E` | 既定 / Dim |
| `fg.emphasis` / `fg.selection` | 見出し / 選択行文字 | Bold / Reverse+Bold | `#FFFFFF` / `#F0F6FC` | `#0D1117` / `#142D36` | Bold / Reverse+Bold |
| `border.muted` / `border.strong` | 区切り線 / アクティブ境界 `│` | `8` / `7` | `#444C56` / `#7D8995` | `#BBC3CD` / `#66717E` | なし / Bold |
| `accent.primary` | フォーカス・タブ・キー強調 | `6` (Cyan) | `#76CEDB` / `116` | `#096978` / `23` | Bold + Underline |
| `status.error` | `Blocked`・失敗・`diff -` | `1` (Red) | `#F28B82` / `210` | `#B42332` / `124` | Bold + `!`/`✗` |
| `status.warning` | `Needs review`・`Stale` | `3` (Yellow) | `#E6B566` / `179` | `#805800` / `94` | Bold + `?`/`!` |
| `status.success` | `Ready`/`Merged`・`diff +` | `2` (Green) | `#88C99A` / `115` | `#216E39` / `22` | Bold + `✓` |
| `status.info` | `Running`・PR リンク | `4` (Blue) | `#A5BFFF` / `147` | `#315A96` / `60` | Bold + `~` |

- **WCAG 4.5:1 以上**を `theme_test.go` で自動検証し、`viewSettings` の hex 直書きと `viewDetail` の diff 色消失を根絶する。
- **East Asian Ambiguous 対策**: `RUNEWIDTH_EASTASIAN=1` 下でも幅ズレを起こさない狭幅/ASCII 1 セル代替（`~` で `…` の 3 セル膨張を根絶、`!` / `?` / `~` / `+` / `x`）を全ブレークポイントのテストでアサートする。
- **背景塗り漏れ根絶**: すべての行・`>` カーソル・`│` 境界・フッター行末を `fillLine(styled, width, bgToken)` で統一パディングする。

---

## 9. フェーズ別実装ロードマップ（TDD 向け 5 Issue 分割案）

各 Phase は `AGENTS.md` の Issue 駆動 TDD ワークフロー（`1 Phase = 1 Issue / 1 PR`・振る舞いテストのみ・`RUNEWIDTH_EASTASIAN=1` 検証込み）で段階的に安全実装する。

| Phase | 状態 | ゴール | 主な対象ファイル | コア TDD 受入条件 |
| :---: | :---: | :--- | :--- | :--- |
| **Phase 1** | 完了 | **溢れ解消・クローム 4 行化・テーマ統一**（最優先基盤） | `inbox.go`, `layout.go`, `log.go`, `settings.go`, `theme.go` | `80×24`（`needsEnable` 有無・`ModePlain`）で厳密 24 行以下・全行 80 セル以下、`viewSettings` hex ゼロ、`viewDetail` diff 色保持、背景塗り漏れゼロ |
| **Phase 2** | 完了 | **Overview 純化・フォーカス隔離・安全確認ティア** | `preview.go`, `inbox.go`, `sections.go`, `confirm.go` | `inspectorFocus` で `q` 不終了＆`a`/`x`/`d` 無効、`blocked` の `a` / `running` の `d` / `m(dangerous)` は `y` 押下まで未実行、`Blocked reason` 出現 ≤1 回 |
| **Phase 3** | 完了 | **`/` フィルタ・`:` パレット・スクロール `?`・Log Follow** | `actions.go`, `filter.go`, `palette.go`, `help.go`, `log.go` | `/` 一致絞り込み＆`Esc` 解除、`modeHelp` が 80×24 で 24 行以内＆スクロール可、`modeLog` 上スクロールで一時停止＋新着数表示＋`f` 再開 |
| **Phase 4** | 完了 | **60 列 Narrow 縮退・55:45 分割・`View()` キャッシュ & Golden** | `layout.go`, `render_cache.go`, `inbox_test.go` | 同一状態連続 `View()` 5 回で `previewContent` 呼出 ≤1 回、`60×24`/`80×24`/`120×40`（日本語含む・`RUNEWIDTH_EASTASIAN=1`）全行幅 `<=width` Golden 通過 |
| **Phase 5** | 完了 | **一括既読（Undo 付）・3 行日本語入力・マウス整合** | `inbox.go`, `cursor.go`, `log.go`, `seen.go` | `modeLog` ホイール方向統一、90 セル日本語入力の 3 行折り返し＋キャレット範囲内、`c`→`:undo` 復元、`C` 確認付き一括既読 |

---

## 付録: 将来 Bubble Tea v2 移行時のチェックリスト

- `cursor.go`（`caretSync` / `caretWriter` / `forwardResize`）を削除し、`View()` が返す `tea.Cursor` へ置換する。
- `lipgloss v2` の `Width` / `Padding` / `Border` 計算変更に合わせて `modalBox` ヘルパー 1 箇所のみを更新する。
- `tea.Suspend` 標準対応時に `Ctrl+Z` ガードを解禁する。
- `actionRegistry`・`sections.go`・`cache.go`・`renderCache`・`wrapEngine` は Charm 非依存のまま流用可能。
