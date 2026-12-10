# kiiteru

ListenBrainz互換の、軽量なスクロブル(再生履歴)サーバーです。ListenBrainzのAPIをそのまま話すので、既存のクライアントはサーバーURLを差し替えるだけで使えます。曲のメタデータはMusicBrainz(必要に応じてListenBrainz)から取得します。

個人の趣味で作っているプロジェクトです。サポートや稼働の保証はありません。MetaBrainz Foundationの公式サービスではありません。

## 特徴

- Go製の単一バイナリ + SQLite。コンテナイメージは約22MB。
- ListenBrainz互換API: `submit-listens`(single / import / playing_now)、`validate-token`、`user/{name}/listens`・`listen-count`・`playing-now`、`delete-listen`。
- MusicBrainzへのマッチングはバックグラウンドで行い、投稿はブロックしません(1 req/sを守り、混雑時は自動で待ちます)。`mbid_mapping`は取得時に付与されます。
- 公開プロフィールページ(再生履歴、再生中、ジャケット表示)と、利用上の注意をまとめた`/about`(このサイトについて)ページ。
- 「MetaBrainzでログイン」(OAuth2)。パスワードは持ちません。ログイン後に、トークンの表示・コピー・再生成ができます。
- ListenBrainzのエクスポート(ZIP / jsonl)の取り込み。
- 乱用対策: IP / トークン別レート制限、1日あたりの投稿上限、ユーザー数の上限。

## メタデータの取得順

1. クライアントが送った`recording_mbid`
2. ISRCでのMusicBrainz検索
3. ListenBrainzのメタデータ照合(`LB_TOKEN`設定時のみ)
4. MusicBrainzのテキスト検索(表記ゆれを正規化して段階的に検索)
5. 見つからない曲のジャケットだけ、iTunes Search APIで補完(MBIDは付きません)

曲名とアーティスト名は、これらの外部サービスに送られます。

## 動かし方

```sh
cp .env.example .env   # 値を編集
docker compose up -d --build
```

`KIITERU_PORT`(既定8080)で待ち受けます。データは名前付きボリューム`/data`のSQLiteに保存されます。HTTPSはリバースプロキシ(CloudflareやCaddyなど)で終端してください。

「MetaBrainzでログイン」を使うには、[MetaBrainzでアプリケーションを登録](https://metabrainz.org/profile/applications)し、リダイレクトURIに`<KIITERU_BASE_URL>/auth/callback`を設定します。ログインなしで使う場合は、コマンドでユーザーを作ります。

```sh
docker compose exec kiiteru /kiiteru adduser NAME   # トークンが表示されます
```

クライアント側は、ListenBrainzのサーバーURLを`https://<あなたのサーバー>/`に、トークンを発行されたものに設定します。

## 設定(環境変数)

| 変数 | 既定値 | 説明 |
|---|---|---|
| `KIITERU_MB_UA` | (必須) | MusicBrainz用User-Agent(連絡先を含める) |
| `KIITERU_BASE_URL` | | 公開URL。OAuthのリダイレクトに使用 |
| `MB_OAUTH_CLIENT_ID` / `_SECRET` | | MetaBrainzログイン用 |
| `KIITERU_SIGNUP` | `closed` | `open`で誰でも登録可 |
| `KIITERU_MAX_USERS` | `0` | ユーザー数の上限(0は無制限) |
| `KIITERU_DAILY_LIMIT` | `20000` | 1ユーザー1日あたりの投稿上限 |
| `KIITERU_MB_QUEUE_PER_USER` | `500` | MusicBrainz照合待ちの上限(ユーザーごと) |
| `KIITERU_IMPORT_MAX_MB` | `100` | インポートの最大サイズ |
| `LB_TOKEN` | | ListenBrainzトークン(任意) |
| `KIITERU_ITUNES` | `on` | `off`でiTunesのジャケット補完を無効化 |
| `KIITERU_ITUNES_COUNTRY` | `JP` | iTunesのストア国 |
| `KIITERU_DB` / `KIITERU_ADDR` | `kiiteru.db` / `:8080` | DBパスと待ち受けアドレス |

## 開発

```sh
go test ./...
go run .
```

`web/`のフロントエンド(`/`、`/u/{user}`、`/settings`、`/about`)は`go:embed`で埋め込まれます。アセットのパスはハッシュ付きで、長期キャッシュされます。

## 注意

- 再生履歴とプロフィールは公開情報として扱われます。運営者向けの注意書き(趣味プロジェクトである旨、外部サービスへ送られる情報)は`web/index.html`の`#about`にあります。公開時は、自分の運用に合わせて書き換えてください。
- 秘密情報(`.env`、トークン、DB)はコミットしないでください。`.gitignore`で除外済みです。

## ライセンス

MIT License(`LICENSE`を参照)。
