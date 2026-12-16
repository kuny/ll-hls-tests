# LL-HLS 配信実験環境 — AI実装指示書

## 1. 目的

既存のカメラ配信システムから独立した、再現可能なLL-HLS実験環境をDocker Composeで構築する。

実機カメラの代わりにFFmpegが時刻入りのテスト映像をリアルタイム生成し、RTSPでMediaMTXへ配信する。別のFFmpegがMediaMTXの同じRTSPストリームを読み取り、定期的に静止画 `live.jpg` を生成する。Go製LiveServerを単一のHTTP入口にし、静止画の配信、MediaMTXのLL-HLSへのリバースプロキシ、実験開始・停止APIを提供する。

ブラウザではVideo.jsを使用し、初期表示は静止画とする。ユーザーが再生するとLL-HLSへ切り替える。

本開発の目的は製品化ではなく、LL-HLSの動作、遅延、停止・再開時の挙動を調査すること。既存業務システムの変更は一切行わない。

## 2. システム構成

```mermaid
flowchart LR
    subgraph Docker["Docker Compose"]
        subgraph LS["liveserver コンテナ"]
            Go["LiveServer (Go)"]
            Pub["FFmpeg A: テスト映像生成"]
            Snap["FFmpeg B: RTSP静止画取得"]
            JPG["live.jpg"]
            Go -. "起動・停止" .-> Pub
            Go -. "起動・停止" .-> Snap
            Snap --> JPG
            JPG --> Go
        end
        subgraph MTX["mediamtx コンテナ"]
            RTSP["RTSP :8554 /test"]
            HLS["LL-HLS :8888 /test/"]
            RTSP --> HLS
        end
        Pub -- "RTSP publish / TCP" --> RTSP
        RTSP -- "RTSP read / TCP" --> Snap
        HLS -- "HTTP: playlist / segment / part" --> Go
    end
    Go -- "同一オリジン HTTP :8080" --> Browser["ブラウザ / Video.js"]
    Browser -. "実験開始・停止 API" .-> Go
```

### コンポーネント

| 名前 | 役割 |
|---|---|
| FFmpeg A | テスト映像を生成し、RTSPでMediaMTXへpublish |
| MediaMTX | RTSPの受信・配信とLL-HLSへのremux |
| FFmpeg B | MediaMTXからRTSPで映像をreadし、JPEGへ変換 |
| LiveServer | FFmpegプロセス制御、JPEG配信、LL-HLSリバースプロキシ、静的ファイル配信、状態API |
| Video.js | LL-HLSプレイヤー |
| Docker Compose | 実験環境の再現性とネットワークの隔離 |

重要: FFmpeg Bの入力は必ず `rtsp://mediamtx:8554/test` とする。FFmpeg Aの出力ファイル、別のテスト映像、HLS URL、HTTPスナップショットから静止画を生成してはならない。静止画とLL-HLSは、同一のMediaMTX RTSPストリームを情報源とする。

初期案ではGoと二つのFFmpegプロセスをliveserverコンテナ内に配置する。FFmpeg A/Bは独立したOSプロセスとし、Goが直接管理する。DockerソケットのマウントやDocker CLIの呼び出しは不要とする。

## 3. 技術と実験パラメータ

| 項目 | 初期値 |
|---|---|
| MediaMTX | v1.22.1 |
| FFmpeg | drawtext、libx264、RTSP、image2が利用可能な固定バージョン |
| Go | 安定版を固定 |
| Video.js | LL-HLS対応を確認したバージョンを固定 |
| 映像 | testsrc2、1280×720、30fps |
| 映像コーデック | H.264 / yuv420p |
| GOP | 30フレーム（1秒間隔のキーフレーム） |
| 音声 | なし（初期実験では不要） |
| RTSP transport | TCP（送信・受信ともに） |
| HLS variant | lowLatency |
| HLS segment duration | 1s |
| HLS part duration | 200ms |
| HLS segment count | 7 |
| JPEG更新間隔 | 1秒 |
| ブラウザの静止画更新 | 1秒（静止画表示中のみ） |
| タイムゾーン | Asia/Tokyo（表示を明示） |
| ホスト公開ポート | 127.0.0.1:8080 |

