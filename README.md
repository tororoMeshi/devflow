# devflow

devflowは、開発者が定義した工程の目的、入力、成果物、許可範囲、受入条件をもとに、状態と実行を管理します。調査、設計、実装、レビューの具体的な方法は、工程契約の範囲で作業を担当する人間やExecutorが選びます。

CoreはFlow、State、Attempt、Completion Gate、Artifact Evidence、CheckResult、明示承認、工程遷移を管理します。`devflow-runner` は工程契約に基づいて外部Executorを実行し、結果を記録します。Phase 4-Aでは、単一ホスト上での実行管理と同一Attemptの再開をCodexとDockerを使って実証しました。初めて使う場合は [Getting Started](docs/getting-started.md) からCoreを試せます。

## Build

Go 1.26以上が必要です。

```bash
go build -o /tmp/devflow ./cmd/devflow
```

初回チュートリアルでは`devflow`だけを使います。`devflow-runner`はAutomation Runtimeを試すときにbuildしてください。

## 初めて使う方へ

Coreだけで標準Flowの`post-task-review`を最初から最後まで完走する手順は、[Getting Started](docs/getting-started.md)にあります。`init`の後、`prompt`で工程契約を確認し、Artifact Evidence、Approval、`done`までを実際に実行します。

短い開始例だけ確認したい場合は、次のとおりです。`--task-file`はプロジェクトルートからの相対パスで指定します。絶対パスと`..`を含むパスは使えません。

```bash
mkdir -p docs
printf '%s\n' 'サンプルタスクを確認し、レビュー結果を docs/code-review.md に残す。' > docs/task-request.md
/tmp/devflow init
/tmp/devflow list
/tmp/devflow start post-task-review --task-file docs/task-request.md
/tmp/devflow status
/tmp/devflow prompt
```

標準`post-task-review` v0.4は、`describe_changes`（何が変わったかを記録）→ `assess_changes`（目的・要求との対応、影響、互換性、懸念を評価）→ `verify_quality`（受入判断に必要な品質確認を独立して検討・実施し、レビュー判断を記録）→ `human_approval`（レビュー結果と固定されたArtifact versionを人間が承認）の4 Stepです。全Stepで`docs/code-review.md`をrequired Artifactとし、最初のStep以外では同じ文書をrequired Inputとして読みます。各StepでEvidenceを記録し、最後は`artifact record` → `approve` → `done`で完了します。

この標準Flowは新しいプロジェクトの`devflow init`で生成されます。既存のFlowファイルは上書き・自動移行しません。

`status`は人間向けの現在地と次の操作、`prompt`はAI向けの現在Step契約です。Artifact Evidenceの記録やApprovalに必要なAttempt IDは、`status`の具体的なコマンド例に埋め込まれます。

## CLI出力の責務

同じCore State / Gate / Evidence / Attemptを、用途別に投影します。意味論やJSON契約は出力ごとに分岐させません。

- `devflow status`: Human。Flow Purpose、現在StepのPurpose（任意）とOutcome、不足している条件、次にdevflowで行う操作を説明します。
- `devflow prompt`: AI。Task、Flow Purpose、現在StepだけのPurpose（任意）とOutcome、入力、成果物、Check、承認要件と停止境界を示します。
- `devflow context`、`devflow work-package`、`devflow completion-context`: Machine。安定したJSONの状態・Executor入力・完了判定契約です。

Flow PurposeはFlow全体の存在理由、Step Purposeはその工程を独立して置く理由、Step Outcomeは工程完了時に成立すべき状態です。`list`はFlowの`purpose`を表示します。status / promptの結果モデルは`flow_purpose`、`current_step_purpose`、`current_step_outcome`を持ちます。`context`のexecution-context JSONはschema version 6で、`flow.purpose`、`step.purpose`、`step.outcome`を返します。Step Purposeが空の場合もJSONでは空文字列として保持し、Human / AI向けtextでは空のセクションを表示しません。

現在の工程を戻す、スキップする、Flowを終了する操作には理由が必要です。

```bash
/tmp/devflow back --reason "追加調査が必要"
/tmp/devflow back --to <step-id> --reason "この工程からやり直す"
/tmp/devflow skip --reason "今回のタスクでは不要"
/tmp/devflow finish --reason "対象外と判断"
```

`status`は進行状況、`prompt`は現在工程の指示を表示します。`context`は外部Executor向けの読み取り専用の現在文脈JSONを出力します。

## Automation Runtime

Automation Runtimeを試す場合は、次のコマンドでbuildします。

```bash
go build -o /tmp/devflow-runner ./cmd/devflow-runner
```

