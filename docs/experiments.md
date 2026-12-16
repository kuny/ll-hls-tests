# 試験記録・観察値

実施日: 2026-12-16 / 環境: macOS (Apple Silicon, arm64) + Docker Desktop 29.10.1 / Chromium 系ブラウザ（Claude デスクトップアプリ内蔵ブラウザ）

「起動テスト」（プロセス・API の動作）と「実データでの配信確認」（実際の RTSP/HLS/JPEG）を区別して記す。

## 1. 単体テスト（`make test` = `go vet` + `go test -race -count=1 ./...`）

すべて PASS（Go 1.27.4 コンテナ内、およびローカル Go 1.27.4）。

| パッケージ | 主な内容 |
|---|---|
| internal/experiment | fake process runner による状態機械: 起動→Running→停止、停止順 B→A、ON の冪等性（20 並列）、Starting 中の OFF でキャンセル、A 異常終了→Error・回収・自動再起動なし・ON で再試行、OFF でエラー解除、B 再試行上限 3 回、B 再試行成功、HLS 未準備でタイムアウト、前回 JPEG を準備完了に使わない、SIGTERM 無視→SIGKILL、Running 中の JPEG 停滞・HLS 失敗で Error、preflight 失敗で起動拒否、ランダムな並列トグル後の収束と二重起動なし、シャットダウン時の回収。RTSP DESCRIBE（200/404/接続不可の区別）、HLS PART 判定 |
| internal/proxy | `/hls` 除去・クエリ・Range・HEAD の転送、Cookie/Accept-Encoding を送らない、CORS/Set-Cookie を返さない、no-store、未準備時 503（上流に到達しない）、不正パス・メソッド拒否、Location 変換（外部ホストは削除）、ブロッキング要求を打ち切らない、上限超過で 504、クライアント中断の上流伝播、非バッファリング |
| internal/api | PUT の 202/200（冪等）、不正 JSON・未知フィールド・欠落・後続データ・Content-Type・巨大本文の拒否、クロスオリジン PUT 403・OPTIONS 405、ルーティング 404/405、JPEG（待機用/実画像/不完全 JPEG は 503）、状態 JSON の形 |
| internal/experiment（キーフレーム） | 既定値で開始、5 秒指定で `Publisher(5)`、同値の再指定は冪等、目標 ON 中の別値は `ErrKeyframeConflict` で状態不変、範囲外拒否、OFF と同時に次回値を設定 |
| cmd/liveserver | 環境変数の範囲検証、キーフレーム秒→`-g`/`-keyint_min`（1s=30, 5s=150, 10s=300 @30fps）、FFmpeg 引数（B の入力が `rtsp://mediamtx:8554/test`、TCP、`-y`/`-atomic_writing`/`-update`） |

## 2. 受け入れテスト

`make smoke`（scripts/smoke-test.sh）: **87 passed, 0 failed**（ON/OFF 2 サイクル + 並列連打）。ブラウザ・障害注入は手動で実施。

| ID | 結果 | 方法・観察 |
|---|---|---|
| T01 | ✅ | smoke: stopped・FFmpeg 0 プロセス・live.jpg 完全・HLS 503。初回は待機用 JPEG（`X-Snapshot-Source: placeholder`）、ボリュームに前回 JPEG があればそれ（"停止中・最新ではありません" 表示） |
| T02 | ✅ | smoke + ブラウザ: ON で A（publish）・B（同一 RTSP read）起動、約 2.2 秒で Running |
| T03 | ✅ | smoke: snapshotUpdatedAt が約 1 秒ごとに進む。ブラウザ: ON・未再生の間 `/hls/` へのリクエスト 0 件 |
| T04 | ✅ | ブラウザ: 再生で静止画→Video.js（VHS が PART 0.2s を認識）。初回フレームまで 0.47〜2.0 秒 |
| T05 | ✅ | ブラウザの Network: すべて `127.0.0.1:8080/hls/test/...`。`_HLS_msn`/`_HLS_part`/`_HLS_skip=YES` のブロッキングリロード、init、`*_partN.mp4` を取得。内部ホスト名への要求なし。smoke でもプレイリストに `mediamtx` を含まないことを確認 |
| T06 | ✅ | ブラウザ: 「静止画に戻る」後、Video.js プレイヤー 0・video 要素 0、以降のリクエストは live.jpg と API のみ。A/B 稼働継続 |
| T07 | ✅ | smoke + ブラウザ（再生中に OFF）: プレイヤー破棄→静止画、A/B 終了、HLS 503、MediaMTX 直接 HLS も 404（publish 終了） |
| T08 | ✅ | smoke で ON→OFF を 2 サイクル（他の手動試験を含め generation 9 まで）。重複・ゾンビなし |
| T09 | ✅（API） | smoke: 30 並列のランダム ON/OFF 後に ON → Running（FFmpeg ちょうど 2）、OFF → Stopped（0）。**複数ブラウザタブからの同時操作は未実施**（サーバー側は同じ API のため API 並列試験で代替） |
| T10 | ✅ | `kill -9` で FFmpeg B → 即 Error「ffmpeg-b exited unexpectedly: signal: killed」、A も回収（0 プロセス）、ON で generation+1 で Running。FFmpeg A も同様 |
| T11 | ✅ | Running 中に `docker compose stop mediamtx` → 1 秒未満で Error（B/A 終了を検出）。MediaMTX 停止中に ON → 約 1 秒で Error（A が接続できず終了）。`start` 後の ON で復帰 |
| T12 | ✅ | smoke: Running 中に live.jpg を 40 回連続取得し SOI/EOI 検査で破損 0、FFmpeg でデコード可。サーバー側も不完全 JPEG は 503 にする |
| T13 | ✅ | 単体テスト（クエリ・Range・中断伝播・上限）+ 実データ: ブロッキングリロード 0.3〜0.9 秒で 200、far-future msn は MediaMTX が 400 |
| T14 | ✅ | Running 中に `docker compose stop liveserver` → ログで B→A 停止・回収、「all child processes reaped」、Exit 0、所要約 0.35 秒。`make down` も正常 |
| T15 | ✅ | smoke: 不正 JSON/未知フィールド/欠落 400、Content-Type 415、クロスオリジン 403、POST 405、未登録パス 404、別ストリーム・`%2F` 404、`/hls/http://…` は ServeMux の正規化リダイレクト（307、プロキシされない）。状態・generation・プロセス不変 |