数値は比較実験の出発点であり、達成すべき遅延の保証値ではない。実際のバージョンをREADMEに記載し、イメージタグと依存関係を固定する。ARM64のMac Docker Desktopを第一の動作環境とし、将来のRaspberry Pi 5（Linux ARM64）移植を意識する。不要なamd64エミュレーションを使わない。

## 4. FFmpeg A: 疑似カメラ

### 要求

- testsrc2を実時間の速度で生成する。
- drawtextで現在時刻を映像に焼き込む。秒単位で可読とし、タイムゾーンを明示する。
- H.264をRTSP over TCPで `rtsp://mediamtx:8554/test` へ配信する。
- Bフレームを無効化して低遅延向けの初期条件を設定する。
- `on-demand` の実験開始操作によってプロセスを起動する。Compose起動だけでは配信しない。
- 起動前に使用するフィルタ・エンコーダ・フォントの存在を確認する。

### コマンド例

以下はシェルでの動作確認用例。Dockerに実際に導入したフォントパス、バージョン、引用符に合わせて調整すること。

```sh
TZ=Asia/Tokyo ffmpeg -hide_banner -nostdin -loglevel warning \
  -re -f lavfi -i 'testsrc2=size=1280x720:rate=30' \
  -vf "drawtext=fontfile=/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf:text='%{localtime} JST':fontsize=40:fontcolor=white:box=1:boxcolor=black@0.75:x=24:y=24" \
  -an -c:v libx264 -preset ultrafast -tune zerolatency \
  -pix_fmt yuv420p -g 30 -keyint_min 30 -sc_threshold 0 -bf 0 \
  -f rtsp -rtsp_transport tcp rtsp://mediamtx:8554/test
```

Goからは `os/exec` の引数配列で起動すること。文字列をシェルに渡さない。コマンド実行用のHTTP汎用APIは作らない。

## 5. FFmpeg B: RTSP静止画生成

- FFmpeg Aとは独立した別プロセス。
- MediaMTXのRTSPをTCP接続で受信する。
- 1秒ごとにフレームをJPEGにし、同じファイル `/data/live.jpg` に更新する。
- 書き込み途中のJPEGが配信されないよう、image2のatomic_writingを利用する。
- FFmpeg Aの起動後にRTSPが利用可能になってから開始する。接続失敗時は上限付きの再試行を行う。
- 静止画生成はブラウザが動画再生している間も継続する。停止操作でFFmpeg A/Bとも停止する。
- 配信終了後は最後のJPEGを保持する。取得時刻を状態APIで提示し、最新映像でないことが分かるようにする。
- 初回の配信開始前は、LiveServer同梱の待機用JPEGを表示する。偽のRTSP静止画を生成しない。
- 新しいセッションのJPEGがまだ得られていないときは、以前のJPEGを新セッションの準備完了判定に使わない。

```sh
ffmpeg -hide_banner -nostdin -loglevel warning \
  -rtsp_transport tcp -i rtsp://mediamtx:8554/test \
  -an -vf fps=1 -c:v mjpeg -q:v 3 \
  -f image2 -update 1 -atomic_writing 1 /data/live.jpg
```

## 6. MediaMTX

バージョンに対応した公式設定ファイルを確認し、必要な設定だけを残す。

```yaml
rtsp: yes
rtspAddress: :8554
rtspTransports: [tcp]

hls: yes
hlsAddress: :8888
hlsAlwaysRemux: yes
hlsVariant: lowLatency
hlsSegmentCount: 7
hlsSegmentDuration: 1s
hlsPartDuration: 200ms
hlsEncryption: no

paths:
  test:
    source: publisher
```

- 実験用のRTSPパスは `test` とする。
- コンテナ内部のHLS URLは `http://mediamtx:8888/test/index.m3u8`。
- RTSPとHLSはComposeネットワーク内部に限定し、ホストへ直接公開しない。
- RTMP、WebRTC、SRTなど実験対象外のリスナーは利用バージョンの設定を確認して無効にする。
- 原則としてHLS側で再エンコードは実施しない。
- `hlsAlwaysRemux: yes` は配信開始時からHLS生成するための初期設定。後でオンデマンドremuxとの比較も可能とする。
- v1.22.1での実際の設定名とコンテナイメージタグを検証する。設定を推測で追加しない。

