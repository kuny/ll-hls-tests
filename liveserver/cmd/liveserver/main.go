// Command liveserver は LL-HLS 実験環境の単一 HTTP 入口。
//   - FFmpeg A（疑似カメラ → RTSP publish）と FFmpeg B（RTSP → live.jpg）の起動・停止
//   - live.jpg の配信、MediaMTX LL-HLS のリバースプロキシ、実験状態 API
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"llhlslab/liveserver/internal/api"
	"llhlslab/liveserver/internal/experiment"
	"llhlslab/liveserver/internal/proxy"
)

// 固定値（API や環境変数から変更できない）。
const (
	listenAddr      = ":8080"
	ffmpegPath      = "/usr/bin/ffmpeg"
	fontFile        = "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"
	rtspURL         = "rtsp://mediamtx:8554/test"
	hlsUpstream     = "http://mediamtx:8888"
	hlsIndexURL     = hlsUpstream + "/test/index.m3u8"
	snapshotPath    = "/data/live.jpg"
	webDir          = "/app/web"
	placeholderPath = "/app/web/placeholder.jpg"
	timeZone        = "Asia/Tokyo"
)

type settings struct {
	Width, Height, FPS int
	KeyframeSec        int // 既定のキーフレーム間隔（秒）。画面/API から開始ごとに変更できる
	SnapshotInterval   int
	StartTimeout       time.Duration
	StopGrace          time.Duration
	ProxyTimeout       time.Duration
}

func envInt(name string, def, min, max int, errs *[]string) int {
	v, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < min || n > max {
		*errs = append(*errs, fmt.Sprintf("%s=%q must be an integer in [%d, %d]", name, v, min, max))
		return def
	}
	return n
}

func loadSettings() (settings, error) {
	var errs []string
	s := settings{
		Width:            envInt("VIDEO_WIDTH", 1280, 160, 3840, &errs),
		Height:           envInt("VIDEO_HEIGHT", 720, 120, 2160, &errs),
		FPS:              envInt("VIDEO_FPS", 30, 1, 60, &errs),
		KeyframeSec:      envInt("KEYFRAME_INTERVAL_SEC", 1, minKeyframeSec, maxKeyframeSec, &errs),
		SnapshotInterval: envInt("SNAPSHOT_INTERVAL_SEC", 1, 1, 60, &errs),
		StartTimeout:     time.Duration(envInt("START_TIMEOUT_SEC", 30, 5, 300, &errs)) * time.Second,
		StopGrace:        time.Duration(envInt("STOP_GRACE_SEC", 5, 1, 30, &errs)) * time.Second,
		ProxyTimeout:     time.Duration(envInt("HLS_PROXY_TIMEOUT_SEC", 20, 5, 120, &errs)) * time.Second,
	}
	if s.Width%2 != 0 || s.Height%2 != 0 {
		errs = append(errs, "VIDEO_WIDTH and VIDEO_HEIGHT must be even (yuv420p)")
	}
	if len(errs) > 0 {
		return s, errors.New(strings.Join(errs, "; "))
	}
	return s, nil
}

// キーフレーム間隔（秒）の許容範囲。実カメラの 1 秒・5 秒程度を含む。
const (
	minKeyframeSec = 1
	maxKeyframeSec = 10
)

// publisherCommand は FFmpeg A（疑似カメラ）。GOP = keyframeSec × FPS フレーム。
func publisherCommand(s settings, keyframeSec int) experiment.Command {
	gop := strconv.Itoa(keyframeSec * s.FPS)
	draw := "drawtext=fontfile=" + fontFile +
		":text='%{localtime} JST':fontsize=40:fontcolor=white:box=1:boxcolor=black@0.75:boxborderw=8:x=24:y=24"
	return experiment.Command{
		Path: ffmpegPath,
		Args: []string{
			"-hide_banner", "-nostdin", "-loglevel", "warning",
			"-re", "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=%d", s.Width, s.Height, s.FPS),
			"-vf", draw,
			"-an", "-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency",
			"-pix_fmt", "yuv420p",
			"-g", gop, "-keyint_min", gop, "-sc_threshold", "0", "-bf", "0",
			"-f", "rtsp", "-rtsp_transport", "tcp", rtspURL,
		},
		Env: []string{"TZ=" + timeZone},
	}
}

// snapshotCommand は FFmpeg B（同じ RTSP から JPEG を atomic に更新）。
func snapshotCommand(s settings) experiment.Command {
	return experiment.Command{
		Path: ffmpegPath,
		Args: []string{
			// -y: 前回セッションの live.jpg を上書きする（-nostdin では確認できず終了してしまう）
			"-hide_banner", "-nostdin", "-y", "-loglevel", "warning",
			"-rtsp_transport", "tcp", "-timeout", "5000000", // 受信 I/O 5 秒で失敗とする
			"-i", rtspURL,
			"-an", "-vf", fmt.Sprintf("fps=1/%d", s.SnapshotInterval),
			"-c:v", "mjpeg", "-q:v", "3",
			"-f", "image2", "-update", "1", "-atomic_writing", "1", snapshotPath,
		},
		Env: []string{"TZ=" + timeZone},
	}
}

