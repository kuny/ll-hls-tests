# syntax=docker/dockerfile:1
# LiveServer イメージ: Go バイナリ + FFmpeg + フォント + tzdata + Video.js 静的アセット
# ベースイメージはマルチアーキテクチャのダイジェストで固定（linux/arm64 をネイティブ使用）。

# --- Video.js（package-lock.json で固定） ---
FROM node:24-trixie-slim@sha256:dba4ec110a0d6a2f5c030319586a231e634325e344b80577e25f9cbf303aa6f7 AS web-deps
WORKDIR /deps
COPY vendor/package.json vendor/package-lock.json ./
RUN npm ci --ignore-scripts --no-audit --no-fund

# --- Go ビルド ---
FROM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/liveserver ./cmd/liveserver

# --- 実行イメージ ---
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
# 検証時のバージョン: ffmpeg 7:7.1.6-0+deb13u1。
# Debian のパッケージ版は上記ダイジェストの時点の apt リポジトリに依存する。ビルドログで確認すること。
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg fonts-dejavu-core tzdata procps \
 && rm -rf /var/lib/apt/lists/* \
 && ffmpeg -hide_banner -version | head -n 1

ENV TZ=Asia/Tokyo

WORKDIR /app
COPY --from=build /out/liveserver /app/liveserver
COPY web /app/web
COPY --from=web-deps /deps/node_modules/video.js/dist/video.min.js /deps/node_modules/video.js/dist/video-js.min.css /app/web/static/vendor/video.js/

# 初回配信前に表示する待機用 JPEG（RTSP 由来ではないことが分かる表示）
RUN ffmpeg -hide_banner -loglevel error -f lavfi -i color=c=0x1d2733:s=1280x720 \
      -vf "drawtext=fontfile=/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf:text='WAITING - no snapshot yet':fontsize=56:fontcolor=white:x=(w-text_w)/2:y=(h-text_h)/2-30,drawtext=fontfile=/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf:text='placeholder image (not from RTSP)':fontsize=32:fontcolor=0x9fb3c8:x=(w-text_w)/2:y=(h-text_h)/2+50" \
      -frames:v 1 -update 1 /app/web/placeholder.jpg \
 && useradd --system --uid 10001 --no-create-home --shell /usr/sbin/nologin liveserver \
 && mkdir -p /data && chown liveserver:liveserver /data

USER 10001
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s CMD ["/app/liveserver", "healthcheck"]
ENTRYPOINT ["/app/liveserver"]
