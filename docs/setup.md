# Setup

## Requirements

- IMAP と SMTP AUTH の利用が許可された Microsoft 365 または Outlook.com アカウント
- 対象アカウントで利用を許可された Microsoft Entra のアプリ登録
- [mise](https://mise.jdx.dev/) 2026.12.5 以上
- Docker と Docker Compose（コンテナで運用する場合）

## Microsoft Entra

認証には利用者自身のメールボックスへのアクセスを許可されたパブリッククライアントを使用する。[Microsoft Entra のアプリ登録](https://learn.microsoft.com/en-us/entra/identity-platform/quickstart-register-app)でアカウント種別とリダイレクト URI を設定し、登録内容に合った `MS_TENANT` を指定する。

認可コードフローには PKCE を使用し、`IMAP.AccessAsUser.All`、`SMTP.Send` と `offline_access` のスコープを要求する。クライアントシークレットやアプリケーション権限は使用しない。[Exchange の OAuth 認証](https://learn.microsoft.com/en-us/exchange/client-developer/legacy-protocols/how-to-authenticate-an-imap-pop-smtp-application-by-using-oauth) を参照し、組織のアカウントでは管理者が許可した範囲で利用する。

リダイレクト URI は既定で `http://127.0.0.1:51234`。アプリ登録と `OAUTH_REDIRECT_URI` を一致させる。登録時の制約は [Microsoft のループバック URI の説明](https://learn.microsoft.com/en-us/entra/identity-platform/reply-url#prefer-127001-over-localhost) を参照する。

## Authorization

```sh
git clone https://github.com/YukiYuigishi/outlook-transfer.git
cd outlook-transfer
mise install --locked
test -f .env || cp .env.template .env
```

`.env` の `CLIENT_ID`、`FORWARD_FROM_EMAIL`、`FORWARD_TO_EMAIL` を設定する。転送先には許可された宛先を指定する。その他の項目は [設定リファレンス](configuration.md) を参照する。

```sh
mise run transfer login
```

表示された URL を同じ端末のブラウザで開き、認可する。コールバックを IPv4 ループバックアドレスで受け取るため、ブラウザを利用できるホスト上で実行する。認可に成功すると、既定では `data/token.json` にトークンが保存される。別のホストで運用する場合は [データの移行](operations.md#persistent-data) を参照する。

## Container identity

Compose は `./data` をコンテナの `/data` に bind mount する。トークンを保存するディレクトリはモード `0700`、トークンファイルは `0600` である。コンテナの実行ユーザーから読み書きできるよう、マウントの UID/GID マッピングに従って `.env` の `RUN_UID` と `RUN_GID` を設定する。

- 通常の Linux Docker（ユーザー名前空間のリマップなし）では、`data` の所有者の数値 UID/GID を指定する。
- rootless Docker で `data` が Docker デーモンの実行ユーザーの所有物なら、コンテナ内の `0:0` がそのユーザーに対応する。`RUN_UID=0`、`RUN_GID=0` を指定する。ホストの root 権限で実行する設定ではない。

[Docker の UID/GID マッピング](https://docs.docker.com/engine/security/rootless/uid-gid-mapping/)を参照。コンテナから既にアクセスできる環境では両変数を省略できる。ファイルのパーミッションを緩める必要はない。

## Run

```sh
docker compose pull
docker compose up -d --no-build
```

ビルド済みのイメージを使用する。既定のイメージタグは `main` であり、[設定リファレンス](configuration.md#container-images)で別のタグを選べる。

ソースからビルドする場合は `docker compose up -d --build`、ホスト上で直接実行する場合は `mise run transfer serve` を使用する。

既定では初回の走査後に受信したメールのみを転送する。起動後の確認、更新、再認可については [運用](operations.md) を参照する。
