# outlook-transfer

Microsoft 365 / Outlook.com のメールを IMAP4 と SMTP AUTH（OAuth 2.0）で転送するサービス。元のメールは `.eml` 添付として転送され、本文はローカルに保存しない。

## Setup

```sh
mise install
test -f .env || cp .env.template .env
```

`.env` を [設定リファレンス](docs/configuration.md) に従って編集する。

```sh
mise run transfer login
```

表示された URL で認可する。

## Run

```sh
RUN_UID="$(id -u)" RUN_GID="$(id -g)" docker compose up -d --build
docker compose logs -f transfer
docker compose exec transfer /transfer status
```

ホストで実行する場合は `mise run transfer serve`。

既定では新着メールのみを転送する。

## Development

```sh
mise run check
mise run fmt:sql
mise run apoke request /health --expect-status 200
mise run apoke request /status
```
