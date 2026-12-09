# outlook-transfer

Microsoft 365 / Outlook.com のメールを IMAP4 と SMTP AUTH（OAuth 2.0）で転送するサービス。

[![CI](https://github.com/YukiYuigishi/outlook-transfer/actions/workflows/ci.yaml/badge.svg?branch=main)](https://github.com/YukiYuigishi/outlook-transfer/actions/workflows/ci.yaml)

## Usage

[セットアップ](docs/setup.md)の手順で認証と初期設定を行う。

```sh
docker compose pull
docker compose up -d --no-build
```

## Documentation

- [セットアップ](docs/setup.md)
- [設定リファレンス](docs/configuration.md)
- [運用](docs/operations.md)
- [開発](docs/development.md)