// preflight は使用するフィルタ・エンコーダ・フォーマット・フォントの存在を確認する。
func preflight() error {
	run := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, ffmpegPath, append([]string{"-hide_banner"}, args...)...).CombinedOutput()
		return string(out), err
	}
	var missing []string
	check := func(out string, words ...string) {
		for _, w := range words {
			if !strings.Contains(out, w) {
				missing = append(missing, w)
			}
		}
	}
	out, err := run("-filters")
	if err != nil {
		return fmt.Errorf("ffmpeg not usable: %w", err)
	}
	check(out, " drawtext ", " testsrc2 ", " fps ")
	out, _ = run("-encoders")
	check(out, " libx264 ", " mjpeg ")
	out, _ = run("-formats")
	check(out, " rtsp ", " image2 ")
	out, _ = run("-h", "muxer=image2")
	check(out, "atomic_writing", "-update")
	if _, err := os.Stat(fontFile); err != nil {
		missing = append(missing, "font "+fontFile)
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing ffmpeg features: %s", strings.Join(missing, ", "))
	}
	return nil
}

func healthcheck() int {
	c := http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://127.0.0.1" + listenAddr + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck())
		default:
			fmt.Fprintf(os.Stderr, "usage: %s [healthcheck]\n", os.Args[0])
			os.Exit(2)
		}
	}
	logger := log.New(os.Stdout, "", log.LstdFlags|log.Lmicroseconds)

	loc, err := time.LoadLocation(timeZone)
	if err != nil {
		logger.Fatalf("load time zone: %v", err)
	}
	s, err := loadSettings()
	if err != nil {
		logger.Fatalf("invalid settings: %v", err)
	}
	logger.Printf("settings: %dx%d %dfps keyframe=%ds(default) snapshot=%ds start-timeout=%s stop-grace=%s proxy-timeout=%s",
		s.Width, s.Height, s.FPS, s.KeyframeSec, s.SnapshotInterval, s.StartTimeout, s.StopGrace, s.ProxyTimeout)

	pfErr := preflight()
	if pfErr != nil {
		logger.Printf("preflight FAILED: %v (experiment start will be refused)", pfErr)
	} else {
		logger.Printf("preflight ok: drawtext, testsrc2, libx264, mjpeg, rtsp, image2 atomic_writing, font")
	}

	probes := &experiment.LiveProbes{
		RTSPURL:      rtspURL,
		HLSURL:       hlsIndexURL,
		SnapshotPath: snapshotPath,
		Client:       &http.Client{Timeout: 10 * time.Second},
	}
	stale := 5 * time.Duration(s.SnapshotInterval) * time.Second
	if stale < 10*time.Second {
		stale = 10 * time.Second
	}
	mgr := experiment.NewManager(experiment.Config{
		Publisher:           func(k int) experiment.Command { return publisherCommand(s, k) },
		DefaultKeyframeSec:  s.KeyframeSec,
		MinKeyframeSec:      minKeyframeSec,
		MaxKeyframeSec:      maxKeyframeSec,
		Snapshot:            snapshotCommand(s),
		StartTimeout:        s.StartTimeout,
		StopGrace:           s.StopGrace,
		SnapshotMaxAttempts: 3,
		SnapshotRetryDelay:  time.Second,
		SnapshotStaleAfter:  stale,
		HLSFailAfter:        10 * time.Second,
		Preflight:           pfErr,
		Location:            loc,
		Logger:              logger,
	}, experiment.ExecRunner{Logger: logger}, probes)

	up, _ := url.Parse(hlsUpstream)
	hls := proxy.New(proxy.Options{
		Upstream:   up,
		Prefix:     "/hls",
		StreamPath: "test",
		Ready:      func() bool { st := mgr.Status(); return st.State == experiment.StateRunning && st.HLSReady },
		Timeout:    s.ProxyTimeout,
		Logger:     logger,
	})
	handler := api.NewHandler(api.Options{
		WebDir:          webDir,
		SnapshotPath:    snapshotPath,
		PlaceholderPath: placeholderPath,
		Experiment:      mgr,
		HLS:             hls,
		Location:        loc,
		Logger:          logger,
	})

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// WriteTimeout は設定しない（HLS は proxy 側で HLS_PROXY_TIMEOUT_SEC の上限を持つ）。
		IdleTimeout: 120 * time.Second,
		ErrorLog:    logger,
	}

	// セッションの寿命はプロセス全体のコンテキスト（HTTP 要求とは無関係）。
	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go mgr.Run(rootCtx)

	errCh := make(chan error, 1)
	go func() {
		logger.Printf("listening on %s", listenAddr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-rootCtx.Done():
		logger.Printf("shutdown signal received")
	case err := <-errCh:
		logger.Printf("http server error: %v", err)
		stop()
	}

	shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shCtx)
	// 子プロセス（B → A）の停止と回収を待つ。
	select {
	case <-mgr.Done():
		logger.Printf("all child processes reaped; bye")
	case <-time.After(2*s.StopGrace + 5*time.Second):
		logger.Printf("timed out waiting for child processes")
		os.Exit(1)
	}
}