## 7. LiveServer

Go標準ライブラリを中心に実装する。外部Webフレームワークは不要。

### 7.1 HTTP API

| Method | Path | 動作 |
|---|---|---|
| GET | / | プレイヤー画面 |
| GET | /live.jpg | 最新のJPEG（なければ待機用JPEG） |
| GET/HEAD | /hls/test/... | MediaMTXの /test/... へリバースプロキシ |
| GET | /api/experiment | 実験状態 |
| PUT | /api/experiment | 目標状態をON/OFFに変更 |
| GET | /healthz | LiveServer自身の疎通 |

実験開始リクエスト:

```json
{"enabled": true}
```

停止リクエスト:

```json
{"enabled": false}
```

状態レスポンス例:

```json
{
  "enabled": true,
  "state": "running",
  "generation": 3,
  "publisherRunning": true,
  "snapshotRunning": true,
  "hlsReady": true,
  "snapshotUpdatedAt": "2026-12-16T10:00:00+09:00",
  "error": null
}
```

- enabledは目標状態、stateは実際の状態。混同しない。
- 現在時刻、状態変更時刻は実データから設定する。上記は例示。
- 状態変更は非同期で進行し、APIは最新状態を返す。ブラウザが1秒間隔でポーリングする。
- 同一の目標状態を何度指定しても副作用を重複させない（冪等）。
- 不正なJSON、想定外のフィールド、メソッド、パスは拒否し、適切なHTTPエラーを返す。
- 操作APIには任意のコマンド、URL、パスを渡せないようにする。

### 7.2 LL-HLSリバースプロキシ

Goの `net/http/httputil.ReverseProxy` を使い、上流を固定のMediaMTXに限定する。

```
GET /hls/test/index.m3u8
    -> http://mediamtx:8888/test/index.m3u8

GET /hls/test/<media-playlist>?_HLS_msn=...&_HLS_part=...
    -> http://mediamtx:8888/test/<media-playlist>?_HLS_msn=...&_HLS_part=...
```

必須事項:

- `/hls` プレフィックスを除去し、パス、クエリ、Rangeヘッダーを正しく転送する。
- MediaMTXが生成する実際のプレイリストを観察し、マスター、メディアプレイリスト、初期化セグメント、セグメント、Partial Segmentを同じ経路で取得できるようにする。
- レスポンス内の相対URIがプロキシ経由でも成立することを確認する。リダイレクトのLocationが必要な場合は、同一オリジンのプロキシパスに正しく変換する。
- LL-HLSのブロッキングプレイリスト取得に対応し、短すぎるサーバータイムアウトを避ける。無制限にはせず、試験で決めた上限を明記する。
- リクエストの中断を上流へ伝播させる。
- HLSデータをGoで生成・保存・再分割・再エンコードしない。
- LL-HLSのレスポンスを不必要にバッファリング、圧縮、キャッシュしない。プレイリストの鮮度を維持する。
- 配信未開始時・停止時はHLS要求を明示的に503等で拒否し、上流データを古い映像として再配信しない。準備中は必要なエラーを返す。
- ブラウザをMediaMTXの内部ホスト名や内部ポートに直接誘導しない。

### 7.3 静止画の配信

- Content-Type: image/jpeg
- Cache-Control: no-store
- FFmpegによるatomic rename済みの完成JPEGを読み出す。
- 画像が存在しない場合は待機用画像を返す。
- 画像の更新時刻はファイルのmtimeなど実測値を利用する。JPEG内に焼き込まれた撮影相当時刻とは区別する。
- APIおよび画像の応答にキャッシュを介在させない。

## 8. 配信状態とプロセス管理

