# LL-HLS 配信実験環境

FFmpeg が生成する時刻入りテスト映像を RTSP で MediaMTX に送り、LL-HLS と静止画（`live.jpg`）を
Go 製 LiveServer 経由で同一オリジン配信する、Docker Compose の実験環境です。
仕様は [CLAUDE.md](CLAUDE.md)、試験結果と観察値は [docs/experiments.md](docs/experiments.md) を参照してください。

## 比較実験について

このリポジトリは、合格ライン（判定条件）を中心に据えた指示で ChatGPT と Claude Code が作った版です。
同じ LL-HLS テスト環境を、日本的な普通の仕様書（概要・構成・画面・機能・API・非機能要件）だけで Claude Code に作らせた版が [ll-hls-tests-ja](https://github.com/kuny/ll-hls-tests-ja) です。
仕様の形でエージェントの探査と判定がどう変わるかを比べるための対になっています。

## 使い方

```sh
make up      # docker compose up -d --build
open http://127.0.0.1:8080/
make smoke   # 起動済み環境で API・JPEG・HLS・停止再開を確認
make test    # Go 単体テスト（-race）を固定バージョンの Go コンテナで実行
make logs    # ログ追跡
make ps      # コンテナと liveserver 内のプロセス（FFmpeg の有無・CPU/RSS）
make down    # 停止（子プロセスは B → A の順に回収される）
```

### LAN の他端末から使う

既定ではこの Mac（`127.0.0.1:8080`）からのみ開ける。他の端末から使う場合は `.env` に次を書いて `make up`:

```sh
LISTEN_HOST=0.0.0.0
```

他端末から `http://<Mac の IP>:8080/` を開く（IP は `ipconfig getifaddr en0` で確認）。戻すときは行を消すか `127.0.0.1` にして `make up`。

- 認証はないため、同じネットワークの誰でも実験の ON/OFF と視聴ができる。信頼できるネットワークでのみ使うこと。
- 操作 API の同一オリジン検査は IP でアクセスしても機能する（ページと同じ `http://<IP>:8080` からの操作は許可、他オリジンは 403）。
- macOS のファイアウォールが Docker への着信許可を求めることがある。
- iPhone/iPad の Safari はネイティブ HLS 再生になり、HTTP では低遅延にならない可能性がある（未検証）。
- MediaMTX の RTSP/HLS ポートは引き続きホストへ公開されない。

画面操作:

0. **キーフレーム**（右上、1〜10 秒）… FFmpeg A のキーフレーム間隔。実験 OFF の間だけ選べ、次の ON から反映（GOP = 秒 × fps、シーンカットによる追加キーフレームなし）。実カメラの 1 秒・5 秒 GOP の比較用。
1. 実験トグル **ON** … FFmpeg A/B を起動。Running になるまで静止画のみ更新（自動再生しない）。
2. **▶ 再生** … Running かつ LL-HLS 準備完了で有効。`/hls/test/index.m3u8` を Video.js で再生。
3. **静止画に戻る** … プレイヤーを破棄して HLS 取得を止める。配信元と JPEG 更新は継続。
4. 実験トグル **OFF** … プレイヤーを破棄して静止画へ戻し、FFmpeg A/B を停止。最後の JPEG を「停止中」表示で残す。
5. エラー時は状態が `error`、トグルは OFF に戻る。トグルを ON にすると明示的な再試行になる（自動再起動はしない）。

## 構成

```mermaid
flowchart LR
    subgraph LS["liveserver (Go + FFmpeg)"]
        Go["LiveServer :8080"]
        A["FFmpeg A testsrc2+drawtext → H.264"]
        B["FFmpeg B RTSP → JPEG"]
        Go -. "起動・停止" .-> A & B
        B -- "/data/live.jpg (atomic)" --> Go
    end
    subgraph MTX["mediamtx (内部ネットワークのみ)"]
        RTSP["RTSP :8554 /test"] --> HLS["LL-HLS :8888 /test/"]
    end
    A -- "RTSP/TCP publish" --> RTSP
    RTSP -- "RTSP/TCP read" --> B
    HLS -- "HTTP" --> Go
    Go -- "127.0.0.1:8080" --> Browser["ブラウザ / Video.js"]
```

| パス | 内容 |
|---|---|
| `GET /` | プレイヤー画面 |
| `GET /live.jpg` | 最新 JPEG（無ければ待機用 JPEG）。`X-Snapshot-Source: live/placeholder`、`X-Snapshot-Updated-At`（ファイル mtime） |
| `GET/HEAD /hls/test/<file>` | MediaMTX `http://mediamtx:8888/test/<file>` へのリバースプロキシ。Running 以外は 503 |
| `GET /api/experiment` | 実験状態 |
| `PUT /api/experiment` | `{"enabled": true\|false, "keyframeIntervalSec": 1〜10（任意）}` 目標状態の変更（変化あり 202 / 冪等で変化なし 200）。目標 ON のまま別の間隔は 409、範囲外・非整数は 400 |
| `GET /healthz` | LiveServer 自身の疎通 |
| `GET /static/...` | app.js / style.css / Video.js（コンテナから配信。外部 CDN 不使用） |

ディレクトリ:

```
compose.yaml / Makefile / .env.example
mediamtx/mediamtx.yml          MediaMTX 最小設定
liveserver/
  Dockerfile                   node(Video.js) → golang → debian:trixie-slim の多段ビルド
  cmd/liveserver/main.go       設定検証・FFmpeg コマンド・preflight・配線・シグナル処理
  internal/experiment/         状態機械・プロセス管理（manager.go）、実測プローブ、exec ランナー
  internal/proxy/              LL-HLS リバースプロキシ
  internal/api/                ルーティング・状態 API・JPEG 配信
  web/                         index.html, static/app.js, static/style.css
  vendor/package*.json         Video.js の固定（npm ci）
scripts/smoke-test.sh          受け入れテストの自動部分
docs/experiments.md            試験記録・観察値・未確認事項
```

## 採用バージョン（2026-12-16 時点で検証）

| 項目 | バージョン / 固定方法 |
|---|---|
| MediaMTX | **v1.22.1**（`bluenviron/mediamtx:1.22.1@sha256:6f34ff2c…`、linux/arm64） |
| Go | **1.27.4**（`golang:1.27.4-trixie@sha256:02658117…`）。標準ライブラリのみ、外部依存なし |
| FFmpeg | **7.1.6-0+deb13u1**（Debian 13 trixie パッケージ。`debian:trixie-slim@sha256:8aa5a7bf…`） |
| フォント / TZ | fonts-dejavu-core（DejaVuSans.ttf）、tzdata、`TZ=Asia/Tokyo` |
| Video.js | **8.24.2**（同梱 VHS **3.17.5**）。`liveserver/vendor/package-lock.json` で固定 |
| Node（ビルド時のみ） | 24.24.0（`node:24-trixie-slim@sha256:dba4ec11…`） |

- すべて linux/arm64 ネイティブ（Apple Silicon の Docker Desktop で検証、amd64 エミュレーション不使用）。Raspberry Pi 5 でも同じイメージ構成で動く想定（未検証）。
- FFmpeg は Debian パッケージのため、ベースイメージのダイジェストを固定しても `apt-get` 時点のリポジトリで版が変わり得る。ビルドログ先頭の `ffmpeg version` を確認すること。
- Video.js は v10 系も公開されているが、仕様の参照先である VHS（`@videojs/http-streaming`）を同梱する 8.x 系を採用。LL-HLS のオプション名は VHS 3.x の `html5.vhs.llhls`（既定 true）で、旧 VHS 2.x の `experimentalLLHLS` ではない（同梱コードで確認）。

## 設定

`LISTEN_HOST`（既定 `127.0.0.1`）はホスト側の公開アドレス（上記「LAN の他端末から使う」）。

固定値（API・環境変数から変更不可）: RTSP `rtsp://mediamtx:8554/test`、HLS 上流 `http://mediamtx:8888`、JPEG `/data/live.jpg`、FFmpeg パス、フォント、listen `:8080`。

`.env`（`.env.example` をコピー）で変更可能な値。範囲外・非整数なら LiveServer は起動しない。

| 変数 | 既定 | 範囲 |
|---|---|---|
| VIDEO_WIDTH / VIDEO_HEIGHT | 1280 / 720 | 160–3840 / 120–2160、偶数 |
| VIDEO_FPS | 30 | 1–60 |
| KEYFRAME_INTERVAL_SEC | 1 | 1–10 秒。キーフレーム間隔の**既定値**（画面・API で開始ごとに変更可）。旧 `VIDEO_GOP` は廃止 |
| SNAPSHOT_INTERVAL_SEC | 1 | 1–60 |
| START_TIMEOUT_SEC | 30 | 5–300 |
| STOP_GRACE_SEC | 5 | 1–30 |
| HLS_PROXY_TIMEOUT_SEC | 20 | 5–120 |

キーフレーム間隔だけはコンテナを再作成せずに試せるよう、画面（API）から開始ごとに選ぶ。MediaMTX のセグメントはキーフレームでしか切れないため、5 秒 GOP では `hlsSegmentDuration: 1s` のままでもセグメントは 5 秒（`#EXT-X-TARGETDURATION:5`）になる。パートは 200ms のまま。

HLS のセグメント・パート長は `mediamtx/mediamtx.yml`（`hlsSegmentDuration: 1s` / `hlsPartDuration: 200ms` / `hlsSegmentCount: 7`）で変更する。

### MediaMTX 設定（v1.22.1 で確認した事項）

- 既定では RTMP / WebRTC / SRT / **MoQ** のリスナーが有効なので明示的に無効化。起動ログで RTSP(TCP) と HLS のみが listen することを確認済み。
- `rtspTransports: [tcp]`、`hlsAlwaysRemux: true`、`hlsVariant: lowLatency`。`all_others` を定義しないため `test` 以外のパスは拒否される。
- RTSP/HLS ポートはホストへ公開しない。`media` ネットワークは `internal: true`（外部への経路なし）で、liveserver のみが接続する。

## 実装上の選択（仕様で未確定だった点）

- **エラー後の目標状態**: 異常時は子プロセスを回収して `state=error` にし、`enabled` を `false` に戻す。トグル ON（`PUT {"enabled":true}`）を「明示的な再試行」とし、自動再起動を防ぐと同時に PUT の冪等性を保つ。OFF はエラー表示を解除して `stopped` へ。
- **準備完了の判定**: ① RTSP `DESCRIBE` が 200（publisher 存在。TCP 接続不可と 404 を区別）→ FFmpeg B 起動、② `live.jpg` の mtime がセッション開始より新しい、③ メディアプレイリストに `#EXT-X-PART:` がある、④ A/B が生存、のすべてで Running。前回の JPEG は判定に使わない。
- **FFmpeg B の再試行**: 起動中のみ、初回 JPEG 前の異常終了に限り最大 3 回（1 秒間隔）。Running 中の異常は再試行せず Error。
- **Running 中の監視**: A/B の終了、JPEG 更新停止（`max(10s, 5×間隔)`）、LL-HLS 確認失敗の 10 秒継続で Error。
- **停止**: B → A の順に SIGTERM、`STOP_GRACE_SEC` で SIGKILL、必ず Wait。SIGTERM（`docker compose stop/down`）でも同じ手順で回収してから終了。Compose の `init: true`（docker-init）が PID 1。
- **HLS プロキシ**: 上流固定。ファイル名は `^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$` のみ許可、エスケープ済みパスは拒否。`Accept-Encoding`/`Cookie`/`Authorization` は上流へ送らない、`Access-Control-*`/`Set-Cookie` はブラウザへ返さない、全レスポンス `Cache-Control: no-store`（再起動で同名セグメントが現れても古いキャッシュを使わない）、`FlushInterval: -1`（即時フラッシュ）。1 要求の上限 20 秒（LL-HLS のブロッキングリロードは仕様上ターゲット長 1s の 3 倍程度で返るため十分な余裕。実測は 0.3〜0.9 秒）。
- **MediaMTX の cookieCheck**: v1.22.1 は `index.m3u8` に `302 → ?cookieCheck=1` と `Set-Cookie` を返す。プロキシは `Location` を `/hls/test/...` に変換し、Cookie は双方向に遮断するため、MediaMTX は `?session=` クエリでセッションを維持する（実測で確認）。
- **同一オリジン制限**: `PUT` は Go 1.25+ の `http.CrossOriginProtection`（`Sec-Fetch-Site` / `Origin` 検査）に加え `Content-Type: application/json` 必須・未知フィールド拒否・本文 1KB 上限。CORS ヘッダーは返さない。
- **コンテナ**: liveserver は非 root（uid 10001）、`read_only`、`cap_drop: ALL`、`no-new-privileges`。`/data` は名前付きボリューム `snapshots`（最後の JPEG を再作成後も保持）。

## 既知の制約

- MediaMTX v1.22.1 は HLS セグメントへの `Range` 要求に 206 を返さず全体を 200 で返す（プロキシは Range を転送している。単体テストで確認）。
- 画面上の時刻は秒単位。サブ秒の遅延測定には別途ミリ秒表示・時計同期の検討が必要。
- Video.js の liveTracker はシーク可能範囲が約 7 秒と狭いため追跡状態にならない。画面の「最新 PART との差」はプレイリスト上の最新 PART 終端と `currentTime()` の差で、真のエンドツーエンド遅延ではない。
- Safari / iOS および HTTPS（Apple 環境の LL-HLS）は未検証（別実験として扱う）。
- Video.js 8.24.2（VHS 3.17.5）は作成途中のセグメントの長さを TARGETDURATION とみなすため、GOP が長いと LL-HLS の再生開始位置が実在する最新 PART より先になり、さらに GOP 途中の PART から始めてデコードできず、code 3 で失敗する（補正なしでは 5 秒 GOP で 4/12）。プレイヤー側で「最新セグメント先頭（キーフレーム）から開始 → 初回フレーム後にバッファ内のライブ端へ進める」補正を入れて回避している（5 秒 15/15・10 秒 7/7 成功、初回フレーム約 0.3 秒）。初回フレーム前のエラーは最大 3 回自動再試行する。詳細は docs/experiments.md。
- Web ファイルはイメージに焼き込むため、画面を変更したら `make up` で再ビルドが必要。
