# outlook-transfer

Microsoft 365 / Outlook.com のメールを、OAuth 2.0 で認可したアカウントから IMAP4 で取得し、同じアカウントの SMTP AUTH で指定先に転送するサービス。単一アカウント・単一フォルダー・単一転送先を対象とする。転送メールには元のメールを `.eml` ファイルとして添付するため、ヘッダーと添付ファイルを含む原文を保持できる。

## 設定とログイン

`CLIENT_ID` には自身が管理するか、利用を許可された Microsoft Entra のパブリッククライアントのアプリケーション ID を指定する。アプリケーションには委任された IMAP・SMTP の権限が必要である。テナント側でも IMAP と OAuth による SMTP AUTH の利用が許可されている必要がある。権限と認可については [Microsoft の IMAP・SMTP OAuth 認証の説明](https://learn.microsoft.com/en-us/exchange/client-developer/legacy-protocols/how-to-authenticate-an-imap-pop-smtp-application-by-using-oauth) を参照する。

リダイレクト URI の既定値は `http://127.0.0.1:51234` である。アプリケーション登録のリダイレクト URI と一致させる（[リダイレクト URI の登録](https://learn.microsoft.com/en-us/entra/identity-platform/reply-url)）。

`.env` を作成し、次の3項目を指定する。すでに `.env` がある場合は上書きする必要はない。

```sh
test -f .env || cp .env.template .env
```

| 環境変数 | 内容 |
| --- | --- |
| `CLIENT_ID` | Microsoft Entra のアプリケーション ID |
| `FORWARD_FROM_EMAIL` | 認可するメールアドレス（IMAP と SMTP AUTH で共通） |
| `FORWARD_TO_EMAIL` | 転送先のメールアドレス |

ホストで認証を行う。ブラウザで表示された認可 URL を開き、アカウントと権限を確認してログインする。

```sh
mise install
mise run transfer login
```

認証後、トークンは `data/token.json` に権限 `0600` で保存される。次回起動時以降はリフレッシュトークンで更新する。`data/` は権限 `0700` のディレクトリとし、他のプロセスと共有しない。再ログインするときは先に転送サービスを停止する。

## 起動と停止

既定の `INITIAL_SYNC=new` では、初回の走査で既存メールの UID 上限を記録し、それ以降の新着メールだけを転送する。既存メールも転送する場合は、初回起動前に `INITIAL_SYNC=all` を明示する。既存メールの一括転送は送信制限の対象となることがあるため、事前に [Exchange Online の送信制限](https://learn.microsoft.com/en-us/office365/servicedescriptions/exchange-online-service-description/exchange-online-limits) と転送先を確認する。

`INITIAL_SYNC` は初回の走査にのみ適用される。既に SQLite へ登録されたジョブや走査位置は、この設定を変更しても取り消されない。

ホストで実行する場合:

```sh
mise run transfer serve
```

コンテナで実行する場合は、ホストで `login` を済ませ、トークンと SQLite ファイルを置く `data/` をマウントする。実行 UID/GID をホストの所有者に合わせることで、トークンファイルの権限を緩めずに読み書きできる。

```sh
RUN_UID="$(id -u)" RUN_GID="$(id -g)" docker compose up -d --build
docker compose logs -f transfer
docker compose exec transfer /transfer status
docker compose down
```

ビルドには `CGO_ENABLED=0` を指定する。実行イメージは `scratch` をベースとし、転送バイナリと TLS 検証用の CA 証明書だけを配置する。コンテナの実行に Go、sqlc、River CLI、シェルは不要である。

## オプション

| 環境変数 | 既定値 | 内容 |
| --- | --- | --- |
| `MS_TENANT` | `common` | Microsoft のテナント |
| `OAUTH_REDIRECT_URI` | `http://127.0.0.1:51234` | 登録済みループバック URI |
| `IMAP_MAILBOX` | `INBOX` | 対象のフォルダー |
| `IMAP_ADDR` | `outlook.office365.com:993` | Microsoft の IMAP TLS エンドポイント |
| `SMTP_ADDR` | `smtp.office365.com:587` | Microsoft の SMTP STARTTLS エンドポイント（Outlook.com の場合は `smtp-mail.outlook.com:587` も指定可能） |
| `INITIAL_SYNC` | `new` | `new` は初回走査後のメールのみ、`all` は既存メールも転送 |
| `POLL_INTERVAL` | `1m` | メールボックスを確認する間隔 |
| `IMAP_SCAN_BATCH` | `200` | 1回の走査で調べる UID の範囲の幅 |
| `IO_TIMEOUT` | `1m` | ネットワーク操作のタイムアウト |
| `JOB_TIMEOUT` | `3m` | ジョブのタイムアウト（既定は `IO_TIMEOUT` の3倍） |
| `MAX_MESSAGE_BYTES` | `20971520` | 取得するメール原文の上限（バイト） |
| `DB_PATH` | `data/transfer.sqlite3` | SQLite の保存先 |
| `TOKEN_FILE` | `data/token.json` | トークンの保存先 |

コンテナでは `DB_PATH` と `TOKEN_FILE` はそれぞれ `/data/transfer.sqlite3` と `/data/token.json` になる。実行環境の環境変数は `.env` の値に優先する。

`.env` は `KEY=VALUE` 形式の設定ファイルとして読み込む。シェルのコマンドや変数展開は実行しない。

## 永続化と転送の保証

SQLite には River のジョブ、IMAP の UIDVALIDITY と UID、走査位置、転送結果を保存する。ジョブ登録と走査位置の更新は同じトランザクションで行う。ジョブ実行時に `BODY.PEEK[]` で対象メールを読み取り、SMTP で転送する。原文、件名、添付ファイルはアプリケーションの DB・ファイル・ログに保存しない。元のメールを既読にしたり削除したりする操作も行わない。

SMTP サーバーが受理した転送は SQLite に記録し、通常の再起動や再走査では再送を避ける。ただし、SMTP が受理してから DB の記録を確定するまでにプロセスが停止した場合、再試行によって同じメールを送る可能性がある（at-least-once）。元メールが削除された場合やサイズ上限を超えた場合、転送をスキップする。UIDVALIDITY が変わった場合は古い UID のジョブをスキップし、`INITIAL_SYNC` にかかわらず新しい UID の範囲を走査する。このとき、既に転送したメールが新しい UID を持つ場合は再送される可能性がある。

データベースは転送元、フォルダー、転送先との組み合わせに紐付ける。設定を変更して別の転送を始める場合には別の `DB_PATH` を使用する。1つのデータベースとトークンファイルに対して、サービスは1プロセスで運用する。SQLite ファイルとトークンは Git やコンテナイメージに含めない。

## ログ

運用ログには `slog` を使用する。取得・送信の失敗時には、ジョブ ID、UID、失敗した操作（`operation`）、理由（`reason`）を出力する。診断情報は既知の理由コードと数値に限定し、トークン、メール原文、サーバーの生応答は出力しない。

`docker compose logs -f transfer` で確認できる。

## 開発と検証

```sh
mise run generate                      # SQLC の Go コードを生成
mise run fmt:sql                       # SQL を整形し、SQLC の Go コードを再生成
mise run lint:sql                      # Sqruff と SQLC の生成結果を検査
mise run check                         # Go・SQL の lint、test、build、apoke
mise run apoke request /health --expect-status 200
mise run apoke request /status         # SQLite の転送状況を読み取る
mise exec -- river --help              # River の運用 CLI
mise run container:build
```

River のスキーマとアプリケーションのスキーマは、サービス起動時にマイグレーションする。テストでは合成メールと一時 SQLite を使用し、実アカウントへの接続や実メール送信は行わない。