```mermaid
stateDiagram-v2
    [*] --> Stopped
    Stopped --> Starting: ON
    Starting --> Running: RTSP接続・新JPEG・LL-HLS準備完了
    Starting --> Stopping: OFF
    Starting --> Error: 起動失敗/期限超過
    Running --> Stopping: OFF
    Running --> Error: プロセス異常/継続的な配信失敗
    Stopping --> Stopped: A/B終了確認
    Error --> Stopping: OFFまたは後始末
    Error --> Starting: 後始末完了後の明示的再試行
```

### 契約・不変条件

1. FFmpeg A、FFmpeg Bはそれぞれ最大1プロセス。同時操作に対して起動処理を直列化する。
2. StoppedではA/Bとも停止し、MediaMTXへのRTSP publishは存在しない。
3. RunningではA/Bが生存し、新しいセッションの有効なJPEGが生成され、LL-HLSの利用可能性が実際に確認されている。
4. 単なる子プロセスの起動成功やHTTP 200だけを配信準備完了と扱わない。実際のメディアプレイリスト（LL-HLSのPART等）を確認する。
5. OFFを受け取ったら進行中の起動・再試行をキャンセルする。古いセッションの処理結果が新しい状態を上書きしてはならない。
6. 異常時は二つのプロセスを回収する。自動的な無限再起動は禁止し、エラーと再試行可能性を表示する。
7. 停止時はFFmpeg B、Aの順に停止し、期限付きで強制終了へフォールバックする。全子プロセスをWaitして回収する。
8. Compose停止・SIGTERM時にも処理を終了して回収し、孤児プロセスを残さない。
9. 前回のJPEGは残せるが、前回のHLS準備状態、古いJPEGを今の配信成功と見なしてはならない。

初期タイムアウトの目安は起動30秒、各プロセスの停止猶予5秒。実測に基づいて調整できるようにする。停止・再開の競合は世代番号または同等の仕組みで管理する。GoのコンテキストにはHTTP要求の寿命ではなく実験セッションの寿命を使う。制御APIの応答完了でFFmpegが終了してはならない。

## 9. プレイヤー

### 基本画面

```
┌──────────────────────────────────────────────┐
│ LL-HLS Laboratory          実験 [ OFF / ON ] │
│ 状態: Stopped                                │
│ ┌──────────────────────────────────────────┐ │
│ │                                          │ │
│ │             live.jpg / Video.js          │ │
│ │                                          │ │
│ │                ▶ 再生                    │ │
│ └──────────────────────────────────────────┘ │
│ 表示モード: JPEG     最終取得: ---            │
│ Browser clock: 10:00:00 JST                  │
│ [再生] [静止画に戻る]                        │
└──────────────────────────────────────────────┘
```

- HTML/CSS/Vanilla JSを基本とし、Video.jsを利用する。ビルドで依存バージョンを固定し、必要なJS/CSSはコンテナから配信する。サーバー起動後に外部CDNへ依存しない。
- 初期状態は `live.jpg` の表示。初回の配信開始前は待機用JPEGになり、停止後は最後のJPEGを表示する。古い画像には停止中等の表示を付ける。
- 実験トグルは配信元の開始・停止を制御する。再生操作とは独立させる。
- ON: APIでFFmpeg A/Bを開始し、JPEGの更新だけを行う。自動再生はしない。
- HLS準備完了前は再生ボタンを無効にする。
- 再生: Video.jsに同一オリジンの `/hls/test/index.m3u8` を設定し、再生を開始する。再生準備中は静止画を表示し、映像の実再生が始まったら動画を表示する。
- 静止画に戻る: プレイヤーの再生・HLS取得を終了する。配信元およびFFmpeg Bは稼働させたままJPEG表示に戻す。
- OFF: プレイヤーを停止してJPEG表示に戻し、APIで実験を停止する。
- 動画エラーや配信異常時はJPEGにフォールバックし、原因・再試行手段を表示する。古いプレイヤーのイベントで再生状態に戻らない。
- プレイヤーの破棄や再初期化を正しく行う。動画を単に非表示にするだけではHLSの通信停止を保証できない。
- タブ間で状態を共有するため、サーバーの状態を正とし、リロード後も実験状態を取得する。閲覧を開始しただけで実験の開始・停止をしない。
- Video.js付属のHLS実装でLL-HLSが使えるバージョンと設定を確認する。プレイヤーのオプション名を他のHLSライブラリから流用しない。
- 第1段階はデスクトップChrome系のMSE/VHS経路での確認を優先する。その後Safariも検証する。Apple環境でのLL-HLSではHTTPSが必要になる場合があるため、別のTLS実験として扱い、HTTPでの低遅延再生を保証しない。
- 並べるブラウザ時刻は遅延を目視比較するためのものであり、DOMへ表示した時刻を動画の時刻と混同しない。