### 実装中に見つかった問題

- **FFmpeg B が既存の live.jpg で終了**: 2 回目以降のセッションで `File '/data/live.jpg' already exists. Exiting.`（`-nostdin` のため上書き確認できず）。`-y` を追加して解消。このとき B の再試行（3 回）→ Error 表示が設計どおり動作したことも確認できた。
- **MediaMTX v1.22.1 の cookieCheck リダイレクト**: `index.m3u8` が `302 Location: /test/index.m3u8?cookieCheck=1` と `Set-Cookie`（Secure; SameSite=None; Partitioned）を返す。プロキシで Location を `/hls/...` に変換し、Cookie は双方向で遮断。MediaMTX は `?session=<uuid>` をプレイリスト内 URI に付けて動作する。

## 3. 観察値（初期設定: 1280×720 30fps GOP30、segment 1s / part 200ms / 7 segments）

単一の測定（統計ではない）。値は環境・負荷で変わる。

| 項目 | 実測 |
|---|---|
| ON → RTSP 接続可能（DESCRIBE 200） | 約 0.20 秒 |
| ON → LL-HLS 準備完了（PART あり） | 約 0.56 秒 |
| ON → 初回 JPEG（B 起動は 0.2 秒時点） | 約 2.2 秒 |
| ON → Running | 約 2.2 秒（初回 JPEG が律速） |
| 再生クリック → 初回フレーム | 0.47 秒（Running 後しばらく経過時）、2.0 秒（Running 直後） |
| 目視の遅延（焼き込み時刻 vs Browser clock） | 0〜1 秒程度（秒表示のため精度は ±1 秒） |
| JPEG の焼き込み時刻 vs ファイル mtime | 約 1 秒遅れ（例: 映像 11:49:08、mtime 11:49:09） |
| OFF → Stopped | 約 0.3 秒（B 約 0.25 秒、A 約 0.05 秒で SIGTERM 終了） |
| ビットレート | 約 8 Mbps（testsrc2 + ultrafast。part 約 186KB、segment 約 960KB） |
| CPU / メモリ（Running、docker stats） | liveserver 合計 約 53%（FFmpeg A 41%、B 11%、Go 0.6%）/ 171MiB、mediamtx 約 3.6% / 102MiB |
| CPU / メモリ（Stopped） | liveserver 0.1% / 12MiB、mediamtx 0.2% / 72MiB |

### LAN 公開（`LISTEN_HOST=0.0.0.0`）の確認

Mac の LAN IP（`http://192.168.1.x:8080/`）で、画面表示、同一オリジンの ON/OFF（202）、クロスオリジン PUT 拒否（403）、ブラウザでの LL-HLS 再生（初回フレーム 0.69 秒、HLS 要求はすべて同じ IP の `/hls/`）を確認。**他の物理端末（スマートフォン等）からの確認は未実施**。

## 4. キーフレーム間隔の比較（1280×720 30fps、segment 1s / part 200ms 設定のまま）

画面右上で間隔を選び ON（`PUT {"enabled":true,"keyframeIntervalSec":N}`）。`make smoke`（**102 passed, 0 failed**）に 5 秒での開始・409・プレイリスト確認を追加。

