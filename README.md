# outlook-transfer

Microsoft 365 / Outlook.com のメールを IMAP4 と SMTP AUTH（OAuth 2.0）で転送するサービス。元のメールは `.eml` 添付として転送され、本文はローカルに保存しない。River、SQLite、Go（CGO 無効）を使用する。

## Setup

```sh
mise install
test -f .env || cp .env.template .env
```

`.env` に次の値を設定する。その他の設定は [.env.template](.env.template) を参照。

- `CLIENT_ID`: 利用を許可された Microsoft Entra パブリッククライアントのアプリケーション ID
- `FORWARD_FROM_EMAIL`: 転送元のメールアドレス
- `FORWARD_TO_EMAIL`: 転送先のメールアドレス

アプリ登録には [IMAP・SMTP の委任権限](https://learn.microsoft.com/en-us/exchange/client-developer/legacy-protocols/how-to-authenticate-an-imap-pop-smtp-application-by-using-oauth) とリダイレクト URI（既定 `http://127.0.0.1:51234`）が必要。

```sh
mise run transfer login
```

表示された URL で認可する。トークンは `data/token.json`（`0600`）に保存される。`data/` の権限は `0700`。再ログイン前にサービスを停止する。

## Run

```sh
RUN_UID="$(id -u)" RUN_GID="$(id -g)" docker compose up -d --build
docker compose logs -f transfer
docker compose exec transfer /transfer status
```

ホストで実行する場合は `mise run transfer serve`。

- 既定の `INITIAL_SYNC=new` は初回走査後の新着メールのみ。`all` の明示指定で既存メールも対象になる。既存キューは設定変更では取り消されない。
- `data/` に SQLite とトークンを永続化する。1 DB・1 トークンファイルにつき1プロセスで運用する。
- SMTP 受理後に DB を更新するため、障害時や UIDVALIDITY の変更時には再送される可能性がある。

DEBUG ログ: `LOG_LEVEL=debug` を設定する。本文・認証情報・生のサーバー応答はログに含めない。

## Development

```sh
mise run check
mise run fmt:sql
mise run apoke request /health --expect-status 200
mise run apoke request /status
```