### 表示状態の分離

| 配信元の状態 | 視聴者の操作 | 表示 |
|---|---|---|
| Stopped（初期） | なし | 待機用JPEGまたは最後のJPEG |
| Starting | ON | 静止画・準備中 |
| Running | 未再生 | 1秒間隔で更新するJPEG |
| Running | 再生 | LL-HLS動画 |
| Running | 静止画に戻る | JPEG更新 |
| Stopping/Stopped | OFF | 最後のJPEG・停止表示 |
| Error | — | JPEG・エラー表示 |

配信元の状態機械とプレイヤーの表示状態機械を別々に管理する。

## 10. Docker Composeとディレクトリ

```
ll-hls-lab/
├── README.md
├── Makefile
├── compose.yaml
├── .env.example
├── mediamtx/
│   └── mediamtx.yml
├── liveserver/
│   ├── Dockerfile
│   ├── go.mod
│   ├── cmd/liveserver/
│   │   └── main.go
│   ├── internal/
│   │   ├── experiment/
│   │   │   ├── manager.go
│   │   │   └── manager_test.go
│   │   └── proxy/
│   │       ├── proxy.go
│   │       └── proxy_test.go
│   └── web/
│       ├── index.html
│       ├── app.js
│       ├── style.css
│       └── assets/
├── scripts/
│   └── smoke-test.sh
└── docs/
    └── experiments.md
```

ディレクトリ構成は例。必要十分な規模に保つ。

- Composeサービス: `mediamtx`、`liveserver` の2つ。
- LiveServerイメージにGoバイナリ、FFmpeg、必要フォント、タイムゾーンデータ、Video.js静的アセットを含める。
- JPEGを置く `/data` は書き込み可能にする（コンテナ再作成前のJPEG保持が必要なら名前付きボリュームを使用）。
- 実験の公開入口は `http://127.0.0.1:8080/` のみ。Goはコンテナ内で :8080 にlistenし、Compose側で127.0.0.1:8080へbindする。
- MediaMTXの準備とRTSPパスの準備は別に扱う。`depends_on` だけを配信可能の保証に使わない。
- Dockerソケット、特権コンテナ、ホストネットワーク、外部公開は不要。
- 環境変数は固定値を中心にし、変更可能なものは解像度、fps、GOP、JPEG更新周期等、実験に必要な範囲だけとする。入力値を検証する。
- 操作APIは同一オリジンからのみ利用する設計とし、CORSを許可しない。ブラウザからのクロスオリジン操作を拒否する。
- 本番向け認証、録画、S3、DB、監視基盤、複数カメラ、多拠点配信は範囲外。

Makefileの目標:

```sh
make up       # docker compose up -d --build
make down     # docker compose down
make logs     # docker compose logs -f
make test     # Go単体テスト等
make smoke    # 起動済み環境でAPI・JPEG・HLS・停止再開を確認
```

## 11. 受け入れテスト

実装完了と判断する前に、可能な限り以下を実行し、未実施の場合は明記する。