| 項目 | 1 秒 (GOP 30) | 5 秒 (GOP 150) | 10 秒 (GOP 300) |
|---|---|---|---|
| FFmpeg A の引数 | `-g 30 -keyint_min 30` | `-g 150 -keyint_min 150` | `-g 300 -keyint_min 300` |
| ON → RTSP | 0.20 秒 | 0.20 秒 | 0.21 秒 |
| ON → LL-HLS 準備完了 | 0.56 秒 | 4.6 秒 | 9.6 秒 |
| ON → 初回 JPEG（= Running） | 2.2 秒 | 6.2 秒 | 11.0 秒 |
| `#EXT-X-TARGETDURATION` / EXTINF | 1 / 1.0 | 5 / 5.0 | （未確認） |
| `CAN-SKIP-UNTIL` | 6 | 30 | — |
| PART-TARGET | 0.2 | 0.2 | — |
| 再生開始の失敗（補正なし） | 0/10 | **4/12**（VHS code 3） | 未試験 |
| 再生 → 初回フレーム（補正なし） | 0.68〜1.95 秒 | 0.68〜4.7 秒（成功時） | 未試験 |
| 再生開始の失敗（**開始位置補正あり**） | 0/10 | **0/15** | **0/7** |
| 再生 → 初回フレーム（補正あり） | 0.14〜0.30 秒 | 0.14〜0.31 秒 | 0.28〜0.30 秒 |
| 最新 PART との差（補正あり、再生 2 秒後） | 0.39〜0.75 秒 | 0.43〜0.85 秒 | 0.36〜0.78 秒 |
| 目視の遅延（補正あり） | 0〜1 秒 | 0〜1 秒（映像 14:05:16 / clock 14:05:16.5） | — |

観察:

- MediaMTX のセグメントはキーフレーム単位なので、`hlsSegmentDuration: 1s` でも 5 秒 GOP ではセグメント 5 秒。パートは 200ms のままなので、再生できれば遅延は 1 秒 GOP と同程度だった。
- FFmpeg B は RTSP 接続後の最初のキーフレームまで JPEG を出せないため、初回 JPEG・Running が GOP 長だけ遅れる（起動タイムアウト 30 秒内）。LL-HLS 準備完了も最初のセグメント完成（GOP 長）を待つ。
- **5 秒 GOP での VHS 再生開始失敗（補正前）**: `SegmentLoader[main] > error occurred: No sync info found while using media sequence sync` の繰り返し → `PlaybackWatcher > main loader stalled download exclusion` で唯一のプレイリストが除外され `MEDIA_ERR_DECODE (code 3) No available working or supported playlists`。プロキシ経由の要求はすべて 200。
  - 単純な自動再試行（1 秒後に作り直し、3 回まで）では解消しない。失敗した回は 3 回の再試行もすべて失敗することが多かった。
- **原因（VHS 3.17.5 のソースとデバッグログで確認）**:
  1. 作成途中のセグメント（MediaMTX が `#EXT-X-PART` だけを出し、EXTINF がまだない）の長さを VHS は TARGETDURATION とみなす（`video.es.js`: `preloadSegment.duration = media.targetDuration`）。初回のライブ位置（seekable 終端 = 想定終端 − PART-HOLD-BACK 0.5）は実在する最新 PART より最大 TARGETDURATION − 0.5 秒先になり（例: 最新 PART 36.0 に対し開始位置 39.5）、その時刻の PART が届くまで「No sync info」を繰り返す。
  2. その時刻の PART が届くと取得・追加を始めるが、GOP の途中の PART（`INDEPENDENT=YES` はセグメント先頭の PART だけ）はデコードできずバッファが増えない。VHS は「バッファが増えない追加」が 10 回続くとプレイリストを除外する（`checkSegmentDownloads_`）。PART 200ms では、開始位置から次のキーフレームまで約 2 秒以上あると失敗する。GOP 1 秒では起こらない。
- **回避策（app.js `watchLiveStart`、プレイリストは書き換えない）**: VHS の初回シーク直後に、最新セグメントの先頭（＝キーフレーム）へ戻してデコードを確実に始め、初回フレーム後にバッファが最新 PART に追いついたら、バッファ内のライブ端（最新 PART − PART-HOLD-BACK）へ 1 回だけ進める。初回フレームは 0.3 秒程度、遅延は 1 秒 GOP と同程度になった。保険として初回フレーム前のエラーに限り 1 秒後に最大 3 回自動再試行する（補正後の試験では一度も発動していない）。
- 画面の「最新 PART との差」は、VHS の想定終端から作成途中セグメントの未着分を差し引いた最新 PART 終端と currentTime の差（補正前の「seekable 終端との差」は最大 TARGETDURATION 過大になるため置き換えた）。

## 5. 未確認事項・次の実験候補

- Safari / iOS（ネイティブ HLS、HTTPS 必須の可能性）— 別の TLS 実験として扱う。
- 複数ブラウザタブからの同時トグル（API 並列試験のみ実施）。
- サブ秒精度の遅延測定（ミリ秒焼き込み・時計同期）。
- 開始位置補正の長時間・多数回での確認、hls.js やネイティブ再生（Safari）との比較。segment・part の変更による遅延・安定性の比較、`hlsAlwaysRemux: false`（オンデマンド remux）との比較。
- HLS 直接アクセス（`docker run --network ll-hls-lab_media curlimages/curl ... http://mediamtx:8888/...`）とプロキシ経由の取得時間の系統的比較。
- 長時間連続稼働、通信断（ネットワーク遅延・切断の注入）。
- Raspberry Pi 5（Linux arm64）での動作。
