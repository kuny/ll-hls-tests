#!/usr/bin/env bash
# 起動済みの Compose 環境に対するスモークテスト（make up の後に実行）
#   API・JPEG・LL-HLS（プロキシ経由）・停止/再開・プロセス回収・不正入力を確認する。
# 依存: bash, curl, docker compose（jq 不要）
set -euo pipefail

BASE=${BASE:-http://127.0.0.1:8080}
CYCLES=${CYCLES:-2}
# Compose 内部ネットワークから MediaMTX を直接確認するための curl イメージ
CURL_IMAGE=${CURL_IMAGE:-curlimages/curl:8.11.1}
cd "$(dirname "$0")/.."

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
pass=0
fail=0
ok()   { pass=$((pass + 1)); printf '  \033[32mPASS\033[0m %s\n' "$*"; }
ng()   { fail=$((fail + 1)); printf '  \033[31mFAIL\033[0m %s\n' "$*"; }
step() { printf '\n== %s\n' "$*"; }
check() { local desc=$1; shift; if "$@"; then ok "$desc"; else ng "$desc"; fi; }

status()  { curl -fsS "$BASE/api/experiment"; }
# field <key>: インデント済み JSON から値を取り出す
field()   { status | sed -n "s/^  \"$1\": \(.*\),\{0,1\}$/\1/p" | sed 's/,$//; s/^"//; s/"$//'; }
put()     { curl -sS -o "$TMP/put.json" -w '%{http_code}' -X PUT -H 'Content-Type: application/json' --data "$1" "$BASE/api/experiment"; }
code()    { curl -s -o /dev/null -w '%{http_code}' "$@"; }
wait_state() { # wait_state <state> <timeout-sec>
  local want=$1 limit=$2 t=0 s
  while :; do
    s=$(field state)
    [ "$s" = "$want" ] && return 0
    if [ "$s" = "error" ] && [ "$want" != "error" ]; then echo "    error: $(field error)"; return 1; fi
    t=$((t + 1)); [ $t -gt $((limit * 4)) ] && { echo "    last state: $s"; return 1; }
    sleep 0.25
  done
}
ffmpeg_count() { docker compose exec -T liveserver ps -eo args= | grep -c '^/usr/bin/ffmpeg' || true; }
zombies()      { docker compose exec -T liveserver ps -eo stat= | grep -c '^Z' || true; }
is_jpeg() { # 完全な JPEG（SOI..EOI）か
  [ "$(head -c2 "$1" | od -An -tx1 | tr -d ' \n')" = "ffd8" ] && [ "$(tail -c2 "$1" | od -An -tx1 | tr -d ' \n')" = "ffd9" ]
}
mediamtx_hls_code() {
  docker run --rm --network ll-hls-lab_media "$CURL_IMAGE" -s -o /dev/null -w '%{http_code}' -L \
    http://mediamtx:8888/test/index.m3u8 2>/dev/null || echo "n/a"
}

step "T01 初期状態"
check "healthz 200" [ "$(code "$BASE/healthz")" = 200 ]
check "トップ画面 200" [ "$(code "$BASE/")" = 200 ]
check "Video.js を同一オリジンから配信" [ "$(code "$BASE/static/vendor/video.js/video.min.js")" = 200 ]
if [ "$(field state)" != "stopped" ]; then
  echo "  (前回の状態を停止します)"; put '{"enabled":false}' >/dev/null; wait_state stopped 20 || true
fi
check "state=stopped, enabled=false" [ "$(field state)/$(field enabled)" = "stopped/false" ]
check "FFmpeg プロセスなし" [ "$(ffmpeg_count)" = 0 ]
curl -fsS -D "$TMP/h" -o "$TMP/a.jpg" "$BASE/live.jpg"
check "live.jpg は完全な JPEG" is_jpeg "$TMP/a.jpg"
check "live.jpg Content-Type/no-store" grep -qi '^cache-control: no-store' "$TMP/h"
echo "    snapshot source: $(grep -i '^x-snapshot-source' "$TMP/h" | tr -d '\r')"
check "停止中の HLS は 503" [ "$(code "$BASE/hls/test/index.m3u8")" = 503 ]

step "T15 不正な入力・パス"
gen0=$(field generation)
check "不正 JSON → 400" [ "$(put 'nope')" = 400 ]
check "未知フィールド → 400" [ "$(put '{"enabled":true,"cmd":"sh"}')" = 400 ]
check "enabled 欠落 → 400" [ "$(put '{}')" = 400 ]
check "キーフレーム間隔 範囲外 → 400" [ "$(put '{"enabled":true,"keyframeIntervalSec":11}')" = 400 ]
check "キーフレーム間隔 小数 → 400" [ "$(put '{"enabled":true,"keyframeIntervalSec":2.5}')" = 400 ]
c=$(put '{"enabled":false,"keyframeIntervalSec":1}')
check "OFF のまま次回のキーフレーム間隔を 1 秒に設定（$c）" sh -c "[ $c = 200 ] || [ $c = 202 ]"
check "keyframeIntervalSec = 1" [ "$(field keyframeIntervalSec)" = 1 ]
check "Content-Type 不正 → 415" [ "$(curl -s -o /dev/null -w '%{http_code}' -X PUT --data '{"enabled":true}' "$BASE/api/experiment")" = 415 ]
check "クロスオリジン PUT → 403" [ "$(curl -s -o /dev/null -w '%{http_code}' -X PUT -H 'Content-Type: application/json' -H 'Origin: http://evil.example' --data '{"enabled":true}' "$BASE/api/experiment")" = 403 ]
check "POST → 405" [ "$(code -X POST "$BASE/api/experiment")" = 405 ]
check "未登録パス → 404" [ "$(code "$BASE/nope")" = 404 ]
check "別ストリーム → 404" [ "$(code "$BASE/hls/other/index.m3u8")" = 404 ]
check "%2F を含むパス → 404" [ "$(code --path-as-is "$BASE/hls/test/a%2Fb.m3u8")" = 404 ]
c=$(code --path-as-is "$BASE/hls/http://example.com/x")
check "任意ホストへのプロキシ不可（$c: 404 またはパス正規化の 3xx）" sh -c "[ $c = 404 ] || [ $c = 301 ] || [ $c = 307 ]"
check "不正入力で状態が変わっていない" [ "$(field state)/$(field generation)" = "stopped/$(field generation)" ]
check "不正入力で FFmpeg が起動していない" [ "$(ffmpeg_count)" = 0 ]

for cycle in $(seq 1 "$CYCLES"); do
  step "T02/T08 実験 ON（サイクル $cycle/$CYCLES）"
  gen_before=$(field generation)
  check "PUT ON → 202" [ "$(put '{"enabled":true}')" = 202 ]
  check "同じ ON を再送 → 200（冪等）" [ "$(put '{"enabled":true}')" = 200 ]
  check "Running へ遷移（40 秒以内）" wait_state running 40
  check "generation が 1 増加" [ "$(field generation)" = "$((gen_before + 1))" ]
  check "A/B 稼働・HLS 準備完了" [ "$(field publisherRunning)/$(field snapshotRunning)/$(field hlsReady)" = "true/true/true" ]
  check "現セッションの JPEG" [ "$(field snapshotCurrentSession)" = true ]
  check "FFmpeg はちょうど 2 プロセス" [ "$(ffmpeg_count)" = 2 ]
  echo "    timings: $(status | tr -d '\n ' | sed 's/.*"timings":\({[^}]*}\).*/\1/')"

  step "T03/T12 JPEG 更新と完全性"
  t1=$(field snapshotUpdatedAt); sleep 2.2; t2=$(field snapshotUpdatedAt)
  check "snapshotUpdatedAt が進む ($t1 → $t2)" [ "$t1" != "$t2" ]
  bad=0
  for i in $(seq 1 40); do
    curl -fsS -o "$TMP/j.jpg" "$BASE/live.jpg" || { bad=$((bad + 1)); continue; }
    is_jpeg "$TMP/j.jpg" || bad=$((bad + 1))
    sleep 0.05
  done
  check "live.jpg 40 回取得で破損 0 件" [ "$bad" = 0 ]
  check "JPEG をデコードできる" sh -c "docker compose exec -T liveserver ffmpeg -v error -f image2pipe -i pipe:0 -f null - < '$TMP/j.jpg'"

  step "T05/T13 LL-HLS（プロキシ経由）"
  H="$BASE/hls/test"
  check "index.m3u8 は cookieCheck リダイレクトを同一オリジンへ変換" \
    sh -c "curl -s -D - -o /dev/null '$H/index.m3u8' | grep -qi '^location: /hls/test/index.m3u8?cookieCheck=1'"
  curl -fsS -L -o "$TMP/master.m3u8" "$H/index.m3u8" || : >"$TMP/master.m3u8"
  media=$(grep -v '^#' "$TMP/master.m3u8" | grep . | head -1)
  check "マルチバリアントにメディアプレイリスト ($media)" [ -n "$media" ]
  check "内部ホスト名を含まない" sh -c "! grep -q 'mediamtx' '$TMP/master.m3u8'"
  curl -fsS -o "$TMP/media.m3u8" "$H/$media" || : >"$TMP/media.m3u8"
  check "メディアプレイリストに #EXT-X-PART" grep -q '^#EXT-X-PART:' "$TMP/media.m3u8"
  check "CAN-BLOCK-RELOAD=YES" grep -q 'CAN-BLOCK-RELOAD=YES' "$TMP/media.m3u8"
  check "PRELOAD-HINT あり" grep -q '^#EXT-X-PRELOAD-HINT' "$TMP/media.m3u8"
  init=$(sed -n 's/^#EXT-X-MAP:URI="\([^"]*\)".*/\1/p' "$TMP/media.m3u8")
  part=$(grep '^#EXT-X-PART:' "$TMP/media.m3u8" | tail -1 | sed 's/.*URI="\([^"]*\)".*/\1/')
  seg=$(grep -v '^#' "$TMP/media.m3u8" | grep . | tail -1)
  check "初期化セグメント 200" [ "$(code "$H/$init")" = 200 ]
  check "Partial Segment 200" [ "$(code "$H/$part")" = 200 ]
  check "セグメント 200" [ "$(code "$H/$seg")" = 200 ]
  check "プレイリスト Cache-Control: no-store" sh -c "curl -s -D - -o /dev/null '$H/$media' | grep -qi '^cache-control: no-store'"
  msn=$(sed -n 's/^#EXT-X-MEDIA-SEQUENCE://p' "$TMP/media.m3u8"); n=$(grep -c '^#EXTINF' "$TMP/media.m3u8")
  sess=${media#*\?}
  r=$(curl -s -o /dev/null -w '%{http_code} %{time_total}' "$H/${media%%\?*}?$sess&_HLS_msn=$((msn + n + 1))&_HLS_part=0")
  echo "    blocking reload (_HLS_msn=$((msn + n + 1))): $r"
  check "ブロッキングリロードが打ち切られず 200" [ "${r%% *}" = 200 ]
  echo "    MediaMTX 直接 (内部ネットワーク): $(mediamtx_hls_code)"

  step "T07 実験 OFF"
  check "PUT OFF → 202" [ "$(put '{"enabled":false}')" = 202 ]
  check "Stopped へ遷移（20 秒以内）" wait_state stopped 20
  check "A/B とも停止" [ "$(field publisherRunning)/$(field snapshotRunning)/$(field hlsReady)" = "false/false/false" ]
  check "FFmpeg プロセスなし" [ "$(ffmpeg_count)" = 0 ]
  check "ゾンビプロセスなし" [ "$(zombies)" = 0 ]
  check "HLS は 503（古い映像を再配信しない）" [ "$(code "$BASE/hls/test/index.m3u8")" = 503 ]
  c=$(mediamtx_hls_code)
  check "MediaMTX 側も publish なし（直接 HLS: $c）" [ "$c" = 404 ]
  check "最後の JPEG を保持（snapshotUpdatedAt あり）" [ "$(field snapshotUpdatedAt)" != "null" ]
  check "最後の JPEG は現セッション扱いではない" [ "$(field snapshotCurrentSession)" = false ]
  curl -fsS -D "$TMP/h" -o "$TMP/last.jpg" "$BASE/live.jpg" || : >"$TMP/h"
  check "停止後の live.jpg は最後の実画像" grep -qi '^x-snapshot-source: live' "$TMP/h"
done

step "キーフレーム間隔 5 秒で開始"
check "PUT ON (keyframeIntervalSec=5) → 202" [ "$(put '{"enabled":true,"keyframeIntervalSec":5}')" = 202 ]
check "Running へ遷移（40 秒以内）" wait_state running 40
check "sessionKeyframeIntervalSec = 5" [ "$(field sessionKeyframeIntervalSec)" = 5 ]
pargs=$(docker compose exec -T liveserver ps -eo args | grep -- '-f lavfi' || :)
fps=$(printf '%s' "$pargs" | sed -n 's/.*testsrc2=size=[0-9x]*:rate=\([0-9]*\).*/\1/p')
check "FFmpeg A は -g/-keyint_min = 5 秒 × ${fps:-?}fps" sh -c "printf '%s' \"\$1\" | grep -q -- \"-g \$2 -keyint_min \$2 \"" _ "$pargs" "$((5 * ${fps:-0}))"
check "ON のまま別の間隔 → 409" [ "$(put '{"enabled":true,"keyframeIntervalSec":1}')" = 409 ]
check "同じ間隔の再送 → 200（冪等）" [ "$(put '{"enabled":true,"keyframeIntervalSec":5}')" = 200 ]
echo "    timings: $(status | tr -d '\n ' | sed 's/.*"timings":\({[^}]*}\).*/\1/')"
sleep 6
m=$(curl -fsS -L "$H/index.m3u8" | grep -v '^#' | grep . | head -1)
curl -fsS "$H/$m" -o "$TMP/media5.m3u8" || : >"$TMP/media5.m3u8"
check "EXT-X-TARGETDURATION:5（セグメントはキーフレーム単位）" grep -q '^#EXT-X-TARGETDURATION:5$' "$TMP/media5.m3u8"
check "PART は 200ms のまま" grep -q 'PART-TARGET=0.2' "$TMP/media5.m3u8"
check "PUT OFF (keyframeIntervalSec=1) → 202" [ "$(put '{"enabled":false,"keyframeIntervalSec":1}')" = 202 ]
check "Stopped へ遷移（20 秒以内）" wait_state stopped 20
check "FFmpeg プロセスなし" [ "$(ffmpeg_count)" = 0 ]

step "T09 ON/OFF 連打（並列）"
for i in $(seq 1 30); do
  if [ $((RANDOM % 2)) = 0 ]; then put '{"enabled":true}' >/dev/null & else put '{"enabled":false}' >/dev/null & fi
done
wait
put '{"enabled":true}' >/dev/null
check "最終目標 ON に収束（Running）" wait_state running 60
check "FFmpeg はちょうど 2 プロセス（二重起動なし）" [ "$(ffmpeg_count)" = 2 ]
put '{"enabled":false}' >/dev/null
check "最終目標 OFF に収束（Stopped）" wait_state stopped 30
check "FFmpeg プロセスなし" [ "$(ffmpeg_count)" = 0 ]
check "ゾンビプロセスなし" [ "$(zombies)" = 0 ]

printf '\n結果: %d passed, %d failed\n' "$pass" "$fail"
[ "$fail" = 0 ]