| ID | 操作 | 期待結果 |
|---|---|---|
| T01 | Composeを起動してトップ画面を開く | 待機用JPEGまたは最後の静止画。FFmpeg A/Bは停止 |
| T02 | 実験トグルON | AがRTSP publish、Bが同じRTSPをread、状態がRunningへ |
| T03 | ONのまま再生しない | live.jpgの時刻が約1秒ごとに進む。ブラウザ側はHLSを取得しない |
| T04 | 再生ボタン | 静止画からVideo.jsによるLL-HLSに切り替わる |
| T05 | Networkと取得したplaylistを確認 | MediaMTXのLL-HLS PARTがGo経由で取得される。内部ホストへ直接アクセスしない |
| T06 | 静止画に戻る | HLS通信停止、FFmpeg A/Bは稼働し、JPEG更新継続 |
| T07 | OFF | 画面が静止画へ。A/Bとも終了しRTSP publishが止まる |
| T08 | ON→OFFを複数回 | 配信とJPEGが再開できる。重複プロセスや孤児なし |
| T09 | ON/OFF連打・複数タブから同時操作 | 目標状態に収束。二重起動なし |
| T10 | FFmpeg AまたはBを強制終了 | エラー表示、プロセスが回収され、安全に再開できる |
| T11 | MediaMTX停止・再起動 | 起動失敗または配信エラーを検出。無期限に待たない |
| T12 | JPEGを繰り返し取得・デコード | 破損JPEGが配信されない |
| T13 | リバプロでクエリ・Range・中断をテスト | 上流へ適切に転送。LL-HLS要求が短時間で打ち切られない |
| T14 | docker compose down | 子プロセスが残らず、実験用リソースが停止 |
| T15 | 不正API入力・不正パス | 意図しないプロセス起動や任意宛先プロキシができない |

Goの状態管理をfake process runner等でテストし、`go test -race ./...` で並行処理も確認する。リバースプロキシはhttptestなどでパス・クエリ・ヘッダの転送をテストする。起動テストと実データでの配信確認を区別する。

## 12. 実験として観察する項目

- FFmpeg Aの送信開始からRTSP接続可能になるまでの時間
- 配信開始から初回JPEG生成までの時間
- 配信開始からLL-HLS準備完了までの時間
- 再生操作から初回動画フレーム表示までの時間
- 焼き込み映像時刻とブラウザ時刻から推定した配信遅延
- JPEG表示の遅れとLL-HLS表示の遅れ
- GOP、Segment、Partの設定変更による遅延・安定性の変化
- HLS直接アクセス（内部からの測定）とGoリバプロ経由の差
- FFmpeg 2プロセス・MediaMTX・LiveServerのCPU/メモリ
- 停止・再開・通信断の際の挙動

秒単位の画面時刻ではサブ秒精度の遅延は確定できない。測定精度を上げる必要がある場合はミリ秒相当の時刻表示、送受信時計の同期、計測方法の検証を別途追加する。実測値を伴わない性能保証はしない。

## 13. AIへの実装手順

1. 採用バージョンと公式ドキュメントを確認し、READMEに記録する。
2. Compose、MediaMTX、FFmpeg Aを作成し、RTSPで実際に受信できることを確認する。
3. FFmpeg Bから同一RTSPに接続し、LiveServerによるJPEG配信を確認する。
4. LiveServerのHLSリバプロを実装してLL-HLSの各リソースの取得を確認する。
5. Goによるプロセス管理、状態遷移、制御APIとテストを実装する。
6. Video.jsのプレイヤーと実験トグルを実装する。
7. 受け入れテストを実施する。実行したコマンド、結果、未確認事項を記録する。
8. READMEに起動手順、構成図、停止方法、設定、実験方法、既知の制約を記載する。

不明点は勝手に業務要件として確定しない。初期値や実装上の選択は文書化する。過剰な機能追加を避け、シンプルで検証しやすい実験環境を優先する。Alloy 6によるモデル検証は将来の追加段階とし、本仕様の不変条件をその入力にできるようにする。

## 14. 参考資料

- MediaMTX HLS: https://mediamtx.org/docs/read/hls
- MediaMTX 設定リファレンス: https://mediamtx.org/docs/references/configuration-file
- MediaMTX サブパスでのリバースプロキシ: https://mediamtx.org/docs/features/expose-the-server-in-a-subfolder
- MediaMTX releases: https://github.com/bluenviron/mediamtx/releases
- FFmpeg formats / image2: https://ffmpeg.org/ffmpeg-formats.html
- FFmpeg filters / drawtext: https://ffmpeg.org/ffmpeg-filters.html
- Video.js VHS: https://github.com/videojs/http-streaming

本書のコマンドと設定は実装案であり、この文書を作成した段階ではDockerでの動作確認は行っていない。実装時に使用バージョンで検証すること。