`devflow-runner execute`は、指定したStepとAttemptに対して次の順で処理します。

```text
WorkPackage取得
→ Executor実行
→ ExecutionReport記録
→ ArtifactEvidence記録
→ RequiredChecks実行・記録
→ Completion Context取得
→ 停止
```

`devflow-runner`がExecutionReportを記録できたことと、Completion Gateを通過できることは別です。外側の運用が工程の`done`を検討できるのは、少なくとも次の両方を満たす場合です。

```text
report_outcome == "completed"
かつ
completion_context.completion.status == "ready"
```

Executorが`blocked`または`failed`を返した場合は、Completion Contextが形式上readyに見える工程であっても、`done`へ進める判断をしてはいけません。

後半のArtifact、Check、Completion Contextは対応するoptionを指定した場合だけ実行します。ExecutorにはWorkPackageがstdinで渡され、ExecutorはExecutionReport JSONをstdoutへ返します。

### Reportのみ

```bash
/tmp/devflow-runner execute \
  --step <step-id> \
  --attempt <attempt-id> \
  -- <executor> [executor-args...]
```

### Artifact記録

```bash
/tmp/devflow-runner execute \
  --step <step-id> \
  --attempt <attempt-id> \
  --record-artifacts \
  -- <executor> [executor-args...]
```

### Check実行

```bash
/tmp/devflow-runner execute \
  --step <step-id> \
  --attempt <attempt-id> \
  --record-artifacts \
  --check-adapter <check-adapter> \
  -- <executor> [executor-args...]
```

Check AdapterはCoreから渡されるCheckRequestをstdinで受け取り、CheckRecord JSONをstdoutへ返します。必要なら`--check-adapter-arg <argument>`を複数指定できます。

### Completion Contextまで

```bash
/tmp/devflow-runner execute \
  --project-root . \
  --devflow /tmp/devflow \
  --step <step-id> \
  --attempt <attempt-id> \
  --record-artifacts \
  --check-adapter <check-adapter> \
  --completion-context \
  -- <executor> [executor-args...]
```

## option間の制約

- `--check-adapter`には`--record-artifacts`が必要です。
- `--completion-context`にはArtifact modeとCheck mode、すなわち`--record-artifacts`と`--check-adapter`が必要です。
- Executorの制限時間は`--timeout <duration>`、終了待機時間は`--terminate-grace <duration>`で指定します。
- Check Adapterの制限時間は`--check-timeout <duration>`、終了待機時間は`--check-terminate-grace <duration>`で指定します。
- Executor commandとその引数は必ず`--`より後ろに置きます。

`--project-root`の既定値は`.`、`--devflow`の既定値は`devflow`です。timeoutを省略すると制限時間は設定されません。終了待機時間の既定値はExecutor、Check Adapterともに5秒です。

## WorkPackageとExecutionReport

WorkPackage v3はcurrent/active Attemptに束縛されたExecutor用の入力です。stdinでExecutorへ渡され、task、Flowの目的（`flow_purpose`）、Stepを独立して置く理由（`step.purpose`、任意）、Step完了時に必要な状態（`step.outcome`）、inputs、artifacts、checks、Approvalの要否を含みます。

ExecutionReportはExecutorがstdoutへ返すJSONです。WorkPackageとAttemptに束縛され、Coreがimmutableに記録します。同一内容の再記録はidempotentですが、異なる内容を同じAttemptへ記録しようとすると競合として拒否されます。

手動でExecutionReportを記録する場合は次を使います。

```bash
/tmp/devflow execution-report record --file <report.json>
```

## Artifact Evidence

Artifact Evidenceとして記録できるのは、Flowで宣言したArtifactだけです。requiredとoptionalのどちらも記録でき、Coreはファイルのdigestとsizeを保存します。未宣言Artifactは拒否されます。

一度保存された記録はrollbackしません。同じ記録の再実行は収束し、途中で停止した場合も未記録のArtifactから続行できます。

手動での記録には次を使います。

```bash
/tmp/devflow artifact record \
  --step <step-id> \
  --attempt <attempt-id> \
  --path <project-relative-path>
```

## RequiredChecks

RequiredChecksはcurrent/active Attemptに束縛されます。CoreがCheckRequestを生成し、AdapterがCheckRecordを返します。Automation RuntimeはFlowの定義順にRequiredChecksを処理します。

Check自体の非ゼロexit codeはCheckRecordに保存されるドメイン結果です。これに対し、Adapter processの起動失敗・timeout・非ゼロ終了、またはJSON protocolの不正はRuntimeの実行失敗として区別されます。記録済みのCheckはAdapterを再実行しません。

