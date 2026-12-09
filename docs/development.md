# Development

## Checks

```sh
mise install --locked
mise run check
```

Go のテスト、go vet、Staticcheck、SQL lint、sqlc の生成結果、jactionlint、pinact、mise lockfile、apoke によるローカルハンドラーの確認を実行する。チェックに実際の Microsoft アカウントやメールは不要。開発ツールは使用するタスクに応じてインストールされる。

```sh
mise run generate
mise run fmt:sql
mise run fmt:ci
```

`fmt:ci` は GitHub Actions の参照をコミット SHA に固定する。ツールのバージョンを `mise.toml` で変更した場合は `mise lock` を実行し、更新された `mise.lock` を同じコミットに含める。

Dependabot は Go Modules、GitHub Actions、Docker の依存関係を更新する PR を週次で作成する。Go のバージョンを変更するときは `go.mod`、`Dockerfile`、`mise.toml` と `mise.lock` を揃える。

## Release

PR ではチェックとコンテナのビルド・起動確認を実行し、イメージの公開はしない。`main` とバージョンタグへの push では、チェックに成功した場合に amd64/arm64 イメージを GHCR に公開する。

バージョンをリリースするには `vX.Y.Z` 形式の Git タグを付けて push する。使用できるイメージタグは [設定リファレンス](configuration.md#container-images) を参照する。

## Bug reports

不具合を報告する際は、使用したバージョン、OS・実行環境、再現手順、該当するログを記載する。認証情報、トークンファイル、メール本文や添付ファイルは報告に含めない。
