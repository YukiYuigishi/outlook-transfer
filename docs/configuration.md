# Configuration

設定ファイルのひな型は [.env.template](../.env.template)。`CLIENT_ID`、`FORWARD_FROM_EMAIL`、`FORWARD_TO_EMAIL` を設定し、必要なオプションだけを有効にする。

## Environment variables

| 変数 | 既定値 | 内容 |
| --- | --- | --- |
| `CLIENT_ID` | 必須 | 利用を許可された Microsoft Entra パブリッククライアントのアプリケーション ID（UUID） |
| `FORWARD_FROM_EMAIL` | 必須 | 転送元のアカウント |
| `FORWARD_TO_EMAIL` | 必須（serve） | 転送先。転送元と異なるメールアドレス |
| `MS_TENANT` | `common` | テナント ID、ドメイン、またはテナント種別 |
| `OAUTH_REDIRECT_URI` | `http://127.0.0.1:51234` | 登録済みの IPv4 ループバック URI。ポートは必須、クエリ・フラグメントは不可 |
| `IMAP_MAILBOX` | `INBOX` | 取得対象のフォルダー |
| `IMAP_ADDR` | `outlook.office365.com:993` | Microsoft の IMAP TLS エンドポイント。`imap-mail.outlook.com:993` も可 |
| `SMTP_ADDR` | `smtp.office365.com:587` | Microsoft の SMTP STARTTLS エンドポイント。`smtp-mail.outlook.com:587` も可 |
| `INITIAL_SYNC` | `new` | 初回走査後の新着のみ。`all` は既存メールも対象 |
| `POLL_INTERVAL` | `1m` | 走査間隔（`1s`〜`24h`） |
| `IMAP_SCAN_BATCH` | `200` | 1回の走査で調べる UID 範囲の幅（1〜10,000） |
| `IO_TIMEOUT` | `1m` | IMAP・SMTP 操作のタイムアウト（`1s`〜`15m`） |
| `JOB_TIMEOUT` | `IO_TIMEOUT` の3倍 | ジョブのタイムアウト。`IO_TIMEOUT` の2倍以上、`1h` 以下 |
| `MAX_MESSAGE_BYTES` | `20971520` | 受信する原文の上限（バイト、既定20 MiB、最大100 MiB） |
| `LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `DB_PATH` | `data/transfer.sqlite3` | SQLite ファイル |
| `TOKEN_FILE` | `data/token.json` | OAuth トークンファイル |

メールアドレスは表示名を含まない単一の ASCII アドレスを指定する。Microsoft 側で [IMAP・SMTP OAuth の委任権限](https://learn.microsoft.com/en-us/exchange/client-developer/legacy-protocols/how-to-authenticate-an-imap-pop-smtp-application-by-using-oauth) とアカウントのプロトコル利用が許可されている必要がある。

## Configuration precedence

ホストではカレントディレクトリの `.env` を読み込み、プロセスの環境変数を優先する。未設定または空の値には既定値を適用する。`.env` は `KEY=VALUE` 形式で、空行、行頭のコメント、引用符を使用できる。シェルコマンドや変数展開は実行しない。

Docker Compose は `.env` をコンテナの環境変数として渡す。`LOG_LEVEL` は Compose 起動時の環境変数でも上書きできる。

## Container settings

| Compose 変数 | 既定値 | 内容 |
| --- | --- | --- |
| `IMAGE_TAG` | `main` | GHCR イメージのタグ |
| `RUN_UID` | `65532` | コンテナの実行 UID |
| `RUN_GID` | `65532` | コンテナの実行 GID |

Compose では `./data` を `/data` に bind mount する。ホストで作成したトークンは所有者だけが読み書きできるため、コンテナの既定 UID でアクセスできない環境では、`RUN_UID` をデータの所有者 UID に合わせて `.env` に一度設定する。必要に応じて `RUN_GID` も設定する。毎回の `docker compose up` で指定する必要はない。既定の実行ユーザーでアクセスできる場合は両方とも省略できる。

コンテナ内の既定パスは `/data/transfer.sqlite3` と `/data/token.json`。パスを変更する場合にも永続化対象のディレクトリをマウントする。

## Container images

GitHub Actions は PR、`main` およびバージョンタグで検証を実行する。`main` またはバージョンタグへの push では、検証に成功すると `ghcr.io/yukiyuigishi/outlook-transfer` に `linux/amd64` と `linux/arm64` のイメージを公開する。

| タグ | 内容 |
| --- | --- |
| `main` | `main` の最新ビルド |
| `1.2.3` | Git タグ `v1.2.3` のリリース |
| `latest` | 最新の安定版リリース |
| `sha-…` | コミットを指定したイメージ |

非公開パッケージを取得するには、`read:packages` 権限のある個人用アクセストークン（classic）で `docker login ghcr.io` を実行する。[認証方法](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry#authenticating-to-the-container-registry) を参照。

```sh
docker compose pull transfer
docker compose up -d --no-build
```

使用するタグは `.env` の `IMAGE_TAG` で指定する。ソースからビルドする場合は `docker compose up -d --build` を使用する。

## Persistent data

- `TOKEN_FILE` の親ディレクトリは `0700`、トークンファイルは `0600` の通常ファイルとする。再ログイン前にサービスを停止する。
- SQLite とその WAL・SHM・journal ファイルも所有者以外からアクセスできない権限にする。DB とトークンは別のファイルに保存する。
- トークンはアプリケーション ID、アカウント、テナント、リダイレクト URI に紐付く。DB は転送元、転送先、フォルダーに紐付く。1組につき1プロセスで運用する。
- メール原文・件名・添付ファイルはローカルに保存しない。`.env`、DB、トークンは Git やイメージに含めない。

## Initial synchronization

`INITIAL_SYNC` は初回の走査位置を決める設定であり、既に登録されたジョブや走査位置には影響しない。大量の転送は [Exchange Online の送信制限](https://learn.microsoft.com/en-us/office365/servicedescriptions/exchange-online-service-description/exchange-online-limits) の対象となる。

SMTP の受理と SQLite の転送結果の更新は別の処理である。受理直後の異常終了や UIDVALIDITY が変更された場合には、同じメールを再送する可能性がある。