手動操作も可能です。

```bash
/tmp/devflow check request \
  --step <step-id> \
  --attempt <attempt-id> \
  --check <check-id>

/tmp/devflow check record --file <result.json>
```

## Completion Context

Completion Contextは、指定したAttemptの完了判断に必要な読み取り専用JSONです。

```bash
/tmp/devflow completion-context \
  --step <step-id> \
  --attempt <attempt-id>
```

Artifact状態、Check状態、Approval状態、Completion Gate、blockerを返します。Stateは変更しません。RuntimeはこのGateを再評価して遷移せず、Completion Contextを返して停止します。

Completion ContextはExecutorの成功を単独で判断する結果ではありません。Runtime resultには、Executorの`ExecutionReport`に基づく`report_outcome`と、要求した場合の`completion_context`が含まれます。両者を確認して完了を判断してください。

標準Flowの`verify_quality`は、前工程の評価に依存せず、変更を受け入れてよいか判断するために必要な品質確認を検討・実施する工程です。前工程の懸念だけでなく、見落とされた論点や外部利用者視点、互換性、プロジェクトに必要なテスト、lint、型チェック、buildなども検討し、確認結果、判断に影響する未確認・未解決事項とレビュー判断を`docs/code-review.md`に記録します。標準Flowに技術固有の`required_checks`は定義しません。確認結果をCompletion Gateで必須にする場合は、プロジェクト固有Flowへ`required_checks`を定義してください。

## 再実行と部分適用

Runnerは同一AttemptでCoreへの記録を再試行できます。Executorが再度起動する場合があるため、書込みや外部副作用の再実行は選択した実行方式で管理してください。Phase 4-Aの `--attempt-resume` は専用Adapterの再開診断をRunnerに伝えます。 [Codex／Docker実行手順](docs/execution-runtime.md)

- Reportは同一内容へ収束します。
- Artifact Evidenceは同一記録へ収束します。
- 記録済みCheckはAdapterを再実行しません。
- 記録処理は既に確定した記録を照合し、未記録の処理を続行します。
- 保存済み記録をrollbackしません。
- current/activeではないstale AttemptはCoreが拒否します。

## 人間判断境界

Runnerの処理は実行、記録、Completion Contextの取得までです。承認は人間が判断します。Orchestratorを使う場合も、承認が必要な工程では明示承認を待ち、Completion Gateを確認して `devflow done` で工程を進めます。

## Codex／Dockerでの実行

単一ソースファイルの変更と、Markdown成果物を生成して次工程に渡す実行方式を収録しています。Go 1.26以上、Python 3、Linux上でLinuxコンテナを実行できるDockerが模擬回帰に必要です。Node.jsでCodex固定起動入口の構文を検査できます。Workerのビルド、実行・停止・承認・再開の手順は実行手順に、責務と保証は設計書に記載しています。 [Codex／Docker実行手順](docs/execution-runtime.md)・[設計書](docs/design.md#現在の設計原則)

## Files

- `.devflow/flows/`: Flow定義（CUE）の保存場所です。
- `.devflow/current.json`: 現在のFlow runを指すpointerです。runごとのStateとsnapshotは`.devflow/runs/`に保存されます。
- `.devflow/logs/`: CoreやRuntimeの固定保存先ではありません。CheckRecordの`log_path`はAdapterが返すプロジェクトルート相対のパスであり、ログの生成・配置はAdapter側の責務です。

ExecutionReportは`.devflow/runs/<flow-run-id>/execution-reports/<attempt-id>.json`にimmutableに保存されます。

## Current Scope

現在のCore commandsは`init`、`list`、`start`、`status`、`prompt`、`context`、`completion-context`、`work-package`、`approve`、`artifact record`、`check request`、`check record`、`execution-report record`、`done`、`back`、`skip`、`finish`です。Automation Runtimeは`devflow-runner execute`を提供します。

次はCoreとRunnerの対象外です。Codex呼出し、工程の連続実行、再試行上限は収録したOrchestratorが扱います。

- AI API呼出し
- MCP
- 自動Approval
- 自動done
- retry policy
- 複数Attemptの自律進行
- daemon
- queue
- remote executor
- model selection
- conversation／hidden reasoning管理
- Windowsネイティブ対応

## State compatibility

現在のState schema versionは9です。対応しないschema versionのState、schema versionを持たない旧State、旧来のState配置は利用できません。devflowはこれらを自動migration・削除しません。

更新前に作業中のStateを確認し、必要なら退避してください。移行手順を提供していないため、旧Stateを使えない場合は新しいFlow runを開始してください。
