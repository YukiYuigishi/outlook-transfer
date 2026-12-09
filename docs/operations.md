# Operations

## Status and logs

```sh
docker compose exec transfer /transfer status
docker compose logs -f transfer
```

ログは JSON 形式で標準エラーに出力する。詳細な診断には `LOG_LEVEL=debug` を設定する。メール原文や認証情報はログに含めない。

`status` は SQLite に記録された状態を JSON で出力する。

| 項目 | 内容 |
| --- | --- |
| `uid_validity` | IMAP メールボックスの UIDVALIDITY。初回走査前は0 |
| `last_uid` | 走査済み UID 範囲の上限（欠番を含む） |
| `pending` | 転送結果が未確定の件数（処理中、待機中、再試行待ちなど） |
| `forwarded` | SMTP サーバーの受理を記録した件数 |
| `skipped` | メールの消失、UIDVALIDITY の変更、サイズ超過などにより対象外となった件数 |
| `failed` | 再試行の上限に達し、失敗が確定した件数 |

件数には過去の UIDVALIDITY 世代の記録も含む。再試行待ちのジョブは直ちに実行されるわけではない。`forwarded` は受信者への到達を保証する値ではない。

コンテナのヘルスチェックは `status` による DB の参照可否を確認する。IMAP と SMTP の認証・疎通を確認するものではない。
転送サービス自体は HTTP ポートを公開しない。

## Update

```sh
docker compose pull transfer
docker compose up -d --no-build
```

使用するイメージのバージョンは `IMAGE_TAG` で指定する。[イメージタグ](configuration.md#container-images)を参照する。

## Reauthorization

アクセストークンは必要に応じて更新し、更新された認証情報をトークンファイルに保存する。認可が失効した場合は、サービスを停止して同じアカウント設定で再認可する。

```sh
docker compose stop transfer
mise run transfer login
docker compose up -d --no-build
```

再認可によって DB の走査位置や確定済みの転送結果が初期化されることはない。
ブラウザを利用できないホストで運用している場合は、サービスを停止したまま [Authorization](setup.md#authorization) の手順で再認可する。

## Persistent data

トークンと SQLite は別の通常ファイルに保存する。既定の配置先は `./data`。トークンの親ディレクトリはモード `0700`、トークンファイルは `0600` とし、SQLite とその WAL・SHM・journal ファイルも所有者以外からアクセスできない権限にする。

トークンはアプリケーション ID、転送元アカウント、テナント、リダイレクト URI の組に紐付く。この組を変更するときは再認可する。DB は転送元、転送先、IMAP フォルダーの組に紐付くため、この組を変更するときは別の DB を使用する。同じデータを複数のプロセスから同時に使用しない。

バックアップやホストの移行はサービスを停止した状態で行う。移行先では [UID/GID の設定](setup.md#container-identity)を確認する。`.env`、トークン、DB は Git やコンテナイメージに含めない。

## Forwarding

転送元のフォルダーを読み取り専用で開く。メールを既読にしたり、移動・削除したりしない。

IMAP IDLE で `EXISTS` 通知を受け取ると UID 走査ジョブを投入する。`EXISTS` の数値はフォルダー内のメール件数であり、転送対象の UID は走査で取得する。転送ジョブの投入と走査位置の更新は同一の SQLite トランザクションで行う。

IDLE の監視は25分ごとに終了して接続し直す。異常終了時は間隔を空けて再接続を試み、再接続後にも走査を行う。切断中やサーバーが IDLE に対応していない場合にも新着を検出するため、`POLL_INTERVAL` に従った定期走査を継続する。

メール本文と添付ファイルを通常の転送メールとして再構成する。署名・暗号化などにより MIME を安全に再構成できない場合は、原文を `original.eml` として添付する。メール原文、件名、添付ファイルはローカルに保存しない。再試行時には転送元から原文を取得し直す。

`INITIAL_SYNC` は初回の正常な走査位置を決める。サービスの再起動や `INITIAL_SYNC` の変更によって既存の走査位置やジョブは初期化されない。メールボックスの UIDVALIDITY が変わった場合は新しい世代を再走査する。

SMTP サーバーの受理と SQLite の更新は別の処理であるため、受理直後の異常終了や UIDVALIDITY の変更時には同じメールを再送する可能性がある。Microsoft の [送信制限](https://learn.microsoft.com/en-us/office365/servicedescriptions/exchange-online-service-description/exchange-online-limits) も適用される。

## Troubleshooting

起動時に `could not inspect the token file` と表示された場合は、トークンディレクトリの所有者とコンテナの実行 UID/GID を確認する。Linux 上では次のコマンドでファイルの内容を表示せずに確認できる。

```sh
stat -c '%n %u:%g %a' data data/token.json
docker inspect --format '{{.Config.User}}' "$(docker compose ps -aq transfer)"
docker info --format '{{json .SecurityOptions}}'
```

rootless Docker ではホストの UID とコンテナの UID が異なる。[Container identity](setup.md#container-identity) の設定を確認する。
