# outlook-transfer

Microsoft 365 / Outlook.com のメールを IMAP4 と SMTP AUTH（OAuth 2.0）で転送するサービス。本文はローカルに保存しない。

[![CI](https://github.com/YukiYuigishi/outlook-transfer/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/YukiYuigishi/outlook-transfer/actions/workflows/ci.yaml)

## Quick start

[Microsoft Entra のアプリ登録](docs/setup.md#microsoft-entra)、mise、Docker Compose を用意する。

```sh
git clone https://github.com/YukiYuigishi/outlook-transfer.git
cd outlook-transfer
mise install --locked
test -f .env || cp .env.template .env
```

`.env` の `CLIENT_ID`、`FORWARD_FROM_EMAIL`、`FORWARD_TO_EMAIL` を設定する。必要に応じて [UID/GID](docs/setup.md#container-identity) も設定する。ログイン時は表示された URL を同じ端末のブラウザで開いて認可する。

```sh
mise run transfer login
docker compose pull
docker compose up -d --no-build
```

起動後の状態確認は `docker compose exec transfer /transfer status`。

## Documentation

- [セットアップ](docs/setup.md)
- [設定リファレンス](docs/configuration.md)
- [運用](docs/operations.md)
- [開発](docs/development.md)
