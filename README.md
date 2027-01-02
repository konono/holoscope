# holoscope
Export the hololive schedule to your calendar.

## 概要

holoscopeはhololiveの所属タレント(ホロメン)の予定をGoogle Calendarに登録し、Discordで通知してくれるアプリです。

動作環境は以下になります。
  - Python 3.13 (Linux/Mac、AWS Lambda)
  - [mise](https://mise.jdx.dev/) (uv をインストールし、Python と依存は uv が管理します)
  - terraform (AWS Lambda にデプロイする場合のみ)

### セットアップ

```
mise trust
mise install
cp config.toml.example config.toml   # 各項目を自分の値に書き換える
mise run test
mise run dry-run
```

| コマンド | 内容 |
|---|---|
| `mise run install` | 依存のインストール |
| `mise run test` | テスト |
| `mise run lint` | lint (ruff) |
| `mise run dry-run` | 予定を取得して表示するだけ。カレンダーや DynamoDB には書き込まない |
| `mise run dry-run --fallback` | ホロジュールが使えない時の代替取得 (各チャンネルのアップロード一覧) を試す |
| `mise run auth` | Google カレンダーの認証をやり直す。Google Cloud で取得した `credentials.json` が必要 |
| `mise run start` | 本番実行。Google Calendar と DynamoDB に書き込む (DynamoDB を使う場合は `AWS_PROFILE` を指定) |

### Web版 (開発中)

`web/` は、Google でログインして専用のカレンダーを作り、推しを Web で管理するためのアプリです (Go + Echo)。
Lambda 版とは独立していて、`holoscope/` のコードや設定には影響しません。推しの配信予定を、利用者ごとのカレンダーに登録し、Discord に通知します。
推しを保存した時、「今すぐ同期」を押した時、15分ごと (毎時0・15・30・45分) に同期します。同期は `web_runner/` が `holoscope/` のコードを使って行います。

YouTube API の利用枠 (1日10,000) を守るため、次のようにしています。

- 自動の同期は必ず最新の情報を取得し、全員で再利用する
- 手動の同期と推しの保存では、5分以内に取得した情報があれば再利用する。始められるのは1人1時間に10回まで
- 1日の消費が5,000を超えたら、手動の同期では新しく取得しない

カレンダーは `SYNC_THREADS` 人分 (初期値5、最大64) を同時に更新します。登録済みの予定を DB にキャッシュし、変更がある人だけ Google に接続します。キャッシュは1日に1回、手動の同期では毎回、Google から再取得します。

大人数での所要時間は偽の Google を相手に測れます。

```
uv run python tests/load_web_runner.py --users 1000 --threads 5
```

1. Lambda 版とは別の Google Cloud プロジェクトを作り、Google Calendar API を有効にする
2. 「ウェブ アプリケーション」の OAuth クライアントを作り、リダイレクト URI に `http://localhost:8080/auth/callback` を登録する
3. 次を実行し、`web/.env` にクライアント ID、シークレット、利用する人のメールアドレス、YouTube の API キーを書く

```
mise run web-init   # 暗号化キー入りの web/.env を作る
mise run web        # http://localhost:8080 で起動
mise run web-test   # テスト
mise run web-css    # 画面のスタイルを再ビルドする
```

#### ローカルのアプリを https://holosco.pe で試す (macOS)

公開した後と同じアドレスで、Google からの戻り先や HTTPS 専用の Cookie も含めて確かめられます。

1. OAuth クライアントのリダイレクト URI に `https://holosco.pe/auth/callback` を追加する
2. `mise run web` を止めて、`mise run web-https` を実行する (Google Chrome と Rust が必要。止めるには Ctrl+C)

専用の Chrome のウィンドウが開き、その中だけで `holosco.pe` がローカルのアプリにつながります。Mac の設定や、ふだんの Chrome には影響しません。データは `mise run web` と同じものを使います。生成したファイルは `web/data/https/` にあり、不要になったらフォルダごと削除します。ほかに残るのは、最初のビルドで使った Rust のライブラリのキャッシュ (`~/.cargo`) だけです。

HTTPS のプロキシには、[sptth](https://github.com/Jxck/sptth) にリダイレクトをそのままブラウザーへ返す修正 (`web/https/redirect.patch`) を当てて使います。

#### サーバーで動かす

Web と `web_runner/` を1つのコンテナで動かします。設定と秘密情報は環境変数 (`deploy_scripts/web/holoscope.env.example`)、データはボリューム `/data` だけです。
SQLite を使うため、同時に動かすコンテナは1つだけにしてください。

| 環境 | 使うファイル (`deploy_scripts/web/`) | 起動 |
|---|---|---|
| Podman + systemd (RHEL、Fedora など。Podman 5 以降) | `podman/` | `holoscopectl deploy` (下記) |
| Docker Compose | `compose.yaml` | `docker compose up -d --build` |
| Kubernetes | `kubernetes.yaml` | イメージをレジストリに置き、`kubectl apply -f kubernetes.yaml` |

Podman の場合は、サーバーの上で `holoscopectl` を使います。root ではないユーザーでログインし、`git` と Podman を入れておきます。最初に、次を実行します。

```
git clone https://github.com/konono/holoscope ~/gitrepo/holoscope
mkdir -p ~/.local/bin
# holoscopectl をインストールする。CPU が x86_64 なら arm64 を amd64 に変える
curl -fsSL https://github.com/konono/holoscope/releases/latest/download/holoscopectl_linux_arm64.tar.gz | tar xz -C ~/.local/bin holoscopectl
loginctl enable-linger                                          # ログアウトした後も実行し続ける
holoscopectl setup                                              # ~/.config/holoscope/holoscope.env を作る。値を書く
holoscopectl deploy                                             # ビルドして起動する
```

起動した後は次のコマンドを使います。別のマシンからは `ssh <サーバー> holoscopectl status` のように実行できます。

```
holoscopectl status            # バージョン、動いているコンテナ、利用者の数を表示する
holoscopectl deploy            # 設定を変えた後に、再起動する
holoscopectl backup            # データと設定をバックアップする
holoscopectl upgrade           # main の最新バージョンに更新する。holoscopectl も更新する
holoscopectl self-update       # holoscopectl だけを、最新のリリースに更新する。アプリは止まらない
holoscopectl restore <file>    # データをバックアップの内容に戻す。--settings で設定と秘密情報も戻す
holoscopectl rollback <file>   # アプリのバージョンとデータを、バックアップを作った時点に戻す
```

新しいバージョンは次の手順で公開します。アプリのコンテナと `holoscopectl` は同じバージョンになります。

1. `feat:` か `fix:` で始まる commit を main に入れる。release-please がリリース用の PR を作り、変更点をまとめる
2. その PR をマージする。CI が `holoscopectl` を GitHub Releases に、コンテナを `ghcr.io/konono/holoscope` に公開する

設定とデータは、サーバーの次の場所にあります。設定の原本はサーバーのファイルで、秘密情報を含むため、リポジトリには入れません。

| 内容 | 場所 | 用意のしかた |
|---|---|---|
| アプリの設定 | `~/.config/holoscope/holoscope.env` | `holoscopectl setup` がひな形を作る。値は自分で書く |
| Cloudflare Tunnel の設定 (使う場合だけ) | `~/.config/holoscope/tunnel.env` | `TUNNEL_TOKEN=...` の1行を自分で書く。トークンの取得方法は下の「Cloudflare Tunnel」 |
| データ (DB) | Podman のボリューム `holoscope-data` | アプリが作る |
| ソースコード | `~/gitrepo/holoscope` | `git clone` で取得し、`upgrade` が更新する |
| バックアップ (設定、データ、commit の番号) | `~/.local/share/holoscope/backups/` | `holoscopectl` が作る |

`holoscope.env` には次の値を書きます。すべての項目の説明はファイルの中にあります。

| 項目 | 入手先 |
|---|---|
| `GOOGLE_CLIENT_ID`、`GOOGLE_CLIENT_SECRET` | Google Cloud の「認証情報」で作った OAuth クライアント |
| `YOUTUBE_API_KEY` | Google Cloud の「認証情報」で作った API キー |
| `BASE_URL` | 公開する URL |
| `ADMIN_EMAILS`、`ALLOWED_EMAILS` | 管理者と、利用できる人のメールアドレス |
| `ENCRYPTION_KEY` | `setup` が自動で作る。失くすと保存した認証情報を復号できず、全員が Google への接続と Discord の登録をやり直すことになる |

設定を変える時は、サーバーのファイルを編集してから `holoscopectl deploy` を実行します。起動時に systemd がファイルを読み、コンテナに環境変数として渡します。開発用の `web/.env` はローカルのアプリだけが使い、サーバーには影響しません。

`upgrade`、`restore`、`rollback` は、先に今のデータをバックアップし、失敗したら元のバージョンとデータに自動で戻します。

バックアップはサーバーの `~/.local/share/holoscope/backups/` に保存します。サーバーの故障に備えて、定期的に別のマシンにも保存してください。

```
ssh <サーバー> holoscopectl backup - > backup.tar.gz
```

バックアップには **`ENCRYPTION_KEY` などの秘密情報と利用者の情報が含まれる**ので、他人に渡さず、不要になったら削除してください。自動では削除しません。退会した人の情報と、YouTube の数値 (規約により30日以内に削除が必要) も含まれるため、7日より前のものがあれば、バックアップの作成時に知らせます。

別のサーバーに移行する時は、今のサーバーを停止して最後のバックアップを作り、新しいサーバーで復元します。新しいサーバーでは先に上の手順を `loginctl enable-linger` まで済ませておきます。

```
ssh <移行元> holoscopectl stop - > backup.tar.gz
scp backup.tar.gz <移行先>:
ssh <移行先> holoscopectl restore --settings backup.tar.gz
```

`stop` で停止した holoscope は、サーバーを再起動しても起動しません。再開するには、移行先を停止してから `holoscopectl start` を実行します。両方を動かすと、通知が二重に届きます。

アプリのバージョンは commit で、DB のスキーマは別のバージョン番号で管理しています。更新後の最初の起動時に、アプリが未適用のマイグレーションを順に実行します。古いバージョンのアプリは新しいスキーマの DB では起動しないので、更新前に戻す時は、`upgrade` が最後に表示する `rollback` のコマンドを使います (更新後に増えたデータは失われます)。

`mise run web-image` で、ローカルでイメージをビルドして動作を確かめられます。

#### Cloudflare Tunnel

インターネットへの公開には HTTPS が必要です。Cloudflare Tunnel を使うと、サーバーのポートを開けずに公開できます。使うドメインは、先に Cloudflare に追加しておきます。

1. [Cloudflare の画面](https://dash.cloudflare.com/?to=/:account/tunnels)で Networking > Tunnels を開き、Create a tunnel でトンネルを作る。表示されるインストールコマンドは実行しない (`cloudflared` は holoscope と一緒にコンテナで動く)
2. `TUNNEL_TOKEN` を取得する。作ったトンネルを開き、Overview タブの Tunnel token からコピーする。`eyJ` で始まる長い文字列で、後から何度でもコピーできる
3. 同じトンネルの Routes タブで Add route > Published application を選び、公開するドメインと、Service URL に `http://holoscope:8080` を入力する
4. トークンをサーバーに置いて起動する
   - Podman: `~/.config/holoscope/tunnel.env` に `TUNNEL_TOKEN=<トークン>` と書き、`chmod 600` で自分だけが読めるようにしてから `holoscopectl deploy` を実行する
   - Compose: `deploy_scripts/web/.env` に書き、`docker compose --profile tunnel up -d --build` を実行する
5. Google Cloud の OAuth クライアントに、`<BASE_URL>/auth/callback` を登録する

`TUNNEL_TOKEN` を知っている人は、このトンネルを動かせます。リポジトリに入れたり、他人に渡したりしないでください。

公開をやめる時は、Podman では `tunnel.env` を削除し、サーバーで `holoscopectl deploy` を実行します。Compose では `docker compose --profile tunnel stop tunnel` を実行します。

#### 管理画面

`ADMIN_EMAILS` に書いた人がログインすると、`/admin` を使えます。ほかの人には表示されません。

- **概要:** 登録者数、同期の結果、YouTube の利用枠、最後のバックアップ。手動バックアップと、全ページに出すお知らせの編集もここで行う
- **利用者:** 検索、今すぐ同期、利用の停止と再開、削除 (本人の Google カレンダーは残る)
- **招待:** 再起動せずに、登録できる人を追加・取り消し

`ALLOWED_EMAILS` は管理者がいれば空でかまいません。ここに書いた人は画面からは取り消せません。

#### 配信の記録と数値

自動の同期のたびに、利用者がいなくても、全員分の配信を記録します。「配信中」(`/live`) と「統計」(`/stats`) の画面で使います。「統計」では、推しでないメンバーも一時的に追加して見られます。

- **配信 (`history`):** タイトル、配信者、出演者、予定の開始時刻、実際の開始時刻、終了の推定時刻 (`finished_at`)、配信時間 (`length`) を、ホロジュールの情報だけから記録する。保存期限はない。配信中だと1回でも確認できたものを、配信として数える
- **実際の開始と終了 (`exact_times`):** YouTube API の正確な時刻と、そこから決まる配信時間 (`length`)。「統計」ではこちらを優先する。`YOUTUBE_STATS_DAYS` 日の3分の2が過ぎたら自動で再取得して、保存し続ける。再取得できないまま期限が来たら削除し、代わりに `history` の推定値を使う。推定値は15分ごとの確認から求めるので、実際とは10分ほどずれることがある
- **視聴中の人数と登録者数 (`viewers`、`subscribers`):** YouTube API の値。`YOUTUBE_STATS_DAYS` 日 (初期値29) を過ぎたら削除する。バックアップには、その保存期間中に期限が来るものを含めない

YouTube の[規約](https://developers.google.com/youtube/terms/developer-policies)では、これらの数を30日を超えて保存することと、数を使ってチャンネルに順位を付けることが禁止されています。
`YOUTUBE_STATS_DAYS` は、Google の審査で長期の保存が認められてから延ばします。延ばす前に消えた分は戻りません。

利用を止めた人や同期の失敗が続く人の配信一覧は、更新できないまま22日たつと消します。期限の切れたログインの記録も、自動の同期の時に消します。

#### バックアップと異常通知

DB は1日1回、`BACKUP_DIR` (初期値は DB と同じ場所の `backups/`) にバックアップし、7日後に削除します。
ディスクの故障に備えるには、別のディスクやサーバーにもコピーしてください。`ENCRYPTION_KEY` がないと認証情報を復号できないため、鍵は別の場所に保管します。

復元する時は、アプリを止め、DB の `-wal` と `-shm` を消してから、バックアップを DB のファイル名でコピーします。

`ALERT_WEBHOOK_URL` を設定すると、次の異常と復旧を Discord に知らせます。

- ホロジュールから取得できない、または件数が激減した
- 自動の同期が2回続けて失敗した (半数以上の人で失敗した場合を含む)
- バックアップに失敗した

サーバーごと止まった場合は知らせられません。外部の監視サービスから `/healthz` を確認してください。

### アーキテクチャー

このアプリの構成要素は大まかに以下の3つです。
  - importer: youtubeの動画IDを取得してくる役割を持っています、デフォルトは[holodule](https://schedule.hololive.tv/simple)から取得してきます。
  - exporter: 受け取ったLiveEventオブジェクトを使って予定を作成します、デフォルトはgoogle calendarが指定されています。
  - core:　importer/exporterのプラグイン管理、動画IDを使って動画の詳細情報を取得し、LiveEventオブジェクトを生成する役割を持っています。

### ホロジュールが使えない時

接続エラー、0件、前回正常時の3割未満のいずれかになると Discord に異常を通知し、1時間に1回だけ、
各チャンネルの YouTube のアップロード一覧から3日以内の配信を探します (1回 約130ユニット)。
登録済みの配信は、ホロジュールに載っていなくても YouTube に直接問い合わせて追跡します。

### AWS Lambda へのデプロイ

```
export AWS_PROFILE=<profile>
mise run plan    # ビルドして、変更内容を表示 (何も変更しない)
mise run deploy  # 直前の plan の内容を適用
```

`config.toml` もパッケージに含まれるため、設定を変えた時も再デプロイが必要です。

### CI

- `ci.yml`: push と PR で lint とテストを実行
- `live.yml`: 毎週、実際のホロジュールと YouTube に対して通常取得と代替取得を dry-run
  (リポジトリの secret `YOUTUBE_API_KEY` が必要。カレンダー、DynamoDB、Discord には触らない)

### コラボの検出

推し以外の枠は、タイトルか概要欄に推しの YouTube ハンドル (`@OozoraSubaru` など) があればコラボとして扱います。
名前とチャンネル ID の対応は `holoscope/members.toml` にあります。新しいメンバーを推しにする場合はここに追記してください。
Web 版での期・ユニットの分け方とファンネームは `web/groups.go` にあります（なければ「そのほか」に並びます）。
推しマーク、色、誕生日、初配信日、タグ、公式ページは `web/profiles.go` にあります（なければ、その項目だけ表示しません）。

### configuration

以下はconfigurationサンプル
```
[general]
loglevel = "INFO"　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　 # loglevel - 変更不要
logdir = "log"　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　 # logを出力するディレクトリ - 変更不要
logfile = "holoscope.log"            # logfile名 -  変更不要
importer_plugin = "holodule"　　　　　　　　　　　　　　　　 #　import_pluginの指定(現在はholoduleのみ) - 変更不要
exporter_plugin = "google_calendar"  #　exporter_pluginの指定(現在はgoogle_calendarのみ) - 変更不要

[google_calendar]
calendar_id = "YOUR CALENDAR ID"     # google calendar id(e.x xxx@group.calendar.google.com) - 要変更

[holodule]
holomenbers = ['猫又おかゆ', 'さくらみこ', '桃鈴ねね']       # 予定を取得したいホロメンを正式名称で記述　 - 要変更
holodule_url = 'https://schedule.hololive.tv/simple'  # holoduleのURLを記載　　- 変更不要

[youtube]
api_key = "YOUR YOUTUBE API KEY"　# YoutubeのAPI　KEY - 要変更

# Discordに通知する場合記述 (チャンネル設定 > 連携サービス > ウェブフック で取得したURL)
[discord]
webhook_url = "YOUR DISCORD WEBHOOK URL"
# alert_webhook_url = "..."  # 異常通知だけ別のチャンネルに送る場合

# Googleの認証情報と状態をDynamoDBに保存する場合記述 (AWS Lambdaでは必須)
# AWSの認証情報は書かない。Lambdaでは実行ロール、ローカルではAWS_PROFILEを使う
[aws]
dynamodb_table = 'holoscope'　　　　　　　　　　　　　　　　　　　　　　　　　　　　　　#　　　dynamodbのtable名　　- 変更不要
dynamodb_hash_key_name = 'hashKey'         #　　　dynamodbのhash key　　- 変更不要
```
