# Codex／Dockerでの実行

Phase 4-Aの構成は、単一ホストのOrchestratorがCoreの状態を読み、Workerで工程を実行する方式です。Phase 2・3のMarkdown生成と工程間の受渡し、およびPhase 4-Aの単一ソースファイル変更のfixtureを収録しています。OrchestratorのCLIはこのDocker構成とsuiteのための入口です。 [設計書](design.md#現在の設計原則)

## 構成と責務

```text
ホストのOrchestrator ── DockerProject ── Project Control ── Core CLI
         │                   └────────── Worker ── Runner ── Codex Adapter
         │                                  ▲                         │
         └── Broker ── 固定Node.js入口 ── 隔離Codex                     │
                 └──────── 束縛済みの要求と応答を中継 ──────────────────┘
```

Project Controlは排他制御のもとでCoreの現在地とCompletion Contextを照合し、束縛に合う操作をCore CLIに渡します。OrchestratorはCoreの結果から実行、停止、再開を判断します。BrokerはWorkerの要求を照合し、Codex Adapterが管理するclaim・dispatch・receiveの順で応答を受け渡します。同一のFlow Run、Step、Attempt、WorkPackageダイジェストが、実行と承認の束縛になります。

Workerはネットワークなし、UID:GID `1001:1001`、読み取り専用ルートFS、Capability削除、`no-new-privileges` で起動し、プロジェクトのVolumeサブパスとIPC用tmpfsで作業します。Phase 4-AのAdapterは許可ファイル、元のダイジェスト、提案、適用記録を照合して局所的に変更します。CoreはEvidence・Check・承認と遷移を管理し、ファイルへのアクセスはWorker、Adapter、Dockerの実行設定が制御します。

Phase 4-Aの実Codex経路では、固定Node.js入口から起動し、許可された入力と指示を受け取り、提案を返します。作業VolumeとDockerソケットへのアクセスはありません。Codexコンテナはユーザー `node`、bridgeネットワーク、読み取り専用ルートFS、Capability削除、`no-new-privileges` で起動します。専用認証Volumeを `/home/node/.codex` に読み書き可能・`volume-nocopy` でマウントし、一時ディレクトリをtmpfsに分離します。Dockerのログドライバーは `none` を使い、認証トークンを環境変数で渡さず、監査には束縛・操作・結果を記録します。これらを他のsuiteの保証とみなさないでください。

## 環境とビルド

リポジトリのルートで実行してください。CoreとRunnerのビルド・試験にはGo 1.26以上と、race検査用のCコンパイラーが必要です。Docker経路の検証にはLinuxホスト、Python 3.9以上（実装で使う `PurePath.is_relative_to` に基づく最低要件）、Linuxコンテナと `volume-subpath` を利用できるDocker EngineおよびCLI、Node.js（構文検査用）が必要です。検証済みのPythonは3.12.3です。Docker接続先は同じホストの信頼できるdaemonを使い、クライアントのOSユーザーとDocker contextを揃えます。初回のビルドではGo依存モジュールと公式 `golang:1.26` イメージを取得できる環境が必要です。既に取得済みのWorkerと依存モジュールを使えば模擬実行と障害回帰をオフラインで実施できます。

```sh
go build ./...
go test ./...
go test -race ./...
go vet ./...

worker=devflow-runtime-worker:local
docker build --pull=false -f runtime/work/phase3b/Dockerfile -t "$worker" .
```

`go build ./...` はコンパイルの検査です。CoreやRunnerのCLIを手元に出力する例はREADMEにあります。WorkerにはCore、Runner、Codex Adapterと検証用の固定Check・fixtureが入ります。Phase 4-AのWorkerには `devflow.phase4a.worker=source-edit` ラベルが必要です。 [README](../README.md#build)

## 模擬実行と回帰

CLIの `--suite` の既定値は `phase3` です。Phase 2・3の直接CLI実行では `--real-codex` を省略しても、必要なイメージ・認証などの資源が揃っていれば実Codexが起動し得ます。このフラグはPhase 4-Aの `run` 専用で、Phase 4-Aでは省略時が模擬実行、指定時が実Codex実行です。Phase 2・3の模擬回帰は直接CLIとは異なる経路で、`FixtureBackend` が模擬Executorを注入します。実通信を伴わない検証には以下の確認済み模擬試験入口、または後述のPhase 4-A模擬実行手順を使ってください。

新規の出力先を用意し、同じWorkerで順に実行します。テストは固有名の使い捨てVolumeを使い、実Codexも認証Volumeも使いません。障害回帰の一部はGoのoverlayで試験専用Workerを作り、適用途中の停止を再現します。ホストにGoモジュールを取得済みであることが必要です。スクリプトは検証が終わったテスト用Volumeを片付けます。失敗時は出力先の監査記録と付随する資源を確認してください。

```sh
evidence=$(mktemp -d)
export PYTHONDONTWRITEBYTECODE=1
node --check runtime/work/phase3/codex-entry.js
PYTHONPATH=runtime python3 -m unittest discover -s runtime/tests -p test_orchestrator.py
python3 runtime/tests/verify.py --worker-image "$worker" --evidence-dir "$evidence/orchestrator"
python3 runtime/tests/verify_phase4a.py --worker-image "$worker" --evidence-dir "$evidence/phase4a"
python3 runtime/tests/verify_phase4a_faults.py --worker-image "$worker" --evidence-dir "$evidence/faults"
```

通常のExecutor契約はGo全体の試験に含まれる `TestIntegrationRealDevflow*` でも検証します。実Coreを起動して固定ExecutorからReportを受け取り、Artifact Evidence、Required Check、Completion Contextを照合します。`verify.py` はMarkdown生成と次工程への受渡し、ロック、記録途中の停止と再開を検証します。`verify_phase4a.py` は正常、固定Check失敗、Evidence不足、Check後の改ざん、およびPhase 2・3の回帰を検証します。`verify_phase4a_faults.py` は応答保存、適用、Report・Evidence、承認およびBrokerの障害境界を検証します。

## 実行・停止・承認・再開

Phase 4-AのCLIを手動で試す場合は、新規のローカルVolumeを `devflow-phase4a-` で始まる固有名と `devflow.phase4a.disposable=source-edit-lab` ラベルで用意します。`source-edit-lab` サブディレクトリにfixtureを配置して `devflow start source-edit-lab --task-file task.txt` をWorker内で実行します。下記の初期化は回帰試験と同じfixtureと権限を使います。

```sh
volume=devflow-phase4a-$(python3 -c 'import uuid; print(uuid.uuid4().hex)')
audit=$(mktemp -d)
docker volume create --label devflow.phase4a.disposable=source-edit-lab "$volume"
PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=runtime/tests python3 -c '
from pathlib import Path
from sys import argv
from verify_phase4a import Lab
Lab(Path(argv[1]), argv[2], argv[3]).seed()
' "$audit" "$volume" "$worker"

orchestrator() {
  command_name=$1
  shift
  python3 runtime/orchestrator.py "$command_name" --suite phase4a \
    --project source-edit-lab --volume "$volume" --worker-image "$worker" \
    --audit-dir "$audit" "$@"
}

orchestrator run
```

模擬正常系は `approval_required`（終了コード2）で止まります。JSONの `last_attempt` に承認すべき束縛が出ます。監査と同じAttemptのCompletion Contextで、提案、適用済み成果物のダイジェスト、Required Check、承認条件を確認します。Completion Contextを直接読む場合は、Orchestratorの停止とコンテナの切り離し後に以下を実行してください。シェル変数には `last_attempt` の各値を設定します。

```sh
docker run --rm --network none --read-only --cap-drop ALL \
  --security-opt no-new-privileges --user 1001:1001 \
  --mount "type=volume,source=$volume,target=/project,volume-subpath=source-edit-lab,readonly" \
  "$worker" devflow completion-context --step "$step_id" --attempt "$attempt_id"

orchestrator approve --flow-run-id "$flow_run_id" --step-id "$step_id" \
  --attempt-id "$attempt_id" --work-package-digest "$work_package_digest" \
  --note '提案、成果物、必須Checkを確認した'
orchestrator run
```

承認後は同じVolume、プロジェクト、suiteで `run` します。保存済みの記録と最新のCompletion Contextを照合し、Gateを通る場合に `devflow done` を呼びます。単一工程のfixtureは `completed`（終了コード0）になります。出力を保存したら、コンテナが残っていないことを確認し、この手順で作成したVolumeを `docker volume rm "$volume"` で削除できます。

- `approval_required` は人間の確認待ちです。Phase 4-Aの `approve` はEvidenceとCheckが揃い、Coreが `missing_approval` を返すAttemptを受け付けます。
- `required_check_failed` や `required_evidence_missing` ではCheck、成果物、作業状態を照合します。`attempt_resume_conflict` や `codex_dispatch_uncertain` では監査、保存応答、適用記録、残存コンテナを確認します。これらの停止状態は自動再試行の対象外です。
- `--max-transitions`、`--max-seconds`、`--max-retries` で実行を制限できます。通常の中断にはCtrl-CまたはSIGTERMを使います。中断後は出力と監査を照合し、同一Attemptの状態とVolumeの接続を確認してから再開します。
- `orchestrator containers --owner "$owner"` は監査のownerに属するコンテナを調べます。停止済みの残存コンテナを回収する場合は、所有者、役割、接続先、停止状態を監査のIDと照合します。

Phase 4-Aは単一ホスト・単一Writerを前提にします。ホストのプロジェクトロック、Worker内のロック、Dockerの接続検査を使います。実行中は別経路で作業Volumeや状態を変更しないでください。ホストやdaemonをまたぐ排他、特権ホストからの変更防止、複数Writerからの復旧は保証範囲外です。

共有Docker daemonでは、排他検査のコンテナ列挙と `inspect` の間に別コンテナが削除されると検査が失敗する可能性があります。排他を確認できない場合は安全側に停止します。統合時の並行試験では `inspect` の失敗が観測され、同じ時間帯に別試験コンテナの削除が記録されました。その後、直列実行した別Runは成功しましたが、初回の具体的な失敗対象ID、初回Runの復旧、競合原因の解消は確認されていません。停止時は監査とコンテナ・Volumeの状態を確認し、状態を確認しない自動再試行や排他検査の緩和は行わないでください。

## 実Codexによる実行の前提

Phase 4-Aで実Codexを使う場合は `orchestrator run --real-codex --auth-volume devflow-phase4a-s6-auth` を使い、実行の再開にも同じ引数を指定します。Orchestratorは実行前に `PHASE4A_CODEX_IMAGE` に固定されたイメージID、専用認証Volume名とラベル `devflow.phase4a.auth=s6`、他コンテナとの排他を検査します。利用者は同一イメージと、有効な認証を入れた専用Volumeを別途用意する必要があります。サービス接続と有効な利用枠も必要です。

このリポジトリには同一イメージの構築レシピ、配布アーカイブ、確認済みの公開取得先がありません。Codex CLI 0.170.0を導入しただけでは固定イメージIDを満たすとは限りません。Workerの構築、模擬実行、障害回帰試験は固定Codexイメージなしで利用できます。認証Volumeの内容、固定Codexイメージの実体、実験時の設定や証拠はリポジトリ外の資源です。

## 保証と実証範囲

| 範囲 | 実証結果と前提 |
| --- | --- |
| 通常のExecutor | Runnerの入出力とCoreの記録・Gateを検証しました。任意のExecutorの書込み範囲と外部副作用の冪等性は、実行方式の責務です。 |
| Phase 4-Aの再開 | 同一Attemptの保存済み応答を再利用し、記録と実ファイルの照合で重複dispatch・再適用を抑止します。dispatch有無が確定しない場合や束縛・現物に矛盾がある場合は停止します。 |
| Phase 4-Aの実証 | 最終構成でT01〜T18、固定Checkの正常・異常、模擬4ケース、障害31ケース、Phase 2・3を検証しました。実Codexは単一ソースファイル変更を1回実証し、明示承認後の再開と完了を確認しました。 |
| Phase 4-Bの実証 | B1ではPhase 4-Aと同じGo実装を使い、対象アプリのDockerfile用の固定Checkを局所的に構成しました。B2では模擬正常・異常を確認し、B4では実Codexを1回起動して使い捨て領域に変更を適用しました。B5で隔離VM内のOCI・HTTP受入証拠を外部で得て、人間が確認したうえでB6で明示承認しました。同一Attemptの再開で追加起動・Broker処理・再適用は各0回、Core完了遷移は1回でした。 |

Phase 4-BのOCI・HTTP受入は、アプリケーションごとの外部技術検証です。Coreが管理したのはFlowのArtifact Evidence、Required Check、承認と完了条件です。実験では使い捨て作業領域に適用した変更を確認してから工程を完了しました。適用前の承認、代替AI・隔離技術での同等の再開保証、サービス側の実効ティア、認証refresh後の継続使用、電源断・ストレージ喪失からの完全復旧は未実証です。
