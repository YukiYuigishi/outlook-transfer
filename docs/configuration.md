# Configuration

設定ファイルのひな型は [.env.template](../.env.template)。認証と初期設定は [セットアップ](setup.md) を参照する。

## Environment variables

| 変数 | 既定値 | 内容 |
| --- | --- | --- |
| `CLIENT_ID` | 必須（login / serve） | Microsoft Entra パブリッククライアントのアプリケーション ID（UUID） |
| `FORWARD_FROM_EMAIL` | 必須（login / serve） | 転送元のアカウント |
| `FORWARD_TO_EMAIL` | 必須（serve） | 転送先。転送元と異なるメールアドレス |
| `MS_TENANT` | `common` | テナント ID、ドメイン、またはテナント種別 |
| `OAUTH_REDIRECT_URI` | `http://127.0.0.1:51234` | 登録済みの IPv4 ループバック URI。ポートは必須、クエリ・フラグメントは不可 |
| `IMAP_MAILBOX` | `INBOX` | 取得対象のフォルダー |
| `IMAP_ADDR` | `outlook.office365.com:993` | Microsoft の IMAP TLS エンドポイント。`imap-mail.outlook.com:993` も可 |
| `SMTP_ADDR` | `smtp.office365.com:587` | Microsoft の SMTP STARTTLS エンドポイント。`smtp-mail.outlook.com:587` も可 |
| `INITIAL_SYNC` | `new` | 初回走査後の新着のみ。`all` は既存メールも対象 |
| `POLL_INTERVAL` | `1m` | IMAP IDLE の通知とは別に行う定期走査の間隔（`1s`〜`24h`） |
| `IMAP_SCAN_BATCH` | `200` | 1回の走査で調べる UID 範囲の幅（1〜10,000） |
| `IO_TIMEOUT` | `1m` | IMAP・SMTP 操作のタイムアウト（`1s`〜`15m`）。IDLE の通知待ちは対象外 |
| `JOB_TIMEOUT` | `IO_TIMEOUT` の3倍 | ジョブのタイムアウト。`IO_TIMEOUT` の2倍以上、`1h` 以下 |
| `MAX_MESSAGE_BYTES` | `20971520` | 取得するメール原文の上限（バイト、既定20 MiB、最大100 MiB） |
| `LOG_LEVEL` | `info` | JSON ログのレベル（`debug` / `info` / `warn` / `error`） |
| `DB_PATH` | `data/transfer.sqlite3` | SQLite ファイル |
| `TOKEN_FILE` | `data/token.json` | OAuth トークンファイル |

メールアドレスは表示名を含まない単一の ASCII アドレスを指定する。接続先は Microsoft の上記 IMAP/SMTP エンドポイントに限る。

`MAX_MESSAGE_BYTES` は取得する原文のサイズを制限する。転送後の MIME サイズや SMTP サーバーの送信上限とは別の制限である。

## Configuration precedence

ホストではカレントディレクトリの `.env` を読み込む。同じ変数がプロセスの環境に存在する場合はそちらを優先し、未設定または空の値には既定値を適用する。`.env` は `KEY=VALUE` 形式で、空行、行頭のコメント、引用符を使用できる。シェルコマンドや変数展開は実行しない。

Docker Compose は `.env` をコンテナの環境変数として渡す。以下の Compose 変数と `LOG_LEVEL` は Compose 起動時の環境変数でも上書きできる。

## Container settings

| Compose 変数 | 既定値 | 内容 |
| --- | --- | --- |
| `IMAGE_TAG` | `main` | GHCR イメージのタグ |
| `RUN_UID` | `65532` | コンテナの実行 UID |
| `RUN_GID` | `65532` | コンテナの実行 GID |

コンテナ内の既定パスは `/data/transfer.sqlite3` と `/data/token.json`。パスを変更する場合にも永続化対象のディレクトリをマウントする。実行 UID/GID の設定は [Container identity](setup.md#container-identity) を参照する。

## Container images

GitHub Actions は PR、`main` およびバージョンタグで検証を実行する。`main` またはバージョンタグへの push では、検証に成功すると `ghcr.io/yukiyuigishi/outlook-transfer` に `linux/amd64` と `linux/arm64` のイメージを公開する。

| タグ | 内容 |
| --- | --- |
| `main` | `main` の最新ビルド |
| `1.2.3` | Git タグ `v1.2.3` のリリース |
| `latest` | 最新の安定版リリース |
| `sha-<commit SHA>` | コミットを指定したイメージ |

使用するタグは `.env` の `IMAGE_TAG` で指定する。公開済みパッケージは認証なしで取得できる。非公開パッケージの認証方法は [GitHub Container registry](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry) を参照する。
